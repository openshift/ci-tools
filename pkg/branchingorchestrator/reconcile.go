package branchingorchestrator

import (
	"fmt"
	"regexp"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/util/sets"
)

// StatusManualPending marks a manual checklist step awaiting human action.
// Manual steps are never executed; they are reported as a checklist.
const StatusManualPending StepStatus = "ManualPending"

// mergeSHAPattern matches a full release-repository commit ID.
var mergeSHAPattern = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)

// Reconciler derives step statuses and next actions from the plan and the
// durable state. It performs no I/O; PR reconstruction is a separate
// operation that runs before it.
type Reconciler struct {
	steps      []Step
	state      *State
	authorized sets.Set[string]
	noRetry    bool
}

// NewReconciler returns a reconciler for the plan steps, operating on the
// given state. authorizedExternal holds the step IDs explicitly authorized
// on the command line (--authorize-external); external steps never run
// without it, not even with --confirm.
func NewReconciler(steps []Step, state *State, authorizedExternal []string) *Reconciler {
	return &Reconciler{
		steps:      steps,
		state:      state,
		authorized: sets.New[string](authorizedExternal...),
	}
}

// DisableRetry keeps Failed steps Failed, for --no-retry: re-running a
// phase then does not retry them.
func (r *Reconciler) DisableRetry() *Reconciler {
	r.noRetry = true
	return r
}

// Reconcile creates missing step records and recomputes the statuses of
// all steps that are neither terminal (Done, Failed) nor
// engine-owned (Running, WaitingMerge, WaitingExternalVerification,
// Skipped): manual steps become ManualPending, steps with unfinished
// dependencies Blocked, unauthorized external steps WaitingExternal and
// the rest Ready. Unknown is left to PR discovery: dependency readiness
// cannot resolve uncertainty, but online GitHub reconciliation rechecks it
// before this pass in every phase run. A Failed step is
// recomputed when retrying is enabled (the default), so a rerun retries
// every failed step whose dependencies are all Done while its previous
// receipts stay in the record; a Failed external step is only recomputed
// when it is authorized again, and with DisableRetry every Failed step
// stays Failed.
func (r *Reconciler) Reconcile() {
	r.reconcile(!r.noRetry)
}

// ReconcileAfterExecution updates gates and next actions without making
// failures eligible for retry in the same invocation.
func (r *Reconciler) ReconcileAfterExecution() {
	r.reconcile(false)
}

func (r *Reconciler) reconcile(retry bool) {
	for _, step := range r.steps {
		if _, ok := r.state.Steps[step.ID]; !ok {
			r.state.Steps[step.ID] = newStepRecord(step)
		}
	}
	for _, step := range r.steps {
		record := r.state.Steps[step.ID]
		switch record.Status {
		case StatusDone, StatusUnknown, StatusRunning, StatusWaitingMerge, StatusWaitingExternalVerification, StatusSkipped:
			continue
		case StatusFailed:
			if !retry || record.PRNumber != 0 || record.PRURL != "" || r.statusFor(step) != StatusReady {
				continue
			}
		}
		record.Status = r.statusFor(step)
	}
}

func newStepRecord(step Step) *StepRecord {
	return &StepRecord{ID: step.ID, Status: StatusPending, NeverPublished: step.Kind == KindPublish}
}

// statusFor computes the status of a step from its kind, the status of its
// dependencies and the external authorization.
func (r *Reconciler) statusFor(step Step) StepStatus {
	if step.Kind == KindManual {
		return StatusManualPending
	}
	for _, dep := range step.DependsOn {
		record, ok := r.state.Steps[dep]
		if !ok || record.Status != StatusDone {
			return StatusBlocked
		}
	}
	if step.Kind == KindExternal && !r.authorized.Has(step.ID) {
		return StatusWaitingExternal
	}
	return StatusReady
}

// ReadySteps returns the steps whose reconciled status is Ready.
func (r *Reconciler) ReadySteps() []Step {
	var ready []Step
	for _, step := range r.steps {
		if record, ok := r.state.Steps[step.ID]; ok && record.Status == StatusReady {
			ready = append(ready, step)
		}
	}
	return ready
}

// MarkMergedWithSHA records a verified merge and, optionally, its full commit SHA.
func (r *Reconciler) MarkMergedWithSHA(stepID, sha string) error {
	if err := ValidateStepKind(r.steps, stepID, KindPublish); err != nil {
		return err
	}
	if sha != "" && !mergeSHAPattern.MatchString(sha) {
		return fmt.Errorf("invalid merge SHA %q; supply a full commit SHA", sha)
	}
	record, ok := r.state.Steps[stepID]
	if !ok {
		return fmt.Errorf("cannot mark unknown step %q as merged", stepID)
	}
	if record.Status == StatusDone {
		if sha != "" && record.MergeSHA == "" {
			record.MergeSHA = sha
			record.Receipts = append(record.Receipts, fmt.Sprintf("operator verified %s merged as %s", stepID, sha))
		}
		return nil
	}
	if record.Status != StatusWaitingMerge && record.Status != StatusUnknown {
		return fmt.Errorf("step %q is %s, only a WaitingMerge or Unknown publish step can be marked merged", stepID, record.Status)
	}
	record.Status = StatusDone
	record.Error = ""
	record.NeverPublished = false
	receipt := fmt.Sprintf("operator verified %s merged", stepID)
	if sha != "" {
		record.MergeSHA = sha
		receipt += " as " + sha
	}
	record.Receipts = append(record.Receipts, receipt)
	now := time.Now().UTC()
	record.EndedAt = &now
	return nil
}

// ValidateStepKind rejects acknowledgment IDs that do not belong to the
// expected kind in the versioned plan, even if state contains that ID.
func ValidateStepKind(steps []Step, id string, kind StepKind) error {
	for _, step := range steps {
		if step.ID == id {
			if step.Kind != kind {
				return fmt.Errorf("step %q has kind %s, expected %s", id, step.Kind, kind)
			}
			return nil
		}
	}
	return fmt.Errorf("unknown step %q", id)
}

// ReconciliationScope includes the current phase, acknowledgment targets,
// and the transitive prerequisites of both. Callers execute only steps
// of the current phase, never the extra steps in this scope.
func ReconciliationScope(all []Step, phase Phase, targets []string, state *State) ([]Step, error) {
	byID := map[string]Step{}
	for _, step := range all {
		byID[step.ID] = step
	}
	selected := sets.New[string]()
	var visit func(string)
	visit = func(id string) {
		if selected.Has(id) {
			return
		}
		selected.Insert(id)
		if record := state.Steps[id]; record != nil && record.Status == StatusDone {
			return // Established results already attest to work behind this edge.
		}
		for _, dep := range byID[id].DependsOn {
			visit(dep)
		}
	}
	for _, step := range all {
		if step.Phase == phase {
			visit(step.ID)
		}
	}
	for _, id := range targets {
		visit(id)
	}
	var scope []Step
	for _, step := range all {
		if selected.Has(step.ID) {
			scope = append(scope, step)
		}
	}
	return TopoSort(scope)
}

// NextActionsForPhase explains prerequisite gates but only suggests
// executing ready steps in the phase selected by the caller.
func (r *Reconciler) NextActionsForPhase(phase Phase) []string {
	var actions []string
	var ready []string
	readyPhase := Phase("")
	for _, step := range r.steps {
		record, ok := r.state.Steps[step.ID]
		if !ok {
			continue
		}
		switch record.Status {
		case StatusReady:
			if phase != "" && step.Phase != phase {
				continue
			}
			if receipts := record.Receipts; step.Kind == KindPublish && len(receipts) > 0 && receipts[len(receipts)-1] == "publish skipped: offline mode" {
				actions = append(actions, fmt.Sprintf("%s: re-run online (drop --offline) to publish, or keep offline for local validation only", step.ID))
				continue
			}
			if readyPhase == "" {
				readyPhase = step.Phase
			}
			ready = append(ready, step.ID)
		case StatusWaitingMerge:
			actions = append(actions, mergeAction(step, record))
		case StatusWaitingExternal:
			actions = append(actions, fmt.Sprintf("complete external step %s separately and replay --mark-external-done=%s[=<url>], or authorize its trigger in an online local run with --authorize-external=%s", step.ID, step.ID, step.ID))
		case StatusWaitingExternalVerification:
			actions = append(actions, fmt.Sprintf("verify the Prow job triggered by %s, then re-run phase %s with --mark-external-done=%s[=<url>]", step.ID, step.Phase, step.ID))
		case StatusManualPending:
			actions = append(actions, fmt.Sprintf("complete manual step %s: %s", step.ID, step.Description))
		case StatusBlocked:
			actions = append(actions, fmt.Sprintf("unblock %s (waiting on %s)", step.ID, strings.Join(r.unfinishedDeps(step), ", ")))
		case StatusUnknown:
			action := fmt.Sprintf("resolve the Unknown PR state of %s: retry online to recheck GitHub, or use --mark-merged=%s only after verifying its merge", step.ID, step.ID)
			if record.Error != "" {
				action += ": " + record.Error
			}
			actions = append(actions, action)
		case StatusFailed:
			actions = append(actions, fmt.Sprintf("investigate the failure of %s (see its receipts in the state file)", step.ID))
		}
	}
	if len(ready) > 0 {
		actions = append(actions, fmt.Sprintf("run phase %s with --confirm to execute: %s", readyPhase, strings.Join(ready, ", ")))
	}
	return actions
}

// mergeAction renders the action for a step waiting for its PR to merge.
func mergeAction(step Step, record *StepRecord) string {
	pr := "its PR"
	if record.PRNumber != 0 {
		pr = fmt.Sprintf("PR #%d", record.PRNumber)
	}
	return fmt.Sprintf("merge %s (%s), then re-run phase %s", pr, step.ID, step.Phase)
}

// unfinishedDeps lists the dependencies of the step that are not Done.
func (r *Reconciler) unfinishedDeps(step Step) []string {
	var unfinished []string
	for _, dep := range step.DependsOn {
		record, ok := r.state.Steps[dep]
		if !ok || record.Status != StatusDone {
			if ok {
				unfinished = append(unfinished, fmt.Sprintf("%s: %s", dep, record.Status))
			} else {
				unfinished = append(unfinished, dep)
			}
		}
	}
	return unfinished
}

// ManualChecklist returns the manual steps of the given set that are not
// done yet, to be printed as a checklist. Manual steps are never executed.
func ManualChecklist(steps []Step, state *State) []Step {
	var checklist []Step
	for _, step := range steps {
		if step.Kind != KindManual {
			continue
		}
		record, ok := state.Steps[step.ID]
		if !ok || record.Status != StatusDone {
			checklist = append(checklist, step)
		}
	}
	return checklist
}
