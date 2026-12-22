package branchingorchestrator

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/openshift/ci-tools/pkg/api/ocplifecycle"
)

// bootstrapFollowupNote is the review note the post:bootstrap PR message
// carries: the generated baseline historically needed manual follow-ups.
const bootstrapFollowupNote = `
Manual follow-ups historically needed after this generated baseline:
- Carry job customizations over from the master/main jobs (the 5.1-cut precedent carried variants manually).
- Verify the release inputs.
- Check the non-x86 RHEL 8 NFV repo paths for omission.
`

// fastForwardNote is the review note the post:fast-forward-config PR
// message carries about the obsolete legacy fast-forward periodic.
const fastForwardNote = `
The legacy periodic-openshift-release-fast-forward job is obsolete (repo-brancher-controller performs continuous forwarding with a broader ignore list) and is flagged for separate decommissioning.
`

// futureTargetVersion returns the {F+1}.0 Jira target version of the new
// stanzas, e.g. 5.4.0 for F=5.3.
func futureTargetVersion(future string) (string, error) {
	majorMinor, err := ocplifecycle.ParseMajorMinor(future)
	if err != nil {
		return "", fmt.Errorf("failed to parse future version %s: %w", future, err)
	}
	return majorMinor.GetFutureVersion() + ".0", nil
}

// postPublishStepIDs lists the post-branching publish step IDs, in plan
// order; they gate which post steps count as implemented.
var postPublishStepIDs = []string{
	"post:jira-validation",
	"post:merge-blockers-config",
	"post:fast-forward-config",
	"post:auto-config-brancher-config",
	"post:image-mappings",
	"post:bootstrap",
}

// postStep implements a post-branching publish step. Its changes come from
// surgical edits of the hand-maintained release repo files and/or from
// generate commands (post:bootstrap); after validation they are published
// with prcreator, one PR per step, each from post-merge refreshed main.
type postStep struct {
	versions    *VersionSet
	releaseRepo string
	tools       map[string]string
	publish     PublishOptions
	baseSHA     string
	confirm     bool
	// input declares required scripts and surgical edits of the step.
	input stepPreparation
	// generate returns the generate commands of the step on top of the
	// edits; nil when the step is edit-only.
	generate func(s *postStep) ([]Command, error)
	// messageNote is appended to the PR message, e.g. the review notes of
	// post:bootstrap.
	messageNote string
	// alreadyApplied reports whether the step's post-application state is
	// present on the workspace; nil counts as not applied.
	alreadyApplied func(s *postStep) (bool, error)
	// validateOutput verifies the artifacts the generate commands must
	// have produced, after the commands ran and before publishing; nil
	// means the step has no output inventory.
	validateOutput func(s *postStep) error
}

// preparation returns the post step's required scripts and edits.
func (s *postStep) preparation() stepPreparation {
	return s.input
}

// Run returns the generate commands, run in the release repo checkout.
// Edit-only steps return no commands.
func (s *postStep) Run(step Step) ([]Command, error) {
	if s.confirm && step.ID == "post:image-mappings" {
		if err := validateBootstrapOutput(s); err != nil {
			return nil, fmt.Errorf("image mappings require a complete bootstrap on the generation base: %w", err)
		}
	}
	var commands []Command
	var err error
	if s.generate != nil {
		commands, err = s.generate(s)
		if err != nil {
			return nil, err
		}
		for i := range commands {
			commands[i].Dir = s.releaseRepo
		}
	}
	return commands, nil
}

// ValidateChanges checks the tree the edits and generate commands produced
// against the step's allowlist and the deletion rule: nothing may be
// deleted unless its path mentions the future release F. It then verifies
// the step's output inventory, so a generator that exited 0 without
// producing the expected artifacts fails the step before anything is
// published.
func (s *postStep) ValidateChanges(step Step, changes []Change) error {
	if err := ValidateChangedPaths(step.ID, s.versions.Future, changes); err != nil {
		return err
	}
	if s.validateOutput == nil {
		return nil
	}
	return s.validateOutput(s)
}

// AlreadyApplied reports whether the step's post-application state is
// present on the workspace, so GitHub reconciliation can confirm a
// repository-level no-op. Steps without a detector cannot be confirmed
// and count as not applied.
func (s *postStep) AlreadyApplied(ctx context.Context) (bool, error) {
	if s.alreadyApplied == nil {
		return false, nil
	}
	return s.alreadyApplied(s)
}

// PendingChanges returns the workspace changes the step would publish, so
// the executor can skip prcreator when a rerun produced no changes.
func (s *postStep) PendingChanges() ([]Change, error) {
	return WorkspaceChanges(s.releaseRepo)
}

// PublishCommands returns the prcreator command that publishes the
// validated changes as the step's PR, with the review notes of the step
// appended to the message.
func (s *postStep) PublishCommands(step Step, changes []Change) ([]Command, error) {
	message := PRMessage(PhasePost, s.versions, s.baseSHA, changes)
	message += s.messageNote
	command := prcreatorCommand(s.tools["prcreator"], step, message, s.publish)
	command.Dir = s.releaseRepo
	return []Command{command}, nil
}

// newPostSteps returns the implementations of the post-branching publish
// steps for the given options and resolved tools, keyed by step ID.
func newPostSteps(opts StepOptions, tools map[string]string) (map[string]StepRunner, error) {
	futureTarget, err := futureTargetVersion(opts.Versions.Future)
	if err != nil {
		return nil, err
	}
	next, future := opts.Versions.Next, opts.Versions.Future
	jiraEdit := func(path string) ([]EditReceipt, error) {
		return ApplyFileEdits(path, jiraValidationConfigEditor{next: next, future: future, futureTarget: futureTarget}.Edit)
	}
	mergeBlockersEdit := func(path string) ([]EditReceipt, error) {
		return ApplyFileEdits(path, postPeriodicsFutureEditor{job: "periodic-openshift-release-merge-blockers", next: next, future: future}.Edit)
	}
	fastForwardEdit := func(path string) ([]EditReceipt, error) {
		return applyRepoBrancherPostEdits(path, next, future)
	}
	autoConfigBrancherEdit := func(path string) ([]EditReceipt, error) {
		return ApplyFileEdits(path, postPeriodicsFutureEditor{job: "periodic-prow-auto-config-brancher", next: next, future: future}.Edit)
	}
	imageMappingsEdit := func(path string) ([]EditReceipt, error) {
		return ApplyFileEdits(path, imageMappingsConfigEditor{next: next, future: future}.Edit)
	}
	postStepFor := func(edits []fileEdit, generate func(*postStep) ([]Command, error), messageNote string) *postStep {
		return &postStep{
			versions:    opts.Versions,
			releaseRepo: opts.ReleaseRepo,
			tools:       tools,
			publish:     opts.Publish,
			baseSHA:     opts.BaseSHA,
			confirm:     opts.Confirm,
			input:       stepPreparation{repo: opts.ReleaseRepo, edits: edits},
			generate:    generate,
			messageNote: messageNote,
		}
	}
	jiraValidation := postStepFor([]fileEdit{{path: jiraLifecycleConfigPath, apply: jiraEdit}}, nil, "")
	jiraValidation.alreadyApplied = jiraValidationApplied
	mergeBlockers := postStepFor([]fileEdit{{path: infraPeriodicsPath, apply: mergeBlockersEdit}}, nil, "")
	mergeBlockers.alreadyApplied = mergeBlockersApplied
	fastForward := postStepFor([]fileEdit{{path: repoBrancherManifestPath, apply: fastForwardEdit}}, nil, fastForwardNote)
	fastForward.alreadyApplied = fastForwardApplied
	autoConfigBrancher := postStepFor([]fileEdit{{path: infraPeriodicsPath, apply: autoConfigBrancherEdit}}, nil, "")
	autoConfigBrancher.alreadyApplied = autoConfigBrancherApplied
	imageMappings := postStepFor([]fileEdit{{path: imageMirroringConfigPath, apply: imageMappingsEdit}}, postImageMappingsGenerate, "")
	imageMappings.alreadyApplied = imageMappingsApplied
	imageMappings.validateOutput = validateImageMappingsOutput
	bootstrap := postStepFor(nil, postBootstrapGenerate, bootstrapFollowupNote)
	bootstrap.input.scripts = []string{privateMultiJobsScript}
	bootstrap.alreadyApplied = bootstrapApplied
	bootstrap.validateOutput = validateBootstrapOutput
	return map[string]StepRunner{
		"post:jira-validation":             jiraValidation,
		"post:merge-blockers-config":       mergeBlockers,
		"post:fast-forward-config":         fastForward,
		"post:auto-config-brancher-config": autoConfigBrancher,
		"post:image-mappings":              imageMappings,
		"post:bootstrap":                   bootstrap,
	}, nil
}

// postImageMappingsGenerate returns the promoted-image-governor command
// regenerating the mapping files from the edited image mirroring config
// (same args as the cut phase).
func postImageMappingsGenerate(s *postStep) ([]Command, error) {
	r := s.releaseRepo
	return []Command{
		{
			Path: s.tools["promoted-image-governor"],
			Args: []string{
				"--ci-operator-config-path", filepath.Join(r, "ci-operator", "config"),
				"--release-controller-mirror-config-dir", filepath.Join(r, "core-services", "release-controller", "_releases"),
				"--openshift-mapping-dir", filepath.Join(r, "core-services", "image-mirroring", "openshift"),
				"--openshift-mapping-config", filepath.Join(r, "core-services", "image-mirroring", "openshift", "_config.yaml"),
			},
		},
	}, nil
}

// postBootstrapGenerate returns the commands of post:bootstrap: they
// generate the {F} public configs from the {N} development tip
// (config-brancher without --bump-release and with --skip-periodics, since
// the payload periodics are handled separately), mirror them to
// openshift-priv, generate the {F} RPM repo files and regenerate the jobs,
// reproducing the historical "POST-BRANCHING step 6" PR. The {F} image
// mapping files are NOT regenerated here; promoted-image-governor runs in
// post:image-mappings.
func postBootstrapGenerate(s *postStep) ([]Command, error) {
	r := s.releaseRepo
	next, future := s.versions.Next, s.versions.Future
	commands := []Command{
		{
			Path: s.tools["config-brancher"],
			Args: []string{
				"--config-dir", filepath.Join(r, "ci-operator", "config"),
				"--current-release", next,
				"--future-release", future,
				"--skip-periodics",
				"--confirm",
			},
		},
		{
			Path: s.tools["ci-operator-config-mirror"],
			Args: []string{
				"--config-dir", filepath.Join(r, "ci-operator", "config"),
				"--to-org", "openshift-priv",
				"--only-org", "openshift",
				"--whitelist-file", filepath.Join(r, "core-services", "openshift-priv", "_whitelist.yaml"),
			},
		},
		Command{
			Path: s.tools["rpm-deps-mirroring-services"],
			Args: []string{"--current-release", next, "--release-repo", r},
		}.TolerateExisting(existingFileRegexp),
	}
	return appendJobRegen(commands, s.tools, r)
}

// jiraValidationConfigEditor adds the openshift-{F} and release-{F}
// validation stanzas to the top-level default: map of the Jira lifecycle
// config, reproducing the historical "Configure Jira validation for
// OpenShift {F} branches" PR: each stanza is modeled on the newest
// existing pair and placed right after the {N} stanza of the same branch
// family, keeping the file's ordering. Stanzas that already exist are
// left alone, so a resumed run is a no-op.
type jiraValidationConfigEditor struct {
	next         string
	future       string
	futureTarget string
}

// Edit applies the two stanza insertions. The stanza-existence check is
// anchored to the exact indent of a default-child key, so a nested
// override of the same name elsewhere in the file never suppresses the
// missing default entry.
func (e jiraValidationConfigEditor) Edit(editor *LineEditor) error {
	for _, branch := range []string{"openshift", "release"} {
		key := fmt.Sprintf("  %s-%s:", branch, e.future)
		if _, err := editor.ChildStanza(`^default:$`, fmt.Sprintf("^%s$", regexp.QuoteMeta(key))); err == nil {
			continue
		}
		anchor, err := editor.FindLine(fmt.Sprintf("^  %s-%s:$", regexp.QuoteMeta(branch), regexp.QuoteMeta(e.next)))
		if err != nil {
			return err
		}
		// The stanza ends at the next sibling or top-level key line.
		end := len(editor.lines)
		for _, index := range editor.Matching(`^(?:[^ ]|  [^ ])`) {
			if index > anchor {
				end = index
				break
			}
		}
		editor.InsertAt(end, fmt.Sprintf("default.%s-%s", branch, e.future), jiraValidationStanza(branch, e.future, e.futureTarget))
	}
	return nil
}

// jiraValidationStanza renders the 18-line validation stanza of one branch
// family, byte-for-byte like the newest existing pair of the config.
func jiraValidationStanza(branch, future, futureTarget string) []string {
	return []string{
		fmt.Sprintf("  %s-%s:", branch, future),
		"    dependent_bug_states:",
		"    - status: MODIFIED",
		"    - status: ON_QA",
		"    - status: VERIFIED",
		"    - status: RELEASE PENDING",
		"    - resolution: ERRATA",
		"      status: CLOSED",
		"    - resolution: CURRENT RELEASE",
		"      status: CLOSED",
		"    - resolution: DONE",
		"      status: CLOSED",
		"    - resolution: DONE-ERRATA",
		"      status: CLOSED",
		"    dependent_bug_target_versions:",
		fmt.Sprintf("    - %s", futureTarget),
		fmt.Sprintf("    target_version: %s.0", future),
		"    validate_by_default: true",
	}
}

// postPeriodicsFutureEditor advances the --future-release argument equal
// to {N} of one infra periodic job to {F}, reproducing the historical
// single-line bumps: sibling jobs (e.g. the *-5.0-to-4.23 fast-forward
// instance) and other entries of the stanza (e.g. the 4.x merge-blockers
// lines) stay byte-for-byte.
type postPeriodicsFutureEditor struct {
	job    string
	next   string
	future string
}

// Edit applies the bump, bounded to the job stanza. The pattern also
// matches the future release's value, so a resumed run that already
// applied the edit succeeds without changing anything.
func (e postPeriodicsFutureEditor) Edit(editor *LineEditor) error {
	stanza, err := editor.JobStanza(fmt.Sprintf(`^  name: %s$`, regexp.QuoteMeta(e.job)))
	if err != nil {
		return err
	}
	pattern := fmt.Sprintf(`^      - --future-release=(%s|%s)$`, regexp.QuoteMeta(e.next), regexp.QuoteMeta(e.future))
	replacer := lineReplacer{old: fmt.Sprintf("--future-release=%s", e.next), new: fmt.Sprintf("--future-release=%s", e.future)}
	return editor.Replace(LineMatcher{Range: stanza, Pattern: pattern, Context: fmt.Sprintf("%s future-release", e.job)}, 1, replacer.transform)
}

// applyRepoBrancherPostEdits appends the future release to the forward
// target lists of both families of the default_branch embedded config of
// the repo-brancher-controller manifest, reproducing the historical
// "Fast-forward future OpenShift {F} release branches" PR: the {N} entry
// stays, configs_promoting_to and the release_branches section are not
// touched. An already appended target makes the edit a no-op.
func applyRepoBrancherPostEdits(path, next, future string) ([]EditReceipt, error) {
	edits := []embeddedScalarEdit{
		{
			old:      fmt.Sprintf("targets:\n    - %q\n    ignore:", next),
			new:      fmt.Sprintf("targets:\n    - %q\n    - %q\n    ignore:", next, future),
			expected: 1,
			bound:    "release_branches:",
			context:  "family release forward targets",
		},
		{
			old:      fmt.Sprintf("targets:\n    - %q\n    only:", next),
			new:      fmt.Sprintf("targets:\n    - %q\n    - %q\n    only:", next, future),
			expected: 1,
			bound:    "release_branches:",
			context:  "family openshift forward targets",
		},
	}
	return applyEmbeddedScalarFile(path, edits)
}

// imageMappingsConfigEditor adds the versioned {F} Quay mirror mapping
// sections to the image mirroring config, reproducing the historical "Add
// versioned {F} Quay mirror mappings" PR: the plain {F} family plus the
// sriov, metallb, ptp and scos ones, each with the {F} and {F}.0 tags and
// no latest, inserted right after the corresponding {N} section. Sections
// that already exist are left alone, so a resumed run is a no-op.
type imageMappingsConfigEditor struct {
	next   string
	future string
}

// Edit applies the section insertions.
func (e imageMappingsConfigEditor) Edit(editor *LineEditor) error {
	families, err := imageMirrorFamilies(editor)
	if err != nil {
		return err
	}
	known := sets.New[string]()
	for _, family := range families {
		known.Insert(family.key)
	}
	for _, key := range []string{e.future, "sriov-" + e.future, "metallb-" + e.future, "ptp-" + e.future, "scos-" + e.future} {
		if known.Has(key) {
			continue
		}
		anchor := strings.TrimSuffix(key, e.future) + e.next
		stanza, err := imageMirrorFamilyStanza(editor, anchor)
		if err != nil {
			return err
		}
		editor.InsertAt(stanza.To, fmt.Sprintf("images.%s", key), []string{
			fmt.Sprintf("  %q:", key),
			fmt.Sprintf("  - %q", e.future),
			fmt.Sprintf("  - %q", e.future+".0"),
		})
	}
	return nil
}

// jiraValidationApplied reports whether both the openshift-{F} and
// release-{F} validation stanzas exist in the default map of the Jira
// lifecycle config, anchored to the default stanza so a nested override
// elsewhere does not count.
func jiraValidationApplied(s *postStep) (bool, error) {
	path := filepath.Join(s.releaseRepo, jiraLifecycleConfigPath)
	content, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, fmt.Errorf("failed to read %s: %w", path, err)
	}
	editor := NewLineEditor(path, string(content))
	for _, branch := range []string{"openshift", "release"} {
		if _, err := editor.ChildStanza(`^default:$`, fmt.Sprintf(`^  %s-%s:$`, branch, regexp.QuoteMeta(s.versions.Future))); err != nil {
			return false, nil
		}
	}
	return true, nil
}

// mergeBlockersApplied reports whether the merge-blockers periodic runs
// with --future-release={F}.
func mergeBlockersApplied(s *postStep) (bool, error) {
	return periodicArgumentAt(filepath.Join(s.releaseRepo, infraPeriodicsPath), "periodic-openshift-release-merge-blockers", "--future-release="+s.versions.Future)
}

// fastForwardApplied reports whether both forward target lists of the
// repo-brancher-controller contain {F}, the applied state of the
// post:fast-forward-config step. The legacy fast-forward periodic is
// obsolete and deliberately not consulted.
func fastForwardApplied(s *postStep) (bool, error) {
	return repoBrancherForwardTargetsContain(filepath.Join(s.releaseRepo, repoBrancherManifestPath), s.versions.Future)
}

// autoConfigBrancherApplied reports whether the auto-config-brancher
// periodic runs with --future-release={F}.
func autoConfigBrancherApplied(s *postStep) (bool, error) {
	return periodicArgumentAt(filepath.Join(s.releaseRepo, infraPeriodicsPath), "periodic-prow-auto-config-brancher", "--future-release="+s.versions.Future)
}

// imageMappingsApplied reports whether the config and mapping inventory for {F} is complete.
func imageMappingsApplied(s *postStep) (bool, error) {
	missing, err := missingImageMappings(s)
	return len(missing) == 0 && err == nil, err
}

// missingImageMappings checks each versioned config section and its mapping file.
// The governor only writes files for families with promotion targets, so the
// SCOS file may be absent even when its config section exists.
func missingImageMappings(s *postStep) ([]string, error) {
	path := filepath.Join(s.releaseRepo, imageMirroringConfigPath)
	content, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return []string{imageMirroringConfigPath}, nil
		}
		return nil, fmt.Errorf("failed to read %s: %w", path, err)
	}
	editor := NewLineEditor(path, string(content))
	families, err := imageMirrorFamilies(editor)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	known := sets.New[string]()
	for _, family := range families {
		known.Insert(family.key)
	}
	var missing []string
	future := s.versions.Future
	for _, key := range imageMappingsFamilyKeys(future) {
		if !known.Has(key) {
			missing = append(missing, "_config.yaml images."+key)
		}
		name := "mapping_origin_" + strings.ReplaceAll(key, ".", "_")
		info, err := os.Lstat(filepath.Join(filepath.Dir(path), name))
		if os.IsNotExist(err) && key == "scos-"+future {
			continue
		}
		if err != nil && !os.IsNotExist(err) {
			return nil, fmt.Errorf("inspect mapping file %s: %w", name, err)
		}
		if os.IsNotExist(err) || !info.Mode().IsRegular() {
			missing = append(missing, name)
		}
	}
	return missing, nil
}

// imageMappingsFamilyKeys returns the image family keys the post:image-
// mappings step maintains for the given future release.
func imageMappingsFamilyKeys(future string) []string {
	return []string{future, "sriov-" + future, "metallb-" + future, "ptp-" + future, "scos-" + future}
}

// validateImageMappingsOutput rejects an incomplete versioned mapping inventory.
func validateImageMappingsOutput(s *postStep) error {
	missing, err := missingImageMappings(s)
	if err != nil {
		return err
	}
	if len(missing) > 0 {
		return fmt.Errorf("incomplete %s image mappings inventory:\n  %s", s.versions.Future, strings.Join(missing, "\n  "))
	}
	return nil
}

// bootstrapApplied reports whether all bootstrap artifact groups exist.
func bootstrapApplied(s *postStep) (bool, error) {
	missing, err := missingBootstrapInventory(s)
	return len(missing) == 0 && err == nil, err
}

// validateBootstrapOutput rejects a bootstrap missing any artifact group.
func validateBootstrapOutput(s *postStep) error {
	missing, err := missingBootstrapInventory(s)
	if err != nil {
		return err
	}
	if len(missing) > 0 {
		return fmt.Errorf("missing bootstrap artifacts for %s: %s", s.versions.Future, strings.Join(missing, ", "))
	}
	return nil
}

// missingBootstrapInventory identifies absent configs, jobs and RPM repos for {F}.
func missingBootstrapInventory(s *postStep) ([]string, error) {
	future := s.versions.Future
	var missing []string
	for _, group := range []struct {
		name    string
		pattern string
	}{
		{"ci-operator configs", "ci-operator/config/*/*/*-release-" + future + ".yaml"},
		{"generated jobs", "ci-operator/jobs/*/*/*-release-" + future + "-*.yaml"},
		{"_repos RPM repo files", "core-services/release-controller/_repos/ocp-" + future + "-*.repo"},
	} {
		matches, err := filepath.Glob(filepath.Join(s.releaseRepo, group.pattern))
		if err != nil {
			return nil, fmt.Errorf("look for bootstrap %s: %w", group.name, err)
		}
		if len(matches) == 0 {
			missing = append(missing, group.name)
		}
	}
	return missing, nil
}
