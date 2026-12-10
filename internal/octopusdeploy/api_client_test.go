package octopusdeploy

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

// http.ProxyFromEnvironment reads the environment once per process, so this must
// stay the only test in the package that depends on the proxy variables.
func TestGetHttpClient_UsesProxyFromEnvironment(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://proxy.example:3128")

	httpClient, err := getHttpClient()
	require.NoError(t, err)

	transport, ok := httpClient.Transport.(*http.Transport)
	require.True(t, ok)
	require.NotNil(t, transport.Proxy)

	proxyURL, err := transport.Proxy(httptest.NewRequest(http.MethodGet, "https://octopus.example/api", nil))
	require.NoError(t, err)
	require.NotNil(t, proxyURL)
	require.Equal(t, "http://proxy.example:3128", proxyURL.String())
}
