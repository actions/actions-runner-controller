package config_test

import (
	"context"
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

const testKMSKey = "projects/p/locations/global/keyRings/r/cryptoKeys/k/cryptoKeyVersions/1"

func writeListenerConfig(t *testing.T, cfg config.Config) string {
	t.Helper()
	b, err := json.Marshal(cfg)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "config.json")
	require.NoError(t, os.WriteFile(path, b, 0o600))
	return path
}

func kmsListenerConfig(kmsKey string) config.Config {
	return config.Config{
		ConfigureURL:                "https://github.com/org",
		EphemeralRunnerSetNamespace: "namespace",
		EphemeralRunnerSetName:      "deployment",
		RunnerScaleSetID:            1,
		AppConfig: &appconfig.AppConfig{
			AppID:             "1",
			AppInstallationID: 2,
			AppGCPKMSKey:      kmsKey,
		},
	}
}

func TestReadConfig_kmsKey(t *testing.T) {
	got, err := config.Read(context.Background(), writeListenerConfig(t, kmsListenerConfig(testKMSKey)))
	require.NoError(t, err)
	assert.Equal(t, testKMSKey, got.AppGCPKMSKey)
	assert.Empty(t, got.AppPrivateKey)
}

func TestReadConfig_privateKeyAndKMSKey(t *testing.T) {
	cfg := kmsListenerConfig(testKMSKey)
	cfg.AppPrivateKey = "private key"
	_, err := config.Read(context.Background(), writeListenerConfig(t, cfg))
	require.ErrorContains(t, err, "both github_app_private_key and github_app_gcp_kms_key provided")
}

func TestActionsClient_kmsKey(t *testing.T) {
	cfg := kmsListenerConfig(testKMSKey)
	client, err := cfg.ActionsClient(slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	assert.NotNil(t, client)
}
