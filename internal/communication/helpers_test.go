package communication

import (
	"net"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/OctopusDeploy/octopus-grpc/go/pkg/connection"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/health/grpc_health_v1"

	"github.com/OctopusDeploy/octopus-argocd-gateway/internal/configuration"
	"github.com/OctopusDeploy/octopus-argocd-gateway/internal/testutilities"
)

func TestHTTPSTLS_SucceedsWithValidTLSServer(t *testing.T) {
	srv := httptest.NewTLSServer(nil)
	defer srv.Close()
	err := TestHTTPSTLS(t.Context(), srv.Listener.Addr().String(), 5*time.Second, true)
	require.NoError(t, err)
}

func TestHTTPSTLS_FailsForUnreachableAddress(t *testing.T) {
	err := TestHTTPSTLS(t.Context(), "127.0.0.1:1", 5*time.Second, false)
	assert.Error(t, err)
}

func TestEnsureValidOctopusConnection_SucceedsWhenOctopusIsServing(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	server := grpc.NewServer()
	grpc_health_v1.RegisterHealthServer(server, health.NewServer())
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)

	config := octopusConfig(listener.Addr().String())
	conn := newOctopusConnection(t, config)

	err = ensureValidOctopusConnection(t.Context(), testutilities.CreateTestLogger(), config, conn)

	require.NoError(t, err)
}

func TestEnsureValidOctopusConnection_FailsFastWithTheCause(t *testing.T) {
	config := octopusConfig("127.0.0.1:1")
	conn := newOctopusConnection(t, config)
	start := time.Now()

	err := ensureValidOctopusConnection(t.Context(), testutilities.CreateTestLogger(), config, conn)

	require.Error(t, err)
	assert.Less(t, time.Since(start), connectionValidationDialTimeout)
	assert.ErrorContains(t, err, "127.0.0.1:1")
	assert.ErrorContains(t, err, "connection refused")
}

func octopusConfig(url string) *configuration.Configuration {
	return &configuration.Configuration{
		Gateway: configuration.GatewayConfig{
			OctopusGrpcUrl:          url,
			OctopusGrpcTlsPlaintext: true,
		},
	}
}

func newOctopusConnection(t *testing.T, config *configuration.Configuration) *grpc.ClientConn {
	t.Helper()

	conn, err := connection.New(connection.Config{
		ServerURL: config.Gateway.OctopusGrpcUrl,
		TLS:       connection.TLSConfig{Plaintext: true},
	}, testutilities.CreateTestLogger())
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	return conn.Get()
}

func TestSanitizeGrpcUrl_ShouldStripGrpcPrefix(t *testing.T) {
	// Arrange
	test := "GrPc://my-url-gRPC.com"
	expected := "my-url-grpc.com"

	// Act
	result := SanitizeGrpcUrl(test)

	// Assert
	cmp.Equal(expected, result)
}
