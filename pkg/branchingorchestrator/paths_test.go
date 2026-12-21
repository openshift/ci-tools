package branchingorchestrator

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/openshift/ci-tools/pkg/testhelper"
)

// versionsFixture returns the version set of --version 5.1.
func versionsFixture() *VersionSet {
	return &VersionSet{Previous: "5.0", Current: "5.1", Next: "5.2", Future: "5.3"}
}

func TestToolResolverResolve(t *testing.T) {
	pathDir := t.TempDir()
	writeToolScript(t, pathDir, "git", "#!/bin/sh\nexit 0\n")
	t.Setenv("PATH", pathDir)
	toolsDir := t.TempDir()
	for _, tool := range []string{"prcreator", "determinize-ci-operator"} {
		writeToolScript(t, toolsDir, tool, "#!/bin/sh\nexit 0\n")
	}
	t.Chdir(filepath.Dir(toolsDir))
	writeToolScript(t, pathDir, "override", "#!/bin/sh\nexit 0\n")
	relativeOverride, err := filepath.Rel(filepath.Dir(toolsDir), filepath.Join(pathDir, "override"))
	requireErrorContains(t, err, "")
	requireErrorContains(t, os.WriteFile(filepath.Join(toolsDir, "nonexec"), nil, 0644), "")

	testCases := []struct {
		name      string
		overrides []string
		toolsDir  string
		names     []string
		want      map[string]string
		wantErr   string
	}{
		{name: "relative override wins and resolves to an absolute path", names: []string{"prcreator"}, overrides: []string{"prcreator=" + relativeOverride}, toolsDir: toolsDir, want: map[string]string{"prcreator": filepath.Join(pathDir, "override")}},
		{name: "relative tools dir wins and resolves to an absolute path", names: []string{"determinize-ci-operator"}, toolsDir: filepath.Base(toolsDir), want: map[string]string{"determinize-ci-operator": filepath.Join(toolsDir, "determinize-ci-operator")}},
		{name: "bad overrides are reported together without falling back", names: []string{"prcreator", "git", "determinize-ci-operator"}, overrides: []string{"prcreator=missing", "git=" + toolsDir, "determinize-ci-operator=" + filepath.Join(toolsDir, "nonexec")}, toolsDir: toolsDir, wantErr: "missing tools: determinize-ci-operator, git, prcreator"},
		{name: "PATH is the last fallback", names: []string{"git"}, want: map[string]string{"git": filepath.Join(pathDir, "git")}},
		{name: "missing tools are all listed", names: []string{"git", "config-brancher", "prcreator"}, wantErr: "missing tools: config-brancher, prcreator"},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := testToolResolver(t, tc.toolsDir, tc.overrides...).Resolve(tc.names)
			requireErrorContains(t, err, tc.wantErr)
			if tc.wantErr == "" {
				testhelper.Diff(t, "resolved tools", tc.want, got)
			}
		})
	}
}

func TestNewToolResolver(t *testing.T) {
	testCases := []struct {
		name      string
		overrides []string
		wantErr   string
	}{
		{"valid overrides parse", []string{"git=/usr/bin/git", "prcreator=/opt/prcreator"}, ""},
		{"entry without equals sign is rejected", []string{"git"}, `invalid tool override "git"`},
		{"entry with an empty path is rejected", []string{"git="}, `invalid tool override "git="`},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewToolResolver(tc.overrides, "")
			requireErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestResolveDryRun(t *testing.T) {
	pathDir := t.TempDir()
	writeToolScript(t, pathDir, "git", "#!/bin/sh\nexit 0\n")
	t.Setenv("PATH", pathDir)
	paths, missing := testToolResolver(t, "").ResolveDryRun([]string{"git", "prcreator"})
	testhelper.Diff(t, "tool paths", map[string]string{"git": filepath.Join(pathDir, "git"), "prcreator": "prcreator"}, paths)
	testhelper.Diff(t, "missing tools", []string{"prcreator"}, missing)
}

// TestValidateChangedPaths checks allowlist boundaries and the deletion policy.
func TestValidateChangedPaths(t *testing.T) {
	const pre, post = "pre:configs-pr", "post:bootstrap"
	const config, jobs = "ci-operator/config/", "ci-operator/jobs/"
	const oldFile, nextFile = config + "release-5.1.yaml", config + "release-5.2.yaml"
	const mirror = "core-services/image-mirroring/openshift/"
	// NUL-delimited rows pin parsing as well as the validation of those paths.
	for _, tc := range []struct {
		name, step, next, status string
		changes                  []Change
		errors                   []string
	}{
		{"allowed path segments and one wildcard segment", pre, "5.2", "", []Change{{Status: "A ", Path: nextFile}, {Status: "??", Path: jobs + "new.yaml"}, {Status: "A ", Path: "clusters/build-clusters/build01/release-controller/config.yaml"}, {Status: "A ", Path: "clusters/app.ci/release-controller/config.yaml"}, {Status: " M", Path: "core-services/release-controller/job.yaml"}, {Status: " M", Path: "hack/generators/release-controllers/generate.py"}}, nil},
		{"exact file allowed", "post:merge-blockers-config", "5.3", "", []Change{{Status: " M", Path: infraPeriodicsPath}}, nil},
		{"exact file suffix does not match", "post:merge-blockers-config", "5.3", "", []Change{{Status: " M", Path: infraPeriodicsPath + ".bak"}}, []string{"outside the allowlist", infraPeriodicsPath + ".bak"}},
		{"unrelated path and wrong wildcard depth rejected", pre, "5.2", "", []Change{{Status: "A ", Path: mirror + "_config.yaml"}, {Status: "??", Path: "clusters/build-clusters/one/two/release-controller/config.yaml"}, {Status: "??", Path: "clusters/buildclustera/release-controller/config.yaml"}}, []string{"outside the allowlist of step " + pre, mirror + "_config.yaml", "one/two", "clusters/buildclustera"}},
		{"string prefixes are not path segments", pre, "5.2", "", []Change{{Status: "A ", Path: "ci-operator/config-mirror/new.yaml"}, {Status: "A ", Path: "ci-operator/jobs-not-jobs/new.yaml"}}, []string{"outside the allowlist", "config-mirror/new.yaml", "jobs-not-jobs/new.yaml"}},
		{"both sides of rename validate: source rejected", pre, "5.2", "", []Change{{Status: "R ", Path: nextFile, RenamedFrom: mirror + "old.yaml"}}, []string{"outside the allowlist", mirror + "old.yaml", "deleted files not mentioning the next version 5.2"}},
		{"both sides of rename validate: destination rejected", pre, "5.2", "", []Change{{Status: "R ", Path: mirror + "new.yaml", RenamedFrom: nextFile}}, []string{"outside the allowlist", mirror + "new.yaml"}},
		{"staged old-version deletion rejected", pre, "5.2", "", []Change{{Status: "D ", Path: oldFile}}, []string{"deleted files not mentioning the next version 5.2", oldFile}},
		{"unstaged old-version deletion rejected", pre, "5.2", "", []Change{{Status: " D", Path: config + "release ü 5.1.yaml"}}, []string{"deleted files not mentioning the next version 5.2", config + "release ü 5.1.yaml"}},
		{"staged and unstaged next-version deletions allowed", pre, "5.2", "", []Change{{Status: "D ", Path: nextFile}, {Status: " D", Path: jobs + "release-5.2.yaml"}}, nil},
		{"version boundaries reject 5.30 and 15.3 as 5.3", post, "5.3", "", []Change{{Status: " D", Path: config + "release-5.30.yaml"}, {Status: "R ", Path: jobs + "release-5.3.yaml", RenamedFrom: jobs + "release-15.3.yaml"}}, []string{"deleted files not mentioning the next version 5.3", "release-5.30.yaml", "release-15.3.yaml"}},
		{"unknown step has empty allowlist", "cut:not-a-step", "5.2", "", []Change{{Status: "A ", Path: nextFile}}, []string{"outside the allowlist of step cut:not-a-step"}},
		{"plain entries preserve spaces, quotes and unicode", pre, "5.2", " M file with spaces.yaml\x00A  \"quoted name\".yaml\x00?? über-config.yaml\x00", []Change{{Status: " M", Path: "file with spaces.yaml"}, {Status: "A ", Path: `"quoted name".yaml`}, {Status: "??", Path: "über-config.yaml"}}, []string{"outside the allowlist", "file with spaces.yaml", `"quoted name".yaml`, "über-config.yaml"}},
		{"rename and copy consume original path", pre, "5.2", "R  new-5.2.yaml\x00old name.yaml\x00C  copy.yaml\x00orig.yaml\x00 D deleted.yaml\x00", []Change{{Status: "R ", Path: "new-5.2.yaml", RenamedFrom: "old name.yaml"}, {Status: "C ", Path: "copy.yaml", RenamedFrom: "orig.yaml"}, {Status: " D", Path: "deleted.yaml"}}, []string{"outside the allowlist", "old name.yaml", "copy.yaml", "deleted files not mentioning the next version 5.2"}},
		{"copy does not delete its old-version source", pre, "5.2", "C  " + nextFile + "\x00" + oldFile + "\x00", []Change{{Status: "C ", Path: nextFile, RenamedFrom: oldFile}}, nil},
		{"empty status", pre, "5.2", "\x00", nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changes := tc.changes
			if tc.status != "" {
				changes = ParsePorcelainZ(tc.status)
				testhelper.Diff(t, "parsed changes", tc.changes, changes)
			}
			err := ValidateChangedPaths(tc.step, tc.next, changes)
			if len(tc.errors) == 0 {
				requireErrorContains(t, err, "")
			}
			for _, want := range tc.errors {
				requireErrorContains(t, err, want)
			}
		})
	}
}

// TestChangedPathSummary checks sorted counts, including root files and empty changes.
func TestChangedPathSummary(t *testing.T) {
	for _, tc := range []struct {
		name    string
		changes []Change
		want    string
	}{
		{"counts sorted top-level directories", []Change{{Path: "ci-operator/config/a.yaml"}, {Path: "ci-operator/config/b.yaml"}, {Path: "ci-operator/jobs/c.yaml"}, {Path: "root-file.yaml"}}, "- (root): 1 file(s)\n- ci-operator: 3 file(s)"},
		{"no changes", nil, "- (no changes)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testhelper.Diff(t, "summary", tc.want, ChangedPathSummary(tc.changes))
		})
	}
}

func TestWorkspaceChanges(t *testing.T) {
	skipRepeated(t)
	dir := createReleaseRepo(t)
	writeRepoFile(t, dir, "old name.yaml")
	gitIn(t, dir, "add", ".")
	gitIn(t, dir, "commit", "-m", "add files with unusual names")
	for _, path := range []string{"ci-operator/config/untracked.yaml", "untracked dir with spaces/nested file.yaml"} {
		writeRepoFile(t, dir, path)
	}
	requireErrorContains(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("changed"), 0644), "")
	gitIn(t, dir, "mv", "old name.yaml", "new name 5.2.yaml")

	want := []Change{
		{Status: " M", Path: "README.md"},
		{Status: "R ", Path: "new name 5.2.yaml", RenamedFrom: "old name.yaml"},
		{Status: "??", Path: "ci-operator/config/untracked.yaml"},
		{Status: "??", Path: "untracked dir with spaces/nested file.yaml"},
	}
	for _, tc := range []struct {
		name  string
		decoy bool
	}{{name: "ordinary status"}, {name: "ignores decoy Git repository", decoy: true}} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.decoy {
				setDecoyGitEnv(t, createReleaseRepo(t))
			}
			changes, err := WorkspaceChanges(dir)
			requireErrorContains(t, err, "")
			testhelper.Diff(t, "diff", want, changes)
		})
	}
}
