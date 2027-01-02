package azurekeyvault

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"sync"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/Azure/azure-sdk-for-go/sdk/security/keyvault/azkeys"
	"github.com/actions/scaleset"
	"github.com/golang-jwt/jwt/v5"
)

// keySigner is the part of the Azure Key Vault keys API that signing needs.
type keySigner interface {
	Sign(ctx context.Context, name string, version string, parameters azkeys.SignParameters, options *azkeys.SignOptions) (azkeys.SignResponse, error)
}

// ProxyFunc selects the proxy for a request. A nil ProxyFunc uses the proxy
// settings of the environment.
type ProxyFunc func(*http.Request) (*url.URL, error)

// These are variables so tests can point the client at a fake Key Vault.
var (
	newCredential    = newWorkloadCredential
	newHTTPTransport = func() *http.Transport { return http.DefaultTransport.(*http.Transport).Clone() }
	keyClientOptions = func() azkeys.ClientOptions { return azkeys.ClientOptions{} }
)

// newKeySigner creates the client that signs with keys of one vault.
// It authenticates as the identity of the workload, never with a stored secret.
// Requests to the vault and to the token endpoint go through the given proxy.
func newKeySigner(vaultURL string, proxy ProxyFunc) (keySigner, error) {
	transport := newHTTPTransport()
	if proxy != nil {
		transport.Proxy = proxy
	}

	options := keyClientOptions()
	options.Transport = &http.Client{Transport: transport}

	credential, err := newCredential(options.ClientOptions)
	if err != nil {
		return nil, fmt.Errorf("failed to create Azure credential: %w", err)
	}
	client, err := azkeys.NewClient(vaultURL, credential, &options)
	if err != nil {
		return nil, fmt.Errorf("failed to create Azure Key Vault keys client: %w", err)
	}
	return client, nil
}

// newWorkloadCredential uses workload identity when the pod has a federated
// token, and a managed identity otherwise. AZURE_CLIENT_ID selects a
// user-assigned managed identity.
func newWorkloadCredential(clientOptions policy.ClientOptions) (azcore.TokenCredential, error) {
	if os.Getenv("AZURE_FEDERATED_TOKEN_FILE") != "" {
		return azidentity.NewWorkloadIdentityCredential(&azidentity.WorkloadIdentityCredentialOptions{
			ClientOptions: clientOptions,
		})
	}

	options := &azidentity.ManagedIdentityCredentialOptions{ClientOptions: clientOptions}
	if clientID := os.Getenv("AZURE_CLIENT_ID"); clientID != "" {
		options.ID = azidentity.ClientID(clientID)
	}
	return azidentity.NewManagedIdentityCredential(options)
}

type keySignerKey struct {
	vaultURL string
	proxyKey string
}

var (
	keySignersMu sync.Mutex
	keySigners   = map[keySignerKey]keySigner{}
)

// One client per vault and proxy configuration for the process: the clients of
// the Actions service are rebuilt whenever their configuration changes, and
// each Key Vault client keeps its own token cache.
func keySignerFor(vaultURL string, proxy ProxyFunc, proxyKey string) (keySigner, error) {
	keySignersMu.Lock()
	defer keySignersMu.Unlock()

	key := keySignerKey{vaultURL: vaultURL, proxyKey: proxyKey}
	if signer, ok := keySigners[key]; ok {
		return signer, nil
	}
	signer, err := newKeySigner(vaultURL, proxy)
	if err != nil {
		return nil, err
	}
	keySigners[key] = signer
	return signer, nil
}

const signTimeout = 30 * time.Second

// AppJWTProvider signs GitHub App JWTs with the sign operation of Azure Key
// Vault, so the private key never leaves the vault.
//
// It does not use scaleset.SignerJWTProvider because that requires the public
// key, and an identity that is only allowed to sign cannot read it.
type AppJWTProvider struct {
	// ClientID is the client ID or the app ID of the GitHub App.
	ClientID string
	// KeyID is the RSA key that holds the private key of the GitHub App.
	KeyID KeyID
	// Proxy is the proxy for requests to Azure. When nil, the proxy settings of
	// the environment apply.
	Proxy ProxyFunc
	// ProxyKey describes the settings behind Proxy, which cannot be compared.
	// Providers with the same vault and ProxyKey share a client.
	ProxyKey string
}

var _ scaleset.JWTProvider = (*AppJWTProvider)(nil)

// NewAppJWTProvider creates an AppJWTProvider from a key identifier.
func NewAppJWTProvider(clientID, keyID string) (*AppJWTProvider, error) {
	if clientID == "" {
		return nil, errors.New("client ID is required")
	}
	parsed, err := ParseKeyID(keyID)
	if err != nil {
		return nil, err
	}
	return &AppJWTProvider{ClientID: clientID, KeyID: parsed}, nil
}

// Token creates a JWT for GitHub App authentication, signed by Azure Key Vault.
func (p *AppJWTProvider) Token(ctx context.Context) (string, error) {
	signer, err := keySignerFor(p.KeyID.VaultURL, p.Proxy, p.ProxyKey)
	if err != nil {
		return "", err
	}

	issuedAt := time.Now().Add(-time.Minute)
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, &jwt.RegisteredClaims{
		IssuedAt:  jwt.NewNumericDate(issuedAt),
		ExpiresAt: jwt.NewNumericDate(issuedAt.Add(9 * time.Minute)),
		Issuer:    p.ClientID,
	})
	signingString, err := token.SigningString()
	if err != nil {
		return "", fmt.Errorf("failed to build JWT signing string: %w", err)
	}

	digest := sha256.Sum256([]byte(signingString))
	signature, err := sign(ctx, signer, p.KeyID, digest[:])
	if err != nil {
		return "", fmt.Errorf("failed to sign JWT with Azure Key Vault key %q: %w", p.KeyID, err)
	}
	return signingString + "." + token.EncodeSegment(signature), nil
}

func sign(ctx context.Context, signer keySigner, keyID KeyID, digest []byte) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, signTimeout)
	defer cancel()

	algorithm := azkeys.SignatureAlgorithmRS256
	res, err := signer.Sign(ctx, keyID.Name, keyID.Version, azkeys.SignParameters{
		Algorithm: &algorithm,
		Value:     digest,
	}, nil)
	if err != nil {
		return nil, err
	}
	if len(res.Result) == 0 {
		return nil, errors.New("sign operation returned no signature")
	}
	if res.KID != nil {
		signedWith, err := ParseKeyID(string(*res.KID))
		if err != nil {
			return nil, fmt.Errorf("sign operation returned an invalid key identifier: %w", err)
		}
		if signedWith.Name != keyID.Name || (keyID.Version != "" && signedWith.Version != keyID.Version) {
			return nil, fmt.Errorf("sign operation used key %q", signedWith)
		}
	}
	return res.Result, nil
}
