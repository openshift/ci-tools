package configresolver

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/google/go-cmp/cmp"

	coreapi "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	ctrlruntimeclient "sigs.k8s.io/controller-runtime/pkg/client"
	fakeclient "sigs.k8s.io/controller-runtime/pkg/client/fake"

	imagev1 "github.com/openshift/api/image/v1"

	"github.com/openshift/ci-tools/pkg/api"
	"github.com/openshift/ci-tools/pkg/testhelper"
)

var ocp415Stream = &imagev1.ImageStream{
	ObjectMeta: metav1.ObjectMeta{
		Name:      "4.15",
		Namespace: "ocp",
		Annotations: map[string]string{
			"release.openshift.io/config": `{"name":"4.15.0-0.ci","to":"release","message":"This release contains CI image builds of all code in release-4.15 (master) branches, and is updated each time someone merges.","mirrorPrefix":"4.15","expires":"72h","maxUnreadyReleases":1,"minCreationIntervalSeconds":21600,"pullSecretName":"source","check":{},"publish":{"tag":{"tagRef":{"name":"4.15-ci"}}},"verify":{"aws-sdn-serial":{"maxRetries":3,"prowJob":{"name":"periodic-ci-openshift-release-master-ci-4.15-e2e-aws-sdn-serial"}},"gcp-sdn":{"optional":true,"prowJob":{"name":"periodic-ci-openshift-release-master-ci-4.15-e2e-gcp-sdn"}},"hypershift-e2e":{"maxRetries":3,"prowJob":{"name":"periodic-ci-openshift-hypershift-release-4.15-periodics-e2e-aws-ovn"},"upgrade":true},"upgrade":{"optional":true,"prowJob":{"name":"periodic-ci-openshift-release-master-ci-4.15-e2e-gcp-sdn-upgrade"},"disabled":true,"upgrade":true},"upgrade-minor-aws-ovn":{"optional":true,"prowJob":{"name":"periodic-ci-openshift-release-master-ci-4.15-upgrade-from-stable-4.14-e2e-aws-ovn-upgrade"},"disabled":true,"upgrade":true,"upgradeFromRelease":{"candidate":{"stream":"ci","version":"4.14"}}},"upgrade-minor-sdn":{"optional":true,"prowJob":{"name":"periodic-ci-openshift-release-master-ci-4.15-upgrade-from-stable-4.14-e2e-aws-sdn-upgrade"},"upgrade":true,"upgradeFromRelease":{"candidate":{"stream":"ci","version":"4.14"}}},"aws-ovn-upgrade-4.15-minor":{"maxRetries":3,"prowJob":{"name":"periodic-ci-openshift-release-master-ci-4.15-upgrade-from-stable-4.14-e2e-aws-ovn-upgrade"},"upgrade":true,"upgradeFromRelease":{"candidate":{"stream":"ci","version":"4.14"}}},"azure-sdn-upgrade-4.15-minor":{"maxRetries":3,"prowJob":{"name":"periodic-ci-openshift-release-master-ci-4.15-upgrade-from-stable-4.14-e2e-azure-sdn-upgrade"},"upgrade":true,"upgradeFromRelease":{"candidate":{"stream":"ci","version":"4.14"}}},"gcp-ovn-upgrade-4.15-micro":{"maxRetries":3,"prowJob":{"name":"periodic-ci-openshift-release-master-ci-4.15-e2e-gcp-ovn-upgrade"},"upgrade":true}}}`,
		},
	},
	Status: imagev1.ImageStreamStatus{
		Tags: []imagev1.NamedTagEventList{
			{Tag: "bar"},
			{Tag: "foo"},
		},
	},
	Spec: imagev1.ImageStreamSpec{
		Tags: []imagev1.TagReference{
			{Name: "bar"},
			{Name: "foo"},
		},
	},
}

func init() {
	if err := imagev1.AddToScheme(scheme.Scheme); err != nil {
		panic(fmt.Sprintf("failed to register imagev1 scheme: %v", err))
	}
}

func TestIntegratedStream(t *testing.T) {
	ocp51Stream := &imagev1.ImageStream{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "5.1",
			Namespace: "ocp",
		},
		Spec: imagev1.ImageStreamSpec{
			Tags: []imagev1.TagReference{
				{Name: "bar"},
				{Name: "foo"},
			},
		},
		Status: imagev1.ImageStreamStatus{
			Tags: []imagev1.NamedTagEventList{
				{Tag: "bar"},
				{Tag: "foo"},
			},
		},
	}

	testCases := []struct {
		name        string
		client      ctrlruntimeclient.Client
		isNS        string
		isName      string
		expected    *IntegratedStream
		expectedErr error
	}{
		{
			name:     "basic case",
			isNS:     "ocp",
			isName:   "4.15",
			client:   fakeclient.NewClientBuilder().WithRuntimeObjects(ocp415Stream.DeepCopy()).Build(),
			expected: &IntegratedStream{Tags: []string{"bar", "foo"}, ReleaseControllerConfigName: "4.15.0-0.ci", Exists: true},
		},
		{
			name:        "not found",
			isNS:        "ocp",
			isName:      "3.15",
			client:      fakeclient.NewClientBuilder().WithRuntimeObjects().Build(),
			expectedErr: errors.New("failed to get image stream ocp/3.15: imagestreams.image.openshift.io \"3.15\" not found"),
		},
		{
			name:     "no annotation",
			isNS:     "ocp",
			isName:   "5.1",
			client:   fakeclient.NewClientBuilder().WithRuntimeObjects(ocp51Stream.DeepCopy()).Build(),
			expected: &IntegratedStream{Tags: []string{"bar", "foo"}, ReleaseControllerConfigName: "", Exists: true},
		},
		{
			name:   "tags sourced from spec instead of status",
			isNS:   "ocp",
			isName: "5.2",
			client: fakeclient.NewClientBuilder().WithRuntimeObjects(&imagev1.ImageStream{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "5.2",
					Namespace: "ocp",
				},
				Spec: imagev1.ImageStreamSpec{
					Tags: []imagev1.TagReference{
						{Name: "spec-only"},
						{Name: "common"},
					},
				},
				Status: imagev1.ImageStreamStatus{
					Tags: []imagev1.NamedTagEventList{
						{Tag: "status-only"},
						{Tag: "common"},
					},
				},
			}).Build(),
			expected: &IntegratedStream{Tags: []string{"spec-only", "common"}, ReleaseControllerConfigName: "", Exists: true},
		},
		{
			name:   "tag sources from spec",
			isNS:   "ocp",
			isName: "5.1",
			client: fakeclient.NewClientBuilder().WithRuntimeObjects(&imagev1.ImageStream{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "5.1",
					Namespace: "ocp",
				},
				Spec: imagev1.ImageStreamSpec{
					Tags: []imagev1.TagReference{{
						Name: "karpenter-operator",
						From: &coreapi.ObjectReference{
							Kind: "DockerImage",
							Name: "quay-proxy.ci.openshift.org/openshift/ci@sha256:abc",
						},
					}},
				},
			}).Build(),
			expected: &IntegratedStream{
				Tags: []string{"karpenter-operator"},
				TagSources: map[string]coreapi.ObjectReference{
					"karpenter-operator": {Kind: "DockerImage", Name: "quay-proxy.ci.openshift.org/openshift/ci@sha256:abc"},
				},
				Exists: true,
			},
		},
		{
			name:   "internal registry tag sources excluded",
			isNS:   "ocp-priv",
			isName: "5.1",
			client: fakeclient.NewClientBuilder().WithRuntimeObjects(&imagev1.ImageStream{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "5.1",
					Namespace: "ocp-priv",
				},
				Spec: imagev1.ImageStreamSpec{
					Tags: []imagev1.TagReference{
						{
							Name: "cli",
							From: &coreapi.ObjectReference{
								Kind: "DockerImage",
								Name: "registry.ci.openshift.org/ocp-priv/5.1:cli",
							},
						},
						{
							Name: "installer",
							From: &coreapi.ObjectReference{
								Kind: "DockerImage",
								Name: "registry.ci.openshift.org/origin/4.23:installer",
							},
						},
						{
							Name: "good",
							From: &coreapi.ObjectReference{
								Kind: "DockerImage",
								Name: "quay-proxy.ci.openshift.org/openshift/ci@sha256:good",
							},
						},
					},
				},
			}).Build(),
			expected: &IntegratedStream{
				Tags: []string{"cli", "installer", "good"},
				TagSources: map[string]coreapi.ObjectReference{
					"good": {Kind: "DockerImage", Name: "quay-proxy.ci.openshift.org/openshift/ci@sha256:good"},
				},
				Exists: true,
			},
		},
		{
			name:   "ocp-arm64 numeric stream resolves from art-latest",
			isNS:   "ocp-arm64",
			isName: "4.20",
			client: fakeclient.NewClientBuilder().WithRuntimeObjects(
				&imagev1.ImageStream{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "4.20",
						Namespace: "ocp-arm64",
					},
					Spec: imagev1.ImageStreamSpec{
						Tags: []imagev1.TagReference{{
							Name: "rhel-coreos",
							From: &coreapi.ObjectReference{
								Kind: "DockerImage",
								Name: "quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:numeric",
							},
						}},
					},
				},
				&imagev1.ImageStream{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "4.20-art-latest-arm64",
						Namespace: "ocp-arm64",
						Annotations: map[string]string{
							"release.openshift.io/config": `{"name":"4.20.0-0.nightly-arm64"}`,
						},
					},
					Spec: imagev1.ImageStreamSpec{
						Tags: []imagev1.TagReference{
							{
								Name: "cli",
								From: &coreapi.ObjectReference{
									Kind: "DockerImage",
									Name: "quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:cli",
								},
							},
							{
								Name: "cluster-version-operator",
								From: &coreapi.ObjectReference{
									Kind: "DockerImage",
									Name: "quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:cvo",
								},
							},
							{
								Name: "rhel-coreos",
								From: &coreapi.ObjectReference{
									Kind: "DockerImage",
									Name: "quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:rhcos",
								},
							},
						},
					},
				},
			).Build(),
			expected: &IntegratedStream{
				Tags: []string{"cli", "cluster-version-operator", "rhel-coreos"},
				TagSources: map[string]coreapi.ObjectReference{
					"cli": {Kind: "DockerImage", Name: api.QuayImageReference(api.ImageStreamTagReference{
						Namespace: "ocp-arm64", Name: "4.20-art-latest-arm64", Tag: "cli",
					})},
					"cluster-version-operator": {Kind: "DockerImage", Name: api.QuayImageReference(api.ImageStreamTagReference{
						Namespace: "ocp-arm64", Name: "4.20-art-latest-arm64", Tag: "cluster-version-operator",
					})},
					"rhel-coreos": {Kind: "DockerImage", Name: api.QuayImageReference(api.ImageStreamTagReference{
						Namespace: "ocp-arm64", Name: "4.20-art-latest-arm64", Tag: "rhel-coreos",
					})},
				},
				ReleaseControllerConfigName: "4.20.0-0.nightly-arm64",
				Exists:                      true,
			},
		},
		{
			name:   "ocp-arm64 falls back to numeric when art-latest missing",
			isNS:   "ocp-arm64",
			isName: "4.21",
			client: fakeclient.NewClientBuilder().WithRuntimeObjects(&imagev1.ImageStream{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "4.21",
					Namespace: "ocp-arm64",
				},
				Spec: imagev1.ImageStreamSpec{
					Tags: []imagev1.TagReference{{
						Name: "rhel-coreos",
						From: &coreapi.ObjectReference{
							Kind: "DockerImage",
							Name: "quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:fallback",
						},
					}},
				},
			}).Build(),
			expected: &IntegratedStream{
				Tags:   []string{"rhel-coreos"},
				Exists: true,
			},
		},
		{
			name:   "ocp-multi does not redirect to art-latest-multi",
			isNS:   "ocp-multi",
			isName: "4.20",
			client: fakeclient.NewClientBuilder().WithRuntimeObjects(
				&imagev1.ImageStream{
					ObjectMeta: metav1.ObjectMeta{Name: "4.20", Namespace: "ocp-multi"},
					Spec:       imagev1.ImageStreamSpec{Tags: []imagev1.TagReference{{Name: "only"}}},
				},
				&imagev1.ImageStream{
					ObjectMeta: metav1.ObjectMeta{Name: "4.20-art-latest-multi", Namespace: "ocp-multi"},
					Spec:       imagev1.ImageStreamSpec{Tags: []imagev1.TagReference{{Name: "cli"}, {Name: "cluster-version-operator"}}},
				},
			).Build(),
			expected: &IntegratedStream{
				Tags:   []string{"only"},
				Exists: true,
			},
		},
		{
			name:        "ocp-arm64 returns error when art-latest lookup fails non-NotFound",
			isNS:        "ocp-arm64",
			isName:      "4.22",
			client:      &errorClient{err: errors.New("apiserver unavailable")},
			expectedErr: errors.New("failed to get image stream ocp-arm64/4.22-art-latest-arm64: apiserver unavailable"),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			actual, actualErr := LocalIntegratedStream(context.Background(), tc.client, tc.isNS, tc.isName)
			if diff := cmp.Diff(tc.expectedErr, actualErr, testhelper.EquateErrorMessage); diff != "" {
				t.Errorf("%s: actual does not match expected, diff: %s", tc.name, diff)
			}
			if actualErr == nil {
				if diff := cmp.Diff(tc.expected, actual); diff != "" {
					t.Errorf("%s: actual does not match expected, diff: %s", tc.name, diff)
				}
			}
		})
	}
}

func TestArtLatestStreamName(t *testing.T) {
	for _, tc := range []struct {
		name      string
		namespace string
		stream    string
		wantName  string
		wantOK    bool
	}{
		{name: "arm64", namespace: "ocp-arm64", stream: "4.20", wantName: "4.20-art-latest-arm64", wantOK: true},
		{name: "ppc64le", namespace: "ocp-ppc64le", stream: "4.20", wantName: "4.20-art-latest-ppc64le", wantOK: true},
		{name: "s390x", namespace: "ocp-s390x", stream: "5.0", wantName: "5.0-art-latest-s390x", wantOK: true},
		{name: "multi skipped", namespace: "ocp-multi", stream: "4.20", wantOK: false},
		{name: "ocp unchanged", namespace: "ocp", stream: "4.20", wantOK: false},
		{name: "non-numeric", namespace: "ocp-arm64", stream: "4.20-art-latest-arm64", wantOK: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := ArtLatestStreamName(tc.namespace, tc.stream)
			if diff := cmp.Diff(tc.wantOK, ok); diff != "" {
				t.Fatalf("ok mismatch (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantName, got); diff != "" {
				t.Fatalf("name mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

// errorClient returns a fixed error from Get for ImageStream lookups.
type errorClient struct {
	ctrlruntimeclient.Client
	err error
}

func (c *errorClient) Get(ctx context.Context, key ctrlruntimeclient.ObjectKey, obj ctrlruntimeclient.Object, opts ...ctrlruntimeclient.GetOption) error {
	return c.err
}
