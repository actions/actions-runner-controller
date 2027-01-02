package azurekeyvault_test

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/security/keyvault/azkeys"
	"github.com/actions/actions-runner-controller/vault/azurekeyvault"
	"github.com/stretchr/testify/require"
)

const (
	fakeKeyName    = "github-app"
	fakeKeyVersion = "0123456789abcdef0123456789abcdef"
	fakeToken      = "fake-access-token"
)

// fakeKeyVault serves the sign operation of the Azure Key Vault keys API and
// nothing else. The private key exists only inside the fake, like a
// non-exportable key exists only inside the vault.
type fakeKeyVault struct {
	server *httptest.Server
	key    *rsa.PrivateKey

	// intercept, when set, may answer a sign request in place of the fake.
	intercept func(w http.ResponseWriter, attempt int) bool

	mu       sync.Mutex
	requests []string
	signs    int
}

func newFakeKeyVault(t *testing.T) *fakeKeyVault {
	t.Helper()

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	kv := &fakeKeyVault{key: key}
	kv.server = httptest.NewTLSServer(http.HandlerFunc(kv.handle))
	t.Cleanup(kv.server.Close)

	transport, ok := kv.server.Client().Transport.(*http.Transport)
	require.True(t, ok)
	azurekeyvault.UseKeyVaultClient(t, fakeCredential{}, transport, azkeys.ClientOptions{
		ClientOptions: azcore.ClientOptions{
			Retry: policy.RetryOptions{
				RetryDelay:    time.Millisecond,
				MaxRetryDelay: time.Millisecond,
			},
		},
		// The fake is served from a loopback address, not from a vault domain.
		DisableChallengeResourceVerification: true,
	})

	return kv
}

func (kv *fakeKeyVault) keyID(version string) string {
	id := kv.server.URL + "/keys/" + fakeKeyName
	if version != "" {
		id += "/" + version
	}
	return id
}

func (kv *fakeKeyVault) publicKey() *rsa.PublicKey {
	return &kv.key.PublicKey
}

// seen returns every request the fake received, as "METHOD path".
func (kv *fakeKeyVault) seen() []string {
	kv.mu.Lock()
	defer kv.mu.Unlock()
	return append([]string(nil), kv.requests...)
}

func (kv *fakeKeyVault) handle(w http.ResponseWriter, r *http.Request) {
	kv.mu.Lock()
	kv.requests = append(kv.requests, r.Method+" "+r.URL.Path)
	kv.mu.Unlock()

	if r.Header.Get("Authorization") == "" {
		w.Header().Set("WWW-Authenticate", `Bearer authorization="https://login.microsoftonline.com/fake-tenant", resource="https://vault.azure.net"`)
		kv.fail(w, http.StatusUnauthorized, "Unauthorized", "request is missing a bearer token")
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+fakeToken {
		kv.fail(w, http.StatusUnauthorized, "Unauthorized", "unknown bearer token")
		return
	}

	// /keys/{name}/{version}/sign, or /keys/{name}/sign for the latest version.
	segments := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if r.Method != http.MethodPost || len(segments) < 3 || len(segments) > 4 || segments[0] != "keys" || segments[len(segments)-1] != "sign" || r.URL.Query().Get("api-version") == "" {
		kv.fail(w, http.StatusNotFound, "NotFound", "the fake only serves the sign operation")
		return
	}
	name, version := segments[1], ""
	if len(segments) == 4 {
		version = segments[2]
	}
	if name != fakeKeyName || (version != "" && version != fakeKeyVersion) {
		kv.fail(w, http.StatusNotFound, "KeyNotFound", "key not found")
		return
	}

	kv.mu.Lock()
	kv.signs++
	attempt := kv.signs
	kv.mu.Unlock()
	if kv.intercept != nil && kv.intercept(w, attempt) {
		return
	}

	var body struct {
		Algorithm string `json:"alg"`
		Value     string `json:"value"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		kv.fail(w, http.StatusBadRequest, "BadParameter", err.Error())
		return
	}
	digest, err := base64.RawURLEncoding.DecodeString(body.Value)
	if err != nil || body.Algorithm != "RS256" || len(digest) != crypto.SHA256.Size() {
		kv.fail(w, http.StatusBadRequest, "BadParameter", "expected a SHA-256 digest to sign with RS256")
		return
	}
	signature, err := rsa.SignPKCS1v15(rand.Reader, kv.key, crypto.SHA256, digest)
	if err != nil {
		kv.fail(w, http.StatusInternalServerError, "InternalServerError", err.Error())
		return
	}

	kv.respond(w, http.StatusOK, map[string]string{
		"kid":   kv.keyID(fakeKeyVersion),
		"value": base64.RawURLEncoding.EncodeToString(signature),
	})
}

func (kv *fakeKeyVault) fail(w http.ResponseWriter, status int, code, message string) {
	kv.respond(w, status, map[string]any{"error": map[string]string{"code": code, "message": message}})
}

func (kv *fakeKeyVault) respond(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// requireOnlySigned fails the test if the fake saw anything but sign
// operations on the expected key, in particular a read of a secret or of key
// material.
func (kv *fakeKeyVault) requireOnlySigned(t *testing.T, version string) {
	t.Helper()

	want := fmt.Sprintf("POST /keys/%s/sign", fakeKeyName)
	if version != "" {
		want = fmt.Sprintf("POST /keys/%s/%s/sign", fakeKeyName, version)
	}
	requests := kv.seen()
	require.NotEmpty(t, requests, "the key vault must have been asked to sign")
	for _, request := range requests {
		require.Equal(t, want, request, "the key vault must only be asked to sign")
	}
}

var credentialRequests atomic.Int32

type fakeCredential struct{}

func (fakeCredential) GetToken(context.Context, policy.TokenRequestOptions) (azcore.AccessToken, error) {
	credentialRequests.Add(1)
	return azcore.AccessToken{Token: fakeToken, ExpiresOn: time.Now().Add(time.Hour)}, nil
}

// fakeProxy is an HTTP proxy that tunnels CONNECT requests and records their targets.
type fakeProxy struct {
	server *httptest.Server

	mu       sync.Mutex
	connects []string
}

func newFakeProxy(t *testing.T) *fakeProxy {
	t.Helper()

	proxy := &fakeProxy{}
	proxy.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			http.Error(w, "the fake proxy only tunnels", http.StatusMethodNotAllowed)
			return
		}
		proxy.mu.Lock()
		proxy.connects = append(proxy.connects, r.Host)
		proxy.mu.Unlock()

		upstream, err := net.Dial("tcp", r.Host)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer upstream.Close()

		hijacker, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "cannot hijack", http.StatusInternalServerError)
			return
		}
		client, _, err := hijacker.Hijack()
		if err != nil {
			return
		}
		defer client.Close()

		if _, err := client.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n")); err != nil {
			return
		}
		done := make(chan struct{}, 2)
		go func() { _, _ = io.Copy(upstream, client); done <- struct{}{} }()
		go func() { _, _ = io.Copy(client, upstream); done <- struct{}{} }()
		<-done
	}))
	t.Cleanup(proxy.server.Close)
	return proxy
}

// through returns a proxy function that sends requests for the given host
// through the fake proxy and everything else directly.
func (p *fakeProxy) through(host string) func(*http.Request) (*url.URL, error) {
	return func(r *http.Request) (*url.URL, error) {
		if r.URL.Host != host {
			return nil, nil
		}
		return url.Parse(p.server.URL)
	}
}

// tunnelled returns the targets of the tunnels the proxy opened.
func (p *fakeProxy) tunnelled() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.connects...)
}
