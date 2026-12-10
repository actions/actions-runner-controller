package actions

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"testing"
	"time"

	"cloud.google.com/go/kms/apiv1/kmspb"
	"github.com/golang-jwt/jwt/v5"
	"github.com/googleapis/gax-go/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

const testKMSKeyVersion = "projects/p/locations/global/keyRings/r/cryptoKeys/k/cryptoKeyVersions/1"

// fakeKMS signs with a local RSA key, as Cloud KMS does for RSA_SIGN_PKCS1_2048_SHA256.
type fakeKMS struct {
	key      *rsa.PrivateKey
	calls    int
	tamper   func(*kmspb.AsymmetricSignResponse)
	signErr  error
	lastName string
}

func (f *fakeKMS) AsymmetricSign(_ context.Context, req *kmspb.AsymmetricSignRequest, _ ...gax.CallOption) (*kmspb.AsymmetricSignResponse, error) {
	f.calls++
	f.lastName = req.Name
	if f.signErr != nil {
		return nil, f.signErr
	}
	digest := req.Digest.GetSha256()
	sig, err := rsa.SignPKCS1v15(rand.Reader, f.key, crypto.SHA256, digest)
	if err != nil {
		return nil, err
	}
	res := &kmspb.AsymmetricSignResponse{
		Name:                 req.Name,
		Signature:            sig,
		SignatureCrc32C:      wrapperspb.Int64(crc32c(sig)),
		VerifiedDigestCrc32C: req.DigestCrc32C.GetValue() == crc32c(digest),
	}
	if f.tamper != nil {
		f.tamper(res)
	}
	return res, nil
}

func newTestRSAKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	return key
}

func verifyAppJWT(t *testing.T, token string, key *rsa.PrivateKey) *jwt.RegisteredClaims {
	t.Helper()
	claims := &jwt.RegisteredClaims{}
	parsed, err := jwt.ParseWithClaims(token, claims, func(tok *jwt.Token) (any, error) {
		assert.Equal(t, jwt.SigningMethodRS256, tok.Method)
		return &key.PublicKey, nil
	})
	require.NoError(t, err)
	require.True(t, parsed.Valid)
	return claims
}

func useFakeKMS(t *testing.T, fake *fakeKMS) {
	t.Helper()
	origFactory := newKMSSignClient
	kmsClientMu.Lock()
	origClient := sharedKMSClient
	sharedKMSClient = nil
	kmsClientMu.Unlock()
	newKMSSignClient = func(context.Context) (kmsSignClient, error) { return fake, nil }
	t.Cleanup(func() {
		newKMSSignClient = origFactory
		kmsClientMu.Lock()
		sharedKMSClient = origClient
		kmsClientMu.Unlock()
	})
}

func TestGCPKMSJWTProvider_token(t *testing.T) {
	key := newTestRSAKey(t)
	fake := &fakeKMS{key: key}
	useFakeKMS(t, fake)

	provider := &GCPKMSJWTProvider{ClientID: "123", KeyVersion: testKMSKeyVersion}
	for range 2 {
		signed, err := provider.Token(context.Background())
		require.NoError(t, err)
		claims := verifyAppJWT(t, signed, key)
		assert.Equal(t, "123", claims.Issuer)
		assert.WithinDuration(t, claims.IssuedAt.Add(9*time.Minute), claims.ExpiresAt.Time, 0)
	}
	assert.Equal(t, 2, fake.calls)
	assert.Equal(t, testKMSKeyVersion, fake.lastName)
}

func TestGCPKMSJWTProvider_clientCreatedOnce(t *testing.T) {
	fake := &fakeKMS{key: newTestRSAKey(t)}
	useFakeKMS(t, fake)
	created := 0
	newKMSSignClient = func(context.Context) (kmsSignClient, error) {
		created++
		return fake, nil
	}

	provider := &GCPKMSJWTProvider{ClientID: "123", KeyVersion: testKMSKeyVersion}
	for range 3 {
		_, err := provider.Token(context.Background())
		require.NoError(t, err)
	}
	assert.Equal(t, 1, created)
}

func TestGCPKMSJWTProvider_clientErrorIsRetried(t *testing.T) {
	fake := &fakeKMS{key: newTestRSAKey(t)}
	useFakeKMS(t, fake)
	fail := true
	newKMSSignClient = func(context.Context) (kmsSignClient, error) {
		if fail {
			return nil, errors.New("no credentials")
		}
		return fake, nil
	}

	provider := &GCPKMSJWTProvider{ClientID: "123", KeyVersion: testKMSKeyVersion}
	_, err := provider.Token(context.Background())
	require.ErrorContains(t, err, "no credentials")

	fail = false
	_, err = provider.Token(context.Background())
	require.NoError(t, err)
}

func TestKMSSign_rejectsCorruptedResponses(t *testing.T) {
	tt := map[string]func(*kmspb.AsymmetricSignResponse){
		"digest crc not verified": func(r *kmspb.AsymmetricSignResponse) { r.VerifiedDigestCrc32C = false },
		"different key name":      func(r *kmspb.AsymmetricSignResponse) { r.Name = "other" },
		"signature crc mismatch":  func(r *kmspb.AsymmetricSignResponse) { r.SignatureCrc32C = wrapperspb.Int64(0) },
		"signature crc missing":   func(r *kmspb.AsymmetricSignResponse) { r.SignatureCrc32C = nil },
	}
	for name, tamper := range tt {
		t.Run(name, func(t *testing.T) {
			client := &fakeKMS{key: newTestRSAKey(t), tamper: tamper}
			_, err := kmsSign(context.Background(), client, testKMSKeyVersion, make([]byte, 32))
			require.ErrorContains(t, err, "corrupted in transit")
		})
	}
}

func TestKMSSign_error(t *testing.T) {
	client := &fakeKMS{signErr: errors.New("permission denied")}
	_, err := kmsSign(context.Background(), client, testKMSKeyVersion, make([]byte, 32))
	require.ErrorContains(t, err, "permission denied")
}
