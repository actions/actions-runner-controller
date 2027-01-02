package azurekeyvault_test

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/actions/actions-runner-controller/vault/azurekeyvault"
	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testClientID = "Iv1.0123456789abcdef"

// requireValidAppJWT verifies the token the way GitHub does: an RS256
// signature by the key registered for the app, and iss, iat and exp claims
// with a lifetime of at most 10 minutes.
func requireValidAppJWT(t *testing.T, token string, kv *fakeKeyVault) {
	t.Helper()

	var claims jwt.RegisteredClaims
	parsed, err := jwt.ParseWithClaims(
		token,
		&claims,
		func(*jwt.Token) (any, error) { return kv.publicKey(), nil },
		jwt.WithValidMethods([]string{"RS256"}),
		jwt.WithIssuer(testClientID),
		jwt.WithIssuedAt(),
		jwt.WithExpirationRequired(),
	)
	require.NoError(t, err)
	require.True(t, parsed.Valid)

	require.NotNil(t, claims.IssuedAt)
	assert.True(t, claims.IssuedAt.Before(time.Now()), "iat must be in the past to tolerate clock drift")
	assert.LessOrEqual(t, claims.ExpiresAt.Sub(claims.IssuedAt.Time), 10*time.Minute, "GitHub rejects a lifetime over 10 minutes")
}

func TestAppJWTProviderToken(t *testing.T) {
	for name, version := range map[string]string{
		"pinned version": fakeKeyVersion,
		"latest version": "",
	} {
		t.Run(name, func(t *testing.T) {
			kv := newFakeKeyVault(t)

			provider, err := azurekeyvault.NewAppJWTProvider(testClientID, kv.keyID(version))
			require.NoError(t, err)

			token, err := provider.Token(t.Context())
			require.NoError(t, err)

			requireValidAppJWT(t, token, kv)
			kv.requireOnlySigned(t, version)
		})
	}
}

func TestAppJWTProviderToken_reusesClient(t *testing.T) {
	kv := newFakeKeyVault(t)

	before := credentialRequests.Load()
	for range 3 {
		provider, err := azurekeyvault.NewAppJWTProvider(testClientID, kv.keyID(fakeKeyVersion))
		require.NoError(t, err)
		_, err = provider.Token(t.Context())
		require.NoError(t, err)
	}

	assert.EqualValues(t, 1, credentialRequests.Load()-before, "providers of one vault must share a client and its token cache")
	// One request without a token draws the authentication challenge, then one request per signature.
	assert.Len(t, kv.seen(), 4)
}

func TestAppJWTProviderToken_usesProxy(t *testing.T) {
	kv := newFakeKeyVault(t)
	proxy := newFakeProxy(t)
	vaultHost := strings.TrimPrefix(kv.server.URL, "https://")

	provider, err := azurekeyvault.NewAppJWTProvider(testClientID, kv.keyID(fakeKeyVersion))
	require.NoError(t, err)
	provider.Proxy = proxy.through(vaultHost)
	provider.ProxyKey = "proxy"

	token, err := provider.Token(t.Context())
	require.NoError(t, err)

	requireValidAppJWT(t, token, kv)
	assert.Equal(t, []string{vaultHost}, proxy.tunnelled(), "requests to the vault must go through the configured proxy")
}

func TestAppJWTProviderToken_clientPerProxy(t *testing.T) {
	kv := newFakeKeyVault(t)
	proxy := newFakeProxy(t)
	vaultHost := strings.TrimPrefix(kv.server.URL, "https://")

	direct, err := azurekeyvault.NewAppJWTProvider(testClientID, kv.keyID(fakeKeyVersion))
	require.NoError(t, err)
	_, err = direct.Token(t.Context())
	require.NoError(t, err)
	require.Empty(t, proxy.tunnelled())

	proxied, err := azurekeyvault.NewAppJWTProvider(testClientID, kv.keyID(fakeKeyVersion))
	require.NoError(t, err)
	proxied.Proxy = proxy.through(vaultHost)
	proxied.ProxyKey = "proxy"
	_, err = proxied.Token(t.Context())
	require.NoError(t, err)

	assert.NotEmpty(t, proxy.tunnelled(), "a provider with another proxy must not reuse the client of the first one")
}

func TestAppJWTProviderToken_retriesThrottledSign(t *testing.T) {
	kv := newFakeKeyVault(t)
	kv.intercept = func(w http.ResponseWriter, attempt int) bool {
		if attempt > 1 {
			return false
		}
		kv.fail(w, http.StatusTooManyRequests, "Throttled", "too many requests")
		return true
	}

	provider, err := azurekeyvault.NewAppJWTProvider(testClientID, kv.keyID(fakeKeyVersion))
	require.NoError(t, err)

	token, err := provider.Token(t.Context())
	require.NoError(t, err)
	requireValidAppJWT(t, token, kv)
}

func TestAppJWTProviderToken_errors(t *testing.T) {
	t.Run("not allowed to sign", func(t *testing.T) {
		kv := newFakeKeyVault(t)
		kv.intercept = func(w http.ResponseWriter, _ int) bool {
			kv.fail(w, http.StatusForbidden, "Forbidden", "caller is not authorized to perform action keys/sign/action")
			return true
		}

		provider, err := azurekeyvault.NewAppJWTProvider(testClientID, kv.keyID(fakeKeyVersion))
		require.NoError(t, err)

		_, err = provider.Token(t.Context())
		require.ErrorContains(t, err, "failed to sign JWT with Azure Key Vault key")
		require.ErrorContains(t, err, "Forbidden")
	})

	t.Run("key does not exist", func(t *testing.T) {
		kv := newFakeKeyVault(t)

		provider, err := azurekeyvault.NewAppJWTProvider(testClientID, kv.server.URL+"/keys/other-key")
		require.NoError(t, err)

		_, err = provider.Token(t.Context())
		require.ErrorContains(t, err, "KeyNotFound")
	})

	t.Run("signed with another key", func(t *testing.T) {
		kv := newFakeKeyVault(t)
		kv.intercept = func(w http.ResponseWriter, _ int) bool {
			kv.respond(w, http.StatusOK, map[string]string{
				"kid":   kv.server.URL + "/keys/other-key/" + fakeKeyVersion,
				"value": "c2lnbmF0dXJl",
			})
			return true
		}

		provider, err := azurekeyvault.NewAppJWTProvider(testClientID, kv.keyID(fakeKeyVersion))
		require.NoError(t, err)

		_, err = provider.Token(t.Context())
		require.ErrorContains(t, err, "sign operation used key")
	})

	t.Run("no signature", func(t *testing.T) {
		kv := newFakeKeyVault(t)
		kv.intercept = func(w http.ResponseWriter, _ int) bool {
			kv.respond(w, http.StatusOK, map[string]string{"kid": kv.keyID(fakeKeyVersion)})
			return true
		}

		provider, err := azurekeyvault.NewAppJWTProvider(testClientID, kv.keyID(fakeKeyVersion))
		require.NoError(t, err)

		_, err = provider.Token(t.Context())
		require.ErrorContains(t, err, "returned no signature")
	})
}

func TestNewAppJWTProvider_invalid(t *testing.T) {
	_, err := azurekeyvault.NewAppJWTProvider("", "https://my-vault.vault.azure.net/keys/github-app")
	require.Error(t, err)

	_, err = azurekeyvault.NewAppJWTProvider(testClientID, "https://my-vault.vault.azure.net/secrets/github-app")
	require.Error(t, err)
}

func TestParseKeyID(t *testing.T) {
	valid := map[string]azurekeyvault.KeyID{
		"https://my-vault.vault.azure.net/keys/github-app": {
			VaultURL: "https://my-vault.vault.azure.net",
			Name:     "github-app",
		},
		"https://my-vault.vault.azure.net/keys/github-app/": {
			VaultURL: "https://my-vault.vault.azure.net",
			Name:     "github-app",
		},
		"https://my-vault.vault.azure.net/keys/github-app/0123456789abcdef0123456789abcdef": {
			VaultURL: "https://my-vault.vault.azure.net",
			Name:     "github-app",
			Version:  "0123456789abcdef0123456789abcdef",
		},
		"https://my-hsm.managedhsm.azure.net/keys/github-app": {
			VaultURL: "https://my-hsm.managedhsm.azure.net",
			Name:     "github-app",
		},
	}
	for id, want := range valid {
		t.Run(id, func(t *testing.T) {
			got, err := azurekeyvault.ParseKeyID(id)
			require.NoError(t, err)
			assert.Equal(t, want, got)
		})
	}

	invalid := []string{
		"",
		"github-app",
		"http://my-vault.vault.azure.net/keys/github-app",
		"https:///keys/github-app",
		"https://my-vault.vault.azure.net",
		"https://my-vault.vault.azure.net/keys",
		"https://my-vault.vault.azure.net/secrets/github-app",
		"https://my-vault.vault.azure.net/keys/github_app",
		"https://my-vault.vault.azure.net/keys/github-app/version/sign",
		"https://my-vault.vault.azure.net/keys/github-app/not-a-version",
		"https://my-vault.vault.azure.net/keys/github-app?api-version=7.6",
		"https://user@my-vault.vault.azure.net/keys/github-app",
	}
	for _, id := range invalid {
		t.Run("invalid "+id, func(t *testing.T) {
			_, err := azurekeyvault.ParseKeyID(id)
			require.Error(t, err)
		})
	}
}

func TestKeyIDString(t *testing.T) {
	for _, id := range []string{
		"https://my-vault.vault.azure.net/keys/github-app",
		"https://my-vault.vault.azure.net/keys/github-app/0123456789abcdef0123456789abcdef",
	} {
		parsed, err := azurekeyvault.ParseKeyID(id)
		require.NoError(t, err)
		assert.Equal(t, id, parsed.String())
	}
}

func TestNewWorkloadCredential(t *testing.T) {
	t.Run("workload identity when the pod has a federated token", func(t *testing.T) {
		tokenFile := filepath.Join(t.TempDir(), "token")
		require.NoError(t, os.WriteFile(tokenFile, []byte("service account token"), 0o600))
		t.Setenv("AZURE_FEDERATED_TOKEN_FILE", tokenFile)
		t.Setenv("AZURE_CLIENT_ID", "00000000-0000-0000-0000-000000000001")
		t.Setenv("AZURE_TENANT_ID", "00000000-0000-0000-0000-000000000002")

		credential, err := azurekeyvault.NewWorkloadCredential(policy.ClientOptions{})
		require.NoError(t, err)
		assert.IsType(t, &azidentity.WorkloadIdentityCredential{}, credential)
	})

	t.Run("managed identity otherwise", func(t *testing.T) {
		t.Setenv("AZURE_FEDERATED_TOKEN_FILE", "")
		t.Setenv("AZURE_CLIENT_ID", "00000000-0000-0000-0000-000000000001")

		credential, err := azurekeyvault.NewWorkloadCredential(policy.ClientOptions{})
		require.NoError(t, err)
		assert.IsType(t, &azidentity.ManagedIdentityCredential{}, credential)
	})
}
