package branchingorchestrator

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// existingFileRegexp matches the rerun tolerance errors of the bumper-style
// tools (pkg/branchcuts/bumper reports "file X already exists"), so a
// resumed run does not fail on work a previous run already did.
const existingFileRegexp = `^file .+ already exists$`

// releaseControllersInitPath is the generator config carrying the
// hardcoded release list the pre phase extends, relative to the release
// repo root.
const releaseControllersInitPath = "hack/generators/release-controllers/config/__init__.py"

// releaseControllersScript and privateMultiJobsScript are Python generator
// inputs relative to the release repo root.
const (
	releaseControllersScript = "./hack/generators/release-controllers/generate-release-controllers.py"
	privateMultiJobsScript   = "hack/generators/private-multi-jobs/generate.py"
)

// releasesAddBlockComment anchors the hardcoded releases block of the
// generator config: releases listed there get their release-controller
// resources generated before their periodics exist.
const releasesAddBlockComment = "Hardcoded releases to generate resources before periodics are established"

// preStep implements the pre:configs-pr step. Its generate commands create
// the RPM repo files, release-gating ci-operator configs and jobs and the
// release-controller _releases configs for the upcoming branch (N) in the
// local release repo checkout; publication then upserts the single
// "Pre branching {C} -> {N}" PR.
type preStep struct {
	versions    *VersionSet
	releaseRepo string
	tools       map[string]string
	publish     PublishOptions
	baseSHA     string
}

// preparation declares the pre-phase generator scripts and release list edit.
func (s *preStep) preparation() stepPreparation {
	return stepPreparation{
		repo:    s.releaseRepo,
		scripts: []string{releaseControllersScript, privateMultiJobsScript},
		edits:   []fileEdit{{path: releaseControllersInitPath, apply: s.applyReleaseListEdit}},
	}
}

// applyReleaseListEdit adds the upcoming release to the generator config.
func (s *preStep) applyReleaseListEdit(path string) ([]EditReceipt, error) {
	return applyReleasesAddEdit(path, s.versions.Next)
}

// Run returns the eight generate commands of the pre phase, mirroring
// the release repo Makefile / auto-config-brancher
// invocation patterns. All commands run in the release repo checkout; the
// first three tolerate reruns that report an already existing file.
func (s *preStep) Run(step Step) ([]Command, error) {
	r := s.releaseRepo
	commands := []Command{
		Command{
			Path: s.tools["rpm-deps-mirroring-services"],
			Args: []string{"--current-release", s.versions.Current, "--release-repo", r},
		}.TolerateExisting(existingFileRegexp),
		Command{
			Path: s.tools["generated-release-gating-jobs"],
			Args: []string{"--current-release", s.versions.Current, "--release-repo", r, "--file-finder", "signal", "--interval", "168"},
		}.TolerateExisting(existingFileRegexp),
		Command{
			Path: s.tools["release-controller-config-manager"],
			Args: []string{"--current-release", s.versions.Current, "--release-repo", r},
		}.TolerateExisting(existingFileRegexp),
		{
			Path: s.tools["python3"],
			Args: []string{releaseControllersScript, "."},
		},
	}
	commands, err := appendJobRegen(commands, s.tools, r)
	if err != nil {
		return nil, err
	}
	for i := range commands {
		commands[i].Dir = r
	}
	return commands, nil
}

// ValidateChanges checks the tree the generate commands produced against
// the pre:configs-pr allowlist and the deletion rule: nothing is published
// when a path is outside the allowlist or an old-version file was deleted.
// It then verifies the expected output inventory for {N} exists, so a
// generator that exited 0 without producing the expected artifacts fails
// the step before anything is published.
func (s *preStep) ValidateChanges(step Step, changes []Change) error {
	if err := ValidateChangedPaths(step.ID, s.versions.Next, changes); err != nil {
		return err
	}
	return validatePreInventory(s.releaseRepo, s.versions.Next)
}

// AlreadyApplied reports whether the pre-phase output for {N} is already
// present on the workspace: {N} is in the hardcoded release list and the
// same complete inventory required after generation is present.
func (s *preStep) AlreadyApplied(ctx context.Context) (bool, error) {
	next := s.versions.Next
	present, err := releasesAddPresent(filepath.Join(s.releaseRepo, releaseControllersInitPath), next)
	if err != nil || !present {
		return false, err
	}
	missing, err := missingPreInventory(s.releaseRepo, next)
	return len(missing) == 0 && err == nil, err
}

// PendingChanges returns the workspace changes the step would publish, so
// the executor can skip prcreator when a rerun produced no changes.
func (s *preStep) PendingChanges() ([]Change, error) {
	return WorkspaceChanges(s.releaseRepo)
}

// PublishCommands returns the prcreator command that publishes the step's
// validated changes as the "Pre branching {C} -> {N}" PR. The message
// summarizes the changed files per top-level directory at this point, so it
// reflects exactly what is being committed and pushed.
func (s *preStep) PublishCommands(step Step, changes []Change) ([]Command, error) {
	message := PRMessage(PhasePre, s.versions, s.baseSHA, changes)
	command := prcreatorCommand(s.tools["prcreator"], step, message, s.publish)
	command.Dir = s.releaseRepo
	return []Command{command}, nil
}

// applyReleasesAddEdit inserts releases.add('{N}') into the hardcoded
// releases block of the release-controllers generator config, reproducing
// the historical pre-branching PRs: the block is anchored by its comment
// line and the insertion lands after its last releases.add entry, with the
// same indentation. A rerun whose entry is already present changes
// nothing; a config without the block, or with an ambiguous one, is an
// error and leaves the file untouched.
func applyReleasesAddEdit(path, next string) ([]EditReceipt, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read %s: %w", path, err)
	}
	lines := strings.Split(string(content), "\n")
	anchors := []int{}
	for i, line := range lines {
		if strings.Contains(line, releasesAddBlockComment) {
			anchors = append(anchors, i)
		}
	}
	if len(anchors) != 1 {
		return nil, fmt.Errorf("%s: %d lines mention %q, expected exactly one hardcoded releases block", path, len(anchors), releasesAddBlockComment)
	}
	last, present, err := scanReleasesAddBlock(lines, anchors[0], next)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if present {
		return nil, nil
	}
	indent := lines[last][:len(lines[last])-len(strings.TrimLeft(lines[last], " \t"))]
	inserted := fmt.Sprintf("%sreleases.add('%s')", indent, next)
	updated := make([]string, 0, len(lines)+1)
	updated = append(updated, lines[:last+1]...)
	updated = append(updated, inserted)
	updated = append(updated, lines[last+1:]...)
	if err := writeFileAtomic(path, []byte(strings.Join(updated, "\n")), 0644); err != nil {
		return nil, err
	}
	return []EditReceipt{{File: path, Context: "hardcoded releases", New: inserted}}, nil
}

// releasesAddPresent reports whether the hardcoded releases block of the
// generator config already lists the given release. A missing file counts
// as not present, so detection stays a plain false instead of an error.
func releasesAddPresent(path, next string) (bool, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, fmt.Errorf("failed to read %s: %w", path, err)
	}
	lines := strings.Split(string(content), "\n")
	anchor := -1
	for i, line := range lines {
		if strings.Contains(line, releasesAddBlockComment) {
			anchor = i
			break
		}
	}
	if anchor < 0 {
		return false, nil
	}
	_, present, err := scanReleasesAddBlock(lines, anchor, next)
	if err != nil {
		return false, nil
	}
	return present, nil
}

// scanReleasesAddBlock walks the hardcoded releases block starting after
// the anchor line: it spans the comment and releases.add lines up to the
// first blank line or a line that is neither. It returns the index of the
// last releases.add entry of the block and whether the block already
// lists the given release.
func scanReleasesAddBlock(lines []string, anchor int, next string) (last int, present bool, err error) {
	last = -1
	for i := anchor + 1; i < len(lines); i++ {
		line := strings.TrimSpace(lines[i])
		if strings.HasPrefix(line, "#") {
			continue
		}
		if strings.Contains(line, "releases.add(") {
			last = i
			if strings.Contains(line, fmt.Sprintf("releases.add('%s')", next)) {
				present = true
			}
			continue
		}
		break
	}
	if last < 0 {
		return -1, false, fmt.Errorf("the hardcoded releases block has no releases.add entry")
	}
	return last, present, nil
}

// preInventoryGlobs lists the artifacts the pre-phase generators must
// produce for {N}, as glob patterns relative to the release repo root.
// The SCOS _releases configs are pinned as exact file names because they
// only exist in the four art/art-arm64/ci/ci-arm64 variants.
func preInventoryGlobs(next string) map[string]string {
	releases := filepath.Join("core-services", "release-controller", "_releases")
	return map[string]string{
		"ocp _releases configs":              filepath.Join(releases, "release-ocp-"+next+"*.json"),
		"priv ocp _releases configs":         filepath.Join(releases, "priv", "release-ocp-"+next+"*.json"),
		"scos _releases art config":          filepath.Join(releases, "release-okd-scos-"+next+"-art.json"),
		"scos _releases art-arm64 config":    filepath.Join(releases, "release-okd-scos-"+next+"-art-arm64.json"),
		"scos _releases ci config":           filepath.Join(releases, "release-okd-scos-"+next+"-ci.json"),
		"scos _releases ci-arm64 config":     filepath.Join(releases, "release-okd-scos-"+next+"-ci-arm64.json"),
		"_repos RPM repo files":              filepath.Join("core-services", "release-controller", "_repos", "ocp-"+next+"-*.repo"),
		"build-cluster RPM mirror manifests": filepath.Join("clusters", "build-clusters", "*", "release-controller", "rpms-ocp-"+next+".yaml"),
	}
}

// validatePreInventory asserts the expected pre-phase artifacts for {N}
// exist on the workspace. Missing artifacts fail the step with the missing
// list, even when every generator exited 0: a silently incomplete
// generation must not be published.
func validatePreInventory(repo, next string) error {
	missing, err := missingPreInventory(repo, next)
	if err != nil {
		return err
	}
	if len(missing) > 0 {
		return fmt.Errorf("missing expected pre-phase artifacts for %s even though the generators exited 0:\n  %s", next, strings.Join(missing, "\n  "))
	}
	return nil
}

func missingPreInventory(repo, next string) ([]string, error) {
	missing := []string{}
	for what, pattern := range preInventoryGlobs(next) {
		found, err := filepath.Glob(filepath.Join(repo, pattern))
		if err != nil {
			return nil, fmt.Errorf("failed to look for %s under %s: %w", what, pattern, err)
		}
		if len(found) == 0 {
			missing = append(missing, fmt.Sprintf("%s (%s)", what, pattern))
		}
	}
	gating, err := missingGatingInventory(repo, next)
	if err != nil {
		return nil, err
	}
	missing = append(missing, gating...)
	sort.Strings(missing)
	return missing, nil
}

// missingGatingInventory checks the #89345 gating families. Prowgen groups
// multiple versions in branch-level periodics files, so check the job names
// as well as the file. Classic OKD and Konflux are required when templated for
// the preceding release (classic OKD stopped at 4.18 in the historical tree).
func missingGatingInventory(repo, next string) ([]string, error) {
	version, err := ResolveVersionSet(next)
	if err != nil {
		return nil, err
	}
	var missing []string
	for _, family := range []struct {
		repository, branch, variant string
		optional                    bool
	}{
		{"release", "*", "ci-" + next, false},
		{"release", "*", "nightly-" + next, false},
		{"release", "*", "okd-" + next, true},
		{"release", "*", "okd-scos-" + next, false},
		{"release", "*", "konflux-nightly-" + next, true},
		{"release", "*", "cnv-nightly-" + next, false},
		{"multiarch", "*", "nightly-" + next, false},
		{"hypershift", "release-" + next, "periodics", false},
	} {
		prefix := "openshift-" + family.repository + "-"
		configDir := filepath.Join("ci-operator", "config", "openshift", family.repository)
		pattern := filepath.Join(configDir, prefix+family.branch+"__"+family.variant+".yaml")
		configs, err := filepath.Glob(filepath.Join(repo, pattern))
		if err != nil {
			return nil, err
		}
		if len(configs) == 0 {
			if family.optional {
				templates, err := filepath.Glob(filepath.Join(repo, strings.ReplaceAll(pattern, next+".yaml", version.Previous+".yaml")))
				if err != nil {
					return nil, err
				}
				if len(templates) == 0 {
					continue
				}
			}
			missing = append(missing, "gating config ("+pattern+")")
			continue
		}
		for _, config := range configs {
			stem, _, _ := strings.Cut(filepath.Base(config), "__")
			jobPath := filepath.Join("ci-operator", "jobs", "openshift", family.repository, stem+"-periodics.yaml")
			data, err := os.ReadFile(filepath.Join(repo, jobPath))
			if err != nil && !os.IsNotExist(err) {
				return nil, fmt.Errorf("read gating jobs %s: %w", jobPath, err)
			}
			job := "periodic-ci-" + stem + "-" + family.variant
			if !strings.Contains(string(data), "\n  name: "+job+"-") {
				missing = append(missing, fmt.Sprintf("gating job %s-* (%s)", job, jobPath))
			}
		}
	}
	return missing, nil
}
