package actionssummerwindnet

import (
	"context"
	"testing"

	"github.com/actions/actions-runner-controller/apis/actions.summerwind.net/v1alpha1"
	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestCollectPodsForOwnersWithoutTemplateHash(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	owner := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "x", Namespace: "ns"}}

	state, err := collectPodsForOwners(context.Background(), c, logr.Discard(), []client.Object{owner})
	if err != nil {
		t.Fatal(err)
	}
	if state != nil {
		t.Fatalf("expected nil state for owner without template hash, got %+v", state)
	}
}

func TestSyncVolumesPVCWithoutLabels(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "data-sts-0", Namespace: "ns"}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(pvc).Build()
	rs := &v1alpha1.RunnerSet{ObjectMeta: metav1.ObjectMeta{Name: "rs", Namespace: "ns"}}
	rs.Spec.VolumeClaimTemplates = []corev1.PersistentVolumeClaim{{ObjectMeta: metav1.ObjectMeta{Name: "data"}}}
	sts := []appsv1.StatefulSet{{ObjectMeta: metav1.ObjectMeta{Name: "sts", Namespace: "ns"}}}

	if _, err := syncVolumes(context.Background(), c, logr.Discard(), "ns", rs, sts); err != nil {
		t.Fatal(err)
	}

	var updated corev1.PersistentVolumeClaim
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "ns", Name: "data-sts-0"}, &updated); err != nil {
		t.Fatal(err)
	}
	if got := updated.Labels[labelKeyRunnerStatefulSetName]; got != "sts" {
		t.Fatalf("expected runner-statefulset-name label %q, got %q", "sts", got)
	}
}
