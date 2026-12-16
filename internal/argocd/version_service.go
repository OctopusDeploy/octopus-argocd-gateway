package argocd

import (
	"context"
	"log/slog"

	"github.com/argoproj/argo-cd/v3/pkg/apiclient/version"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/emptypb"
)

type VersionService interface {
	GetVersion(ctx context.Context) (*version.VersionMessage, error)
}

type versionServiceImpl struct {
	logger   *slog.Logger
	grpcConn *grpc.ClientConn
	client   version.VersionServiceClient
}

func newVersionService(
	logger *slog.Logger,
	grpcConn *grpc.ClientConn,
) VersionService {
	return &versionServiceImpl{
		logger:   logger,
		grpcConn: grpcConn,
		client:   version.NewVersionServiceClient(grpcConn),
	}
}

func (v *versionServiceImpl) GetVersion(ctx context.Context) (*version.VersionMessage, error) {
	v.logger.Debug("Get Argo CD version")
	ctx = WithArgoProject(ctx, UnscopedProjectAuthToken)

	versionResponse, err := v.client.Version(ctx, &emptypb.Empty{})
	if err != nil {
		return nil, err
	}

	return versionResponse, nil
}
