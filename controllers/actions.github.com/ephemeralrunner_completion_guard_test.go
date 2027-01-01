package actionsgithubcom

import (
	"fmt"
	"testing"

	"github.com/actions/actions-runner-controller/apis/actions.github.com/v1alpha1"
	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// A runner that exits with code 0 is marked Succeeded on two paths: with its pod
// succeeding, and with its pod failing because a sidecar exited non-zero. On both,
// the runner controller deletes the runner itself, so the set can lose it without
// ever observing Succeeded. Either way the set must replace the runner only when
// the listener's current desired count already excludes the finished job.
func TestSuccessfulExitReplenishesOnlyCountedCompletions(t *testing.T) {
	exits := map[string]corev1.PodStatus{
		"pod succeeded": {
			Phase: corev1.PodSucceeded,
			ContainerStatuses: []corev1.ContainerStatus{
				terminatedContainerStatus(v1alpha1.EphemeralRunnerContainerName, 0),
			},
		},
		"pod failed by a sidecar": {
			Phase: corev1.PodFailed,
			ContainerStatuses: []corev1.ContainerStatus{
				terminatedContainerStatus(v1alpha1.EphemeralRunnerContainerName, 0),
				terminatedContainerStatus("dind", 1),
			},
		},
	}
	completions := []struct {
		name      string
		completed []string
		want      int
	}{
		{name: "counted by the listener", completed: []string{"earlier", "finishing"}, want: 2},
		{name: "not yet counted by the listener", completed: []string{"earlier"}, want: 1},
	}

	for exit, podStatus := range exits {
		for _, tc := range completions {
			t.Run(exit+"/"+tc.name, func(t *testing.T) {
				ctx := t.Context()
				scheme := runtime.NewScheme()
				require.NoError(t, corev1.AddToScheme(scheme))
				require.NoError(t, v1alpha1.AddToScheme(scheme))

				set := &v1alpha1.EphemeralRunnerSet{
					ObjectMeta: metav1.ObjectMeta{
						Name: "set", Namespace: "default", UID: "set-uid",
						Finalizers: []string{EphemeralRunnerSetFinalizerName},
					},
					Spec: v1alpha1.EphemeralRunnerSetSpec{
						Replicas:             2,
						PatchID:              5,
						CompletedRunnerNames: tc.completed,
						EphemeralRunnerSpec:  newExampleRunner("", "default", "github-config-secret").Spec,
					},
				}
				newRunner := func(name, patchID string) *v1alpha1.EphemeralRunner {
					runner := newExampleRunner(name, set.Namespace, "github-config-secret")
					runner.Finalizers = []string{ephemeralRunnerFinalizerName, ephemeralRunnerActionsFinalizerName}
					runner.Annotations = map[string]string{AnnotationKeyPatchID: patchID}
					runner.OwnerReferences = []metav1.OwnerReference{
						*metav1.NewControllerRef(set, v1alpha1.GroupVersion.WithKind("EphemeralRunnerSet")),
					}
					runner.Status.Phase = v1alpha1.EphemeralRunnerPhaseRunning
					runner.Status.RunnerID = 7
					runner.Status.JobID = "job"
					return runner
				}
				finishing := newRunner("finishing", "4")
				key := client.ObjectKeyFromObject(finishing)

				c := fake.NewClientBuilder().
					WithScheme(scheme).
					WithObjects(
						set, finishing, newRunner("busy", "5"),
						&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}},
						&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}, Status: podStatus},
					).
					WithStatusSubresource(&v1alpha1.EphemeralRunnerSet{}, &v1alpha1.EphemeralRunner{}).
					WithIndex(&v1alpha1.EphemeralRunner{}, resourceOwnerKey, newGroupVersionOwnerKindIndexer("EphemeralRunnerSet")).
					Build()
				builder := ResourceBuilder{Scheme: scheme, ResourceCache: newTestResourceCache()}

				// The set is not reconciled in between, so it never sees Succeeded.
				runners := &EphemeralRunnerReconciler{Client: c, APIReader: c, Log: logr.Discard(), Scheme: scheme, ResourceBuilder: builder}
				_, err := runners.Reconcile(ctx, ctrl.Request{NamespacedName: key})
				require.NoError(t, err)
				require.NoError(t, c.Get(ctx, key, finishing))
				require.Equal(t, v1alpha1.EphemeralRunnerPhaseSucceeded, finishing.Status.Phase)
				require.False(t, finishing.DeletionTimestamp.IsZero(), "the runner controller deletes a finished runner itself")
				finishing.Finalizers = nil
				require.NoError(t, c.Update(ctx, finishing))

				sets := &EphemeralRunnerSetReconciler{Client: c, APIReader: c, Log: logr.Discard(), Scheme: scheme, ResourceBuilder: builder}
				for range 3 {
					_, err := sets.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(set)})
					require.NoError(t, err)
				}

				var list v1alpha1.EphemeralRunnerList
				require.NoError(t, c.List(ctx, &list))
				require.Equal(t, tc.want, len(list.Items), "runners after the finished one is gone")
			})
		}
	}
}

func terminatedContainerStatus(name string, exitCode int32) corev1.ContainerStatus {
	return corev1.ContainerStatus{
		Name:  name,
		State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: exitCode}},
	}
}

// Two jobs counted in one listener update rarely finish terminating together. The
// first replacement carries the current patch ID, which must not stop the second
// slot from being refilled without another update from the listener.
func TestStaggeredCompletionsUnderOnePatchIDAreAllReplenished(t *testing.T) {
	ctx := t.Context()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))

	set := &v1alpha1.EphemeralRunnerSet{
		ObjectMeta: metav1.ObjectMeta{
			Name: "set", Namespace: "default", UID: "set-uid",
			Finalizers: []string{EphemeralRunnerSetFinalizerName},
		},
		Spec: v1alpha1.EphemeralRunnerSetSpec{
			Replicas:             4,
			PatchID:              3,
			CompletedRunnerNames: []string{"runner-0", "runner-1"},
			EphemeralRunnerSpec:  newExampleRunner("", "default", "github-config-secret").Spec,
		},
	}
	objects := []client.Object{set}
	for i := range 4 {
		runner := newExampleRunner(fmt.Sprintf("runner-%d", i), set.Namespace, "github-config-secret")
		runner.Annotations = map[string]string{AnnotationKeyPatchID: "1"}
		runner.OwnerReferences = []metav1.OwnerReference{
			*metav1.NewControllerRef(set, v1alpha1.GroupVersion.WithKind("EphemeralRunnerSet")),
		}
		runner.Status.Phase = v1alpha1.EphemeralRunnerPhaseRunning
		objects = append(objects, runner)
	}
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(objects...).
		WithStatusSubresource(&v1alpha1.EphemeralRunnerSet{}, &v1alpha1.EphemeralRunner{}).
		WithIndex(&v1alpha1.EphemeralRunner{}, resourceOwnerKey, newGroupVersionOwnerKindIndexer("EphemeralRunnerSet")).
		Build()
	r := &EphemeralRunnerSetReconciler{
		Client: c, APIReader: c, Log: logr.Discard(), Scheme: scheme,
		ResourceBuilder: ResourceBuilder{Scheme: scheme, ResourceCache: newTestResourceCache()},
	}

	for _, name := range set.Spec.CompletedRunnerNames {
		runner := new(v1alpha1.EphemeralRunner)
		key := client.ObjectKey{Namespace: set.Namespace, Name: name}
		require.NoError(t, c.Get(ctx, key, runner))
		runner.Status.Phase = v1alpha1.EphemeralRunnerPhaseSucceeded
		require.NoError(t, c.Status().Update(ctx, runner))
		for range 3 {
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(set)})
			require.NoError(t, err)
		}

		var list v1alpha1.EphemeralRunnerList
		require.NoError(t, c.List(ctx, &list))
		require.Equal(t, 4, len(list.Items), "%s must be replaced without a new patch ID", name)
		require.Error(t, c.Get(ctx, key, runner), "%s must be gone", name)
	}
}
