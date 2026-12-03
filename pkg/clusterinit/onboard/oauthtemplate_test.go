package onboard

import (
	"context"
	"fmt"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/sirupsen/logrus"

	"github.com/openshift/ci-tools/pkg/clusterinit/clusterinstall"
)

func TestUpdateOAuthTemplate(t *testing.T) {
	releaseRepo := "/release/repo"
	clusterName := "build99"
	for _, tc := range []struct {
		name           string
		clusterInstall clusterinstall.ClusterInstall
		oauthTemplate  string
		wantManifests  map[string][]any
		wantErr        error
	}{
		{
			name: "Modify template successfully",
			clusterInstall: clusterinstall.ClusterInstall{
				ClusterName: clusterName,
				Onboard: clusterinstall.Onboard{
					OSD:         new(false),
					Hosted:      new(false),
					Unmanaged:   new(false),
					ReleaseRepo: releaseRepo,
				},
			},
			wantManifests: map[string][]any{
				"/release/repo/clusters/build-clusters/build99/assets/admin_cluster_oauth_template.yaml": {
					map[string]any{
						"apiVersion": "template.openshift.io/v1",
						"kind":       "Template",
						"metadata": map[string]any{
							"name":      "cluster-oauth-template",
							"namespace": "openshift",
						},
						"objects": []any{
							map[string]any{
								"apiVersion": "config.openshift.io/v1",
								"kind":       "OAuth",
								"metadata": map[string]any{
									"name": "cluster",
								},
								"spec": map[string]any{
									"identityProviders": []any{
										map[string]any{
											"mappingMethod": "claim",
											"name":          "RedHat_Internal_SSO",
											"openID": map[string]any{
												"claims": map[string]any{
													"email": []any{
														"email",
													},
													"name": []any{
														"name",
													},
													"preferredUsername": []any{
														"preferred_username",
														"email",
													},
												},
												"clientID": fmt.Sprintf("${%s}", "build99_id"),
												"clientSecret": map[string]any{
													"name": "dex-rh-sso",
												},
												"extraScopes": []any{
													"email",
													"profile",
												},
												"issuer": "https://idp.ci.openshift.org",
											},
											"type": "OpenID",
										},
									},
									"tokenConfig": map[string]any{
										"accessTokenMaxAgeSeconds": 2419200,
									},
								},
							},
						},
						"parameters": []any{
							map[string]any{
								"name":        "build99_id",
								"required":    true,
								"description": "build99_id",
							},
						},
					},
				},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			step := NewOAuthTemplateGenerator(&tc.clusterInstall)
			manifests, err := step.Generate(context.TODO(), logrus.NewEntry(logrus.StandardLogger()))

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
				t.Errorf("templates differs:\n%s", diff)
			}
		})
	}
}
