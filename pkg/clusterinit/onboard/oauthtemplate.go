package onboard

import (
	"context"
	"fmt"

	"github.com/sirupsen/logrus"

	"github.com/openshift/ci-tools/pkg/clusterinit/clusterinstall"
	cinitmanifest "github.com/openshift/ci-tools/pkg/clusterinit/manifest"
	cinittypes "github.com/openshift/ci-tools/pkg/clusterinit/types"
)

type oauthTemplateGenerator struct {
	clusterInstall *clusterinstall.ClusterInstall
}

func (s *oauthTemplateGenerator) Name() string {
	return "oauth-template"
}

func (s *oauthTemplateGenerator) Skip() cinittypes.SkipStep {
	return s.clusterInstall.Onboard.OAuthTemplate.SkipStep
}

func (s *oauthTemplateGenerator) ExcludedManifests() cinittypes.ExcludeManifest {
	return s.clusterInstall.Onboard.OAuthTemplate.ExcludeManifest
}

func (s *oauthTemplateGenerator) Patches() []cinitmanifest.Patch {
	return s.clusterInstall.Onboard.OAuthTemplate.Patches
}

func (s *oauthTemplateGenerator) Generate(ctx context.Context, log *logrus.Entry) (map[string][]any, error) {
	if *s.clusterInstall.Onboard.OSD || *s.clusterInstall.Onboard.Hosted || *s.clusterInstall.Onboard.Unmanaged {
		log.WithField("cluster", s.clusterInstall.ClusterName).Info("Not an OCP cluster, skipping")
		return nil, nil
	}

	template := generateOAuthTemplate(s.clusterInstall.ClusterName + "_id")
	outputPath := OAuthTemplatePath(s.clusterInstall.Onboard.ReleaseRepo, s.clusterInstall.ClusterName)

	return map[string][]any{outputPath: {template}}, nil
}

func generateOAuthTemplate(clusterIdPlaceholder string) map[string]any {
	return map[string]any{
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
								"clientID": fmt.Sprintf("${%s}", clusterIdPlaceholder),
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
				"name":        clusterIdPlaceholder,
				"required":    true,
				"description": clusterIdPlaceholder,
			},
		},
	}
}

func NewOAuthTemplateGenerator(clusterInstall *clusterinstall.ClusterInstall) *oauthTemplateGenerator {
	return &oauthTemplateGenerator{clusterInstall: clusterInstall}
}
