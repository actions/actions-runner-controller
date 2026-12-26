package actions

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash/crc32"
	"sync"
	"time"

	kms "cloud.google.com/go/kms/apiv1"
	"cloud.google.com/go/kms/apiv1/kmspb"
	"github.com/actions/scaleset"
	"github.com/golang-jwt/jwt/v5"
	"github.com/googleapis/gax-go/v2"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

type kmsSignClient interface {
	AsymmetricSign(ctx context.Context, req *kmspb.AsymmetricSignRequest, opts ...gax.CallOption) (*kmspb.AsymmetricSignResponse, error)
}

var newKMSSignClient = func(ctx context.Context) (kmsSignClient, error) {
	return kms.NewKeyManagementClient(ctx)
}

var (
	kmsClientMu     sync.Mutex
	sharedKMSClient kmsSignClient
)

// One client per process: clients are rebuilt whenever credentials change,
// so a per-client gRPC connection would leak.
func getKMSSignClient() (kmsSignClient, error) {
	kmsClientMu.Lock()
	defer kmsClientMu.Unlock()
	if sharedKMSClient != nil {
		return sharedKMSClient, nil
	}
	c, err := newKMSSignClient(context.Background())
	if err != nil {
		return nil, fmt.Errorf("failed to create Google Cloud KMS client: %w", err)
	}
	sharedKMSClient = c
	return c, nil
}

const kmsSignTimeout = 30 * time.Second

// GCPKMSJWTProvider signs GitHub App JWTs with Google Cloud KMS AsymmetricSign, so the
// private key never leaves KMS.
//
// It does not use scaleset.SignerJWTProvider because that requires the public
// key, which roles/cloudkms.signer is not allowed to read.
// https://cloud.google.com/kms/docs/create-validate-signatures
type GCPKMSJWTProvider struct {
	ClientID string
	// KeyVersion is a Google Cloud KMS CryptoKeyVersion resource name.
	KeyVersion string
}

var _ scaleset.JWTProvider = (*GCPKMSJWTProvider)(nil)

func (p *GCPKMSJWTProvider) Token(ctx context.Context) (string, error) {
	client, err := getKMSSignClient()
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
	signature, err := kmsSign(ctx, client, p.KeyVersion, digest[:])
	if err != nil {
		return "", fmt.Errorf("failed to sign JWT: %w", err)
	}
	return signingString + "." + token.EncodeSegment(signature), nil
}

var crc32cTable = crc32.MakeTable(crc32.Castagnoli)

func crc32c(data []byte) int64 {
	return int64(crc32.Checksum(data, crc32cTable))
}

func kmsSign(ctx context.Context, client kmsSignClient, keyVersion string, digest []byte) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, kmsSignTimeout)
	defer cancel()

	req := &kmspb.AsymmetricSignRequest{
		Name: keyVersion,
		Digest: &kmspb.Digest{
			Digest: &kmspb.Digest_Sha256{Sha256: digest},
		},
		DigestCrc32C: wrapperspb.Int64(crc32c(digest)),
	}
	res, err := client.AsymmetricSign(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("AsymmetricSign failed: %w", err)
	}
	// https://cloud.google.com/kms/docs/data-integrity-guidelines
	if !res.VerifiedDigestCrc32C || res.Name != req.Name {
		return nil, errors.New("AsymmetricSign: request corrupted in transit")
	}
	if res.SignatureCrc32C == nil || crc32c(res.Signature) != res.SignatureCrc32C.Value {
		return nil, errors.New("AsymmetricSign: response corrupted in transit")
	}
	return res.Signature, nil
}
