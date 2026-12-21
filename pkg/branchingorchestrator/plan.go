package branchingorchestrator

import (
	"fmt"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/util/sets"
)

// Phase identifies one stage of the branching process.
type Phase string

const (
	PhasePre  Phase = "pre"
	PhaseCut  Phase = "cut"
	PhasePost Phase = "post"
)

// StepKind classifies what executing a step entails.
type StepKind string

const (
	// KindPublish creates or updates a PR via prcreator. Publish steps
	// generate their changes first, then publish.
	KindPublish StepKind = "publish"
	// KindExternal is a privileged action (e.g. triggering a Prow job,
	// cluster operations). Always gated.
	KindExternal StepKind = "external"
	// KindManual is a checklist item confirmed by the operator. Output
	// only, never executed.
	KindManual StepKind = "manual"
)

// Gate is an execution gate on top of --confirm.
type Gate string

const (
	// GateHumanMerge waits for a human to merge a PR.
	GateHumanMerge Gate = "human-merge"
	// GateExternalAuth requires separate authorization even with --confirm.
	GateExternalAuth Gate = "external-auth"
)

// Step models a single unit of branching work.
type Step struct {
	// ID is a stable identifier, e.g. "cut:main-pr".
	ID string `json:"id"`
	// Phase is the phase the step belongs to.
	Phase Phase `json:"phase"`
	// Title is the PR title (template) for publish steps. It is the PR
	// identity: prcreator upserts PRs by title, so these must match the
	// historical titles exactly.
	Title string `json:"title"`
	// SourceBranch is the git branch a publish step pushes its changes to,
	// following prcreator semantics.
	SourceBranch string `json:"sourceBranch,omitempty"`
	// Description explains what the step does.
	Description string `json:"description"`
	// DependsOn lists IDs of steps this step depends on.
	DependsOn []string `json:"dependsOn,omitempty"`
	// Kind classifies how the step is executed.
	Kind StepKind `json:"kind"`
	// Gate is the additional execution gate, if any.
	Gate Gate `json:"gate,omitempty"`
}

// PlanFor returns the dependency-ordered steps for the given phase.
func PlanFor(phase Phase, versions *VersionSet) ([]Step, error) {
	steps, err := stepsForPhase(phase, versions)
	if err != nil {
		return nil, err
	}
	ordered, err := TopoSort(steps)
	if err != nil {
		return nil, fmt.Errorf("failed to order steps for phase %s: %w", phase, err)
	}
	return ordered, nil
}

// AllSteps returns the steps of all phases. It is used to validate
// cross-phase dependencies.
func AllSteps(versions *VersionSet) ([]Step, error) {
	var all []Step
	for _, phase := range []Phase{PhasePre, PhaseCut, PhasePost} {
		steps, err := stepsForPhase(phase, versions)
		if err != nil {
			return nil, err
		}
		all = append(all, steps...)
	}
	if err := ValidateDeps(all); err != nil {
		return nil, err
	}
	return all, nil
}

func stepsForPhase(phase Phase, versions *VersionSet) ([]Step, error) {
	var steps []Step
	switch phase {
	case PhasePre:
		steps = preSteps(versions)
	case PhaseCut:
		steps = cutSteps(versions)
	case PhasePost:
		steps = postSteps(versions)
	default:
		return nil, fmt.Errorf("unknown phase %q", phase)
	}
	for i := range steps {
		if steps[i].Kind != KindPublish || steps[i].SourceBranch != "" {
			continue
		}
		steps[i].SourceBranch = branchNameFromTitle(steps[i].Title)
	}
	return steps, nil
}

// branchNameFromTitle derives the git source branch name from a PR title
// exactly like pkg/github/prcreation does: lowercased, with spaces and
// colons replaced by dashes.
func branchNameFromTitle(title string) string {
	name := strings.ReplaceAll(strings.ToLower(title), " ", "-")
	name = strings.ReplaceAll(name, ":", "-")
	return name
}

func preSteps(v *VersionSet) []Step {
	return []Step{
		{
			ID:          "pre:configs-pr",
			Phase:       PhasePre,
			Title:       fmt.Sprintf("Pre branching %s -> %s", v.Current, v.Next),
			Description: "Rpm-deps, release-gating jobs and release-controller configs for the upcoming branch, as a single PR to openshift/release.",
			Kind:        KindPublish,
			Gate:        GateHumanMerge,
		},
	}
}

func cutSteps(v *VersionSet) []Step {
	return []Step{
		{
			ID:          "cut:readiness",
			Phase:       PhaseCut,
			Description: "Confirm the approved cut window and decide the PR #62895 disposition.",
			Kind:        KindManual,
		},
		{
			ID:    "cut:main-pr",
			Phase: PhaseCut,
			Title: fmt.Sprintf("Branch OpenShift %s and open development for %s", v.Current, v.Next),
			// Historical convention: the main branching PR lives on the
			// ocp-{C}-to-{N}-branching source branch.
			SourceBranch: fmt.Sprintf("ocp-%s-to-%s-branching", v.Current, v.Next),
			Description:  "Generate and publish the main branching PR to openshift/release.",
			DependsOn:    []string{"cut:readiness", "pre:configs-pr"},
			Kind:         KindPublish,
			Gate:         GateHumanMerge,
		},
		{
			ID:          "cut:image-mirrors-pr",
			Phase:       PhaseCut,
			Title:       fmt.Sprintf("Branching %s: move image mirror latest tags to %s", v.Current, v.Next),
			Description: "Publish the PR moving the image mirror latest tags to the next development release.",
			DependsOn:   []string{"cut:main-pr"},
			Kind:        KindPublish,
			Gate:        GateHumanMerge,
		},
		{
			ID:          "cut:merge-blockers",
			Phase:       PhaseCut,
			Description: "Trigger periodic-openshift-release-merge-blockers for the freshly cut branch.",
			DependsOn:   []string{"cut:main-pr"},
			Kind:        KindExternal,
			Gate:        GateExternalAuth,
		},
	}
}

func postSteps(v *VersionSet) []Step {
	return []Step{
		{
			ID:          "post:jira-validation",
			Phase:       PhasePost,
			Title:       fmt.Sprintf("Configure Jira validation for OpenShift %s branches", v.Future),
			Description: "Publish the Jira validation PR for the cut release.",
			DependsOn:   []string{"cut:image-mirrors-pr", "cut:merge-blockers"},
			Kind:        KindPublish,
			Gate:        GateHumanMerge,
		},
		{
			ID:          "post:merge-blockers-config",
			Phase:       PhasePost,
			Title:       fmt.Sprintf("POST-BRANCHING step 2 - Maintain OpenShift %s release merge blockers", v.Future),
			Description: "Publish the merge blockers configuration PR.",
			DependsOn:   []string{"post:jira-validation"},
			Kind:        KindPublish,
			Gate:        GateHumanMerge,
		},
		{
			ID:          "post:merge-blockers-trigger",
			Phase:       PhasePost,
			Description: "Trigger periodic-openshift-release-merge-blockers after the merge blockers config merges.",
			DependsOn:   []string{"post:merge-blockers-config"},
			Kind:        KindExternal,
			Gate:        GateExternalAuth,
		},
		{
			ID:          "post:fast-forward-config",
			Phase:       PhasePost,
			Title:       fmt.Sprintf("Fast-forward future OpenShift %s release branches", v.Future),
			Description: "Publish the fast forward configuration PR.",
			DependsOn:   []string{"post:merge-blockers-trigger"},
			Kind:        KindPublish,
			Gate:        GateHumanMerge,
		},
		{
			ID:          "post:auto-config-brancher-config",
			Phase:       PhasePost,
			Title:       fmt.Sprintf("Maintain OpenShift %s CI configuration automatically", v.Future),
			Description: "Publish the auto config brancher configuration PR.",
			DependsOn:   []string{"post:fast-forward-config"},
			Kind:        KindPublish,
			Gate:        GateHumanMerge,
		},
		{
			ID:          "post:bootstrap",
			Phase:       PhasePost,
			Title:       fmt.Sprintf("POST-BRANCHING step 6 - Bootstrap OpenShift %s CI configuration and jobs", v.Future),
			Description: fmt.Sprintf("Publish the big X.Y+2 bootstrap PR opening %s.", v.Future),
			DependsOn:   []string{"post:auto-config-brancher-config"},
			Kind:        KindPublish,
			Gate:        GateHumanMerge,
		},
		{
			ID:          "post:image-mappings",
			Phase:       PhasePost,
			Title:       fmt.Sprintf("Add versioned %s Quay mirror mappings", v.Future),
			Description: "Publish the image mappings PR.",
			DependsOn:   []string{"post:bootstrap"},
			Kind:        KindPublish,
			Gate:        GateHumanMerge,
		},
	}
}

// TopoSort returns the steps in dependency order and validates their
// dependencies. Dependencies referencing steps that are not part of the
// given set (e.g. cross-phase dependencies) are ignored for ordering but
// must exist in the overall plan; use ValidateDeps on the full plan to
// check that. An error is returned on duplicate IDs, missing intra-set
// dependencies or dependency cycles.
func TopoSort(steps []Step) ([]Step, error) {
	byID := map[string]*Step{}
	for i := range steps {
		step := &steps[i]
		if _, exists := byID[step.ID]; exists {
			return nil, fmt.Errorf("duplicate step ID %q", step.ID)
		}
		byID[step.ID] = step
	}

	// Only consider intra-set dependencies for ordering.
	deps := map[string]sets.Set[string]{}
	for i := range steps {
		step := &steps[i]
		set := sets.New[string]()
		for _, dep := range step.DependsOn {
			if _, inSet := byID[dep]; inSet {
				set.Insert(dep)
			}
		}
		deps[step.ID] = set
	}

	var ordered []Step
	emitted := sets.New[string]()
	remaining := sets.New[string]()
	for i := range steps {
		remaining.Insert(steps[i].ID)
	}
	for remaining.Len() > 0 {
		var ready []string
		for id := range remaining {
			if deps[id].Difference(emitted).Len() == 0 {
				ready = append(ready, id)
			}
		}
		if len(ready) == 0 {
			return nil, fmt.Errorf("dependency cycle detected among steps: %v", sets.List(remaining))
		}
		sort.Strings(ready)
		for _, id := range ready {
			ordered = append(ordered, *byID[id])
			emitted.Insert(id)
			remaining.Delete(id)
		}
	}
	return ordered, nil
}

// ValidateDeps checks that all dependencies of the given steps reference
// known step IDs and that the full set is free of cycles.
func ValidateDeps(steps []Step) error {
	byID := sets.New[string]()
	for i := range steps {
		if byID.Has(steps[i].ID) {
			return fmt.Errorf("duplicate step ID %q", steps[i].ID)
		}
		byID.Insert(steps[i].ID)
	}
	for i := range steps {
		for _, dep := range steps[i].DependsOn {
			if !byID.Has(dep) {
				return fmt.Errorf("step %q depends on unknown step %q", steps[i].ID, dep)
			}
		}
	}
	if _, err := TopoSort(steps); err != nil {
		return err
	}
	return nil
}
