package prowjobreconciler

import (
	"testing"

	"github.com/google/go-cmp/cmp"
	"sigs.k8s.io/prow/pkg/config"

	"github.com/openshift/ci-tools/pkg/api"
	"github.com/openshift/ci-tools/pkg/jobconfig"
)

func TestGetPromotionJob(t *testing.T) {
	tests := []getPromotionJobTestCase{
		{
			name: "unvarianted config selects the default promotion",
			want: "branch-ci-org-repo-main-images",
		},
		{
			name:    "variant selects its own promotion job",
			variant: "edge",
			want:    "branch-ci-org-repo-main-edge-images",
		},
		{
			name:    "missing variant does not fall back to a different promotion",
			variant: "unknown",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, tc.run)
	}
}

type getPromotionJobTestCase struct {
	name    string
	variant string
	want    string
}

func (tc getPromotionJobTestCase) run(t *testing.T) {
	cfg := &promotionJobConfig{value: config.Config{
		JobConfig: config.JobConfig{PostsubmitsStatic: map[string][]config.Postsubmit{
			"org/repo": {
				{
					JobBase: config.JobBase{
						Name:   "branch-ci-org-repo-main-images",
						Labels: map[string]string{api.PromotionJobLabelKey: "true"},
					},
				},
				{
					JobBase: config.JobBase{
						Name: "branch-ci-org-repo-main-edge-images",
						Labels: map[string]string{
							api.PromotionJobLabelKey:      "true",
							jobconfig.ProwJobLabelVariant: "edge",
						},
					},
				},
			},
		}},
	}}
	r := &reconciler{config: cfg.get}
	job := r.getPromotionJob(&OrgRepoBranchCommit{Org: "org", Repo: "repo", Branch: "main", Commit: "head", Variant: tc.variant})
	var got string
	if job != nil {
		got = job.Spec.Job
	}
	if diff := cmp.Diff(tc.want, got); diff != "" {
		t.Errorf("unexpected job (-want +got):\n%s", diff)
	}
}

type promotionJobConfig struct {
	value config.Config
}

func (c *promotionJobConfig) get() *config.Config {
	return &c.value
}

func TestNameToORBC(t *testing.T) {
	tests := []promotionRequestTestCase{
		{
			name: "request retains an empty variant",
			key:  OrgRepoBranchCommit{Org: "org", Repo: "repo", Branch: "main", Commit: "HEAD"},
		},
		{
			name: "request retains a config variant",
			key:  OrgRepoBranchCommit{Org: "org", Repo: "repo", Branch: "main", Commit: "HEAD", Variant: "edge"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, tc.run)
	}
}

type promotionRequestTestCase struct {
	name string
	key  OrgRepoBranchCommit
}

func (tc promotionRequestTestCase) run(t *testing.T) {
	event := orcbToEvent(tc.key)
	got, err := nameToORBC(event.Object.Name)
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(&tc.key, got); diff != "" {
		t.Errorf("unexpected request (-want +got):\n%s", diff)
	}
}
