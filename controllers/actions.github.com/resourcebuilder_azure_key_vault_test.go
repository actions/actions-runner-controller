package actionsgithubcom

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/actions/actions-runner-controller/apis/actions.github.com/v1alpha1"
	"github.com/actions/actions-runner-controller/apis/actions.github.com/v1alpha1/appconfig"
	ghalistenerconfig "github.com/actions/actions-runner-controller/cmd/ghalistener/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestListenerConfigCarriesAzureKeyVaultKey(t *testing.T) {
	const key = "https://my-vault.vault.azure.net/keys/github-app/0123456789abcdef0123456789abcdef"

	listener := &v1alpha1.AutoscalingListener{
		ObjectMeta: metav1.ObjectMeta{Name: "listener", Namespace: "arc-system"},
		Spec: v1alpha1.AutoscalingListenerSpec{
			GitHubConfigURL:               "https://github.com/org",
			AutoscalingRunnerSetNamespace: "runners",
			AutoscalingRunnerSetName:      "scale-set",
			EphemeralRunnerSetName:        "scale-set-abcde",
			RunnerScaleSetID:              1,
		},
	}
	appConfig, err := appconfig.FromSecret(&corev1.Secret{Data: map[string][]byte{
		"github_app_id":                  []byte("1"),
		"github_app_installation_id":     []byte("2"),
		"github_app_azure_key_vault_key": []byte(key),
	}})
	require.NoError(t, err)

	var b ResourceBuilder
	secret, err := b.newScaleSetListenerConfig(listener, appConfig, nil, "")
	require.NoError(t, err)

	path := filepath.Join(t.TempDir(), "config.json")
	require.NoError(t, os.WriteFile(path, secret.Data["config.json"], 0o600))
	got, err := ghalistenerconfig.Read(t.Context(), path)
	require.NoError(t, err)
	assert.Equal(t, key, got.AppAzureKeyVaultKey)
	assert.Empty(t, got.AppPrivateKey)
}
