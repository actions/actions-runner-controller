package config_test

import (
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/actions/actions-runner-controller/apis/actions.github.com/v1alpha1/appconfig"
	"github.com/actions/actions-runner-controller/cmd/ghalistener/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testAzureKeyVaultKey = "https://my-vault.vault.azure.net/keys/github-app/0123456789abcdef0123456789abcdef"

func writeAzureKeyVaultListenerConfig(t *testing.T, cfg config.Config) string {
	t.Helper()
	b, err := json.Marshal(cfg)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "config.json")
	require.NoError(t, os.WriteFile(path, b, 0o600))
	return path
}

func azureKeyVaultListenerConfig(key string) config.Config {
	return config.Config{
		ConfigureURL:                "https://github.com/org",
		EphemeralRunnerSetNamespace: "namespace",
		EphemeralRunnerSetName:      "deployment",
		RunnerScaleSetID:            1,
		AppConfig: &appconfig.AppConfig{
			AppID:               "1",
			AppInstallationID:   2,
			AppAzureKeyVaultKey: key,
		},
	}
}

func TestReadConfig_azureKeyVaultKey(t *testing.T) {
	got, err := config.Read(t.Context(), writeAzureKeyVaultListenerConfig(t, azureKeyVaultListenerConfig(testAzureKeyVaultKey)))
	require.NoError(t, err)
	assert.Equal(t, testAzureKeyVaultKey, got.AppAzureKeyVaultKey)
	assert.Empty(t, got.AppPrivateKey)
}

func TestReadConfig_privateKeyAndAzureKeyVaultKey(t *testing.T) {
	cfg := azureKeyVaultListenerConfig(testAzureKeyVaultKey)
	cfg.AppPrivateKey = "private key"
	_, err := config.Read(t.Context(), writeAzureKeyVaultListenerConfig(t, cfg))
	require.ErrorContains(t, err, "both github_app_private_key and github_app_azure_key_vault_key provided")
}

func TestActionsClient_azureKeyVaultKey(t *testing.T) {
	cfg := azureKeyVaultListenerConfig(testAzureKeyVaultKey)
	client, err := cfg.ActionsClient(slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	assert.NotNil(t, client)
}
