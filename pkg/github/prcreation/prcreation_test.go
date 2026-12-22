package prcreation

import (
	"strings"
	"testing"

	"sigs.k8s.io/prow/pkg/github"
)

func TestSignedUpsertPR(t *testing.T) {
	for _, tc := range []struct {
		name, base, author string
		wantPR             bool
		wantErr            string
	}{
		{name: "unused head is a new publication"},
		{name: "same base and owned head can update", base: "main", author: "app[bot]", wantPR: true},
		{name: "same head and different base cannot update", base: "other", author: "app[bot]", wantErr: "targets base other, not main"},
		{name: "same head and base with another author cannot update", base: "main", author: "another", wantErr: "cannot establish ownership"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var pulls []github.PullRequest
			if tc.base != "" {
				pr := github.PullRequest{Number: 1}
				pr.Head.Ref, pr.Head.SHA, pr.Head.Repo.FullName = "branch", "tip", "org/repo"
				pr.Base.Ref, pr.User.Login = tc.base, tc.author
				pulls = append(pulls, pr)
			}
			pr, err := signedUpsertPR(pulls, "org/repo", "branch", "main", "app[bot]")
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) || pr != nil {
					t.Fatalf("got PR %v and error %v; want %q", pr, err, tc.wantErr)
				}
				return
			}
			if (pr != nil) != tc.wantPR || err != nil {
				t.Fatalf("unexpected result: %v, %v", pr, err)
			}
		})
	}
}

func TestSourceBranchName(t *testing.T) {
	testCases := []struct {
		name    string
		options PRCreationOptions
		title   string
		want    string
	}{
		{
			name:    "an explicit source branch wins over the title",
			options: PRCreationOptions{PRSourceBranch: "ocp-5.1-to-5.2-branching"},
			title:   "Branch OpenShift 5.1 and open development for 5.2",
			want:    "ocp-5.1-to-5.2-branching",
		},
		{
			name:  "an empty flag falls back to the title-derived name",
			title: "Pre branching 5.1 -> 5.2",
			want:  "pre-branching-5.1-->-5.2",
		},
		{
			name:  "the fallback lowercases and dashes spaces and colons",
			title: "POST-BRANCHING step 6: Bootstrap OpenShift 5.3 CI configuration and jobs",
			want:  "post-branching-step-6--bootstrap-openshift-5.3-ci-configuration-and-jobs",
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.options.sourceBranchName(tc.title); got != tc.want {
				t.Errorf("sourceBranchName(%q) = %q, expected %q", tc.title, got, tc.want)
			}
		})
	}
}
