package actionsgithubcom

import (
	"context"
	"testing"

	"github.com/actions/actions-runner-controller/apis/actions.github.com/v1alpha1"
	"github.com/actions/actions-runner-controller/build"
	"github.com/actions/actions-runner-controller/controllers/actions.github.com/multiclient"
	scalefake "github.com/actions/actions-runner-controller/controllers/actions.github.com/multiclient/fake"
	"github.com/actions/scaleset"
	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

func TestAutoscalingRunnerSetUpdatesRegisteredLabels(t *testing.T) {
	for _, tc := range []struct {
		name       string
		registered []scaleset.Label
		requested  []string
		want       []scaleset.Label
		wantUpdate bool
	}{
		{
			name:       "add and deduplicate a label",
			requested:  []string{"linux", "Linux", "SET"},
			want:       []scaleset.Label{{Name: "set", Type: "System"}, {Name: "linux", Type: "System"}},
			wantUpdate: true,
		},
		{
			name:       "remove an old label",
			registered: []scaleset.Label{{Name: "linux"}},
			want:       []scaleset.Label{{Name: "set", Type: "System"}},
			wantUpdate: true,
		},
		{
			name:       "adopt equivalent labels with different case and order",
			registered: []scaleset.Label{{Name: "ARM64"}, {Name: "linux"}},
			requested:  []string{"Linux", "arm64"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			updates, reads := 0, 0
			scaleSet := &scaleset.RunnerScaleSet{ID: 1, Name: "set", Labels: tc.registered}
			scaleSet.RunnerSetting.DisableUpdate = true
			service := scalefake.NewClient(
				scalefake.WithGetRunnerScaleSetByIDFunc(func(_ context.Context, id int) (*scaleset.RunnerScaleSet, error) {
					require.Equal(t, 1, id)
					reads++
					return scaleSet, nil
				}),
				scalefake.WithUpdateRunnerScaleSetFunc(func(_ context.Context, id int, update *scaleset.RunnerScaleSet) (*scaleset.RunnerScaleSet, error) {
					require.Equal(t, 1, id)
					require.Equal(t, tc.want, update.Labels)
					require.True(t, update.RunnerSetting.DisableUpdate)
					updates++
					scaleSet.Labels = update.Labels
					return &scaleset.RunnerScaleSet{ID: id}, nil
				}),
			)
			set, reconciler := newScaleSetLabelsFixture(t, service, tc.requested)
			key := client.ObjectKeyFromObject(set)
			_, err := reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: key})
			require.NoError(t, err)
			require.NoError(t, reconciler.Get(t.Context(), key, set))
			require.Equal(t, "1", set.Annotations[runnerScaleSetIDAnnotationKey])
			require.Equal(t, runnerScaleSetLabelsHash(desiredRunnerScaleSetLabels(set)), set.Annotations[runnerScaleSetLabelsHashAnnotation])
			require.NotContains(t, set.Annotations, runnerScaleSetLabelsReplacementAnnotation)
			if tc.wantUpdate {
				require.Equal(t, 1, updates)
				require.Equal(t, 2, reads, "the controller must verify the registration after PATCH")
			} else {
				require.Zero(t, updates)
				require.Equal(t, 1, reads)
			}
		})
	}
}

func TestDesiredRunnerScaleSetLabelsKeepsRegisteredName(t *testing.T) {
	set := &v1alpha1.AutoscalingRunnerSet{ObjectMeta: metav1.ObjectMeta{
		Name:        "kubernetes-name",
		Annotations: map[string]string{AnnotationKeyGitHubRunnerScaleSetName: "registered-name"},
	}}
	require.Equal(t, []scaleset.Label{{Name: "registered-name", Type: "System"}}, desiredRunnerScaleSetLabels(set))
}

func TestRunnerScaleSetLabelsHashDistinguishesNameFromCustomLabels(t *testing.T) {
	first := []scaleset.Label{{Name: "first"}, {Name: "second"}}
	second := []scaleset.Label{{Name: "second"}, {Name: "first"}}
	require.NotEqual(t, runnerScaleSetLabelsHash(first), runnerScaleSetLabelsHash(second))
}

func TestAutoscalingRunnerSetDrainsBeforeReplacingIgnoredLabels(t *testing.T) {
	for _, tc := range []struct {
		name                string
		registrationApplies bool
	}{
		{name: "registration applies the labels", registrationApplies: true},
		{name: "registration still ignores the labels"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			registrationID, creates := 1, 0
			service := scalefake.NewClient(
				scalefake.WithGetRunnerScaleSetByIDFunc(func(_ context.Context, id int) (*scaleset.RunnerScaleSet, error) {
					require.Equal(t, registrationID, id)
					if id != 1 && tc.registrationApplies {
						return &scaleset.RunnerScaleSet{ID: id}, nil
					}
					return &scaleset.RunnerScaleSet{ID: id, Labels: []scaleset.Label{{Name: "old"}}}, nil
				}),
				scalefake.WithUpdateRunnerScaleSetFunc(func(_ context.Context, id int, update *scaleset.RunnerScaleSet) (*scaleset.RunnerScaleSet, error) {
					// PATCH reports success and echoes the new labels, but a GET
					// still sees the old labels in the service.
					return &scaleset.RunnerScaleSet{ID: id, Labels: update.Labels}, nil
				}),
				scalefake.WithCreateRunnerScaleSetFunc(func(_ context.Context, request *scaleset.RunnerScaleSet) (*scaleset.RunnerScaleSet, error) {
					creates++
					registrationID++
					require.Equal(t, []scaleset.Label{{Name: "set", Type: "System"}}, request.Labels)
					registration := &scaleset.RunnerScaleSet{ID: registrationID, Name: request.Name, RunnerGroupName: "Default"}
					if !tc.registrationApplies {
						registration.Labels = []scaleset.Label{{Name: "old"}}
					}
					return registration, nil
				}),
			)
			set, reconciler := newScaleSetLabelsFixture(t, service, nil)
			key := client.ObjectKeyFromObject(set)
			request := ctrl.Request{NamespacedName: key}
			listener := &v1alpha1.AutoscalingListener{
				ObjectMeta: metav1.ObjectMeta{Name: "listener", Namespace: set.Namespace, Finalizers: []string{"test.example/listener"}},
				Spec: v1alpha1.AutoscalingListenerSpec{
					AutoscalingRunnerSetName: set.Name, AutoscalingRunnerSetNamespace: set.Namespace,
				},
			}
			runners := &v1alpha1.EphemeralRunnerSet{
				ObjectMeta: metav1.ObjectMeta{Name: set.Name, Namespace: set.Namespace, Finalizers: []string{EphemeralRunnerSetFinalizerName}},
			}
			require.NoError(t, reconciler.Create(ctx, listener))
			require.NoError(t, reconciler.Create(ctx, runners))

			reconcile := func() {
				t.Helper()
				_, err := reconciler.Reconcile(ctx, request)
				require.NoError(t, err)
				require.NoError(t, reconciler.Get(ctx, key, set))
			}
			reconcile()
			require.Contains(t, set.Annotations[runnerScaleSetLabelsReplacementAnnotation], labelReplacementPending)
			require.NotContains(t, set.Annotations, runnerScaleSetLabelsHashAnnotation)

			reconcile()
			require.NoError(t, reconciler.Get(ctx, client.ObjectKeyFromObject(listener), listener))
			require.False(t, listener.DeletionTimestamp.IsZero())
			require.NoError(t, reconciler.Get(ctx, key, runners))
			require.True(t, runners.DeletionTimestamp.IsZero(), "wait for the listener to stop before draining runners")
			controllerutil.RemoveFinalizer(listener, "test.example/listener")
			require.NoError(t, reconciler.Update(ctx, listener))

			reconcile()
			require.NoError(t, reconciler.Get(ctx, key, runners))
			require.False(t, runners.DeletionTimestamp.IsZero())
			reconcile()
			require.Equal(t, "1", set.Annotations[runnerScaleSetIDAnnotationKey], "keep the registration while runners are draining")
			require.Zero(t, creates)
			controllerutil.RemoveFinalizer(runners, EphemeralRunnerSetFinalizerName)
			require.NoError(t, reconciler.Update(ctx, runners))

			reconcile()
			require.NotContains(t, set.Annotations, runnerScaleSetIDAnnotationKey)
			reconcile()
			require.Equal(t, "2", set.Annotations[runnerScaleSetIDAnnotationKey])
			require.Equal(t, 1, creates)
			if tc.registrationApplies {
				reconcile()
				require.Contains(t, set.Annotations, runnerScaleSetLabelsHashAnnotation)
				require.NotContains(t, set.Annotations, runnerScaleSetLabelsReplacementAnnotation)
				reconcile()
				require.NoError(t, reconciler.Get(ctx, key, runners))
				return
			}
			_, err := reconciler.Reconcile(ctx, request)
			require.ErrorContains(t, err, "did not apply labels")
			require.NoError(t, reconciler.Get(ctx, key, set))
			require.Contains(t, set.Annotations[runnerScaleSetLabelsReplacementAnnotation], labelReplacementAttempted)
			require.Equal(t, "2", set.Annotations[runnerScaleSetIDAnnotationKey])
			require.True(t, kerrors.IsNotFound(reconciler.Get(ctx, key, runners)))
		})
	}
}

func newScaleSetLabelsFixture(t *testing.T, service multiclient.Client, labels []string) (*v1alpha1.AutoscalingRunnerSet, *AutoscalingRunnerSetReconciler) {
	t.Helper()
	set := &v1alpha1.AutoscalingRunnerSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "set",
			Namespace:  "default",
			Finalizers: []string{autoscalingRunnerSetFinalizerName},
			Labels:     map[string]string{LabelKeyKubernetesVersion: build.Version},
			Annotations: map[string]string{
				runnerScaleSetIDAnnotationKey:         "1",
				AnnotationKeyGitHubRunnerScaleSetName: "set",
				AnnotationKeyGitHubRunnerGroupName:    "Default",
			},
		},
		Spec: v1alpha1.AutoscalingRunnerSetSpec{
			GitHubConfigUrl:      "https://github.com/owner/repo",
			RunnerScaleSetLabels: labels,
		},
	}
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(set).
		WithStatusSubresource(set).
		WithIndex(&v1alpha1.AutoscalingListener{}, autoscalingRunnerSetOwnerKey, autoscalingListenerRunnerSetIndexer).
		Build()
	return set, &AutoscalingRunnerSetReconciler{
		Client: c, Scheme: scheme, Log: logr.Discard(), ControllerNamespace: set.Namespace,
		ResourceBuilder: ResourceBuilder{
			Scheme: scheme, ResourceCache: newTestResourceCache(), SecretResolver: &stubSecretResolver{client: service},
		},
	}
}
