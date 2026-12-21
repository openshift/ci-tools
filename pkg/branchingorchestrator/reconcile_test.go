package branchingorchestrator

import (
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

// stateWith returns state initialized with the given step statuses.
func stateWith(statuses map[string]StepStatus) *State {
	state := &State{Steps: map[string]*StepRecord{}}
	for id, status := range statuses {
		state.Steps[id] = &StepRecord{ID: id, Status: status}
	}
	return state
}

// TestReconcile checks status transitions, next actions, and manual checklist entries.
func TestReconcile(t *testing.T) {
	const manual, publish, external, dependent = "readiness", "publish", "trigger", "dependent"
	steps := []Step{
		{ID: manual, Phase: PhaseCut, Kind: KindManual, Description: "verify readiness"},
		{ID: publish, Phase: PhaseCut, Kind: KindPublish, DependsOn: []string{manual}},
		{ID: external, Phase: PhaseCut, Kind: KindExternal, DependsOn: []string{publish}},
		{ID: dependent, Phase: PhaseCut, Kind: KindPublish, DependsOn: []string{external}},
	}
	for _, tc := range []struct {
		name                string
		prior, want         []StepStatus
		authorized, noRetry bool
		pr                  int
		action              string
	}{
		{name: "fresh state blocks dependents and offers manual checklist", want: []StepStatus{StatusManualPending, StatusBlocked, StatusBlocked, StatusBlocked}, action: "complete manual step readiness: verify readiness"},
		{name: "completed checklist readies publish step", prior: []StepStatus{StatusDone}, want: []StepStatus{StatusDone, StatusReady, StatusBlocked, StatusBlocked}, action: "run phase cut with --confirm to execute: publish"},
		{name: "stale Ready is blocked by pending prerequisite", prior: []StepStatus{StatusDone, StatusReady, "", StatusReady}, want: []StepStatus{StatusDone, StatusReady, StatusBlocked, StatusBlocked}, action: "unblock dependent (waiting on trigger: Blocked)"},
		{name: "WaitingMerge retains PR number", prior: []StepStatus{StatusDone, StatusWaitingMerge}, pr: 123, want: []StepStatus{StatusDone, StatusWaitingMerge, StatusBlocked, StatusBlocked}, action: "merge PR #123 (publish), then re-run phase cut"},
		{name: "WaitingMerge without PR number", prior: []StepStatus{StatusDone, StatusWaitingMerge}, want: []StepStatus{StatusDone, StatusWaitingMerge, StatusBlocked, StatusBlocked}, action: "merge its PR (publish), then re-run phase cut"},
		{name: "Unknown is preserved despite finished prerequisites", prior: []StepStatus{StatusDone, StatusUnknown}, want: []StepStatus{StatusDone, StatusUnknown, StatusBlocked, StatusBlocked}, action: "resolve the Unknown PR state of publish"},
		{name: "unauthorized external step waits", prior: []StepStatus{StatusDone, StatusDone}, want: []StepStatus{StatusDone, StatusDone, StatusWaitingExternal, StatusBlocked}, action: "replay --mark-external-done=trigger[=<url>], or authorize its trigger in an online local run with --authorize-external=trigger"},
		{name: "authorized external step becomes Ready", prior: []StepStatus{StatusDone, StatusDone}, authorized: true, want: []StepStatus{StatusDone, StatusDone, StatusReady, StatusBlocked}},
		{name: "external verification stays pending despite authorization", prior: []StepStatus{StatusDone, StatusDone, StatusWaitingExternalVerification}, authorized: true, want: []StepStatus{StatusDone, StatusDone, StatusWaitingExternalVerification, StatusBlocked}, action: "verify the Prow job triggered by trigger, then re-run phase cut with --mark-external-done=trigger[=<url>]"},
		{name: "verified external step unblocks dependent", prior: []StepStatus{StatusDone, StatusDone, StatusDone}, want: []StepStatus{StatusDone, StatusDone, StatusDone, StatusReady}},
		{name: "failed external step requires reauthorization to retry", prior: []StepStatus{StatusDone, StatusDone, StatusFailed}, want: []StepStatus{StatusDone, StatusDone, StatusFailed, StatusBlocked}},
		{name: "reauthorized external step retries", prior: []StepStatus{StatusDone, StatusDone, StatusFailed}, authorized: true, want: []StepStatus{StatusDone, StatusDone, StatusReady, StatusBlocked}},
		{name: "no-retry keeps authorized external step failed", prior: []StepStatus{StatusDone, StatusDone, StatusFailed}, authorized: true, noRetry: true, want: []StepStatus{StatusDone, StatusDone, StatusFailed, StatusBlocked}},
		{name: "failed publish retries if dependencies are Done", prior: []StepStatus{StatusDone, StatusFailed}, want: []StepStatus{StatusDone, StatusReady, StatusBlocked, StatusBlocked}},
		{name: "no-retry keeps publish failed", prior: []StepStatus{StatusDone, StatusFailed}, noRetry: true, want: []StepStatus{StatusDone, StatusFailed, StatusBlocked, StatusBlocked}},
		{name: "closed PR failure retains PR identity and does not retry", prior: []StepStatus{StatusDone, StatusFailed}, pr: 123, want: []StepStatus{StatusDone, StatusFailed, StatusBlocked, StatusBlocked}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := stateWith(nil)
			for i, status := range tc.prior {
				if status != "" {
					state.Steps[steps[i].ID] = &StepRecord{ID: steps[i].ID, Status: status}
				}
			}
			if tc.pr != 0 {
				state.Steps[publish].PRNumber = tc.pr
			}
			var authorized []string
			if tc.authorized {
				authorized = []string{external}
			}
			r := NewReconciler(steps, state, authorized)
			if tc.noRetry {
				r.DisableRetry()
			}
			r.Reconcile()
			var got []StepStatus
			for _, step := range steps {
				got = append(got, state.Steps[step.ID].Status)
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("statuses (-want +got):\n%s", diff)
			}
			if actions := strings.Join(r.NextActionsForPhase(PhaseCut), "\n"); !strings.Contains(actions, tc.action) {
				t.Errorf("actions = %q, want %q", actions, tc.action)
			}
			var checklist []string
			if tc.want[0] == StatusManualPending {
				checklist = []string{manual}
			}
			if diff := cmp.Diff(checklist, readyIDs(ManualChecklist(steps, state))); diff != "" {
				t.Errorf("checklist (-want +got):\n%s", diff)
			}
		})
	}
}

// TestMarkMergedWithSHA checks acknowledgment eligibility, evidence clearing, and dependent readiness.
func TestMarkMergedWithSHA(t *testing.T) {
	const stepID, dependent = "publish", "dependent"
	steps := []Step{{ID: stepID, Kind: KindPublish}, {ID: dependent, Kind: KindPublish, DependsOn: []string{stepID}}}
	for _, tc := range []struct {
		name, target, sha, wantErr string
		status                     StepStatus
		pr                         int
	}{
		{name: "WaitingMerge acknowledgment keeps PR number and unblocks dependent", target: stepID, status: StatusWaitingMerge, pr: 123},
		{name: "verified Unknown clears stale evidence and records merge SHA", target: stepID, status: StatusUnknown, sha: testMergeSHA},
		{name: "Ready cannot be acknowledged", target: stepID, status: StatusReady, wantErr: "only a WaitingMerge or Unknown publish step can be marked merged"},
		{name: "unknown step refused", target: "unknown", wantErr: "unknown step"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := stateWith(map[string]StepStatus{stepID: tc.status})
			record := state.Steps[stepID]
			record.PRNumber, record.Error, record.NeverPublished = tc.pr, "stale error", true
			r := NewReconciler(steps, state, nil)
			r.Reconcile()
			if state.Steps[dependent].Status != StatusBlocked {
				t.Fatal("dependent unblocked before acknowledgment")
			}
			err := r.MarkMergedWithSHA(tc.target, tc.sha)
			if tc.wantErr != "" {
				requireErrorContains(t, err, tc.wantErr)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			r.Reconcile()
			if record.Status != StatusDone || record.Error != "" || record.NeverPublished || record.PRNumber != tc.pr || record.MergeSHA != tc.sha || len(record.Receipts) != 1 || state.Steps[dependent].Status != StatusReady {
				t.Fatalf("unexpected merge result: %+v, dependent: %+v", record, state.Steps[dependent])
			}
		})
	}
}

// TestReconcileAfterExecution checks that retry starts only on the next invocation.
func TestReconcileAfterExecution(t *testing.T) {
	for _, tc := range []struct {
		name                            string
		status, afterExecution, nextRun StepStatus
	}{
		{"fresh failure is preserved until next invocation", StatusFailed, StatusFailed, StatusReady},
		{"Unknown remains blocked across invocations", StatusUnknown, StatusUnknown, StatusUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := stateWith(map[string]StepStatus{"publish": tc.status})
			r := NewReconciler([]Step{{ID: "publish", Kind: KindPublish}}, state, nil)
			r.ReconcileAfterExecution()
			if got := state.Steps["publish"].Status; got != tc.afterExecution {
				t.Errorf("post-execution = %s, want %s", got, tc.afterExecution)
			}
			r.Reconcile()
			if got := state.Steps["publish"].Status; got != tc.nextRun {
				t.Errorf("next invocation = %s, want %s", got, tc.nextRun)
			}
		})
	}
}
