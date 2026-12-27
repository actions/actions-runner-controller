package actionsgithubcom

import (
	"testing"
	"time"

	"github.com/actions/actions-runner-controller/apis/actions.github.com/v1alpha1"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// A runner pod on a lost node is deleted by taint-based eviction, but only
// the kubelet can finish the deletion, so the pod stays Terminating with the
// runner container reported running. These tests drive the real runner and
// set reconcilers over a fake API server: the runner executes a job, its pod
// is being deleted, and nothing about the pod changes afterwards.

func setStuckTerminatingPodTimeout(t *testing.T, d time.Duration) {
	previous := stuckTerminatingPodTimeout
	stuckTerminatingPodTimeout = d
	t.Cleanup(func() { stuckTerminatingPodTimeout = previous })
}

// newLostNodeFixture returns a runner executing a job whose pod has just been
// deleted gracefully and is held in the API, as on a node with no kubelet.
func newLostNodeFixture(t *testing.T) *unrecordedRunnerIDFixture {
	f := newUnrecordedRunnerIDFixture(t, 0)
	ctx := t.Context()

	// Records the runner ID.
	_, err := f.reconcileRunner()
	require.NoError(t, err)

	// The listener records the job.
	runner := f.runner()
	assigned := runner.DeepCopy()
	assigned.Status.JobID = "job-1"
	assigned.Status.WorkflowRunID = 1
	require.NoError(t, f.c.Status().Patch(ctx, assigned, client.MergeFrom(runner)))
	_, err = f.reconcileRunner()
	require.NoError(t, err)
	require.Equal(t, v1alpha1.EphemeralRunnerPhaseRunning, f.runner().Status.Phase)

	// The fake API server removes a deleted pod at once; a finalizer stands
	// in for the kubelet that never confirms the deletion.
	pod := f.pod()
	pod.Finalizers = append(pod.Finalizers, "test.actions.github.com/kubelet")
	require.NoError(t, f.c.Update(ctx, pod))
	require.NoError(t, f.c.Delete(ctx, pod))
	require.False(t, f.pod().DeletionTimestamp.IsZero())

	return f
}

func TestRunnerOfPodStuckTerminatingIsKeptUntilTheDeadline(t *testing.T) {
	setStuckTerminatingPodTimeout(t, time.Minute)
	f := newLostNodeFixture(t)

	result, err := f.reconcileRunner()
	require.NoError(t, err)

	runner := f.runner()
	require.NotNil(t, runner)
	require.True(t, runner.DeletionTimestamp.IsZero(), "the runner was deleted before its pod's deadline")
	require.Equal(t, v1alpha1.EphemeralRunnerPhaseRunning, runner.Status.Phase)
	require.Positive(t, result.RequeueAfter, "a lost node sends no more events, so the runner must come back at the deadline")
	require.LessOrEqual(t, result.RequeueAfter, time.Minute)
}

func TestRunnerOfPodStuckTerminatingIsDeletedAfterTheDeadline(t *testing.T) {
	setStuckTerminatingPodTimeout(t, 0)
	f := newLostNodeFixture(t)
	stuck := f.runnerKey.Name

	_, err := f.reconcileRunner()
	require.NoError(t, err)
	runner := f.runner()
	require.NotNil(t, runner)
	require.False(t, runner.DeletionTimestamp.IsZero(), "the runner of a pod stuck terminating was kept")

	// Finalizing it hands the registration to the unregistration queue and
	// leaves the pod alone.
	_, err = f.reconcileRunner()
	require.NoError(t, err)
	require.Nil(t, f.runner())
	queued := f.queue.queued()
	require.Len(t, queued, 1)
	require.Equal(t, unrecordedTestRunnerID, queued[0].runnerID)
	require.Empty(t, f.removals, "the service must not be called on the reconcile path")
	require.NotNil(t, f.pod(), "the pod of a lost node must be left to the node lifecycle")

	// The set no longer counts the runner and replaces it.
	_, err = f.reconcileSet()
	require.NoError(t, err)
	var runners v1alpha1.EphemeralRunnerList
	require.NoError(t, f.c.List(t.Context(), &runners, client.InNamespace(f.set.Namespace)))
	require.Len(t, runners.Items, 1)
	require.NotEqual(t, stuck, runners.Items[0].Name)
}

func TestRunnerOfLivePodIsNotRequeued(t *testing.T) {
	setStuckTerminatingPodTimeout(t, 0)
	f := newUnrecordedRunnerIDFixture(t, 0)

	_, err := f.reconcileRunner()
	require.NoError(t, err)
	result, err := f.reconcileRunner()
	require.NoError(t, err)
	require.Zero(t, result.RequeueAfter)
	require.True(t, f.runner().DeletionTimestamp.IsZero())
	f.requirePodKept()
}
