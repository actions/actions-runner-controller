package actionsgithubcom

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/actions/actions-runner-controller/apis/actions.github.com/v1alpha1"
	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

// holdPodTerminating binds the pod to a node, deletes it gracefully and keeps
// it in the API, as a kubelet does during the grace period, or forever on a
// lost node. The fake API server stamps the deletion with the current time, so
// the deadline margin is dropped to put the pod at its deadline.
func (f *unrecordedRunnerIDFixture) holdPodTerminating(pod *corev1.Pod) {
	dropPodDeletionDeadlineMargin(f.t)

	ctx := f.t.Context()
	pod.UID = "runner-pod-uid"
	pod.Spec.NodeName = "lost-node"
	pod.Finalizers = append(pod.Finalizers, "test.actions.github.com/kubelet")
	require.NoError(f.t, f.c.Update(ctx, pod))
	require.NoError(f.t, f.c.Delete(ctx, pod))
}

func dropPodDeletionDeadlineMargin(t *testing.T) {
	previous := podDeletionDeadlineMargin
	podDeletionDeadlineMargin = 0
	t.Cleanup(func() { podDeletionDeadlineMargin = previous })
}

func (f *unrecordedRunnerIDFixture) assignJob() {
	runner := f.runner()
	assigned := runner.DeepCopy()
	assigned.Status.JobID = "job-1"
	assigned.Status.WorkflowRunID = 1
	require.NoError(f.t, f.c.Status().Patch(f.t.Context(), assigned, client.MergeFrom(runner)))
}

type recordedPodDelete struct {
	name  string
	grace *int64
	uid   *types.UID
}

// podDeleteRecorder records the pod deletes the runner controller makes. The
// fake API server stamps a deleted object with the current time, so shift moves
// the deletionTimestamp the controller reads, through its client and its
// API reader alike, to model a grace period.
type podDeleteRecorder struct {
	shift   time.Duration
	deletes []recordedPodDelete
}

func (rec *podDeleteRecorder) shifted(pod *corev1.Pod) {
	if rec.shift == 0 || pod.DeletionTimestamp.IsZero() {
		return
	}
	deadline := metav1.NewTime(pod.DeletionTimestamp.Add(rec.shift))
	pod.DeletionTimestamp = &deadline
}

func (f *unrecordedRunnerIDFixture) recordPodDeletes() *podDeleteRecorder {
	rec := new(podDeleteRecorder)
	c := interceptor.NewClient(f.c, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := c.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			if pod, ok := obj.(*corev1.Pod); ok {
				rec.shifted(pod)
			}
			return nil
		},
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if err := c.List(ctx, list, opts...); err != nil {
				return err
			}
			if pods, ok := list.(*corev1.PodList); ok {
				for i := range pods.Items {
					rec.shifted(&pods.Items[i])
				}
			}
			return nil
		},
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if pod, ok := obj.(*corev1.Pod); ok {
				var o client.DeleteOptions
				o.ApplyOptions(opts)
				var uid *types.UID
				if o.Preconditions != nil {
					uid = o.Preconditions.UID
				}
				rec.deletes = append(rec.deletes, recordedPodDelete{name: pod.Name, grace: o.GracePeriodSeconds, uid: uid})
			}
			return c.Delete(ctx, obj, opts...)
		},
	})
	f.runnerController.Client = c
	f.runnerController.APIReader = c
	return rec
}

func (rec *podDeleteRecorder) forceDeleted(pod *corev1.Pod) bool {
	for _, d := range rec.deletes {
		if d.name != pod.Name || d.grace == nil || *d.grace != 0 {
			continue
		}
		if pod.UID == "" || d.uid != nil && *d.uid == pod.UID {
			return true
		}
	}
	return false
}

func TestRunnerOfTerminatingPodIsKeptWhileTheServiceReportsItBusy(t *testing.T) {
	f := newUnrecordedRunnerIDFixture(t, 0)
	deletes := f.recordPodDeletes()
	_, err := f.reconcileRunner()
	require.NoError(t, err)
	f.assignJob()
	f.holdPodTerminating(f.pod())

	result, err := f.reconcileRunner()
	require.NoError(t, err)
	require.Equal(t, busyRunnerRequeueInterval, result.RequeueAfter, "a terminating pod sends no more events, the runner must be checked again")
	require.Equal(t, []int64{unrecordedTestRunnerID}, f.removals)
	runner := f.runner()
	require.True(t, runner.DeletionTimestamp.IsZero(), "a runner the service reports busy was deleted")
	require.Equal(t, v1alpha1.EphemeralRunnerPhaseRunning, runner.Status.Phase)
	require.Empty(t, deletes.deletes, "the pod of a busy runner must not be touched")

	// The service fails the job of a runner on a lost node, and then accepts
	// the removal.
	f.reply = nil
	_, err = f.reconcileRunner()
	require.NoError(t, err)
	runner = f.runner()
	require.NotNil(t, runner)
	require.False(t, runner.DeletionTimestamp.IsZero(), "a runner removed from the service was kept")
	require.NotContains(t, runner.Finalizers, ephemeralRunnerActionsFinalizerName)

	pod := f.pod()
	_, err = f.reconcileRunner()
	require.NoError(t, err)
	require.Nil(t, f.runner())
	require.Empty(t, f.queue.queued(), "the registration is already released")
	require.Equal(t, []int64{unrecordedTestRunnerID, unrecordedTestRunnerID}, f.removals, "a confirmed release must not be asked about again")
	require.True(t, deletes.forceDeleted(pod), "the pod past its deadline must not be left hanging")

	stuck := f.runnerKey.Name
	_, err = f.reconcileSet()
	require.NoError(t, err)
	var runners v1alpha1.EphemeralRunnerList
	require.NoError(t, f.c.List(t.Context(), &runners, client.InNamespace(f.set.Namespace)))
	require.Len(t, runners.Items, 1)
	require.NotEqual(t, stuck, runners.Items[0].Name, "the set should replace the released runner")
}

func TestIdleRunnerOfTerminatingPodIsReleasedImmediately(t *testing.T) {
	f := newUnrecordedRunnerIDFixture(t, 0)
	deletes := f.recordPodDeletes()
	f.reply = nil
	f.holdPodTerminating(f.pod())

	_, err := f.reconcileRunner()
	require.NoError(t, err)
	require.Equal(t, []int64{unrecordedTestRunnerID}, f.removals)
	runner := f.runner()
	require.NotNil(t, runner)
	require.False(t, runner.DeletionTimestamp.IsZero())

	pod := f.pod()
	_, err = f.reconcileRunner()
	require.NoError(t, err)
	require.Nil(t, f.runner())
	require.Empty(t, f.queue.queued())
	require.True(t, deletes.forceDeleted(pod))
}

func TestDeletedRunnerOfStuckPodIsKeptWhileTheServiceReportsItBusy(t *testing.T) {
	f := newUnrecordedRunnerIDFixture(t, 0)
	deletes := f.recordPodDeletes()
	_, err := f.reconcileRunner()
	require.NoError(t, err)
	f.assignJob()
	f.holdPodTerminating(f.pod())
	require.NoError(t, f.c.Delete(t.Context(), f.runner()))

	result, err := f.reconcileRunner()
	require.NoError(t, err)
	require.Equal(t, busyRunnerRequeueInterval, result.RequeueAfter)
	require.Equal(t, []int64{unrecordedTestRunnerID}, f.removals, "a stuck pod may still be executing a job, the service must be asked")
	require.False(t, deletes.forceDeleted(f.pod()), "the pod of a runner the service reports busy was force deleted")
	require.Empty(t, f.queue.queued())
	runner := f.runner()
	require.NotNil(t, runner)
	require.Contains(t, runner.Finalizers, ephemeralRunnerActionsFinalizerName)
	require.Contains(t, runner.Finalizers, ephemeralRunnerFinalizerName)

	pod := f.pod()
	f.reply = nil
	_, err = f.reconcileRunner()
	require.NoError(t, err)
	require.Nil(t, f.runner())
	require.Empty(t, f.queue.queued(), "the registration is already released")
	require.True(t, deletes.forceDeleted(pod))
}

func TestStuckPodIsNotForceDeletedWithoutAskingTheService(t *testing.T) {
	f := newUnrecordedRunnerIDFixture(t, 0)
	deletes := f.recordPodDeletes()
	_, err := f.reconcileRunner()
	require.NoError(t, err)
	f.assignJob()
	f.holdPodTerminating(f.pod())

	// An earlier pass already released the registration finalizer, so the
	// finalizer has nothing left to go by.
	runner := f.runner()
	released := runner.DeepCopy()
	controllerutil.RemoveFinalizer(released, ephemeralRunnerActionsFinalizerName)
	require.NoError(t, f.c.Patch(t.Context(), released, client.MergeFrom(runner)))
	require.NoError(t, f.c.Delete(t.Context(), f.runner()))

	for range 2 {
		result, err := f.reconcileRunner()
		require.NoError(t, err)
		require.Equal(t, busyRunnerRequeueInterval, result.RequeueAfter)
		require.Empty(t, deletes.deletes, "the pod of a runner the service reports busy was force deleted")
		require.NotNil(t, f.runner())
	}
	require.Equal(t, []int64{unrecordedTestRunnerID, unrecordedTestRunnerID}, f.removals, "cleanup must ask the service before force deleting")

	f.reply = nil
	pod := f.pod()
	_, err = f.reconcileRunner()
	require.NoError(t, err)
	require.Nil(t, f.runner())
	require.True(t, deletes.forceDeleted(pod))
}

func TestStuckPodWithoutRunnerStatusIsNotForceDeletedWhileTheServiceReportsItBusy(t *testing.T) {
	f := newUnrecordedRunnerIDFixture(t, 0)
	deletes := f.recordPodDeletes()
	_, err := f.reconcileRunner()
	require.NoError(t, err)
	f.assignJob()
	f.holdPodTerminating(f.pod())

	// The control plane moves a pod on a lost node to Failed, and the kubelet
	// never got to report the runner container.
	pod := f.pod()
	pod.Status.Phase = corev1.PodFailed
	pod.Status.ContainerStatuses = nil
	require.NoError(t, f.c.Status().Update(t.Context(), pod))
	require.NoError(t, f.c.Delete(t.Context(), f.runner()))

	result, err := f.reconcileRunner()
	require.NoError(t, err)
	require.Equal(t, busyRunnerRequeueInterval, result.RequeueAfter)
	require.False(t, deletes.forceDeleted(pod), "a failed phase is no proof the runner stopped")
	require.NotEmpty(t, f.removals, "the service must be asked")
	require.NotNil(t, f.runner())

	f.reply = nil
	_, err = f.reconcileRunner()
	require.NoError(t, err)
	require.Nil(t, f.runner())
	require.True(t, deletes.forceDeleted(pod))
}

func TestFailedStuckPodWithoutRunnerStatusIsReleasedThroughTheService(t *testing.T) {
	for _, hasJob := range []bool{false, true} {
		t.Run(fmt.Sprintf("job recorded %v", hasJob), func(t *testing.T) {
			f := newUnrecordedRunnerIDFixture(t, 0)
			_, err := f.reconcileRunner()
			require.NoError(t, err)
			if hasJob {
				f.assignJob()
			}
			f.holdPodTerminating(f.pod())
			pod := f.pod()
			pod.Status.Phase = corev1.PodFailed
			pod.Status.ContainerStatuses = nil
			require.NoError(t, f.c.Status().Update(t.Context(), pod))

			result, err := f.reconcileRunner()
			require.NoError(t, err)
			require.Equal(t, busyRunnerRequeueInterval, result.RequeueAfter, "a lost node sends no events, the runner must be checked again")
			require.Equal(t, []int64{unrecordedTestRunnerID}, f.removals)
			require.True(t, f.runner().DeletionTimestamp.IsZero(), "a runner the service reports busy was deleted")

			f.reply = nil
			_, err = f.reconcileRunner()
			require.NoError(t, err)
			require.False(t, f.runner().DeletionTimestamp.IsZero())
		})
	}
}

func TestConfirmedReleaseSurvivesAFailedForceDelete(t *testing.T) {
	f := newUnrecordedRunnerIDFixture(t, 0)
	_, err := f.reconcileRunner()
	require.NoError(t, err)
	f.holdPodTerminating(f.pod())
	f.reply = nil

	failForceDelete := true
	f.runnerController.Client = interceptor.NewClient(f.c, interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			var o client.DeleteOptions
			o.ApplyOptions(opts)
			if _, ok := obj.(*corev1.Pod); ok && o.GracePeriodSeconds != nil && *o.GracePeriodSeconds == 0 && failForceDelete {
				failForceDelete = false
				return errors.New("injected force delete failure")
			}
			return c.Delete(ctx, obj, opts...)
		},
	})
	require.NoError(t, f.c.Delete(t.Context(), f.runner()))

	_, err = f.reconcileRunner()
	require.Error(t, err)
	require.Equal(t, []int64{unrecordedTestRunnerID}, f.removals)
	runner := f.runner()
	require.Equal(t, runnerReleaseStateConfirmed, runner.Annotations[AnnotationKeyRunnerRelease])
	require.NotContains(t, runner.Finalizers, ephemeralRunnerActionsFinalizerName)

	// The service is down for the retry, which must not need it.
	f.reply = errors.New("service unavailable")
	_, err = f.reconcileRunner()
	require.NoError(t, err)
	require.Nil(t, f.runner())
	require.Equal(t, []int64{unrecordedTestRunnerID}, f.removals)
	require.Empty(t, f.queue.queued())
}

func TestCleanupConfirmationSurvivesAFailedForceDelete(t *testing.T) {
	f := newUnrecordedRunnerIDFixture(t, 0)
	_, err := f.reconcileRunner()
	require.NoError(t, err)
	f.holdPodTerminating(f.pod())

	// A failed phase sends the finalizer to the background queue, so only
	// cleanup asks the service before force deleting.
	pod := f.pod()
	pod.Status.Phase = corev1.PodFailed
	pod.Status.ContainerStatuses = nil
	require.NoError(t, f.c.Status().Update(t.Context(), pod))
	f.reply = nil

	failForceDelete := true
	f.runnerController.Client = interceptor.NewClient(f.c, interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			var o client.DeleteOptions
			o.ApplyOptions(opts)
			if _, ok := obj.(*corev1.Pod); ok && o.GracePeriodSeconds != nil && *o.GracePeriodSeconds == 0 && failForceDelete {
				failForceDelete = false
				return errors.New("injected force delete failure")
			}
			return c.Delete(ctx, obj, opts...)
		},
	})
	require.NoError(t, f.c.Delete(t.Context(), f.runner()))

	_, err = f.reconcileRunner()
	require.Error(t, err)
	require.Equal(t, []int64{unrecordedTestRunnerID}, f.removals)
	require.Equal(t, runnerReleaseStateConfirmed, f.runner().Annotations[AnnotationKeyRunnerRelease])

	f.reply = errors.New("service unavailable")
	_, err = f.reconcileRunner()
	require.NoError(t, err)
	require.Nil(t, f.runner())
	require.Equal(t, []int64{unrecordedTestRunnerID}, f.removals, "a confirmed release must not be asked about again")
}

func TestFailedPodInItsGracePeriodIsHandledAsOnMasterAndCheckedAtTheDeadline(t *testing.T) {
	for _, hasJob := range []bool{false, true} {
		t.Run(fmt.Sprintf("job recorded %v", hasJob), func(t *testing.T) {
			f := newUnrecordedRunnerIDFixture(t, 0)
			_, err := f.reconcileRunner()
			require.NoError(t, err)
			if hasJob {
				f.assignJob()
			}
			f.holdPodTerminating(f.pod())
			pod := f.pod()
			pod.Status.Phase = corev1.PodFailed
			pod.Status.ContainerStatuses = nil
			require.NoError(t, f.c.Status().Update(t.Context(), pod))

			// The pod is still in its grace period.
			f.runnerController.Client = interceptor.NewClient(f.c, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if err := c.Get(ctx, key, obj, opts...); err != nil {
						return err
					}
					if pod, ok := obj.(*corev1.Pod); ok && !pod.DeletionTimestamp.IsZero() {
						deadline := metav1.NewTime(time.Now().Add(time.Hour))
						pod.DeletionTimestamp = &deadline
					}
					return nil
				},
			})

			result, err := f.reconcileRunner()
			require.NoError(t, err)
			require.Empty(t, f.removals, "the service must not be asked during the grace period")
			runner := f.runner()
			require.Empty(t, runner.Annotations[AnnotationKeyRunnerRelease])
			if hasJob {
				require.False(t, runner.DeletionTimestamp.IsZero(), "a failed pod of a runner with a job deletes the runner, so the pod is never re-created")
				return
			}
			require.Greater(t, result.RequeueAfter, 59*time.Minute, "a lost node sends no events, the runner must be checked again at the deadline")
			require.NotEmpty(t, runner.Status.Failures)
			require.True(t, runner.DeletionTimestamp.IsZero())
		})
	}
}

func TestRemovalConfirmedForALivePodIsNotAskedAgainWhenThePodGetsStuck(t *testing.T) {
	f := newUnrecordedRunnerIDFixture(t, 0)
	deletes := f.recordPodDeletes()
	_, err := f.reconcileRunner()
	require.NoError(t, err)
	f.holdPodTerminating(f.pod())
	pod := f.pod()
	f.reply = nil

	// The finalizer sees the pod live, and by the time cleanup reads it, it is
	// stuck terminating.
	f.runnerController.APIReader = interceptor.NewClient(f.c, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := c.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			if pod, ok := obj.(*corev1.Pod); ok {
				pod.DeletionTimestamp = nil
			}
			return nil
		},
	})
	require.NoError(t, f.c.Delete(t.Context(), f.runner()))

	_, err = f.reconcileRunner()
	require.NoError(t, err)
	require.Nil(t, f.runner())
	require.Equal(t, []int64{unrecordedTestRunnerID}, f.removals, "an accepted removal must not be asked about again")
	require.True(t, deletes.forceDeleted(pod))
}

func TestReleasedRunnerIsNeverGivenItsPodBack(t *testing.T) {
	f := newUnrecordedRunnerIDFixture(t, 0)
	_, err := f.reconcileRunner()
	require.NoError(t, err)
	f.assignJob()
	f.holdPodTerminating(f.pod())

	failRunnerDelete := false
	var unlockedReleasePatches int
	f.runnerController.Client = interceptor.NewClient(f.c, interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if _, ok := obj.(*v1alpha1.EphemeralRunner); ok {
				data, err := patch.Data(obj)
				require.NoError(t, err)
				if strings.Contains(string(data), AnnotationKeyRunnerRelease) && !strings.Contains(string(data), "resourceVersion") {
					unlockedReleasePatches++
				}
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if _, ok := obj.(*v1alpha1.EphemeralRunner); ok && failRunnerDelete {
				failRunnerDelete = false
				return errors.New("injected delete failure")
			}
			return c.Delete(ctx, obj, opts...)
		},
	})

	// The release is recorded before the service is asked.
	result, err := f.reconcileRunner()
	require.NoError(t, err)
	require.Equal(t, busyRunnerRequeueInterval, result.RequeueAfter)
	require.Equal(t, runnerReleaseStateRequested, f.runner().Annotations[AnnotationKeyRunnerRelease])

	// The pod vanishes, as it does when the Node object is removed.
	pod := f.pod()
	pod.Finalizers = nil
	require.NoError(t, f.c.Update(t.Context(), pod))
	require.Nil(t, f.pod())

	result, err = f.reconcileRunner()
	require.NoError(t, err)
	require.Equal(t, busyRunnerRequeueInterval, result.RequeueAfter)
	require.Nil(t, f.pod(), "a runner being released must not get a new pod")
	require.Equal(t, []int64{unrecordedTestRunnerID, unrecordedTestRunnerID}, f.removals)

	// The service accepts the removal, and deleting the runner fails.
	f.reply = nil
	failRunnerDelete = true
	_, err = f.reconcileRunner()
	require.Error(t, err)
	runner := f.runner()
	require.True(t, runner.DeletionTimestamp.IsZero())
	require.Equal(t, runnerReleaseStateConfirmed, runner.Annotations[AnnotationKeyRunnerRelease])
	require.NotContains(t, runner.Finalizers, ephemeralRunnerActionsFinalizerName)

	// The service is down for the retry, which must not need it.
	f.reply = errors.New("service unavailable")
	for range 2 {
		_, err = f.reconcileRunner()
		require.NoError(t, err)
	}
	require.Nil(t, f.runner())
	require.Nil(t, f.pod())
	require.Len(t, f.removals, 3, "a confirmed release must not be asked about again")
	require.Empty(t, f.queue.queued())
	require.Zero(t, unlockedReleasePatches, "release patches must be guarded by the resource version")
}

func TestRunnerOfTerminatingPodIsLeftAloneUntilItsGracePeriodEnds(t *testing.T) {
	f := newUnrecordedRunnerIDFixture(t, 0)
	f.reply = nil
	pod := f.pod()
	pod.Spec.NodeName = "node"
	deadline := metav1.NewTime(time.Now().Add(time.Hour))
	pod.DeletionTimestamp = &deadline

	result, err := f.runnerController.releaseRunnerOfTerminatingPod(t.Context(), f.runner(), pod, logr.Discard())
	require.NoError(t, err)
	require.Greater(t, result.RequeueAfter, 59*time.Minute, "the runner should be checked again when the grace period ends")
	require.LessOrEqual(t, result.RequeueAfter, time.Hour+podDeletionDeadlineMargin)
	require.Empty(t, f.removals, "the service must not be asked during the grace period")
	require.True(t, f.runner().DeletionTimestamp.IsZero())
}

func TestRunnerFinalizerWaitsForTheGracePeriodThenAsksTheService(t *testing.T) {
	f := newUnrecordedRunnerIDFixture(t, 0)
	deletes := f.recordPodDeletes()
	_, err := f.reconcileRunner()
	require.NoError(t, err)
	f.holdPodTerminating(f.pod())

	// The runner is deleted, by a scale down or by hand, while its pod is
	// still in its grace period.
	require.NoError(t, f.c.Delete(t.Context(), f.runner()))
	deletes.shift = time.Hour
	result, err := f.reconcileRunner()
	require.NoError(t, err)
	require.Greater(t, result.RequeueAfter, 59*time.Minute, "the finalizer should come back when the grace period ends")
	runner := f.runner()
	require.NotNil(t, runner, "the finalizer must stay while the pod is in its grace period")
	require.Contains(t, runner.Finalizers, ephemeralRunnerFinalizerName)
	require.Contains(t, runner.Finalizers, ephemeralRunnerActionsFinalizerName, "the runner may still be executing a job on a lost node")
	require.Empty(t, f.removals, "the service must not be asked while the kubelet may still stop the pod")
	require.Empty(t, f.queue.queued())
	require.Empty(t, deletes.deletes, "a pod in its grace period must not be force deleted")

	// Past the deadline the node is lost, and the runner may still be
	// executing a job there.
	deletes.shift = 0
	result, err = f.reconcileRunner()
	require.NoError(t, err)
	require.Equal(t, busyRunnerRequeueInterval, result.RequeueAfter)
	require.Equal(t, []int64{unrecordedTestRunnerID}, f.removals)
	require.Empty(t, deletes.deletes, "the pod of a runner the service reports busy was force deleted")

	f.reply = nil
	pod := f.pod()
	_, err = f.reconcileRunner()
	require.NoError(t, err)
	require.Nil(t, f.runner())
	require.Empty(t, f.queue.queued(), "the registration is already released")
	require.True(t, deletes.forceDeleted(pod))
}

func TestRunnerLinkedPodsAreForceDeletedPastTheirDeadline(t *testing.T) {
	f := newUnrecordedRunnerIDFixture(t, 0)
	deletes := f.recordPodDeletes()
	ctx := t.Context()

	linked := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      f.runnerKey.Name + "-workflow",
			Namespace: f.runnerKey.Namespace,
			Labels:    map[string]string{"runner-pod": f.runnerKey.Name},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "job", Image: "busybox"}}},
	}
	require.NoError(t, f.c.Create(ctx, linked))
	require.NoError(t, f.c.Get(ctx, client.ObjectKeyFromObject(linked), linked))
	f.holdPodTerminating(linked)

	deletes.shift = time.Hour
	pending, err := f.runnerController.cleanupRunnerLinkedPods(ctx, f.runner(), logr.Discard())
	require.NoError(t, err)
	require.Greater(t, pending, 59*time.Minute)
	require.Empty(t, deletes.deletes)

	deletes.shift = 0
	pending, err = f.runnerController.cleanupRunnerLinkedPods(ctx, f.runner(), logr.Discard())
	require.NoError(t, err)
	require.Zero(t, pending)
	require.True(t, deletes.forceDeleted(linked))
}

func TestFinishedRunnerComesBackToForceDeleteItsPod(t *testing.T) {
	f := newUnrecordedRunnerIDFixture(t, 0)
	// A failed runner's registration is released as the phase is recorded.
	f.reply = nil
	deletes := f.recordPodDeletes()
	_, err := f.reconcileRunner()
	require.NoError(t, err)

	runner := f.runner()
	failed := runner.DeepCopy()
	failed.Status.Phase = v1alpha1.EphemeralRunnerPhaseFailed
	require.NoError(t, f.c.Status().Patch(t.Context(), failed, client.MergeFrom(runner)))
	f.holdPodTerminating(f.pod())

	// A lost node sends no pod events, so only the requeue brings the
	// finished runner back to the pod.
	deletes.shift = time.Hour
	result, err := f.reconcileRunner()
	require.NoError(t, err)
	require.Greater(t, result.RequeueAfter, 59*time.Minute)
	require.Empty(t, deletes.deletes)

	deletes.shift = 0
	pod := f.pod()
	_, err = f.reconcileRunner()
	require.NoError(t, err)
	require.True(t, deletes.forceDeleted(pod))
}

func TestRunnerFinalizerHoldingForItsPodDoesNotQueueARemovedRegistration(t *testing.T) {
	f := newUnrecordedRunnerIDFixture(t, 0)
	dropPodDeletionDeadlineMargin(t)
	deletes := f.recordPodDeletes()
	_, err := f.reconcileRunner()
	require.NoError(t, err)

	// A live pod on a node, so its graceful delete is not confirmed at once.
	pod := f.pod()
	pod.Spec.NodeName = "node"
	pod.Finalizers = append(pod.Finalizers, "test.actions.github.com/kubelet")
	require.NoError(t, f.c.Update(t.Context(), pod))

	f.reply = nil
	require.NoError(t, f.c.Delete(t.Context(), f.runner()))
	result, err := f.reconcileRunner()
	require.NoError(t, err)
	require.Positive(t, result.RequeueAfter, "the finalizer should wait for the pod")
	require.Equal(t, []int64{unrecordedTestRunnerID}, f.removals, "a live pod's runner is removed synchronously")
	runner := f.runner()
	require.NotNil(t, runner)
	require.NotContains(t, runner.Finalizers, ephemeralRunnerActionsFinalizerName, "the removed registration should be persisted while holding for the pod")

	pod = f.pod()
	_, err = f.reconcileRunner()
	require.NoError(t, err)
	require.Nil(t, f.runner())
	require.Empty(t, f.queue.queued(), "a registration removed synchronously must not be queued again")
	require.Equal(t, []int64{unrecordedTestRunnerID}, f.removals, "a confirmed removal must not be asked about again")
	require.True(t, deletes.forceDeleted(pod))
}

func TestCrashedRunnerOfTerminatingPodComesBackToForceDeleteIt(t *testing.T) {
	f := newUnrecordedRunnerIDFixture(t, 0)
	deletes := f.recordPodDeletes()
	_, err := f.reconcileRunner()
	require.NoError(t, err)

	// The runner crashed while a sidecar kept the pod running, and the node
	// was lost while the pod was being deleted.
	pod := f.pod()
	pod.Status.ContainerStatuses[0].State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1}}
	require.NoError(t, f.c.Status().Update(t.Context(), pod))
	f.holdPodTerminating(f.pod())

	deletes.shift = time.Hour
	result, err := f.reconcileRunner()
	require.NoError(t, err)
	require.Greater(t, result.RequeueAfter, 59*time.Minute, "a lost node sends no events, the runner must come back at the deadline")
	require.Empty(t, deletes.deletes)

	deletes.shift = 0
	runner := f.runner()
	expired := runner.DeepCopy()
	expired.Status.Failures = nil
	require.NoError(t, f.c.Status().Patch(t.Context(), expired, client.MergeFrom(runner)), "skip the failure backoff")
	pod = f.pod()
	_, err = f.reconcileRunner()
	require.NoError(t, err)
	require.True(t, deletes.forceDeleted(pod))
	require.Empty(t, f.removals, "a crashed runner without a job keeps its registration for the next pod")
}

func TestRunnerThatNeverStartedOnALostNodeIsReleased(t *testing.T) {
	f := newUnrecordedRunnerIDFixture(t, 0)
	f.reply = nil

	// The runner ID is not recorded and the runner container never reported.
	pod := f.pod()
	pod.Status.Phase = corev1.PodPending
	pod.Status.ContainerStatuses = nil
	require.NoError(t, f.c.Status().Update(t.Context(), pod))
	f.holdPodTerminating(f.pod())
	require.Zero(t, f.runner().Status.RunnerID)

	_, err := f.reconcileRunner()
	require.NoError(t, err)
	require.Equal(t, []int64{unrecordedTestRunnerID}, f.removals, "the runner ID is recovered from the jitconfig secret")
	require.False(t, f.runner().DeletionTimestamp.IsZero())
}

func TestRunnerOfUnboundTerminatingPodIsNotReleased(t *testing.T) {
	f := newUnrecordedRunnerIDFixture(t, 0)
	dropPodDeletionDeadlineMargin(t)
	f.reply = nil
	_, err := f.reconcileRunner()
	require.NoError(t, err)

	// Only a finalizer, not a kubelet, can keep an unbound pod in the API.
	pod := f.pod()
	pod.Finalizers = append(pod.Finalizers, "example.com/foreign")
	require.NoError(t, f.c.Update(t.Context(), pod))
	require.NoError(t, f.c.Delete(t.Context(), pod))

	_, err = f.reconcileRunner()
	require.NoError(t, err)
	require.Empty(t, f.removals)
	require.True(t, f.runner().DeletionTimestamp.IsZero())
}

func TestRunnerFinalizerWaitsForContainerHookPods(t *testing.T) {
	f := newUnrecordedRunnerIDFixture(t, 0)
	f.reply = nil
	deletes := f.recordPodDeletes()
	ctx := t.Context()
	_, err := f.reconcileRunner()
	require.NoError(t, err)

	runner := f.runner()
	runner.Spec.Spec.Containers[0].Env = append(runner.Spec.Spec.Containers[0].Env, corev1.EnvVar{Name: "ACTIONS_RUNNER_CONTAINER_HOOKS", Value: "/hooks/index.js"})
	require.NoError(t, f.c.Update(ctx, runner))
	linked := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      f.runnerKey.Name + "-workflow",
			Namespace: f.runnerKey.Namespace,
			Labels:    map[string]string{"runner-pod": f.runnerKey.Name},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "job", Image: "busybox"}}},
	}
	require.NoError(t, f.c.Create(ctx, linked))
	require.NoError(t, f.c.Get(ctx, client.ObjectKeyFromObject(linked), linked))
	f.holdPodTerminating(linked)

	require.NoError(t, f.c.Delete(ctx, f.runner()))
	deletes.shift = time.Hour
	result, err := f.reconcileRunner()
	require.NoError(t, err)
	require.Greater(t, result.RequeueAfter, 59*time.Minute)
	require.NotNil(t, f.runner(), "the finalizer must stay while a workflow pod is in its grace period")

	deletes.shift = 0
	_, err = f.reconcileRunner()
	require.NoError(t, err)
	require.Nil(t, f.runner())
	require.True(t, deletes.forceDeleted(linked), "workflow pods have no owner, they must not be left hanging")
}

func TestSetReplacesRunnerHeldOnlyForItsPod(t *testing.T) {
	for _, tc := range []struct {
		name     string
		reply    error
		replaced bool
	}{
		{name: "registration released", reply: nil, replaced: true},
		{name: "runner still busy", reply: errUnrecordedTestJobStillRunning, replaced: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newUnrecordedRunnerIDFixture(t, 0)
			_, err := f.reconcileRunner()
			require.NoError(t, err)

			// A live pod on a node, so its graceful delete is not confirmed at once.
			pod := f.pod()
			pod.Spec.NodeName = "node"
			pod.Finalizers = append(pod.Finalizers, "test.actions.github.com/kubelet")
			require.NoError(t, f.c.Update(t.Context(), pod))

			f.reply = tc.reply
			require.NoError(t, f.c.Delete(t.Context(), f.runner()))
			result, err := f.reconcileRunner()
			require.NoError(t, err)
			require.Positive(t, result.RequeueAfter)
			require.NotNil(t, f.runner(), "the runner should be held")

			// The listener publishes its next desired state.
			set := new(v1alpha1.EphemeralRunnerSet)
			require.NoError(t, f.c.Get(t.Context(), client.ObjectKeyFromObject(f.set), set))
			set.Spec.PatchID++
			require.NoError(t, f.c.Update(t.Context(), set))

			_, err = f.reconcileSet()
			require.NoError(t, err)
			var runners v1alpha1.EphemeralRunnerList
			require.NoError(t, f.c.List(t.Context(), &runners, client.InNamespace(f.set.Namespace)))
			if tc.replaced {
				require.Len(t, runners.Items, 2, "a runner that released its registration should be replaced while its pod shuts down")
			} else {
				require.Len(t, runners.Items, 1, "a runner that still holds its registration must keep its place")
			}
		})
	}
}

func TestRunnerOfLivePodIsNotRemovedFromTheService(t *testing.T) {
	f := newUnrecordedRunnerIDFixture(t, 0)
	f.reply = nil

	for range 2 {
		result, err := f.reconcileRunner()
		require.NoError(t, err)
		require.Zero(t, result.RequeueAfter)
	}
	require.Empty(t, f.removals)
	require.True(t, f.runner().DeletionTimestamp.IsZero())
	f.requirePodKept()
}

func TestStuckPodOfAStoppedRunnerIsForceDeletedWithoutAskingTheService(t *testing.T) {
	f := newUnrecordedRunnerIDFixture(t, 0)
	deletes := f.recordPodDeletes()
	_, err := f.reconcileRunner()
	require.NoError(t, err)

	// The runner container reported that it stopped before the node was lost.
	pod := f.pod()
	pod.Status.Phase = corev1.PodFailed
	pod.Status.ContainerStatuses[0].State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1}}
	require.NoError(t, f.c.Status().Update(t.Context(), pod))
	f.holdPodTerminating(f.pod())
	require.NoError(t, f.c.Delete(t.Context(), f.runner()))

	// The service would report the runner busy if it were asked.
	pod = f.pod()
	_, err = f.reconcileRunner()
	require.NoError(t, err)
	require.Empty(t, f.removals, "a runner that reported stopping has nothing for the service to confirm")
	require.True(t, deletes.forceDeleted(pod))
}
