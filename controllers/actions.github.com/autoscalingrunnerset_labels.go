/*
Copyright 2026 The actions-runner-controller authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package actionsgithubcom

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/actions/actions-runner-controller/apis/actions.github.com/v1alpha1"
	"github.com/actions/scaleset"
	"github.com/go-logr/logr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	runnerScaleSetLabelsHashAnnotation        = "actions.github.com/scale-set-labels-hash"
	runnerScaleSetLabelsReplacementAnnotation = "actions.github.com/scale-set-labels-replacement"
	labelReplacementPending                   = "pending:"
	labelReplacementAttempted                 = "attempted:"
)

func desiredRunnerScaleSetLabels(set *v1alpha1.AutoscalingRunnerSet) []scaleset.Label {
	name := set.Spec.RunnerScaleSetName
	if name == "" {
		name = set.Annotations[AnnotationKeyGitHubRunnerScaleSetName]
	}
	if name == "" {
		name = set.Name
	}
	labels := []scaleset.Label{{Name: name, Type: "System"}}
	seen := map[string]bool{strings.ToLower(name): true}
	for _, name := range set.Spec.RunnerScaleSetLabels {
		key := strings.ToLower(name)
		if seen[key] {
			continue
		}
		seen[key] = true
		labels = append(labels, scaleset.Label{Name: name, Type: "System"})
	}
	return labels
}

func runnerScaleSetLabelNames(labels []scaleset.Label) []string {
	names := make([]string, 0, len(labels))
	for _, label := range labels {
		names = append(names, strings.ToLower(label.Name))
	}
	slices.Sort(names)
	return slices.Compact(names)
}

func runnerScaleSetLabelsHash(labels []scaleset.Label) string {
	encoded := fmt.Sprintf("%q:%q", strings.ToLower(labels[0].Name), runnerScaleSetLabelNames(labels[1:]))
	return fmt.Sprintf("%x", sha256.Sum256([]byte(encoded)))
}

func runnerScaleSetLabelsMatch(actual, desired []scaleset.Label) bool {
	// The scale set name can route jobs independently of custom labels and
	// is not always reported as a label by the service.
	name := strings.ToLower(desired[0].Name)
	actualNames := slices.DeleteFunc(runnerScaleSetLabelNames(actual), func(label string) bool { return label == name })
	return slices.Equal(actualNames, runnerScaleSetLabelNames(desired[1:]))
}

func recordRegisteredRunnerScaleSetLabels(set *v1alpha1.AutoscalingRunnerSet, registration *scaleset.RunnerScaleSet, labels []scaleset.Label, created bool) {
	labelsHash := runnerScaleSetLabelsHash(labels)
	replacement := set.Annotations[runnerScaleSetLabelsReplacementAnnotation]
	// A new registration with only its default name needs no extra lookup.
	// Adoption, replacement and configured custom labels use a direct read.
	if created && len(labels) == 1 && replacement == "" && runnerScaleSetLabelsMatch(registration.Labels, labels) {
		set.Annotations[runnerScaleSetLabelsHashAnnotation] = labelsHash
		return
	}
	delete(set.Annotations, runnerScaleSetLabelsHashAnnotation)
	if created || replacement == labelReplacementPending+labelsHash {
		// A create already sent these labels. Verify the result and try an
		// in-place update, but do not keep deleting and recreating the set.
		set.Annotations[runnerScaleSetLabelsReplacementAnnotation] = labelReplacementAttempted + labelsHash
	}
}

func (r *AutoscalingRunnerSetReconciler) reconcileRunnerScaleSetLabels(ctx context.Context, set *v1alpha1.AutoscalingRunnerSet, desired []scaleset.Label, desiredHash string, log logr.Logger) (ctrl.Result, error) {
	replacement := set.Annotations[runnerScaleSetLabelsReplacementAnnotation]
	if replacement == labelReplacementPending+desiredHash {
		// Use the finalization path to stop the listener and wait for runner
		// cleanup before deregistering the scale set. Keep the parent resource.
		if done, err := r.cleanUpResources(ctx, set, log); err != nil || done {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
	}

	id, err := strconv.Atoi(set.Annotations[runnerScaleSetIDAnnotationKey])
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to parse runner scale set ID: %w", err)
	}
	actionsClient, err := r.GetActionsService(ctx, set)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to initialize Actions service client for reconciling scale set labels: %w", err)
	}

	registration, err := actionsClient.GetRunnerScaleSetByID(ctx, id)
	if errors.Is(err, scaleset.NotFoundError) {
		return ctrl.Result{}, r.removeRunnerScaleSetIDAnnotation(ctx, set, id, log)
	}
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to read labels for runner scale set %d: %w", id, err)
	}
	if registration == nil {
		return ctrl.Result{}, fmt.Errorf("no registration returned for runner scale set %d", id)
	}
	if !runnerScaleSetLabelsMatch(registration.Labels, desired) {
		_, err = actionsClient.UpdateRunnerScaleSet(ctx, id, &scaleset.RunnerScaleSet{
			Labels:        desired,
			RunnerSetting: registration.RunnerSetting,
		})
		if err == nil {
			// The PATCH response can omit labels or report a change the service
			// did not persist. Read the registration before recording success.
			registration, err = actionsClient.GetRunnerScaleSetByID(ctx, id)
		}
		if errors.Is(err, scaleset.NotFoundError) {
			return ctrl.Result{}, r.removeRunnerScaleSetIDAnnotation(ctx, set, id, log)
		}
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to update or verify labels for runner scale set %d: %w", id, err)
		}
		if registration == nil {
			return ctrl.Result{}, fmt.Errorf("no registration returned when verifying labels for runner scale set %d", id)
		}
	}

	original := set.DeepCopy()
	switch {
	case runnerScaleSetLabelsMatch(registration.Labels, desired):
		set.Annotations[runnerScaleSetLabelsHashAnnotation] = desiredHash
		delete(set.Annotations, runnerScaleSetLabelsReplacementAnnotation)
	case replacement == labelReplacementAttempted+desiredHash:
		return ctrl.Result{}, fmt.Errorf("the Actions service did not apply labels to runner scale set %d after registration", id)
	default:
		log.Info("Actions service did not apply runner scale set labels. Scheduling replacement", "runnerScaleSetId", id)
		delete(set.Annotations, runnerScaleSetLabelsHashAnnotation)
		set.Annotations[runnerScaleSetLabelsReplacementAnnotation] = labelReplacementPending + desiredHash
	}
	return ctrl.Result{}, r.Patch(ctx, set, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{}))
}
