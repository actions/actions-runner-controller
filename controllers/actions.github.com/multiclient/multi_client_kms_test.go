package multiclient

import (
	"context"
	"testing"

	"github.com/actions/actions-runner-controller/apis/actions.github.com/v1alpha1/appconfig"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testKMSKey = "projects/p/locations/global/keyRings/r/cryptoKeys/k/cryptoKeyVersions/1"

func kmsClientOptions(kmsKey string) *ClientForOptions {
	return &ClientForOptions{
		GithubConfigURL: "https://github.com/org",
		Namespace:       "namespace",
		AppConfig: appconfig.AppConfig{
			AppID:             "1",
			AppInstallationID: 2,
			AppKMSKey:         kmsKey,
		},
	}
}

func TestClientForOptionsIdentifier_kmsKey(t *testing.T) {
	a, err := kmsClientOptions(testKMSKey).identifier()
	require.NoError(t, err)
	b, err := kmsClientOptions(testKMSKey + "0").identifier()
	require.NoError(t, err)
	assert.NotEqual(t, a, b)
}

func TestGetClientFor_kmsKey(t *testing.T) {
	client, err := NewScaleset().GetClientFor(context.Background(), kmsClientOptions(testKMSKey))
	require.NoError(t, err)
	assert.NotNil(t, client)
}
