package azurekeyvault

import (
	"net/http"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/security/keyvault/azkeys"
)

var NewWorkloadCredential = newWorkloadCredential

// UseKeyVaultClient makes signing build its Key Vault clients from the given
// credential, transport and options until the test ends.
func UseKeyVaultClient(t *testing.T, credential azcore.TokenCredential, transport *http.Transport, options azkeys.ClientOptions) {
	t.Helper()

	keySignersMu.Lock()
	originalCredential, originalTransport, originalOptions := newCredential, newHTTPTransport, keyClientOptions
	newCredential = func(policy.ClientOptions) (azcore.TokenCredential, error) { return credential, nil }
	newHTTPTransport = transport.Clone
	keyClientOptions = func() azkeys.ClientOptions { return options }
	keySigners = map[keySignerKey]keySigner{}
	keySignersMu.Unlock()

	t.Cleanup(func() {
		keySignersMu.Lock()
		newCredential, newHTTPTransport, keyClientOptions = originalCredential, originalTransport, originalOptions
		keySigners = map[keySignerKey]keySigner{}
		keySignersMu.Unlock()
	})
}
