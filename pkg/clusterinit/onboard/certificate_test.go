package onboard

import (
	"context"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/sirupsen/logrus"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	imagev1 "github.com/openshift/api/image/v1"
	imageregistryv1 "github.com/openshift/api/imageregistry/v1"

	"github.com/openshift/ci-tools/pkg/clusterinit/clusterinstall"
	"github.com/openshift/ci-tools/pkg/clusterinit/installconfig"
)

func TestGenerateCertificate(t *testing.T) {
	for _, tc := range []struct {
		name           string
		clusterInstall clusterinstall.ClusterInstall
		config         imageregistryv1.Config
		objects        []runtime.Object
		wantManifests  map[string][]any
		wantErr        error
	}{
		{
			name: "Generate certificates successfully",
			clusterInstall: clusterinstall.ClusterInstall{
				ClusterName: "build99",
				Onboard: clusterinstall.Onboard{
					ReleaseRepo: "/release/repo",
					OSD:         new(false),
					Unmanaged:   new(false),
					Hosted:      new(false),
				},
				InstallConfig: installconfig.InstallConfig{BaseDomain: "ci.devcluster.openshift.com"},
			},
			objects: []runtime.Object{
				&imagev1.ImageStreamList{
					Items: []imagev1.ImageStream{{
						ObjectMeta: metav1.ObjectMeta{Namespace: "openshift", Name: "cli"},
						Status:     imagev1.ImageStreamStatus{PublicDockerImageRepository: "registry.build99.ci.openshift.org/openshift/cli"},
					}},
				},
			},
			wantManifests: map[string][]any{
				"/release/repo/clusters/build-clusters/build99/cert-manager/certificate.yaml": {
					map[string]any{
						"kind": "Certificate",
						"metadata": map[string]any{
							"labels": map[string]any{
								"platform": "aws",
								"project":  "openshift-ci-infra",
							},
							"name":      "apiserver-tls",
							"namespace": "openshift-config",
						},
						"spec": map[string]any{
							"dnsNames": []any{
								"api.build99.ci.devcluster.openshift.com",
							},
							"issuerRef": map[string]any{
								"kind": "ClusterIssuer",
								"name": "cert-issuer-aws",
							},
							"secretName": "apiserver-tls",
						},
						"apiVersion": "cert-manager.io/v1",
					},
					map[string]any{
						"apiVersion": "cert-manager.io/v1",
						"kind":       "Certificate",
						"metadata": map[string]any{
							"labels": map[string]any{
								"platform": "aws",
								"project":  "openshift-ci-infra",
							},
							"name":      "apps-tls",
							"namespace": "openshift-ingress",
						},
						"spec": map[string]any{
							"dnsNames": []any{
								"*.apps.build99.ci.devcluster.openshift.com",
							},
							"issuerRef": map[string]any{
								"kind": "ClusterIssuer",
								"name": "cert-issuer-aws",
							},
							"secretName": "apps-tls",
						},
					},
					map[string]any{
						"apiVersion": "cert-manager.io/v1",
						"kind":       "Certificate",
						"metadata": map[string]any{
							"labels": map[string]any{
								"gcp-project": "openshift-ci-infra",
							},
							"name":      "registry-tls",
							"namespace": "openshift-image-registry",
						},
						"spec": map[string]any{
							"dnsNames": []any{
								"registry.build99.ci.openshift.org",
							},
							"issuerRef": map[string]any{
								"kind": "ClusterIssuer",
								"name": "cert-issuer",
							},
							"secretName": "public-route-tls",
						},
					},
				},
			},
		},
		{
			name: "Non OCP generates image registry certificate only",
			clusterInstall: clusterinstall.ClusterInstall{
				ClusterName: "build99",
				Onboard: clusterinstall.Onboard{
					ReleaseRepo: "/release/repo",
					OSD:         new(true),
					Unmanaged:   new(false),
					Hosted:      new(false),
				},
				InstallConfig: installconfig.InstallConfig{BaseDomain: "ci.devcluster.openshift.com"},
			},
			objects: []runtime.Object{
				&imagev1.ImageStreamList{
					Items: []imagev1.ImageStream{{
						ObjectMeta: metav1.ObjectMeta{Namespace: "openshift", Name: "cli"},
						Status:     imagev1.ImageStreamStatus{PublicDockerImageRepository: "registry.build99.ci.openshift.org/openshift/cli"},
					}},
				},
			},
			wantManifests: map[string][]any{
				"/release/repo/clusters/build-clusters/build99/cert-manager/certificate.yaml": {
					map[string]any{
						"apiVersion": "cert-manager.io/v1",
						"kind":       "Certificate",
						"metadata": map[string]any{
							"labels": map[string]any{
								"gcp-project": "openshift-ci-infra",
							},
							"name":      "registry-tls",
							"namespace": "openshift-image-registry",
						},
						"spec": map[string]any{
							"dnsNames": []any{
								"registry.build99.ci.openshift.org",
							},
							"issuerRef": map[string]any{
								"kind": "ClusterIssuer",
								"name": "cert-issuer",
							},
							"secretName": "public-route-tls",
						},
					},
				},
			},
		},
		{
			name: "Override image registry hostname",
			clusterInstall: clusterinstall.ClusterInstall{
				ClusterName: "build99",
				Onboard: clusterinstall.Onboard{
					ReleaseRepo: "/release/repo",
					OSD:         new(true),
					Unmanaged:   new(false),
					Hosted:      new(false),
					Certificate: clusterinstall.Certificate{
						ImageRegistryPublicHost: "registry.overridden.ci.openshift.org",
					},
				},
				InstallConfig: installconfig.InstallConfig{BaseDomain: "ci.devcluster.openshift.com"},
			},
			objects: []runtime.Object{
				&imagev1.ImageStreamList{
					Items: []imagev1.ImageStream{{
						ObjectMeta: metav1.ObjectMeta{Namespace: "openshift", Name: "cli"},
					}},
				},
			},
			wantManifests: map[string][]any{
				"/release/repo/clusters/build-clusters/build99/cert-manager/certificate.yaml": {
					map[string]any{
						"apiVersion": "cert-manager.io/v1",
						"kind":       "Certificate",
						"metadata": map[string]any{
							"labels": map[string]any{
								"gcp-project": "openshift-ci-infra",
							},
							"name":      "registry-tls",
							"namespace": "openshift-image-registry",
						},
						"spec": map[string]any{
							"dnsNames": []any{
								"registry.overridden.ci.openshift.org",
							},
							"issuerRef": map[string]any{
								"kind": "ClusterIssuer",
								"name": "cert-issuer",
							},
							"secretName": "public-route-tls",
						},
					},
				},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			scheme := runtime.NewScheme()
			if err := imageregistryv1.AddToScheme(scheme); err != nil {
				t.Fatal("add routev1 to scheme")
			}
			if err := imagev1.AddToScheme(scheme); err != nil {
				t.Fatal("add imagev1 to scheme")
			}
			kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(tc.objects...).Build()
			generator := NewCertificateGenerator(&tc.clusterInstall, kubeClient)
			manifests, err := generator.Generate(context.TODO(), logrus.NewEntry(logrus.StandardLogger()))

			if err != nil && tc.wantErr == nil {
				t.Fatalf("want err nil but got: %v", err)
			}
			if err == nil && tc.wantErr != nil {
				t.Fatalf("want err %v but got nil", tc.wantErr)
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
