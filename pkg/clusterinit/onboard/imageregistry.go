package onboard

import (
	"context"
	"fmt"
	"path"

	"github.com/sirupsen/logrus"

	"github.com/openshift/ci-tools/pkg/clusterinit/clusterinstall"
	cinitmanifest "github.com/openshift/ci-tools/pkg/clusterinit/manifest"
	"github.com/openshift/ci-tools/pkg/clusterinit/types"
)

const (
	registryS3Region         = "us-east-1"
	registryS3RegionEndpoint = "https://2209d6dda25891dee55b086a469130de.r2.cloudflarestorage.com"
)

func registryS3StorageSpec(clusterName string) map[string]any {
	return map[string]any{
		"managementState": "Managed",
		"s3": map[string]any{
			"bucket":         fmt.Sprintf("%s-image-registry", clusterName),
			"encrypt":        true,
			"region":         registryS3Region,
			"regionEndpoint": registryS3RegionEndpoint,
			"trustedCA": map[string]any{
				"name": "",
			},
			"virtualHostedStyle": false,
		},
	}
}

type imageRegistryGenerator struct {
	clusterInstall *clusterinstall.ClusterInstall
}

func (s *imageRegistryGenerator) Name() string {
	return "image-registry"
}

func (s *imageRegistryGenerator) Skip() types.SkipStep {
	return s.clusterInstall.Onboard.ImageRegistry.SkipStep
}

func (s *imageRegistryGenerator) ExcludedManifests() types.ExcludeManifest {
	return s.clusterInstall.Onboard.ImageRegistry.ExcludeManifest
}

func (s *imageRegistryGenerator) Patches() []cinitmanifest.Patch {
	return s.clusterInstall.Onboard.ImageRegistry.Patches
}

func (s *imageRegistryGenerator) Generate(ctx context.Context, log *logrus.Entry) (map[string][]any, error) {
	pathToManifests := make(map[string][]any)
	basePath := ImageRegistryManifestsPath(s.clusterInstall.Onboard.ReleaseRepo, s.clusterInstall.ClusterName)

	pathToManifests[path.Join(basePath, "config-cluster.yaml")] = s.configClusterManifests()
	pathToManifests[path.Join(basePath, "imagepruner-cluster.yaml")] = s.imagePrunerManifests()

	return pathToManifests, nil
}

func (s *imageRegistryGenerator) imagePrunerManifests() []any {
	return []any{
		map[string]any{
			"spec": map[string]any{
				"successfulJobsHistoryLimit": 3,
				"suspend":                    false,
				"failedJobsHistoryLimit":     3,
				"keepTagRevisions":           3,
				"schedule":                   "",
			},
			"apiVersion": "imageregistry.operator.openshift.io/v1",
			"kind":       "ImagePruner",
			"metadata": map[string]any{
				"name": "cluster",
			},
		},
	}
}

func (s *imageRegistryGenerator) configClusterManifests() []any {
	if *s.clusterInstall.Onboard.OSD {
		clusterName := s.clusterInstall.ClusterName
		return []any{
			map[string]any{
				"spec": map[string]any{
					"managementState": "Managed",
					"replicas":        2,
					"routes": []any{
						map[string]any{
							"secretName": "public-route-tls",
							"hostname":   fmt.Sprintf("registry.%s.ci.openshift.org", clusterName),
							"name":       fmt.Sprintf("registry-%s-ci-openshift-org", clusterName),
						},
					},
				},
				"apiVersion": "imageregistry.operator.openshift.io/v1",
				"kind":       "Config",
				"metadata": map[string]any{
					"name": "cluster",
				},
			},
		}
	}
	return []any{
		map[string]any{
			"apiVersion": "imageregistry.operator.openshift.io/v1",
			"kind":       "Config",
			"metadata": map[string]any{
				"name": "cluster",
			},
			"spec": map[string]any{
				"routes": []any{
					map[string]any{
						"hostname":   fmt.Sprintf("registry.%s.ci.openshift.org", s.clusterInstall.ClusterName),
						"name":       "public-routes",
						"secretName": "public-route-tls",
					},
				},
				"tolerations": []any{
					map[string]any{
						"effect":   "NoSchedule",
						"key":      "node-role.kubernetes.io/infra",
						"operator": "Exists",
					},
				},
				"affinity": map[string]any{
					"podAntiAffinity": map[string]any{
						"preferredDuringSchedulingIgnoredDuringExecution": []any{
							map[string]any{
								"podAffinityTerm": map[string]any{
									"labelSelector": map[string]any{
										"matchExpressions": []any{
											map[string]any{
												"key":      "docker-registry",
												"operator": "In",
												"values": []any{
													"default",
												},
											},
										},
									},
									"topologyKey": "kubernetes.io/hostname",
								},
								"weight": 100,
							},
						},
					},
				},
				"logLevel":         "Normal",
				"operatorLogLevel": "Normal",
				"managementState":  "Managed",
				"nodeSelector": map[string]any{
					"node-role.kubernetes.io/infra": "",
				},
				"replicas": 5,
				"storage":  registryS3StorageSpec(s.clusterInstall.ClusterName),
			},
		},
	}
}

func NewImageRegistryGenerator(clusterInstall *clusterinstall.ClusterInstall) *imageRegistryGenerator {
	return &imageRegistryGenerator{clusterInstall: clusterInstall}
}
