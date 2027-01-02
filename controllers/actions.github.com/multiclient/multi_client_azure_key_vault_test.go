package multiclient

import (
	"testing"

	"github.com/actions/actions-runner-controller/apis/actions.github.com/v1alpha1/appconfig"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testAzureKeyVaultKey = "https://my-vault.vault.azure.net/keys/github-app/0123456789abcdef0123456789abcdef"

func azureKeyVaultClientOptions(key string) *ClientForOptions {
	return &ClientForOptions{
		GithubConfigURL: "https://github.com/org",
		Namespace:       "namespace",
		AppConfig: appconfig.AppConfig{
			AppID:               "1",
			AppInstallationID:   2,
			AppAzureKeyVaultKey: key,
		},
	}
}

func TestClientForOptionsIdentifier_azureKeyVaultKey(t *testing.T) {
	a, err := azureKeyVaultClientOptions(testAzureKeyVaultKey).identifier()
	require.NoError(t, err)
	b, err := azureKeyVaultClientOptions(testAzureKeyVaultKey + "0").identifier()
	require.NoError(t, err)
	assert.NotEqual(t, a, b)
}

func TestGetClientFor_azureKeyVaultKey(t *testing.T) {
	client, err := NewScaleset().GetClientFor(t.Context(), azureKeyVaultClientOptions(testAzureKeyVaultKey))
	require.NoError(t, err)
	assert.NotNil(t, client)
}

func TestGetClientFor_invalidAzureKeyVaultKey(t *testing.T) {
	_, err := NewScaleset().GetClientFor(t.Context(), azureKeyVaultClientOptions("https://my-vault.vault.azure.net/secrets/github-app"))
	require.ErrorContains(t, err, "github_app_azure_key_vault_key")
}
