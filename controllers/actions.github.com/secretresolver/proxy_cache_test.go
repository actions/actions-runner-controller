package secretresolver

import (
	"testing"

	"github.com/actions/actions-runner-controller/apis/actions.github.com/v1alpha1"
	"github.com/actions/actions-runner-controller/controllers/actions.github.com/multiclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestGetActionsServiceRebuildsClientWhenProxyChanges(t *testing.T) {
	secret := func(name string, data map[string][]byte) *corev1.Secret {
		return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns"}, Data: data}
	}
	credentials := secret("proxy", map[string][]byte{"username": []byte("u"), "password": []byte("old")})
	k8sClient := fake.NewClientBuilder().WithObjects(secret("github", map[string][]byte{"github_token": []byte("token")}), credentials).Build()
	resolver := New(k8sClient, multiclient.NewScaleset())

	runner := &v1alpha1.EphemeralRunner{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns"},
		Spec: v1alpha1.EphemeralRunnerSpec{
			GitHubConfigURL:    "https://github.com/owner/repo",
			GitHubConfigSecret: "github",
			Proxy:              &v1alpha1.ProxyConfig{HTTPS: &v1alpha1.ProxyServerConfig{Url: "http://a:3128", CredentialSecretRef: "proxy"}},
		},
	}
	get := func() multiclient.Client {
		client, err := resolver.GetActionsService(t.Context(), runner)
		require.NoError(t, err)
		return client
	}

	first := get()
	assert.Same(t, first, get(), "unchanged proxy must reuse the client")

	credentials.Data["password"] = []byte("new")
	require.NoError(t, k8sClient.Update(t.Context(), credentials))
	rotated := get()
	assert.NotSame(t, first, rotated, "rotated credentials")

	runner.Spec.Proxy.HTTPS.Url = "http://b:3128"
	moved := get()
	assert.NotSame(t, rotated, moved, "new proxy URL")

	runner.Spec.Proxy.NoProxy = []string{"example.com"}
	assert.NotSame(t, moved, get(), "new noProxy list")
}
