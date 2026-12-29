package actionsgithubcom

import (
	"context"
	"time"

	"github.com/actions/actions-runner-controller/apis/actions.github.com/v1alpha1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// cachedEphemeralRunner is an EphemeralRunner listed from the informer cache
// without a deep copy, so it shares maps, slices and pointers with the cache.
//
// Read it through the accessors, which return values only. Anything that writes
// to the runner, including a client call that may decode the response into its
// argument, must take forUpdate's deep copy instead. Never use shared directly.
type cachedEphemeralRunner struct {
	shared *v1alpha1.EphemeralRunner
}

// forUpdate returns a deep copy of the runner that the caller owns.
func (c cachedEphemeralRunner) forUpdate() *v1alpha1.EphemeralRunner {
	return c.shared.DeepCopy()
}

func (c cachedEphemeralRunner) name() string {
	return c.shared.Name
}

func (c cachedEphemeralRunner) creationTimestamp() time.Time {
	return c.shared.CreationTimestamp.Time
}

func (c cachedEphemeralRunner) phase() v1alpha1.EphemeralRunnerPhase {
	return c.shared.Status.Phase
}

func (c cachedEphemeralRunner) runnerID() int {
	return c.shared.Status.RunnerID
}

func (c cachedEphemeralRunner) jobID() string {
	return c.shared.Status.JobID
}

func (c cachedEphemeralRunner) workflowRunID() int64 {
	return c.shared.Status.WorkflowRunID
}

func (c cachedEphemeralRunner) isDone() bool {
	return c.shared.IsDone()
}

func (c cachedEphemeralRunner) hasJob() bool {
	return c.shared.HasJob()
}

// listEphemeralRunnersByState lists the runners of the set from the cache and
// groups them by state.
func (r *EphemeralRunnerSetReconciler) listEphemeralRunnersByState(ctx context.Context, ephemeralRunnerSet *v1alpha1.EphemeralRunnerSet) (*ephemeralRunnersByState, error) {
	var ephemeralRunnerList v1alpha1.EphemeralRunnerList
	if err := r.List(
		ctx,
		&ephemeralRunnerList,
		client.InNamespace(ephemeralRunnerSet.Namespace),
		client.MatchingFields{resourceOwnerKey: ephemeralRunnerSet.Name},
		// This list runs on every event of every child runner, and deep copying
		// the whole set dominates its cost. The items share memory with the
		// informer cache, so they leave this function wrapped in
		// cachedEphemeralRunner only.
		client.UnsafeDisableDeepCopy,
	); err != nil {
		return nil, err
	}
	return newEphemeralRunnersByStates(&ephemeralRunnerList, ephemeralRunnerSet.Status.AppliedActionableRevision), nil
}
