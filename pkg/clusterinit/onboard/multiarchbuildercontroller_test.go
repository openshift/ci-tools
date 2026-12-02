package onboard

import (
	"context"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/sirupsen/logrus"

	"github.com/openshift/ci-tools/pkg/clusterinit/clusterinstall"
)

func TestMultiarchBuilderControllerManifests(t *testing.T) {
	releaseRepo := "/release/repo"
	for _, tt := range []struct {
		name          string
		ci            clusterinstall.ClusterInstall
		wantManifests map[string][]any
		wantErr       error
	}{
		{
			name: "Write manifests successfully",
			ci: clusterinstall.ClusterInstall{
				ClusterName: "build99",
				Onboard:     clusterinstall.Onboard{ReleaseRepo: releaseRepo},
			},
			wantManifests: map[string][]any{
				"/release/repo/clusters/build-clusters/build99/multi-arch-builder-controller/000_mabc-updater_rbac.yaml": {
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
				},
				"/release/repo/clusters/build-clusters/build99/multi-arch-builder-controller/100_deploy.yaml": {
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
												"secretName": "multi-arch-builder-controller-build99-registry-credentials",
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
				},
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			step := NewMultiarchBuilderControllerGenerator(&tt.ci)

			manifests, err := step.Generate(context.TODO(), logrus.NewEntry(logrus.StandardLogger()))

			if err != nil && tt.wantErr == nil {
				t.Fatalf("want err nil but got: %v", err)
			}
			if err == nil && tt.wantErr != nil {
				t.Fatalf("want err %v but nil", tt.wantErr)
			}
			if err != nil && tt.wantErr != nil {
				if tt.wantErr.Error() != err.Error() {
					t.Fatalf("expect error %q but got %q", tt.wantErr.Error(), err.Error())
				}
				return
			}

			if diff := cmp.Diff(tt.wantManifests, manifests); diff != "" {
				t.Errorf("manifests differs:\n%s", diff)
			}
		})
	}
}
