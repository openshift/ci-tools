package branchingorchestrator

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/openshift/ci-tools/pkg/testhelper"
)

func TestCutMainStepRun(t *testing.T) {
	want := []Command{expectedCommand("config-brancher", "--config-dir", "/repo/ci-operator/config", "--current-release", "5.1", "--future-release", "5.2", "--bump-release", "5.2", "--confirm"), expectedMirror()}
	assertPhaseRun(t, PhaseCut, testCutMain, append(want, expectedRegeneration(pinGoPathShim(t))...))
}

func TestCutImageMirrorsStepRun(t *testing.T) {
	assertPhaseRun(t, PhaseCut, "cut:image-mirrors-pr", []Command{expectedGovernor()})
}

func TestCutMainStepPublishCommands(t *testing.T) {
	skipRepeated(t)
	dir := createReleaseRepo(t)
	const path = "ci-operator/config/openshift/release-5.2/new.yaml"
	writeRepoFile(t, dir, path)
	implementation, step := phaseStepFixture(t, PhaseCut, "cut:main-pr", dir)
	command := requirePublishCommand(t, implementation, step)
	testhelper.Diff(t, "command Dir", dir, command.Dir)
	want := []string{
		"--pr-title", "Branch OpenShift 5.1 and open development for 5.2",
		"--pr-message", PRMessage(PhaseCut, versionsFixture(), "abc123", []Change{{Status: "??", Path: path}}),
	}
	testhelper.Diff(t, "PR title and message args", want, command.Args[:min(len(want), len(command.Args))])
}

func TestCutImageMirrorsStepPublishCommands(t *testing.T) {
	skipRepeated(t)
	dir := createReleaseRepo(t)
	writeRepoFile(t, dir, "core-services/image-mirroring/openshift/_config.yaml")

	testCases := []struct {
		name        string
		includeScos bool
		wantNote    string
	}{
		{name: "by default the PR message carries the scos review note", wantNote: "scos-5.1 'latest' intentionally NOT moved; it follows the separate OKD SCOS branching."},
		{name: "with --include-scos the PR message has no scos note", includeScos: true},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			implementation, step := phaseStepFixture(t, PhaseCut, "cut:image-mirrors-pr", dir)
			implementation.(*cutImageMirrorsStep).includeScos = tc.includeScos
			command := requirePublishCommand(t, implementation, step)
			message := strings.Join(command.Args, "\n")
			assertContains(t, message, "Branching 5.1: move image mirror latest tags to 5.2")
			if tc.wantNote == "" {
				if strings.Contains(message, "intentionally NOT moved") {
					t.Errorf("args = %v, expected no scos note", command.Args)
				}
				return
			}
			assertContains(t, message, tc.wantNote)
		})
	}
}

func TestCutInventory(t *testing.T) {
	skipRepeated(t)
	const mirrors = "cut:image-mirrors-pr"
	const next = "ci-operator/config/openshift/release-5.2/new.yaml"
	for _, tc := range []struct {
		name, id, files, deleted, wantErr string
		fixtures                          map[string]string
		applied, scos                     bool
		partial                           string
	}{
		{name: "main complete", id: testCutMain, files: next, fixtures: map[string]string{jiraLifecycleConfigPath: "jira-lifecycle-config-cut.yaml", repoBrancherManifestPath: "repo-brancher-controller-post-cut.yaml", infraPeriodicsPath: "infra-periodics-cut.yaml"}, applied: true},
		{name: "main promotion advanced without forwarding edits", id: testCutMain, fixtures: map[string]string{jiraLifecycleConfigPath: "jira-lifecycle-config-cut.yaml", repoBrancherManifestPath: "repo-brancher-controller.yaml", infraPeriodicsPath: "infra-periodics-cut.yaml"}, partial: repoBrancherManifestPath},
		{name: "main merge blockers left on current release", id: testCutMain, fixtures: map[string]string{jiraLifecycleConfigPath: "jira-lifecycle-config-cut.yaml", repoBrancherManifestPath: "repo-brancher-controller-post-cut.yaml", infraPeriodicsPath: "infra-periodics-cut.yaml"}, partial: infraPeriodicsPath},
		{name: "main pre-cut", id: testCutMain, fixtures: cutInputs(), wantErr: "changed paths outside the allowlist"},
		{name: "main partial controller", id: testCutMain, fixtures: map[string]string{jiraLifecycleConfigPath: "jira-lifecycle-config-cut.yaml", repoBrancherManifestPath: "repo-brancher-controller.yaml", infraPeriodicsPath: "infra-periodics-cut.yaml"}},
		{name: "main missing workspace", id: testCutMain},
		{name: "main outside allowlist", id: testCutMain, files: imageMirroringConfigPath, wantErr: "changed paths outside the allowlist of step " + testCutMain},
		{name: "mirrors complete by default", id: mirrors, files: "core-services/image-mirroring/openshift/mapping_origin_5_2", fixtures: map[string]string{imageMirroringConfigPath: "image-mirroring-config-cut.yaml"}, applied: true},
		{name: "mirrors with SCOS requested detects the default edit as partial", id: mirrors, fixtures: map[string]string{imageMirroringConfigPath: "image-mirroring-config-cut.yaml"}, scos: true},
		{name: "mirrors pre-cut", id: mirrors, fixtures: map[string]string{imageMirroringConfigPath: "image-mirroring-config.yaml"}},
		{name: "mirrors outside allowlist", id: mirrors, files: next, wantErr: "changed paths outside the allowlist of step " + mirrors},
		{name: "mirrors deletes old-version mapping", id: mirrors, deleted: "core-services/image-mirroring/openshift/mapping_origin_5_1", wantErr: "deleted files not mentioning the next version 5.2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := createReleaseRepo(t)
			writeInventoryFiles(t, dir, tc.fixtures, tc.files, tc.deleted)
			if tc.partial != "" {
				path := filepath.Join(dir, tc.partial)
				before := readFile(t, path)
				var after string
				if tc.partial == repoBrancherManifestPath {
					after = strings.Replace(before, `configs_promoting_to: \"5.1\"`, `configs_promoting_to: \"5.2\"`, 1)
				} else {
					const flag = "--current-release=5.2"
					at := strings.LastIndex(before, flag)
					after = before[:at] + "--current-release=5.1" + before[at+len(flag):]
				}
				if before == after {
					t.Fatal("partial fixture did not change")
				}
				requireErrorContains(t, os.WriteFile(path, []byte(after), 0644), "")
			}
			impl, step := phaseStepFixture(t, PhaseCut, tc.id, dir)
			if mirrorsStep, ok := impl.(*cutImageMirrorsStep); ok {
				mirrorsStep.includeScos = tc.scos
			}
			publisher := impl.(PublishStepRunner)
			changes, err := publisher.PendingChanges()
			requireErrorContains(t, err, "")
			requireErrorContains(t, publisher.ValidateChanges(step, changes), tc.wantErr)
			assertAlreadyApplied(t, impl, tc.applied)
		})
	}
}

func TestJiraLifecycleConfigEditor(t *testing.T) {
	testCases := []struct {
		name    string
		fixture string
		golden  string
		current string
		next    string
		matches int
	}{
		{name: "the synthetic 5.1-based fixture cuts exactly the two default lines", fixture: "jira-lifecycle-config.yaml", golden: "jira-lifecycle-config-cut.yaml", current: "5.1", next: "5.2", matches: 2},
		{name: "the real current-main config cuts exactly default.main and default.master", fixture: "jira-lifecycle-config-main.yaml", golden: "jira-lifecycle-config-main-cut.yaml", current: "5.2", next: "5.3", matches: 6},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			targets := regexp.MustCompile(fmt.Sprintf(`(?m)^    target_version: (%s|%s)\.0$`, regexp.QuoteMeta(tc.current), regexp.QuoteMeta(tc.next)))
			if got := len(targets.FindAllString(fixtureContent(t, tc.fixture), -1)); got != tc.matches {
				t.Fatalf("input has %d matching target_version lines, want %d", got, tc.matches)
			}
			editor := jiraLifecycleConfigEditor{current: tc.current, next: tc.next}
			receipts := assertEditorFixture(t, path, tc.fixture, tc.golden, 2, lineEdit(editor.Edit).apply)
			want := EditReceipt{File: path, Context: "default.main target_version", Old: fmt.Sprintf("    target_version: %s.0", tc.current), New: fmt.Sprintf("    target_version: %s.0", tc.next)}
			if receipts[0] != want {
				t.Errorf("receipt = %v, expected %v", receipts[0], want)
			}
			if want.Context = "default.master target_version"; receipts[1] != want {
				t.Errorf("receipt = %v, expected %v", receipts[1], want)
			}
		})
	}

	// A config whose main/master versions are unexpected fails without
	// touching the file.
	path := filepath.Join(t.TempDir(), "config.yaml")
	editor := NewLineEditor(path, fixtureContent(t, "jira-lifecycle-config.yaml"))
	replacer := lineReplacer{old: "target_version: 5.1.0", new: "target_version: 4.19.0"}
	requireErrorContains(t, editor.Replace(LineMatcher{Pattern: `^    target_version: (5\.1|4\.19)\.0$`, Context: "main/master target_version"}, 2, replacer.transform), "")
	assertEditRollback(t, path, editor.Content(), "expected exactly 1", lineEdit(jiraLifecycleConfigEditor{current: "5.1", next: "5.2"}.Edit).apply)
}

func TestInfraPeriodicsEditor(t *testing.T) {
	path := filepath.Join(t.TempDir(), "infra-periodics.yaml")
	// The golden keeps both obsolete fast-forward jobs and the 4.x entries unchanged.
	editor := infraPeriodicsEditor{current: "5.1", next: "5.2"}
	assertEditorFixture(t, path, "infra-periodics.yaml", "infra-periodics-cut.yaml", 4, lineEdit(editor.Edit).apply)

	// A missing merge-blockers stanza fails the edit without touching the
	// file.
	before := strings.Replace(fixtureContent(t, "infra-periodics.yaml"), "  name: periodic-openshift-release-merge-blockers\n", "  name: periodic-openshift-release-merge-blockers-renamed\n", 1)
	assertEditRollback(t, path, before, "expected exactly one", lineEdit(infraPeriodicsEditor{current: "5.1", next: "5.2"}.Edit).apply)
}

func TestImageMirrorConfigEditor(t *testing.T) {
	testCases := []struct {
		name        string
		includeScos bool
		golden      string
		wantEdits   int
	}{
		{name: "by default every family except scos moves its latest tag", golden: "image-mirroring-config-cut.yaml", wantEdits: 8},
		{name: "with include-scos the scos family moves its latest tag too", includeScos: true, golden: "image-mirroring-config-cut-include-scos.yaml", wantEdits: 10},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "_config.yaml")
			editor := imageMirrorConfigEditor{current: "5.1", next: "5.2", includeScos: tc.includeScos}
			assertEditorFixture(t, path, "image-mirroring-config.yaml", tc.golden, tc.wantEdits, lineEdit(editor.Edit).apply)
		})
	}

	// A missing next-release family fails the edit without touching the
	// file.
	t.Run("a missing next-release family fails without touching the file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "_config.yaml")
		editor := NewLineEditor(path, fixtureContent(t, "image-mirroring-config.yaml"))
		for i, line := range editor.lines {
			if strings.HasPrefix(line, `  "sriov-5.2":`) {
				editor.lines = append(editor.lines[:i], editor.lines[i+3:]...)
				break
			}
		}
		assertEditRollback(t, path, editor.Content(), `no "sriov-5.2" image family`, lineEdit(imageMirrorConfigEditor{current: "5.1", next: "5.2"}.Edit).apply)
	})
}

func TestApplyRepoBrancherEdits(t *testing.T) {
	t.Run("the cut reproduces the golden manifest", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "repo-brancher-controller.yaml")
		assertEditorFixture(t, path, "repo-brancher-controller.yaml", "repo-brancher-controller-post-cut.yaml", 3, editorVersions{"5.1", "5.2"}.cutController)
	})

	t.Run("a manifest without the expected content fails and is not written", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "repo-brancher-controller.yaml")
		assertEditRollback(t, path, fixtureContent(t, "repo-brancher-controller-post-cut.yaml"), "expected exactly 1", editorVersions{"4.19", "4.20"}.cutController)
	})
}

// readFile returns the content of path, failing the test on error.
func readFile(t *testing.T, path string) string {
	t.Helper()
	content, err := os.ReadFile(path)
	requireErrorContains(t, err, "")
	return string(content)
}

// writeToolScript writes an executable stub script.
func writeToolScript(t *testing.T, dir, name, script string) {
	t.Helper()
	requireErrorContains(t, os.MkdirAll(dir, 0755), "")
	requireErrorContains(t, os.WriteFile(filepath.Join(dir, name), []byte(script), 0755), "")
}
