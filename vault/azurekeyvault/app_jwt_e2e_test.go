package azurekeyvault_test

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/actions/actions-runner-controller/apis/actions.github.com/v1alpha1/appconfig"
	listenerconfig "github.com/actions/actions-runner-controller/cmd/ghalistener/config"
	"github.com/actions/actions-runner-controller/controllers/actions.github.com/multiclient"
	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
)

const testInstallationID = 42

// fakeGitHub serves what a client needs to reach the Actions service as a
// GitHub App: the installation token, the registration token, the admin
// connection, and one Actions service endpoint.
type fakeGitHub struct {
	server *httptest.Server

	mu      sync.Mutex
	appJWTs []string
}

func newFakeGitHub(t *testing.T) *fakeGitHub {
	t.Helper()

	gh := &fakeGitHub{}
	mux := http.NewServeMux()
	respond := func(w http.ResponseWriter, status int, body any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body)
	}

	mux.HandleFunc(fmt.Sprintf("POST /api/v3/app/installations/%d/access_tokens", testInstallationID), func(w http.ResponseWriter, r *http.Request) {
		gh.mu.Lock()
		gh.appJWTs = append(gh.appJWTs, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		gh.mu.Unlock()
		respond(w, http.StatusCreated, map[string]any{"token": "installation-token", "expires_at": time.Now().Add(time.Hour)})
	})
	mux.HandleFunc("POST /api/v3/orgs/org/actions/runners/registration-token", func(w http.ResponseWriter, r *http.Request) {
		respond(w, http.StatusCreated, map[string]any{"token": "registration-token", "expires_at": time.Now().Add(time.Hour)})
	})
	mux.HandleFunc("POST /api/v3/actions/runner-registration", func(w http.ResponseWriter, r *http.Request) {
		adminToken, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.RegisteredClaims{
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
		}).SignedString([]byte("fake actions service"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		respond(w, http.StatusOK, map[string]string{"url": gh.server.URL + "/tenant", "token": adminToken})
	})
	mux.HandleFunc("GET /tenant/_apis/runtime/runnergroups/", func(w http.ResponseWriter, r *http.Request) {
		respond(w, http.StatusOK, map[string]any{"count": 1, "value": []map[string]any{{"id": 1, "name": "default"}}})
	})

	gh.server = httptest.NewServer(mux)
	t.Cleanup(gh.server.Close)
	return gh
}

func (gh *fakeGitHub) configURL() string {
	return gh.server.URL + "/org"
}

func (gh *fakeGitHub) receivedAppJWTs() []string {
	gh.mu.Lock()
	defer gh.mu.Unlock()
	return append([]string(nil), gh.appJWTs...)
}

// appConfigWithoutPrivateKey is the GitHub config secret of this mode: it
// names the key, and holds no key material.
func appConfigWithoutPrivateKey(t *testing.T, kv *fakeKeyVault) *appconfig.AppConfig {
	t.Helper()

	appConfig, err := appconfig.FromSecret(&corev1.Secret{Data: map[string][]byte{
		"github_app_id":                  []byte(testClientID),
		"github_app_installation_id":     []byte(fmt.Sprint(testInstallationID)),
		"github_app_azure_key_vault_key": []byte(kv.keyID(fakeKeyVersion)),
	}})
	require.NoError(t, err)
	require.Empty(t, appConfig.AppPrivateKey)
	return appConfig
}

func TestControllerAuthenticatesWithAzureKeyVaultKey(t *testing.T) {
	kv := newFakeKeyVault(t)
	gh := newFakeGitHub(t)

	client, err := multiclient.NewScaleset().GetClientFor(t.Context(), &multiclient.ClientForOptions{
		GithubConfigURL: gh.configURL(),
		AppConfig:       *appConfigWithoutPrivateKey(t, kv),
		Namespace:       "namespace",
	})
	require.NoError(t, err)

	group, err := client.GetRunnerGroupByName(t.Context(), "default")
	require.NoError(t, err)
	assert.Equal(t, "default", group.Name)

	appJWTs := gh.receivedAppJWTs()
	require.Len(t, appJWTs, 1)
	requireValidAppJWT(t, appJWTs[0], kv)
	kv.requireOnlySigned(t, fakeKeyVersion)
}

func TestControllerSignsThroughTheScaleSetProxy(t *testing.T) {
	kv := newFakeKeyVault(t)
	github := newFakeGitHub(t)
	proxy := newFakeProxy(t)
	vaultHost := strings.TrimPrefix(kv.server.URL, "https://")

	client, err := multiclient.NewScaleset().GetClientFor(t.Context(), &multiclient.ClientForOptions{
		GithubConfigURL: github.configURL(),
		AppConfig:       *appConfigWithoutPrivateKey(t, kv),
		Namespace:       "namespace",
		ProxyFunc:       proxy.through(vaultHost),
		ProxyKey:        "proxy",
	})
	require.NoError(t, err)

	_, err = client.GetRunnerGroupByName(t.Context(), "default")
	require.NoError(t, err)

	appJWTs := github.receivedAppJWTs()
	require.Len(t, appJWTs, 1)
	requireValidAppJWT(t, appJWTs[0], kv)
	assert.Equal(t, []string{vaultHost}, proxy.tunnelled(), "the controller must reach the vault through the proxy of the scale set")
}

func TestListenerAuthenticatesWithAzureKeyVaultKey(t *testing.T) {
	kv := newFakeKeyVault(t)
	gh := newFakeGitHub(t)

	// The listener reads its configuration from the file the controller writes.
	written, err := json.Marshal(listenerconfig.Config{
		ConfigureURL:                gh.configURL(),
		AppConfig:                   appConfigWithoutPrivateKey(t, kv),
		EphemeralRunnerSetNamespace: "namespace",
		EphemeralRunnerSetName:      "runner-set",
		RunnerScaleSetID:            1,
	})
	require.NoError(t, err)
	assert.NotContains(t, string(written), "PRIVATE KEY")
	path := filepath.Join(t.TempDir(), "config.json")
	require.NoError(t, os.WriteFile(path, written, 0o600))

	config, err := listenerconfig.Read(t.Context(), path)
	require.NoError(t, err)
	assert.Empty(t, config.AppPrivateKey)

	client, err := config.ActionsClient(slog.New(slog.DiscardHandler))
	require.NoError(t, err)

	group, err := client.GetRunnerGroupByName(t.Context(), "default")
	require.NoError(t, err)
	assert.Equal(t, "default", group.Name)

	appJWTs := gh.receivedAppJWTs()
	require.Len(t, appJWTs, 1)
	requireValidAppJWT(t, appJWTs[0], kv)
	kv.requireOnlySigned(t, fakeKeyVersion)
}
