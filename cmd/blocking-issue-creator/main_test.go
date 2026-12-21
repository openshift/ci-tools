package main

import (
	"errors"
	"flag"
	"sort"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/sirupsen/logrus"

	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/prow/pkg/github"
	"sigs.k8s.io/prow/pkg/github/fakegithub"

	cioperatorapi "github.com/openshift/ci-tools/pkg/api"
	"github.com/openshift/ci-tools/pkg/config"
)

// fakeGithubClient records the search organization and returns issues sorted by ID.
type fakeGithubClient struct {
	*fakegithub.FakeClient
	searchOrg string
	searchErr error
}

// FindIssuesWithOrg records org and returns the fake client's issues sorted by ID.
func (f *fakeGithubClient) FindIssuesWithOrg(org, query, sortVerb string, asc bool) ([]github.Issue, error) {
	f.searchOrg = org
	if f.searchErr != nil {
		return nil, f.searchErr
	}
	var issues []github.Issue
	for _, issue := range f.FakeClient.Issues {
		issues = append(issues, *issue)
	}
	sort.Slice(issues, func(i, j int) bool { return issues[i].ID < issues[j].ID })
	return issues, nil
}

// skipPause replaces the GitHub rate-limit delay in tests.
func skipPause(time.Duration) {}

// TestReconcileRepo covers exact repository exclusion and GitHub error propagation.
func TestReconcileRepo(t *testing.T) {
	searchErr := errors.New("issue search unavailable")
	exclusions := []string{"--exclude-repo=openshift/openshift-tests-private", "--exclude-repo=example/second-repo"}
	testCases := []struct {
		name         string
		org          string
		repo         string
		excludeFlags []string
		searchErr    error
		wantSearch   bool
		wantIssues   int
		wantErr      error
	}{
		{
			name:         "excluded repository never searches or creates issues",
			org:          "openshift",
			repo:         "openshift-tests-private",
			excludeFlags: exclusions,
			searchErr:    searchErr,
		},
		{
			name:         "control repository in the same organization publishes an issue",
			org:          "openshift",
			repo:         "control-repo",
			excludeFlags: exclusions,
			wantSearch:   true,
			wantIssues:   1,
		},
		{
			name:         "same repository name in a different organization publishes an issue",
			org:          "example",
			repo:         "openshift-tests-private",
			excludeFlags: exclusions,
			wantSearch:   true,
			wantIssues:   1,
		},
		{
			name:       "without the option publishing is unchanged",
			org:        "openshift",
			repo:       "openshift-tests-private",
			wantSearch: true,
			wantIssues: 1,
		},
		{
			name:         "unrelated search failure still propagates",
			org:          "openshift",
			repo:         "control-repo",
			excludeFlags: exclusions,
			searchErr:    searchErr,
			wantSearch:   true,
			wantErr:      searchErr,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			o := options{}
			flags := flag.NewFlagSet(t.Name(), flag.ContinueOnError)
			o.bind(flags)
			if err := flags.Parse(append([]string{"--current-release=5.2", "--future-release=5.3"}, tc.excludeFlags...)); err != nil {
				t.Fatal(err)
			}
			repo := &config.Info{Metadata: cioperatorapi.Metadata{Org: tc.org, Repo: tc.repo, Branch: "main"}}
			client := &fakeGithubClient{FakeClient: fakegithub.NewFakeClient(), searchErr: tc.searchErr}
			if err := o.reconcileRepo(client, "test-bot", repo, skipPause); !errors.Is(err, tc.wantErr) {
				t.Errorf("reconcileRepo returned %v, want %v", err, tc.wantErr)
			}
			if diff := cmp.Diff(tc.wantSearch, client.searchOrg != ""); diff != "" {
				t.Errorf("unexpected issue search (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantIssues, len(client.Issues)); diff != "" {
				t.Errorf("unexpected issue creation (-want +got):\n%s", diff)
			}
		})
	}
}

func TestManageIssues(t *testing.T) {
	testCases := []struct {
		id             string
		branches       sets.Set[string]
		issues         map[int]*github.Issue
		repoInfo       *config.Info
		expectedIssues []github.Issue
	}{
		{
			id:       "all up to date case",
			branches: sets.New[string]([]string{"release-4.9"}...),
			repoInfo: &config.Info{
				Metadata: cioperatorapi.Metadata{
					Org:    "testOrg",
					Repo:   "testRepo",
					Branch: "testBranch",
				},
			},
			issues: map[int]*github.Issue{
				1: {
					ID:     1,
					Title:  "Future Release Branches Frozen For Merging | branch:release-4.9",
					Body:   "The following branches are being fast-forwarded from the current development branch (testBranch) as placeholders for future releases. No merging is allowed into these release branches until they are unfrozen for production release.\n\n - `release-4.9`\n\nFor more information, see the [branching documentation](https://docs.ci.openshift.org/architecture/branching/).",
					Labels: []github.Label{{Name: "tide/merge-blocker"}},
				},
			},
			expectedIssues: []github.Issue{
				{
					ID:     1,
					Title:  "Future Release Branches Frozen For Merging | branch:release-4.9",
					Body:   "The following branches are being fast-forwarded from the current development branch (testBranch) as placeholders for future releases. No merging is allowed into these release branches until they are unfrozen for production release.\n\n - `release-4.9`\n\nFor more information, see the [branching documentation](https://docs.ci.openshift.org/architecture/branching/).",
					Labels: []github.Label{{Name: "tide/merge-blocker"}},
				},
			},
		},
		{
			id:       "create case in another organization",
			branches: sets.New[string]([]string{"release-4.9"}...),
			repoInfo: &config.Info{
				Metadata: cioperatorapi.Metadata{
					Org:    "openshift-eng",
					Repo:   "testRepo",
					Branch: "testBranch",
				},
			},
			issues: map[int]*github.Issue{},
			expectedIssues: []github.Issue{
				{
					ID:     1,
					Title:  "Future Release Branches Frozen For Merging | branch:release-4.9",
					Body:   "The following branches are being fast-forwarded from the current development branch (testBranch) as placeholders for future releases. No merging is allowed into these release branches until they are unfrozen for production release.\n\n - `release-4.9`\n\nFor more information, see the [branching documentation](https://docs.ci.openshift.org/architecture/branching/).",
					Labels: []github.Label{{Name: "tide/merge-blocker"}},
				},
			},
		},
		{
			id:       "update case",
			branches: sets.New[string]([]string{"release-4.9"}...),
			repoInfo: &config.Info{Metadata: cioperatorapi.Metadata{
				Org:    "testOrg",
				Repo:   "testRepo",
				Branch: "testBranch",
			},
			},
			issues: map[int]*github.Issue{
				1: {
					Number: 1,
					Title:  "Old Title",
					Body:   "Old Body",
					Labels: []github.Label{{Name: "tide/merge-blocker"}},
				},
			},
			expectedIssues: []github.Issue{
				{
					Number: 1,
					Title:  "Future Release Branches Frozen For Merging | branch:release-4.9",
					Body:   "The following branches are being fast-forwarded from the current development branch (testBranch) as placeholders for future releases. No merging is allowed into these release branches until they are unfrozen for production release.\n\n - `release-4.9`\n\nFor more information, see the [branching documentation](https://docs.ci.openshift.org/architecture/branching/).",
					Labels: []github.Label{{Name: "tide/merge-blocker"}},
				},
			},
		},
		{
			id:       "close multiple case",
			branches: sets.New[string]([]string{"release-4.9"}...),
			repoInfo: &config.Info{Metadata: cioperatorapi.Metadata{
				Org:    "testOrg",
				Repo:   "testRepo",
				Branch: "testBranch",
			},
			},
			issues: map[int]*github.Issue{
				1: {
					ID:     1,
					Number: 1,
					Title:  "Old Title",
					Body:   "Old Body",
					Labels: []github.Label{{Name: "tide/merge-blocker"}},
				},
				2: {
					ID:     2,
					Number: 2,
					Title:  "Old Title",
					Body:   "Old Body",
					Labels: []github.Label{{Name: "tide/merge-blocker"}},
				},
				3: {
					ID:     3,
					Number: 3,
					Title:  "Old Title",
					Body:   "Old Body",
					Labels: []github.Label{{Name: "tide/merge-blocker"}},
				},
			},
			expectedIssues: []github.Issue{
				{
					ID:     1,
					Number: 1,
					Title:  "Future Release Branches Frozen For Merging | branch:release-4.9",
					Body:   "The following branches are being fast-forwarded from the current development branch (testBranch) as placeholders for future releases. No merging is allowed into these release branches until they are unfrozen for production release.\n\n - `release-4.9`\n\nFor more information, see the [branching documentation](https://docs.ci.openshift.org/architecture/branching/).",
					Labels: []github.Label{{Name: "tide/merge-blocker"}},
				},
				{
					ID:          2,
					Number:      2,
					Title:       "Old Title",
					Body:        "Old Body",
					Labels:      []github.Label{{Name: "tide/merge-blocker"}},
					State:       "closed",
					StateReason: "completed",
				},
				{
					ID:          3,
					Number:      3,
					Title:       "Old Title",
					Body:        "Old Body",
					Labels:      []github.Label{{Name: "tide/merge-blocker"}},
					State:       "closed",
					StateReason: "completed",
				},
			},
		},
		{
			id:       "close abandoned cases, branch list empty",
			branches: sets.New[string](),
			repoInfo: &config.Info{Metadata: cioperatorapi.Metadata{
				Org:    "testOrg",
				Repo:   "testRepo",
				Branch: "testBranch",
			},
			},
			issues: map[int]*github.Issue{
				1: {
					ID:     1,
					Number: 1,
					Title:  "Old Title",
					Body:   "Old Body",
					Labels: []github.Label{{Name: "tide/merge-blocker"}},
				},
				2: {
					ID:     2,
					Number: 2,
					Title:  "Old Title",
					Body:   "Old Body",
					Labels: []github.Label{{Name: "tide/merge-blocker"}},
				},
			},
			expectedIssues: []github.Issue{
				{
					ID:          1,
					Number:      1,
					Title:       "Old Title",
					Body:        "Old Body",
					Labels:      []github.Label{{Name: "tide/merge-blocker"}},
					State:       "closed",
					StateReason: "completed",
				},
				{
					ID:          2,
					Number:      2,
					Title:       "Old Title",
					Body:        "Old Body",
					Labels:      []github.Label{{Name: "tide/merge-blocker"}},
					State:       "closed",
					StateReason: "completed",
				},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.id, func(t *testing.T) {
			fgh := &fakeGithubClient{
				FakeClient: fakegithub.NewFakeClient(),
			}
			fgh.FakeClient.Issues = tc.issues

			if err := manageIssues(fgh, "", tc.repoInfo, tc.branches, logrus.WithField("id", tc.id)); err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(tc.repoInfo.Org, fgh.searchOrg); diff != "" {
				t.Errorf("unexpected search organization (-want +got):\n%s", diff)
			}

			openedIssues, _ := fgh.ListOpenIssues(tc.repoInfo.Org, tc.repoInfo.Repo)
			sort.Slice(openedIssues, func(i, j int) bool { return openedIssues[i].ID < openedIssues[j].ID })

			if diff := cmp.Diff(openedIssues, tc.expectedIssues); diff != "" {
				t.Fatal(diff)
			}
		})
	}
}
