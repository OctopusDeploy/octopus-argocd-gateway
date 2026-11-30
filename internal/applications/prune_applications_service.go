package applications

import (
	"context"
	"log/slog"
	"time"

	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/samber/lo"

	"github.com/OctopusDeploy/octopus-argocd-gateway/internal/argocd"
	"github.com/OctopusDeploy/octopus-argocd-gateway/internal/octopus"
	pb "github.com/OctopusDeploy/octopus-argocd-gateway/internal/protos"
)

type applicationService interface {
	ListApplications(applicationProject string) (*v1alpha1.ApplicationList, error)
}

// PruneOptions configures annotated-only pruning. The zero value reports every application.
type PruneOptions struct {
	// AnnotatedOnly reports only applications with Octopus annotations, so Octopus prunes the rest.
	AnnotatedOnly bool
	// LookupTimeout bounds each cluster and project lookup made to check for inherited annotations.
	LookupTimeout time.Duration
}

type PruneApplicationsService struct {
	logger             *slog.Logger
	ctx                context.Context
	applicationService applicationService
	clusterService     argocd.ClusterService
	projectService     argocd.ProjectService
	client             pb.PruneApplicationsServiceClient
	argoClient         argocd.Client
	opts               PruneOptions
}

func NewPruneApplicationsService(
	logger *slog.Logger,
	ctx context.Context,
	octopusClient octopus.Client,
	argoClient argocd.Client,
	opts PruneOptions,
) (*PruneApplicationsService, error) {
	return &PruneApplicationsService{
		logger:             logger,
		ctx:                ctx,
		applicationService: argoClient.Applications(),
		clusterService:     argoClient.Clusters(),
		projectService:     argoClient.Projects(),
		client:             octopusClient.PruneApplications(),
		argoClient:         argoClient,
		opts:               opts,
	}, nil
}

func (s PruneApplicationsService) PruneApplications() (*pb.PruneApplicationsResponse, error) {
	s.logger.Info("Pruning stale applications from Octopus Server")

	// A fresh checker per pass so its lookup cache never serves annotations older than this prune.
	var checker *annotationChecker
	if s.opts.AnnotatedOnly {
		checker = newAnnotationChecker(
			s.ctx, s.logger, s.clusterService, s.projectService, s.opts.LookupTimeout,
		)
	}

	projects := s.argoClient.AvailableProjects()
	var currentApplicationUids []*pb.ApplicationUid
	if len(projects) == 0 {
		// Global-token mode: one unfiltered list call covers every project.
		appUids, err := s.getApplicationUidsForProject("", checker)
		if err != nil {
			return nil, err
		}
		currentApplicationUids = appUids
	} else {
		for _, projectName := range projects {
			projectAppUids, err := s.getApplicationUidsForProject(projectName, checker)
			if err != nil {
				return nil, err
			}

			currentApplicationUids = append(currentApplicationUids, projectAppUids...)
		}
	}
	s.logger.With(slog.Any("applicationUids", currentApplicationUids)).Debug("Current Argo CD Application UIDs")

	request := &pb.PruneApplicationsRequest{
		CurrentApplicationUids: currentApplicationUids,
	}
	response, err := s.client.PruneStaleApplications(s.ctx, request)
	if err != nil {
		return nil, err
	}

	return response, nil
}

func (s PruneApplicationsService) getApplicationUidsForProject(
	projectName string,
	checker *annotationChecker,
) ([]*pb.ApplicationUid, error) {
	appList, err := s.applicationService.ListApplications(projectName)
	if err != nil {
		return nil, err
	}

	apps := appList.Items
	if checker != nil {
		apps = lo.Filter(apps, func(item v1alpha1.Application, _ int) bool {
			return checker.isAnnotated(&item)
		})
		s.logger.Info("Reporting only Octopus-annotated applications to Octopus Server",
			slog.String("project", projectName),
			slog.Int("annotated", len(apps)),
			slog.Int("total", len(appList.Items)))
	}

	currentApplicationUids := lo.Map(apps, func(item v1alpha1.Application, i int) *pb.ApplicationUid {
		return &pb.ApplicationUid{Value: string(item.UID)}
	})

	return currentApplicationUids, nil
}
