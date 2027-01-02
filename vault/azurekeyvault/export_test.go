package azurekeyvault

import (
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/security/keyvault/azkeys"
)

var NewWorkloadCredential = newWorkloadCredential

// UseKeyVaultClient makes signing use Key Vault clients built from the given
// credential and options until the test ends.
func UseKeyVaultClient(t *testing.T, credential azcore.TokenCredential, options *azkeys.ClientOptions) {
	t.Helper()

	keySignersMu.Lock()
	original := newKeySigner
	newKeySigner = func(vaultURL string) (keySigner, error) {
		return azkeys.NewClient(vaultURL, credential, options)
	}
	keySigners = map[string]keySigner{}
	keySignersMu.Unlock()

	t.Cleanup(func() {
		keySignersMu.Lock()
		newKeySigner = original
		keySigners = map[string]keySigner{}
		keySignersMu.Unlock()
	})
}
