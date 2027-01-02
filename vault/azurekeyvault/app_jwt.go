package azurekeyvault

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/Azure/azure-sdk-for-go/sdk/security/keyvault/azkeys"
	"github.com/actions/scaleset"
	"github.com/golang-jwt/jwt/v5"
)

// keySigner is the part of the Azure Key Vault keys API that signing needs.
type keySigner interface {
	Sign(ctx context.Context, name string, version string, parameters azkeys.SignParameters, options *azkeys.SignOptions) (azkeys.SignResponse, error)
}

// newKeySigner creates the client that signs with keys of one vault.
// It authenticates as the identity of the workload, never with a stored secret.
var newKeySigner = func(vaultURL string) (keySigner, error) {
	credential, err := newWorkloadCredential()
	if err != nil {
		return nil, fmt.Errorf("failed to create Azure credential: %w", err)
	}
	client, err := azkeys.NewClient(vaultURL, credential, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create Azure Key Vault keys client: %w", err)
	}
	return client, nil
}

// newWorkloadCredential uses workload identity when the pod has a federated
// token, and a managed identity otherwise. AZURE_CLIENT_ID selects a
// user-assigned managed identity.
func newWorkloadCredential() (azcore.TokenCredential, error) {
	if os.Getenv("AZURE_FEDERATED_TOKEN_FILE") != "" {
		return azidentity.NewWorkloadIdentityCredential(nil)
	}

	var options *azidentity.ManagedIdentityCredentialOptions
	if clientID := os.Getenv("AZURE_CLIENT_ID"); clientID != "" {
		options = &azidentity.ManagedIdentityCredentialOptions{ID: azidentity.ClientID(clientID)}
	}
	return azidentity.NewManagedIdentityCredential(options)
}

var (
	keySignersMu sync.Mutex
	keySigners   = map[string]keySigner{}
)

// One client per vault for the process: the clients of the Actions service are
// rebuilt whenever their configuration changes, and each Key Vault client
// keeps its own token cache.
func keySignerFor(vaultURL string) (keySigner, error) {
	keySignersMu.Lock()
	defer keySignersMu.Unlock()

	if signer, ok := keySigners[vaultURL]; ok {
		return signer, nil
	}
	signer, err := newKeySigner(vaultURL)
	if err != nil {
		return nil, err
	}
	keySigners[vaultURL] = signer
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
	signer, err := keySignerFor(p.KeyID.VaultURL)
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
