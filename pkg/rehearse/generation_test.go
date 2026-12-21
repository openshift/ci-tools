package rehearse

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/google/go-cmp/cmp"

	"k8s.io/apimachinery/pkg/util/sets"
	prowapi "sigs.k8s.io/prow/pkg/apis/prowjobs/v1"
	prowconfig "sigs.k8s.io/prow/pkg/config"

	"github.com/openshift/ci-tools/pkg/api"
	"github.com/openshift/ci-tools/pkg/config"
)

type generationCase struct {
	name             string
	testOptions      string
	publishedCluster string
	noRegistry       bool
	omitPolicy       bool
	wantPresubmit    string
	wantPeriodic     string
	wantError        string
}

func TestReleaseConfigLoaderLoad(t *testing.T) {
	cases := []generationCase{
		{
			name:             "preserve valid published assignments while resolving a workflow with registry comparison disabled",
			publishedCluster: "build01",
			noRegistry:       true,
			wantPresubmit:    "build01",
			wantPeriodic:     "build01",
		},
		{
			name:          "assign new jobs by their branch and type filenames",
			wantPresubmit: "build02",
			wantPeriodic:  "build03",
		},
		{
			name:             "candidate pin overrides published assignments",
			testOptions:      "  cluster: build03",
			publishedCluster: "build01",
			wantPresubmit:    "build03",
			wantPeriodic:     "build01",
		},
		{
			name:             "new capabilities override the published cluster",
			testOptions:      "  capabilities: [gpu]",
			publishedCluster: "build01",
			wantPresubmit:    "build03",
			wantPeriodic:     "build01",
		},
		{
			name:             "blocked published assignments are replaced",
			publishedCluster: "build04",
			wantPresubmit:    "build02",
			wantPeriodic:     "build03",
		},
		{
			name:             "a missing policy is allowed for assigned jobs",
			publishedCluster: "build01",
			omitPolicy:       true,
			wantPresubmit:    "build01",
			wantPeriodic:     "build01",
		},
		{
			name:       "a selected unassigned job needs a policy",
			omitPolicy: true,
			wantError:  "no build cluster assigned to pull-ci-org-repo-main-unit, check core-services/sanitize-prow-jobs",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, tc.run)
	}
}

func (tc generationCase) run(t *testing.T) {
	checkout := t.TempDir()
	writeGenerationFile(t, checkout, config.ConfigInRepoPath, `
plank:
  default_decoration_config_entries:
  - config:
      utility_images:
        clonerefs: clonerefs
        initupload: initupload
        entrypoint: entrypoint
        sidecar: sidecar
      gcs_configuration:
        bucket: test
        path_strategy: single
        default_org: org
        default_repo: repo
      gcs_credentials_secret: test
`)
	writeGenerationFile(t, checkout, config.JobConfigInRepoPath+"/jobs.yaml", "{}")
	writeGenerationFile(t, checkout, managedReposPath, "repos: {org/repo: {branches: [main]}}")
	writeGenerationFile(t, checkout, config.RegistryPath+"/cluster-profiles/cluster-profiles-config.yaml", "{}")
	writeGenerationFile(t, checkout, config.RegistryPath+"/smoke/smoke-workflow.yaml", "workflow: {as: smoke, steps: {}}")
	writeGenerationFile(t, checkout, config.CiopConfigInRepoPath+"/org/repo/org-repo-main.yaml", `
build_root:
  image_stream_tag:
    name: release
    namespace: openshift
    tag: golang
resources:
  '*':
    requests:
      cpu: 10m
tests:
- as: unit
  commands: make test
  container:
    from: src
`+tc.testOptions+`
- as: nightly
  cron: "0 0 * * *"
  steps:
    workflow: smoke
zz_generated_metadata:
  org: org
  repo: repo
  branch: main
`)
	if !tc.omitPolicy {
		writeGenerationFile(t, checkout, "core-services/sanitize-prow-jobs/_config.yaml", `
default: build01
buildFarm:
  aws:
    build02:
      filenames: [org-repo-main-presubmits.yaml]
    build03:
      filenames: [org-repo-main-periodics.yaml]
`)
		writeGenerationFile(t, checkout, "core-services/sanitize-prow-jobs/_clusters.yaml", `
aws:
- name: build01
- name: build02
- name: build03
  capabilities: [gpu]
- name: build04
  blocked: true
`)
	}
	loader := releaseConfigLoader{
		rehearsal:      RehearsalConfig{NoRegistry: tc.noRegistry, PublishedJobsPath: "published"},
		changedConfigs: sets.New("org-repo-main.yaml"),
		regenerated:    sets.New[api.Metadata](),
	}
	if tc.publishedCluster != "" {
		loader.indexPublishedClusters(&prowconfig.JobConfig{
			PresubmitsStatic: map[string][]prowconfig.Presubmit{
				"org/repo": {{
					JobBase:  prowconfig.JobBase{Name: "pull-ci-org-repo-main-unit", Cluster: tc.publishedCluster},
					Brancher: prowconfig.Brancher{Branches: []string{"^main$", "^main-"}},
				}},
			},
			Periodics: []prowconfig.Periodic{{
				JobBase: prowconfig.JobBase{
					Name:          "periodic-ci-org-repo-main-nightly",
					Cluster:       tc.publishedCluster,
					UtilityConfig: prowconfig.UtilityConfig{ExtraRefs: []prowapi.Refs{{Org: "org", Repo: "repo", BaseRef: "main"}}},
				},
			}},
		})
	}
	release, err := loader.load(checkout)
	if err != nil {
		t.Fatal(err)
	}
	presubmits := release.Prow.PresubmitsStatic
	periodics := config.Periodics{}
	for _, job := range release.Prow.Periodics {
		periodics.Add(job, config.ChangedPeriodic)
	}
	err = loader.validateClusters(presubmits, periodics)
	if tc.wantError != "" {
		if err == nil || err.Error() != tc.wantError {
			t.Fatalf("expected error %q, got %v", tc.wantError, err)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, job := range presubmits["org/repo"] {
		got[job.Name] = job.Cluster
	}
	for _, job := range periodics {
		got[job.Name] = job.Cluster
	}
	want := map[string]string{
		"pull-ci-org-repo-main-unit":        tc.wantPresubmit,
		"periodic-ci-org-repo-main-nightly": tc.wantPeriodic,
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("unexpected assignments (-want +got):\n%s", diff)
	}
}

func writeGenerationFile(t *testing.T, root, path, content string) {
	t.Helper()
	path = filepath.Join(root, path)
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}
