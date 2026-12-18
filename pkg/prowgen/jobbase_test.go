package prowgen

import (
	"fmt"
	"testing"
	"time"

	"k8s.io/utils/pointer"
	prowv1 "sigs.k8s.io/prow/pkg/apis/prowjobs/v1"
	v1 "sigs.k8s.io/prow/pkg/apis/prowjobs/v1"

	"github.com/openshift/ci-tools/pkg/api"
	ciop "github.com/openshift/ci-tools/pkg/api"
	"github.com/openshift/ci-tools/pkg/testhelper"
)

func TestProwJobBaseBuilder(t *testing.T) {
	defaultInfo := &ciop.Metadata{
		Org:    "org",
		Repo:   "repo",
		Branch: "branch",
	}
	t.Parallel()
	testCases := []struct {
		name string

		inputs           ciop.InputConfiguration
		images           ciop.ImageConfiguration
		binCommand       string
		testBinCommand   string
		prowgenOverrides *ciop.ProwgenOverrides

		podSpecBuilder CiOperatorPodSpecGenerator
		info           *ciop.Metadata
		prefix         string
	}{
		{
			name:           "default job without further configuration",
			info:           defaultInfo,
			prefix:         "default",
			podSpecBuilder: newFakePodSpecBuilder(),
		},
		{
			name:           "job with configured prefix",
			info:           defaultInfo,
			prefix:         "prefix",
			podSpecBuilder: newFakePodSpecBuilder(),
		},
		{
			name:           "job with a variant",
			info:           &ciop.Metadata{Org: "vorg", Repo: "vrepo", Branch: "vbranch", Variant: "variant"},
			prefix:         "default",
			podSpecBuilder: newFakePodSpecBuilder(),
		},
		{
			name: "job with latest release that is a candidate: has `job-release` label",
			info: defaultInfo,
			inputs: ciop.InputConfiguration{
				Releases: map[string]ciop.UnresolvedRelease{ciop.LatestReleaseName: {Candidate: &ciop.Candidate{Version: "THIS"}}},
			},
			prefix:         "default",
			podSpecBuilder: newFakePodSpecBuilder(),
		},
		{
			name: "job with not a latest release that is a candidate: does not have `job-release` label",
			info: defaultInfo,
			inputs: ciop.InputConfiguration{
				Releases: map[string]ciop.UnresolvedRelease{ciop.InitialReleaseName: {Candidate: &ciop.Candidate{Version: "THIS"}}},
			},
			prefix:         "default",
			podSpecBuilder: newFakePodSpecBuilder(),
		},
		{
			name: "job with latest release that is not a candidate: does not have `job-release` label",
			info: defaultInfo,
			inputs: ciop.InputConfiguration{
				Releases: map[string]ciop.UnresolvedRelease{ciop.LatestReleaseName: {Release: &ciop.Release{Version: "THIS"}}},
			},
			prefix:         "default",
			podSpecBuilder: newFakePodSpecBuilder(),
		},
		{
			name:           "job with no builds outside of openshift/release@main: does not have `no-builds` label",
			info:           defaultInfo,
			prefix:         "default",
			podSpecBuilder: newFakePodSpecBuilder(),
		},
		{
			name:           "job with no builds in openshift/release@main: does have `no-builds` label",
			info:           &ciop.Metadata{Org: "openshift", Repo: "release", Branch: "main"},
			prefix:         "default",
			podSpecBuilder: newFakePodSpecBuilder(),
		},
		{
			name: "job with a buildroot in of openshift/release@main: does not have `no-builds` label",
			info: &ciop.Metadata{Org: "openshift", Repo: "release", Branch: "main"},
			inputs: ciop.InputConfiguration{
				BuildRootImage: &ciop.BuildRootImageConfiguration{
					ProjectImageBuild: &ciop.ProjectDirectoryImageBuildInputs{},
				},
			},
			prefix:         "default",
			podSpecBuilder: newFakePodSpecBuilder(),
		},
		{
			name:           "job with binary build in openshift/release@main: does not have `no-builds` label",
			info:           &ciop.Metadata{Org: "openshift", Repo: "release", Branch: "main"},
			binCommand:     "make",
			prefix:         "default",
			podSpecBuilder: newFakePodSpecBuilder(),
		},
		{
			name:           "job with test binary build in of openshift/release@main: does not have `no-builds` label",
			info:           &ciop.Metadata{Org: "openshift", Repo: "release", Branch: "main"},
			testBinCommand: "make test",
			prefix:         "default",
			podSpecBuilder: newFakePodSpecBuilder(),
		},
		{
			name:           "job with image builds in of openshift/release@main: does not have `no-builds` label",
			info:           &ciop.Metadata{Org: "openshift", Repo: "release", Branch: "main"},
			images:         ciop.ImageConfiguration{Items: []ciop.ProjectDirectoryImageBuildStepConfiguration{{From: "base", To: "image"}}},
			prefix:         "default",
			podSpecBuilder: newFakePodSpecBuilder(),
		},
		{
			name:             "job with images and sparse checkout disabled",
			info:             defaultInfo,
			images:           ciop.ImageConfiguration{Items: []ciop.ProjectDirectoryImageBuildStepConfiguration{{From: "base", To: "image"}}},
			prowgenOverrides: &ciop.ProwgenOverrides{DisableSparseCheckout: true},
			prefix:           "default",
			podSpecBuilder:   newFakePodSpecBuilder(),
		},
		{
			name:             "private job with images and sparse checkout disabled",
			info:             &ciop.Metadata{Org: "vorg", Repo: "vrepo", Branch: "vbranch"},
			images:           ciop.ImageConfiguration{Items: []ciop.ProjectDirectoryImageBuildStepConfiguration{{From: "base", To: "image"}}},
			prowgenOverrides: &ciop.ProwgenOverrides{Private: true, DisableSparseCheckout: true},
			prefix:           "default",
			podSpecBuilder:   NewCiOperatorPodSpecGenerator(),
		},
		{
			name:           "job with images and build_if_affected disables sparse checkout",
			info:           defaultInfo,
			images:         ciop.ImageConfiguration{BuildIfAffected: true, Items: []ciop.ProjectDirectoryImageBuildStepConfiguration{{From: "base", To: "image"}}},
			prefix:         "default",
			podSpecBuilder: newFakePodSpecBuilder(),
		},
		{
			name:           "default job without further configuration, including podspec",
			info:           defaultInfo,
			prefix:         "default",
			podSpecBuilder: NewCiOperatorPodSpecGenerator(),
		},
		{
			name:           "job with a variant, including podspec",
			info:           &ciop.Metadata{Org: "vorg", Repo: "vrepo", Branch: "vbranch", Variant: "variant"},
			prefix:         "default",
			podSpecBuilder: NewCiOperatorPodSpecGenerator(),
		},
		{
			name:             "private job without cloning, including podspec",
			info:             &ciop.Metadata{Org: "vorg", Repo: "vrepo", Branch: "vbranch"},
			prowgenOverrides: &ciop.ProwgenOverrides{Private: true},
			prefix:           "default",
			podSpecBuilder:   NewCiOperatorPodSpecGenerator(),
		},
		{
			name:             "private job with cloning, including podspec",
			info:             &ciop.Metadata{Org: "vorg", Repo: "vrepo", Branch: "vbranch"},
			prowgenOverrides: &ciop.ProwgenOverrides{Private: true},
			prefix:           "default",
			inputs: ciop.InputConfiguration{
				BuildRootImage: &ciop.BuildRootImageConfiguration{FromRepository: true},
			},
			podSpecBuilder: NewCiOperatorPodSpecGenerator(),
		},
		{
			name:             "private job via ci-operator config",
			info:             &ciop.Metadata{Org: "vorg", Repo: "vrepo", Branch: "vbranch"},
			prowgenOverrides: &ciop.ProwgenOverrides{Private: true},
			prefix:           "default",
			podSpecBuilder:   NewCiOperatorPodSpecGenerator(),
		},
		{
			name:             "private job with expose via ci-operator config",
			info:             &ciop.Metadata{Org: "vorg", Repo: "vrepo", Branch: "vbranch"},
			prowgenOverrides: &ciop.ProwgenOverrides{Private: true, Expose: true},
			prefix:           "default",
			podSpecBuilder:   NewCiOperatorPodSpecGenerator(),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			tc := tc
			t.Parallel()
			ciopconfig := &ciop.ReleaseBuildConfiguration{
				InputConfiguration:      tc.inputs,
				Images:                  tc.images,
				BinaryBuildCommands:     tc.binCommand,
				TestBinaryBuildCommands: tc.testBinCommand,
				Metadata:                *tc.info,
				Prowgen:                 tc.prowgenOverrides,
			}
			b := NewProwJobBaseBuilder(ciopconfig, tc.info, tc.podSpecBuilder).Build(tc.prefix)
			testhelper.CompareWithFixture(t, b)
		})
	}
}

func TestGenerateJobBase(t *testing.T) {
	var testCases = []struct {
		testName              string
		name                  string
		info                  *ciop.Metadata
		prowgenOverrides      *ciop.ProwgenOverrides
		canonicalGoRepository string
		rehearsable           bool
	}{
		{
			testName: "no special options",
			name:     "test",
			info:     &ciop.Metadata{Org: "org", Repo: "repo", Branch: "branch"},
		},
		{
			testName:    "rehearsable",
			name:        "test",
			info:        &ciop.Metadata{Org: "org", Repo: "repo", Branch: "branch"},
			rehearsable: true,
		},
		{
			testName: "config variant",
			name:     "test",
			info:     &ciop.Metadata{Org: "org", Repo: "repo", Branch: "branch", Variant: "whatever"},
		},
		{
			testName:              "path alias",
			name:                  "test",
			canonicalGoRepository: "/some/where",
			info:                  &ciop.Metadata{Org: "org", Repo: "repo", Branch: "branch", Variant: "whatever"},
		},
		{
			testName:         "hidden job for private repos",
			name:             "test",
			info:             &ciop.Metadata{Org: "org", Repo: "repo", Branch: "branch"},
			prowgenOverrides: &ciop.ProwgenOverrides{Private: true},
		},
		{
			testName:         "hidden private job with tenant id",
			name:             "test",
			info:             &ciop.Metadata{Org: "org", Repo: "repo", Branch: "branch"},
			prowgenOverrides: &ciop.ProwgenOverrides{Private: true, TenantID: "deck-internal"},
		},
		{
			testName:         "tenant id without private",
			name:             "test",
			info:             &ciop.Metadata{Org: "org", Repo: "repo", Branch: "branch"},
			prowgenOverrides: &ciop.ProwgenOverrides{TenantID: "qe-private"},
		},
		{
			testName:         "expose job for private repos with public results",
			name:             "test",
			info:             &ciop.Metadata{Org: "org", Repo: "repo", Branch: "branch"},
			prowgenOverrides: &ciop.ProwgenOverrides{Private: true, Expose: true},
		},
		{
			testName:         "expose option set but not private",
			name:             "test",
			info:             &ciop.Metadata{Org: "org", Repo: "repo", Branch: "branch"},
			prowgenOverrides: &ciop.ProwgenOverrides{Expose: true},
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.testName, func(t *testing.T) {
			jobBaseGen := NewProwJobBaseBuilder(&ciop.ReleaseBuildConfiguration{CanonicalGoRepository: &testCase.canonicalGoRepository, Prowgen: testCase.prowgenOverrides}, testCase.info, newFakePodSpecBuilder()).Rehearsable(testCase.rehearsable).TestName(testCase.name)
			testhelper.CompareWithFixture(t, jobBaseGen.Build("pull"))
		})
	}
}

func TestNewProwJobBaseBuilderForTest(t *testing.T) {
	clusterProfileResolver := func(name string) (*api.ClusterProfile, error) {
		if name == "alibabacloud" {
			return &api.ClusterProfile{ClusterType: "alibabacloud"}, nil
		}
		return nil, fmt.Errorf("cluster profile %q not found", name)
	}

	ciopconfig := &ciop.ReleaseBuildConfiguration{}
	defaultInfo := &ciop.Metadata{Org: "o", Repo: "r", Branch: "b"}
	testCases := []struct {
		name string

		cfg  *ciop.ReleaseBuildConfiguration
		test ciop.TestStepConfiguration
		info *ciop.Metadata
	}{
		{
			name: "simple container-based test",
			test: ciop.TestStepConfiguration{
				As:                         "simple",
				Commands:                   "make",
				ContainerTestConfiguration: &ciop.ContainerTestConfiguration{From: "src"},
			},
			info: defaultInfo,
		},
		{
			name: "simple container-based test with timeout",
			test: ciop.TestStepConfiguration{
				As:                         "simple",
				Commands:                   "make",
				ContainerTestConfiguration: &ciop.ContainerTestConfiguration{From: "src"},
				Timeout:                    &v1.Duration{Duration: time.Second},
			},
			info: defaultInfo,
		},
		{
			name: "simple container-based test with timeout and no decoration",
			cfg: &ciop.ReleaseBuildConfiguration{
				InputConfiguration: ciop.InputConfiguration{
					BuildRootImage: &ciop.BuildRootImageConfiguration{
						FromRepository: true,
					},
				},
			},
			test: ciop.TestStepConfiguration{
				As:                         "simple",
				Commands:                   "make",
				ContainerTestConfiguration: &ciop.ContainerTestConfiguration{From: "src"},
				Timeout:                    &v1.Duration{Duration: time.Second},
			},
			info: defaultInfo,
		},
		{
			name: "simple container-based test with secret",
			test: ciop.TestStepConfiguration{
				As:                         "simple",
				Commands:                   "make",
				ContainerTestConfiguration: &ciop.ContainerTestConfiguration{From: "src"},
				Secret:                     &ciop.Secret{Name: "s", MountPath: "/path"},
			},
			info: defaultInfo,
		},
		{
			name: "simple container-based test with secrets",
			test: ciop.TestStepConfiguration{
				As:                         "simple",
				Commands:                   "make",
				ContainerTestConfiguration: &ciop.ContainerTestConfiguration{From: "src"},
				Secrets:                    []*ciop.Secret{{Name: "s", MountPath: "/path"}, {Name: "s2", MountPath: "/path2"}},
			},
			info: defaultInfo,
		},
		{
			name: "multi-stage test",
			test: ciop.TestStepConfiguration{
				As: "simple",
				MultiStageTestConfiguration: &ciop.MultiStageTestConfiguration{
					Workflow: pointer.StringPtr("workflow"),
				},
			},
			info: defaultInfo,
		},
		{
			name: "multi-stage test with CSI enabled",
			cfg: &ciop.ReleaseBuildConfiguration{
				Prowgen: &ciop.ProwgenOverrides{EnableSecretsStoreCSIDriver: new(true)},
			},
			test: ciop.TestStepConfiguration{
				As: "simple",
				MultiStageTestConfiguration: &ciop.MultiStageTestConfiguration{
					Workflow: pointer.StringPtr("workflow"),
				},
			},
			info: defaultInfo,
		},
		{
			name: "simple test with CSI enabled",
			cfg: &ciop.ReleaseBuildConfiguration{
				Prowgen: &ciop.ProwgenOverrides{EnableSecretsStoreCSIDriver: new(true)},
			},
			test: ciop.TestStepConfiguration{
				As:                         "simple",
				Commands:                   "make",
				ContainerTestConfiguration: &ciop.ContainerTestConfiguration{From: "src"},
			},
			info: defaultInfo,
		},
		{
			name: "container test with GSM bundle secret",
			test: ciop.TestStepConfiguration{
				As:                         "simple",
				Commands:                   "make",
				ContainerTestConfiguration: &ciop.ContainerTestConfiguration{From: "src"},
				Secrets:                    []*ciop.Secret{{Bundle: "my-bundle", MountPath: "/path"}},
			},
			info: defaultInfo,
		},
		{
			name: "container test with GSM collection group secret",
			test: ciop.TestStepConfiguration{
				As:                         "simple",
				Commands:                   "make",
				ContainerTestConfiguration: &ciop.ContainerTestConfiguration{From: "src"},
				Secrets:                    []*ciop.Secret{{Collection: "col", Group: "grp", MountPath: "/path"}},
			},
			info: defaultInfo,
		},
		{
			name: "container test with mixed k8s and GSM secrets",
			test: ciop.TestStepConfiguration{
				As:                         "simple",
				Commands:                   "make",
				ContainerTestConfiguration: &ciop.ContainerTestConfiguration{From: "src"},
				Secrets:                    []*ciop.Secret{{Name: "k8s-secret", MountPath: "/k8s"}, {Bundle: "bnd", MountPath: "/bnd"}},
			},
			info: defaultInfo,
		},
		{
			name: "multi-stage test with CSI enabled via ci-operator config",
			cfg: &ciop.ReleaseBuildConfiguration{
				Prowgen: &ciop.ProwgenOverrides{EnableSecretsStoreCSIDriver: new(true)},
			},
			test: ciop.TestStepConfiguration{
				As: "simple",
				MultiStageTestConfiguration: &ciop.MultiStageTestConfiguration{
					Workflow: pointer.StringPtr("workflow"),
				},
			},
			info: defaultInfo,
		},
		{
			name: "multi-stage test with CSI disabled via ci-operator config",
			cfg: &ciop.ReleaseBuildConfiguration{
				Prowgen: &ciop.ProwgenOverrides{EnableSecretsStoreCSIDriver: new(false)},
			},
			test: ciop.TestStepConfiguration{
				As: "simple",
				MultiStageTestConfiguration: &ciop.MultiStageTestConfiguration{
					Workflow: pointer.StringPtr("workflow"),
				},
			},
			info: defaultInfo,
		},
		{
			name: "multi-stage test with a prowgen stanza that omits the CSI field",
			cfg: &ciop.ReleaseBuildConfiguration{
				Prowgen: &ciop.ProwgenOverrides{Private: true},
			},
			test: ciop.TestStepConfiguration{
				As: "simple",
				MultiStageTestConfiguration: &ciop.MultiStageTestConfiguration{
					Workflow: pointer.StringPtr("workflow"),
				},
			},
			info: defaultInfo,
		},
		{
			name: "multi-stage test with claim",
			test: ciop.TestStepConfiguration{
				As:           "simple",
				ClusterClaim: &ciop.ClusterClaim{Product: "ocp"},
				MultiStageTestConfiguration: &ciop.MultiStageTestConfiguration{
					Workflow: pointer.StringPtr("workflow"),
				},
			},
			info: defaultInfo,
		},
		{
			name: "multi-stage test with cluster_profile",
			test: ciop.TestStepConfiguration{
				As: "simple",
				MultiStageTestConfiguration: &ciop.MultiStageTestConfiguration{
					ClusterProfile: "alibabacloud",
					Workflow:       pointer.StringPtr("workflow"),
				},
			},
			info: defaultInfo,
		},
		{
			name: "multi-stage test with releases",
			cfg: &ciop.ReleaseBuildConfiguration{
				InputConfiguration: ciop.InputConfiguration{
					Releases: map[string]ciop.UnresolvedRelease{
						"latest": {
							Candidate: &ciop.Candidate{
								ReleaseDescriptor: ciop.ReleaseDescriptor{
									Product: "ocp",
								},
							},
						},
					}},
			},
			test: ciop.TestStepConfiguration{
				As: "simple",
				MultiStageTestConfiguration: &ciop.MultiStageTestConfiguration{
					Workflow: pointer.StringPtr("workflow"),
				},
			},
			info: defaultInfo,
		},
		{
			name: "literal multi-stage test",
			test: ciop.TestStepConfiguration{
				As: "simple",
				MultiStageTestConfigurationLiteral: &ciop.MultiStageTestConfigurationLiteral{
					Test: []ciop.LiteralTestStep{{As: "step", From: "src"}},
				},
			},
			info: defaultInfo,
		},
		{
			name: "simple container-based test with cluster",
			test: ciop.TestStepConfiguration{
				As:                         "simple",
				Commands:                   "make",
				Cluster:                    "build01",
				ContainerTestConfiguration: &ciop.ContainerTestConfiguration{From: "src"},
			},
			info: defaultInfo,
		},
		{
			name: "simple container-based test with job queue name",
			test: ciop.TestStepConfiguration{
				As:                         "simple",
				Commands:                   "make",
				JobQueueName:               "aws-boskos",
				ContainerTestConfiguration: &ciop.ContainerTestConfiguration{From: "src"},
			},
			info: defaultInfo,
		},
		{
			name: "simple with slack reporter config",
			test: ciop.TestStepConfiguration{
				As:                         "unit",
				Commands:                   "make unit",
				ContainerTestConfiguration: &ciop.ContainerTestConfiguration{From: "src"},
				SlackReporterConfig: &ciop.SlackReporterConfig{
					Channel:           "some-channel",
					JobStatesToReport: []prowv1.ProwJobState{"error"},
					ReportTemplate:    "some template",
				},
			},
			info: defaultInfo,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			tc := tc
			t.Parallel()
			if tc.cfg == nil {
				tc.cfg = ciopconfig
			}
			b, err := NewProwJobBaseBuilderForTest(tc.cfg, tc.info, NewCiOperatorPodSpecGenerator(), tc.test, clusterProfileResolver)
			if err != nil {
				t.Fatalf("failed to create the prowjob builder: %s", err)
			}
			prowjob := b.Build("prefix")
			testhelper.CompareWithFixture(t, prowjob)
		})
	}
}

func TestMiscellaneous(t *testing.T) {
	defaultInfo := &ciop.Metadata{
		Org:    "org",
		Repo:   "repo",
		Branch: "branch",
	}
	defaultConfig := &ciop.ReleaseBuildConfiguration{
		Metadata: *defaultInfo,
	}
	simpleBuilder := func() *prowJobBaseBuilder {
		return NewProwJobBaseBuilder(defaultConfig, defaultInfo, newFakePodSpecBuilder())
	}

	t.Parallel()
	testCases := []struct {
		name    string
		builder *prowJobBaseBuilder
	}{
		{
			name:    "WithLabel",
			builder: simpleBuilder().WithLabel("key", "value"),
		},
		{
			name:    "Cluster",
			builder: simpleBuilder().Cluster("build99"),
		},
		{
			name:    "TestName",
			builder: simpleBuilder().TestName("best-test"),
		},
		{
			name:    "Rehearsable",
			builder: simpleBuilder().Rehearsable(true),
		},
		{
			name:    "PathAlias",
			builder: simpleBuilder().PathAlias("alias.path"),
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			tc := tc
			t.Parallel()
			jobBase := tc.builder.Build("default")
			testhelper.CompareWithFixture(t, jobBase)
		})
	}
}
