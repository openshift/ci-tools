package branchingorchestrator

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openshift/ci-tools/pkg/testhelper"
)

func TestPreStepRun(t *testing.T) {
	want := []Command{
		expectedRPM("5.1"),
		expectedCommand("generated-release-gating-jobs", "--current-release", "5.1", "--release-repo", "/repo", "--file-finder", "signal", "--interval", "168").TolerateExisting(existingFileRegexp),
		expectedCommand("release-controller-config-manager", "--current-release", "5.1", "--release-repo", "/repo").TolerateExisting(existingFileRegexp),
		expectedCommand("python3", "./hack/generators/release-controllers/generate-release-controllers.py", "."),
	}
	assertPhaseRun(t, PhasePre, "pre:configs-pr", append(want, expectedRegeneration(pinGoPathShim(t))...))
}

func TestPreStepInventory(t *testing.T) {
	skipRepeated(t)
	const id = "pre:configs-pr"
	const missing = "missing expected pre-phase artifacts for 5.2"
	cases := []struct {
		name, fixture, remove, change, deleted, wantErr string
		full, partial, applied, commented               bool
	}{
		{name: "unprepared workspace", change: "ci-operator/config/openshift/api/openshift-api-release-5.2.yaml", wantErr: missing},
		{name: "partial controller inventory", fixture: "release-controllers-init-golden.py", partial: true, wantErr: missing},
		{name: "complete inventory with release-list entry", fixture: "release-controllers-init-golden.py", full: true, applied: true},
		{name: "complete inventory without release-list entry", fixture: "release-controllers-init.py", full: true},
		{name: "complete inventory with a commented release-list entry", fixture: "release-controllers-init-golden.py", full: true, commented: true},
		{name: "missing gating config despite generated jobs", fixture: "release-controllers-init-golden.py", full: true, remove: "ci-operator/config/openshift/release/openshift-release-main__ci-5.2.yaml", wantErr: "gating config (ci-operator/config/openshift/release/openshift-release-*__ci-5.2.yaml)"},
		{name: "missing gating jobs despite RPM and controller inventory", fixture: "release-controllers-init-golden.py", full: true, remove: "ci-operator/jobs/openshift/release/openshift-release-main-periodics.yaml", wantErr: "gating job periodic-ci-openshift-release-main-ci-5.2-*"},
		{name: "outside allowlist", full: true, change: imageMirroringConfigPath, wantErr: "changed paths outside the allowlist of step " + id},
		{name: "deletes old-version config", full: true, deleted: "ci-operator/config/openshift/api/openshift-api-release-5.1.yaml", wantErr: "deleted files not mentioning the next version 5.2"},
	}
	for name, pattern := range preInventoryGlobs("5.2") {
		cases = append(cases, struct {
			name, fixture, remove, change, deleted, wantErr string
			full, partial, applied, commented               bool
		}{name: "missing " + name, fixture: "release-controllers-init-golden.py", full: true, remove: pattern, wantErr: name + " (" + pattern + ")"})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := createReleaseRepo(t)
			if tc.fixture != "" {
				path := filepath.Join(dir, releaseControllersInitPath)
				writeFixtureFile(t, path, tc.fixture)
				if tc.commented {
					content := strings.Replace(readFile(t, path), "releases.add('5.2')", "# releases.add('5.2')", 1)
					requireErrorContains(t, os.WriteFile(path, []byte(content), 0644), "")
				}
			}
			if tc.full {
				writePreInventory(t, dir)
			}
			if tc.partial {
				writePartialPreInventory(t, dir)
			}
			if tc.change != "" {
				writeRepoFile(t, dir, tc.change)
			}
			if tc.deleted != "" {
				deleteTrackedTestFile(t, dir, tc.deleted)
			}
			if tc.remove != "" {
				paths, err := filepath.Glob(filepath.Join(dir, tc.remove))
				if err != nil || len(paths) == 0 {
					t.Fatalf("no fixture matches %q: %v", tc.remove, err)
				}
				for _, path := range paths {
					requireErrorContains(t, os.Remove(path), "")
				}
			}
			impl, step := phaseStepFixture(t, PhasePre, id, dir)
			publisher := impl.(PublishStepRunner)
			changes, err := publisher.PendingChanges()
			requireErrorContains(t, err, "")
			err = publisher.ValidateChanges(step, changes)
			requireErrorContains(t, err, tc.wantErr)
			if tc.remove != "" {
				requireErrorContains(t, err, missing)
			}
			assertAlreadyApplied(t, impl, tc.applied)
		})
	}
}

// writePartialPreInventory seeds only the CI controller config and RPM repo.
func writePartialPreInventory(t *testing.T, dir string) {
	t.Helper()
	writeRepoFile(t, dir, "core-services/release-controller/_releases/release-ocp-5.2-ci.json")
	writeRepoFile(t, dir, "core-services/release-controller/_repos/ocp-5.2-default.repo")
}

// writePreInventory creates the pre-phase inventory artifacts the step
// validation requires, so stub runs with generated changes pass it.
func writePreInventory(t *testing.T, dir string) {
	t.Helper()
	for _, relPath := range []string{
		"core-services/release-controller/_releases/release-ocp-5.2-ci.json",
		"core-services/release-controller/_releases/priv/release-ocp-5.2.json",
		"core-services/release-controller/_releases/release-okd-scos-5.2-art.json",
		"core-services/release-controller/_releases/release-okd-scos-5.2-art-arm64.json",
		"core-services/release-controller/_releases/release-okd-scos-5.2-ci.json",
		"core-services/release-controller/_releases/release-okd-scos-5.2-ci-arm64.json",
		"core-services/release-controller/_repos/ocp-5.2-default.repo",
		"clusters/build-clusters/build-shared/release-controller/rpms-ocp-5.2.yaml",
	} {
		writeRepoFile(t, dir, relPath)
	}
	writeGatingInventory(t, dir)
}

// writeGatingInventory creates a versioned gating config and grouped job for each family.
func writeGatingInventory(t *testing.T, dir string) {
	t.Helper()
	for _, family := range []struct{ repo, branch, variants string }{
		{"release", "main", "ci-5.2 nightly-5.2 okd-scos-5.2 cnv-nightly-5.2"},
		{"multiarch", "main", "nightly-5.2"},
		{"hypershift", "release-5.2", "periodics"},
	} {
		stem := "openshift-" + family.repo + "-" + family.branch
		var jobs strings.Builder
		jobs.WriteString("periodics:\n")
		for _, variant := range strings.Fields(family.variants) {
			writeRepoFile(t, dir, filepath.Join("ci-operator/config/openshift", family.repo, stem+"__"+variant+".yaml"))
			fmt.Fprintf(&jobs, "- interval: 168h\n  name: periodic-ci-%s-%s-test\n", stem, variant)
		}
		path := filepath.Join("ci-operator/jobs/openshift", family.repo, stem+"-periodics.yaml")
		writeRepoFile(t, dir, path)
		requireErrorContains(t, os.WriteFile(filepath.Join(dir, path), []byte(jobs.String()), 0644), "")
	}
}

// writeRepoFile creates or overwrites a file in the release repo fixture,
// creating parent directories as needed.
func writeRepoFile(t *testing.T, dir, relPath string) {
	t.Helper()
	full := filepath.Join(dir, filepath.FromSlash(relPath))
	requireErrorContains(t, os.MkdirAll(filepath.Dir(full), 0755), "")
	requireErrorContains(t, os.WriteFile(full, []byte("content"), 0644), "")
}

func TestPreStepPublishCommands(t *testing.T) {
	skipRepeated(t)
	dir := createReleaseRepo(t)
	writeRepoFile(t, dir, "ci-operator/config/openshift/release-5.2/new.yaml")
	impl, step := phaseStepFixture(t, PhasePre, "pre:configs-pr", dir)
	command := requirePublishCommand(t, impl, step)
	testhelper.Diff(t, "command name", "prcreator", filepath.Base(command.Path))
	testhelper.Diff(t, "command Dir", dir, command.Dir)
	assertContains(t, strings.Join(command.Args, " "), "--pr-title Pre branching 5.1 -> 5.2")
	assertContains(t, strings.Join(command.Args, "\n"), "Branching orchestrator pre phase for OpenShift 5.1")
	assertContains(t, strings.Join(command.Args, " "), "--github-app-id 1234")
}

func TestApplyReleasesAddEdit(t *testing.T) {
	const fixture = "release-controllers-init.py"
	edit := editorVersions{to: "5.2"}.releaseList
	for _, tc := range []struct{ name, replacement, suffix string }{
		{name: "the golden insertion lands after the last hardcoded entry"},
		{name: "a config without the hardcoded block fails and is not written", replacement: "some other comment"},
		{name: "an ambiguous block fails", suffix: "\n# " + releasesAddBlockComment + "\nreleases.add('9.9')\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "__init__.py")
			if tc.replacement != "" || tc.suffix != "" {
				before := fixtureContent(t, fixture) + tc.suffix
				if tc.replacement != "" {
					before = strings.Replace(before, releasesAddBlockComment, tc.replacement, 1)
				}
				assertEditRollback(t, path, before, "expected exactly one hardcoded releases block", edit)
				return
			}
			got := assertEditorFixture(t, path, fixture, "release-controllers-init-golden.py", 1, edit)
			want := []EditReceipt{{File: path, Context: "hardcoded releases", New: "        releases.add('5.2')"}}
			testhelper.Diff(t, "receipts", want, got)
		})
	}
}
