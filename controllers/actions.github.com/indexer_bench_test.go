package actionsgithubcom

import (
	"testing"

	"github.com/actions/actions-runner-controller/apis/actions.github.com/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func BenchmarkOwnerKindIndexer(b *testing.B) {
	index := newGroupVersionOwnerKindIndexer("AutoscalingListener", "EphemeralRunner")
	controller := true
	for _, tc := range []struct {
		name, version, kind string
		match               bool
	}{
		{"runner", v1alpha1.GroupVersion.String(), "EphemeralRunner", true},
		{"unrelated", "apps/v1", "ReplicaSet", false},
		{"ownerless", "", "", false},
	} {
		b.Run(tc.name, func(b *testing.B) {
			pod := &corev1.Pod{}
			if tc.kind != "" {
				pod.OwnerReferences = []metav1.OwnerReference{{
					APIVersion: tc.version, Kind: tc.kind, Name: "owner", Controller: &controller,
				}}
			}
			got := index(pod)
			if tc.match {
				if len(got) != 1 || got[0] != "owner" {
					b.Fatalf("expected owner index, got %v", got)
				}
			} else if got != nil {
				b.Fatalf("unexpected owner index: %v", got)
			}
			b.ReportAllocs()
			for b.Loop() {
				index(pod)
			}
		})
	}
}
