package actionsgithubcom

import (
	"context"
	"path"
	"testing"
	"time"

	"github.com/actions/actions-runner-controller/apis/actions.github.com/v1alpha1"
	scalefake "github.com/actions/actions-runner-controller/controllers/actions.github.com/multiclient/fake"
	"github.com/actions/actions-runner-controller/controllers/actions.github.com/secretresolver"
	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// kubeletFinalizer stands in for the kubelet of a lost node: the fake API
// server removes a gracefully deleted pod at once unless something holds it.
const kubeletFinalizer = "test.actions.github.com/kubelet"

type lostNodeListenerFixture struct {
	t        *testing.T
	c        client.WithWatch
	r        *AutoscalingListenerReconciler
	listener *v1alpha1.AutoscalingListener
	forced   int
}

func newLostNodeListenerFixture(t *testing.T) *lostNodeListenerFixture {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, rbacv1.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	listener := &v1alpha1.AutoscalingListener{
		ObjectMeta: metav1.ObjectMeta{Name: "test-listener", Namespace: "test-ns"},
		Spec: v1alpha1.AutoscalingListenerSpec{
			GitHubConfigURL:               "https://github.com/org/repo",
			GitHubConfigSecret:            "auth",
			RunnerScaleSetID:              1,
			AutoscalingRunnerSetName:      "test-set",
			AutoscalingRunnerSetNamespace: "test-ns",
			EphemeralRunnerSetName:        "test-set",
			Image:                         "listener:latest",
		},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		listener,
		&v1alpha1.AutoscalingRunnerSet{
			ObjectMeta: metav1.ObjectMeta{Name: "test-set", Namespace: listener.Namespace},
			Spec:       v1alpha1.AutoscalingRunnerSetSpec{GitHubConfigUrl: listener.Spec.GitHubConfigURL, GitHubConfigSecret: "auth"},
		},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "auth", Namespace: listener.Namespace},
			Data:       map[string][]byte{"github_token": []byte("test-token")},
		},
	).Build()

	f := &lostNodeListenerFixture{t: t, c: c, listener: listener}
	// A force delete removes the pod whatever its kubelet does, which the fake
	// API server needs the stand-in finalizer dropped for.
	intercepted := interceptor.NewClient(c, interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			var o client.DeleteOptions
			o.ApplyOptions(opts)
			pod, ok := obj.(*corev1.Pod)
			if !ok || o.GracePeriodSeconds == nil || *o.GracePeriodSeconds != 0 {
				return c.Delete(ctx, obj, opts...)
			}
			require.NotNil(t, o.Preconditions.UID, "a force delete must be pinned to the stuck pod")
			require.Equal(t, pod.UID, *o.Preconditions.UID)
			f.forced++
			var live corev1.Pod
			if err := c.Get(ctx, client.ObjectKeyFromObject(pod), &live); err != nil {
				return err
			}
			if live.UID != *o.Preconditions.UID {
				return kerrors.NewConflict(corev1.Resource("pods"), pod.Name, nil)
			}
			live.Finalizers = nil
			return c.Update(ctx, &live)
		},
	})
	f.r = &AutoscalingListenerReconciler{
		Client: intercepted, Scheme: scheme, Log: logr.Discard(), ListenerMetricsAddr: "0",
		ResourceBuilder: ResourceBuilder{
			Scheme: scheme, ResourceCache: newTestResourceCache(),
			SecretResolver: secretresolver.New(c, scalefake.NewMultiClient()),
		},
	}
	for range 6 {
		f.reconcile()
	}
	pod := f.pod()
	require.NotNil(t, pod, "the listener pod should be created")
	pod.UID = "lost-listener-uid"
	pod.Spec.NodeName = "lost-node"
	pod.Finalizers = append(pod.Finalizers, kubeletFinalizer)
	// What the ServiceAccount admission plugin adds to a pod that does not
	// mount anything over the token path itself.
	pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{
		Name: "kube-api-access",
		VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{Sources: []corev1.VolumeProjection{
			{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{Path: "token"}},
			{ConfigMap: &corev1.ConfigMapProjection{
				LocalObjectReference: corev1.LocalObjectReference{Name: "kube-root-ca.crt"},
				Items:                []corev1.KeyToPath{{Key: "ca.crt", Path: "ca.crt"}},
			}},
			{DownwardAPI: &corev1.DownwardAPIProjection{Items: []corev1.DownwardAPIVolumeFile{
				{Path: "namespace", FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.namespace"}},
			}}},
		}}},
	})
	pod.Spec.Containers[0].VolumeMounts = append(pod.Spec.Containers[0].VolumeMounts, corev1.VolumeMount{
		Name: "kube-api-access", MountPath: path.Dir(serviceAccountTokenPath), ReadOnly: true,
	})
	require.NoError(t, c.Update(t.Context(), pod))
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name:  autoscalingListenerContainerName,
		State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
	}}
	require.NoError(t, c.Status().Update(t.Context(), pod))
	return f
}

func (f *lostNodeListenerFixture) reconcile() ctrl.Result {
	result, err := f.r.Reconcile(f.t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(f.listener)})
	require.NoError(f.t, err)
	return result
}

func (f *lostNodeListenerFixture) pod() *corev1.Pod {
	var pod corev1.Pod
	err := f.c.Get(f.t.Context(), client.ObjectKeyFromObject(f.listener), &pod)
	if kerrors.IsNotFound(err) {
		return nil
	}
	require.NoError(f.t, err)
	return &pod
}

// loseNode does to the pod what the control plane does when its node stops
// reporting: marks it NotReady, and with a disruption reason, deletes it.
func (f *lostNodeListenerFixture) loseNode(reason string) {
	pod := f.pod()
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}}
	if reason != "" {
		pod.Status.Conditions = append(pod.Status.Conditions, corev1.PodCondition{Type: corev1.DisruptionTarget, Status: corev1.ConditionTrue, Reason: reason})
	}
	require.NoError(f.t, f.c.Status().Update(f.t.Context(), pod))
	require.NoError(f.t, f.c.Delete(f.t.Context(), pod))
}

func setPodDeletionDeadlineMargin(t *testing.T, margin time.Duration) {
	old := podDeletionDeadlineMargin
	podDeletionDeadlineMargin = margin
	t.Cleanup(func() { podDeletionDeadlineMargin = old })
}

func TestListenerPodOfLostNodeIsForceDeletedPastItsDeadlineAndRecreated(t *testing.T) {
	f := newLostNodeListenerFixture(t)
	f.loseNode(podReasonDeletionByTaintManager)

	setPodDeletionDeadlineMargin(t, time.Hour)
	result := f.reconcile()
	require.Greater(t, result.RequeueAfter, 59*time.Minute, "a lost node sends no events, the pod must be checked again at its deadline")
	require.LessOrEqual(t, result.RequeueAfter, time.Hour)
	require.Zero(t, f.forced, "the kubelet must be given the whole grace period")

	setPodDeletionDeadlineMargin(t, 0)
	result = f.reconcile()
	require.Zero(t, result.RequeueAfter)
	require.Equal(t, 1, f.forced)
	require.Nil(t, f.pod(), "the force deleted pod should be gone")

	f.reconcile()
	pod := f.pod()
	require.NotNil(t, pod, "the listener pod should be recreated")
	require.True(t, pod.DeletionTimestamp.IsZero())
	require.Empty(t, pod.Spec.NodeName)
}

// A listener spec that changed while the node was lost must not keep the pod
// waiting on a delete that cannot finish.
func TestDriftedListenerPodOfLostNodeIsForceDeleted(t *testing.T) {
	f := newLostNodeListenerFixture(t)
	f.loseNode(podReasonDeletionByTaintManager)
	var listener v1alpha1.AutoscalingListener
	require.NoError(t, f.c.Get(t.Context(), client.ObjectKeyFromObject(f.listener), &listener))
	listener.Spec.Image = "listener:drifted"
	require.NoError(t, f.c.Update(t.Context(), &listener))

	setPodDeletionDeadlineMargin(t, time.Hour)
	result := f.reconcile()
	require.Greater(t, result.RequeueAfter, 59*time.Minute)
	require.Zero(t, f.forced)

	setPodDeletionDeadlineMargin(t, 0)
	f.reconcile()
	require.Equal(t, 1, f.forced)
	require.Nil(t, f.pod())

	f.reconcile()
	require.Equal(t, "listener:drifted", f.pod().Spec.Containers[0].Image, "the replacement should take the new spec")
}

func TestListenerPodIsNotForceDeletedWithoutTaintEviction(t *testing.T) {
	setPodDeletionDeadlineMargin(t, 0)
	for name, reason := range map[string]string{
		"no disruption":    "",
		"preempted":        corev1.PodReasonPreemptionByScheduler,
		"kubelet eviction": corev1.PodReasonTerminationByKubelet,
	} {
		t.Run(name, func(t *testing.T) {
			f := newLostNodeListenerFixture(t)
			f.loseNode(reason)

			result := f.reconcile()
			require.Zero(t, result.RequeueAfter)
			require.Zero(t, f.forced, "only a pod taint eviction deleted is known to be on a lost node")
			require.NotNil(t, f.pod())
		})
	}
}

// Deleting the pod fences off a listener that is still running only by
// revoking its pod-bound token. A token the template mounts over that path is
// not revoked, so that pod is left to its kubelet.
func TestListenerPodWithoutPodBoundTokenIsNotForceDeleted(t *testing.T) {
	setPodDeletionDeadlineMargin(t, 0)
	for name, mutate := range map[string]func(*corev1.Pod){
		"secret over the token directory": func(pod *corev1.Pod) {
			pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{
				Name:         "long-lived-token",
				VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "token"}},
			})
			pod.Spec.Containers[0].VolumeMounts = append(pod.Spec.Containers[0].VolumeMounts, corev1.VolumeMount{
				Name: "long-lived-token", MountPath: serviceAccountTokenPath, SubPath: "token",
			})
		},
		"secret projected over the token": func(pod *corev1.Pod) {
			projected := pod.Spec.Volumes[len(pod.Spec.Volumes)-1].Projected
			projected.Sources = append(projected.Sources, corev1.VolumeProjection{Secret: &corev1.SecretProjection{
				LocalObjectReference: corev1.LocalObjectReference{Name: "long-lived-token"},
			}})
		},
		"subPathExpr": func(pod *corev1.Pod) {
			pod.Spec.Containers[0].VolumeMounts[len(pod.Spec.Containers[0].VolumeMounts)-1].SubPathExpr = "$(TOKEN_FILE)"
		},
		"no token mounted": func(pod *corev1.Pod) {
			pod.Spec.Containers[0].VolumeMounts = pod.Spec.Containers[0].VolumeMounts[:len(pod.Spec.Containers[0].VolumeMounts)-1]
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newLostNodeListenerFixture(t)
			pod := f.pod()
			mutate(pod)
			require.NoError(t, f.c.Update(t.Context(), pod))
			f.loseNode(podReasonDeletionByTaintManager)

			result := f.reconcile()
			require.Zero(t, result.RequeueAfter)
			require.Zero(t, f.forced)
			require.NotNil(t, f.pod())
		})
	}
}

func TestNotReadyListenerPodIsLeftAlone(t *testing.T) {
	setPodDeletionDeadlineMargin(t, 0)
	f := newLostNodeListenerFixture(t)
	pod := f.pod()
	pod.Status.Conditions = []corev1.PodCondition{
		{Type: corev1.PodReady, Status: corev1.ConditionFalse},
		{Type: corev1.DisruptionTarget, Status: corev1.ConditionTrue, Reason: podReasonDeletionByTaintManager},
	}
	require.NoError(t, f.c.Status().Update(t.Context(), pod))

	result := f.reconcile()
	require.Zero(t, result.RequeueAfter)
	require.Zero(t, f.forced)
	require.True(t, f.pod().DeletionTimestamp.IsZero(), "a pod that is only NotReady must be kept")
}

func TestCleanupForceDeletesListenerPodOfLostNode(t *testing.T) {
	f := newLostNodeListenerFixture(t)
	f.loseNode(podReasonDeletionByTaintManager)

	setPodDeletionDeadlineMargin(t, time.Hour)
	done, requeueAfter, err := f.r.cleanupResources(t.Context(), f.listener, logr.Discard())
	require.NoError(t, err)
	require.False(t, done)
	require.Greater(t, requeueAfter, 59*time.Minute, "a stop or delete must not hang on a lost node")
	require.Zero(t, f.forced)

	// A secret held by a foreign finalizer is polled sooner than the deadline.
	require.NoError(t, f.c.Create(t.Context(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Namespace:  f.listener.Namespace,
		Name:       scaleSetListenerConfigName(f.listener),
		Finalizers: []string{"example.com/hold"},
	}}))
	_, requeueAfter, err = f.r.cleanupResources(t.Context(), f.listener, logr.Discard())
	require.NoError(t, err)
	require.Equal(t, listenerSecretFinalizerPollInterval, requeueAfter)

	// A deadline sooner than the secret poll is not overslept.
	setPodDeletionDeadlineMargin(t, time.Since(f.pod().DeletionTimestamp.Time)+listenerSecretFinalizerPollInterval/2)
	_, requeueAfter, err = f.r.cleanupResources(t.Context(), f.listener, logr.Discard())
	require.NoError(t, err)
	require.Less(t, requeueAfter, listenerSecretFinalizerPollInterval)
	require.Greater(t, requeueAfter, time.Duration(0))

	setPodDeletionDeadlineMargin(t, 0)
	_, _, err = f.r.cleanupResources(t.Context(), f.listener, logr.Discard())
	require.NoError(t, err)
	require.Equal(t, 1, f.forced)
	require.Nil(t, f.pod())
}
