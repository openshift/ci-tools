package branchingorchestrator

import (
	"slices"
	"testing"
)

func TestMarkExternalDone(t *testing.T) {
	const external = "cut:merge-blockers"
	const url = "https://prow.ci.openshift.org/view/logs/job/1"
	for _, tc := range []struct {
		name, id, wantErr string
		prior, main       StepStatus
		deferred          bool
	}{
		{"WaitingExternal becomes Done with URL and deduplicates receipt", external, "", StatusWaitingExternal, StatusDone, false},
		{"WaitingExternalVerification becomes Done with URL and note", external, "", StatusWaitingExternalVerification, StatusDone, false},
		{"creates a missing record", external, "", "", StatusDone, false},
		{"unfinished prerequisite defers acknowledgment", external, "", "", StatusUnknown, true},
		{"unknown step rejection", "cut:unknown", "unknown step", "", StatusDone, false},
		{"publish step rejection", testCutMain, "expected external", "", StatusDone, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			steps, err := AllSteps(versionsFixture())
			requireErrorContains(t, err, "")
			state := stateWith(map[string]StepStatus{testCutMain: tc.main})
			if tc.prior != "" {
				state.Steps[tc.id] = &StepRecord{ID: tc.id, Status: tc.prior}
			}
			reconciler := NewReconciler(steps, state, nil)
			before := len(state.Steps)
			for range 2 {
				applied, err := reconciler.MarkExternalDone(tc.id, url, "all clear")
				requireErrorContains(t, err, tc.wantErr)
				if want := tc.wantErr == "" && !tc.deferred; applied != want {
					t.Fatalf("applied = %t, want %t", applied, want)
				}
			}
			if tc.wantErr != "" || tc.deferred {
				if len(state.Steps) != before || state.Steps[testCutMain].Status != tc.main {
					t.Fatal("rejected acknowledgment changed state")
				}
				return
			}
			want := []string{"external step " + external + " verified as done by the operator: " + url + " (note: all clear)"}
			if record := state.Steps[tc.id]; record.Status != StatusDone || !slices.Equal(want, record.Receipts) {
				t.Fatalf("record = %+v, want Done with %v", record, want)
			}
		})
	}
}
