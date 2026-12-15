package communication

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/argoproj/argo-cd/v3/pkg/apiclient/version"
	"go.uber.org/multierr"
	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/health/grpc_health_v1"

	"github.com/OctopusDeploy/octopus-argocd-gateway/internal/configuration"
	"github.com/OctopusDeploy/octopus-argocd-gateway/internal/logger"
)

var connectionValidationDialTimeout = 5 * time.Second

func SanitizeGrpcUrl(url string) string {
	// remove any leading grpc:// as it's not required
	sanitizedUrl := strings.TrimPrefix(strings.ToLower(url), "grpc://")

	// If port is unspecified, assume the most likely port
	if parts := strings.Split(sanitizedUrl, ":"); len(parts) == 1 {
		sanitizedUrl += ":443"
	}

	return sanitizedUrl
}

func logConnectionConfiguration(logger *slog.Logger, config *configuration.Configuration) {
	octopusConfig := map[string]string{
		"OctopusUrl":            config.Gateway.OctopusGrpcUrl,
		"OctopusThumbprint":     config.Gateway.OctopusGrpcThumbprint,
		"OctopusPinCertificate": fmt.Sprintf("%t", config.Gateway.OctopusGrpcPinCertificate),
		"OctopusPlaintext":      fmt.Sprintf("%t", config.Gateway.OctopusGrpcTlsPlaintext),
	}

	argoCDConfig := map[string]string{
		"ArgoCDUrl":       config.Gateway.ArgoCdServerUrl,
		"ArgoCDInsecure":  fmt.Sprintf("%t", config.Gateway.ArgoCdServerTlsInsecure),
		"ArgoCDPlaintext": fmt.Sprintf("%t", config.Gateway.ArgoCdServerTlsPlainText),
	}

	logger.Info(
		"Validating connection to Octopus and Argo CD using the following config:",
		slog.Any("octopusConfig", octopusConfig),
		slog.Any("argoCDConfig", argoCDConfig),
	)
}

// EnsureValidTlsConfiguration only returns an error when Octopus is unreachable, so services that don't rely on Argo CD still run
func EnsureValidTlsConfiguration(
	ctx context.Context,
	log *slog.Logger,
	config *configuration.Configuration,
	octopusConn *grpc.ClientConn,
	argoCdVersionService argoCdVersionService,
) error {
	logConnectionConfiguration(log, config)
	// Octopus
	octopusError := ensureValidOctopusConnection(ctx, log, config, octopusConn)

	// Argo
	argoError := ensureValidArgoCdConnection(ctx, log, config, argoCdVersionService)

	if octopusError != nil {
		logger.LogMultiError(
			log,
			"Gateway failed to connect to Octopus, this could be due to the Octopus instance being unavailable or a TLS configuration issue, for help please see https://oc.to/argo-cd-gateway-troubleshooting",
			octopusError,
		)
	}

	if argoError != nil {
		logger.LogMultiError(
			log,
			"Gateway failed to connect to Argo CD, this could be due to the Argo CD instance being unavailable or a TLS configuration issue, for help please see https://oc.to/argo-cd-gateway-troubleshooting",
			argoError,
		)
	}

	if octopusError != nil && argoError != nil {
		return fmt.Errorf(
			"failed to connect to both Octopus %s and Argo CD %s",
			config.Gateway.OctopusGrpcUrl,
			config.Gateway.ArgoCdServerUrl,
		)
	} else if octopusError != nil {
		return fmt.Errorf("failed to connect to Octopus %s", config.Gateway.OctopusGrpcUrl)
	}

	return nil
}

func ensureValidOctopusConnection(
	ctx context.Context,
	log *slog.Logger,
	config *configuration.Configuration,
	conn *grpc.ClientConn,
) error {
	if config.Gateway.OctopusGrpcTlsPlaintext {
		log.Info("Validating connection to Octopus using a plain text connection...")
	} else if config.Gateway.OctopusGrpcPinCertificate {
		log.Info("Validating connection to Octopus using a TLS connection with a pinned certificate...")
	} else {
		log.Info("Validating connection to Octopus using a secure TLS connection...")
	}

	ctx, cancel := context.WithTimeout(ctx, connectionValidationDialTimeout)
	defer cancel()

	resp, err := grpc_health_v1.NewHealthClient(conn).Check(
		ctx,
		&grpc_health_v1.HealthCheckRequest{},
		grpc.WaitForReady(false),
	)
	if err == nil && resp.GetStatus() != grpc_health_v1.HealthCheckResponse_SERVING {
		err = fmt.Errorf("octopus server reported %s", resp.GetStatus())
	}

	if err != nil {
		return fmt.Errorf(
			"error validating connection to Octopus %s: %w",
			SanitizeGrpcUrl(config.Gateway.OctopusGrpcUrl),
			err,
		)
	}

	return nil
}

type argoCdVersionService interface {
	GetVersion(ctx context.Context) (*version.VersionMessage, error)
}

func ensureValidArgoCdConnection(
	ctx context.Context,
	log *slog.Logger,
	config *configuration.Configuration,
	versionService argoCdVersionService,
) error {
	grpcWebMode := config.Gateway.ArgoCdGrpcWeb || config.Gateway.ArgoCdGrpcWebRootPath != ""

	switch {
	case config.Gateway.ArgoCdServerTlsPlainText:
		log.Info("Validating connection to Argo CD using a plain text connection...")
	case config.Gateway.ArgoCdServerTlsInsecure && grpcWebMode:
		log.Info("Validating connection to Argo CD using HTTPS without certificate verification (gRPC-Web mode)...")
	case config.Gateway.ArgoCdServerTlsInsecure:
		log.Info("Validating connection to Argo CD using a TLS connection without certificate verification...")
	case grpcWebMode:
		log.Info("Validating connection to Argo CD using HTTPS (gRPC-Web mode)...")
	default:
		log.Info("Validating connection to Argo CD using a secure TLS connection...")
	}

	ctx, cancel := context.WithTimeout(ctx, connectionValidationDialTimeout)
	defer cancel()

	if _, err := versionService.GetVersion(ctx); err != nil {
		return fmt.Errorf(
			"error validating connection to Argo CD %s: %w",
			SanitizeGrpcUrl(config.Gateway.ArgoCdServerUrl),
			err,
		)
	}

	return nil
}

func WaitForReady(ctx context.Context, conn *grpc.ClientConn) error {
	for {
		state := conn.GetState()
		if state == connectivity.Ready {
			return nil
		}
		if !conn.WaitForStateChange(ctx, state) {
			return fmt.Errorf(
				"timed out while waiting for the connection to be ready, this could be due to misconfigured TLS or the target host %s is unavailable: %w",
				conn.Target(),
				ctx.Err(),
			)
		}
	}
}

func monitorConnectionState(ctx context.Context, logger *slog.Logger, conn *grpc.ClientConn) {
	for {
		state := conn.GetState()
		logger.Info("Connection state change", slog.Any("target", conn.Target()), slog.Any("state", state))
		if !conn.WaitForStateChange(ctx, state) {
			return
		}
	}
}

// WaitForReadyConnections waits until connections become READY or the context ends.
// If argoCdGrpcConn is nil (gRPC-Web via local proxy), only the Octopus connection is checked.
func WaitForReadyConnections(
	ctx context.Context,
	logger *slog.Logger,
	octopusGrpcConn, argoCdGrpcConn *grpc.ClientConn,
) error {
	type result struct {
		ready bool
		err   error
	}

	octopusCh := make(chan result, 1)
	go func() {
		octopusGrpcConn.Connect()
		if err := WaitForReady(ctx, octopusGrpcConn); err != nil {
			_ = octopusGrpcConn.Close()
			octopusCh <- result{ready: false, err: err}
			return
		}
		octopusCh <- result{ready: true}
	}()
	go monitorConnectionState(ctx, logger, octopusGrpcConn)

	octopusResult := <-octopusCh

	if argoCdGrpcConn == nil {
		if !octopusResult.ready {
			return multierr.Combine(fmt.Errorf("failed to establish connection to Octopus"), octopusResult.err)
		}
		return nil
	}

	argoCh := make(chan result, 1)
	go func() {
		argoCdGrpcConn.Connect()
		if err := WaitForReady(ctx, argoCdGrpcConn); err != nil {
			_ = argoCdGrpcConn.Close()
			argoCh <- result{ready: false, err: err}
			return
		}
		argoCh <- result{ready: true}
	}()
	go monitorConnectionState(ctx, logger, argoCdGrpcConn)

	argoResult := <-argoCh

	if !octopusResult.ready || !argoResult.ready {
		return multierr.Combine(
			fmt.Errorf("failed to establish connections"),
			octopusResult.err,
			argoResult.err,
		)
	}

	return nil
}
