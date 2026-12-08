package main

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/ghodss/yaml"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	prowapi "sigs.k8s.io/prow/pkg/apis/prowjobs/v1"
	prowconfig "sigs.k8s.io/prow/pkg/config"
	"sigs.k8s.io/prow/pkg/git/types"
	"sigs.k8s.io/prow/pkg/plugins"
)

var orgRepos = orgReposWithOfficialImages{
	"openshift": {
		"testRepo1": "testRepo1",
		"testRepo2": "testRepo2",
	},
	"testshift": {
		"testRepo3": "testshift-testRepo3",
		"testRepo4": "testshift-testRepo4",
	},
}

func TestInjectPrivateBranchProtection(t *testing.T) {
	testCases := []struct {
		id               string
		branchProtection prowconfig.BranchProtection
		expected         prowconfig.BranchProtection
	}{
		{
			id: "no changes expected",
			branchProtection: prowconfig.BranchProtection{
				Orgs: map[string]prowconfig.Org{
					"openshift": {Repos: map[string]prowconfig.Repo{
						"anotherRepo1": {Branches: map[string]prowconfig.Branch{
							"branch1": {Policy: prowconfig.Policy{Protect: new(false)}}}}}},
				},
			},
			expected: prowconfig.BranchProtection{
				Orgs: map[string]prowconfig.Org{
					"openshift": {Repos: map[string]prowconfig.Repo{
						"anotherRepo1": {Branches: map[string]prowconfig.Branch{
							"branch1": {Policy: prowconfig.Policy{Protect: new(false)}}}}}},
				},
			},
		},
		{
			id: "changes expected",
			branchProtection: prowconfig.BranchProtection{
				Orgs: map[string]prowconfig.Org{
					"openshift": {Repos: map[string]prowconfig.Repo{
						"testRepo1": {Branches: map[string]prowconfig.Branch{
							"branch1": {Policy: prowconfig.Policy{Protect: new(false)}}}}}},
					"testshift": {Repos: map[string]prowconfig.Repo{
						"testRepo3": {Branches: map[string]prowconfig.Branch{
							"branch2": {Policy: prowconfig.Policy{Protect: new(true)}}}}}},
				},
			},
			expected: prowconfig.BranchProtection{
				Orgs: map[string]prowconfig.Org{
					"openshift": {Repos: map[string]prowconfig.Repo{
						"testRepo1": {Branches: map[string]prowconfig.Branch{
							"branch1": {Policy: prowconfig.Policy{Protect: new(false)}}}}}},
					"testshift": {Repos: map[string]prowconfig.Repo{
						"testRepo3": {Branches: map[string]prowconfig.Branch{
							"branch2": {Policy: prowconfig.Policy{Protect: new(true)}}}}}},
					"openshift-priv": {Repos: map[string]prowconfig.Repo{
						"testRepo1": {
							Branches: map[string]prowconfig.Branch{
								"branch1": {
									Policy: prowconfig.Policy{Protect: new(false)},
								},
							},
						},
						"testshift-testRepo3": {
							Branches: map[string]prowconfig.Branch{
								"branch2": {
									Policy: prowconfig.Policy{Protect: new(true)},
								},
							},
						},
					}},
				},
			},
		},
		{
			id: "stale openshift-priv removed when no longer official",
			branchProtection: prowconfig.BranchProtection{
				Orgs: map[string]prowconfig.Org{
					"openshift": {Repos: map[string]prowconfig.Repo{}},
					"openshift-priv": {Repos: map[string]prowconfig.Repo{
						"deleted-from-github": {Branches: map[string]prowconfig.Branch{
							"branch1": {Policy: prowconfig.Policy{Protect: new(true)}}}}},
					},
				},
			},
			expected: prowconfig.BranchProtection{
				Orgs: map[string]prowconfig.Org{
					"openshift": {Repos: map[string]prowconfig.Repo{}},
				},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.id, func(t *testing.T) {
			injectPrivateBranchProtection(tc.branchProtection, orgRepos)
			if !reflect.DeepEqual(tc.branchProtection, tc.expected) {
				t.Fatal(cmp.Diff(tc.branchProtection, tc.expected))
			}
		})
	}
}

func TestInjectPrivateTideOrgContextPolicy(t *testing.T) {
	testCases := []struct {
		id                   string
		contextPolicyOptions prowconfig.TideContextPolicyOptions
		expected             prowconfig.TideContextPolicyOptions
	}{
		{
			id: "no changes expected",
			contextPolicyOptions: prowconfig.TideContextPolicyOptions{
				Orgs: map[string]prowconfig.TideOrgContextPolicy{
					"openshift": {Repos: map[string]prowconfig.TideRepoContextPolicy{
						"anotherRepo1": {TideContextPolicy: prowconfig.TideContextPolicy{
							SkipUnknownContexts: new(true)}}}},
				},
			},
			expected: prowconfig.TideContextPolicyOptions{
				Orgs: map[string]prowconfig.TideOrgContextPolicy{
					"openshift": {Repos: map[string]prowconfig.TideRepoContextPolicy{
						"anotherRepo1": {TideContextPolicy: prowconfig.TideContextPolicy{
							SkipUnknownContexts: new(true)}}}},
				},
			},
		},
		{
			id: "changes expected",
			contextPolicyOptions: prowconfig.TideContextPolicyOptions{
				Orgs: map[string]prowconfig.TideOrgContextPolicy{
					"openshift": {Repos: map[string]prowconfig.TideRepoContextPolicy{
						"testRepo1": {TideContextPolicy: prowconfig.TideContextPolicy{
							SkipUnknownContexts: new(true)}}}},
					"testshift": {Repos: map[string]prowconfig.TideRepoContextPolicy{
						"testRepo3": {TideContextPolicy: prowconfig.TideContextPolicy{
							SkipUnknownContexts: new(false)}}}},
				},
			},
			expected: prowconfig.TideContextPolicyOptions{
				Orgs: map[string]prowconfig.TideOrgContextPolicy{
					"openshift": {Repos: map[string]prowconfig.TideRepoContextPolicy{
						"testRepo1": {TideContextPolicy: prowconfig.TideContextPolicy{
							SkipUnknownContexts: new(true)}}}},
					"testshift": {Repos: map[string]prowconfig.TideRepoContextPolicy{
						"testRepo3": {TideContextPolicy: prowconfig.TideContextPolicy{
							SkipUnknownContexts: new(false)}}}},
					"openshift-priv": {Repos: map[string]prowconfig.TideRepoContextPolicy{
						"testRepo1": {TideContextPolicy: prowconfig.TideContextPolicy{
							SkipUnknownContexts: new(true)}},
						"testshift-testRepo3": {TideContextPolicy: prowconfig.TideContextPolicy{
							SkipUnknownContexts: new(false)}},
					}},
				},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.id, func(t *testing.T) {
			injectPrivateTideOrgContextPolicy(tc.contextPolicyOptions, orgRepos)
			if !reflect.DeepEqual(tc.contextPolicyOptions, tc.expected) {
				t.Fatal(cmp.Diff(tc.contextPolicyOptions, tc.expected))
			}
		})
	}
}

func TestMirrorTideQueryRepos(t *testing.T) {
	testCases := []struct {
		name        string
		tideQueries []prowconfig.TideQuerySpec
		expected    []prowconfig.TideQuerySpec
	}{
		{
			name: "no changes expected",
			tideQueries: []prowconfig.TideQuerySpec{
				{
					TideQueryFragment: prowconfig.TideQueryFragment{
						IncludedBranches: []string{"release-4.0", "release-4.1"},
						Labels:           []string{"lgtm", "approved"},
						MissingLabels:    []string{"needs-rebase", "do-not-merge/work-in-progress"},
					},
					Repos: []string{"openshift/anotherRepo1"},
				},
				{
					TideQueryFragment: prowconfig.TideQueryFragment{
						ExcludedBranches: []string{"release-4.2", "release-4.3"},
						Labels:           []string{"lgtm", "approved"},
						MissingLabels:    []string{"needs-rebase", "do-not-merge/work-in-progress"},
					},
					Repos: []string{"openshift/anotherRepo2"},
				},
			},
			expected: []prowconfig.TideQuerySpec{
				{
					TideQueryFragment: prowconfig.TideQueryFragment{
						IncludedBranches: []string{"release-4.0", "release-4.1"},
						Labels:           []string{"lgtm", "approved"},
						MissingLabels:    []string{"needs-rebase", "do-not-merge/work-in-progress"},
					},
					Repos: []string{"openshift/anotherRepo1"},
				},
				{
					TideQueryFragment: prowconfig.TideQueryFragment{
						ExcludedBranches: []string{"release-4.2", "release-4.3"},
						Labels:           []string{"lgtm", "approved"},
						MissingLabels:    []string{"needs-rebase", "do-not-merge/work-in-progress"},
					},
					Repos: []string{"openshift/anotherRepo2"},
				},
			},
		},
		{
			name: "changes expected",
			tideQueries: []prowconfig.TideQuerySpec{
				{
					TideQueryFragment: prowconfig.TideQueryFragment{
						IncludedBranches: []string{"release-4.0", "release-4.1"},
						Labels:           []string{"lgtm", "approved"},
						MissingLabels:    []string{"needs-rebase", "do-not-merge/work-in-progress"},
					},
					Repos: []string{"openshift/testRepo1", "testshift/testRepo3"},
				},
				{
					TideQueryFragment: prowconfig.TideQueryFragment{
						ExcludedBranches: []string{"release-4.2", "release-4.3"},
						Labels:           []string{"lgtm", "approved"},
						MissingLabels:    []string{"needs-rebase", "do-not-merge/work-in-progress"},
					},
					Repos: []string{"openshift/anotherRepo2"},
				},
			},
			expected: []prowconfig.TideQuerySpec{
				{
					TideQueryFragment: prowconfig.TideQueryFragment{
						IncludedBranches: []string{"release-4.0", "release-4.1"},
						Labels:           []string{"lgtm", "approved"},
						MissingLabels:    []string{"needs-rebase", "do-not-merge/work-in-progress"},
					},
					Repos: []string{
						"openshift-priv/testRepo1", "openshift-priv/testshift-testRepo3",
						"openshift/testRepo1", "testshift/testRepo3",
					},
				},
				{
					TideQueryFragment: prowconfig.TideQueryFragment{
						ExcludedBranches: []string{"release-4.2", "release-4.3"},
						Labels:           []string{"lgtm", "approved"},
						MissingLabels:    []string{"needs-rebase", "do-not-merge/work-in-progress"},
					},
					Repos: []string{"openshift/anotherRepo2"},
				},
			},
		},
		{
			name: "drop queries with only stale private repos and keep preset references on the rest",
			tideQueries: []prowconfig.TideQuerySpec{
				{Presets: []string{"base"}, Repos: []string{"openshift-priv/stale"}},
				{Presets: []string{"base"}, Repos: []string{"openshift/testRepo1"}},
				{Presets: []string{"base"}, Orgs: []string{"another-org"}, Repos: []string{"openshift-priv/stale"}},
			},
			expected: []prowconfig.TideQuerySpec{
				{Presets: []string{"base"}, Repos: []string{"openshift-priv/testRepo1", "openshift/testRepo1"}},
				{Presets: []string{"base"}, Orgs: []string{"another-org"}, Repos: []string{}},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			actual := mirrorTideQueryRepos(tc.tideQueries, orgRepos)
			if diff := cmp.Diff(tc.expected, actual); diff != "" {
				t.Errorf("unexpected result (-want +got):\n%s", diff)
			}
		})
	}
}

func TestInjectPrivateMergeType(t *testing.T) {
	testCases := []struct {
		id             string
		tideMergeTypes map[string]prowconfig.TideOrgMergeType
		expected       map[string]prowconfig.TideOrgMergeType
	}{
		{
			id: "no changes expected",
			tideMergeTypes: map[string]prowconfig.TideOrgMergeType{
				"anotherOrg/Repo": {MergeType: types.MergeMerge},
				"openshift/Repo2": {MergeType: types.MergeRebase},
				"testshift/Repo3": {MergeType: types.MergeSquash},
			},
			expected: map[string]prowconfig.TideOrgMergeType{
				"anotherOrg/Repo": {MergeType: types.MergeMerge},
				"openshift/Repo2": {MergeType: types.MergeRebase},
				"testshift/Repo3": {MergeType: types.MergeSquash},
			},
		},
		{
			id: "changes expected",
			tideMergeTypes: map[string]prowconfig.TideOrgMergeType{
				"anotherOrg/Repo":          {MergeType: types.MergeMerge},
				"openshift/testRepo1":      {MergeType: types.MergeSquash},
				"openshift/anotherRepo":    {MergeType: types.MergeSquash},
				"testshift/anotherRepo":    {MergeType: types.MergeMerge},
				"testshift/testRepo3":      {MergeType: types.MergeMerge},
				"openshift-priv/testRepo3": {MergeType: types.MergeMerge},
			},
			expected: map[string]prowconfig.TideOrgMergeType{
				"anotherOrg/Repo":                    {MergeType: types.MergeMerge},
				"openshift/testRepo1":                {MergeType: types.MergeSquash},
				"openshift/anotherRepo":              {MergeType: types.MergeSquash},
				"testshift/anotherRepo":              {MergeType: types.MergeMerge},
				"testshift/testRepo3":                {MergeType: types.MergeMerge},
				"openshift-priv/testRepo1":           {MergeType: types.MergeSquash},
				"openshift-priv/testshift-testRepo3": {MergeType: types.MergeMerge},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.id, func(t *testing.T) {
			injectPrivateMergeType(tc.tideMergeTypes, orgRepos)
			if !reflect.DeepEqual(tc.tideMergeTypes, tc.expected) {
				t.Fatalf("%s", cmp.Diff(tc.tideMergeTypes, tc.expected))
			}
		})
	}
}

func TestInjectPrivatePRStatusBaseURLs(t *testing.T) {
	testCases := []struct {
		id               string
		prStatusBaseURLs map[string]string
		expected         map[string]string
	}{
		{
			id: "no changes expected",
			prStatusBaseURLs: map[string]string{
				"openshift":              "https://test.com",
				"testshift":              "https://test.com",
				"openshift/anotherRepo1": "https://test.com",
			},
			expected: map[string]string{
				"openshift":              "https://test.com",
				"testshift":              "https://test.com",
				"openshift/anotherRepo1": "https://test.com",
			},
		},
		{
			id: "changes expected",
			prStatusBaseURLs: map[string]string{
				"openshift":                  "https://test.com",
				"openshift/anotherRepo1":     "https://test.com",
				"openshift/testRepo1":        "https://test.com",
				"testshift/testRepo3":        "https://test.com",
				"openshift-priv/testRepo3":   "https://legacy.example.com",
				"openshift-priv/testRepo100": "https://legacy.example.com",
			},
			expected: map[string]string{
				"openshift":                          "https://test.com",
				"openshift-priv/testRepo1":           "https://test.com",
				"openshift-priv/testshift-testRepo3": "https://test.com",
				"openshift/anotherRepo1":             "https://test.com",
				"openshift/testRepo1":                "https://test.com",
				"testshift/testRepo3":                "https://test.com",
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.id, func(t *testing.T) {
			injectPrivatePRStatusBaseURLs(tc.prStatusBaseURLs, orgRepos)
			if !reflect.DeepEqual(tc.prStatusBaseURLs, tc.expected) {
				t.Fatal(cmp.Diff(tc.prStatusBaseURLs, tc.expected))
			}
		})
	}
}

func TestInjectPrivatePlankDefaultDecorationConfigs(t *testing.T) {
	testCases := []struct {
		id                       string
		defaultDecorationConfigs map[string]*prowapi.DecorationConfig
		expected                 map[string]*prowapi.DecorationConfig
	}{
		{
			id: "no changes expected",
			defaultDecorationConfigs: map[string]*prowapi.DecorationConfig{
				"openshift":              {GCSCredentialsSecret: new("gcs_secret"), SkipCloning: new(true)},
				"openshift/anotherRepo1": {GCSCredentialsSecret: new("gcs_secret2"), SkipCloning: new(false)},
			},
			expected: map[string]*prowapi.DecorationConfig{
				"openshift":              {GCSCredentialsSecret: new("gcs_secret"), SkipCloning: new(true)},
				"openshift/anotherRepo1": {GCSCredentialsSecret: new("gcs_secret2"), SkipCloning: new(false)},
			},
		},
		{
			id: "changes expected",
			defaultDecorationConfigs: map[string]*prowapi.DecorationConfig{
				"openshift":                {GCSCredentialsSecret: new("gcs_secret"), SkipCloning: new(true)},
				"openshift/testRepo1":      {GCSCredentialsSecret: new("gcs_secret2"), SkipCloning: new(false)},
				"openshift-priv/testRepo3": {GCSCredentialsSecret: new("legacy"), SkipCloning: new(false)},
			},
			expected: map[string]*prowapi.DecorationConfig{
				"openshift":                {GCSCredentialsSecret: new("gcs_secret"), SkipCloning: new(true)},
				"openshift/testRepo1":      {GCSCredentialsSecret: new("gcs_secret2"), SkipCloning: new(false)},
				"openshift-priv/testRepo1": {GCSCredentialsSecret: new("gcs_secret2"), SkipCloning: new(false)},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.id, func(t *testing.T) {
			injectPrivatePlankDefaultDecorationConfigs(tc.defaultDecorationConfigs, orgRepos)
			if !reflect.DeepEqual(tc.defaultDecorationConfigs, tc.expected) {
				t.Fatal(cmp.Diff(tc.defaultDecorationConfigs, tc.expected))
			}
		})
	}
}

func TestInjectPrivateJobURLPrefixConfig(t *testing.T) {
	testCases := []struct {
		id                 string
		jobURLPrefixConfig map[string]string
		expected           map[string]string
	}{
		{
			id: "no changes expected",
			jobURLPrefixConfig: map[string]string{
				"openshift":              "https://test.com",
				"openshift/anotherRepo1": "https://test.com",
			},
			expected: map[string]string{
				"openshift":              "https://test.com",
				"openshift/anotherRepo1": "https://test.com",
			},
		},
		{
			id: "changes expected",
			jobURLPrefixConfig: map[string]string{
				"openshift":                  "https://test.com",
				"openshift/testRepo1":        "https://test.com",
				"testshift/testRepo3":        "https://test.com",
				"openshift-priv/testRepo3":   "https://legacy.example.com",
				"openshift-priv/testRepo100": "https://legacy.example.com",
			},
			expected: map[string]string{
				"openshift":                          "https://test.com",
				"openshift/testRepo1":                "https://test.com",
				"testshift/testRepo3":                "https://test.com",
				"openshift-priv/testRepo1":           "https://test.com",
				"openshift-priv/testshift-testRepo3": "https://test.com",
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.id, func(t *testing.T) {
			injectPrivateJobURLPrefixConfig(tc.jobURLPrefixConfig, orgRepos)
			if !reflect.DeepEqual(tc.jobURLPrefixConfig, tc.expected) {
				t.Fatal(cmp.Diff(tc.jobURLPrefixConfig, tc.expected))
			}
		})
	}
}

func TestInjectPrivateApprovePlugin(t *testing.T) {
	testCases := []struct {
		id       string
		approves []plugins.Approve
		expected []plugins.Approve
	}{
		{
			id: "no changes expected",
			approves: []plugins.Approve{
				{
					IgnoreReviewState: new(false),
					LgtmActsAsApprove: true,
					Repos:             []string{"openshift/anotherRepo1", "testshift/anotherRepo2"},
				},
				{
					IgnoreReviewState: new(false),
					LgtmActsAsApprove: true,
					Repos:             []string{"openshift/anotherRepo3", "testshift/anotherRepo4"},
				},
			},
			expected: []plugins.Approve{
				{
					IgnoreReviewState: new(false),
					LgtmActsAsApprove: true,
					Repos:             []string{"openshift/anotherRepo1", "testshift/anotherRepo2"},
				},
				{
					IgnoreReviewState: new(false),
					LgtmActsAsApprove: true,
					Repos:             []string{"openshift/anotherRepo3", "testshift/anotherRepo4"},
				},
			},
		},
		{
			id: "changes expected",
			approves: []plugins.Approve{
				{
					IgnoreReviewState: new(false),
					LgtmActsAsApprove: true,
					Repos:             []string{"openshift/testRepo1", "testshift/anotherRepo2", "openshift-priv/testRepo3"},
				},
				{
					IgnoreReviewState: new(false),
					LgtmActsAsApprove: true,
					Repos:             []string{"openshift/anotherRepo3", "testshift/testRepo3", "openshift-priv/testRepo100"},
				},
			},
			expected: []plugins.Approve{
				{
					IgnoreReviewState: new(false),
					LgtmActsAsApprove: true,
					Repos:             []string{"openshift-priv/testRepo1", "openshift/testRepo1", "testshift/anotherRepo2"},
				},
				{
					IgnoreReviewState: new(false),
					LgtmActsAsApprove: true,
					Repos:             []string{"openshift-priv/testshift-testRepo3", "openshift/anotherRepo3", "testshift/testRepo3"},
				},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.id, func(t *testing.T) {
			injectPrivateApprovePlugin(tc.approves, orgRepos)
			if !reflect.DeepEqual(tc.approves, tc.expected) {
				t.Fatal(cmp.Diff(tc.approves, tc.expected))
			}
		})
	}
}

func TestInjectPrivateLGTMPlugin(t *testing.T) {
	testCases := []struct {
		id       string
		lgtms    []plugins.Lgtm
		expected []plugins.Lgtm
	}{
		{
			id: "no changes expected",
			lgtms: []plugins.Lgtm{
				{
					ReviewActsAsLgtm: true,
					Repos:            []string{"openshift/anotherRepo1", "testshift/anotherRepo2"},
				},
				{
					ReviewActsAsLgtm: true,
					Repos:            []string{"openshift/anotherRepo3", "testshift/anotherRepo4"},
				},
			},
			expected: []plugins.Lgtm{
				{
					ReviewActsAsLgtm: true,
					Repos:            []string{"openshift/anotherRepo1", "testshift/anotherRepo2"},
				},
				{
					ReviewActsAsLgtm: true,
					Repos:            []string{"openshift/anotherRepo3", "testshift/anotherRepo4"},
				},
			},
		},
		{
			id: "changes expected",
			lgtms: []plugins.Lgtm{
				{
					ReviewActsAsLgtm: true,
					Repos:            []string{"openshift/testRepo1", "testshift/anotherRepo2", "openshift-priv/testRepo3"},
				},
				{
					ReviewActsAsLgtm: true,
					Repos:            []string{"openshift/anotherRepo3", "testshift/testRepo3", "openshift-priv/testRepo100"},
				},
			},
			expected: []plugins.Lgtm{
				{
					ReviewActsAsLgtm: true,
					Repos:            []string{"openshift-priv/testRepo1", "openshift/testRepo1", "testshift/anotherRepo2"},
				},
				{
					ReviewActsAsLgtm: true,
					Repos:            []string{"openshift-priv/testshift-testRepo3", "openshift/anotherRepo3", "testshift/testRepo3"},
				},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.id, func(t *testing.T) {
			injectPrivateLGTMPlugin(tc.lgtms, orgRepos)
			if !reflect.DeepEqual(tc.lgtms, tc.expected) {
				t.Fatal(cmp.Diff(tc.lgtms, tc.expected))
			}
		})
	}
}

func TestInjectPrivateTriggers(t *testing.T) {
	testCases := []struct {
		id       string
		triggers []plugins.Trigger
		expected []plugins.Trigger
	}{
		{
			id: "no changes expected for repos not in orgRepos",
			triggers: []plugins.Trigger{
				{
					Repos:       []string{"openshift/anotherRepo1", "testshift/anotherRepo2"},
					TrustedApps: []string{"openshift-merge-bot"},
				},
				{
					Repos:       []string{"openshift/anotherRepo3", "testshift/anotherRepo4"},
					TrustedApps: []string{"openshift-merge-bot"},
				},
			},
			expected: []plugins.Trigger{
				{
					Repos:       []string{"openshift/anotherRepo1", "testshift/anotherRepo2"},
					TrustedApps: []string{"openshift-merge-bot"},
				},
				{
					Repos:       []string{"openshift/anotherRepo3", "testshift/anotherRepo4"},
					TrustedApps: []string{"openshift-merge-bot"},
				},
			},
		},
		{
			id: "repo-level mapping and stale priv entries removed",
			triggers: []plugins.Trigger{
				{
					Repos:       []string{"openshift/testRepo1", "testshift/anotherRepo2", "openshift-priv/testRepo3"},
					TrustedApps: []string{"openshift-merge-bot"},
				},
				{
					Repos:       []string{"openshift/anotherRepo3", "testshift/testRepo3", "openshift-priv/testRepo100"},
					TrustedApps: []string{"openshift-merge-bot"},
				},
			},
			expected: []plugins.Trigger{
				{
					Repos:       []string{"openshift-priv/testRepo1", "openshift/testRepo1", "testshift/anotherRepo2"},
					TrustedApps: []string{"openshift-merge-bot"},
				},
				{
					Repos:       []string{"openshift-priv/testshift-testRepo3", "openshift/anotherRepo3", "testshift/testRepo3"},
					TrustedApps: []string{"openshift-merge-bot"},
				},
			},
		},
		{
			id: "org-level trigger creates org and repo-level entries",
			triggers: []plugins.Trigger{
				{
					Repos:       []string{"openshift"},
					TrustedApps: []string{"openshift-merge-bot"},
				},
			},
			expected: []plugins.Trigger{
				{
					Repos:       []string{"openshift", "openshift-priv"},
					TrustedApps: []string{"openshift-merge-bot"},
				},
				{
					Repos:       []string{"openshift-priv/testRepo1"},
					TrustedApps: []string{"openshift-merge-bot"},
				},
				{
					Repos:       []string{"openshift-priv/testRepo2"},
					TrustedApps: []string{"openshift-merge-bot"},
				},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.id, func(t *testing.T) {
			injectPrivateTriggers(&tc.triggers, orgRepos)
			if !reflect.DeepEqual(tc.triggers, tc.expected) {
				t.Fatal(cmp.Diff(tc.triggers, tc.expected))
			}
		})
	}
}

func TestInjectPrivateBugzillaPlugin(t *testing.T) {
	testCases := []struct {
		id       string
		bugzilla plugins.Bugzilla
		expected plugins.Bugzilla
	}{
		{
			id: "no changes expected",
			bugzilla: plugins.Bugzilla{
				Orgs: map[string]plugins.BugzillaOrgOptions{
					"openshift": {Repos: map[string]plugins.BugzillaRepoOptions{
						"anotherRepo1": {Branches: map[string]plugins.BugzillaBranchOptions{"master": {ExcludeDefaults: new(true)}}}}},
					"testshift": {Repos: map[string]plugins.BugzillaRepoOptions{
						"anotherRepo2": {Branches: map[string]plugins.BugzillaBranchOptions{"master": {ExcludeDefaults: new(true)}}}}},
				},
			},
			expected: plugins.Bugzilla{
				Orgs: map[string]plugins.BugzillaOrgOptions{
					"openshift": {Repos: map[string]plugins.BugzillaRepoOptions{
						"anotherRepo1": {Branches: map[string]plugins.BugzillaBranchOptions{"master": {ExcludeDefaults: new(true)}}}}},
					"testshift": {Repos: map[string]plugins.BugzillaRepoOptions{
						"anotherRepo2": {Branches: map[string]plugins.BugzillaBranchOptions{"master": {ExcludeDefaults: new(true)}}}}},
				},
			},
		},

		{
			id: "changes expected",
			bugzilla: plugins.Bugzilla{
				Orgs: map[string]plugins.BugzillaOrgOptions{
					"openshift": {Repos: map[string]plugins.BugzillaRepoOptions{
						"testRepo1": {Branches: map[string]plugins.BugzillaBranchOptions{"master": {ExcludeDefaults: new(true)}}}}},
				},
			},
			expected: plugins.Bugzilla{
				Orgs: map[string]plugins.BugzillaOrgOptions{
					"openshift": {Repos: map[string]plugins.BugzillaRepoOptions{
						"testRepo1": {Branches: map[string]plugins.BugzillaBranchOptions{"master": {ExcludeDefaults: new(true)}}}}},
					"openshift-priv": {Repos: map[string]plugins.BugzillaRepoOptions{
						"testRepo1": {Branches: map[string]plugins.BugzillaBranchOptions{"master": {ExcludeDefaults: new(true)}}}},
					},
				},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.id, func(t *testing.T) {
			injectPrivateBugzillaPlugin(tc.bugzilla, orgRepos)
			if !reflect.DeepEqual(tc.bugzilla, tc.expected) {
				t.Fatal(cmp.Diff(tc.bugzilla, tc.expected))
			}
		})
	}
}

func TestInjectPrivatePlugins(t *testing.T) {
	testCases := []struct {
		id       string
		plugins  map[string]plugins.OrgPlugins
		expected map[string]plugins.OrgPlugins
	}{
		{
			id:       "no changes expected",
			plugins:  map[string]plugins.OrgPlugins{"openshift/anotherRepo1": {Plugins: []string{"approve", "lgtm", "cat", "dog"}}},
			expected: map[string]plugins.OrgPlugins{"openshift/anotherRepo1": {Plugins: []string{"approve", "lgtm", "cat", "dog"}}},
		},
		{
			id: "changes expected",
			plugins: map[string]plugins.OrgPlugins{
				"openshift/testRepo1": {Plugins: []string{"approve", "lgtm", "cat", "dog"}},
			},
			expected: map[string]plugins.OrgPlugins{
				"openshift-priv/testRepo1": {Plugins: []string{"approve", "cat", "dog", "lgtm"}},
				"openshift/testRepo1":      {Plugins: []string{"approve", "lgtm", "cat", "dog"}},
			},
		},
		{
			id: "changes expected, multiple org/repos",
			plugins: map[string]plugins.OrgPlugins{
				"openshift":           {Plugins: []string{"lgtm", "cat", "dog", "hold"}},
				"testshift":           {Plugins: []string{"lgtm", "milestone", "label", "hold"}},
				"openshift/testRepo1": {Plugins: []string{"approve"}},
				"testshift/testRepo3": {Plugins: []string{"approve", "trigger"}},
			},
			expected: map[string]plugins.OrgPlugins{
				"openshift":           {Plugins: []string{"lgtm", "cat", "dog", "hold"}},
				"testshift":           {Plugins: []string{"lgtm", "milestone", "label", "hold"}},
				"openshift/testRepo1": {Plugins: []string{"approve"}},
				"testshift/testRepo3": {Plugins: []string{"approve", "trigger"}},

				"openshift-priv":                     {Plugins: []string{"hold", "lgtm"}},
				"openshift-priv/testRepo1":           {Plugins: []string{"approve", "cat", "dog"}},
				"openshift-priv/testRepo2":           {Plugins: []string{"cat", "dog"}},
				"openshift-priv/testshift-testRepo3": {Plugins: []string{"approve", "label", "milestone", "trigger"}},
				"openshift-priv/testshift-testRepo4": {Plugins: []string{"label", "milestone"}},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.id, func(t *testing.T) {
			injectPrivatePlugins(tc.plugins, orgRepos)
			if !reflect.DeepEqual(tc.plugins, tc.expected) {
				t.Fatal(cmp.Diff(tc.plugins, tc.expected))
			}
		})
	}
}

func TestUpdateProwConfigPreservesJobConfig(t *testing.T) {
	tempDir := t.TempDir()
	configFile := filepath.Join(tempDir, "_config.yaml")

	original := &prowconfig.Config{
		ProwConfig: prowconfig.ProwConfig{
			Tide: prowconfig.Tide{
				TideGitHubConfig: prowconfig.TideGitHubConfig{
					Queries: []prowconfig.TideQuerySpec{
						{
							TideQueryFragment: prowconfig.TideQueryFragment{Labels: []string{"lgtm"}},
							Repos:             []string{"openshift/testRepo1"},
						},
					},
				},
			},
		},
		JobConfig: prowconfig.JobConfig{
			Presets: []prowconfig.Preset{
				{
					Labels: map[string]string{"presets.ci.openshift.io/registry-pull": "true"},
					Env:    []corev1.EnvVar{{Name: "TEST_VAR", Value: "test_value"}},
					VolumeMounts: []corev1.VolumeMount{
						{Name: "pull-secret", MountPath: "/etc/pull-secret", ReadOnly: true},
					},
					Volumes: []corev1.Volume{
						{Name: "pull-secret", VolumeSource: corev1.VolumeSource{
							Secret: &corev1.SecretVolumeSource{SecretName: "registry-pull-credentials"},
						}},
					},
				},
			},
		},
	}

	if err := updateProwConfig(configFile, original); err != nil {
		t.Fatalf("failed to write config: %v", err)
	}
	data, err := os.ReadFile(configFile)
	if err != nil {
		t.Fatalf("failed to read config file: %v", err)
	}
	var updated prowconfig.Config
	if err := yaml.Unmarshal(data, &updated); err != nil {
		t.Fatalf("failed to unmarshal config: %v", err)
	}
	if diff := cmp.Diff(original, &updated, cmpopts.IgnoreUnexported(prowconfig.TideGitHubConfig{})); diff != "" {
		t.Fatalf("original config was modified: %s", diff)
	}
}

func TestGetCommonPlugins(t *testing.T) {
	plugins := map[string][]string{
		"openshift/repo1":   {"approve", "label", "hold", "cat", "dog"},
		"openshift/repo2":   {"approve", "label", "hold", "lgtm", "milestone"},
		"openshift/repo3":   {"approve", "label", "hold", "trigger"},
		"openshift/repo4":   {"approve", "label", "hold", "lgtm"},
		"openshift/repo5":   {"approve", "label", "hold", "lgtm"},
		"openshift/repo6":   {"approve", "label", "hold", "trigger"},
		"openshift/repo7":   {"approve", "label", "hold", "cat", "bugzilla"},
		"openshift/repo8":   {"approve", "label", "hold", "milestone"},
		"openshift/arepo9":  {"approve", "label", "hold", "bugzilla"},
		"openshift/arepo10": {"approve", "label", "hold", "milestone"},
		"openshift/arepo11": {"approve", "label", "hold", "lgtm", "milestone"},
		"openshift/arepo12": {"approve", "label", "hold", "lgtm", "milestone"},
	}
	expected := sets.Set[string]{"approve": sets.Empty{}, "hold": sets.Empty{}, "label": sets.Empty{}}

	commonValues := getCommonPlugins(plugins)
	if !reflect.DeepEqual(commonValues, expected) {
		t.Fatal(cmp.Diff(commonValues, expected))
	}
}
