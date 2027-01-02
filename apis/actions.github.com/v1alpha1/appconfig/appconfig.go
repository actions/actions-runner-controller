package appconfig

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"

	"github.com/actions/actions-runner-controller/vault/azurekeyvault"
	corev1 "k8s.io/api/core/v1"
)

type AppConfig struct {
	AppID             string `json:"github_app_id"`
	AppInstallationID int64  `json:"github_app_installation_id"`
	AppPrivateKey     string `json:"github_app_private_key"`
	// AppAzureKeyVaultKey is the identifier of an Azure Key Vault key
	// (https://{vault}/keys/{name} or https://{vault}/keys/{name}/{version})
	// that signs the app JWT in place of AppPrivateKey.
	AppAzureKeyVaultKey string `json:"github_app_azure_key_vault_key,omitempty"`

	Token string `json:"github_token"`
}

func (c *AppConfig) tidy() *AppConfig {
	if len(c.Token) > 0 {
		return &AppConfig{
			Token: c.Token,
		}
	}

	return &AppConfig{
		AppID:             c.AppID,
		AppInstallationID: c.AppInstallationID,
		AppPrivateKey:     c.AppPrivateKey,

		AppAzureKeyVaultKey: c.AppAzureKeyVaultKey,
	}
}

func (c *AppConfig) Validate() error {
	if c == nil {
		return fmt.Errorf("missing app config")
	}
	if len(c.AppPrivateKey) > 0 && len(c.AppAzureKeyVaultKey) > 0 {
		return fmt.Errorf("both github_app_private_key and github_app_azure_key_vault_key provided. should only provide one")
	}
	if len(c.AppAzureKeyVaultKey) > 0 {
		if _, err := azurekeyvault.ParseKeyID(c.AppAzureKeyVaultKey); err != nil {
			return fmt.Errorf("github_app_azure_key_vault_key %q is not an Azure Key Vault key identifier: %w", c.AppAzureKeyVaultKey, err)
		}
	}
	hasToken := len(c.Token) > 0
	hasGitHubAppAuth := c.hasGitHubAppAuth()
	if hasToken && hasGitHubAppAuth {
		return fmt.Errorf("both PAT and GitHub App credentials provided. should only provide one")
	}
	if !hasToken && !hasGitHubAppAuth {
		return fmt.Errorf("no credentials provided: either a PAT or GitHub App credentials should be provided")
	}

	return nil
}

func (c *AppConfig) hasGitHubAppAuth() bool {
	return len(c.AppID) > 0 && c.AppInstallationID > 0 && (len(c.AppPrivateKey) > 0 || len(c.AppAzureKeyVaultKey) > 0)
}

func FromSecret(secret *corev1.Secret) (*AppConfig, error) {
	var appInstallationID int64
	if v := string(secret.Data["github_app_installation_id"]); v != "" {
		val, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return nil, err
		}
		appInstallationID = val
	}

	cfg := &AppConfig{
		Token:             string(secret.Data["github_token"]),
		AppID:             string(secret.Data["github_app_id"]),
		AppInstallationID: appInstallationID,
		AppPrivateKey:     string(secret.Data["github_app_private_key"]),

		AppAzureKeyVaultKey: string(secret.Data["github_app_azure_key_vault_key"]),
	}

	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("failed to validate config: %v", err)
	}

	return cfg.tidy(), nil
}

func FromJSONString(v string) (*AppConfig, error) {
	var appConfig AppConfig
	if err := json.NewDecoder(bytes.NewBufferString(v)).Decode(&appConfig); err != nil {
		return nil, err
	}

	if err := appConfig.Validate(); err != nil {
		return nil, fmt.Errorf("failed to validate app config decoded from string: %w", err)
	}

	return appConfig.tidy(), nil
}
