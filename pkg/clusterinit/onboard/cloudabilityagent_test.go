package onboard

import (
	"context"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/sirupsen/logrus"

	"github.com/openshift/ci-tools/pkg/clusterinit/clusterinstall"
	"github.com/openshift/ci-tools/pkg/clusterinit/types/aws"
)

func TestCloudabilityAgentManifests(t *testing.T) {
	releaseRepo := "/release/repo"
	for _, tc := range []struct {
		name          string
		ci            clusterinstall.ClusterInstall
		wantManifests map[string][]any
		wantErr       error
	}{
		{
			name: "Write manifests successfully",
			ci: clusterinstall.ClusterInstall{
				ClusterName: "build99",
				Provision:   clusterinstall.Provision{AWS: &aws.Provision{}},
				Onboard:     clusterinstall.Onboard{ReleaseRepo: releaseRepo},
			},
			wantManifests: map[string][]any{
				"/release/repo/clusters/build-clusters/build99/cloudability-agent.yaml": {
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
													"value": "build99",
													"name":  "CLOUDABILITY_CLUSTER_NAME",
												},
												map[string]any{
													"name":  "CLOUDABILITY_UPLOAD_REGION",
													"value": "us-west-2",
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
				},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			generator := NewCloudabilityAgentGenerator(&tc.ci)
			manifests, err := generator.Generate(context.TODO(), logrus.NewEntry(logrus.StandardLogger()))

			if err != nil && tc.wantErr == nil {
				t.Fatalf("want err nil but got: %v", err)
			}
			if err == nil && tc.wantErr != nil {
				t.Fatalf("want err %v but nil", tc.wantErr)
			}
			if err != nil && tc.wantErr != nil {
				if tc.wantErr.Error() != err.Error() {
					t.Fatalf("expect error %q but got %q", tc.wantErr.Error(), err.Error())
				}
				return
			}

			if diff := cmp.Diff(tc.wantManifests, manifests); diff != "" {
				t.Errorf("manifests differs:\n%s", diff)
			}
		})
	}
}
