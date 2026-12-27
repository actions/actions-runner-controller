package actionssummerwindnet

import (
	"context"
	"errors"
	"testing"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/actions/actions-runner-controller/apis/actions.summerwind.net/v1alpha1"
	"github.com/actions/actions-runner-controller/controllers/actions.summerwind.net/metrics"
)

func TestRunnerDeploymentReconciler_DeletesReplicasMetric(t *testing.T) {
	replicas, now := 1, metav1.Now()
	rd := v1alpha1.RunnerDeployment{
		ObjectMeta: metav1.ObjectMeta{Name: "metric-test", Namespace: "default"},
		Spec:       v1alpha1.RunnerDeploymentSpec{Replicas: &replicas},
	}
	deleting := rd.DeepCopy()
	deleting.DeletionTimestamp, deleting.Finalizers = &now, []string{"example.com/finalizer"}
	errGet := errors.New("transient")
	failGet := interceptor.Funcs{Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
		return errGet
	}}

	for name, tt := range map[string]struct {
		client  *fake.ClientBuilder
		wantErr error
		removed int
	}{
		"not found":       {client: fake.NewClientBuilder(), removed: 1},
		"being deleted":   {client: fake.NewClientBuilder().WithObjects(deleting), removed: 1},
		"other get error": {client: fake.NewClientBuilder().WithInterceptorFuncs(failGet), wantErr: errGet},
	} {
		t.Run(name, func(t *testing.T) {
			metrics.SetRunnerDeployment(rd)
			before, err := testutil.GatherAndCount(ctrlmetrics.Registry, "runnerdeployment_spec_replicas")
			require.NoError(t, err)

			r := &RunnerDeploymentReconciler{Client: tt.client.WithScheme(sc).Build(), Log: logr.Discard()}
			_, err = r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(&rd)})
			require.ErrorIs(t, err, tt.wantErr)

			after, err := testutil.GatherAndCount(ctrlmetrics.Registry, "runnerdeployment_spec_replicas")
			require.NoError(t, err)
			require.Equal(t, tt.removed, before-after)
		})
	}
}
