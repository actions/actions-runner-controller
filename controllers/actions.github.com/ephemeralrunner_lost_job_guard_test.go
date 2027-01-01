package actionsgithubcom

import (
	"testing"

	"github.com/actions/actions-runner-controller/apis/actions.github.com/v1alpha1"
	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// A runner can lose its job without ever succeeding. However it is deleted, the
// set must not replace it to satisfy a desired count that still includes that
// job, and must replace it at once when the count already excludes the job or
// when the runner never had one.
func TestRunnerLostWithoutSucceedingReplenishesOnlyAccountedJobs(t *testing.T) {
	const jobID = "job"
	for _, tc := range []struct {
		name          string
		jobID         string
		deletedByHand bool
		completed     []string
		// busyPatchID is the patch ID of the other runner. When it is older than
		// the set's, nothing but the guard holds back the scale up.
		busyPatchID string
		want        int
	}{
		{name: "failed, unaccounted", jobID: jobID, completed: []string{"earlier"}, busyPatchID: "5", want: 1},
		{name: "failed, unaccounted, no runner from the current patch", jobID: jobID, busyPatchID: "4", want: 1},
		{name: "failed, accounted for", jobID: jobID, completed: []string{"earlier", "lost"}, busyPatchID: "5", want: 2},
		{name: "deleted by hand, unaccounted", jobID: jobID, deletedByHand: true, completed: []string{"earlier"}, busyPatchID: "5", want: 1},
		{name: "deleted by hand, accounted for", jobID: jobID, deletedByHand: true, completed: []string{"earlier", "lost"}, busyPatchID: "5", want: 2},
		{name: "deleted by hand, never had a job", deletedByHand: true, completed: []string{"earlier"}, busyPatchID: "5", want: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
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
			newRunner := func(name, patchID, jobID string) *v1alpha1.EphemeralRunner {
				runner := newExampleRunner(name, set.Namespace, "github-config-secret")
				runner.Finalizers = []string{ephemeralRunnerFinalizerName, ephemeralRunnerActionsFinalizerName}
				runner.Annotations = map[string]string{AnnotationKeyPatchID: patchID}
				runner.OwnerReferences = []metav1.OwnerReference{
					*metav1.NewControllerRef(set, v1alpha1.GroupVersion.WithKind("EphemeralRunnerSet")),
				}
				runner.Status.Phase = v1alpha1.EphemeralRunnerPhaseRunning
				runner.Status.RunnerID = 7
				runner.Status.JobID = jobID
				return runner
			}
			lost := newRunner("lost", "4", tc.jobID)
			key := client.ObjectKeyFromObject(lost)

			c := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(
					set, lost, newRunner("busy", tc.busyPatchID, jobID),
					&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}},
					&corev1.Pod{
						ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
						Status: corev1.PodStatus{
							Phase: corev1.PodFailed,
							ContainerStatuses: []corev1.ContainerStatus{
								terminatedContainerStatus(v1alpha1.EphemeralRunnerContainerName, 1),
							},
						},
					},
				).
				WithStatusSubresource(&v1alpha1.EphemeralRunnerSet{}, &v1alpha1.EphemeralRunner{}).
				WithIndex(&v1alpha1.EphemeralRunner{}, resourceOwnerKey, newGroupVersionOwnerKindIndexer("EphemeralRunnerSet")).
				Build()
			builder := ResourceBuilder{Scheme: scheme, ResourceCache: newTestResourceCache()}

			if tc.deletedByHand {
				require.NoError(t, c.Delete(ctx, lost))
			}
			runners := &EphemeralRunnerReconciler{Client: c, APIReader: c, Log: logr.Discard(), Scheme: scheme, ResourceBuilder: builder}
			for range 3 {
				_, err := runners.Reconcile(ctx, ctrl.Request{NamespacedName: key})
				require.NoError(t, err)
			}
			require.True(t, kerrors.IsNotFound(c.Get(ctx, key, lost)), "the lost runner must be finalized")

			sets := &EphemeralRunnerSetReconciler{Client: c, APIReader: c, Log: logr.Discard(), Scheme: scheme, ResourceBuilder: builder}
			setRequest := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(set)}
			count := func() int {
				for range 3 {
					_, err := sets.Reconcile(ctx, setRequest)
					require.NoError(t, err)
				}
				var list v1alpha1.EphemeralRunnerList
				require.NoError(t, c.List(ctx, &list))
				return len(list.Items)
			}
			require.Equal(t, tc.want, count(), "runners after the lost one is gone")

			// The guard holds for one listener update only.
			require.NoError(t, c.Get(ctx, setRequest.NamespacedName, set))
			set.Spec.PatchID++
			require.NoError(t, c.Update(ctx, set))
			require.Equal(t, 2, count(), "a fresh desired count must be satisfied")
		})
	}
}
