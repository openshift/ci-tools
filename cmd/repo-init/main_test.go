package main

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/google/go-cmp/cmp"

	"k8s.io/apimachinery/pkg/util/diff"
	prowconfig "sigs.k8s.io/prow/pkg/config"
	"sigs.k8s.io/prow/pkg/plugins"
	"sigs.k8s.io/yaml"

	"github.com/openshift/ci-tools/pkg/api"
	ciopconfig "github.com/openshift/ci-tools/pkg/config"
)

func TestUpdateProwConfig(t *testing.T) {
	const centralConfig = `tide:
  query_presets:
  - name: base
    labels: [approved]
  queries:
  - orgs: [openshift]
    excludedRepos: [openshift/cluster-version-operator, openshift/skip]
    presets: [base]
    labels: [lgtm]
  - repos: [openshift/cluster-version-operator]
    presets: [base]
    labels: [release-ready]
`
	testCases := []struct {
		name   string
		config initConfig
		want   []prowconfig.TideQuerySpec
	}{
		{
			name:   "copy ci-tools criteria from an org query and drop its exclusions",
			config: initConfig{Org: "new-org", Repo: "new-repo"},
			want: []prowconfig.TideQuerySpec{
				{
					TideQueryFragment: prowconfig.TideQueryFragment{Labels: []string{"lgtm"}},
					Presets:           []string{"base"},
					Repos:             []string{"new-org/new-repo"},
				},
			},
		},
		{
			name:   "copy only the query that covers the release template repo",
			config: initConfig{Org: "new-org", Repo: "new-repo", Promotes: true, PromotesWithOpenShift: true},
			want: []prowconfig.TideQuerySpec{
				{
					TideQueryFragment: prowconfig.TideQueryFragment{Labels: []string{"release-ready"}},
					Presets:           []string{"base"},
					Repos:             []string{"new-org/new-repo"},
				},
			},
		},
		{
			name:   "skip writing a shard when a preset-backed query already covers the repo",
			config: initConfig{Org: "openshift", Repo: "new-repo"},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			releaseRepo := t.TempDir()
			configPath := filepath.Join(releaseRepo, ciopconfig.ConfigInRepoPath)
			configDir := filepath.Dir(configPath)
			if err := os.MkdirAll(configDir, 0755); err != nil {
				t.Fatalf("create Prow config directory: %v", err)
			}
			if err := os.WriteFile(configPath, []byte(centralConfig), 0644); err != nil {
				t.Fatalf("write central Prow config: %v", err)
			}
			if err := updateProwConfig(tc.config, releaseRepo); err != nil {
				t.Fatalf("update Prow config: %v", err)
			}

			shardPath := ciopconfig.ProwConfigForOrgRepo(releaseRepo, tc.config.Org, tc.config.Repo)
			data, err := os.ReadFile(shardPath)
			if tc.want == nil {
				if !errors.Is(err, os.ErrNotExist) {
					t.Errorf("expected no shard, got data %q and error %v", data, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("read generated shard: %v", err)
			}
			var shard prowconfig.ProwConfig
			if err := yaml.UnmarshalStrict(data, &shard); err != nil {
				t.Fatalf("decode generated shard: %v", err)
			}
			if diff := cmp.Diff(tc.want, shard.Tide.Queries); diff != "" {
				t.Errorf("unexpected result (-want +got):\n%s", diff)
			}
			if _, err := prowconfig.LoadStrict(configPath, nil, []string{configDir}, ciopconfig.SupplementalProwConfigFileName); err != nil {
				t.Errorf("load generated shard with central Prow config: %v", err)
			}
		})
	}
}

func TestEditPluginConfig(t *testing.T) {
	no := false
	var testCases = []struct {
		name         string
		pluginConfig *plugins.Configuration
		config       initConfig
		expected     *plugins.Configuration
	}{
		// TODO: actual approve and LGTM cases once the logic is worked out
		{
			name: "no prior records gets everything added",
			config: initConfig{
				Org:    "org",
				Repo:   "repo",
				Branch: "branch",
			},
			pluginConfig: &plugins.Configuration{
				Plugins: map[string]plugins.OrgPlugins{
					"openshift":        {Plugins: []string{"foo"}},
					"openshift/origin": {Plugins: []string{"bar"}},
				},
				ExternalPlugins: map[string][]plugins.ExternalPlugin{
					"openshift": {{Endpoint: "oops"}},
				},
				Approve: []plugins.Approve{},
				Lgtm:    []plugins.Lgtm{},
			},
			expected: &plugins.Configuration{
				Plugins: map[string]plugins.OrgPlugins{
					"openshift":        {Plugins: []string{"foo"}},
					"openshift/origin": {Plugins: []string{"bar"}},
					"org/repo":         {Plugins: []string{"foo", "bar"}},
				},
				ExternalPlugins: map[string][]plugins.ExternalPlugin{
					"openshift": {{Endpoint: "oops"}},
					"org/repo":  {{Endpoint: "oops"}},
				},
				Approve: []plugins.Approve{{
					Repos:               []string{"org/repo"},
					RequireSelfApproval: &no,
					LgtmActsAsApprove:   false,
				}},
				Lgtm: []plugins.Lgtm{{
					Repos:            []string{"org/repo"},
					ReviewActsAsLgtm: true,
				}},
			},
		},
		{
			name: "org already has plugins configured",
			config: initConfig{
				Org:    "org",
				Repo:   "repo",
				Branch: "branch",
			},
			pluginConfig: &plugins.Configuration{
				Plugins: map[string]plugins.OrgPlugins{
					"openshift":        {Plugins: []string{"foo"}},
					"openshift/origin": {Plugins: []string{"bar", "baz"}},
					"org":              {Plugins: []string{"other", "bar"}},
				},
				ExternalPlugins: map[string][]plugins.ExternalPlugin{
					"openshift": {{Endpoint: "oops"}},
				},
				Approve: []plugins.Approve{},
				Lgtm:    []plugins.Lgtm{},
			},
			expected: &plugins.Configuration{
				Plugins: map[string]plugins.OrgPlugins{
					"openshift":        {Plugins: []string{"foo"}},
					"openshift/origin": {Plugins: []string{"bar", "baz"}},
					"org":              {Plugins: []string{"other", "bar"}},
					"org/repo":         {Plugins: []string{"baz"}},
				},
				ExternalPlugins: map[string][]plugins.ExternalPlugin{
					"openshift": {{Endpoint: "oops"}},
					"org/repo":  {{Endpoint: "oops"}},
				},
				Approve: []plugins.Approve{{
					Repos:               []string{"org/repo"},
					RequireSelfApproval: &no,
					LgtmActsAsApprove:   false,
				}},
				Lgtm: []plugins.Lgtm{{
					Repos:            []string{"org/repo"},
					ReviewActsAsLgtm: true,
				}},
			},
		},
		{
			name: "org and repo already have plugins configured",
			config: initConfig{
				Org:    "org",
				Repo:   "repo",
				Branch: "branch",
			},
			pluginConfig: &plugins.Configuration{
				Plugins: map[string]plugins.OrgPlugins{
					"openshift":                          {Plugins: []string{"foo"}},
					"openshift/cluster-version-operator": {Plugins: []string{"bar"}},
					"org":                                {Plugins: []string{"other"}},
					"org/repo":                           {Plugins: []string{"something"}},
				},
				ExternalPlugins: map[string][]plugins.ExternalPlugin{
					"openshift": {{Endpoint: "oops"}},
				},
				Approve: []plugins.Approve{},
				Lgtm:    []plugins.Lgtm{},
			},
			expected: &plugins.Configuration{
				Plugins: map[string]plugins.OrgPlugins{
					"openshift":                          {Plugins: []string{"foo"}},
					"openshift/cluster-version-operator": {Plugins: []string{"bar"}},
					"org":                                {Plugins: []string{"other"}},
					"org/repo":                           {Plugins: []string{"something"}},
				},
				ExternalPlugins: map[string][]plugins.ExternalPlugin{
					"openshift": {{Endpoint: "oops"}},
					"org/repo":  {{Endpoint: "oops"}},
				},
				Approve: []plugins.Approve{{
					Repos:               []string{"org/repo"},
					RequireSelfApproval: &no,
					LgtmActsAsApprove:   false,
				}},
				Lgtm: []plugins.Lgtm{{
					Repos:            []string{"org/repo"},
					ReviewActsAsLgtm: true,
				}},
			},
		},
		{
			name: "org already has external plugins",
			config: initConfig{
				Org:    "org",
				Repo:   "repo",
				Branch: "branch",
			},
			pluginConfig: &plugins.Configuration{
				Plugins: map[string]plugins.OrgPlugins{
					"openshift":        {Plugins: []string{"foo"}},
					"openshift/origin": {Plugins: []string{"bar"}},
				},
				ExternalPlugins: map[string][]plugins.ExternalPlugin{
					"openshift": {{Endpoint: "oops"}},
					"org":       {{Endpoint: "woops"}},
				},
				Approve: []plugins.Approve{},
				Lgtm:    []plugins.Lgtm{},
			},
			expected: &plugins.Configuration{
				Plugins: map[string]plugins.OrgPlugins{
					"openshift":        {Plugins: []string{"foo"}},
					"openshift/origin": {Plugins: []string{"bar"}},
					"org/repo":         {Plugins: []string{"foo", "bar"}},
				},
				ExternalPlugins: map[string][]plugins.ExternalPlugin{
					"openshift": {{Endpoint: "oops"}},
					"org":       {{Endpoint: "woops"}},
				},
				Approve: []plugins.Approve{{
					Repos:               []string{"org/repo"},
					RequireSelfApproval: &no,
					LgtmActsAsApprove:   false,
				}},
				Lgtm: []plugins.Lgtm{{
					Repos:            []string{"org/repo"},
					ReviewActsAsLgtm: true,
				}},
			},
		},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			editPluginConfig(testCase.pluginConfig, testCase.config)
			if actual, expected := testCase.pluginConfig, testCase.expected; !reflect.DeepEqual(actual, expected) {
				t.Errorf("%s: got incorrect edited Prow plugin config: %v", testCase.name, diff.Diff(actual, expected))
			}
		})
	}
}

func TestGenerateCIOperatorConfig(t *testing.T) {
	var testCases = []struct {
		name         string
		originConfig *api.PromotionConfiguration
		config       initConfig
		expected     ciopconfig.DataWithInfo
	}{
		{
			name: "minimal options",
			config: initConfig{
				Org:                   "org",
				Repo:                  "repo",
				Branch:                "branch",
				CanonicalGoRepository: "sometimes.com",
				GoVersion:             "1",
				BuildCommands:         "make",
				TestBuildCommands:     "make tests",
			},
			originConfig: &api.PromotionConfiguration{
				Targets: []api.PromotionTarget{{
					Namespace: "promote",
					Name:      "version",
				}},
			},
			expected: ciopconfig.DataWithInfo{
				Configuration: api.ReleaseBuildConfiguration{
					Metadata: api.Metadata{
						Org:    "org",
						Repo:   "repo",
						Branch: "branch",
					},
					InputConfiguration: api.InputConfiguration{
						BuildRootImage: &api.BuildRootImageConfiguration{
							ImageStreamTagReference: &api.ImageStreamTagReference{
								Namespace: "openshift",
								Name:      "release",
								Tag:       "golang-1",
							},
						},
					},
					BinaryBuildCommands:     "make",
					TestBinaryBuildCommands: "make tests",
					CanonicalGoRepository:   new("sometimes.com"),
					Tests:                   []api.TestStepConfiguration{},
					Resources: map[string]api.ResourceRequirements{"*": {
						Limits:   map[string]string{"memory": "4Gi"},
						Requests: map[string]string{"memory": "200Mi", "cpu": "100m"},
					}},
				},
				Info: ciopconfig.Info{
					Metadata: api.Metadata{
						Org:    "org",
						Repo:   "repo",
						Branch: "branch",
					},
				},
			},
		},
		{
			name: "promoting into the ecosystem",
			config: initConfig{
				Org:                   "org",
				Repo:                  "repo",
				Branch:                "branch",
				CanonicalGoRepository: "sometimes.com",
				GoVersion:             "1",
				Promotes:              true,
			},
			originConfig: &api.PromotionConfiguration{
				Targets: []api.PromotionTarget{{
					Namespace: "promote",
					Name:      "version",
				}},
			},
			expected: ciopconfig.DataWithInfo{
				Configuration: api.ReleaseBuildConfiguration{
					Metadata: api.Metadata{
						Org:    "org",
						Repo:   "repo",
						Branch: "branch",
					},
					PromotionConfiguration: &api.PromotionConfiguration{
						Targets: []api.PromotionTarget{{
							Namespace: "promote",
							Name:      "version",
						}},
					},
					InputConfiguration: api.InputConfiguration{
						Releases: map[string]api.UnresolvedRelease{
							api.InitialReleaseName: {
								Integration: &api.Integration{
									Namespace: "promote",
									Name:      "version",
								},
							},
							api.LatestReleaseName: {
								Integration: &api.Integration{
									Namespace:          "promote",
									Name:               "version",
									IncludeBuiltImages: true,
								},
							},
						},
						BuildRootImage: &api.BuildRootImageConfiguration{
							ImageStreamTagReference: &api.ImageStreamTagReference{
								Namespace: "openshift",
								Name:      "release",
								Tag:       "golang-1",
							},
						},
					},
					CanonicalGoRepository: new("sometimes.com"),
					Tests:                 []api.TestStepConfiguration{},
					Resources: map[string]api.ResourceRequirements{"*": {
						Limits:   map[string]string{"memory": "4Gi"},
						Requests: map[string]string{"memory": "200Mi", "cpu": "100m"},
					}},
				},
				Info: ciopconfig.Info{
					Metadata: api.Metadata{
						Org:    "org",
						Repo:   "repo",
						Branch: "branch",
					},
				},
			},
		},
		{
			name: "releasing with openshift adds e2e",
			config: initConfig{
				Org:                   "org",
				Repo:                  "repo",
				Branch:                "branch",
				CanonicalGoRepository: "sometimes.com",
				GoVersion:             "1",
				Promotes:              true,
				PromotesWithOpenShift: true,
			},
			originConfig: &api.PromotionConfiguration{
				Targets: []api.PromotionTarget{{
					Namespace: "promote",
					Name:      "version",
				}},
			},
			expected: ciopconfig.DataWithInfo{
				Configuration: api.ReleaseBuildConfiguration{
					Metadata: api.Metadata{
						Org:    "org",
						Repo:   "repo",
						Branch: "branch",
					},
					PromotionConfiguration: &api.PromotionConfiguration{
						Targets: []api.PromotionTarget{{
							Namespace: "promote",
							Name:      "version",
						}},
					},
					InputConfiguration: api.InputConfiguration{
						Releases: map[string]api.UnresolvedRelease{
							api.InitialReleaseName: {
								Integration: &api.Integration{
									Namespace: "promote",
									Name:      "version",
								},
							},
							api.LatestReleaseName: {
								Integration: &api.Integration{
									Namespace:          "promote",
									Name:               "version",
									IncludeBuiltImages: true,
								},
							},
						},
						BuildRootImage: &api.BuildRootImageConfiguration{
							ImageStreamTagReference: &api.ImageStreamTagReference{
								Namespace: "openshift",
								Name:      "release",
								Tag:       "golang-1",
							},
						},
					},
					CanonicalGoRepository: new("sometimes.com"),
					Tests: []api.TestStepConfiguration{{
						As: "e2e-aws",
						MultiStageTestConfiguration: &api.MultiStageTestConfiguration{
							Workflow:       new("openshift-e2e-aws"),
							ClusterProfile: "aws",
						},
					}},
					Resources: map[string]api.ResourceRequirements{"*": {
						Limits:   map[string]string{"memory": "4Gi"},
						Requests: map[string]string{"memory": "200Mi", "cpu": "100m"},
					}},
				},
				Info: ciopconfig.Info{
					Metadata: api.Metadata{
						Org:    "org",
						Repo:   "repo",
						Branch: "branch",
					},
				},
			},
		},
		{
			name: "special base images required",
			config: initConfig{
				Org:                   "org",
				Repo:                  "repo",
				Branch:                "branch",
				CanonicalGoRepository: "sometimes.com",
				GoVersion:             "1",
				NeedsOS:               true,
				NeedsBase:             true,
			},
			originConfig: &api.PromotionConfiguration{
				Targets: []api.PromotionTarget{{
					Namespace: "promote",
					Name:      "version",
				}},
			},
			expected: ciopconfig.DataWithInfo{
				Configuration: api.ReleaseBuildConfiguration{
					Metadata: api.Metadata{
						Org:    "org",
						Repo:   "repo",
						Branch: "branch",
					},
					InputConfiguration: api.InputConfiguration{
						BuildRootImage: &api.BuildRootImageConfiguration{
							ImageStreamTagReference: &api.ImageStreamTagReference{
								Namespace: "openshift",
								Name:      "release",
								Tag:       "golang-1",
							},
						},
						BaseImages: map[string]api.ImageStreamTagReference{
							"base": {
								Namespace: "promote",
								Name:      "version",
								Tag:       "base",
							},
							"os": {
								Namespace: "openshift",
								Name:      "centos",
								Tag:       "7",
							},
						},
					},
					CanonicalGoRepository: new("sometimes.com"),
					Tests:                 []api.TestStepConfiguration{},
					Resources: map[string]api.ResourceRequirements{"*": {
						Limits:   map[string]string{"memory": "4Gi"},
						Requests: map[string]string{"memory": "200Mi", "cpu": "100m"},
					}},
				},
				Info: ciopconfig.Info{
					Metadata: api.Metadata{
						Org:    "org",
						Repo:   "repo",
						Branch: "branch",
					},
				},
			},
		},
		{
			name: "tests configured",
			config: initConfig{
				Org:                   "org",
				Repo:                  "repo",
				Branch:                "branch",
				CanonicalGoRepository: "sometimes.com",
				GoVersion:             "1",
				Tests: []test{
					{As: "unit", Command: "make test-unit", From: "src"},
					{As: "cmd", Command: "make test-cmd", From: "bin"},
				},
				CustomE2E: []e2eTest{
					{As: "operator-e2e", Command: "make e2e", Profile: "aws"},
					{As: "operator-e2e-gcp", Command: "make e2e", Profile: "gcp", Cli: true},
				},
			},
			originConfig: &api.PromotionConfiguration{
				Targets: []api.PromotionTarget{{
					Namespace: "promote",
					Name:      "version",
				}},
			},
			expected: ciopconfig.DataWithInfo{
				Configuration: api.ReleaseBuildConfiguration{
					Metadata: api.Metadata{
						Org:    "org",
						Repo:   "repo",
						Branch: "branch",
					},
					InputConfiguration: api.InputConfiguration{
						BuildRootImage: &api.BuildRootImageConfiguration{
							ImageStreamTagReference: &api.ImageStreamTagReference{
								Namespace: "openshift",
								Name:      "release",
								Tag:       "golang-1",
							},
						},
					},
					CanonicalGoRepository: new("sometimes.com"),
					Tests: []api.TestStepConfiguration{
						{
							As:       "unit",
							Commands: "make test-unit",
							ContainerTestConfiguration: &api.ContainerTestConfiguration{
								From: "src",
							},
						},
						{
							As:       "cmd",
							Commands: "make test-cmd",
							ContainerTestConfiguration: &api.ContainerTestConfiguration{
								From: "bin",
							},
						},
						{
							As: "operator-e2e",
							MultiStageTestConfiguration: &api.MultiStageTestConfiguration{
								Workflow:       new("ipi-aws"),
								ClusterProfile: "aws",
								Test: []api.TestStep{
									{
										LiteralTestStep: &api.LiteralTestStep{
											As:        "operator-e2e",
											Commands:  "make e2e",
											From:      "src",
											Resources: api.ResourceRequirements{Requests: map[string]string{"cpu": "100m"}},
										},
									},
								},
							},
						},
						{
							As: "operator-e2e-gcp",
							MultiStageTestConfiguration: &api.MultiStageTestConfiguration{
								Workflow:       new("ipi-gcp"),
								ClusterProfile: "gcp",
								Test: []api.TestStep{
									{
										LiteralTestStep: &api.LiteralTestStep{
											As:        "operator-e2e-gcp",
											Commands:  "make e2e",
											From:      "src",
											Cli:       "latest",
											Resources: api.ResourceRequirements{Requests: map[string]string{"cpu": "100m"}},
										},
									},
								},
							},
						},
					},
					Resources: map[string]api.ResourceRequirements{"*": {
						Limits:   map[string]string{"memory": "4Gi"},
						Requests: map[string]string{"memory": "200Mi", "cpu": "100m"},
					}},
				},
				Info: ciopconfig.Info{
					Metadata: api.Metadata{
						Org:    "org",
						Repo:   "repo",
						Branch: "branch",
					},
				},
			},
		},
		{
			name: "custom nightly release configured",
			config: initConfig{
				Org:                   "org",
				Repo:                  "repo",
				Branch:                "branch",
				CanonicalGoRepository: "sometimes.com",
				GoVersion:             "1",
				ReleaseType:           "nightly",
				ReleaseVersion:        "4.5",
			},
			originConfig: &api.PromotionConfiguration{
				Targets: []api.PromotionTarget{{
					Namespace: "promote",
					Name:      "version",
				}},
			},
			expected: ciopconfig.DataWithInfo{
				Configuration: api.ReleaseBuildConfiguration{
					Metadata: api.Metadata{
						Org:    "org",
						Repo:   "repo",
						Branch: "branch",
					},
					InputConfiguration: api.InputConfiguration{
						BuildRootImage: &api.BuildRootImageConfiguration{
							ImageStreamTagReference: &api.ImageStreamTagReference{
								Namespace: "openshift",
								Name:      "release",
								Tag:       "golang-1",
							},
						},
						Releases: map[string]api.UnresolvedRelease{
							"latest": {
								Candidate: &api.Candidate{
									ReleaseDescriptor: api.ReleaseDescriptor{
										Architecture: "amd64",
										Product:      "ocp",
									},
									Stream:  "nightly",
									Version: "4.5",
								},
							},
						},
					},
					CanonicalGoRepository: new("sometimes.com"),
					Resources: map[string]api.ResourceRequirements{"*": {
						Limits:   map[string]string{"memory": "4Gi"},
						Requests: map[string]string{"memory": "200Mi", "cpu": "100m"},
					}},
					Tests: []api.TestStepConfiguration{},
				},
				Info: ciopconfig.Info{
					Metadata: api.Metadata{
						Org:    "org",
						Repo:   "repo",
						Branch: "branch",
					},
				},
			},
		},
		{
			name: "custom published release configured",
			config: initConfig{
				Org:                   "org",
				Repo:                  "repo",
				Branch:                "branch",
				CanonicalGoRepository: "sometimes.com",
				GoVersion:             "1",
				ReleaseType:           "published",
				ReleaseVersion:        "4.5",
			},
			originConfig: &api.PromotionConfiguration{
				Targets: []api.PromotionTarget{{
					Namespace: "promote",
					Name:      "version",
				}},
			},
			expected: ciopconfig.DataWithInfo{
				Configuration: api.ReleaseBuildConfiguration{
					Metadata: api.Metadata{
						Org:    "org",
						Repo:   "repo",
						Branch: "branch",
					},
					InputConfiguration: api.InputConfiguration{
						BuildRootImage: &api.BuildRootImageConfiguration{
							ImageStreamTagReference: &api.ImageStreamTagReference{
								Namespace: "openshift",
								Name:      "release",
								Tag:       "golang-1",
							},
						},
						Releases: map[string]api.UnresolvedRelease{
							"latest": {
								Release: &api.Release{
									Architecture: "amd64",
									Channel:      "stable",
									Version:      "4.5",
								},
							},
						},
					},
					CanonicalGoRepository: new("sometimes.com"),
					Resources: map[string]api.ResourceRequirements{"*": {
						Limits:   map[string]string{"memory": "4Gi"},
						Requests: map[string]string{"memory": "200Mi", "cpu": "100m"},
					}},
					Tests: []api.TestStepConfiguration{},
				},
				Info: ciopconfig.Info{
					Metadata: api.Metadata{
						Org:    "org",
						Repo:   "repo",
						Branch: "branch",
					},
				},
			},
		},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			if actual, expected := generateCIOperatorConfig(testCase.config, testCase.originConfig), testCase.expected; !reflect.DeepEqual(actual, expected) {
				t.Errorf("%s: got incorrect generated CI Operator config: %v", testCase.name, diff.Diff(actual, expected))
			}
		})
	}
}
