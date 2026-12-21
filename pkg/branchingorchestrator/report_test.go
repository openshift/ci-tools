package branchingorchestrator

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestWriteReport(t *testing.T) {
	v := versionsFixture()
	steps, err := PlanFor(PhasePost, v)
	requireErrorContains(t, err, "")
	cut, err := PlanFor(PhaseCut, v)
	requireErrorContains(t, err, "")
	var manual []Step
	for _, step := range cut {
		if step.Kind == KindManual {
			manual = append(manual, step)
		}
	}
	const advisory = "Verify origin/scos-5.2 on app.ci before OKD branching rehearsals: if absent or incomplete, follow the approved ImageStream bootstrap procedure (see runbook); check tag coverage vs scos-5.1 incl. base-stream10."
	longExcerpt := strings.Repeat("x", 120)
	active := map[string]*StepRecord{
		"post:jira-validation":       {ID: "post:jira-validation", Status: StatusWaitingMerge, PRNumber: 123, PRURL: "https://github.com/openshift/release/pull/123", Receipts: []string{"ran: echo generated", "raw receipt output"}},
		"post:merge-blockers-config": {ID: "post:merge-blockers-config", Status: StatusFailed, Error: "command bumper failed: exit status 1\ncaptured output:\nboom"},
		"post:bootstrap":             {ID: "post:bootstrap", Status: StatusReady, Receipts: []string{"publish skipped: offline mode"}},
	}
	for _, tc := range []struct {
		name            string
		records         map[string]*StepRecord
		want, forbidden []string
	}{
		{
			name:    "statuses, next-actions and folded manual checklist",
			records: active,
			want: []string{
				"# Branching orchestrator: post phase for release 5.1", "future=5.3", "`abc123def456`",
				"| WaitingMerge | post:jira-validation | publish | human-merge | Configure Jira validation for OpenShift 5.3 branches | configure-jira-validation-for-openshift-5.3-branches | [#123](https://github.com/openshift/release/pull/123) | 2 |",
				"| Failed | post:merge-blockers-config", "POST-BRANCHING step 2 - Maintain OpenShift 5.3 release merge blockers", "command bumper failed: exit status 1",
				"external-auth", "Fast-forward future OpenShift 5.3 release branches", "Maintain OpenShift 5.3 CI configuration automatically", "Add versioned 5.3 Quay mirror mappings",
				"POST-BRANCHING step 6 - Bootstrap OpenShift 5.3 CI configuration and jobs | post-branching-step-6---bootstrap-openshift-5.3-ci-configuration-and-jobs",
				"## Next actions", "merge PR #123 (post:jira-validation), then re-run phase post",
				"post:bootstrap: re-run online (drop --offline) to publish, or keep offline for local validation only",
				"## Manual checklist", "- [ ] cut:readiness: Confirm the approved cut window and decide the PR #62895 disposition.",
			},
			forbidden: []string{"--confirm", "ran: echo generated", "raw receipt output", "captured output:", "\nboom", "scos-", "## Advisories"},
		},
		{"SCOS advisory after cut:main-pr Done", map[string]*StepRecord{"cut:main-pr": {Status: StatusDone}}, []string{"## Advisories", advisory}, nil},
		{"no SCOS advisory before merge", map[string]*StepRecord{"cut:main-pr": {Status: StatusWaitingMerge}}, nil, []string{"## Advisories", "scos-"}},
		{"receipt privacy and 120-char error cap", map[string]*StepRecord{"post:jira-validation": {Status: StatusFailed, Error: longExcerpt + " truncation sentinel\ncaptured command stdout", Receipts: []string{"raw receipt output"}}}, []string{"| 1 | " + longExcerpt + "... |"}, []string{"truncation sentinel", "captured command stdout", "raw receipt output"}},
		{"no notification or DPP content", active, nil, []string{"DPP", "email", "slack", "Slack", "notify", "Notification", "token"}},
		{"Unknown next-actions", map[string]*StepRecord{"post:jira-validation": {Status: StatusUnknown, Error: "PR not found"}}, []string{"| Unknown | post:jira-validation", "- resolve the Unknown PR state of post:jira-validation: retry online to recheck GitHub, or use --mark-merged=post:jira-validation only after verifying its merge: PR not found"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := &State{Version: v.Current, Versions: *v, ReleaseRepoSHA: "abc123def456", Steps: tc.records, UpdatedAt: time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)}
			dir := t.TempDir()
			path, err := WriteReport(dir, PhasePost, v, steps, state, manual, NewReconciler(steps, state, nil).NextActionsForPhase(PhasePost))
			requireErrorContains(t, err, "")
			if want := filepath.Join(dir, "report-post.md"); path != want {
				t.Errorf("path = %q, want %q", path, want)
			}
			report := readFile(t, path)
			for _, fragment := range tc.want {
				if !strings.Contains(report, fragment) {
					t.Errorf("report lacks %q:\n%s", fragment, report)
				}
			}
			for _, fragment := range tc.forbidden {
				if strings.Contains(report, fragment) {
					t.Errorf("report contains forbidden %q:\n%s", fragment, report)
				}
			}
		})
	}
}
