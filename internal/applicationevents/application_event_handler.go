package applicationevents

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"

	"github.com/OctopusDeploy/octopus-argocd-gateway/internal/applications"
	"github.com/OctopusDeploy/octopus-argocd-gateway/internal/argocd"
	"github.com/OctopusDeploy/octopus-argocd-gateway/internal/metrics"
	"github.com/OctopusDeploy/octopus-argocd-gateway/internal/octopus"
	pb "github.com/OctopusDeploy/octopus-argocd-gateway/internal/protos"
	"github.com/OctopusDeploy/octopus-argocd-gateway/internal/runner"
)

// DefaultEventTimeout caps per-event platform I/O (cluster lookup + Octopus send).
// Without it, a server that accepts but never responds blocks a worker indefinitely — keepalive cannot detect this.
const DefaultEventTimeout = 30 * time.Second

type missingClusterKey struct {
	id     string
	idType argocd.ClusterIdType
}

type Handler struct {
	logger                *slog.Logger
	ctx                   context.Context
	client                pb.ApplicationEventServiceClient
	clusterService        argocd.ClusterService
	projectService        argocd.ProjectService
	metrics               metrics.Metrics
	eventTimeout          time.Duration
	annotatedOnly         bool
	sentAnnotated         uidSet
	loggedMissingClusters sync.Map
	loggedMissingProjects sync.Map
}

// uidSet tracks applications Octopus currently holds as annotated, so losing the annotations can be turned
// into a delete. It lives in memory only; after a restart the startup prune covers anything it forgot.
// A plain map is used over sync.Map because it is about half the memory per entry.
type uidSet struct {
	mu   sync.Mutex
	uids map[types.UID]struct{}
}

func (s *uidSet) add(uid types.UID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.uids == nil {
		s.uids = make(map[types.UID]struct{})
	}
	s.uids[uid] = struct{}{}
}

func (s *uidSet) remove(uid types.UID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.uids, uid)
}

func (s *uidSet) contains(uid types.UID) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.uids[uid]
	return ok
}

// NewRunner starts the application event pipeline. When annotatedOnly is set, only applications carrying
// argo.octopus.com/* annotations (directly or inherited from their cluster or AppProject) are sent to
// Octopus, and the resync prune reports only those applications so Octopus drops the rest.
func NewRunner(
	logger *slog.Logger,
	ctx context.Context,
	octopusClient octopus.Client,
	argoClient argocd.Client,
	m metrics.Metrics,
	dispatcherCfg DispatcherConfig,
	eventTimeout time.Duration,
	annotatedOnly bool,
	opts ...octopus.RunnerOption,
) octopus.Runner {
	if eventTimeout <= 0 {
		eventTimeout = DefaultEventTimeout
	}

	// All project streams share one dispatcher; project is derived per-event from Spec.Project to pick the correct auth token.
	// ctx is detached (WithoutCancel) so drain-time sends are not cancelled when ctx is cancelled to trigger the drain.
	handler := &Handler{
		logger:         logger,
		ctx:            context.WithoutCancel(ctx),
		client:         octopusClient.ApplicationEvents(),
		clusterService: argoClient.Clusters(),
		projectService: argoClient.Projects(),
		metrics:        m,
		eventTimeout:   eventTimeout,
		annotatedOnly:  annotatedOnly,
	}

	dispatcher := NewDispatchingHandler(handler, logger, m, "application_events", dispatcherCfg)
	dispatcher.Start(ctx)

	// Periodically refreshes the all applications by listing and pushing them through the event service and also runs an application prune
	// to ensure that Octopus always has the most up-to-date view of Argo CD applications
	if pruneService, err := applications.NewPruneApplicationsService(
		logger,
		ctx,
		octopusClient,
		argoClient,
		annotatedOnly,
	); err != nil {
		logger.Error("Failed to create prune service; application resync disabled", slog.Any("error", err))
	} else {
		go newDefaultResyncer(logger, argoClient, dispatcher, pruneService).run(ctx)
	}

	var inner runner.Runner
	projects := argoClient.AvailableProjects()
	if len(projects) == 0 {
		src := argoClient.ApplicationsWatchSource()
		inner = runner.NewWatchRunner(src, dispatcher, logger, ctx, opts...)
	} else {
		// Each project needs its own authenticated stream, but all feed the shared dispatcher.
		subs := make([]runner.Runner, 0, len(projects))
		for _, p := range projects {
			ctxWithProj := argocd.WithArgoProject(ctx, p)
			src := argoClient.ApplicationsWatchSource()
			subs = append(subs, runner.NewWatchRunner(src, dispatcher, logger, ctxWithProj, opts...))
		}
		inner = runner.NewMultiRunner(ctx, subs)
	}

	// Wrap so shutdown blocks on the dispatcher draining before returning to the gateway's wait group.
	return &drainingRunner{inner: inner, dispatcher: dispatcher}
}

// drainingRunner ensures the dispatcher drains its queue before the gateway's wait group unblocks on shutdown.
// Without it, the process could exit while workers are still sending events enqueued just before shutdown.
type drainingRunner struct {
	inner      runner.Runner
	dispatcher *DispatchingHandler
}

func (r *drainingRunner) Start() {
	r.inner.Start()
	r.dispatcher.WaitForDrain()
}

func (r *drainingRunner) Errors() <-chan error {
	return r.inner.Errors()
}

func (r *drainingRunner) Context() context.Context {
	return r.inner.Context()
}

func (h *Handler) ProcessMessage(eventMsg *v1alpha1.ApplicationWatchEvent) error {
	h.metrics.IncApplicationEventsByType(eventMsg.Type)

	// Project comes from the application (not context) to select the correct project-scoped Argo CD auth token.
	eventCtx := h.ctx
	if project := eventMsg.Application.Spec.Project; project != "" {
		eventCtx = argocd.WithArgoProject(h.ctx, project)
	}

	// eventTimeout is the only deadline here — the context is detached and the gRPC client has no per-call deadline.
	// The > 0 guard is for tests that construct Handler directly without going through NewRunner.
	if h.eventTimeout > 0 {
		var cancel context.CancelFunc
		eventCtx, cancel = context.WithTimeout(eventCtx, h.eventTimeout)
		defer cancel()
	}

	logger := h.logger.With(
		slog.Any("eventType", eventMsg.Type),
		slog.String("application", eventMsg.Application.QualifiedName()),
	)
	clusterId, clusterIdType := argocd.DestinationClusterId(eventMsg.Application.Spec.Destination)

	// Set when a lookup fails for a reason other than not-found/permission-denied, meaning inherited
	// annotations are unknown. The annotated-only filter fails open in that case rather than drop the event.
	inheritedAnnotationsUnknown := false

	cluster, err := h.clusterService.GetCluster(eventCtx, clusterId, clusterIdType)
	switch {
	case err == nil:
		eventMsg.Application = *argocd.InjectAnnotations(&eventMsg.Application, cluster.Annotations)
	case errors.Is(err, argocd.ErrPermissionDenied):
		fallthrough
	case errors.Is(err, argocd.ErrNotFound):
		key := missingClusterKey{id: clusterId, idType: clusterIdType}
		if _, alreadyLogged := h.loggedMissingClusters.LoadOrStore(key, struct{}{}); !alreadyLogged {
			project, ok := argocd.ArgoProjectFromContext(eventCtx)
			if !ok {
				project = "Global"
			}
			logger.Info(
				"No ArgoCD cluster matches application destination. This is likely due to missing permissions.",
				slog.String("clusterId", clusterId),
				slog.Any("clusterIdType", clusterIdType),
				slog.Any("Project", project),
			)
		}
	default:
		inheritedAnnotationsUnknown = true
		logger.Error("Failed to get cluster", slog.Any("error", err))
	}

	projectName := eventMsg.Application.Spec.GetProject()
	appProject, err := h.projectService.GetProject(eventCtx, projectName)
	switch {
	case err == nil:
		eventMsg.Application = *argocd.InjectAnnotations(&eventMsg.Application, appProject.Annotations)
	case errors.Is(err, argocd.ErrPermissionDenied):
		fallthrough
	case errors.Is(err, argocd.ErrNotFound):
		if _, alreadyLogged := h.loggedMissingProjects.LoadOrStore(projectName, struct{}{}); !alreadyLogged {
			logger.Info(
				"No ArgoCD project matches the application's project. This is likely due to missing permissions.",
				slog.String("project", projectName),
			)
		}
	default:
		inheritedAnnotationsUnknown = true
		logger.Error("Failed to get project", slog.Any("error", err))
	}

	// May be swapped for a synthetic delete below. eventMsg itself is never rewritten, because the dispatcher
	// retries with it and the retry must re-evaluate the original event.
	sendEvent := eventMsg
	uid := eventMsg.Application.UID

	// Deletes are rare and cheap, so they're always forwarded to guarantee Octopus never keeps an
	// application that Argo CD no longer has, regardless of its annotations.
	if h.annotatedOnly &&
		eventMsg.Type != watch.Deleted &&
		!inheritedAnnotationsUnknown &&
		!argocd.HasOctopusAnnotations(eventMsg.Application.Annotations) {
		if !h.sentAnnotated.contains(uid) {
			h.metrics.IncApplicationEventsFiltered(eventMsg.Type)
			logger.DebugContext(eventCtx, "Skipping application without Octopus annotations")
			return nil
		}

		// Octopus holds this application from when it was annotated. Remove it now rather than leave it
		// with stale scoping until the next resync prune.
		logger.InfoContext(eventCtx, "Application no longer has Octopus annotations, sending a delete to Octopus Deploy")
		sendEvent = &v1alpha1.ApplicationWatchEvent{Type: watch.Deleted, Application: eventMsg.Application}
	}

	logger.DebugContext(eventCtx, "Sending event to Octopus Deploy")
	eventJson, err := json.Marshal(sendEvent)
	if err != nil {
		logger.Error("Error marshalling application event to JSON", slog.Any("error", err))
		return nil
	}

	request := &pb.ApplicationEventUpdateRequest{
		EventPayloadJson: string(eventJson),
	}

	sendStart := time.Now()
	_, err = h.client.ApplicationEventUpdate(eventCtx, request)
	h.metrics.ObserveApplicationEventSendDuration(time.Since(sendStart).Seconds())
	if err != nil {
		h.metrics.IncApplicationEventsSent(sendEvent.Type, "error")
		logger.Error("Error sending application event to Octopus Deploy", slog.Any("error", err))
		// Return the error so the dispatcher retries with backoff rather than silently dropping the event.
		return err
	}

	// Only updated after a successful send so a failed delete is retried on the next attempt.
	if h.annotatedOnly {
		switch {
		case sendEvent.Type == watch.Deleted:
			h.sentAnnotated.remove(uid)
		case argocd.HasOctopusAnnotations(sendEvent.Application.Annotations):
			h.sentAnnotated.add(uid)
		}
	}

	h.metrics.IncApplicationEventsSent(sendEvent.Type, "success")
	logger.InfoContext(eventCtx, "Sent application event response")
	return nil
}
