package octopusdeploy

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGetHttpClient_HonoursProxyEnvironment(t *testing.T) {
	httpClient, err := getHttpClient()
	require.NoError(t, err)

	transport, ok := httpClient.Transport.(*http.Transport)
	require.True(t, ok)
	require.NotNil(t, transport.Proxy)
}
