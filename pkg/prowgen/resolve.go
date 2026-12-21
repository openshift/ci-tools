package prowgen

import (
	"fmt"

	prowconfig "sigs.k8s.io/prow/pkg/config"

	"github.com/openshift/ci-tools/pkg/api"
	"github.com/openshift/ci-tools/pkg/registry"
)

// ResolveAndGenerateJobs resolves registry inputs and generates Prow job definitions.
func ResolveAndGenerateJobs(resolver registry.Resolver, configSpec *api.ReleaseBuildConfiguration, info *api.Metadata) (*prowconfig.JobConfig, error) {
	if resolver == nil {
		return GenerateJobs(configSpec, info, unavailableClusterProfile)
	}
	resolved, err := registry.ResolveConfig(resolver, *configSpec)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve configuration: %w", err)
	}
	profiles := clusterProfileLookup{resolver: resolver}
	return GenerateJobs(&resolved, info, profiles.resolve)
}

func unavailableClusterProfile(string) (*api.ClusterProfile, error) {
	return nil, fmt.Errorf("cluster profile resolver not available")
}

type clusterProfileLookup struct {
	resolver registry.Resolver
}

func (p clusterProfileLookup) resolve(name string) (*api.ClusterProfile, error) {
	profile, err := p.resolver.ResolveClusterProfile(name)
	if err != nil {
		return nil, err
	}
	return &profile, nil
}
