package onboard

import (
	"context"
	"fmt"
	"path"

	"github.com/sirupsen/logrus"

	"github.com/openshift/ci-tools/pkg/clusterinit/clusterinstall"
	cinitmanifest "github.com/openshift/ci-tools/pkg/clusterinit/manifest"
	cinittypes "github.com/openshift/ci-tools/pkg/clusterinit/types"
)

type multiarchBuilderControllerGenerator struct {
	clusterInstall *clusterinstall.ClusterInstall
}

func (s *multiarchBuilderControllerGenerator) Name() string {
	return "multiarch-builder-controller"
}

func (s *multiarchBuilderControllerGenerator) Skip() cinittypes.SkipStep {
	return s.clusterInstall.Onboard.MultiarchBuilderController.SkipStep
}

func (s *multiarchBuilderControllerGenerator) ExcludedManifests() cinittypes.ExcludeManifest {
	return s.clusterInstall.Onboard.MultiarchBuilderController.ExcludeManifest
}

func (s *multiarchBuilderControllerGenerator) Patches() []cinitmanifest.Patch {
	return s.clusterInstall.Onboard.MultiarchBuilderController.Patches
}

func (s *multiarchBuilderControllerGenerator) Generate(ctx context.Context, log *logrus.Entry) (map[string][]any, error) {
	manifestsPath := MultiarchBuilderControllerManifestsPath(s.clusterInstall.Onboard.ReleaseRepo, s.clusterInstall.ClusterName)
	pathToManifests := make(map[string][]any)

	manifests := s.rbacManifests()
	pathToManifests[path.Join(manifestsPath, "000_mabc-updater_rbac.yaml")] = manifests

	manifests = s.deploymentManifests(s.clusterInstall.ClusterName)
	pathToManifests[path.Join(manifestsPath, "100_deploy.yaml")] = manifests

	return pathToManifests, nil
}

func (s *multiarchBuilderControllerGenerator) deploymentManifests(clusterName string) []any {
	secretName := fmt.Sprintf("multi-arch-builder-controller-%s-registry-credentials", clusterName)
	return []any{
		map[string]any{
			"apiVersion": "apps/v1",
			"kind":       "Deployment",
			"metadata": map[string]any{
				"name":      "multi-arch-builder-controller",
				"namespace": "ci",
			},
			"spec": map[string]any{
				"template": map[string]any{
					"metadata": map[string]any{
						"labels": map[string]any{
							"app": "multi-arch-builder-controller",
						},
					},
					"spec": map[string]any{
						"serviceAccountName": "multi-arch-builder-controller",
						"volumes": []any{
							map[string]any{
								"name": "docker-config",
								"secret": map[string]any{
									"secretName": secretName,
								},
							},
						},
						"containers": []any{
							map[string]any{
								"args": []any{
									"--dry-run=false",
								},
								"image":           "quay-proxy.ci.openshift.org/openshift/ci:ci_multi-arch-builder-controller_latest",
								"imagePullPolicy": "Always",
								"name":            "multi-arch-builder-controller",
								"resources": map[string]any{
									"limits": map[string]any{
										"cpu":    "100m",
										"memory": "128Mi",
									},
									"requests": map[string]any{
										"cpu":    "100m",
										"memory": "128Mi",
									},
								},
								"volumeMounts": []any{
									map[string]any{
										"mountPath": "/.docker/config.json",
										"name":      "docker-config",
										"readOnly":  true,
										"subPath":   ".dockerconfigjson",
									},
								},
							},
						},
						"nodeSelector": map[string]any{
							"kubernetes.io/arch": "amd64",
						},
					},
				},
				"replicas": 1,
				"selector": map[string]any{
					"matchLabels": map[string]any{
						"app": "multi-arch-builder-controller",
					},
				},
			},
		},
	}
}

func (s *multiarchBuilderControllerGenerator) rbacManifests() []any {
	return []any{
		map[string]any{
			"metadata": map[string]any{
				"name": "mabc-updater",
			},
			"rules": []any{
				map[string]any{
					"apiGroups": []any{
						"ci.openshift.io",
					},
					"resources": []any{
						"multiarchbuildconfigs",
					},
					"verbs": []any{
						"*",
					},
				},
			},
			"apiVersion": "rbac.authorization.k8s.io/v1",
			"kind":       "ClusterRole",
		},
		map[string]any{
			"apiVersion": "v1",
			"kind":       "ServiceAccount",
			"metadata": map[string]any{
				"name":      "mabc-updater",
				"namespace": "ci",
			},
		},
		map[string]any{
			"roleRef": map[string]any{
				"apiGroup": "rbac.authorization.k8s.io",
				"kind":     "ClusterRole",
				"name":     "mabc-updater",
			},
			"subjects": []any{
				map[string]any{
					"kind":      "ServiceAccount",
					"name":      "mabc-updater",
					"namespace": "ci",
				},
			},
			"apiVersion": "rbac.authorization.k8s.io/v1",
			"kind":       "ClusterRoleBinding",
			"metadata": map[string]any{
				"name":      "self-provisioner-mabc-updater",
				"namespace": "ci",
			},
		},
	}
}

func NewMultiarchBuilderControllerGenerator(clusterInstall *clusterinstall.ClusterInstall) *multiarchBuilderControllerGenerator {
	return &multiarchBuilderControllerGenerator{clusterInstall: clusterInstall}
}
