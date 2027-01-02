package appconfig

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
)

func TestAppConfigValidate_invalid(t *testing.T) {
	tt := map[string]*AppConfig{
		"empty": {},
		"token and app config": {
			AppID:             "1",
			AppInstallationID: 2,
			AppPrivateKey:     "private key",
			Token:             "token",
		},
		"app id not set": {
			AppInstallationID: 2,
			AppPrivateKey:     "private key",
		},
		"app installation id not set": {
			AppID:         "2",
			AppPrivateKey: "private key",
		},
		"private key empty": {
			AppID:             "2",
			AppInstallationID: 1,
			AppPrivateKey:     "",
		},
		"private key and azure key vault key": {
			AppID:               "1",
			AppInstallationID:   2,
			AppPrivateKey:       "private key",
			AppAzureKeyVaultKey: "https://my-vault.vault.azure.net/keys/github-app",
		},
		"token and azure key vault key": {
			AppID:               "1",
			AppInstallationID:   2,
			AppAzureKeyVaultKey: "https://my-vault.vault.azure.net/keys/github-app",
			Token:               "token",
		},
		"azure key vault key is a secret identifier": {
			AppID:               "1",
			AppInstallationID:   2,
			AppAzureKeyVaultKey: "https://my-vault.vault.azure.net/secrets/github-app",
		},
		"azure key vault key without app id": {
			AppInstallationID:   2,
			AppAzureKeyVaultKey: "https://my-vault.vault.azure.net/keys/github-app",
		},
	}

	for name, cfg := range tt {
		t.Run(name, func(t *testing.T) {
			err := cfg.Validate()
			require.Error(t, err)
		})
	}
}

func TestAppConfigValidate_valid(t *testing.T) {
	tt := map[string]*AppConfig{
		"token": {
			Token: "token",
		},
		"app ID": {
			AppID:             "1",
			AppInstallationID: 2,
			AppPrivateKey:     "private key",
		},
		"azure key vault key": {
			AppID:               "1",
			AppInstallationID:   2,
			AppAzureKeyVaultKey: "https://my-vault.vault.azure.net/keys/github-app",
		},
		"azure key vault key version": {
			AppID:               "1",
			AppInstallationID:   2,
			AppAzureKeyVaultKey: "https://my-vault.vault.azure.net/keys/github-app/0123456789abcdef0123456789abcdef",
		},
	}

	for name, cfg := range tt {
		t.Run(name, func(t *testing.T) {
			err := cfg.Validate()
			require.NoError(t, err)
		})
	}
}

func TestAppConfigFromSecret_invalid(t *testing.T) {
	tt := map[string]map[string]string{
		"empty": {},
		"token and app provided": {
			"github_token":              "token",
			"github_app_id":             "2",
			"githu_app_installation_id": "3",
			"github_app_private_key":    "private key",
		},
		"invalid app id": {
			"github_app_id":             "abc",
			"githu_app_installation_id": "3",
			"github_app_private_key":    "private key",
		},
		"invalid app installation_id": {
			"github_app_id":             "1",
			"githu_app_installation_id": "abc",
			"github_app_private_key":    "private key",
		},
		"empty private key": {
			"github_app_id":             "1",
			"githu_app_installation_id": "2",
			"github_app_private_key":    "",
		},
	}

	for name, data := range tt {
		t.Run(name, func(t *testing.T) {
			secret := &corev1.Secret{
				StringData: data,
			}

			appConfig, err := FromSecret(secret)
			assert.Error(t, err)
			assert.Nil(t, appConfig)
		})
	}
}

func TestAppConfigFromSecret_valid(t *testing.T) {
	tt := map[string]map[string]string{
		"with token": {
			"github_token": "token",
		},
		"app config": {
			"github_app_id":             "2",
			"githu_app_installation_id": "3",
			"github_app_private_key":    "private key",
		},
	}

	for name, data := range tt {
		t.Run(name, func(t *testing.T) {
			secret := &corev1.Secret{
				StringData: data,
			}

			appConfig, err := FromSecret(secret)
			assert.Error(t, err)
			assert.Nil(t, appConfig)
		})
	}
}

func TestAppConfigFromString_valid(t *testing.T) {
	tt := map[string]*AppConfig{
		"token": {
			Token: "token",
		},
		"app ID": {
			AppID:             "1",
			AppInstallationID: 2,
			AppPrivateKey:     "private key",
		},
	}

	for name, cfg := range tt {
		t.Run(name, func(t *testing.T) {
			bytes, err := json.Marshal(cfg)
			require.NoError(t, err)

			got, err := FromJSONString(string(bytes))
			require.NoError(t, err)

			want := cfg.tidy()
			assert.Equal(t, want, got)
		})
	}
}

func TestAppConfigFromSecret_azureKeyVaultKey(t *testing.T) {
	const key = "https://my-vault.vault.azure.net/keys/github-app/0123456789abcdef0123456789abcdef"

	appConfig, err := FromSecret(&corev1.Secret{Data: map[string][]byte{
		"github_app_id":                  []byte("1"),
		"github_app_installation_id":     []byte("2"),
		"github_app_azure_key_vault_key": []byte(key),
	}})
	require.NoError(t, err)
	assert.Equal(t, key, appConfig.AppAzureKeyVaultKey)
	assert.Empty(t, appConfig.AppPrivateKey)

	encoded, err := json.Marshal(appConfig)
	require.NoError(t, err)
	decoded, err := FromJSONString(string(encoded))
	require.NoError(t, err)
	assert.Equal(t, appConfig, decoded)
}
