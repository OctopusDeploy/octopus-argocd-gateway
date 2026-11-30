package argocd

import (
	"strings"

	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/samber/lo"
)

const OctopusAnnotationsPrefix = "argo.octopus.com/"

// InjectAnnotations injects Octopus prefixed annotations from the source object
func InjectAnnotations(application *v1alpha1.Application, annotations map[string]string) *v1alpha1.Application {
	octopusAnnotations := lo.PickBy(annotations, func(key string, value string) bool {
		return strings.HasPrefix(key, OctopusAnnotationsPrefix)
	})
	// We want the application annotations to win in the event of a conflict
	application.Annotations = lo.Assign(octopusAnnotations, application.Annotations)
	return application
}

func HasOctopusAnnotations(annotations map[string]string) bool {
	return lo.SomeBy(lo.Keys(annotations), func(key string) bool {
		return strings.HasPrefix(key, OctopusAnnotationsPrefix)
	})
}

// DestinationClusterId returns the identifier used to look up an application's destination cluster.
// Argo CD gives Name precedence over Server when both are set.
func DestinationClusterId(destination v1alpha1.ApplicationDestination) (string, ClusterIdType) {
	if destination.Name != "" {
		return destination.Name, ClusterIdName
	}
	return destination.Server, ClusterIdServer
}
