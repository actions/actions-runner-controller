package actionsgithubcom

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/actions/actions-runner-controller/apis/actions.github.com/v1alpha1"
	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

// holdPodTerminating binds the runner pod to a node, deletes it gracefully and
// keeps it in the API, as a kubelet does during the grace period, or forever on
// a lost node. The fake API server puts the deadline at the time of deletion,
// so the clock skew margin is dropped to put the pod past it.
func (f *unrecordedRunnerIDFixture) holdPodTerminating() {
	f.holdBoundPodTerminating(f.pod())
}

func (f *unrecordedRunnerIDFixture) holdBoundPodTerminating(pod *corev1.Pod) {
	margin := podDeletionDeadlineMargin
	podDeletionDeadlineMargin = 0
	f.t.Cleanup(func() { podDeletionDeadlineMargin = margin })

	ctx := f.t.Context()
	pod.UID = "runner-pod-uid"
	pod.Spec.NodeName = "lost-node"
	pod.Finalizers = append(pod.Finalizers, "test.actions.github.com/kubelet")
	require.NoError(f.t, f.c.Update(ctx, pod))
	require.NoError(f.t, f.c.Delete(ctx, pod))
}

// recordForceDeletes counts the pod deletes the runner controller makes with
// no grace period, pinned to the pod's UID, failing the first failures of them.
// The fake API server keeps a pod with a finalizer whatever the grace period.
func (f *unrecordedRunnerIDFixture) recordForceDeletes(failures int) *int {
	var forced int
	f.runnerController.Client = interceptor.NewClient(f.c, interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			var o client.DeleteOptions
			o.ApplyOptions(opts)
			if _, ok := obj.(*corev1.Pod); ok && o.GracePeriodSeconds != nil && *o.GracePeriodSeconds == 0 {
				require.Equal(f.t, obj.GetUID(), *o.Preconditions.UID)
				if failures > 0 {
					failures--
					return errors.New("injected force delete failure")
				}
				forced++
			}
			return c.Delete(ctx, obj, opts...)
		},
	})
	return &forced
}

func TestRunnerOfStuckPodIsKeptUntilTheServiceReleasesIt(t *testing.T) {
	for name, lostStatus := range map[string]bool{"last status running": false, "failed without status": true} {
		t.Run(name, func(t *testing.T) {
			f := newUnrecordedRunnerIDFixture(t, 0)
			forced := f.recordForceDeletes(0)
			_, err := f.reconcileRunner()
			require.NoError(t, err)
			runner := f.runner()
			assigned := runner.DeepCopy()
			assigned.Status.JobID = "job-1"
			require.NoError(t, f.c.Status().Patch(t.Context(), assigned, client.MergeFrom(runner)))
			f.holdPodTerminating()
			if lostStatus {
				// The control plane fails a pod on a lost node without its
				// containers ever reporting.
				pod := f.pod()
				pod.Status.Phase = corev1.PodFailed
				pod.Status.ContainerStatuses = nil
				require.NoError(t, f.c.Status().Update(t.Context(), pod))
			}

			_, err = f.reconcileRunner()
			require.NoError(t, err)
			require.False(t, f.runner().DeletionTimestamp.IsZero(), "the runner of a stuck pod should be deleted")

			result, err := f.reconcileRunner()
			require.NoError(t, err)
			require.Equal(t, busyRunnerRequeueInterval, result.RequeueAfter, "a lost node sends no events, the runner must be checked again")
			require.Equal(t, []int64{unrecordedTestRunnerID}, f.removals)
			require.NotNil(t, f.runner(), "a runner the service reports busy must be kept")
			require.Zero(t, *forced, "the pod of a runner the service reports busy must not be force deleted")

			// The service fails the job of the lost runner.
			f.reply = nil
			_, err = f.reconcileRunner()
			require.NoError(t, err)
			require.Nil(t, f.runner())
			require.Equal(t, 1, *forced, "the pod past its deadline must not be left hanging")
			require.Empty(t, f.queue.queued(), "the registration is already released")

			_, err = f.reconcileSet()
			require.NoError(t, err)
			var runners v1alpha1.EphemeralRunnerList
			require.NoError(t, f.c.List(t.Context(), &runners, client.InNamespace(f.set.Namespace)))
			require.Len(t, runners.Items, 1)
			require.NotEqual(t, f.runnerKey.Name, runners.Items[0].Name, "the set should replace the released runner")
		})
	}
}

func TestConfirmedReleaseSurvivesAFailedForceDelete(t *testing.T) {
	f := newUnrecordedRunnerIDFixture(t, 0)
	forced := f.recordForceDeletes(1)
	_, err := f.reconcileRunner()
	require.NoError(t, err)
	f.holdPodTerminating()
	f.reply = nil
	require.NoError(t, f.c.Delete(t.Context(), f.runner()))

	_, err = f.reconcileRunner()
	require.Error(t, err)
	require.NotContains(t, f.runner().Finalizers, ephemeralRunnerActionsFinalizerName)

	_, err = f.reconcileRunner()
	require.NoError(t, err)
	require.Nil(t, f.runner())
	require.Equal(t, 1, *forced)
	require.Equal(t, []int64{unrecordedTestRunnerID}, f.removals)
	require.Empty(t, f.queue.queued())
}

func TestSetReplacesRunnerWaitingOnlyForPodCleanup(t *testing.T) {
	for _, name := range []string{"released", "busy", "queued"} {
		t.Run(name, func(t *testing.T) {
			f := newUnrecordedRunnerIDFixture(t, 0)
			_, err := f.reconcileRunner()
			require.NoError(t, err)
			pod := f.pod()
			pod.UID = "runner-pod-uid"
			pod.Spec.NodeName = "node"
			pod.Finalizers = append(pod.Finalizers, "test.actions.github.com/kubelet")
			require.NoError(t, f.c.Update(t.Context(), pod))

			if name == "released" {
				f.reply = nil
			}
			require.NoError(t, f.c.Delete(t.Context(), f.runner()))
			result, err := f.reconcileRunner()
			require.NoError(t, err)
			require.Positive(t, result.RequeueAfter)
			require.Contains(t, f.runner().Finalizers, ephemeralRunnerFinalizerName)

			if name == "queued" {
				runner := f.runner()
				controllerutil.RemoveFinalizer(runner, ephemeralRunnerActionsFinalizerName)
				require.NoError(t, f.c.Update(t.Context(), runner))
			}
			require.Equal(t, "1", f.runner().Annotations[AnnotationKeyPatchID])
			_, err = f.reconcileSet()
			require.NoError(t, err)
			var runners v1alpha1.EphemeralRunnerList
			require.NoError(t, f.c.List(t.Context(), &runners, client.InNamespace(f.set.Namespace)))
			if name == "released" {
				require.Len(t, runners.Items, 2)
			} else {
				require.Len(t, runners.Items, 1)
			}
		})
	}
}

func TestRunnerLinkedPodCleanupWaitsForDeadline(t *testing.T) {
	f := newUnrecordedRunnerIDFixture(t, 0)
	forced := f.recordForceDeletes(0)
	ctx := t.Context()
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: "workflow", Namespace: f.runnerKey.Namespace,
		Labels: map[string]string{"runner-pod": f.runnerKey.Name},
	}}
	require.NoError(t, f.c.Create(ctx, pod))
	f.holdBoundPodTerminating(pod)
	podDeletionDeadlineMargin = time.Hour

	wait, err := f.runnerController.cleanupRunnerLinkedPods(ctx, f.runner(), logr.Discard())
	require.NoError(t, err)
	require.Equal(t, podDeletionRecheckInterval, wait)
	require.Zero(t, *forced)

	podDeletionDeadlineMargin = 0
	wait, err = f.runnerController.cleanupRunnerLinkedPods(ctx, f.runner(), logr.Discard())
	require.NoError(t, err)
	require.Zero(t, wait)
	require.Equal(t, 1, *forced)
}

func TestRunnerLinkedPodRequeuesWhenBoundDuringDelete(t *testing.T) {
	f := newUnrecordedRunnerIDFixture(t, 0)
	ctx := t.Context()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "workflow", Namespace: f.runnerKey.Namespace,
			Labels: map[string]string{"runner-pod": f.runnerKey.Name},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "job", Image: "busybox"}}},
	}
	require.NoError(t, f.c.Create(ctx, pod))
	f.runnerController.Client = interceptor.NewClient(f.c, interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			current := new(corev1.Pod)
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(obj), current))
			current.Spec.NodeName = "node"
			current.Finalizers = append(current.Finalizers, "test.actions.github.com/kubelet")
			require.NoError(t, c.Update(ctx, current))
			return c.Delete(ctx, current, opts...)
		},
	})
	wait, err := f.runnerController.cleanupRunnerLinkedPods(ctx, f.runner(), logr.Discard())
	require.NoError(t, err)
	require.Equal(t, podDeletionRecheckInterval, wait)
	require.NoError(t, f.c.Get(ctx, client.ObjectKeyFromObject(pod), pod))
	require.False(t, pod.DeletionTimestamp.IsZero())
}

func TestCrashedAndFinishedRunnerPodsAreRecheckedAtDeadline(t *testing.T) {
	for _, finished := range []bool{false, true} {
		name := "crashed"
		if finished {
			name = "finished"
		}
		t.Run(name, func(t *testing.T) {
			f := newUnrecordedRunnerIDFixture(t, 0)
			forced := f.recordForceDeletes(0)
			_, err := f.reconcileRunner()
			require.NoError(t, err)
			pod := f.pod()
			pod.Status.ContainerStatuses[0].State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1}}
			require.NoError(t, f.c.Status().Update(t.Context(), pod))
			if finished {
				runner := f.runner()
				runner.Status.Phase = v1alpha1.EphemeralRunnerPhaseFailed
				require.NoError(t, f.c.Status().Update(t.Context(), runner))
			}
			f.holdPodTerminating()
			podDeletionDeadlineMargin = time.Hour
			result, err := f.reconcileRunner()
			require.NoError(t, err)
			require.Greater(t, result.RequeueAfter, 59*time.Minute)
			require.Zero(t, *forced)

			podDeletionDeadlineMargin = 0
			runner := f.runner()
			runner.Status.Failures = nil
			require.NoError(t, f.c.Status().Update(t.Context(), runner))
			_, err = f.reconcileRunner()
			require.NoError(t, err)
			require.Equal(t, 1, *forced)
			require.Empty(t, f.removals)
		})
	}
}

func TestRunnerOfTerminatingPodIsCheckedAgainWhenItsGracePeriodEnds(t *testing.T) {
	for name, phase := range map[string]corev1.PodPhase{"running": "", "pending without status": corev1.PodPending, "failed without status": corev1.PodFailed} {
		t.Run(name, func(t *testing.T) {
			f := newUnrecordedRunnerIDFixture(t, 0)
			_, err := f.reconcileRunner()
			require.NoError(t, err)
			f.holdPodTerminating()
			if phase != "" {
				pod := f.pod()
				pod.Status.Phase = phase
				pod.Status.ContainerStatuses = nil
				require.NoError(t, f.c.Status().Update(t.Context(), pod))
			}
			f.runnerController.Client = interceptor.NewClient(f.c, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if err := c.Get(ctx, key, obj, opts...); err != nil {
						return err
					}
					if pod, ok := obj.(*corev1.Pod); ok {
						deadline := metav1.NewTime(time.Now().Add(time.Hour))
						pod.DeletionTimestamp = &deadline
					}
					return nil
				},
			})

			result, err := f.reconcileRunner()
			require.NoError(t, err)
			require.Greater(t, result.RequeueAfter, 59*time.Minute, "a lost node sends no events, the runner must be checked again at the deadline")
			require.True(t, f.runner().DeletionTimestamp.IsZero(), "the runner must be left alone during the grace period")
			require.Empty(t, f.removals)
		})
	}
}

func TestFailedForceDeleteRetriesEvenWhenCacheMissesPod(t *testing.T) {
	f := newUnrecordedRunnerIDFixture(t, 0)
	_, err := f.reconcileRunner()
	require.NoError(t, err)
	f.holdPodTerminating()
	f.reply = nil
	require.NoError(t, f.c.Delete(t.Context(), f.runner()))

	var forced int
	fail := true
	f.runnerController.Client = interceptor.NewClient(f.c, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*corev1.Pod); ok {
				return kerrors.NewNotFound(corev1.Resource("pods"), key.Name)
			}
			return c.Get(ctx, key, obj, opts...)
		},
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			var o client.DeleteOptions
			o.ApplyOptions(opts)
			if o.GracePeriodSeconds != nil && *o.GracePeriodSeconds == 0 && *o.Preconditions.UID == "runner-pod-uid" {
				if fail {
					fail = false
					return errors.New("injected force delete failure")
				}
				forced++
			}
			return c.Delete(ctx, obj, opts...)
		},
	})

	_, err = f.reconcileRunner()
	require.Error(t, err)
	require.NotNil(t, f.runner())
	_, err = f.reconcileRunner()
	require.NoError(t, err)
	require.Nil(t, f.runner())
	require.Equal(t, 1, forced, "the pod checked through the API must be force deleted, whatever the cache shows")
	require.Equal(t, []int64{unrecordedTestRunnerID}, f.removals)
}

func TestRunnerOfZeroGracePodChecksActionsWithoutDeletingPod(t *testing.T) {
	f := newUnrecordedRunnerIDFixture(t, 0)
	forced := f.recordForceDeletes(0)
	_, err := f.reconcileRunner()
	require.NoError(t, err)
	f.holdPodTerminating()
	pod := f.pod()
	var zero int64
	pod.DeletionGracePeriodSeconds = &zero
	require.NoError(t, f.c.Update(t.Context(), pod))

	podDeletionDeadlineMargin = time.Hour
	result, err := f.reconcileRunner()
	require.NoError(t, err)
	require.Positive(t, result.RequeueAfter)
	require.True(t, f.runner().DeletionTimestamp.IsZero())

	podDeletionDeadlineMargin = 0
	_, err = f.reconcileRunner()
	require.NoError(t, err)
	require.False(t, f.runner().DeletionTimestamp.IsZero())
	result, err = f.reconcileRunner()
	require.NoError(t, err)
	require.Equal(t, busyRunnerRequeueInterval, result.RequeueAfter)
	require.Contains(t, f.runner().Finalizers, ephemeralRunnerActionsFinalizerName)
	require.Empty(t, f.queue.queued())
	f.reply = nil
	_, err = f.reconcileRunner()
	require.NoError(t, err)
	require.Nil(t, f.runner())
	require.Zero(t, *forced)
	require.Equal(t, pod.Finalizers, f.pod().Finalizers)
}

func TestCleanupRetrySkipsReplacementRunnerPod(t *testing.T) {
	for _, state := range []string{"live", "overdue"} {
		t.Run(state, func(t *testing.T) {
			f := newUnrecordedRunnerIDFixture(t, 0)
			f.recordForceDeletes(1)
			_, err := f.reconcileRunner()
			require.NoError(t, err)
			f.holdPodTerminating()
			f.reply = nil
			require.NoError(t, f.c.Delete(t.Context(), f.runner()))
			_, err = f.reconcileRunner()
			require.Error(t, err)

			pod := f.pod()
			pod.UID = "replacement"
			require.NoError(t, f.c.Update(t.Context(), pod))
			var deletes int
			podClient := interceptor.NewClient(f.c, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					err := c.Get(ctx, key, obj, opts...)
					if pod, ok := obj.(*corev1.Pod); ok && state == "live" {
						pod.DeletionTimestamp = nil
					}
					return err
				},
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					if _, ok := obj.(*corev1.Pod); ok {
						deletes++
					}
					return c.Delete(ctx, obj, opts...)
				},
			})
			f.runnerController.Client = podClient
			f.runnerController.APIReader = podClient
			_, err = f.reconcileRunner()
			require.NoError(t, err)
			require.Nil(t, f.runner())
			require.Zero(t, deletes)
			require.Equal(t, []int64{unrecordedTestRunnerID}, f.removals)
		})
	}
}

func TestRunnerOfPodJustPastItsDeadlineIsGivenTheClockSkewMargin(t *testing.T) {
	f := newUnrecordedRunnerIDFixture(t, 0)
	_, err := f.reconcileRunner()
	require.NoError(t, err)
	f.holdPodTerminating()
	podDeletionDeadlineMargin = time.Minute
	deadline := f.pod().DeletionTimestamp.Add(podDeletionDeadlineMargin)

	before := time.Now()
	result, err := f.reconcileRunner()
	after := time.Now()
	require.NoError(t, err)
	require.GreaterOrEqual(t, result.RequeueAfter, deadline.Sub(after), "the runner must be checked again once the margin has passed")
	require.LessOrEqual(t, result.RequeueAfter, deadline.Sub(before))
	require.True(t, f.runner().DeletionTimestamp.IsZero())
	require.Empty(t, f.removals)
}

func TestCleanupDoesNotDeleteAReplacementOfTheStuckPod(t *testing.T) {
	for name, gone := range map[string]error{
		"conflict":  kerrors.NewConflict(corev1.Resource("pods"), "runner", errors.New("uid mismatch")),
		"not found": kerrors.NewNotFound(corev1.Resource("pods"), "runner"),
	} {
		t.Run(name, func(t *testing.T) {
			f := newUnrecordedRunnerIDFixture(t, 0)
			_, err := f.reconcileRunner()
			require.NoError(t, err)
			f.holdPodTerminating()
			f.reply = nil
			require.NoError(t, f.c.Delete(t.Context(), f.runner()))

			// The checked pod is gone by the time it is force deleted, and the
			// cache shows a live pod by the same name.
			var otherDeletes int
			f.runnerController.Client = interceptor.NewClient(f.c, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if err := c.Get(ctx, key, obj, opts...); err != nil {
						return err
					}
					if pod, ok := obj.(*corev1.Pod); ok {
						pod.UID = "replacement-pod-uid"
						pod.DeletionTimestamp = nil
					}
					return nil
				},
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					if _, ok := obj.(*corev1.Pod); !ok {
						return c.Delete(ctx, obj, opts...)
					}
					var o client.DeleteOptions
					o.ApplyOptions(opts)
					if o.GracePeriodSeconds != nil && *o.GracePeriodSeconds == 0 && *o.Preconditions.UID == "runner-pod-uid" {
						return gone
					}
					otherDeletes++
					return nil
				},
			})

			_, err = f.reconcileRunner()
			require.NoError(t, err)
			require.Nil(t, f.runner(), "finalization should complete")
			require.Zero(t, otherDeletes, "a replacement of the stuck pod must not be deleted")
		})
	}
}
