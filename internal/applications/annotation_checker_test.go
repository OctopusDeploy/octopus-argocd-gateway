package applications

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/types"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/OctopusDeploy/octopus-argocd-gateway/internal/argocd"
	"github.com/OctopusDeploy/octopus-argocd-gateway/internal/testutilities"
)

var octopusAnnotation = map[string]string{argocd.OctopusAnnotationsPrefix + "project": "p"}

type fakeClusterService struct {
	annotations map[string]map[string]string // server -> annotations
	err         error
	calls       int
}

func (f *fakeClusterService) GetCluster(
	_ context.Context,
	clusterId string,
	_ argocd.ClusterIdType,
) (*v1alpha1.Cluster, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	annotations, ok := f.annotations[clusterId]
	if !ok {
		return nil, fmt.Errorf("%w: get cluster", argocd.ErrNotFound)
	}
	return &v1alpha1.Cluster{Server: clusterId, Annotations: annotations}, nil
}

type fakeProjectService struct {
	annotations map[string]map[string]string // project -> annotations
	err         error
	calls       int
}

func (f *fakeProjectService) GetProject(_ context.Context, name string) (*v1alpha1.AppProject, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	annotations, ok := f.annotations[name]
	if !ok {
		return nil, fmt.Errorf("%w: get project", argocd.ErrPermissionDenied)
	}
	return &v1alpha1.AppProject{ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: annotations}}, nil
}

type fakeApplicationService struct {
	apps []v1alpha1.Application
}

func (f *fakeApplicationService) ListApplications(string) (*v1alpha1.ApplicationList, error) {
	return &v1alpha1.ApplicationList{Items: f.apps}, nil
}

func app(name, project, server string, annotations map[string]string) v1alpha1.Application {
	return v1alpha1.Application{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "argocd", UID: types.UID(name), Annotations: annotations},
		Spec: v1alpha1.ApplicationSpec{
			Project:     project,
			Destination: v1alpha1.ApplicationDestination{Server: server},
		},
	}
}

func newTestChecker(clusters *fakeClusterService, projects *fakeProjectService) *annotationChecker {
	return newAnnotationChecker(context.Background(), testutilities.CreateTestLogger(), clusters, projects, 0)
}

func TestAnnotationChecker_DetectsOwnAndInheritedAnnotations(t *testing.T) {
	clusters := &fakeClusterService{annotations: map[string]map[string]string{
		"https://annotated": octopusAnnotation,
		"https://plain":     {"unrelated.example.com/key": "v"},
	}}
	projects := &fakeProjectService{annotations: map[string]map[string]string{
		"annotated-project": octopusAnnotation,
		"plain-project":     {},
	}}
	checker := newTestChecker(clusters, projects)

	tests := []struct {
		name string
		app  v1alpha1.Application
		want bool
	}{
		{"own annotations", app("a", "plain-project", "https://plain", octopusAnnotation), true},
		{"cluster annotations", app("b", "plain-project", "https://annotated", nil), true},
		{"project annotations", app("c", "annotated-project", "https://plain", nil), true},
		{"no annotations", app("d", "plain-project", "https://plain", nil), false},
		{"missing cluster and project", app("e", "unknown-project", "https://unknown", nil), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, checker.isAnnotated(&tt.app))
		})
	}
}

func TestAnnotationChecker_CachesLookups(t *testing.T) {
	clusters := &fakeClusterService{annotations: map[string]map[string]string{"https://plain": {}}}
	projects := &fakeProjectService{annotations: map[string]map[string]string{"plain-project": {}}}
	checker := newTestChecker(clusters, projects)

	for i := 0; i < 100; i++ {
		a := app(fmt.Sprintf("app-%d", i), "plain-project", "https://plain", nil)
		assert.False(t, checker.isAnnotated(&a))
	}

	assert.Equal(t, 1, clusters.calls)
	assert.Equal(t, 1, projects.calls)
}

func TestAnnotationChecker_KeepsApplicationWhenLookupFails(t *testing.T) {
	t.Run("cluster", func(t *testing.T) {
		checker := newTestChecker(&fakeClusterService{err: errors.New("unavailable")}, &fakeProjectService{})
		a := app("a", "p", "https://x", nil)
		assert.True(t, checker.isAnnotated(&a))
	})

	t.Run("project", func(t *testing.T) {
		clusters := &fakeClusterService{annotations: map[string]map[string]string{"https://x": {}}}
		checker := newTestChecker(clusters, &fakeProjectService{err: errors.New("unavailable")})
		a := app("a", "p", "https://x", nil)
		assert.True(t, checker.isAnnotated(&a))
	})
}

func TestGetApplicationUidsForProject_FiltersOnlyWhenCheckerProvided(t *testing.T) {
	appService := &fakeApplicationService{apps: []v1alpha1.Application{
		app("annotated", "p", "https://plain", octopusAnnotation),
		app("plain", "p", "https://plain", nil),
	}}
	clusters := &fakeClusterService{annotations: map[string]map[string]string{"https://plain": {}}}
	projects := &fakeProjectService{annotations: map[string]map[string]string{"p": {}}}
	service := PruneApplicationsService{logger: testutilities.CreateTestLogger(), applicationService: appService}

	all, err := service.getApplicationUidsForProject("p", nil)
	require.NoError(t, err)
	assert.Len(t, all, 2)

	filtered, err := service.getApplicationUidsForProject("p", newTestChecker(clusters, projects))
	require.NoError(t, err)
	require.Len(t, filtered, 1)
	assert.Equal(t, "annotated", filtered[0].Value)
}

// hangingClusterService never answers, like an Argo CD server that accepts the call but doesn't respond.
type hangingClusterService struct{}

func (hangingClusterService) GetCluster(
	ctx context.Context,
	_ string,
	_ argocd.ClusterIdType,
) (*v1alpha1.Cluster, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestAnnotationChecker_TimesOutHungLookupAndKeepsApplication(t *testing.T) {
	checker := newAnnotationChecker(
		context.Background(), testutilities.CreateTestLogger(), hangingClusterService{}, &fakeProjectService{},
		50*time.Millisecond,
	)
	a := app("a", "p", "https://x", nil)

	start := time.Now()
	assert.True(t, checker.isAnnotated(&a))
	assert.Less(t, time.Since(start), time.Second)
}
