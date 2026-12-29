package actionsgithubcom

import (
	"context"
	"fmt"
	"testing"

	"github.com/actions/actions-runner-controller/apis/actions.github.com/v1alpha1"
	scalefake "github.com/actions/actions-runner-controller/controllers/actions.github.com/multiclient/fake"
	"github.com/actions/actions-runner-controller/hash"
	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// The runners handed to the delete paths can be shared with the informer cache.
func TestEphemeralRunnerDeletePathsDoNotMutateInput(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))

	newRunner := func() *v1alpha1.EphemeralRunner {
		return &v1alpha1.EphemeralRunner{ObjectMeta: metav1.ObjectMeta{
			Name: "r", Namespace: "ns", ResourceVersion: "999",
			Finalizers: []string{ephemeralRunnerFinalizerName, ephemeralRunnerActionsFinalizerName},
		}}
	}

	t.Run("batch delete", func(t *testing.T) {
		runner := newRunner()
		want := runner.DeepCopy()
		r := &EphemeralRunnerSetReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(newRunner()).Build()}
		require.NoError(t, r.deleteEphemeralRunnersInBatches(context.Background(), []cachedEphemeralRunner{{shared: runner}}, logr.Discard()))
		assert.Equal(t, want, runner)
	})

	t.Run("scale down with a registered runner", func(t *testing.T) {
		runner := newRunner()
		runner.Status.RunnerID = 1
		want := runner.DeepCopy()
		r := &EphemeralRunnerSetReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(runner.DeepCopy()).Build()}
		ok, err := r.deleteEphemeralRunnerWithActionsClient(context.Background(), cachedEphemeralRunner{shared: runner}, scalefake.NewClient(), logr.Discard())
		require.NoError(t, err)
		assert.True(t, ok)
		assert.Equal(t, want, runner)
	})
}

// The pod template hash must keep the value the previous implementation produced.
func TestEphemeralRunnerPodTemplateHashUnchanged(t *testing.T) {
	b := ResourceBuilder{Scheme: testScheme(t)}
	runner := &v1alpha1.EphemeralRunner{
		ObjectMeta: metav1.ObjectMeta{Name: "r", Namespace: "ns", UID: "u", Labels: map[string]string{"a": "b"}},
		Spec:       testRunnerSpec(),
	}
	secret := &corev1.Secret{Data: map[string][]byte{jitTokenKey: []byte("token"), "other": {0, 1, 2}}}

	pod, err := b.newEphemeralRunnerPod(runner, secret)
	require.NoError(t, err)

	// The exact call made before this change.
	want := hash.FNVHashStringObjects(map[string]string{"any": "labels"}, map[string]string{}, runner.Spec, secret.Data)
	assert.Equal(t, want, pod.Labels[LabelKeyPodTemplateHash])
}

func testRunnerSpec() v1alpha1.EphemeralRunnerSpec {
	var s v1alpha1.EphemeralRunnerSpec
	s.GitHubConfigURL = "https://github.com/org/repo"
	s.GitHubConfigSecret = "secret"
	s.RunnerScaleSetID = 1
	for _, n := range []string{"runner", "dind"} {
		c := corev1.Container{Name: n, Image: "ghcr.io/actions/actions-runner:latest", Command: []string{"/home/runner/run.sh"},
			VolumeMounts: []corev1.VolumeMount{{Name: "work", MountPath: "/home/runner/_work"}}}
		for i := range 8 {
			c.Env = append(c.Env, corev1.EnvVar{Name: fmt.Sprintf("VAR_%d", i), Value: "some-value"})
		}
		s.Spec.Containers = append(s.Spec.Containers, c)
	}
	s.Spec.Volumes = []corev1.Volume{{Name: "work", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}}
	return s
}

func testScheme(t testing.TB) *runtime.Scheme {
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := v1alpha1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	return s
}
