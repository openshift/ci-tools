package rehearse

import (
	"sort"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/sirupsen/logrus"

	"k8s.io/apimachinery/pkg/util/sets"
	prowapi "sigs.k8s.io/prow/pkg/apis/prowjobs/v1"
	prowconfig "sigs.k8s.io/prow/pkg/config"

	"github.com/openshift/ci-tools/pkg/api"
	"github.com/openshift/ci-tools/pkg/config"
	"github.com/openshift/ci-tools/pkg/jobconfig"
)

type fallbackCase struct {
	name          string
	regenerated   sets.Set[api.Metadata]
	wantPublished []string
}

func TestAddFallbackJobs(t *testing.T) {
	cases := []fallbackCase{
		{
			name:          "Git shadows same-name published jobs from either revision",
			wantPublished: []string{"obsolete", "unit-1of3", "other-variant", "other-branch"},
		},
		{
			name:          "regeneration excludes stale tests and old shards only for the matching source",
			regenerated:   sets.New(api.Metadata{Org: "org", Repo: "repo", Branch: "main"}),
			wantPublished: []string{"other-variant", "other-branch"},
		},
		{
			name:          "regenerating one variant retains the branch default",
			regenerated:   sets.New(api.Metadata{Org: "org", Repo: "repo", Branch: "main", Variant: "other"}),
			wantPublished: []string{"obsolete", "unit-1of3", "other-branch"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, tc.run)
	}
}

func (tc fallbackCase) run(t *testing.T) {
	const repo = "org/repo"
	gitJob := prowconfig.JobBase{Name: "kept-in-git", Cluster: "git"}
	deletedJob := prowconfig.JobBase{Name: "deleted-from-git"}
	candidate := prowconfig.JobConfig{
		PresubmitsStatic: map[string][]prowconfig.Presubmit{repo: {{JobBase: gitJob}}},
		Periodics:        []prowconfig.Periodic{{JobBase: gitJob}},
	}
	base := prowconfig.JobConfig{
		PresubmitsStatic: map[string][]prowconfig.Presubmit{repo: {{JobBase: deletedJob}}},
		Periodics:        []prowconfig.Periodic{{JobBase: deletedJob}},
	}
	published := prowconfig.JobConfig{PresubmitsStatic: map[string][]prowconfig.Presubmit{}}
	for _, source := range []struct {
		name    string
		branch  string
		variant string
	}{
		{name: "kept-in-git", branch: "main"},
		{name: "deleted-from-git", branch: "main"},
		{name: "obsolete", branch: "main"},
		{name: "unit-1of3", branch: "main"},
		{name: "other-variant", branch: "main", variant: "other"},
		{name: "other-branch", branch: "main-next"},
	} {
		job := prowconfig.JobBase{
			Name:    source.name,
			Cluster: "efs",
			Labels:  map[string]string{jobconfig.ProwJobLabelVariant: source.variant},
		}
		published.PresubmitsStatic[repo] = append(published.PresubmitsStatic[repo], prowconfig.Presubmit{
			JobBase:  job,
			Brancher: prowconfig.Brancher{Branches: []string{jobconfig.ExactlyBranch(source.branch), jobconfig.FeatureBranch(source.branch)}},
		})
		job.ExtraRefs = []prowapi.Refs{{Org: "org", Repo: "repo", BaseRef: source.branch}}
		published.Periodics = append(published.Periodics, prowconfig.Periodic{JobBase: job})
	}
	addFallbackJobs(&candidate, &base, &published, tc.regenerated)
	want := []string{"kept-in-git git"}
	for _, name := range tc.wantPublished {
		want = append(want, name+" efs")
	}
	var presubmits, periodics []string
	for _, job := range candidate.PresubmitsStatic[repo] {
		presubmits = append(presubmits, job.Name+" "+job.Cluster)
	}
	for _, job := range candidate.Periodics {
		periodics = append(periodics, job.Name+" "+job.Cluster)
	}
	if diff := cmp.Diff(want, presubmits); diff != "" {
		t.Errorf("presubmits (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff(want, periodics); diff != "" {
		t.Errorf("periodics (-want +got):\n%s", diff)
	}
}

func TestDetermineSubsetToRehearse(t *testing.T) {
	allowUnexported := cmp.AllowUnexported(prowconfig.Brancher{}, prowconfig.RegexpChangeMatcher{}, prowconfig.Presubmit{})

	testCases := []struct {
		id                   string
		presubmitsToRehearse []*prowconfig.Presubmit
		rehearsalLimit       int
		expected             []*prowconfig.Presubmit
	}{
		{
			id: "under the limit - no changes expected",
			presubmitsToRehearse: []*prowconfig.Presubmit{
				{JobBase: prowconfig.JobBase{Name: "rehearsal-1", Labels: map[string]string{config.SourceTypeLabel: "changedPresubmit"}}},
				{JobBase: prowconfig.JobBase{Name: "rehearsal-2", Labels: map[string]string{config.SourceTypeLabel: "changedPresubmit"}}},
				{JobBase: prowconfig.JobBase{Name: "rehearsal-3", Labels: map[string]string{config.SourceTypeLabel: "changedPresubmit"}}},
			},
			rehearsalLimit: 5,
			expected: []*prowconfig.Presubmit{
				{JobBase: prowconfig.JobBase{Name: "rehearsal-1", Labels: map[string]string{config.SourceTypeLabel: "changedPresubmit"}}},
				{JobBase: prowconfig.JobBase{Name: "rehearsal-2", Labels: map[string]string{config.SourceTypeLabel: "changedPresubmit"}}},
				{JobBase: prowconfig.JobBase{Name: "rehearsal-3", Labels: map[string]string{config.SourceTypeLabel: "changedPresubmit"}}},
			},
		},
		{
			id: "equal with the limit - no changes expected",
			presubmitsToRehearse: []*prowconfig.Presubmit{
				{JobBase: prowconfig.JobBase{Name: "rehearsal-1", Labels: map[string]string{config.SourceTypeLabel: "changedPresubmit"}}},
				{JobBase: prowconfig.JobBase{Name: "rehearsal-2", Labels: map[string]string{config.SourceTypeLabel: "changedPresubmit"}}},
				{JobBase: prowconfig.JobBase{Name: "rehearsal-3", Labels: map[string]string{config.SourceTypeLabel: "changedPresubmit"}}},
			},
			rehearsalLimit: 3,
			expected: []*prowconfig.Presubmit{
				{JobBase: prowconfig.JobBase{Name: "rehearsal-1", Labels: map[string]string{config.SourceTypeLabel: "changedPresubmit"}}},
				{JobBase: prowconfig.JobBase{Name: "rehearsal-2", Labels: map[string]string{config.SourceTypeLabel: "changedPresubmit"}}},
				{JobBase: prowconfig.JobBase{Name: "rehearsal-3", Labels: map[string]string{config.SourceTypeLabel: "changedPresubmit"}}},
			},
		},
		{
			id: "over the limit (one source)- changes expected",
			presubmitsToRehearse: []*prowconfig.Presubmit{
				{JobBase: prowconfig.JobBase{Name: "rehearsal-1", Labels: map[string]string{config.SourceTypeLabel: "changedPresubmit"}}},
				{JobBase: prowconfig.JobBase{Name: "rehearsal-2", Labels: map[string]string{config.SourceTypeLabel: "changedPresubmit"}}},
				{JobBase: prowconfig.JobBase{Name: "rehearsal-3", Labels: map[string]string{config.SourceTypeLabel: "changedPresubmit"}}},
				{JobBase: prowconfig.JobBase{Name: "rehearsal-4", Labels: map[string]string{config.SourceTypeLabel: "changedPresubmit"}}},
				{JobBase: prowconfig.JobBase{Name: "rehearsal-5", Labels: map[string]string{config.SourceTypeLabel: "changedPresubmit"}}},
				{JobBase: prowconfig.JobBase{Name: "rehearsal-6", Labels: map[string]string{config.SourceTypeLabel: "changedPresubmit"}}},
				{JobBase: prowconfig.JobBase{Name: "rehearsal-7", Labels: map[string]string{config.SourceTypeLabel: "changedPresubmit"}}},
				{JobBase: prowconfig.JobBase{Name: "rehearsal-8", Labels: map[string]string{config.SourceTypeLabel: "changedPresubmit"}}},
				{JobBase: prowconfig.JobBase{Name: "rehearsal-9", Labels: map[string]string{config.SourceTypeLabel: "changedPresubmit"}}},
				{JobBase: prowconfig.JobBase{Name: "rehearsal-10", Labels: map[string]string{config.SourceTypeLabel: "changedPresubmit"}}},
			},
			rehearsalLimit: 5,
			expected: []*prowconfig.Presubmit{
				{JobBase: prowconfig.JobBase{Name: "rehearsal-1", Labels: map[string]string{config.SourceTypeLabel: "changedPresubmit"}}},
				{JobBase: prowconfig.JobBase{Name: "rehearsal-2", Labels: map[string]string{config.SourceTypeLabel: "changedPresubmit"}}},
				{JobBase: prowconfig.JobBase{Name: "rehearsal-3", Labels: map[string]string{config.SourceTypeLabel: "changedPresubmit"}}},
				{JobBase: prowconfig.JobBase{Name: "rehearsal-4", Labels: map[string]string{config.SourceTypeLabel: "changedPresubmit"}}},
				{JobBase: prowconfig.JobBase{Name: "rehearsal-5", Labels: map[string]string{config.SourceTypeLabel: "changedPresubmit"}}},
			},
		},
		{
			id: "over the limit (multiple sources)- changes expected",
			presubmitsToRehearse: []*prowconfig.Presubmit{
				{JobBase: prowconfig.JobBase{Name: "rehearsal-1", Labels: map[string]string{config.SourceTypeLabel: "changedPresubmit"}}},
				{JobBase: prowconfig.JobBase{Name: "rehearsal-2", Labels: map[string]string{config.SourceTypeLabel: "changedPresubmit"}}},
				{JobBase: prowconfig.JobBase{Name: "rehearsal-3", Labels: map[string]string{config.SourceTypeLabel: "changedPeriodic"}}},
				{JobBase: prowconfig.JobBase{Name: "rehearsal-4", Labels: map[string]string{config.SourceTypeLabel: "changedPeriodic"}}},
				{JobBase: prowconfig.JobBase{Name: "rehearsal-5", Labels: map[string]string{config.SourceTypeLabel: "changedTemplate"}}},
				{JobBase: prowconfig.JobBase{Name: "rehearsal-6", Labels: map[string]string{config.SourceTypeLabel: "changedTemplate"}}},
				{JobBase: prowconfig.JobBase{Name: "rehearsal-7", Labels: map[string]string{config.SourceTypeLabel: "changedTemplate"}}},
				{JobBase: prowconfig.JobBase{Name: "rehearsal-8", Labels: map[string]string{config.SourceTypeLabel: "changedTemplate"}}},
				{JobBase: prowconfig.JobBase{Name: "rehearsal-9", Labels: map[string]string{config.SourceTypeLabel: "changedRegistryContent"}}},
				{JobBase: prowconfig.JobBase{Name: "rehearsal-10", Labels: map[string]string{config.SourceTypeLabel: "changedRegistryContent"}}},
			},
			rehearsalLimit: 5,
			expected: []*prowconfig.Presubmit{
				{JobBase: prowconfig.JobBase{Name: "rehearsal-1", Labels: map[string]string{config.SourceTypeLabel: "changedPresubmit"}}},
				{JobBase: prowconfig.JobBase{Name: "rehearsal-10", Labels: map[string]string{config.SourceTypeLabel: "changedRegistryContent"}}},
				{JobBase: prowconfig.JobBase{Name: "rehearsal-3", Labels: map[string]string{config.SourceTypeLabel: "changedPeriodic"}}},
				{JobBase: prowconfig.JobBase{Name: "rehearsal-5", Labels: map[string]string{config.SourceTypeLabel: "changedTemplate"}}},
				{JobBase: prowconfig.JobBase{Name: "rehearsal-9", Labels: map[string]string{config.SourceTypeLabel: "changedRegistryContent"}}},
			},
		},
		{
			id: "summary of the maximum allowed jobs per source is lower that the rehearse limit (rounding inherent in integer division)",
			presubmitsToRehearse: []*prowconfig.Presubmit{
				{JobBase: prowconfig.JobBase{Name: "rehearsal-1", Labels: map[string]string{config.SourceTypeLabel: "changedPresubmit"}}},
				{JobBase: prowconfig.JobBase{Name: "rehearsal-2", Labels: map[string]string{config.SourceTypeLabel: "changedPresubmit"}}},
				{JobBase: prowconfig.JobBase{Name: "rehearsal-3", Labels: map[string]string{config.SourceTypeLabel: "changedPresubmit"}}},
				{JobBase: prowconfig.JobBase{Name: "rehearsal-4", Labels: map[string]string{config.SourceTypeLabel: "changedPresubmit"}}},
				{JobBase: prowconfig.JobBase{Name: "rehearsal-5", Labels: map[string]string{config.SourceTypeLabel: "changedPeriodic"}}},
				{JobBase: prowconfig.JobBase{Name: "rehearsal-6", Labels: map[string]string{config.SourceTypeLabel: "changedPeriodic"}}},
				{JobBase: prowconfig.JobBase{Name: "rehearsal-7", Labels: map[string]string{config.SourceTypeLabel: "changedPeriodic"}}},
				{JobBase: prowconfig.JobBase{Name: "rehearsal-8", Labels: map[string]string{config.SourceTypeLabel: "changedPeriodic"}}},
				{JobBase: prowconfig.JobBase{Name: "rehearsal-9", Labels: map[string]string{config.SourceTypeLabel: "changedTemplate"}}},
				{JobBase: prowconfig.JobBase{Name: "rehearsal-10", Labels: map[string]string{config.SourceTypeLabel: "changedTemplate"}}},
				{JobBase: prowconfig.JobBase{Name: "rehearsal-11", Labels: map[string]string{config.SourceTypeLabel: "changedTemplate"}}},
				{JobBase: prowconfig.JobBase{Name: "rehearsal-12", Labels: map[string]string{config.SourceTypeLabel: "changedTemplate"}}},
			},
			rehearsalLimit: 10,
			expected: []*prowconfig.Presubmit{
				{JobBase: prowconfig.JobBase{Name: "rehearsal-1", Labels: map[string]string{config.SourceTypeLabel: "changedPresubmit"}}},
				{JobBase: prowconfig.JobBase{Name: "rehearsal-10", Labels: map[string]string{config.SourceTypeLabel: "changedTemplate"}}},
				{JobBase: prowconfig.JobBase{Name: "rehearsal-11", Labels: map[string]string{config.SourceTypeLabel: "changedTemplate"}}},
				{JobBase: prowconfig.JobBase{Name: "rehearsal-12", Labels: map[string]string{config.SourceTypeLabel: "changedTemplate"}}},
				{JobBase: prowconfig.JobBase{Name: "rehearsal-2", Labels: map[string]string{config.SourceTypeLabel: "changedPresubmit"}}},
				{JobBase: prowconfig.JobBase{Name: "rehearsal-3", Labels: map[string]string{config.SourceTypeLabel: "changedPresubmit"}}},
				{JobBase: prowconfig.JobBase{Name: "rehearsal-5", Labels: map[string]string{config.SourceTypeLabel: "changedPeriodic"}}},
				{JobBase: prowconfig.JobBase{Name: "rehearsal-6", Labels: map[string]string{config.SourceTypeLabel: "changedPeriodic"}}},
				{JobBase: prowconfig.JobBase{Name: "rehearsal-7", Labels: map[string]string{config.SourceTypeLabel: "changedPeriodic"}}},
				{JobBase: prowconfig.JobBase{Name: "rehearsal-9", Labels: map[string]string{config.SourceTypeLabel: "changedTemplate"}}},
			},
		},
		{
			id: "all sources are represented even when initial sets are skewed",
			presubmitsToRehearse: []*prowconfig.Presubmit{
				{JobBase: prowconfig.JobBase{Name: "rehearsal-1", Labels: map[string]string{config.SourceTypeLabel: "changedPresubmit"}}},
				{JobBase: prowconfig.JobBase{Name: "rehearsal-2", Labels: map[string]string{config.SourceTypeLabel: "changedPeriodic"}}},
				{JobBase: prowconfig.JobBase{Name: "rehearsal-3", Labels: map[string]string{config.SourceTypeLabel: "changedPeriodic"}}},
				{JobBase: prowconfig.JobBase{Name: "rehearsal-4", Labels: map[string]string{config.SourceTypeLabel: "changedPeriodic"}}},
			},
			rehearsalLimit: 2,
			expected: []*prowconfig.Presubmit{
				{JobBase: prowconfig.JobBase{Name: "rehearsal-1", Labels: map[string]string{config.SourceTypeLabel: "changedPresubmit"}}},
				{JobBase: prowconfig.JobBase{Name: "rehearsal-2", Labels: map[string]string{config.SourceTypeLabel: "changedPeriodic"}}},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.id, func(t *testing.T) {
			actual := determineSubsetToRehearse(tc.presubmitsToRehearse, tc.rehearsalLimit)
			sort.Slice(actual, func(a, b int) bool { return actual[a].Name < actual[b].Name })

			if diff := cmp.Diff(actual, tc.expected, allowUnexported); diff != "" {
				t.Errorf("Presubmit list differs from expected: %s", diff)
			}

		})
	}
}

func TestFilterJobsByRequested(t *testing.T) {
	testCases := []struct {
		name                   string
		requested              []string
		presubmits             config.Presubmits
		periodics              config.Periodics
		expectedPresubmits     config.Presubmits
		expectedPeriodics      config.Periodics
		expectedUnaffectedJobs []string
	}{
		{
			name:      "one job requested",
			requested: []string{"presubmit-test"},
			presubmits: config.Presubmits{
				"repo": {
					{JobBase: prowconfig.JobBase{Name: "presubmit-test", Labels: map[string]string{config.SourceTypeLabel: "changedPresubmit"}}},
					{JobBase: prowconfig.JobBase{Name: "some-other-test", Labels: map[string]string{config.SourceTypeLabel: "changedPresubmit"}}},
				},
			},
			periodics: config.Periodics{
				"some-periodic": {JobBase: prowconfig.JobBase{Name: "some-periodic", Labels: map[string]string{config.SourceTypeLabel: "changedPresubmit"}}},
			},
			expectedPresubmits: config.Presubmits{
				"repo": {
					{JobBase: prowconfig.JobBase{Name: "presubmit-test", Labels: map[string]string{config.SourceTypeLabel: "changedPresubmit"}}},
				},
			},
			expectedPeriodics: config.Periodics{},
		},
		{
			name:      "multiple jobs requested",
			requested: []string{"presubmit-test", "some-periodic"},
			presubmits: config.Presubmits{
				"repo": {
					{JobBase: prowconfig.JobBase{Name: "presubmit-test", Labels: map[string]string{config.SourceTypeLabel: "changedPresubmit"}}},
					{JobBase: prowconfig.JobBase{Name: "some-other-test", Labels: map[string]string{config.SourceTypeLabel: "changedPresubmit"}}},
				},
			},
			periodics: config.Periodics{
				"some-periodic": {JobBase: prowconfig.JobBase{Name: "some-periodic", Labels: map[string]string{config.SourceTypeLabel: "changedPresubmit"}}},
			},
			expectedPresubmits: config.Presubmits{
				"repo": {
					{JobBase: prowconfig.JobBase{Name: "presubmit-test", Labels: map[string]string{config.SourceTypeLabel: "changedPresubmit"}}},
				},
			},
			expectedPeriodics: config.Periodics{
				"some-periodic": {JobBase: prowconfig.JobBase{Name: "some-periodic", Labels: map[string]string{config.SourceTypeLabel: "changedPresubmit"}}},
			},
		},
		{
			name:      "one unaffected job requested",
			requested: []string{"non-existent-test"},
			presubmits: config.Presubmits{
				"repo": {
					{JobBase: prowconfig.JobBase{Name: "presubmit-test", Labels: map[string]string{config.SourceTypeLabel: "changedPresubmit"}}},
					{JobBase: prowconfig.JobBase{Name: "some-other-test", Labels: map[string]string{config.SourceTypeLabel: "changedPresubmit"}}},
				},
			},
			periodics: config.Periodics{
				"some-periodic": {JobBase: prowconfig.JobBase{Name: "some-periodic", Labels: map[string]string{config.SourceTypeLabel: "changedPresubmit"}}},
			},
			expectedPresubmits:     config.Presubmits{},
			expectedPeriodics:      config.Periodics{},
			expectedUnaffectedJobs: []string{"non-existent-test"},
		},
		{
			name:      "one job and one unaffected job requested",
			requested: []string{"presubmit-test", "non-existent-test"},
			presubmits: config.Presubmits{
				"repo": {
					{JobBase: prowconfig.JobBase{Name: "presubmit-test", Labels: map[string]string{config.SourceTypeLabel: "changedPresubmit"}}},
					{JobBase: prowconfig.JobBase{Name: "some-other-test", Labels: map[string]string{config.SourceTypeLabel: "changedPresubmit"}}},
				},
			},
			periodics: config.Periodics{
				"some-periodic": {JobBase: prowconfig.JobBase{Name: "some-periodic", Labels: map[string]string{config.SourceTypeLabel: "changedPresubmit"}}},
			},
			expectedPresubmits: config.Presubmits{
				"repo": {
					{JobBase: prowconfig.JobBase{Name: "presubmit-test", Labels: map[string]string{config.SourceTypeLabel: "changedPresubmit"}}},
				},
			},
			expectedPeriodics:      config.Periodics{},
			expectedUnaffectedJobs: []string{"non-existent-test"},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			filteredPresubmits, filteredPeriodics, unaffectedJobs := FilterJobsByRequested(tc.requested, tc.presubmits, tc.periodics, logrus.NewEntry(logrus.StandardLogger()))
			if diff := cmp.Diff(tc.expectedPresubmits, filteredPresubmits, ignoreUnexported); diff != "" {
				t.Fatalf("filteredPresubmits don't match expected, diff: %s", diff)
			}
			if diff := cmp.Diff(tc.expectedPeriodics, filteredPeriodics, ignoreUnexported); diff != "" {
				t.Fatalf("filteredPeriodics don't match expected, diff: %s", diff)
			}
			if diff := cmp.Diff(tc.expectedUnaffectedJobs, unaffectedJobs); diff != "" {
				t.Fatalf("unaffectedJobs don't match expected, diff: %s", diff)
			}
		})
	}
}
