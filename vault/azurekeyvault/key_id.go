package azurekeyvault

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

// KeyID identifies a key held by Azure Key Vault or Managed HSM.
type KeyID struct {
	// VaultURL is the base URL of the vault, for example https://my-vault.vault.azure.net.
	VaultURL string
	// Name is the name of the key.
	Name string
	// Version is the version of the key. When empty, the vault uses the latest version.
	Version string
}

var (
	keyNamePattern    = regexp.MustCompile(`^[0-9A-Za-z-]{1,127}$`)
	keyVersionPattern = regexp.MustCompile(`^[0-9A-Za-z]{1,64}$`)
)

// ParseKeyID parses a key identifier of the form
// https://{vault}/keys/{name} or https://{vault}/keys/{name}/{version}.
func ParseKeyID(id string) (KeyID, error) {
	u, err := url.Parse(id)
	if err != nil {
		return KeyID{}, fmt.Errorf("failed to parse key identifier: %w", err)
	}
	if u.Scheme != "https" {
		return KeyID{}, errors.New("key identifier must use the https scheme")
	}
	if u.Host == "" {
		return KeyID{}, errors.New("key identifier must contain the vault host")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return KeyID{}, errors.New("key identifier must not contain user info, a query or a fragment")
	}

	segments := strings.Split(strings.Trim(u.Path, "/"), "/")
	if (len(segments) != 2 && len(segments) != 3) || segments[0] != "keys" {
		return KeyID{}, errors.New("key identifier path must be /keys/{name} or /keys/{name}/{version}")
	}

	keyID := KeyID{
		VaultURL: "https://" + u.Host,
		Name:     segments[1],
	}
	if !keyNamePattern.MatchString(keyID.Name) {
		return KeyID{}, fmt.Errorf("key name %q is not valid", keyID.Name)
	}
	if len(segments) == 3 {
		keyID.Version = segments[2]
		if !keyVersionPattern.MatchString(keyID.Version) {
			return KeyID{}, fmt.Errorf("key version %q is not valid", keyID.Version)
		}
	}

	return keyID, nil
}

func (k KeyID) String() string {
	id := k.VaultURL + "/keys/" + k.Name
	if k.Version != "" {
		id += "/" + k.Version
	}
	return id
}
