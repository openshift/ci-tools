package main

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	rbacapi "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/diff"
	"k8s.io/utils/pointer"
	ctrlruntimeclient "sigs.k8s.io/controller-runtime/pkg/client"
	fakectrlruntimeclient "sigs.k8s.io/controller-runtime/pkg/client/fake"
	prowapi "sigs.k8s.io/prow/pkg/apis/prowjobs/v1"
	"sigs.k8s.io/prow/pkg/pod-utils/downwardapi"

	imagev1 "github.com/openshift/api/image/v1"

	"github.com/openshift/ci-tools/pkg/api"
	"github.com/openshift/ci-tools/pkg/defaults"
	"github.com/openshift/ci-tools/pkg/results"
	"github.com/openshift/ci-tools/pkg/secrets"
	"github.com/openshift/ci-tools/pkg/steps"
	"github.com/openshift/ci-tools/pkg/steps/loggingclient"
	"github.com/openshift/ci-tools/pkg/testhelper"
	utilgzip "github.com/openshift/ci-tools/pkg/util/gzip"
	"github.com/openshift/ci-tools/pkg/validation"
)

func init() {
	if err := imagev1.AddToScheme(scheme.Scheme); err != nil {
		panic(fmt.Sprintf("failed to add imagev1 to scheme: %v", err))
	}
}

// TestCheckBlockedCollections covers selected targets and credential extraction.
func TestCheckBlockedCollections(t *testing.T) {
	want := errors.New("test selected: The secret collection blocked is blocked. Contact #forum-ocp-testplatform to get more details.")
	for _, tc := range []struct {
		name        string
		test        api.TestStepConfiguration
		unselected  bool
		raw         bool
		csiDisabled bool
		want        error
	}{
		{name: "CSI disabled with populated policy", test: api.TestStepConfiguration{Secret: &api.Secret{Collection: "blocked"}}, csiDisabled: true},
		{name: "unselected", test: api.TestStepConfiguration{Secret: &api.Secret{Collection: "blocked"}}, unselected: true},
		{name: "selected secret", test: api.TestStepConfiguration{Secret: &api.Secret{Collection: "blocked"}}, want: want},
		{name: "selected raw test", test: api.TestStepConfiguration{Secret: &api.Secret{Collection: "blocked"}}, raw: true, want: want},
		{name: "unselected raw test", test: api.TestStepConfiguration{Secret: &api.Secret{Collection: "blocked"}}, raw: true, unselected: true},
		{name: "selected secrets", test: api.TestStepConfiguration{Secret: &api.Secret{Collection: "allowed"}, Secrets: []*api.Secret{{Collection: "blocked"}}}, want: want},
		{name: "pre", test: api.TestStepConfiguration{MultiStageTestConfigurationLiteral: &api.MultiStageTestConfigurationLiteral{Pre: []api.LiteralTestStep{{Credentials: []api.CredentialReference{{Collection: "blocked"}}}}}}, want: want},
		{name: "test", test: api.TestStepConfiguration{MultiStageTestConfigurationLiteral: &api.MultiStageTestConfigurationLiteral{Test: []api.LiteralTestStep{{Credentials: []api.CredentialReference{{Collection: "blocked"}}}}}}, want: want},
		{name: "post", test: api.TestStepConfiguration{MultiStageTestConfigurationLiteral: &api.MultiStageTestConfigurationLiteral{Post: []api.LiteralTestStep{{Credentials: []api.CredentialReference{{Collection: "blocked"}}}}}}, want: want},
		{name: "profile", test: api.TestStepConfiguration{MultiStageTestConfigurationLiteral: &api.MultiStageTestConfigurationLiteral{ClusterProfileLiteral: &api.ClusterProfileLiteral{Secret: "synced"}}}, want: want},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.test.As = "selected"
			if tc.test.MultiStageTestConfigurationLiteral == nil {
				tc.test.ContainerTestConfiguration = &api.ContainerTestConfiguration{From: "src"}
			}
			o := options{
				enableSecretsStoreCSIDriver: !tc.csiDisabled,
				configSpec:                  &api.ReleaseBuildConfiguration{Tests: []api.TestStepConfiguration{tc.test}},
				gsmConfig: api.GSMConfig{BlockedCollections: map[string]api.BlockedCollection{"blocked": {}}, Bundles: []api.GSMBundle{
					{Name: "synced", SyncToCluster: true, Targets: []api.TargetSpec{{Namespace: "ci"}}, GSMSecrets: []api.GSMSecretRef{{Collection: "blocked"}}},
				}},
			}
			if tc.raw {
				o.configSpec.RawSteps = []api.StepConfiguration{{TestStepConfiguration: &tc.test}}
				o.configSpec.Tests = []api.TestStepConfiguration{{As: "ordinary", Secret: &api.Secret{Collection: "allowed"}, ContainerTestConfiguration: &api.ContainerTestConfiguration{From: "src"}}}
			}
			o.graphConfig = defaults.FromConfigStatic(o.configSpec)
			if tc.raw {
				if err := validation.IsValidGraphConfiguration(o.graphConfig.Steps); err != nil {
					t.Fatal(err)
				}
			}
			selected := "selected"
			if tc.unselected {
				selected = "ordinary"
			}
			err := o.checkBlockedCollections(api.OrderedStepList{{Step: &fakeValidationStep{name: selected}}})
			testhelper.Diff(t, "error", tc.want, err, testhelper.EquateErrorMessage)
		})
	}
}

// TestCheckCredentialCollections covers direct and underlying bundle sources.
func TestCheckCredentialCollections(t *testing.T) {
	fallback := errors.New("The secret collection blocked is blocked. Contact #forum-ocp-testplatform to get more details.")
	sharedConfig := `blocked_collections: {blocked: {}}
bundles:
- name: shared
  sync_to_cluster: true
  targets: [{cluster: build01, namespace: a}]
  gsm_secrets: [{collection: allowed, group: group}]
- name: shared
  sync_to_cluster: true
  targets: [{cluster: build01, namespace: b}]
  gsm_secrets: [{collection: blocked, group: group}]
`
	crossClusterConfig := `blocked_collections: {blocked: {}}
bundles:
- name: shared
  sync_to_cluster: true
  targets: [{cluster: build01, namespace: ci}]
  gsm_secrets: [{collection: allowed, group: group}]
- name: shared
  sync_to_cluster: true
  targets: [{cluster: build02, namespace: ci}]
  gsm_secrets: [{collection: blocked, group: group}]
`
	for _, tc := range []struct {
		name, reason, config string
		credential           api.CredentialReference
		want                 error
	}{
		{name: "explicit field", credential: api.CredentialReference{Collection: "blocked", Group: "group", Field: "field"}, want: fallback},
		{name: "auto discovery with reason", credential: api.CredentialReference{Collection: "blocked", Group: "group"}, reason: "maintenance", want: errors.New("secret collection blocked is blocked: maintenance")},
		{name: "allowed direct", credential: api.CredentialReference{Collection: "allowed"}},
		{name: "bundle", credential: api.CredentialReference{Bundle: "bundle"}, want: fallback},
		{name: "synced bundle", credential: api.CredentialReference{Bundle: "synced", Namespace: "ci"}, want: fallback},
		{name: "legacy synced secret", credential: api.CredentialReference{Name: "synced", Namespace: "ci"}, want: fallback},
		{name: "other namespace", credential: api.CredentialReference{Name: "synced", Namespace: "other"}},
		{name: "dockerconfig", credential: api.CredentialReference{Bundle: "docker"}, want: fallback},
		{name: "allowed bundle", credential: api.CredentialReference{Bundle: "allowed"}},
		{name: "same-named synced bundle allowed namespace", config: sharedConfig, credential: api.CredentialReference{Bundle: "shared", Namespace: "a"}},
		{name: "same-named synced bundle blocked namespace", config: sharedConfig, credential: api.CredentialReference{Bundle: "shared", Namespace: "b"}, want: fallback},
		{name: "ambiguous cross-cluster synced bundle rejects any blocked candidate", config: crossClusterConfig, credential: api.CredentialReference{Bundle: "shared", Namespace: "ci"}, want: fallback},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := options{gsmConfig: api.GSMConfig{
				BlockedCollections: map[string]api.BlockedCollection{"blocked": {Reason: tc.reason}}, DPTPCollection: "blocked",
				Bundles: []api.GSMBundle{
					{Name: "bundle", GSMSecrets: []api.GSMSecretRef{{Collection: "allowed"}, {Collection: "blocked"}}},
					{Name: "synced", SyncToCluster: true, Targets: []api.TargetSpec{{Namespace: "ci"}}, GSMSecrets: []api.GSMSecretRef{{Collection: "blocked"}}},
					{Name: "docker", DockerConfig: &api.DockerConfigSpec{}},
					{Name: "allowed", GSMSecrets: []api.GSMSecretRef{{Collection: "allowed"}}},
				},
			}}
			if tc.config != "" {
				configFile := filepath.Join(t.TempDir(), "gsm-config.yaml")
				if err := os.WriteFile(configFile, []byte(tc.config), 0600); err != nil {
					t.Fatal(err)
				}
				o.gsmConfig = api.GSMConfig{}
				if err := api.LoadGSMConfigFromFile(configFile, &o.gsmConfig); err != nil {
					t.Fatal(err)
				}
				if err := o.gsmConfig.Validate(); err != nil {
					t.Fatal(err)
				}
			}
			testhelper.Diff(t, "error", tc.want, o.checkCredentialCollections(tc.credential), testhelper.EquateErrorMessage)
		})
	}
}

func TestProwMetadata(t *testing.T) {
	tests := []struct {
		id             string
		jobSpec        *api.JobSpec
		namespace      string
		customMetadata map[string]string
	}{
		{
			id: "generate metadata",
			jobSpec: &api.JobSpec{
				JobSpec: downwardapi.JobSpec{
					Refs: &prowapi.Refs{
						Org:  "some-org",
						Repo: "some-repo",
					},
					ExtraRefs: []prowapi.Refs{
						{
							Org:  "some-extra-org",
							Repo: "some-extra-repo",
						},
					},
					ProwJobID: "some-prow-job-id",
				},
			},
			namespace:      "some-namespace",
			customMetadata: nil,
		},
		{
			id: "generate metadata with a custom metadata file",
			jobSpec: &api.JobSpec{
				JobSpec: downwardapi.JobSpec{
					Refs: &prowapi.Refs{
						Org:  "another-org",
						Repo: "another-repo",
					},
					ExtraRefs: []prowapi.Refs{
						{
							Org:  "another-extra-org",
							Repo: "another-extra-repo",
						},
						{
							Org:  "another-extra-org2",
							Repo: "another-extra-repo2",
						},
					},
					ProwJobID: "another-prow-job-id",
				},
			},
			namespace: "another-namespace",
			customMetadata: map[string]string{
				"custom-field1": "custom-value1",
				"custom-field2": "custom-value2",
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.id, func(t *testing.T) {
			err := verifyMetadata(tc.jobSpec, tc.namespace, tc.customMetadata)
			if err != nil {
				t.Fatalf("error while running test: %v", err)
			}
		})
	}
}

func verifyMetadata(jobSpec *api.JobSpec, namespace string, customMetadata map[string]string) error {
	tempDir, err := os.MkdirTemp("", "")
	if err != nil {
		return fmt.Errorf("unable to create temporary directory: %w", err)
	}
	defer os.RemoveAll(tempDir)
	if err := os.Setenv("ARTIFACTS", tempDir); err != nil {
		return err
	}

	metadataFile := filepath.Join(tempDir, "metadata.json")

	// Verify without custom metadata
	c := secrets.NewDynamicCensor()
	o := &options{
		jobSpec:   jobSpec,
		namespace: namespace,
		censor:    &c,
	}

	if err := o.writeMetadataJSON(); err != nil {
		return fmt.Errorf("error while writing metadata JSON: %w", err)
	}

	metadataFileContents, err := os.ReadFile(metadataFile)
	if err != nil {
		return fmt.Errorf("error reading metadata file: %w", err)
	}

	var writtenMetadata prowResultMetadata
	if err := json.Unmarshal(metadataFileContents, &writtenMetadata); err != nil {
		return fmt.Errorf("error parsing prow metadata: %w", err)
	}

	expectedMetadata := prowResultMetadata{
		Revision:      "1",
		Repo:          fmt.Sprintf("%s/%s", jobSpec.Refs.Org, jobSpec.Refs.Repo),
		Repos:         map[string]string{fmt.Sprintf("%s/%s", jobSpec.Refs.Org, jobSpec.Refs.Repo): ""},
		Pod:           jobSpec.ProwJobID,
		WorkNamespace: namespace,
	}

	for _, extraRef := range jobSpec.ExtraRefs {
		expectedMetadata.Repos[fmt.Sprintf("%s/%s", extraRef.Org, extraRef.Repo)] = ""
	}

	if !reflect.DeepEqual(expectedMetadata, writtenMetadata) {
		return fmt.Errorf("written metadata does not match expected metadata: %s", cmp.Diff(expectedMetadata, writtenMetadata))
	}

	testArtifactDirectory := filepath.Join(tempDir, "test-artifact-directory")
	if os.Mkdir(testArtifactDirectory, os.FileMode(0755)) != nil {
		return fmt.Errorf("unable to create artifact directory under temporary directory")
	}

	if len(customMetadata) > 0 {
		testJSON, err := json.MarshalIndent(customMetadata, "", "")
		if err != nil {
			return fmt.Errorf("error marshalling custom metadata: %w", err)
		}
		err = os.WriteFile(filepath.Join(testArtifactDirectory, "custom-prow-metadata.json"), testJSON, os.FileMode(0644))
		if err != nil {
			return fmt.Errorf("unable to create custom metadata file: %w", err)
		}
	}

	// Write a bunch of empty files that should be ignored
	var errs []error
	errs = append(errs, os.WriteFile(filepath.Join(testArtifactDirectory, "a-ignore1.txt"), []byte(``), os.FileMode(0644)))
	errs = append(errs, os.WriteFile(filepath.Join(testArtifactDirectory, "b-ignore1.txt"), []byte(`{"invalid-field1": "invalid-value1"}`), os.FileMode(0644)))
	errs = append(errs, os.WriteFile(filepath.Join(testArtifactDirectory, "d-ignore1.txt"), []byte(``), os.FileMode(0644)))
	errs = append(errs, os.WriteFile(filepath.Join(testArtifactDirectory, "e-ignore1.txt"), []byte(`{"invalid-field2": "invalid-value2"}`), os.FileMode(0644)))
	if err := utilerrors.NewAggregate(errs); err != nil {
		return fmt.Errorf("one or more of the empty *ignore files failed to write: %w", err)
	}

	if err := o.writeMetadataJSON(); err != nil {
		return fmt.Errorf("error while writing metadata JSON: %w", err)
	}

	metadataFileContents, err = os.ReadFile(metadataFile)
	if err != nil {
		return fmt.Errorf("error reading metadata file (second revision): %w", err)
	}

	if err = json.Unmarshal(metadataFileContents, &writtenMetadata); err != nil {
		return fmt.Errorf("error parsing prow metadata (second revision): %w", err)
	}

	revision := "1"
	if len(customMetadata) > 0 {
		revision = "2"
	}

	expectedMetadata.Revision = revision
	expectedMetadata.Metadata = customMetadata
	if !reflect.DeepEqual(expectedMetadata, writtenMetadata) {
		return fmt.Errorf("written metadata does not match expected metadata (second revision): %s", cmp.Diff(expectedMetadata, writtenMetadata))
	}

	return nil
}

func TestGetResolverInfo(t *testing.T) {
	testCases := []struct {
		name       string
		opt        *options
		jobSpec    *api.JobSpec
		injectTest *api.MetadataWithTest
		expected   *api.Metadata
	}{{
		name: "Only JobSpec Refs",
		opt:  &options{},
		jobSpec: &api.JobSpec{
			JobSpec: downwardapi.JobSpec{
				Refs: &prowapi.Refs{
					Org:     "testOrganization",
					Repo:    "testRepo",
					BaseRef: "testBranch",
				},
			},
		},
		expected: &api.Metadata{
			Org:    "testOrganization",
			Repo:   "testRepo",
			Branch: "testBranch",
		},
	}, {
		name: "JobSpec Refs w/ variant set via flag",
		opt:  &options{variant: "v2"},
		jobSpec: &api.JobSpec{
			JobSpec: downwardapi.JobSpec{
				Refs: &prowapi.Refs{
					Org:     "testOrganization",
					Repo:    "testRepo",
					BaseRef: "testBranch",
				},
			},
		},
		expected: &api.Metadata{
			Org:     "testOrganization",
			Repo:    "testRepo",
			Branch:  "testBranch",
			Variant: "v2",
		},
	}, {
		name: "Ref with ExtraRefs",
		opt:  &options{},
		jobSpec: &api.JobSpec{
			JobSpec: downwardapi.JobSpec{
				Refs: &prowapi.Refs{
					Org:     "testOrganization",
					Repo:    "testRepo",
					BaseRef: "testBranch",
				},
				ExtraRefs: []prowapi.Refs{{
					Org:     "anotherOrganization",
					Repo:    "anotherRepo",
					BaseRef: "anotherBranch",
				}},
			},
		},
		expected: &api.Metadata{
			Org:     "testOrganization,anotherOrganization",
			Repo:    "testRepo,anotherRepo",
			Branch:  "testBranch,anotherBranch",
			Variant: ",",
		},
	}, {
		name: "Incomplete refs not used",
		opt:  &options{},
		jobSpec: &api.JobSpec{
			JobSpec: downwardapi.JobSpec{
				Refs: &prowapi.Refs{
					Org:     "testOrganization",
					BaseRef: "testBranch",
				},
				ExtraRefs: []prowapi.Refs{{
					Org:     "anotherOrganization",
					Repo:    "anotherRepo",
					BaseRef: "anotherBranch",
				}},
			},
		},
		expected: &api.Metadata{
			Org:    "anotherOrganization",
			Repo:   "anotherRepo",
			Branch: "anotherBranch",
		},
	}, {
		name: "Refs with single field overridden by options",
		opt: &options{
			repo:    "anotherRepo",
			variant: "v2",
		},
		jobSpec: &api.JobSpec{
			JobSpec: downwardapi.JobSpec{
				Refs: &prowapi.Refs{
					Org:     "testOrganization",
					Repo:    "testRepo",
					BaseRef: "testBranch",
				},
			},
		},
		expected: &api.Metadata{
			Org:     "testOrganization",
			Repo:    "anotherRepo",
			Branch:  "testBranch",
			Variant: "v2",
		},
	}, {
		name: "Only options",
		opt: &options{
			org:     "testOrganization",
			repo:    "testRepo",
			branch:  "testBranch",
			variant: "v2",
		},
		jobSpec: &api.JobSpec{},
		expected: &api.Metadata{
			Org:     "testOrganization",
			Repo:    "testRepo",
			Branch:  "testBranch",
			Variant: "v2",
		},
	}, {
		name: "All fields overridden by options",
		opt: &options{
			org:     "anotherOrganization",
			repo:    "anotherRepo",
			branch:  "anotherBranch",
			variant: "v2",
		},
		jobSpec: &api.JobSpec{
			JobSpec: downwardapi.JobSpec{
				Refs: &prowapi.Refs{
					Org:     "testOrganization",
					Repo:    "testRepo",
					BaseRef: "testBranch",
				},
			},
		},
		expected: &api.Metadata{
			Org:     "anotherOrganization",
			Repo:    "anotherRepo",
			Branch:  "anotherBranch",
			Variant: "v2",
		},
	}, {
		name: "Refs and ExtraRefs with variant (MultiPRPresubmit case)",
		opt: &options{
			org:     "",
			repo:    "",
			branch:  "",
			variant: "v2",
		},
		jobSpec: &api.JobSpec{
			JobSpec: downwardapi.JobSpec{
				Refs: &prowapi.Refs{
					Org:     "testOrganization",
					Repo:    "testRepo",
					BaseRef: "testBranch",
				},
				ExtraRefs: []prowapi.Refs{{
					Org:     "extraOrganization",
					Repo:    "extraRepo",
					BaseRef: "extraBranch",
				}},
			},
		},
		expected: &api.Metadata{
			Org:     "testOrganization,extraOrganization",
			Repo:    "testRepo,extraRepo",
			Branch:  "testBranch,extraBranch",
			Variant: "v2,",
		},
	}, {
		name: "Refs and 2 ExtraRefs with variant",
		opt: &options{
			org:     "",
			repo:    "",
			branch:  "",
			variant: "v2",
		},
		jobSpec: &api.JobSpec{
			JobSpec: downwardapi.JobSpec{
				Refs: &prowapi.Refs{
					Org:     "testOrganization",
					Repo:    "testRepo",
					BaseRef: "testBranch",
				},
				ExtraRefs: []prowapi.Refs{{
					Org:     "extraOrganization",
					Repo:    "extraRepo",
					BaseRef: "extraBranch",
				}, {
					Org:     "moreOrganization",
					Repo:    "moreRepo",
					BaseRef: "moreBranch",
				}},
			},
		},
		expected: &api.Metadata{
			Org:     "testOrganization,extraOrganization,moreOrganization",
			Repo:    "testRepo,extraRepo,moreRepo",
			Branch:  "testBranch,extraBranch,moreBranch",
			Variant: "v2,,",
		},
	}, {
		// Regression test: an extra ref added to check out the source repository of a test
		// injected via --with-test-from (see withInjectedSourceRef in
		// pkg/controller/prpqr_reconciler) exists only so the carried-over images have a
		// checkout to build from. It must not be resolved as a configuration to merge:
		// doing so would make the resolver treat it as the config the injected test is
		// already part of, skip the injection and leave those images un-namespaced.
		name: "checkout ref for the injected test's source is not resolved as a config",
		opt:  &options{injectTestSourceCheckout: true},
		jobSpec: &api.JobSpec{
			JobSpec: downwardapi.JobSpec{
				Refs: &prowapi.Refs{
					Org:     "org",
					Repo:    "component",
					BaseRef: "main",
				},
				ExtraRefs: []prowapi.Refs{{
					Org:     "org",
					Repo:    "source",
					BaseRef: "main",
				}},
			},
		},
		injectTest: &api.MetadataWithTest{
			Metadata: api.Metadata{Org: "org", Repo: "source", Branch: "main", Variant: "4.21"},
			Test:     "e2e",
		},
		expected: &api.Metadata{
			Org:     "org",
			Repo:    "component",
			Branch:  "main",
			Variant: "",
		},
	}, {
		// The /payload-job-with-prs shape: a periodic has no Refs, so every code ref is
		// an ExtraRef. The PRs under test (which have Pulls) are resolved as configs; the
		// injected test's checkout ref is not.
		name: "extra refs only: PRs under test are resolved, the injected test's checkout is not",
		opt:  &options{injectTestSourceCheckout: true},
		jobSpec: &api.JobSpec{
			JobSpec: downwardapi.JobSpec{
				ExtraRefs: []prowapi.Refs{{
					Org:     "org",
					Repo:    "component",
					BaseRef: "main",
					Pulls:   []prowapi.Pull{{Number: 1}},
				}, {
					Org:     "org",
					Repo:    "source",
					BaseRef: "main",
				}},
			},
		},
		injectTest: &api.MetadataWithTest{
			Metadata: api.Metadata{Org: "org", Repo: "source", Branch: "main", Variant: "4.21"},
			Test:     "e2e",
		},
		expected: &api.Metadata{
			Org:     "org",
			Repo:    "component",
			Branch:  "main",
			Variant: "",
		},
	}, {
		// A PRPQR can pin a component at a branch/SHA without a pull request. Such a ref
		// also has no Pulls, but it is an original input, not a checkout added for the
		// injected test, so it must still be resolved (including its other images).
		name: "pinned component without pulls is still resolved",
		opt:  &options{},
		jobSpec: &api.JobSpec{
			JobSpec: downwardapi.JobSpec{
				ExtraRefs: []prowapi.Refs{{
					Org:     "org",
					Repo:    "component",
					BaseRef: "main",
					Pulls:   []prowapi.Pull{{Number: 1}},
				}, {
					Org:     "org",
					Repo:    "source",
					BaseRef: "main",
					BaseSHA: "deadbeef",
				}},
			},
		},
		injectTest: &api.MetadataWithTest{
			Metadata: api.Metadata{Org: "org", Repo: "source", Branch: "main", Variant: "4.21"},
			Test:     "e2e",
		},
		expected: &api.Metadata{
			Org:     "org,org",
			Repo:    "component,source",
			Branch:  "main,main",
			Variant: ",",
		},
	}, {
		// A PR from the injected test's own repository is a ref to merge like any other,
		// so it stays in the metadata.
		name: "PR from the injected test's own source repo is still resolved",
		opt:  &options{},
		jobSpec: &api.JobSpec{
			JobSpec: downwardapi.JobSpec{
				ExtraRefs: []prowapi.Refs{{
					Org:     "org",
					Repo:    "component",
					BaseRef: "main",
					Pulls:   []prowapi.Pull{{Number: 1}},
				}, {
					Org:     "org",
					Repo:    "source",
					BaseRef: "main",
					Pulls:   []prowapi.Pull{{Number: 2}},
				}},
			},
		},
		injectTest: &api.MetadataWithTest{
			Metadata: api.Metadata{Org: "org", Repo: "source", Branch: "main", Variant: "4.21"},
			Test:     "e2e",
		},
		expected: &api.Metadata{
			Org:     "org,org",
			Repo:    "component,source",
			Branch:  "main,main",
			Variant: ",",
		},
	}, {
		// When the injected test's repository is the only ref, it is the config to
		// resolve, not a checkout-only ref to drop.
		name: "injected test's source as the only ref is kept",
		opt:  &options{variant: "4.21"},
		jobSpec: &api.JobSpec{
			JobSpec: downwardapi.JobSpec{
				ExtraRefs: []prowapi.Refs{{
					Org:     "org",
					Repo:    "source",
					BaseRef: "main",
				}},
			},
		},
		injectTest: &api.MetadataWithTest{
			Metadata: api.Metadata{Org: "org", Repo: "source", Branch: "main", Variant: "4.21"},
			Test:     "e2e",
		},
		expected: &api.Metadata{
			Org:     "org",
			Repo:    "source",
			Branch:  "main",
			Variant: "4.21",
		},
	}}
	for _, testCase := range testCases {
		actual := testCase.opt.getResolverInfo(testCase.jobSpec, testCase.injectTest)
		if !reflect.DeepEqual(actual, testCase.expected) {
			t.Errorf("%s: Actual does not match expected:\n%s", testCase.name, diff.ObjectReflectDiff(testCase.expected, actual))
		}
	}
}

const rawConfig = `tag_specification:
  name: '4.0'
  namespace: ocp
promotion:
  to:
  - name: '4.0'
    namespace: ocp
    additional_images:
      artifacts: artifacts
    excluded_images:
    - machine-os-content
base_images:
  base:
    name: '4.0'
    namespace: ocp
    tag: base
  base-machine:
    name: fedora
    namespace: openshift
    tag: '29'
  machine-os-content-base:
    name: '4.0'
    namespace: ocp
    tag: machine-os-content
binary_build_commands: make build WHAT='cmd/hypershift vendor/k8s.io/kubernetes/cmd/hyperkube'
canonical_go_repository: github.com/openshift/origin
images:
  items:
  - dockerfile_path: images/template-service-broker/Dockerfile.rhel
    from: base
    to: template-service-broker
    inputs:
      bin:
        as:
        - builder
  - dockerfile_path: images/cli/Dockerfile.rhel
    from: base
    to: cli
    inputs:
      bin:
        as:
        - builder
  - dockerfile_path: images/hypershift/Dockerfile.rhel
    from: base
    to: hypershift
    inputs:
      bin:
        as:
        - builder
  - dockerfile_path: images/hyperkube/Dockerfile.rhel
    from: base
    to: hyperkube
    inputs:
      bin:
        as:
        - builder
  - dockerfile_path: images/tests/Dockerfile.rhel
    from: cli
    to: tests
    inputs:
      bin:
        as:
        - builder
  - context_dir: images/deployer/
    dockerfile_path: Dockerfile.rhel
    from: cli
    to: deployer
  - context_dir: images/recycler/
    dockerfile_path: Dockerfile.rhel
    from: cli
    to: recycler
  - dockerfile_path: images/sdn/Dockerfile.rhel
    from: base
    to: node # TODO: SDN
    inputs:
      bin:
        as:
        - builder
  - context_dir: images/os/
    from: base
    inputs:
      base-machine-with-rpms:
        as:
        - builder
      machine-os-content-base:
        as:
        -  registry.svc.ci.openshift.org/openshift/origin-v4.0:machine-os-content
    to: machine-os-content
raw_steps:
- pipeline_image_cache_step:
    commands: mkdir -p _output/local/releases; touch _output/local/releases/CHECKSUM;
      echo $'FROM bin AS bin\nFROM rpms AS rpms\nFROM centos:7\nCOPY --from=bin /go/src/github.com/openshift/origin/_output/local/releases
      /srv/zips/\nCOPY --from=rpms /go/src/github.com/openshift/origin/_output/local/releases/rpms/*
      /srv/repo/' > _output/local/releases/Dockerfile; make build-cross
    from: bin
    to: bin-cross
- project_directory_image_build_step:
    from: base
    inputs:
      bin-cross:
        as:
        - bin
        paths:
        - destination_dir: .
          source_path: /go/src/github.com/openshift/origin/_output/local/releases/Dockerfile
      rpms:
        as:
        - rpms
      src: {}
    optional: true
    to: artifacts
- output_image_tag_step:
    from: artifacts
    optional: true
    to:
      name: stable
      tag: artifacts
- rpm_image_injection_step:
    from: base
    to: base-with-rpms
- rpm_image_injection_step:
    from: base-machine
    to: base-machine-with-rpms
resources:
  '*':
    limits:
      memory: 6Gi
    requests:
      cpu: 100m
      memory: 200Mi
  bin:
    limits:
      memory: 12Gi
    requests:
      cpu: '3'
      memory: 8Gi
  bin-cross:
    limits:
      memory: 12Gi
    requests:
      cpu: '3'
      memory: 8Gi
  cmd:
    limits:
      memory: 11Gi
    requests:
      cpu: '3'
      memory: 8Gi
  integration:
    limits:
      memory: 18Gi
    requests:
      cpu: '3'
      memory: 14Gi
  rpms:
    limits:
      memory: 10Gi
    requests:
      cpu: '3'
      memory: 8Gi
  unit:
    limits:
      memory: 14Gi
    requests:
      cpu: '3'
      memory: 11Gi
  verify:
    limits:
      memory: 12Gi
    requests:
      cpu: '3'
      memory: 8Gi
rpm_build_commands: make build-rpms
build_root:
  image_stream_tag:
    name: src-cache-origin
    namespace: ci
    tag: master
tests:
- as: cmd
  commands: TMPDIR=/tmp/volume ARTIFACT_DIR=/tmp/artifacts JUNIT_REPORT=1
    KUBERNETES_SERVICE_HOST= make test-cmd -k
  container:
    from: bin
    memory_backed_volume:
      size: 4Gi
- as: unit
  commands: ARTIFACT_DIR=/tmp/artifacts JUNIT_REPORT=1 TEST_KUBE=true KUBERNETES_SERVICE_HOST=
    hack/test-go.sh
  container:
    from: src
- as: integration
  commands: GOMAXPROCS=8 TMPDIR=/tmp/volume ARTIFACT_DIR=/tmp/artifacts JUNIT_REPORT=1
    KUBERNETES_SERVICE_HOST= make test-integration
  container:
    from: bin
    memory_backed_volume:
      size: 4Gi
- as: verify
  commands: ARTIFACT_DIR=/tmp/artifacts JUNIT_REPORT=1 KUBERNETES_SERVICE_HOST= make
    verify -k
  container:
    from: bin
`

var parsedConfig = &api.ReleaseBuildConfiguration{
	InputConfiguration: api.InputConfiguration{
		BaseImages: map[string]api.ImageStreamTagReference{
			"base": {
				Name:      "4.0",
				Namespace: "ocp",
				Tag:       "base",
			},
			"base-machine": {
				Name:      "fedora",
				Namespace: "openshift",
				Tag:       "29",
			},
			"machine-os-content-base": {
				Name:      "4.0",
				Namespace: "ocp",
				Tag:       "machine-os-content",
			},
		},
		BuildRootImage: &api.BuildRootImageConfiguration{
			ImageStreamTagReference: &api.ImageStreamTagReference{
				Name:      "src-cache-origin",
				Namespace: "ci",
				Tag:       "master",
			},
		},
		ReleaseTagConfiguration: &api.ReleaseTagConfiguration{
			Name:      "4.0",
			Namespace: "ocp",
		},
	},
	BinaryBuildCommands:     `make build WHAT='cmd/hypershift vendor/k8s.io/kubernetes/cmd/hyperkube'`,
	TestBinaryBuildCommands: "",
	RpmBuildCommands:        "make build-rpms",
	RpmBuildLocation:        "",
	CanonicalGoRepository:   pointer.StringPtr("github.com/openshift/origin"),
	Images: api.ImageConfiguration{Items: []api.ProjectDirectoryImageBuildStepConfiguration{{
		From: "base",
		To:   "template-service-broker",
		ProjectDirectoryImageBuildInputs: api.ProjectDirectoryImageBuildInputs{
			DockerfilePath: "images/template-service-broker/Dockerfile.rhel",
			Inputs:         map[string]api.ImageBuildInputs{"bin": {As: []string{"builder"}}},
		},
	}, {
		From: "base",
		To:   "cli",
		ProjectDirectoryImageBuildInputs: api.ProjectDirectoryImageBuildInputs{
			DockerfilePath: "images/cli/Dockerfile.rhel",
			Inputs:         map[string]api.ImageBuildInputs{"bin": {As: []string{"builder"}}},
		},
	}, {
		From: "base",
		To:   "hypershift",
		ProjectDirectoryImageBuildInputs: api.ProjectDirectoryImageBuildInputs{
			DockerfilePath: "images/hypershift/Dockerfile.rhel",
			Inputs:         map[string]api.ImageBuildInputs{"bin": {As: []string{"builder"}}},
		},
	}, {
		From: "base",
		To:   "hyperkube",
		ProjectDirectoryImageBuildInputs: api.ProjectDirectoryImageBuildInputs{
			DockerfilePath: "images/hyperkube/Dockerfile.rhel",
			Inputs:         map[string]api.ImageBuildInputs{"bin": {As: []string{"builder"}}},
		},
	}, {
		From: "cli",
		To:   "tests",
		ProjectDirectoryImageBuildInputs: api.ProjectDirectoryImageBuildInputs{
			DockerfilePath: "images/tests/Dockerfile.rhel",
			Inputs:         map[string]api.ImageBuildInputs{"bin": {As: []string{"builder"}}},
		},
	}, {
		From: "cli",
		To:   "deployer",
		ProjectDirectoryImageBuildInputs: api.ProjectDirectoryImageBuildInputs{
			DockerfilePath: "Dockerfile.rhel",
			ContextDir:     "images/deployer/",
		},
	}, {
		From: "cli",
		To:   "recycler",
		ProjectDirectoryImageBuildInputs: api.ProjectDirectoryImageBuildInputs{
			DockerfilePath: "Dockerfile.rhel",
			ContextDir:     "images/recycler/",
		},
	}, {
		From: "base",
		To:   "node",
		ProjectDirectoryImageBuildInputs: api.ProjectDirectoryImageBuildInputs{
			DockerfilePath: "images/sdn/Dockerfile.rhel",
			Inputs:         map[string]api.ImageBuildInputs{"bin": {As: []string{"builder"}}},
		},
	}, {
		From: "base",
		To:   "machine-os-content",
		ProjectDirectoryImageBuildInputs: api.ProjectDirectoryImageBuildInputs{
			ContextDir: "images/os/",
			Inputs: map[string]api.ImageBuildInputs{
				"base-machine-with-rpms":  {As: []string{"builder"}},
				"machine-os-content-base": {As: []string{"registry.svc.ci.openshift.org/openshift/origin-v4.0:machine-os-content"}},
			},
		},
	}}},
	RawSteps: []api.StepConfiguration{{
		PipelineImageCacheStepConfiguration: &api.PipelineImageCacheStepConfiguration{
			From:     "bin",
			To:       "bin-cross",
			Commands: `mkdir -p _output/local/releases; touch _output/local/releases/CHECKSUM; echo $'FROM bin AS bin\nFROM rpms AS rpms\nFROM centos:7\nCOPY --from=bin /go/src/github.com/openshift/origin/_output/local/releases /srv/zips/\nCOPY --from=rpms /go/src/github.com/openshift/origin/_output/local/releases/rpms/* /srv/repo/' > _output/local/releases/Dockerfile; make build-cross`,
		},
	}, {
		ProjectDirectoryImageBuildStepConfiguration: &api.ProjectDirectoryImageBuildStepConfiguration{
			From: "base",
			To:   "artifacts",
			ProjectDirectoryImageBuildInputs: api.ProjectDirectoryImageBuildInputs{
				Inputs: map[string]api.ImageBuildInputs{
					"bin-cross": {As: []string{"bin"}, Paths: []api.ImageSourcePath{{DestinationDir: ".", SourcePath: "/go/src/github.com/openshift/origin/_output/local/releases/Dockerfile"}}},
					"rpms":      {As: []string{"rpms"}},
					"src":       {},
				},
			},
			Optional: true,
		},
	}, {
		OutputImageTagStepConfiguration: &api.OutputImageTagStepConfiguration{
			From:     "artifacts",
			To:       api.ImageStreamTagReference{Name: "stable", Tag: "artifacts"},
			Optional: true,
		},
	}, {
		RPMImageInjectionStepConfiguration: &api.RPMImageInjectionStepConfiguration{
			From: "base",
			To:   "base-with-rpms",
		},
	}, {
		RPMImageInjectionStepConfiguration: &api.RPMImageInjectionStepConfiguration{
			From: "base-machine",
			To:   "base-machine-with-rpms",
		},
	}},
	PromotionConfiguration: &api.PromotionConfiguration{
		Targets: []api.PromotionTarget{{
			Namespace:        "ocp",
			Name:             "4.0",
			AdditionalImages: map[string]string{"artifacts": "artifacts"},
			ExcludedImages:   []string{"machine-os-content"},
		}},
	},
	Resources: map[string]api.ResourceRequirements{
		"*":           {Limits: map[string]string{"memory": "6Gi"}, Requests: map[string]string{"cpu": "100m", "memory": "200Mi"}},
		"bin":         {Limits: map[string]string{"memory": "12Gi"}, Requests: map[string]string{"cpu": "3", "memory": "8Gi"}},
		"bin-cross":   {Limits: map[string]string{"memory": "12Gi"}, Requests: map[string]string{"cpu": "3", "memory": "8Gi"}},
		"cmd":         {Limits: map[string]string{"memory": "11Gi"}, Requests: map[string]string{"cpu": "3", "memory": "8Gi"}},
		"integration": {Limits: map[string]string{"memory": "18Gi"}, Requests: map[string]string{"cpu": "3", "memory": "14Gi"}},
		"rpms":        {Limits: map[string]string{"memory": "10Gi"}, Requests: map[string]string{"cpu": "3", "memory": "8Gi"}},
		"unit":        {Limits: map[string]string{"memory": "14Gi"}, Requests: map[string]string{"cpu": "3", "memory": "11Gi"}},
		"verify":      {Limits: map[string]string{"memory": "12Gi"}, Requests: map[string]string{"cpu": "3", "memory": "8Gi"}},
	},
	Tests: []api.TestStepConfiguration{{
		As:       "cmd",
		Commands: `TMPDIR=/tmp/volume ARTIFACT_DIR=/tmp/artifacts JUNIT_REPORT=1 KUBERNETES_SERVICE_HOST= make test-cmd -k`,
		ContainerTestConfiguration: &api.ContainerTestConfiguration{
			From: "bin",
			MemoryBackedVolume: &api.MemoryBackedVolume{
				Size: "4Gi",
			},
		},
	}, {
		As:       "unit",
		Commands: `ARTIFACT_DIR=/tmp/artifacts JUNIT_REPORT=1 TEST_KUBE=true KUBERNETES_SERVICE_HOST= hack/test-go.sh`,
		ContainerTestConfiguration: &api.ContainerTestConfiguration{
			From: "src",
		},
	}, {
		As:       "integration",
		Commands: `GOMAXPROCS=8 TMPDIR=/tmp/volume ARTIFACT_DIR=/tmp/artifacts JUNIT_REPORT=1 KUBERNETES_SERVICE_HOST= make test-integration`,
		ContainerTestConfiguration: &api.ContainerTestConfiguration{
			From: "bin",
			MemoryBackedVolume: &api.MemoryBackedVolume{
				Size: "4Gi",
			},
		},
	}, {
		As:       "verify",
		Commands: `ARTIFACT_DIR=/tmp/artifacts JUNIT_REPORT=1 KUBERNETES_SERVICE_HOST= make verify -k`,
		ContainerTestConfiguration: &api.ContainerTestConfiguration{
			From: "bin",
		},
	}},
}

const configWithInvalidField = `
tests:
- as: e2e-aws-multistage
  steps:
    invalid_field: bad
    cluster_profile: aws
    workflow: origin-e2e-aws
`

type fakeGcsReader struct {
	content []byte
}

func (b fakeGcsReader) Read(filePath string) ([]byte, error) {
	return b.content, nil
}

func TestConfig(t *testing.T) {
	var testCases = []struct {
		name          string
		config        string
		asFile        bool
		asEnv         bool
		asGcsUrlEnv   bool
		compressEnv   bool
		expected      *api.ReleaseBuildConfiguration
		isGzipped     bool
		expectedError bool
	}{
		{
			name:          "loading config from file works",
			config:        rawConfig,
			asFile:        true,
			expected:      parsedConfig,
			expectedError: false,
		},
		{
			name:          "loading config from gzipped file works",
			config:        rawConfig,
			asFile:        true,
			expected:      parsedConfig,
			isGzipped:     true,
			expectedError: false,
		},
		{
			name:          "loading config from env works",
			config:        rawConfig,
			asEnv:         true,
			expected:      parsedConfig,
			expectedError: false,
		},
		{
			name:          "loading config from compressed env works",
			config:        rawConfig,
			asEnv:         true,
			compressEnv:   true,
			expected:      parsedConfig,
			expectedError: false,
		},
		{
			name:          "loading config from GCS URL env works",
			config:        rawConfig,
			asGcsUrlEnv:   true,
			expected:      parsedConfig,
			expectedError: false,
		},
		{
			name:          "loading config from compressed GCS URL env works",
			config:        rawConfig,
			asGcsUrlEnv:   true,
			compressEnv:   true,
			expected:      parsedConfig,
			expectedError: false,
		},
		{
			name:          "no file or env fails to load config",
			config:        rawConfig,
			asEnv:         true,
			expected:      parsedConfig,
			expectedError: false,
		},
		{
			name:          "extra fields results in error",
			config:        configWithInvalidField,
			asEnv:         true,
			expected:      nil,
			expectedError: true,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			var path string
			var gcsReader fakeGcsReader
			if testCase.asFile {
				temp, err := os.CreateTemp("", "")
				if err != nil {
					t.Fatalf("%s: failed to create temp config file: %v", testCase.name, err)
				}
				defer func() {
					if err := os.Remove(temp.Name()); err != nil {
						t.Fatalf("%s: failed to remove temp config file: %v", testCase.name, err)
					}
				}()
				path = temp.Name()

				if testCase.isGzipped {
					w := gzip.NewWriter(temp)
					if _, err := w.Write([]byte(testCase.config)); err != nil {
						t.Fatalf("%s: failed to populate temp config file with gzipped data: %v", testCase.name, err)
					}
					w.Close()
				} else {
					if err := os.WriteFile(path, []byte(testCase.config), 0664); err != nil {
						t.Fatalf("%s: failed to populate temp config file: %v", testCase.name, err)
					}
				}
			}
			if testCase.asEnv {
				config := testCase.config
				if testCase.compressEnv {
					var err error
					config, err = utilgzip.CompressStringAndBase64(config)
					if err != nil {
						t.Fatalf("Failed to compress config: %v", err)
					}
				}
				if err := os.Setenv("CONFIG_SPEC", config); err != nil {
					t.Fatalf("%s: failed to populate env var: %v", testCase.name, err)
				}
			}
			if testCase.asGcsUrlEnv {
				config := testCase.config
				if testCase.compressEnv {
					var err error
					config, err = utilgzip.CompressStringAndBase64(config)
					if err != nil {
						t.Fatalf("Failed to compress config: %v", err)
					}
				}
				gcsReader = fakeGcsReader{content: []byte(config)}
				if err := os.Setenv("CONFIG_SPEC_GCS_URL", "some-path"); err != nil {
					t.Fatalf("%s: failed to populate env var: %v", testCase.name, err)
				}
			}
			config, err := (&options{configSpecPath: path}).loadConfig(nil, gcsReader)
			if err == nil && testCase.expectedError {
				t.Errorf("%s: expected an error, but got none", testCase.name)
			}
			if err != nil && !testCase.expectedError {
				t.Errorf("%s: expected no error, but got one: %v", testCase.name, err)
			}
			if actual, expected := config, testCase.expected; !reflect.DeepEqual(actual, expected) {
				t.Errorf("%s: didn't get correct config: %v", testCase.name, diff.ObjectReflectDiff(actual, expected))
			}

		})
	}
}

func TestErrWroteJUnit(t *testing.T) {
	// this simulates the error chain bubbling up to the top of the call chain
	rootCause := errors.New("failure")
	reasonedErr := results.ForReason("something").WithError(rootCause).Errorf("couldn't do it: %v", rootCause)
	withJunit := &errWroteJUnit{wrapped: reasonedErr}
	defaulted := results.DefaultReason(withJunit)

	if !errors.Is(defaulted, &errWroteJUnit{}) {
		t.Error("expected the top-level error to still expose that we wrote jUnit")
	}
	testhelper.Diff(t, "reasons", results.Reasons(defaulted), []string{"something"})
}

func TestBuildPartialGraph(t *testing.T) {
	testCases := []struct {
		name           string
		input          []api.Step
		targetName     string
		expectedErrors []error
	}{
		{
			name: "Missing input image results in human-readable error",
			input: []api.Step{
				steps.InputImageTagStep(
					&api.InputImageTagStepConfiguration{InputImage: api.InputImage{To: api.PipelineImageStreamTagReferenceRoot}},
					loggingclient.New(fakectrlruntimeclient.NewClientBuilder().WithRuntimeObjects(&imagev1.ImageStreamTag{ObjectMeta: metav1.ObjectMeta{Name: ":"}}).Build(), nil),
					nil,
				),
				steps.SourceStep(api.SourceStepConfiguration{From: api.PipelineImageStreamTagReferenceRoot, To: api.PipelineImageStreamTagReferenceSource}, api.ResourceConfiguration{}, nil, nil, &api.JobSpec{}, nil, nil, nil),
				steps.ProjectDirectoryImageBuildStep(
					api.ProjectDirectoryImageBuildStepConfiguration{
						From: api.PipelineImageStreamTagReferenceSource,
						ProjectDirectoryImageBuildInputs: api.ProjectDirectoryImageBuildInputs{
							Inputs: map[string]api.ImageBuildInputs{"cli": {Paths: []api.ImageSourcePath{{DestinationDir: ".", SourcePath: "/usr/bin/oc"}}}},
						},
						To: api.PipelineImageStreamTagReference("oc-bin-image"),
					},
					&api.ReleaseBuildConfiguration{}, api.ResourceConfiguration{}, nil, nil, nil, nil, nil,
				),
				steps.OutputImageTagStep(api.OutputImageTagStepConfiguration{From: api.PipelineImageStreamTagReference("oc-bin-image")}, nil, nil),
				steps.ImagesReadyStep(steps.OutputImageTagStep(api.OutputImageTagStepConfiguration{From: api.PipelineImageStreamTagReference("oc-bin-image")}, nil, nil).Creates()),
			},
			targetName: "[images]",
			expectedErrors: []error{
				errors.New("steps are missing dependencies"),
				errors.New(`step [output::] is missing dependencies: <&api.internalImageStreamLink{name:"stable"}>, <&api.internalImageStreamTagLink{name:"pipeline", tag:"oc-bin-image", unsatisfiableError:""}>`),
				errors.New(`step oc-bin-image is missing dependencies: "cli" is neither an imported nor a built image`),
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			graph, err := api.BuildPartialGraph(tc.input, []string{tc.targetName})
			if err != nil {
				t.Fatalf("failed to build graph: %v", err)
			}

			// Apparently we only coincidentally validate the graph during the topologicalSort we do prior to printing it
			_, errs := graph.TopologicalSort()
			testhelper.Diff(t, "errors", errs, tc.expectedErrors, testhelper.EquateErrorMessage)
		})
	}
}

type fakeValidationStep struct {
	name string
	err  error
}

func (*fakeValidationStep) Inputs() (api.InputDefinition, error) { return nil, nil }
func (*fakeValidationStep) Run(ctx context.Context) error        { return nil }
func (*fakeValidationStep) Requires() []api.StepLink             { return nil }
func (*fakeValidationStep) Creates() []api.StepLink              { return nil }
func (f *fakeValidationStep) Name() string                       { return f.name }
func (*fakeValidationStep) Description() string                  { return "" }
func (*fakeValidationStep) Provides() api.ParameterMap           { return nil }
func (f *fakeValidationStep) Validate() error                    { return f.err }
func (*fakeValidationStep) Objects() []ctrlruntimeclient.Object  { return nil }

func (*fakeValidationStep) IsMultiArch() bool { return false }
func (*fakeValidationStep) SetMultiArch(bool) {}

func TestValidateSteps(t *testing.T) {
	valid0 := fakeValidationStep{name: "valid0"}
	valid1 := fakeValidationStep{name: "valid1"}
	valid2 := fakeValidationStep{name: "valid2"}
	valid3 := fakeValidationStep{name: "valid3"}
	invalid0 := fakeValidationStep{
		name: "invalid0",
		err:  errors.New("invalid0"),
	}
	for _, tc := range []struct {
		name     string
		expected bool
		steps    api.OrderedStepList
	}{{
		name:     "empty graph",
		expected: true,
	}, {
		name:     "valid graph",
		expected: true,
		steps: api.OrderedStepList{{
			Step: &valid0,
			Children: []*api.StepNode{
				{Step: &valid1},
				{Step: &valid2},
			},
		}, {
			Step: &valid3,
		}},
	}, {
		name: "invalid graph",
		steps: api.OrderedStepList{{
			Step: &valid0,
			Children: []*api.StepNode{
				{Step: &valid1},
				{Step: &valid2},
			},
		}, {
			Step: &invalid0,
			Children: []*api.StepNode{
				{Step: &valid1},
				{Step: &valid2},
			},
		}},
	}} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateSteps(tc.steps)
			if (err == nil) != tc.expected {
				t.Errorf("got %v, want %v", err == nil, tc.expected)
			}
		})
	}
}

func TestLoadLeaseCredentials(t *testing.T) {
	dir, err := os.MkdirTemp("", "test")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)

	leaseServerCredentialsFile := filepath.Join(dir, "leaseServerCredentialsFile")
	if err := os.WriteFile(leaseServerCredentialsFile, []byte("ci-new:secret-new"), 0644); err != nil {
		t.Fatal(err)
	}

	leaseServerCredentialsInvalidFile := filepath.Join(dir, "leaseServerCredentialsInvalidFile")
	if err := os.WriteFile(leaseServerCredentialsInvalidFile, []byte("no-colon"), 0644); err != nil {
		t.Fatal(err)
	}

	testCases := []struct {
		name                       string
		leaseServerCredentialsFile string
		expectedUsername           string
		passwordGetterVerify       func(func() []byte) error
		expectedErr                error
	}{
		{
			name:                       "valid credential file",
			leaseServerCredentialsFile: leaseServerCredentialsFile,
			expectedUsername:           "ci-new",
			passwordGetterVerify: func(passwordGetter func() []byte) error {
				p := string(passwordGetter())
				if diff := cmp.Diff("secret-new", p); diff != "" {
					return fmt.Errorf("actual does not match expected, diff: %s", diff)
				}
				return nil
			},
		},
		{
			name:                       "wrong credential file",
			leaseServerCredentialsFile: leaseServerCredentialsInvalidFile,
			expectedErr:                fmt.Errorf("got invalid content of lease server credentials file which must be of the form '<username>:<passwrod>'"),
		},
	}

	for _, tc := range testCases {

		t.Run(tc.name, func(t *testing.T) {
			username, passwordGetter, err := loadLeaseCredentials(tc.leaseServerCredentialsFile)
			if diff := cmp.Diff(tc.expectedUsername, username); diff != "" {
				t.Errorf("actual does not match expected, diff: %s", diff)
			}
			if diff := cmp.Diff(tc.expectedErr, err, testhelper.EquateErrorMessage); diff != "" {
				t.Errorf("actualError does not match expectedError, diff: %s", diff)
			}
			if tc.passwordGetterVerify != nil {
				if err := tc.passwordGetterVerify(passwordGetter); err != nil {
					t.Errorf("unexpcected error: %v", err)
				}
			}
		})
	}
}

func TestExcludeContextCancelledErrors(t *testing.T) {
	testCases := []struct {
		id       string
		errs     []error
		expected []error
	}{
		{
			id: "no context cancelled errors, no changes expected",
			errs: []error{
				results.ForReason("step_failed").WithError(errors.New("oopsie")).Errorf("step foo failed: oopsie"),
				results.ForReason("step_failed").WithError(errors.New("oopsie")).Errorf("step bar failed: oopsie"),
			},
			expected: []error{
				results.ForReason("step_failed").WithError(errors.New("oopsie")).Errorf("step foo failed: oopsie"),
				results.ForReason("step_failed").WithError(errors.New("oopsie")).Errorf("step bar failed: oopsie"),
			},
		},
		{
			id: "context cancelled errors, changes expected",
			errs: []error{
				results.ForReason("step_failed").WithError(errors.New("oopsie")).Errorf("step foo failed: oopsie"),
				results.ForReason("step_failed").WithError(context.Canceled).Errorf("step bar failed: %v", context.Canceled),
			},
			expected: []error{
				results.ForReason("step_failed").WithError(errors.New("oopsie")).Errorf("step foo failed: oopsie"),
			},
		},
	}

	for _, tc := range testCases {
		actualErrs := excludeContextCancelledErrors(tc.errs)
		if diff := cmp.Diff(actualErrs, tc.expected, testhelper.EquateErrorMessage); diff != "" {
			t.Fatal(diff)
		}
	}
}

func TestMultiStageParams(t *testing.T) {
	testCases := []struct {
		id             string
		inputParams    stringSlice
		expectedParams map[string]string
		testConfig     []api.TestStepConfiguration
		expectedErrs   []string
	}{
		{
			id:          "Add params",
			inputParams: stringSlice{[]string{"PARAM1=VAL1", "PARAM2=VAL2"}},
			testConfig: []api.TestStepConfiguration{
				{
					MultiStageTestConfigurationLiteral: &api.MultiStageTestConfigurationLiteral{
						Environment: map[string]string{
							"OTHERPARAM": "OTHERVAL",
						},
					},
				},
			},
			expectedParams: map[string]string{
				"PARAM1":     "VAL1",
				"PARAM2":     "VAL2",
				"OTHERPARAM": "OTHERVAL",
			},
		},
		{
			id:          "Override existing param",
			inputParams: stringSlice{[]string{"PARAM1=NEWVAL", "PARAM2=VAL2"}},
			testConfig: []api.TestStepConfiguration{
				{
					MultiStageTestConfigurationLiteral: &api.MultiStageTestConfigurationLiteral{
						Environment: map[string]string{
							"PARAM1": "VAL1",
						},
					},
				},
			},
			expectedParams: map[string]string{
				"PARAM1": "NEWVAL",
				"PARAM2": "VAL2",
			},
		},
		{
			id:             "invalid params",
			inputParams:    stringSlice{[]string{"PARAM1", "PARAM2"}},
			expectedParams: map[string]string{},
			expectedErrs: []string{
				"could not parse multi-stage-param: PARAM1 is not in the format key=value",
				"could not parse multi-stage-param: PARAM2 is not in the format key=value",
			},
		},
		{
			id:          "quoted param with spaces",
			inputParams: stringSlice{[]string{`ARGS="--test 1 --value text"`}},
			testConfig: []api.TestStepConfiguration{
				{
					MultiStageTestConfigurationLiteral: &api.MultiStageTestConfigurationLiteral{
						Environment: map[string]string{
							"OTHERPARAM": "OTHERVAL",
						},
					},
				},
			},
			expectedParams: map[string]string{
				"ARGS":       "--test 1 --value text",
				"OTHERPARAM": "OTHERVAL",
			},
		},
	}

	t.Parallel()

	for _, tc := range testCases {
		t.Run(tc.id, func(t *testing.T) {
			t.Parallel()
			configSpec := api.ReleaseBuildConfiguration{
				Tests: tc.testConfig,
			}

			o := &options{
				multiStageParamOverrides: tc.inputParams,
				configSpec:               &configSpec,
			}

			errs := overrideMultiStageParams(o)
			actualParams := make(map[string]string)

			for _, test := range o.configSpec.Tests {
				if test.MultiStageTestConfigurationLiteral != nil {
					maps.Copy(actualParams, test.MultiStageTestConfigurationLiteral.Environment)
				}

				if test.MultiStageTestConfiguration != nil {
					maps.Copy(actualParams, test.MultiStageTestConfiguration.Environment)
				}
			}

			if errs == nil {
				if diff := cmp.Diff(tc.expectedParams, actualParams); diff != "" {
					t.Errorf("actual does not match expected, diff: %s", diff)
				}
			}

			var expectedErr error
			if len(tc.expectedErrs) > 0 {
				var errorsList []error
				for _, err := range tc.expectedErrs {
					errorsList = append(errorsList, errors.New(err))
				}
				expectedErr = utilerrors.NewAggregate(errorsList)
			}
			if diff := cmp.Diff(errs, expectedErr, testhelper.EquateErrorMessage); diff != "" {
				t.Fatal(diff)
			}
		})
	}
}

func TestApplyEnvOverrides(t *testing.T) {
	testCases := []struct {
		id             string
		envVars        map[string]string
		expectedParams map[string]string
		testConfig     []api.TestStepConfiguration
		expectedErrs   []string
	}{
		{
			id: "Apply overrides",
			envVars: map[string]string{
				"MULTISTAGE_PARAM_OVERRIDE_PARAM1": "VAL1",
				"MULTISTAGE_PARAM_OVERRIDE_PARAM2": "VAL2",
				"XXX_OVERRIDE_PARAM2":              "VAL3",
			},
			expectedParams: map[string]string{
				"MULTISTAGE_PARAM_OVERRIDE_PARAM1": "VAL1",
				"MULTISTAGE_PARAM_OVERRIDE_PARAM2": "VAL2",
			},
			testConfig: []api.TestStepConfiguration{
				{
					MultiStageTestConfigurationLiteral: &api.MultiStageTestConfigurationLiteral{
						Environment: map[string]string{
							"MULTISTAGE_PARAM_OVERRIDE_PARAM1": "VAL1",
							"MULTISTAGE_PARAM_OVERRIDE_PARAM2": "VAL2",
						},
					},
				},
			},
		},
		{
			id: "No OVERRIDE_ prefix",
			envVars: map[string]string{
				"PARAM1": "VAL1",
			},
			expectedParams: map[string]string{},
			testConfig: []api.TestStepConfiguration{
				{
					MultiStageTestConfigurationLiteral: &api.MultiStageTestConfigurationLiteral{
						Environment: map[string]string{},
					},
				},
			},
		},
		{
			id: "test environment variable contains an equal sign",
			envVars: map[string]string{
				"MULTISTAGE_PARAM_OVERRIDE_PARAM1": "VAL2",
				"MULTISTAGE_PARAM_OVERRIDE_PARAM2": "VAL=2",
				"MULTISTAGE_PARAM_OVERRIDE_PARAM3": "VAL2",
			},
			expectedParams: map[string]string{
				"MULTISTAGE_PARAM_OVERRIDE_PARAM1": "VAL2",
				"MULTISTAGE_PARAM_OVERRIDE_PARAM2": "VAL=2",
				"MULTISTAGE_PARAM_OVERRIDE_PARAM3": "VAL2",
			},
			testConfig: []api.TestStepConfiguration{
				{
					MultiStageTestConfigurationLiteral: &api.MultiStageTestConfigurationLiteral{
						Environment: map[string]string{
							"MULTISTAGE_PARAM_OVERRIDE_PARAM1": "VAL2",
							"MULTISTAGE_PARAM_OVERRIDE_PARAM2": "VAL=2",
							"MULTISTAGE_PARAM_OVERRIDE_PARAM3": "VAL2",
						},
					},
				},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.id, func(t *testing.T) {
			for k, v := range tc.envVars {
				t.Setenv(k, v)
			}

			configSpec := api.ReleaseBuildConfiguration{
				Tests: tc.testConfig,
			}

			o := &options{
				configSpec: &configSpec,
			}

			applyEnvOverrides(o)

			actualParams := make(map[string]string)

			for _, test := range o.configSpec.Tests {
				if test.MultiStageTestConfigurationLiteral != nil {
					maps.Copy(actualParams, test.MultiStageTestConfigurationLiteral.Environment)
				}
			}

			if diff := cmp.Diff(tc.expectedParams, actualParams); diff != "" {
				t.Errorf("actual does not match expected, diff: %s", diff)
			}
		})
	}
}

func TestDependencyOverrides(t *testing.T) {
	testCases := []struct {
		id           string
		inputParams  stringSlice
		expectedDeps map[string]string
		testConfig   []api.TestStepConfiguration
		expectedErrs []string
	}{
		{
			id:          "Override dependency",
			inputParams: stringSlice{[]string{"OO_INDEX=registry.mystuff.com:5000/pushed/myimage"}},
			testConfig: []api.TestStepConfiguration{
				{
					MultiStageTestConfigurationLiteral: &api.MultiStageTestConfigurationLiteral{
						Test: []api.LiteralTestStep{
							{
								As: "step1",
								Dependencies: []api.StepDependency{
									{
										Name: "ci-index",
										Env:  "OO_INDEX",
									},
									{
										Name: "cool-image",
										Env:  "OTHER_THING",
									},
								},
							},
						},
					},
				},
			},
			expectedDeps: map[string]string{
				"OO_INDEX":    "registry.mystuff.com:5000/pushed/myimage",
				"OTHER_THING": "cool-image",
			},
		},
		{
			id:          "No matching dependency for override, dependencies untouched",
			inputParams: stringSlice{[]string{"NOT_FOUND=NOT_UPDATES"}},
			testConfig: []api.TestStepConfiguration{
				{
					MultiStageTestConfigurationLiteral: &api.MultiStageTestConfigurationLiteral{
						Test: []api.LiteralTestStep{
							{
								As: "step1",
								Dependencies: []api.StepDependency{
									{
										Name: "ci-index",
										Env:  "OO_INDEX",
									},
									{
										Name: "cool-image",
										Env:  "OTHER_THING",
									},
								},
							},
						},
					},
				},
			},
			expectedDeps: map[string]string{
				"OO_INDEX":    "ci-index",
				"OTHER_THING": "cool-image",
			},
		},
		{
			id:          "invalid params",
			inputParams: stringSlice{[]string{"NOT_GOOD", "ALSO_NOT_GOOD"}},
			expectedErrs: []string{
				"could not parse dependency-override-param: NOT_GOOD is not in the format key=value",
				"could not parse dependency-override-param: ALSO_NOT_GOOD is not in the format key=value",
			},
		},
		{
			id: "Override dependency using test-level dependency override",
			testConfig: []api.TestStepConfiguration{
				{
					MultiStageTestConfigurationLiteral: &api.MultiStageTestConfigurationLiteral{
						DependencyOverrides: map[string]string{
							"OO_INDEX": "registry.mystuff.com:5000/pushed/myimage",
						},
						Test: []api.LiteralTestStep{
							{
								As: "step1",
								Dependencies: []api.StepDependency{
									{
										Name: "ci-index",
										Env:  "OO_INDEX",
									},
									{
										Name: "cool-image",
										Env:  "OTHER_THING",
									},
								},
							},
						},
					},
				},
			},
			expectedDeps: map[string]string{
				"OO_INDEX":    "registry.mystuff.com:5000/pushed/myimage",
				"OTHER_THING": "cool-image",
			},
		},
		{
			id:          "Input param dependency takes precedence",
			inputParams: stringSlice{[]string{"OO_INDEX=registry.mystuff.com:5000/pushed/myimage"}},
			testConfig: []api.TestStepConfiguration{
				{
					MultiStageTestConfigurationLiteral: &api.MultiStageTestConfigurationLiteral{
						DependencyOverrides: map[string]string{
							"OO_INDEX": "registry.mystuff.com:5000/pushed/myimage2",
						},
						Test: []api.LiteralTestStep{
							{
								As: "step1",
								Dependencies: []api.StepDependency{
									{
										Name: "ci-index",
										Env:  "OO_INDEX",
									},
									{
										Name: "cool-image",
										Env:  "OTHER_THING",
									},
								},
							},
						},
					},
				},
			},
			expectedDeps: map[string]string{
				"OO_INDEX":    "registry.mystuff.com:5000/pushed/myimage",
				"OTHER_THING": "cool-image",
			},
		},
	}

	t.Parallel()

	for i := range testCases {
		tc := testCases[i]
		t.Run(tc.id, func(t *testing.T) {
			t.Parallel()

			configSpec := api.ReleaseBuildConfiguration{
				Tests: tc.testConfig,
			}

			o := &options{
				dependencyOverrides: tc.inputParams,
				configSpec:          &configSpec,
			}

			errs := overrideTestStepDependencyParams(o)
			actualDeps := make(map[string]string)

			for _, test := range o.configSpec.Tests {
				if test.MultiStageTestConfigurationLiteral != nil {
					for _, step := range test.MultiStageTestConfigurationLiteral.Test {
						for _, dependency := range step.Dependencies {
							if dependency.PullSpec != "" {
								actualDeps[dependency.Env] = dependency.PullSpec
							} else {
								actualDeps[dependency.Env] = dependency.Name
							}
						}
					}
				}
			}

			if errs == nil {
				if diff := cmp.Diff(tc.expectedDeps, actualDeps); diff != "" {
					t.Errorf("actual does not match expected, diff: %s", diff)
				}
			}

			var expectedErr error
			if len(tc.expectedErrs) > 0 {
				var errorsList []error
				for _, err := range tc.expectedErrs {
					errorsList = append(errorsList, errors.New(err))
				}
				expectedErr = utilerrors.NewAggregate(errorsList)
			}
			if diff := cmp.Diff(errs, expectedErr, testhelper.EquateErrorMessage); diff != "" {
				t.Fatal(diff)
			}
		})
	}
}

func TestGenerateAuthorAccessRoleBinding(t *testing.T) {
	testCases := []struct {
		id       string
		authors  []string
		expected *rbacapi.RoleBinding
	}{
		{
			id:      "basic case",
			authors: []string{"a", "e"},
			expected: &rbacapi.RoleBinding{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "ci-op-author-access",
					Namespace: "ci-op-xxxx",
				},
				Subjects: []rbacapi.Subject{{Kind: "Group", Name: "a-group"}, {Kind: "Group", Name: "e-group"}},
				RoleRef: rbacapi.RoleRef{
					Kind: "ClusterRole",
					Name: "admin",
				},
			},
		},
		{
			id:      "no duplicated authors",
			authors: []string{"a", "a"},
			expected: &rbacapi.RoleBinding{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "ci-op-author-access",
					Namespace: "ci-op-xxxx",
				},
				Subjects: []rbacapi.Subject{{Kind: "Group", Name: "a-group"}},
				RoleRef: rbacapi.RoleRef{
					Kind: "ClusterRole",
					Name: "admin",
				},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.id, func(t *testing.T) {
			actual := generateAuthorAccessRoleBinding("ci-op-xxxx", tc.authors)
			if diff := cmp.Diff(tc.expected, actual, testhelper.RuntimeObjectIgnoreRvTypeMeta); diff != "" {
				t.Fatal(diff)
			}
		})
	}
}

func TestHandleTargetAdditionalSuffix(t *testing.T) {
	testCases := []struct {
		name                   string
		targetAdditionalSuffix string
		targets                stringSlice
		expectedTargets        stringSlice
		tests                  []api.TestStepConfiguration
		expectedTests          []api.TestStepConfiguration
		jobSpec                api.JobSpec
		expectedJobSpec        api.JobSpec
	}{
		{
			name:            "no target-additional-suffix set",
			targets:         stringSlice{[]string{"e2e"}},
			expectedTargets: stringSlice{[]string{"e2e"}},
			tests:           []api.TestStepConfiguration{{As: "e2e"}},
			expectedTests:   []api.TestStepConfiguration{{As: "e2e"}},
			jobSpec:         api.JobSpec{Target: "e2e"},
			expectedJobSpec: api.JobSpec{Target: "e2e"},
		},
		{
			name:                   "basic target-additional-suffix set",
			targetAdditionalSuffix: "1",
			targets:                stringSlice{[]string{"e2e"}},
			expectedTargets:        stringSlice{[]string{"e2e-1"}},
			tests:                  []api.TestStepConfiguration{{As: "e2e"}},
			expectedTests:          []api.TestStepConfiguration{{As: "e2e-1"}},
			jobSpec:                api.JobSpec{Target: "e2e"},
			expectedJobSpec:        api.JobSpec{Target: "e2e-1", TargetAdditionalSuffix: "1"},
		},
		{
			name:                   "target-additional-suffix set with multiple targets",
			targetAdditionalSuffix: "1",
			targets:                stringSlice{[]string{"e2e", "unit"}},
			expectedTargets:        stringSlice{[]string{"e2e-1", "unit-1"}},
			tests:                  []api.TestStepConfiguration{{As: "e2e"}, {As: "unit"}},
			expectedTests:          []api.TestStepConfiguration{{As: "e2e-1"}, {As: "unit-1"}},
			jobSpec:                api.JobSpec{Target: "e2e"},
			expectedJobSpec:        api.JobSpec{Target: "e2e-1", TargetAdditionalSuffix: "1"},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			o := &options{
				targetAdditionalSuffix: tc.targetAdditionalSuffix,
				configSpec: &api.ReleaseBuildConfiguration{
					Tests: tc.tests,
				},
				jobSpec: &tc.jobSpec,
				targets: tc.targets,
			}

			handleTargetAdditionalSuffix(o)

			if diff := cmp.Diff(tc.expectedTargets.values, o.targets.values); diff != "" {
				t.Fatalf("expectedTargets differ from actual, diff: %s", diff)
			}
			if diff := cmp.Diff(tc.expectedTests, o.configSpec.Tests); diff != "" {
				t.Fatalf("expectedTests differ from actual, diff: %s", diff)
			}
			if diff := cmp.Diff(tc.expectedJobSpec.Target, o.jobSpec.Target); diff != "" {
				t.Fatalf("expectedJobSpec Target differs from actual, diff: %s", diff)
			}
		})
	}
}

func TestGetClusterProfileNamesFromTargets(t *testing.T) {
	profile1 := &api.ClusterProfileLiteral{Name: "profile1"}
	profile2 := &api.ClusterProfileLiteral{Name: "profile2"}

	testCases := []struct {
		name                 string
		options              *options
		expectedProfileNames []string
	}{
		{
			name: "single target, single profile",
			options: &options{
				targets: stringSlice{values: []string{"target-test-1"}},
				configSpec: &api.ReleaseBuildConfiguration{
					Tests: []api.TestStepConfiguration{
						{
							As: "target-test-1",
							MultiStageTestConfigurationLiteral: &api.MultiStageTestConfigurationLiteral{
								ClusterProfileLiteral: profile1,
							},
						},
					},
				},
			},
			expectedProfileNames: []string{"profile1"},
		},
		{
			name: "multiple targets, multiple profiles",
			options: &options{
				targets: stringSlice{values: []string{"target-test-1", "target-test-2"}},
				configSpec: &api.ReleaseBuildConfiguration{
					Tests: []api.TestStepConfiguration{
						{
							As: "target-test-1",
							MultiStageTestConfigurationLiteral: &api.MultiStageTestConfigurationLiteral{
								ClusterProfileLiteral: profile1,
							},
						},
						{
							As: "target-test-2",
							MultiStageTestConfigurationLiteral: &api.MultiStageTestConfigurationLiteral{
								ClusterProfileLiteral: profile2,
							},
						},
					},
				},
			},
			expectedProfileNames: []string{"profile1", "profile2"},
		},
		{
			name: "target without cluster profile",
			options: &options{
				targets: stringSlice{values: []string{"target-test-1"}},
				configSpec: &api.ReleaseBuildConfiguration{
					Tests: []api.TestStepConfiguration{
						{
							As: "target-test-1",
						},
						{
							As:                                 "target-test-2",
							MultiStageTestConfigurationLiteral: &api.MultiStageTestConfigurationLiteral{},
						},
					},
				},
			},
			expectedProfileNames: nil,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			tc.options.getClusterProfileNamesFromTargets()
			reflect.DeepEqual(tc.expectedProfileNames, tc.options.clusterProfiles)
		})
	}
}

func TestAdjustLeaseAcquireTimeout(t *testing.T) {
	dur := func(d time.Duration) *prowapi.Duration {
		return &prowapi.Duration{Duration: d}
	}
	testCases := []struct {
		name            string
		initialTimeout  time.Duration
		tests           []api.TestStepConfiguration
		targets         []string
		expectedTimeout time.Duration
	}{
		{
			name:           "no matching test leaves timeout unchanged",
			initialTimeout: 2 * time.Hour,
			tests: []api.TestStepConfiguration{
				{As: "other", Timeout: dur(10 * time.Hour)},
			},
			targets:         []string{"e2e-parallel"},
			expectedTimeout: 2 * time.Hour,
		},
		{
			name:           "matching test with larger timeout adjusts lease timeout",
			initialTimeout: 2 * time.Hour,
			tests: []api.TestStepConfiguration{
				{As: "e2e-parallel", Timeout: dur(10 * time.Hour)},
			},
			targets:         []string{"e2e-parallel"},
			expectedTimeout: 10 * time.Hour,
		},
		{
			name:           "matching test with smaller timeout does not reduce lease timeout",
			initialTimeout: 2 * time.Hour,
			tests: []api.TestStepConfiguration{
				{As: "e2e-parallel", Timeout: dur(1 * time.Hour)},
			},
			targets:         []string{"e2e-parallel"},
			expectedTimeout: 2 * time.Hour,
		},
		{
			name:           "matching test with no timeout leaves lease timeout unchanged",
			initialTimeout: 2 * time.Hour,
			tests: []api.TestStepConfiguration{
				{As: "e2e-parallel"},
			},
			targets:         []string{"e2e-parallel"},
			expectedTimeout: 2 * time.Hour,
		},
		{
			name:           "no explicit targets with long test timeout adjusts lease timeout",
			initialTimeout: 2 * time.Hour,
			tests: []api.TestStepConfiguration{
				{As: "e2e-parallel", Timeout: dur(10 * time.Hour)},
			},
			targets:         nil,
			expectedTimeout: 10 * time.Hour,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			o := &options{
				leaseAcquireTimeout: tc.initialTimeout,
				configSpec: &api.ReleaseBuildConfiguration{
					Tests: tc.tests,
				},
			}
			o.targets.values = tc.targets
			o.adjustLeaseAcquireTimeout()
			if o.leaseAcquireTimeout != tc.expectedTimeout {
				t.Errorf("expected lease acquire timeout %s, got %s", tc.expectedTimeout, o.leaseAcquireTimeout)
			}
		})
	}
}

func TestValidateConfigRefs(t *testing.T) {
	jobSpec := &api.JobSpec{JobSpec: downwardapi.JobSpec{
		Refs: &prowapi.Refs{Org: "org", Repo: "component", BaseRef: "main"},
		ExtraRefs: []prowapi.Refs{
			{Org: "org", Repo: "source", BaseRef: "main"},
		},
	}}
	for _, tc := range []struct {
		name        string
		config      *api.ReleaseBuildConfiguration
		expectedErr string
	}{
		{
			name:   "no ref-qualified builds",
			config: &api.ReleaseBuildConfiguration{},
		},
		{
			name: "every ref-qualified build has a checkout",
			config: &api.ReleaseBuildConfiguration{
				Images: api.ImageConfiguration{Items: []api.ProjectDirectoryImageBuildStepConfiguration{
					{To: "app-source", Ref: "org.source"},
				}},
				InputConfiguration: api.InputConfiguration{BuildRootImages: map[string]api.BuildRootImageConfiguration{
					"org.source": {FromRepository: true},
				}},
				BinaryBuildCommandsList: []api.RefCommands{{Ref: "org.source", Commands: "make build"}},
			},
		},
		{
			name: "a build from a repository that is not checked out is rejected",
			config: &api.ReleaseBuildConfiguration{
				Images: api.ImageConfiguration{Items: []api.ProjectDirectoryImageBuildStepConfiguration{
					{To: "app-other", Ref: "org.other"},
				}},
			},
			expectedErr: `images[0] "app-other" is built from ref "org.other", which is not checked out in this job`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateConfigRefs(tc.config, jobSpec)
			if tc.expectedErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.expectedErr) {
				t.Fatalf("expected error containing %q, got %v", tc.expectedErr, err)
			}
		})
	}
}
