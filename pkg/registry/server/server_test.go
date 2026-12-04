package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/google/go-cmp/cmp"

	"sigs.k8s.io/prow/pkg/metrics"

	"github.com/openshift/ci-tools/pkg/api"
)

var configresolverMetrics = metrics.NewMetrics("unittest")

type fakeConfigGetter map[api.Metadata]api.ReleaseBuildConfiguration

func (f fakeConfigGetter) GetMatchingConfig(metadata api.Metadata) (api.ReleaseBuildConfiguration, error) {
	config, ok := f[metadata]
	if !ok {
		return api.ReleaseBuildConfiguration{}, fmt.Errorf("no config for %+v", metadata)
	}
	return config, nil
}

type identityResolver struct{}

func (identityResolver) ResolveConfig(config api.ReleaseBuildConfiguration) (api.ReleaseBuildConfiguration, error) {
	return config, nil
}

func TestResolveAndMergeConfigsAndInjectTest(t *testing.T) {

	var testCases = []struct {
		name         string
		url          string
		configs      Getter
		resolver     Resolver
		expectedCode int
		expectedBody string
	}{
		{
			name:         "invalid variants",
			url:          "https://config.ci.openshift.org/mergeConfigsWithInjectedTest?branch=master%2Cmain&injectTest=e2e-aws-ovn-upgrade-ipsec&injectTestFromBranch=master&injectTestFromOrg=openshift&injectTestFromRepo=ovn-kubernetes&injectTestFromVariant=4.21-upgrade-from-stable-4.20&org=openshift%2Copenshift&repo=ovn-kubernetes%2Corigin&variant=4.21-upgrade-from-stable-4.20",
			expectedCode: http.StatusBadRequest,
			expectedBody: "If any variants are passed, there must be one for each ref. Blank variants are allowed.",
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			req, err := http.NewRequest("GET", testCase.url, nil)
			if err != nil {
				t.Fatal(err)
			}

			rr := httptest.NewRecorder()
			handler := ResolveAndMergeConfigsAndInjectTest(testCase.configs, testCase.resolver, configresolverMetrics)

			handler.ServeHTTP(rr, req)

			if diff := cmp.Diff(testCase.expectedCode, rr.Code); diff != "" {
				t.Errorf("error differs from expected:\n%s", diff)
			}
			if diff := cmp.Diff(testCase.expectedBody, rr.Body.String()); diff != "" {
				t.Errorf("error differs from expected:\n%s", diff)
			}
		})
	}

}

// TestResolveAndMergeConfigsAndInjectTestWithCheckoutOnlySourceRef covers the
// /payload-job-with-prs shape: the configs merged are the PRs under test, while the
// injected test's source repository is only checked out (it is absent from the metadata
// sent by ci-operator, see getResolverInfo). The test must be injected, together with
// the project image it depends on, namespaced to that repository's ref.
func TestResolveAndMergeConfigsAndInjectTestWithCheckoutOnlySourceRef(t *testing.T) {
	component := api.Metadata{Org: "org", Repo: "component", Branch: "main"}
	source := api.Metadata{Org: "org", Repo: "source", Branch: "main", Variant: "4.21"}
	configs := fakeConfigGetter{
		component: {
			Metadata: component,
			InputConfiguration: api.InputConfiguration{
				BuildRootImage: &api.BuildRootImageConfiguration{
					ImageStreamTagReference: &api.ImageStreamTagReference{Namespace: "ns", Name: "root", Tag: "latest"},
				},
			},
			Images: api.ImageConfiguration{Items: []api.ProjectDirectoryImageBuildStepConfiguration{{To: "component-image"}}},
			Tests:  []api.TestStepConfiguration{{As: "component-test"}},
		},
		source: {
			Metadata: source,
			Images:   api.ImageConfiguration{Items: []api.ProjectDirectoryImageBuildStepConfiguration{{To: "app"}}},
			Tests: []api.TestStepConfiguration{{
				As: "e2e",
				MultiStageTestConfigurationLiteral: &api.MultiStageTestConfigurationLiteral{
					Test: []api.LiteralTestStep{{
						As:           "run",
						Dependencies: []api.StepDependency{{Env: "APP_IMAGE", Name: "pipeline:app"}},
					}},
				},
			}},
		},
	}

	query := url.Values{}
	for k, v := range map[string]string{
		"org": "org", "repo": "component", "branch": "main", "variant": "",
		"injectTest":            "e2e",
		"injectTestFromOrg":     "org",
		"injectTestFromRepo":    "source",
		"injectTestFromBranch":  "main",
		"injectTestFromVariant": "4.21",
	} {
		query.Set(k, v)
	}
	req := httptest.NewRequest("GET", "/mergeConfigsWithInjectedTest?"+query.Encode(), nil)
	rr := httptest.NewRecorder()
	ResolveAndMergeConfigsAndInjectTest(configs, identityResolver{}, configresolverMetrics).ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected status %d, got %d: %s", http.StatusOK, rr.Code, rr.Body.String())
	}
	var got api.ReleaseBuildConfiguration
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatalf("failed to unmarshal resolved config: %v", err)
	}

	images := map[api.PipelineImageStreamTagReference]api.ProjectDirectoryImageBuildStepConfiguration{}
	for _, image := range got.Images.Items {
		images[image.To] = image
	}
	for _, expected := range []api.PipelineImageStreamTagReference{"component-image-org.component", "app-org.source"} {
		if _, ok := images[expected]; !ok {
			t.Errorf("expected image %q in resolved config, got images: %v", expected, images)
		}
	}
	if ref := images["app-org.source"].Ref; ref != "org.source" {
		t.Errorf("expected carried-over image to be built from ref %q, got %q", "org.source", ref)
	}

	if len(got.Tests) != 1 || got.Tests[0].As != "e2e" {
		t.Fatalf("expected only the injected test, got: %+v", got.Tests)
	}
	literal := got.Tests[0].MultiStageTestConfigurationLiteral
	if literal == nil || len(literal.Test) != 1 || len(literal.Test[0].Dependencies) != 1 {
		t.Fatalf("unexpected injected test shape: %+v", got.Tests[0])
	}
	if dependency := literal.Test[0].Dependencies[0].Name; dependency != "pipeline:app-org.source" {
		t.Errorf("expected dependency to be rewritten to %q, got %q", "pipeline:app-org.source", dependency)
	}
}
