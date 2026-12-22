package branchingorchestrator

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/util/sets"
)

// externalStepJobs maps the external step IDs to the Prow periodic jobs
// they trigger in openshift/release.
var externalStepJobs = map[string]string{
	"cut:merge-blockers":          "periodic-openshift-release-merge-blockers",
	"post:merge-blockers-trigger": "periodic-openshift-release-merge-blockers",
}

// ExternalStepIDs returns the sorted IDs of the implemented external
// steps, for registering the --external-trigger.<stepID> flags.
func ExternalStepIDs() []string {
	return sets.List(sets.KeySet(externalStepJobs))
}

// externalJobName returns the Prow job an external step triggers, or ""
// when the step has no external implementation.
func externalJobName(stepID string) string {
	return externalStepJobs[stepID]
}

// externalStep implements a Kind == external step: it triggers the step's
// Prow periodic job, by default through `hack/job.sh <job>` in the
// release repo, since hack/job.sh shells out to mkpj via a container
// engine. The trigger command can be overridden per step for environments
// without a container engine. The step only runs when its ID is listed in
// --authorize-external; after a successful trigger it waits for the
// operator to verify the Prow job (--mark-external-done).
type externalStep struct {
	stepID      string
	jobName     string
	releaseRepo string
	trigger     []string
}

// newExternalStep returns the external step implementation for stepID,
// applying the trigger override of the options when one is configured.
func newExternalStep(stepID string, opts StepOptions) *externalStep {
	return &externalStep{
		stepID:      stepID,
		jobName:     externalJobName(stepID),
		releaseRepo: opts.ReleaseRepo,
		trigger:     strings.Fields(opts.External.TriggerOverrides[stepID]),
	}
}

// Run pre-flights the Prow job and returns the trigger command, run in
// the release repo: the override command when configured, otherwise
// `hack/job.sh <job>`. The pre-flight fails before anything is
// triggered when the job stanza is missing from the infra periodics.
func (s *externalStep) Run(step Step) ([]Command, error) {
	if err := s.checkJobConfigured(); err != nil {
		return nil, err
	}
	argv := s.trigger
	if len(argv) == 0 {
		argv = []string{"hack/job.sh", s.jobName}
	}
	return []Command{{Path: argv[0], Args: argv[1:], Dir: s.releaseRepo}}, nil
}

// checkJobConfigured verifies the step's Prow job exists in the infra
// periodics of the release repo, so a misconfigured job name fails before
// anything is triggered.
func (s *externalStep) checkJobConfigured() error {
	path := filepath.Join(s.releaseRepo, infraPeriodicsPath)
	content, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("failed to pre-flight the Prow job of %s: %w", s.stepID, err)
	}
	pattern := regexp.MustCompile(fmt.Sprintf(`(?m)^  name: %s$`, regexp.QuoteMeta(s.jobName)))
	if !pattern.Match(content) {
		return fmt.Errorf("cannot trigger %s of step %s: no such job stanza in %s", s.jobName, s.stepID, infraPeriodicsPath)
	}
	return nil
}

// MarkExternalDone records a verified external job, including in a fresh
// pod that has no record of authorizing or triggering it. If prerequisites
// are unfinished, the operator must replay the acknowledgment later.
func (r *Reconciler) MarkExternalDone(stepID, url, note string) (bool, error) {
	if err := ValidateStepKind(r.steps, stepID, KindExternal); err != nil {
		return false, err
	}
	record := r.state.Steps[stepID]
	if record == nil || record.Status != StatusDone {
		for _, step := range r.steps {
			if step.ID == stepID && len(r.unfinishedDeps(step)) != 0 {
				return false, nil
			}
		}
	}
	if record == nil {
		record = &StepRecord{ID: stepID}
		r.state.Steps[stepID] = record
	}
	receipt := fmt.Sprintf("external step %s verified as done by the operator", stepID)
	if url != "" {
		receipt = fmt.Sprintf("%s: %s", receipt, url)
	}
	if note != "" {
		receipt = fmt.Sprintf("%s (note: %s)", receipt, note)
	}
	for _, existing := range record.Receipts {
		if existing == receipt && record.Status == StatusDone {
			return true, nil
		}
	}
	record.Status = StatusDone
	record.Error = ""
	now := time.Now().UTC()
	record.EndedAt = &now
	record.Receipts = append(record.Receipts, receipt)
	return true, nil
}

// MarkExternalDone acknowledges a step in the plan of the saved version.
// It returns an error when the prerequisites require further action.
func MarkExternalDone(state *State, stepID, url, note string) error {
	steps, err := AllSteps(&state.Versions)
	if err != nil {
		return err
	}
	applied, err := NewReconciler(steps, state, nil).MarkExternalDone(stepID, url, note)
	if err == nil && !applied {
		return fmt.Errorf("cannot acknowledge %s until its prerequisites are Done", stepID)
	}
	return err
}
