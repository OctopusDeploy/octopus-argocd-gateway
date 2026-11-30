package applications

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"

	"github.com/OctopusDeploy/octopus-argocd-gateway/internal/argocd"
)

// Cluster visibility depends on the project-scoped token, so the project is part of the key.
type clusterCacheKey struct {
	project string
	id      string
	idType  argocd.ClusterIdType
}

// defaultLookupTimeout matches the event handler's default per-event timeout.
const defaultLookupTimeout = 30 * time.Second

// annotationChecker decides whether an application has Octopus annotations of its own or inherited from its
// destination cluster or AppProject. Results are cached because thousands of applications typically share a
// handful of clusters and projects.
type annotationChecker struct {
	ctx            context.Context
	logger         *slog.Logger
	clusterService argocd.ClusterService
	projectService argocd.ProjectService
	lookupTimeout  time.Duration
	clusters       map[clusterCacheKey]bool
	projects       map[string]bool
}

func newAnnotationChecker(
	ctx context.Context,
	logger *slog.Logger,
	clusterService argocd.ClusterService,
	projectService argocd.ProjectService,
	lookupTimeout time.Duration,
) *annotationChecker {
	if lookupTimeout <= 0 {
		lookupTimeout = defaultLookupTimeout
	}
	return &annotationChecker{
		ctx:            ctx,
		logger:         logger,
		clusterService: clusterService,
		projectService: projectService,
		lookupTimeout:  lookupTimeout,
		clusters:       map[clusterCacheKey]bool{},
		projects:       map[string]bool{},
	}
}

// isAnnotated fails open: if a lookup errors for any reason other than not-found or permission-denied, the
// application is treated as annotated so a transient Argo CD failure never causes Octopus to prune it.
func (c *annotationChecker) isAnnotated(app *v1alpha1.Application) bool {
	if argocd.HasOctopusAnnotations(app.Annotations) {
		return true
	}

	ctx := c.ctx
	if project := app.Spec.Project; project != "" {
		ctx = argocd.WithArgoProject(c.ctx, project)
	}

	clusterAnnotated, err := c.clusterAnnotated(ctx, app)
	if err != nil {
		c.logger.Warn("Failed to get cluster while checking for Octopus annotations; keeping application",
			slog.String("application", app.QualifiedName()), slog.Any("error", err))
		return true
	}
	if clusterAnnotated {
		return true
	}

	projectAnnotated, err := c.projectAnnotated(ctx, app.Spec.GetProject())
	if err != nil {
		c.logger.Warn("Failed to get project while checking for Octopus annotations; keeping application",
			slog.String("application", app.QualifiedName()), slog.Any("error", err))
		return true
	}
	return projectAnnotated
}

func (c *annotationChecker) clusterAnnotated(ctx context.Context, app *v1alpha1.Application) (bool, error) {
	id, idType := argocd.DestinationClusterId(app.Spec.Destination)
	key := clusterCacheKey{project: app.Spec.Project, id: id, idType: idType}
	if annotated, ok := c.clusters[key]; ok {
		return annotated, nil
	}

	// The gRPC client has no per-call deadline, so one hung lookup would otherwise stall every later prune.
	lookupCtx, cancel := context.WithTimeout(ctx, c.lookupTimeout)
	defer cancel()
	cluster, err := c.clusterService.GetCluster(lookupCtx, id, idType)
	if err != nil && !isMissing(err) {
		return false, err
	}
	annotated := err == nil && argocd.HasOctopusAnnotations(cluster.Annotations)
	c.clusters[key] = annotated
	return annotated, nil
}

func (c *annotationChecker) projectAnnotated(ctx context.Context, name string) (bool, error) {
	if annotated, ok := c.projects[name]; ok {
		return annotated, nil
	}

	lookupCtx, cancel := context.WithTimeout(ctx, c.lookupTimeout)
	defer cancel()
	project, err := c.projectService.GetProject(lookupCtx, name)
	if err != nil && !isMissing(err) {
		return false, err
	}
	annotated := err == nil && argocd.HasOctopusAnnotations(project.Annotations)
	c.projects[name] = annotated
	return annotated, nil
}

// isMissing matches the errors the event handler also treats as "no annotations to inherit".
func isMissing(err error) bool {
	return errors.Is(err, argocd.ErrNotFound) || errors.Is(err, argocd.ErrPermissionDenied)
}
