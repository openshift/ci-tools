package branchingorchestrator

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/yaml"
)

// Paths of the hand-maintained files the cut phase edits surgically,
// relative to the release repo root.
const (
	jiraLifecycleConfigPath  = "core-services/jira-lifecycle-plugin/config.yaml"
	repoBrancherManifestPath = "clusters/core-ci/repo-brancher-controller/repo-brancher-controller.yaml"
	infraPeriodicsPath       = "ci-operator/jobs/infra-periodics.yaml"
	imageMirroringConfigPath = "core-services/image-mirroring/openshift/_config.yaml"
)

// scosExcludedNote is the review note added to the cut:image-mirrors-pr PR
// message when the scos families keep their latest tag, which the separate
// OKD SCOS branching moves later.
const scosExcludedNote = "\nscos-%s 'latest' intentionally NOT moved; it follows the separate OKD SCOS branching. That branching moves the tag to scos-%s.\n"

// cutMainStep implements cut:main-pr. Its surgical edits and generate
// commands reproduce the historical "Branch OpenShift {C} and open
// development for {N}" PR: branching the ci-operator configs, mirroring
// them to openshift-priv, advancing the Jira target versions, the
// repo-brancher-controller promotion target and the infra periodic jobs,
// regenerating the jobs and publishing from the ocp-{C}-to-{N}-branching
// source branch.
type cutMainStep struct {
	versions    *VersionSet
	releaseRepo string
	tools       map[string]string
	publish     PublishOptions
	baseSHA     string
}

// preparation declares the regeneration script and ordered cut edits.
func (s *cutMainStep) preparation() stepPreparation {
	return stepPreparation{
		repo:    s.releaseRepo,
		scripts: []string{privateMultiJobsScript},
		edits: []fileEdit{
			{path: jiraLifecycleConfigPath, apply: s.applyJiraEdit},
			{path: repoBrancherManifestPath, apply: s.applyControllerEdit},
			{path: infraPeriodicsPath, apply: s.applyPeriodicsEdit},
		},
	}
}

// Run returns the generate commands: config-brancher,
// ci-operator-config-mirror and the jobs regeneration chain, all run in
// the release repo checkout.
func (s *cutMainStep) Run(step Step) ([]Command, error) {
	r := s.releaseRepo
	commands := []Command{
		{
			Path: s.tools["config-brancher"],
			Args: []string{
				"--config-dir", filepath.Join(r, "ci-operator", "config"),
				"--current-release", s.versions.Current,
				"--future-release", s.versions.Next,
				"--bump-release", s.versions.Next,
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

// applyJiraEdit advances the Jira lifecycle target versions.
func (s *cutMainStep) applyJiraEdit(path string) ([]EditReceipt, error) {
	return ApplyFileEdits(path, jiraLifecycleConfigEditor{current: s.versions.Current, next: s.versions.Next}.Edit)
}

// applyControllerEdit advances the repo-brancher-controller's embedded config.
func (s *cutMainStep) applyControllerEdit(path string) ([]EditReceipt, error) {
	return applyRepoBrancherEdits(path, s.versions.Current, s.versions.Next)
}

// applyPeriodicsEdit advances the infra periodic jobs' versions.
func (s *cutMainStep) applyPeriodicsEdit(path string) ([]EditReceipt, error) {
	return ApplyFileEdits(path, infraPeriodicsEditor{current: s.versions.Current, next: s.versions.Next}.Edit)
}

// AlreadyApplied reports whether the cut:main-pr edits are already applied
// on the workspace: the Jira default main/master target versions point at
// {N}.0, the controller promotes and forwards to {N} instead of {C},
// and both affected infra periodics were advanced to {N}.
func (s *cutMainStep) AlreadyApplied(ctx context.Context) (bool, error) {
	next := s.versions.Next
	jira, err := jiraTargetVersionAt(filepath.Join(s.releaseRepo, jiraLifecycleConfigPath), next)
	if err != nil || !jira {
		return false, err
	}
	controller, err := repoBrancherCutApplied(filepath.Join(s.releaseRepo, repoBrancherManifestPath), s.versions)
	if err != nil || !controller {
		return false, err
	}
	path := filepath.Join(s.releaseRepo, infraPeriodicsPath)
	content, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("failed to read %s: %w", path, err)
	}
	editor := NewLineEditor(path, string(content))
	if err := (infraPeriodicsEditor{current: s.versions.Current, next: next}).Edit(editor); err != nil {
		return false, nil
	}
	return len(editor.Receipts()) == 0, nil
}

// ValidateChanges checks the tree the edits and generate commands produced
// against the cut:main-pr allowlist and the deletion rule.
func (s *cutMainStep) ValidateChanges(step Step, changes []Change) error {
	return ValidateChangedPaths(step.ID, s.versions.Next, changes)
}

// PendingChanges returns the workspace changes the step would publish, so
// the executor can skip prcreator when a rerun produced no changes.
func (s *cutMainStep) PendingChanges() ([]Change, error) {
	return WorkspaceChanges(s.releaseRepo)
}

// PublishCommands returns the prcreator command that publishes the
// validated changes as the "Branch OpenShift {C} and open development for
// {N}" PR.
func (s *cutMainStep) PublishCommands(step Step, changes []Change) ([]Command, error) {
	message := PRMessage(PhaseCut, s.versions, s.baseSHA, changes)
	command := prcreatorCommand(s.tools["prcreator"], step, message, s.publish)
	command.Dir = s.releaseRepo
	return []Command{command}, nil
}

// cutImageMirrorsStep implements cut:image-mirrors-pr: it moves the latest
// image mirror tags from the {C} image families to the {N} ones, regenerates
// the mapping files with promoted-image-governor and publishes the
// "Branching {C}: move image mirror latest tags to {N}" PR. The scos-{C}
// families keep their latest tag unless includeScos is set, because the
// separate OKD SCOS branching moves it later.
type cutImageMirrorsStep struct {
	versions    *VersionSet
	releaseRepo string
	tools       map[string]string
	publish     PublishOptions
	baseSHA     string
	includeScos bool
}

// preparation declares the image mirror config edit.
func (s *cutImageMirrorsStep) preparation() stepPreparation {
	return stepPreparation{repo: s.releaseRepo, edits: []fileEdit{{path: imageMirroringConfigPath, apply: s.applyMirrorEdit}}}
}

// applyMirrorEdit moves the latest tags in the image mirror config.
func (s *cutImageMirrorsStep) applyMirrorEdit(path string) ([]EditReceipt, error) {
	return ApplyFileEdits(path, imageMirrorConfigEditor{current: s.versions.Current, next: s.versions.Next, includeScos: s.includeScos}.Edit)
}

// Run returns the promoted-image-governor command that regenerates the
// mapping files from the edited config.
func (s *cutImageMirrorsStep) Run(step Step) ([]Command, error) {
	r := s.releaseRepo
	commands := []Command{
		{
			Path: s.tools["promoted-image-governor"],
			Args: []string{
				"--ci-operator-config-path", filepath.Join(r, "ci-operator", "config"),
				"--release-controller-mirror-config-dir", filepath.Join(r, "core-services", "release-controller", "_releases"),
				"--openshift-mapping-dir", filepath.Join(r, "core-services", "image-mirroring", "openshift"),
				"--openshift-mapping-config", filepath.Join(r, "core-services", "image-mirroring", "openshift", "_config.yaml"),
			},
		},
	}
	for i := range commands {
		commands[i].Dir = r
	}
	return commands, nil
}

// AlreadyApplied reports whether the latest-tag move of the step is
// already applied on the workspace: no {C} family (except scos, unless
// included) carries a latest tag anymore and every corresponding {N}
// family does.
func (s *cutImageMirrorsStep) AlreadyApplied(ctx context.Context) (bool, error) {
	return imageMirrorLatestMoved(filepath.Join(s.releaseRepo, imageMirroringConfigPath), s.versions.Current, s.versions.Next, s.includeScos)
}

// ValidateChanges checks the tree the edit and the regeneration command
// produced against the cut:image-mirrors-pr allowlist and the deletion
// rule.
func (s *cutImageMirrorsStep) ValidateChanges(step Step, changes []Change) error {
	return ValidateChangedPaths(step.ID, s.versions.Next, changes)
}

// PendingChanges returns the workspace changes the step would publish, so
// the executor can skip prcreator when a rerun produced no changes.
func (s *cutImageMirrorsStep) PendingChanges() ([]Change, error) {
	return WorkspaceChanges(s.releaseRepo)
}

// PublishCommands returns the prcreator command that publishes the
// validated changes as the "Branching {C}: move image mirror latest tags
// to {N}" PR. Without --include-scos the message carries the review note
// that the scos families keep their latest tag.
func (s *cutImageMirrorsStep) PublishCommands(step Step, changes []Change) ([]Command, error) {
	message := PRMessage(PhaseCut, s.versions, s.baseSHA, changes)
	if !s.includeScos {
		message += fmt.Sprintf(scosExcludedNote, s.versions.Current, s.versions.Next)
	}
	command := prcreatorCommand(s.tools["prcreator"], step, message, s.publish)
	command.Dir = s.releaseRepo
	return []Command{command}, nil
}

// jiraLifecycleConfigEditor flips the target_version of the `main:` and
// `master:` children of the top-level `default:` stanza from the current
// to the next release, matching the historical cut: exactly two lines
// change, nothing else. The edit is bounded to those two stanzas, so the
// same-valued target_version lines of the version-specific stanzas (e.g.
// openshift-{C} or release-{C}) are never touched.
type jiraLifecycleConfigEditor struct {
	current string
	next    string
}

// Edit applies the target_version edit to the jira-lifecycle-plugin
// config, once per stanza. The pattern also matches the next release's
// value, so a resumed run that already applied the edit succeeds without
// changing anything.
func (e jiraLifecycleConfigEditor) Edit(editor *LineEditor) error {
	pattern := fmt.Sprintf(`^    target_version: (%s|%s)\.0$`, regexp.QuoteMeta(e.current), regexp.QuoteMeta(e.next))
	replacer := lineReplacer{old: fmt.Sprintf("target_version: %s.0", e.current), new: fmt.Sprintf("target_version: %s.0", e.next)}
	for _, key := range []string{"main", "master"} {
		stanza, err := editor.ChildStanza(`^default:$`, fmt.Sprintf(`^  %s:$`, key))
		if err != nil {
			return err
		}
		if err := editor.Replace(LineMatcher{Range: stanza, Pattern: pattern, Context: fmt.Sprintf("default.%s target_version", key)}, 1, replacer.transform); err != nil {
			return err
		}
	}
	return nil
}

// infraPeriodicsEditor advances the two infra periodic jobs the cut still
// owns to the next release: the auto-config-brancher extra_ref and
// current-release (with self-approve set to false) and the merge-blockers
// entry whose value equals the current release. The legacy
// periodic-openshift-release-fast-forward jobs (main and the
// -5.0-to-4.23 sibling) are obsolete: the repo-brancher-controller
// performs the continuous forwarding with a broader ignore list, so both
// stanzas stay byte-for-byte through the cut.
type infraPeriodicsEditor struct {
	current string
	next    string
}

// Edit applies the job edits. Each is bounded to its job stanza, so no
// sibling instance is ever touched.
func (e infraPeriodicsEditor) Edit(editor *LineEditor) error {
	currentReleasePattern := fmt.Sprintf(`^      - --current-release=(%s|%s)$`, regexp.QuoteMeta(e.current), regexp.QuoteMeta(e.next))
	currentReleaseReplacer := lineReplacer{old: fmt.Sprintf("--current-release=%s", e.current), new: fmt.Sprintf("--current-release=%s", e.next)}

	configBrancher, err := editor.JobStanza(`^  name: periodic-prow-auto-config-brancher$`)
	if err != nil {
		return err
	}
	edits := []struct {
		matcher  LineMatcher
		expected int
		replacer lineReplacer
	}{
		{
			matcher:  LineMatcher{Range: configBrancher, Pattern: fmt.Sprintf(`^  - base_ref: openshift-(%s|%s)$`, regexp.QuoteMeta(e.current), regexp.QuoteMeta(e.next)), Context: "auto-config-brancher base_ref"},
			expected: 1,
			replacer: lineReplacer{old: fmt.Sprintf("base_ref: openshift-%s", e.current), new: fmt.Sprintf("base_ref: openshift-%s", e.next)},
		},
		{
			matcher:  LineMatcher{Range: configBrancher, Pattern: currentReleasePattern, Context: "auto-config-brancher current-release"},
			expected: 1,
			replacer: currentReleaseReplacer,
		},
		{
			matcher:  LineMatcher{Range: configBrancher, Pattern: `^      - --self-approve=(true|false)$`, Context: "auto-config-brancher self-approve"},
			expected: 1,
			replacer: lineReplacer{old: "--self-approve=true", new: "--self-approve=false"},
		},
	}
	for _, edit := range edits {
		if err := editor.Replace(edit.matcher, edit.expected, edit.replacer.transform); err != nil {
			return err
		}
	}

	mergeBlockers, err := editor.JobStanza(`^  name: periodic-openshift-release-merge-blockers$`)
	if err != nil {
		return err
	}
	return editor.Replace(LineMatcher{Range: mergeBlockers, Pattern: currentReleasePattern, Context: "merge-blockers current-release"}, 1, currentReleaseReplacer.transform)
}

// applyRepoBrancherEdits edits the embedded forwarding config of the
// repo-brancher-controller manifest: the promotion target moves from the
// current to the next release and the next release is dropped from the
// family release and family openshift forward target lists; the
// release_branches section stays untouched.
func applyRepoBrancherEdits(path, current, next string) ([]EditReceipt, error) {
	edits := []embeddedScalarEdit{
		{
			old:      fmt.Sprintf(`configs_promoting_to: %q`, current),
			new:      fmt.Sprintf(`configs_promoting_to: %q`, next),
			expected: 1,
			bound:    "release_branches:",
			context:  "configs_promoting_to",
		},
		{
			old:      fmt.Sprintf("targets:\n    - %q\n    - %q\n    ignore:", current, next),
			new:      fmt.Sprintf("targets:\n    - %q\n    ignore:", next),
			expected: 1,
			bound:    "release_branches:",
			context:  "family release forward targets",
		},
		{
			old:      fmt.Sprintf("targets:\n    - %q\n    - %q\n    only:", current, next),
			new:      fmt.Sprintf("targets:\n    - %q\n    only:", next),
			expected: 1,
			bound:    "release_branches:",
			context:  "family openshift forward targets",
		},
	}
	return applyEmbeddedScalarFile(path, edits)
}

// imageMirrorConfigEditor moves the latest tag of every image family
// ending in the current release to the corresponding next-release family,
// matching the historical cut: the families are discovered dynamically by
// suffix match on the images map keys and every list keeps its order,
// with latest appended at its end. The scos-{C} families keep their
// latest tag unless includeScos is set: the separate OKD SCOS branching
// moves it later.
type imageMirrorConfigEditor struct {
	current     string
	next        string
	includeScos bool
}

// imageMirrorFamily is one images map entry: its key and the line range
// of its tag list.
type imageMirrorFamily struct {
	key    string
	stanza LineRange
}

// Edit applies the latest-tag moves to the image mirroring config, indexing
// stanza ranges again only when an earlier move has shifted them.
func (e imageMirrorConfigEditor) Edit(editor *LineEditor) error {
	families, err := imageMirrorFamilies(editor)
	if err != nil {
		return err
	}
	var index map[string]LineRange
	var shifted bool
	moved := 0
	for _, family := range families {
		if family.key != e.current && !strings.HasSuffix(family.key, "-"+e.current) {
			continue
		}
		if !e.includeScos && strings.HasPrefix(family.key, "scos-") {
			continue
		}
		if shifted {
			families, err = imageMirrorFamilies(editor)
			if err != nil {
				return err
			}
		}
		if index == nil || shifted {
			index = make(map[string]LineRange, len(families))
			for _, entry := range families {
				index[entry.key] = entry.stanza
			}
			shifted = false
		}
		nextKey := strings.TrimSuffix(family.key, e.current) + e.next
		nextStanza, ok := index[nextKey]
		if !ok {
			return fmt.Errorf("%s: no %q image family for the latest tags of %q", editor.path, nextKey, family.key)
		}
		const latestPattern = `^  - latest$`
		currentLatest := LineMatcher{Range: index[family.key], Pattern: latestPattern, Context: fmt.Sprintf("images.%s", family.key)}
		currentMatches := editor.matchingLines(currentLatest)
		currentCount := len(currentMatches)
		nextCount := len(editor.matchingLines(LineMatcher{Range: nextStanza, Pattern: latestPattern}))
		switch {
		case currentCount == 1 && nextCount == 0:
			if err := editor.Delete(currentLatest, 1); err != nil {
				return err
			}
			// Only a deletion before the insertion point shifts it.
			if currentMatches[0] < nextStanza.To {
				nextStanza.To--
			}
			editor.InsertAt(nextStanza.To, fmt.Sprintf("images.%s", nextKey), []string{"  - latest"})
			shifted = true
			moved++
		case currentCount == 0 && nextCount == 1:
			// Already moved by a previous run.
			moved++
		default:
			return fmt.Errorf("%s: unexpected latest-tag state for the %q -> %q families: %d in the current, %d in the next",
				editor.path, family.key, nextKey, currentCount, nextCount)
		}
	}
	if moved == 0 {
		return fmt.Errorf("%s: no image family ends in %q", editor.path, e.current)
	}
	return nil
}

// imageMirrorFamilyStanza returns the tag-list line range of one images
// map key; it errors when the key is missing.
func imageMirrorFamilyStanza(editor *LineEditor, key string) (LineRange, error) {
	families, err := imageMirrorFamilies(editor)
	if err != nil {
		return LineRange{}, err
	}
	for _, family := range families {
		if family.key == key {
			return family.stanza, nil
		}
	}
	return LineRange{}, fmt.Errorf("%s: no %q image family", editor.path, key)
}

// imageMirrorFamilies returns the images map entries of the config in
// file order, with the line range of each tag list: from the line after
// the key up to the next key line or the end of the content.
func imageMirrorFamilies(editor *LineEditor) ([]imageMirrorFamily, error) {
	imagesAt, err := editor.FindLine(`^images:$`)
	if err != nil {
		return nil, err
	}
	keyLine := regexp.MustCompile(`^  "([^"]+)":$`)
	contentEnd := len(editor.lines)
	if contentEnd > 0 && editor.lines[contentEnd-1] == "" {
		contentEnd--
	}
	var keyIndexes []int
	keys := sets.New[string]()
	for i := imagesAt + 1; i < contentEnd; i++ {
		match := keyLine.FindStringSubmatch(editor.lines[i])
		if match == nil {
			continue
		}
		if keys.Has(match[1]) {
			return nil, fmt.Errorf("%s: duplicate %q image family", editor.path, match[1])
		}
		keys.Insert(match[1])
		keyIndexes = append(keyIndexes, i)
	}
	if len(keyIndexes) == 0 {
		return nil, fmt.Errorf("%s: the images map has no entries", editor.path)
	}
	families := make([]imageMirrorFamily, 0, len(keyIndexes))
	for j, index := range keyIndexes {
		end := contentEnd
		if j+1 < len(keyIndexes) {
			end = keyIndexes[j+1]
		}
		match := keyLine.FindStringSubmatch(editor.lines[index])
		families = append(families, imageMirrorFamily{key: match[1], stanza: LineRange{From: index + 1, To: end}})
	}
	return families, nil
}

// jiraTargetVersionAt reports whether the default main and master stanzas
// of the Jira lifecycle config both carry the given target version. A
// missing file or an unlocatable stanza cannot confirm the state and
// reports false.
func jiraTargetVersionAt(path, next string) (bool, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, fmt.Errorf("failed to read %s: %w", path, err)
	}
	editor := NewLineEditor(path, string(content))
	for _, key := range []string{"main", "master"} {
		stanza, err := editor.ChildStanza(`^default:$`, fmt.Sprintf(`^  %s:$`, key))
		if err != nil {
			return false, nil
		}
		pattern := fmt.Sprintf(`^    target_version: %s\.0$`, regexp.QuoteMeta(next))
		if len(editor.matchingLines(LineMatcher{Range: stanza, Pattern: pattern})) != 1 {
			return false, nil
		}
	}
	return true, nil
}

// embeddedControllerConfig decodes the embedded config.yaml scalar of the
// repo-brancher-controller manifest. A missing file reports found=false,
// so callers treat it as not applied.
func embeddedControllerConfig(path string) (config string, found bool, err error) {
	content, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("failed to read %s: %w", path, err)
	}
	var parsed struct {
		Data map[string]string `json:"data"`
	}
	if err := yaml.Unmarshal([]byte(firstYAMLDocument(string(content))), &parsed); err != nil {
		return "", false, fmt.Errorf("failed to parse %s: %w", path, err)
	}
	config, found = parsed.Data["config.yaml"]
	return config, found, nil
}

// repoBrancherCutApplied checks the promotion target and both forwarding families.
func repoBrancherCutApplied(path string, versions *VersionSet) (bool, error) {
	config, found, err := embeddedControllerConfig(path)
	if err != nil || !found {
		return false, err
	}
	var parsed struct {
		DefaultBranch struct {
			PromotesTo string `json:"configs_promoting_to"`
			Forward    []struct {
				Family  string
				Targets []string
			}
		} `json:"default_branch"`
	}
	if err := yaml.Unmarshal([]byte(config), &parsed); err != nil {
		return false, fmt.Errorf("failed to parse embedded config in %s: %w", path, err)
	}
	if parsed.DefaultBranch.PromotesTo != versions.Next {
		return false, nil
	}
	families := sets.New[string]()
	for _, forward := range parsed.DefaultBranch.Forward {
		if forward.Family != "release" && forward.Family != "openshift" {
			continue
		}
		if !slices.Contains(forward.Targets, versions.Next) || slices.Contains(forward.Targets, versions.Current) {
			return false, nil
		}
		families.Insert(forward.Family)
	}
	return families.Len() == 2, nil
}

// repoBrancherForwardTargetsContain reports whether both forward target
// lists of the default_branch families of the embedded forwarding config
// contain the given release. The release_branches section is not consulted.
func repoBrancherForwardTargetsContain(path, release string) (bool, error) {
	config, found, err := embeddedControllerConfig(path)
	if err != nil || !found {
		return false, err
	}
	head := config
	if at := strings.Index(config, "release_branches:"); at >= 0 {
		head = config[:at]
	}
	target := fmt.Sprintf("- %q", release)
	return strings.Contains(head, fmt.Sprintf("%s\n    ignore:", target)) &&
		strings.Contains(head, fmt.Sprintf("%s\n    only:", target)), nil
}

// periodicArgumentAt reports whether one infra periodic job carries the
// given argument line. A missing file or an unlocatable job stanza cannot
// confirm the state and reports false.
func periodicArgumentAt(path, job, argument string) (bool, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, fmt.Errorf("failed to read %s: %w", path, err)
	}
	editor := NewLineEditor(path, string(content))
	stanza, err := editor.JobStanza(fmt.Sprintf(`^  name: %s$`, regexp.QuoteMeta(job)))
	if err != nil {
		return false, nil
	}
	pattern := fmt.Sprintf(`^      - %s$`, regexp.QuoteMeta(argument))
	return len(editor.matchingLines(LineMatcher{Range: stanza, Pattern: pattern})) == 1, nil
}

// imageMirrorLatestMoved reports whether the latest tag moved from every
// {C} image family (except scos, unless included) to its corresponding
// {N} family on the image mirroring config. A missing or unparsable
// config cannot confirm the state and reports false.
func imageMirrorLatestMoved(path, current, next string, includeScos bool) (bool, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, fmt.Errorf("failed to read %s: %w", path, err)
	}
	editor := NewLineEditor(path, string(content))
	families, err := imageMirrorFamilies(editor)
	if err != nil {
		return false, nil
	}
	moved := 0
	for _, family := range families {
		if family.key != current && !strings.HasSuffix(family.key, "-"+current) {
			continue
		}
		if !includeScos && strings.HasPrefix(family.key, "scos-") {
			continue
		}
		currentCount := len(editor.matchingLines(LineMatcher{Range: family.stanza, Pattern: `^  - latest$`}))
		nextStanza, err := imageMirrorFamilyStanza(editor, strings.TrimSuffix(family.key, current)+next)
		if err != nil {
			return false, nil
		}
		nextCount := len(editor.matchingLines(LineMatcher{Range: nextStanza, Pattern: `^  - latest$`}))
		if currentCount != 0 || nextCount != 1 {
			return false, nil
		}
		moved++
	}
	return moved > 0, nil
}
