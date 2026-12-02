package onboard

import (
	"context"
	"path"

	"github.com/sirupsen/logrus"

	"github.com/openshift/ci-tools/pkg/clusterinit/clusterinstall"
	cinitmanifest "github.com/openshift/ci-tools/pkg/clusterinit/manifest"
	"github.com/openshift/ci-tools/pkg/clusterinit/types"
)

type cloudabilityAgentGenerator struct {
	clusterInstall *clusterinstall.ClusterInstall
}

func (s *cloudabilityAgentGenerator) Name() string {
	return "cloudability-agent"
}

func (s *cloudabilityAgentGenerator) Skip() types.SkipStep {
	return s.clusterInstall.Onboard.CloudabilityAgent.SkipStep
}

func (s *cloudabilityAgentGenerator) ExcludedManifests() types.ExcludeManifest {
	return s.clusterInstall.Onboard.CloudabilityAgent.ExcludeManifest
}

func (s *cloudabilityAgentGenerator) Patches() []cinitmanifest.Patch {
	return s.clusterInstall.Onboard.CloudabilityAgent.Patches
}

func (s *cloudabilityAgentGenerator) Generate(ctx context.Context, log *logrus.Entry) (map[string][]any, error) {
	pathToManifests := make(map[string][]any)
	basePath := CloudabilityAgentManifestsPath(s.clusterInstall.Onboard.ReleaseRepo, s.clusterInstall.ClusterName)

	const defaultRegion = "us-west-2"
	manifests := s.manifests(s.clusterInstall.ClusterName, defaultRegion)
	pathToManifests[path.Join(basePath, "cloudability-agent.yaml")] = manifests

	return pathToManifests, nil
}

func (s *cloudabilityAgentGenerator) manifests(clusterName, region string) []any {
	return []any{
		map[string]any{
			"apiVersion": "v1",
			"kind":       "Namespace",
			"metadata": map[string]any{
				"name": "cloudability",
				"annotations": map[string]any{
					"argocd.argoproj.io/sync-options": "Prune=false,Delete=confirm",
				},
			},
		},
		map[string]any{
			"apiVersion": "v1",
			"kind":       "ServiceAccount",
			"metadata": map[string]any{
				"name":      "cloudability",
				"namespace": "cloudability",
			},
		},
		map[string]any{
			"apiVersion": "rbac.authorization.k8s.io/v1",
			"kind":       "ClusterRole",
			"metadata": map[string]any{
				"name":      "cloudability-metrics-agent",
				"namespace": "kube-system",
			},
			"rules": []any{
				map[string]any{
					"verbs": []any{
						"get",
						"watch",
						"list",
					},
					"apiGroups": []any{
						"",
						"extensions",
						"apps",
						"batch",
					},
					"resources": []any{
						"namespaces",
						"replicationcontrollers",
						"services",
						"nodes",
						"nodes/spec",
						"pods",
						"jobs",
						"cronjobs",
						"persistentvolumes",
						"persistentvolumeclaims",
						"deployments",
						"replicasets",
						"daemonsets",
					},
				},
				map[string]any{
					"resources": []any{
						"services/proxy",
						"pods/proxy",
						"nodes/proxy",
						"nodes/stats",
						"nodes/metrics",
					},
					"verbs": []any{
						"get",
						"list",
					},
					"apiGroups": []any{
						"",
					},
				},
			},
		},
		map[string]any{
			"apiVersion": "rbac.authorization.k8s.io/v1",
			"kind":       "ClusterRoleBinding",
			"metadata": map[string]any{
				"name":      "cloudability-metrics-agent",
				"namespace": "kube-system",
			},
			"roleRef": map[string]any{
				"apiGroup": "rbac.authorization.k8s.io",
				"kind":     "ClusterRole",
				"name":     "cloudability-metrics-agent",
			},
			"subjects": []any{
				map[string]any{
					"name":      "cloudability",
					"namespace": "cloudability",
					"kind":      "ServiceAccount",
				},
			},
		},
		map[string]any{
			"apiVersion": "rbac.authorization.k8s.io/v1",
			"kind":       "Role",
			"metadata": map[string]any{
				"name":      "cloudability-metrics-agent",
				"namespace": "cloudability",
			},
			"rules": []any{
				map[string]any{
					"apiGroups": []any{
						"*",
					},
					"resources": []any{
						"pods",
						"pods/log",
					},
					"verbs": []any{
						"get",
						"list",
					},
				},
			},
		},
		map[string]any{
			"metadata": map[string]any{
				"name":      "cloudability-metrics-agent",
				"namespace": "cloudability",
			},
			"roleRef": map[string]any{
				"apiGroup": "rbac.authorization.k8s.io",
				"kind":     "Role",
				"name":     "cloudability-metrics-agent",
			},
			"subjects": []any{
				map[string]any{
					"kind":      "ServiceAccount",
					"name":      "cloudability",
					"namespace": "cloudability",
				},
			},
			"apiVersion": "rbac.authorization.k8s.io/v1",
			"kind":       "RoleBinding",
		},
		map[string]any{
			"metadata": map[string]any{
				"labels": map[string]any{
					"name": "cloudability-metrics-agent",
				},
				"name":      "cloudability-metrics-agent",
				"namespace": "cloudability",
			},
			"spec": map[string]any{
				"replicas": 1,
				"selector": map[string]any{
					"matchLabels": map[string]any{
						"app": "cloudability-metrics-agent",
					},
				},
				"template": map[string]any{
					"metadata": map[string]any{
						"labels": map[string]any{
							"app": "cloudability-metrics-agent",
						},
					},
					"spec": map[string]any{
						"containers": []any{
							map[string]any{
								"args": []any{
									"kubernetes",
								},
								"env": []any{
									map[string]any{
										"name": "CLOUDABILITY_API_KEY",
										"valueFrom": map[string]any{
											"secretKeyRef": map[string]any{
												"key":  "api-key",
												"name": "cloudability-api-key",
											},
										},
									},
									map[string]any{
										"value": clusterName,
										"name":  "CLOUDABILITY_CLUSTER_NAME",
									},
									map[string]any{
										"name":  "CLOUDABILITY_UPLOAD_REGION",
										"value": region,
									},
									map[string]any{
										"name":  "CLOUDABILITY_POLL_INTERVAL",
										"value": "180",
									},
								},
								"image":           "docker.io/cloudability/metrics-agent:latest",
								"imagePullPolicy": "Always",
								"livenessProbe": map[string]any{
									"exec": map[string]any{
										"command": []any{
											"touch",
											"tmp/healthy",
										},
									},
									"initialDelaySeconds": 120,
									"periodSeconds":       600,
								},
								"name": "cloudability-metrics-agent",
								"resources": map[string]any{
									"limits": map[string]any{
										"cpu":    "1",
										"memory": "4Gi",
									},
									"requests": map[string]any{
										"cpu":    ".5",
										"memory": "2Gi",
									},
								},
								"securityContext": map[string]any{
									"capabilities": map[string]any{
										"drop": []any{
											"ALL",
										},
									},
									"runAsNonRoot": true,
									"seccompProfile": map[string]any{
										"type": "RuntimeDefault",
									},
									"allowPrivilegeEscalation": false,
								},
							},
						},
						"serviceAccount": "cloudability",
					},
				},
			},
			"apiVersion": "apps/v1",
			"kind":       "Deployment",
		},
	}
}

func NewCloudabilityAgentGenerator(clusterInstall *clusterinstall.ClusterInstall) *cloudabilityAgentGenerator {
	return &cloudabilityAgentGenerator{clusterInstall: clusterInstall}
}
