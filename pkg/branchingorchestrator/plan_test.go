package branchingorchestrator

import (
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

// requireErrorContains checks success when want is empty, or an error containing want.
func requireErrorContains(t *testing.T, err error, want string) {
	t.Helper()
	if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
		t.Fatalf("error = %v, want error containing %q (empty means no error)", err, want)
	}
}

func TestPlanFor(t *testing.T) {
	// Pin PR identity and execution order independently of the production templates.
	type identity struct {
		ID                          string
		Phase                       Phase
		Kind                        StepKind
		Gate                        Gate
		Title, Branch, Dependencies string
	}
	inventory := []identity{
		{"pre:configs-pr", PhasePre, KindPublish, GateHumanMerge, "Pre branching 5.1 -> 5.2", "pre-branching-5.1-->-5.2", ""},
		{"cut:readiness", PhaseCut, KindManual, "", "", "", ""},
		{"cut:main-pr", PhaseCut, KindPublish, GateHumanMerge, "Branch OpenShift 5.1 and open development for 5.2", "ocp-5.1-to-5.2-branching", "cut:readiness pre:configs-pr"},
		{"cut:image-mirrors-pr", PhaseCut, KindPublish, GateHumanMerge, "Branching 5.1: move image mirror latest tags to 5.2", "branching-5.1--move-image-mirror-latest-tags-to-5.2", "cut:main-pr"},
		{"cut:merge-blockers", PhaseCut, KindExternal, GateExternalAuth, "", "", "cut:main-pr"},
		{"post:jira-validation", PhasePost, KindPublish, GateHumanMerge, "Configure Jira validation for OpenShift 5.3 branches", "configure-jira-validation-for-openshift-5.3-branches", "cut:image-mirrors-pr cut:merge-blockers"},
		{"post:merge-blockers-config", PhasePost, KindPublish, GateHumanMerge, "POST-BRANCHING step 2 - Maintain OpenShift 5.3 release merge blockers", "post-branching-step-2---maintain-openshift-5.3-release-merge-blockers", "post:jira-validation"},
		{"post:merge-blockers-trigger", PhasePost, KindExternal, GateExternalAuth, "", "", "post:merge-blockers-config"},
		{"post:fast-forward-config", PhasePost, KindPublish, GateHumanMerge, "Fast-forward future OpenShift 5.3 release branches", "fast-forward-future-openshift-5.3-release-branches", "post:merge-blockers-trigger"},
		{"post:auto-config-brancher-config", PhasePost, KindPublish, GateHumanMerge, "Maintain OpenShift 5.3 CI configuration automatically", "maintain-openshift-5.3-ci-configuration-automatically", "post:fast-forward-config"},
		{"post:bootstrap", PhasePost, KindPublish, GateHumanMerge, "POST-BRANCHING step 6 - Bootstrap OpenShift 5.3 CI configuration and jobs", "post-branching-step-6---bootstrap-openshift-5.3-ci-configuration-and-jobs", "post:auto-config-brancher-config"},
		{"post:image-mappings", PhasePost, KindPublish, GateHumanMerge, "Add versioned 5.3 Quay mirror mappings", "add-versioned-5.3-quay-mirror-mappings", "post:bootstrap"},
	}
	for _, tc := range []struct {
		name                 string
		phases               []Phase
		description, wantErr string
		prohibited           []string
	}{
		{name: "pre inventory", phases: []Phase{PhasePre}},
		{name: "cut inventory", phases: []Phase{PhaseCut}},
		{name: "post inventory", phases: []Phase{PhasePost}},
		{name: "readiness-disposition", phases: []Phase{PhaseCut}, description: "Confirm the approved cut window and decide the PR #62895 disposition."},
		{name: "prohibited-content", phases: []Phase{PhasePre, PhaseCut, PhasePost}, prohibited: []string{"DPP", "notification", "email", "Slack"}},
		{name: "unknown phase", phases: []Phase{"bogus"}, wantErr: `unknown phase "bogus"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, phase := range tc.phases {
				steps, err := PlanFor(phase, versionsFixture())
				requireErrorContains(t, err, tc.wantErr)
				if tc.wantErr != "" {
					continue
				}
				if tc.description != "" && (len(steps) == 0 || steps[0].ID != "cut:readiness" || steps[0].Description != tc.description) {
					t.Errorf("cut plan must start with cut:readiness and description %q", tc.description)
				}
				var want, got []identity
				for _, step := range inventory {
					if step.Phase == phase {
						want = append(want, step)
					}
				}
				for _, step := range steps {
					got = append(got, identity{step.ID, step.Phase, step.Kind, step.Gate, step.Title, step.SourceBranch, strings.Join(step.DependsOn, " ")})
					for _, forbidden := range tc.prohibited {
						if strings.Contains(step.Description, forbidden) {
							t.Errorf("%s description contains %q: %s", step.ID, forbidden, step.Description)
						}
					}
				}
				if diff := cmp.Diff(want, got); diff != "" {
					t.Errorf("unexpected %s inventory (-want +got):\n%s", phase, diff)
				}
			}
		})
	}
}

func TestValidateDeps(t *testing.T) {
	for _, tc := range []struct {
		name    string
		steps   []Step
		wantErr string
	}{
		{"missing dependency", []Step{{ID: "a", DependsOn: []string{"nonexistent"}}}, `depends on unknown step "nonexistent"`},
		{"duplicate ID", []Step{{ID: "a"}, {ID: "a"}}, `duplicate step ID "a"`},
		{"cycle", []Step{{ID: "a", DependsOn: []string{"b"}}, {ID: "b", DependsOn: []string{"a"}}}, "dependency cycle"},
	} {
		t.Run(tc.name, func(t *testing.T) { requireErrorContains(t, ValidateDeps(tc.steps), tc.wantErr) })
	}
}

func TestTopoSort(t *testing.T) {
	for _, tc := range []struct {
		name    string
		steps   []Step
		want    []string
		wantErr string
	}{
		{"cycle", []Step{{ID: "a", DependsOn: []string{"b"}}, {ID: "b", DependsOn: []string{"a"}}}, nil, "dependency cycle"},
		{"ignores cross-phase dependencies", []Step{{ID: "post:jira-validation", DependsOn: []string{"cut:image-mirrors-pr"}}}, []string{"post:jira-validation"}, ""},
		{"deterministic order", []Step{{ID: "c"}, {ID: "a"}, {ID: "b", DependsOn: []string{"c"}}}, []string{"a", "c", "b"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			steps, err := TopoSort(tc.steps)
			requireErrorContains(t, err, tc.wantErr)
			var ids []string
			for _, step := range steps {
				ids = append(ids, step.ID)
			}
			if diff := cmp.Diff(tc.want, ids); diff != "" {
				t.Errorf("unexpected order (-want +got):\n%s", diff)
			}
		})
	}
}
