package onboard

import (
	"context"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/sirupsen/logrus"

	"github.com/openshift/ci-tools/pkg/clusterinit/clusterinstall"
)

func TestImageRegistryManifests(t *testing.T) {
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
				Onboard: clusterinstall.Onboard{
					OSD:         new(false),
					ReleaseRepo: releaseRepo,
				},
			},
			wantManifests: map[string][]any{
				"/release/repo/clusters/build-clusters/build99/openshift-image-registry/config-cluster.yaml": {
					map[string]any{
						"apiVersion": "imageregistry.operator.openshift.io/v1",
						"kind":       "Config",
						"metadata": map[string]any{
							"name": "cluster",
						},
						"spec": map[string]any{
							"routes": []any{
								map[string]any{
									"hostname":   "registry.build99.ci.openshift.org",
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
							"storage":  registryS3StorageSpec("build99"),
						},
					},
				},
				"/release/repo/clusters/build-clusters/build99/openshift-image-registry/imagepruner-cluster.yaml": {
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
				},
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			generator := NewImageRegistryGenerator(&tt.ci)
			manifests, err := generator.Generate(context.TODO(), logrus.NewEntry(logrus.StandardLogger()))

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
