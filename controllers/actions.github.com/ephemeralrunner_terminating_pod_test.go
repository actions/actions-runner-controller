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
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// holdPodTerminating binds the runner pod to a node, deletes it gracefully and
// keeps it in the API, as a kubelet does during the grace period, or forever on
// a lost node.
func (f *unrecordedRunnerIDFixture) holdPodTerminating() {
	ctx := f.t.Context()
	pod := f.pod()
	pod.UID = "runner-pod-uid"
	pod.Spec.NodeName = "lost-node"
	pod.Finalizers = append(pod.Finalizers, "test.actions.github.com/kubelet")
	require.NoError(f.t, f.c.Update(ctx, pod))
	require.NoError(f.t, f.c.Delete(ctx, pod))
	require.False(f.t, f.pod().DeletionTimestamp.IsZero())
}

// recordForceDeletes returns the names of the pods the runner controller
// deletes with no grace period, pinned to their UID. The fake API server keeps
// a pod with a finalizer whatever the grace period, so the delete is recorded.
func (f *unrecordedRunnerIDFixture) recordForceDeletes() *[]string {
	var names []string
	f.runnerController.Client = interceptor.NewClient(f.c, interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			var o client.DeleteOptions
			o.ApplyOptions(opts)
			forced := o.GracePeriodSeconds != nil && *o.GracePeriodSeconds == 0
			pinned := obj.GetUID() == "" || o.Preconditions != nil && o.Preconditions.UID != nil && *o.Preconditions.UID == obj.GetUID()
			if forced && pinned {
				names = append(names, obj.GetName())
			}
			return c.Delete(ctx, obj, opts...)
		},
	})
	return &names
}

func (f *unrecordedRunnerIDFixture) assignJob() {
	runner := f.runner()
	assigned := runner.DeepCopy()
	assigned.Status.JobID = "job-1"
	assigned.Status.WorkflowRunID = 1
	require.NoError(f.t, f.c.Status().Patch(f.t.Context(), assigned, client.MergeFrom(runner)))
}

func TestRunnerOfTerminatingPodIsKeptWhileTheServiceReportsItBusy(t *testing.T) {
	f := newUnrecordedRunnerIDFixture(t, 0)
	forced := f.recordForceDeletes()
	_, err := f.reconcileRunner()
	require.NoError(t, err)
	f.assignJob()
	f.holdPodTerminating()

	result, err := f.reconcileRunner()
	require.NoError(t, err)
	require.Equal(t, busyRunnerRequeueInterval, result.RequeueAfter, "a terminating pod sends no more events, the runner must be checked again")
	require.Equal(t, []int64{unrecordedTestRunnerID}, f.removals)
	runner := f.runner()
	require.True(t, runner.DeletionTimestamp.IsZero(), "a runner the service reports busy was deleted")
	require.Equal(t, v1alpha1.EphemeralRunnerPhaseRunning, runner.Status.Phase)

	// The service fails the job of a runner on a lost node, and then accepts
	// the removal.
	f.reply = nil
	_, err = f.reconcileRunner()
	require.NoError(t, err)
	runner = f.runner()
	require.NotNil(t, runner)
	require.False(t, runner.DeletionTimestamp.IsZero(), "a runner removed from the service was kept")
	require.NotContains(t, runner.Finalizers, ephemeralRunnerActionsFinalizerName)

	_, err = f.reconcileRunner()
	require.NoError(t, err)
	require.Nil(t, f.runner())
	require.Empty(t, f.queue.queued(), "the registration is already released")
	require.Equal(t, []int64{unrecordedTestRunnerID, unrecordedTestRunnerID}, f.removals, "a confirmed release must not be asked about again")
	require.Equal(t, []string{f.runnerKey.Name}, *forced, "the pod past its deadline must be force deleted, not left hanging")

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
	forced := f.recordForceDeletes()
	f.reply = nil
	f.holdPodTerminating()

	_, err := f.reconcileRunner()
	require.NoError(t, err)
	require.Equal(t, []int64{unrecordedTestRunnerID}, f.removals)
	runner := f.runner()
	require.NotNil(t, runner)
	require.False(t, runner.DeletionTimestamp.IsZero())

	_, err = f.reconcileRunner()
	require.NoError(t, err)
	require.Nil(t, f.runner())
	require.Empty(t, f.queue.queued())
	require.Equal(t, []string{f.runnerKey.Name}, *forced)
}

func TestDeletedRunnerOfStuckPodIsKeptWhileTheServiceReportsItBusy(t *testing.T) {
	f := newUnrecordedRunnerIDFixture(t, 0)
	forced := f.recordForceDeletes()
	_, err := f.reconcileRunner()
	require.NoError(t, err)
	f.assignJob()
	f.holdPodTerminating()
	require.NoError(t, f.c.Delete(t.Context(), f.runner()))

	result, err := f.reconcileRunner()
	require.NoError(t, err)
	require.Equal(t, busyRunnerRequeueInterval, result.RequeueAfter)
	require.Equal(t, []int64{unrecordedTestRunnerID}, f.removals, "a stuck pod may still be executing a job, the service must be asked")
	require.Empty(t, *forced, "the pod of a runner the service reports busy was force deleted")
	require.Empty(t, f.queue.queued())
	runner := f.runner()
	require.NotNil(t, runner)
	require.Contains(t, runner.Finalizers, ephemeralRunnerActionsFinalizerName)
	require.Contains(t, runner.Finalizers, ephemeralRunnerFinalizerName)

	f.reply = nil
	_, err = f.reconcileRunner()
	require.NoError(t, err)
	require.Nil(t, f.runner())
	require.Empty(t, f.queue.queued(), "the registration is already released")
	require.Equal(t, []string{f.runnerKey.Name}, *forced)
}

func TestStuckPodIsNotForceDeletedWhenItsDeadlinePassesAfterTheFinalizerCheck(t *testing.T) {
	f := newUnrecordedRunnerIDFixture(t, 0)
	forced := f.recordForceDeletes()
	_, err := f.reconcileRunner()
	require.NoError(t, err)
	f.assignJob()
	f.holdPodTerminating()

	// The finalizer reads the pod while it is still in its grace period, and
	// the deadline passes before cleanup reads it again.
	f.runnerController.APIReader = interceptor.NewClient(f.c, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := c.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			if pod, ok := obj.(*corev1.Pod); ok && !pod.DeletionTimestamp.IsZero() {
				deadline := metav1.NewTime(time.Now().Add(time.Minute))
				pod.DeletionTimestamp = &deadline
			}
			return nil
		},
	})
	require.NoError(t, f.c.Delete(t.Context(), f.runner()))

	result, err := f.reconcileRunner()
	require.NoError(t, err)
	require.Equal(t, busyRunnerRequeueInterval, result.RequeueAfter)
	require.Len(t, f.queue.queued(), 1, "the finalizer saw a pod in its grace period and queued the removal")
	require.Equal(t, []int64{unrecordedTestRunnerID}, f.removals, "cleanup must ask the service before force deleting")
	require.Empty(t, *forced, "the pod of a runner the service reports busy was force deleted")
	runner := f.runner()
	require.NotNil(t, runner)
	require.NotContains(t, runner.Finalizers, ephemeralRunnerActionsFinalizerName)

	// A retry no longer has the registration finalizer to go by.
	_, err = f.reconcileRunner()
	require.NoError(t, err)
	require.Empty(t, *forced, "a retry force deleted the pod of a busy runner")
	require.NotNil(t, f.runner())

	f.reply = nil
	_, err = f.reconcileRunner()
	require.NoError(t, err)
	require.Nil(t, f.runner())
	require.Equal(t, []string{f.runnerKey.Name}, *forced)
}

func TestStuckPodWithoutRunnerStatusIsNotForceDeletedWhileTheServiceReportsItBusy(t *testing.T) {
	f := newUnrecordedRunnerIDFixture(t, 0)
	forced := f.recordForceDeletes()
	_, err := f.reconcileRunner()
	require.NoError(t, err)
	f.assignJob()
	f.holdPodTerminating()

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
	require.Empty(t, *forced, "a failed phase is no proof the runner stopped")
	require.NotEmpty(t, f.removals, "the service must be asked")
	require.NotNil(t, f.runner())

	f.reply = nil
	_, err = f.reconcileRunner()
	require.NoError(t, err)
	require.Nil(t, f.runner())
	require.Equal(t, []string{f.runnerKey.Name}, *forced)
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
			f.holdPodTerminating()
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
	f.holdPodTerminating()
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
	f.holdPodTerminating()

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
			f.holdPodTerminating()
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
	forced := f.recordForceDeletes()
	_, err := f.reconcileRunner()
	require.NoError(t, err)
	f.holdPodTerminating()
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
	require.Equal(t, []string{f.runnerKey.Name}, *forced)
}

func TestReleasedRunnerIsNeverGivenItsPodBack(t *testing.T) {
	f := newUnrecordedRunnerIDFixture(t, 0)
	_, err := f.reconcileRunner()
	require.NoError(t, err)
	f.assignJob()
	f.holdPodTerminating()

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
	require.LessOrEqual(t, result.RequeueAfter, time.Hour)
	require.Empty(t, f.removals, "the service must not be asked during the grace period")
	require.True(t, f.runner().DeletionTimestamp.IsZero())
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
