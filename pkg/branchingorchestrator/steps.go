package branchingorchestrator

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	"k8s.io/apimachinery/pkg/util/sets"
)

// preparedStep declares the workspace inputs that must exist before execution.
type preparedStep interface {
	preparation() stepPreparation
}

// stepPreparation lists required scripts and file edits in application order.
type stepPreparation struct {
	repo    string
	scripts []string
	edits   []fileEdit
}

// check verifies every declared input before the runner prepares commands or applies edits.
func (p stepPreparation) check() error {
	paths := append([]string(nil), p.scripts...)
	for _, edit := range p.edits {
		paths = append(paths, edit.path)
	}
	for _, path := range paths {
		path = filepath.Join(p.repo, path)
		info, err := os.Stat(path)
		if os.IsNotExist(err) {
			return fmt.Errorf("missing prerequisite: %s", path)
		}
		if err != nil {
			return fmt.Errorf("cannot check prerequisite %s: %w", path, err)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("invalid prerequisite: %s is not a regular file", path)
		}
	}
	return nil
}

// PublishStepRunner is a step runner for a publish step: after its
// generate commands succeed (and only with --confirm), the workspace
// changes they produced are validated and the PR is published with
// prcreator. The executor handles the sequencing and the durable PR
// reference.
type PublishStepRunner interface {
	StepRunner
	// ValidateChanges checks the workspace tree the generate commands
	// produced; an error fails the step before anything is committed or
	// published.
	ValidateChanges(step Step, changes []Change) error
	// PublishCommands returns the prcreator command that publishes the
	// validated changes of the step.
	PublishCommands(step Step, changes []Change) ([]Command, error)
	// PendingChanges returns the workspace changes the step would
	// publish; an empty change set skips prcreator entirely.
	PendingChanges() ([]Change, error)
}

// ExternalOptions configures the external step implementations.
type ExternalOptions struct {
	// TriggerOverrides maps an external step ID to the command line that
	// triggers its Prow job, split on spaces, replacing the default
	// `bash hack/job.sh <job>` run in the release repo (hack/job.sh needs
	// a container engine).
	TriggerOverrides map[string]string
}

// StepOptions configures the step implementations of a phase.
type StepOptions struct {
	// Versions is the resolved version set of the release being cut.
	Versions *VersionSet
	// ReleaseRepo is the absolute path of the openshift/release checkout.
	ReleaseRepo string
	// Tools resolves the executables the steps invoke.
	Tools *ToolResolver
	// Confirm executes the steps; without it they are only printed, which
	// lets missing tools fall back to their bare names.
	Confirm bool
	// BaseSHA is the release repo base SHA recorded in the state, quoted
	// in the PR message.
	BaseSHA string
	// Publish configures the prcreator invocation.
	Publish PublishOptions
	// IncludeScos moves the latest tag of the scos-{C} image families in
	// the cut:image-mirrors-pr edit; without it they keep it, since the
	// separate OKD SCOS branching moves it later.
	IncludeScos bool
	// External configures the external step triggers.
	External ExternalOptions
}

// StepImplementations performs the pre-flight checks and returns the
// implementations of the ready steps it knows, keyed by step ID; steps
// without an implementation are absent and stay Pending. With --confirm it
// fails hard, before any command runs, when the GitHub App authentication
// of a publish step is incomplete or any tool is missing; in a dry run
// missing tools fall back to their bare names with a warning.
func StepImplementations(opts StepOptions, ready []Step) (map[string]StepRunner, error) {
	var implemented []Step
	for _, step := range ready {
		if implementedStep(step) {
			implemented = append(implemented, step)
		}
	}
	if len(implemented) == 0 {
		return map[string]StepRunner{}, nil
	}
	hasPublish := false
	for _, step := range implemented {
		if step.Kind == KindPublish {
			hasPublish = true
		}
	}
	if opts.Confirm && hasPublish {
		if err := opts.Publish.GitHub.Validate(); err != nil {
			return nil, err
		}
	}
	tools, err := resolveTools(opts.Tools, opts.Confirm, toolsForSteps(implemented))
	if err != nil {
		return nil, err
	}
	var postSteps map[string]StepRunner
	hasPost := false
	for _, step := range implemented {
		if step.Phase == PhasePost && step.Kind == KindPublish {
			hasPost = true
		}
	}
	if hasPost {
		postSteps, err = newPostSteps(opts, tools)
		if err != nil {
			return nil, err
		}
	}
	implementations := map[string]StepRunner{}
	for _, step := range implemented {
		switch step.ID {
		case "pre:configs-pr":
			implementations[step.ID] = &preStep{
				versions:    opts.Versions,
				releaseRepo: opts.ReleaseRepo,
				tools:       tools,
				publish:     opts.Publish,
				baseSHA:     opts.BaseSHA,
			}
		case "cut:main-pr":
			implementations[step.ID] = &cutMainStep{
				versions:    opts.Versions,
				releaseRepo: opts.ReleaseRepo,
				tools:       tools,
				publish:     opts.Publish,
				baseSHA:     opts.BaseSHA,
			}
		case "cut:image-mirrors-pr":
			implementations[step.ID] = &cutImageMirrorsStep{
				versions:    opts.Versions,
				releaseRepo: opts.ReleaseRepo,
				tools:       tools,
				publish:     opts.Publish,
				baseSHA:     opts.BaseSHA,
				includeScos: opts.IncludeScos,
			}
		default:
			if step.Phase == PhasePost && step.Kind == KindPublish {
				implementations[step.ID] = postSteps[step.ID]
			}
			if step.Kind == KindExternal && externalJobName(step.ID) != "" {
				implementations[step.ID] = newExternalStep(step.ID, opts)
			}
		}
	}
	return implementations, nil
}

// implementedStep reports whether the step has an implementation.
func implementedStep(step Step) bool {
	if step.Phase == PhasePre && step.ID == "pre:configs-pr" {
		return true
	}
	if step.Phase == PhaseCut && (step.ID == "cut:main-pr" || step.ID == "cut:image-mirrors-pr") {
		return true
	}
	if step.Phase == PhasePost && step.Kind == KindPublish && sets.New[string](postPublishStepIDs...).Has(step.ID) {
		return true
	}
	return step.Kind == KindExternal && externalJobName(step.ID) != ""
}

// MarkManualDone marks a manual checklist step as completed by the
// operator, recording a receipt. It is the --mark-done handling: manual
// steps are never executed, so this is the only way they become Done and
// unblock their dependents. The record is created when absent, so a
// manual step can be completed before the phase ever ran. A step that is
// already Done is a no-op; a step in an engine-owned state (Running,
// WaitingMerge, WaitingExternalVerification) cannot be marked this way.
func MarkManualDone(state *State, stepID string) error {
	record, ok := state.Steps[stepID]
	if !ok {
		record = &StepRecord{ID: stepID, Status: StatusPending}
		state.Steps[stepID] = record
	}
	switch record.Status {
	case StatusDone:
		return nil
	case StatusRunning, StatusWaitingMerge, StatusWaitingExternalVerification:
		return fmt.Errorf("step %q is %s, only a Pending or Failed manual step can be marked done", stepID, record.Status)
	}
	record.Status = StatusDone
	now := time.Now().UTC()
	record.EndedAt = &now
	record.Receipts = append(record.Receipts, fmt.Sprintf("manual step %s completed by the operator", stepID))
	return nil
}

// toolsForSteps returns the sorted union of the tool names the given
// steps invoke.
func toolsForSteps(steps []Step) []string {
	names := sets.New[string]()
	for _, step := range steps {
		switch step.ID {
		case "pre:configs-pr":
			names.Insert(prePhaseTools...)
		case "cut:main-pr":
			names.Insert(cutMainStepTools...)
		case "cut:image-mirrors-pr":
			names.Insert(cutImageMirrorsStepTools...)
		case "post:jira-validation", "post:merge-blockers-config", "post:fast-forward-config", "post:auto-config-brancher-config":
			names.Insert(postEditStepTools...)
		case "post:image-mappings":
			names.Insert(postImageMappingsStepTools...)
		case "post:bootstrap":
			names.Insert(postBootstrapStepTools...)
		}
	}
	return sets.List(names)
}
