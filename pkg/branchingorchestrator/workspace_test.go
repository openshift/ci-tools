package branchingorchestrator

import (
	"cmp"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"

	"github.com/openshift/ci-tools/pkg/testhelper"
)

// gitIn runs Git with a fixture-only identity and returns its trimmed output.
func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = workspaceEnvironment([]string{"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com", "GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com", "GIT_TERMINAL_PROMPT=0"})
	cmd.Env = append(cmd.Env, "GIT_CONFIG_COUNT=2", "GIT_CONFIG_KEY_0=maintenance.auto", "GIT_CONFIG_VALUE_0=false", "GIT_CONFIG_KEY_1=gc.auto", "GIT_CONFIG_VALUE_1=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// repoMode selects the operator checkout preparation applied by createReleaseRepo.
type repoMode string

const (
	cleanMain          repoMode = "clean-main-with-origin"
	originlessDetached repoMode = "originless-detached"
	originlessMain     repoMode = "originless-main"
	dirtyTracked       repoMode = "dirty-tracked"
	dirtyStaged        repoMode = "dirty-staged"
	dirtyUntracked     repoMode = "dirty-untracked"
	staleLocalMain     repoMode = "stale-local-main"
	detachedMain       repoMode = "detached-main"
	featureBranch      repoMode = "feature-branch"
	notRepository      repoMode = "not-repository"
	missingDirectory   repoMode = "missing-directory"
)

// createReleaseRepo returns a checkout backed by a local bare origin, clean main by default.
func createReleaseRepo(t *testing.T, modes ...repoMode) string {
	t.Helper()
	mode := cleanMain
	if len(modes) != 0 {
		mode = modes[0]
	}
	dir := t.TempDir()
	work, origin := filepath.Join(dir, "release"), filepath.Join(dir, "origin.git")
	switch mode {
	case notRepository:
		return dir
	case missingDirectory:
		return work
	}
	gitIn(t, dir, "init", "--bare", origin)
	gitIn(t, dir, "init", "-b", "main", work)
	writeRepoFile(t, work, "README.md")
	gitIn(t, work, "add", ".")
	gitIn(t, work, "commit", "-m", "initial")
	gitIn(t, work, "remote", "add", "origin", origin)
	gitIn(t, work, "push", "origin", "main")
	switch mode {
	case originlessDetached, originlessMain:
		gitIn(t, work, "remote", "remove", "origin")
		if mode == originlessDetached {
			gitIn(t, work, "checkout", "--detach")
		}
	case detachedMain:
		gitIn(t, work, "checkout", "--detach")
	case featureBranch:
		gitIn(t, work, "checkout", "-b", "feature")
	case dirtyTracked, dirtyStaged:
		requireErrorContains(t, os.WriteFile(filepath.Join(work, "README.md"), []byte("changed\n"), 0644), "")
		if mode == dirtyStaged {
			gitIn(t, work, "add", ".")
		}
	case dirtyUntracked:
		writeRepoFile(t, work, "operator-untracked.txt")
	case staleLocalMain:
		advanceOrigin(t, work)
		gitIn(t, work, "reset", "--hard", "HEAD~1")
	}
	return work
}

// advanceOrigin pushes a new main commit and returns its SHA.
func advanceOrigin(t *testing.T, work string) string {
	t.Helper()
	writeRepoFile(t, work, "merged-upstream.md")
	gitIn(t, work, "add", ".")
	gitIn(t, work, "commit", "-m", "merged upstream")
	gitIn(t, work, "push", "origin", "main")
	return gitIn(t, work, "rev-parse", "HEAD")
}

// openTestWorkspace opens a fixture checkout or fails the test.
func openTestWorkspace(t *testing.T, work string, opts WorkspaceOptions) *Workspace {
	t.Helper()
	w, err := OpenWorkspace(work, opts)
	requireErrorContains(t, err, "")
	return w
}

// fetchTestBase returns the workspace's selected base.
func fetchTestBase(t *testing.T, workspace *Workspace) string {
	t.Helper()
	sha, err := workspace.Fetch()
	requireErrorContains(t, err, "")
	return sha
}

// prepareTestExecution opens a disposable workspace and registers its cleanup.
func prepareTestExecution(t *testing.T, workspace *Workspace, root, sha string) *Workspace {
	t.Helper()
	execution, err := workspace.PrepareExecutionWorkspace(true, root, sha)
	requireErrorContains(t, err, "")
	t.Cleanup(func() {
		if err := execution.Close(); err != nil {
			t.Error(err)
		}
	})
	return execution
}

// TestOpenWorkspace checks checkout requirements and dirty-file reporting.
func TestOpenWorkspace(t *testing.T) {
	skipRepeated(t)
	hook := captureWorkspaceWarnings(t)
	for _, tc := range []struct {
		name             string
		mode             repoMode
		allowDetached    bool
		wantErr, warning string
	}{
		{"clean main is accepted", cleanMain, false, "", ""},
		{"untracked files are tolerated with a warning", dirtyUntracked, false, "", "operator-untracked.txt"},
		{"unstaged changes are refused", dirtyTracked, false, "staged or unstaged changes", ""},
		{"staged changes are refused", dirtyStaged, false, "staged or unstaged changes", ""},
		{"detached HEAD is refused", detachedMain, false, "detached HEAD", ""},
		{"detached HEAD is accepted with allow-detached", detachedMain, true, "", ""},
		{"non-main branch is refused", featureBranch, false, "not main", ""},
		{"non-main branch is accepted with allow-detached", featureBranch, true, "", ""},
		{"missing origin is refused", originlessMain, false, "no origin remote", ""},
		{"originless main is accepted with allow-detached", originlessMain, true, "", ""},
		{"originless detached checkout is accepted with allow-detached", originlessDetached, true, "", ""},
		{"not a repository", notRepository, false, "not a git repository", ""},
		{"missing directory", missingDirectory, false, "not a directory", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hook.Reset()
			work := createReleaseRepo(t, tc.mode)
			w, err := OpenWorkspace(work, WorkspaceOptions{AllowDetached: tc.allowDetached})
			requireErrorContains(t, err, tc.wantErr)
			if tc.wantErr != "" {
				return
			}
			testhelper.Diff(t, "workspace path", work, w.AbsPath())
			assertContains(t, strings.Join(w.GitEnv(), "\n"), "GIT_TERMINAL_PROMPT=0")
			checkWorkspaceWarning(t, hook, tc.warning)
		})
	}
}

// captureWorkspaceWarnings installs a scoped log hook for workspace assertions.
func captureWorkspaceWarnings(t *testing.T) *logtest.Hook {
	t.Helper()
	logger := logrus.StandardLogger()
	previous := logger.ReplaceHooks(make(logrus.LevelHooks))
	t.Cleanup(func() { logger.ReplaceHooks(previous) })
	return logtest.NewLocal(logger)
}

// checkWorkspaceWarning asserts whether a workspace warning was emitted.
func checkWorkspaceWarning(t *testing.T, hook *logtest.Hook, want string) {
	t.Helper()
	entry := hook.LastEntry()
	if want != "" && (entry == nil || entry.Level != logrus.WarnLevel || !strings.Contains(entry.Message, want)) || want == "" && entry != nil && entry.Level == logrus.WarnLevel {
		t.Errorf("last log entry = %+v, want warning %q", entry, want)
	}
}

// TestWorkspaceRefresh checks that resets and cleaning are confined to the disposable clone.
func TestWorkspaceRefresh(t *testing.T) {
	skipRepeated(t)
	for _, tc := range []struct {
		name              string
		offline, operator bool
		decoy             string
		wantErr           string
	}{
		{name: "refuses operator checkout", operator: true, wantErr: "only allowed inside the disposable execution workspace"},
		{name: "disposable reset fetches origin and drops staged and untracked work"},
		{name: "offline resets to original base", offline: true},
		{name: "inherited Git environment cannot redirect reset or clean", offline: true, decoy: "env"},
		{name: "effective git-dir outside clone blocks refresh", offline: true, decoy: "gitdir", wantErr: "effective repository"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			work := createReleaseRepo(t, dirtyUntracked)
			w := openTestWorkspace(t, work, WorkspaceOptions{Offline: tc.offline})
			if tc.operator {
				requireErrorContains(t, w.Refresh(), tc.wantErr)
				readFile(t, filepath.Join(work, "operator-untracked.txt"))
				return
			}
			base := fetchTestBase(t, w)
			execution := prepareTestExecution(t, w, t.TempDir(), base)
			dir := execution.AbsPath()
			writeRepoFile(t, dir, "staged.txt")
			gitIn(t, dir, "add", ".")
			writeRepoFile(t, dir, "untracked.txt")
			upstream := advanceOrigin(t, work)
			var decoy string
			if tc.decoy != "" {
				decoy = createReleaseRepo(t, dirtyTracked)
				writeRepoFile(t, decoy, "precious.txt")
				switch tc.decoy {
				case "env":
					setDecoyGitEnv(t, decoy)
				case "gitdir":
					dotGit := filepath.Join(dir, ".git")
					requireErrorContains(t, os.RemoveAll(dotGit), "")
					requireErrorContains(t, os.WriteFile(dotGit, []byte("gitdir: "+filepath.Join(decoy, ".git")+"\n"), 0644), "")
				}
			}
			requireErrorContains(t, execution.Refresh(), tc.wantErr)
			if decoy != "" {
				testhelper.Diff(t, "decoy README", "changed\n", readFile(t, filepath.Join(decoy, "README.md")))
				testhelper.Diff(t, "decoy untracked file", "content", readFile(t, filepath.Join(decoy, "precious.txt")))
				if tc.wantErr != "" {
					readFile(t, filepath.Join(dir, "untracked.txt"))
					return
				}
			}
			want := base
			if !tc.offline {
				want = upstream
			}
			assertWorkspaceHead(t, execution, want)
			assertNoWorkspaceChanges(t, dir)
		})
	}
}

// assertWorkspaceHead checks the selected execution commit.
func assertWorkspaceHead(t *testing.T, execution *Workspace, want string) {
	t.Helper()
	got, err := execution.Head()
	requireErrorContains(t, err, "")
	testhelper.Diff(t, "workspace HEAD", want, got)
}

// setDecoyGitEnv attempts to redirect inherited Git commands to a different checkout.
func setDecoyGitEnv(t *testing.T, decoy string) {
	t.Helper()
	t.Setenv("GIT_DIR", filepath.Join(decoy, ".git"))
	t.Setenv("GIT_WORK_TREE", decoy)
	t.Setenv("GIT_INDEX_FILE", filepath.Join(decoy, ".git", "index"))
}

// assertNoWorkspaceChanges checks the index, tracked worktree, and untracked files.
func assertNoWorkspaceChanges(t *testing.T, dir string) {
	t.Helper()
	if changes, err := WorkspaceChanges(dir); err != nil || len(changes) != 0 {
		t.Fatalf("workspace %s changes = %v, error = %v", dir, changes, err)
	}
}

// TestPrepareExecutionWorkspace checks fetched bases, isolation, and creation options.
func TestPrepareExecutionWorkspace(t *testing.T) {
	skipRepeated(t)
	hook := captureWorkspaceWarnings(t)
	for _, tc := range []struct {
		name                                                              string
		mode                                                              repoMode
		offline, customRoot, unavailableOrigin, dryRun, retry, hostileEnv bool
	}{
		{name: "disposable clone is based on refreshed origin/main", mode: staleLocalMain},
		{name: "workspace-dir is honored", mode: staleLocalMain, customRoot: true},
		{name: "offline clone uses HEAD", mode: staleLocalMain, offline: true},
		{name: "clone uses resolved base without refetching origin", mode: staleLocalMain, unavailableOrigin: true},
		{name: "dry run returns operator checkout", mode: cleanMain, dryRun: true},
		{name: "originless clone uses trusted HEAD", mode: originlessDetached},
		{name: "failing generator and staged publication leave operator untouched and retry starts clean", mode: dirtyUntracked, retry: true},
		{name: "hostile GIT_DIR decoy is scrubbed", mode: staleLocalMain, hostileEnv: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			work := createReleaseRepo(t, tc.mode)
			head := gitIn(t, work, "rev-parse", "HEAD")
			w := openTestWorkspace(t, work, WorkspaceOptions{Offline: tc.offline, AllowDetached: true})
			if tc.dryRun {
				execution, err := w.PrepareExecutionWorkspace(false, "", "")
				if err != nil || execution != w {
					t.Fatalf("dry run returned %v, error = %v", execution, err)
				}
				requireErrorContains(t, execution.Close(), "")
				return
			}
			hook.Reset()
			base := fetchTestBase(t, w)
			var warning string
			if tc.mode == originlessDetached {
				warning = "skipping the fetch and trusting the checked-out HEAD"
			}
			checkWorkspaceWarning(t, hook, warning)
			wantBase := head
			if tc.mode == staleLocalMain && !tc.offline {
				wantBase = gitIn(t, work, "rev-parse", "origin/main")
			}
			testhelper.Diff(t, "fetched base", wantBase, base)
			var workspaceDir string
			if tc.customRoot {
				workspaceDir = filepath.Join(t.TempDir(), "workspaces")
			}
			root := cmp.Or(workspaceDir, os.TempDir())
			if tc.unavailableOrigin {
				gitIn(t, work, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "missing.git"))
			}
			if tc.hostileEnv {
				setDecoyGitEnv(t, createReleaseRepo(t, dirtyTracked))
			}
			execution := prepareTestExecution(t, w, workspaceDir, base)
			if execution.AbsPath() == work || !strings.HasPrefix(execution.AbsPath(), root+string(os.PathSeparator)) {
				t.Fatalf("unexpected disposable path: %s", execution.AbsPath())
			}
			assertWorkspaceHead(t, execution, base)
			if wantBase != head {
				readFile(t, filepath.Join(execution.AbsPath(), "merged-upstream.md"))
				if _, err := os.Stat(filepath.Join(work, "merged-upstream.md")); !os.IsNotExist(err) {
					t.Fatalf("operator gained upstream file: %v", err)
				}
			}
			assertNoWorkspaceChanges(t, execution.AbsPath())
			if tc.retry {
				checkExecutionRetry(t, w, execution, workspaceDir, base, head)
			}
		})
	}
}

// checkExecutionRetry simulates a failing generator followed by staging and verifies retry isolation.
func checkExecutionRetry(t *testing.T, operator, execution *Workspace, workspaceDir, base, head string) {
	t.Helper()
	for _, action := range []struct{ script, wantErr string }{
		{"mkdir -p ci-operator/config; echo partial > ci-operator/config/partial.yaml; git add .; exit 73", "exit status 73"},
		{"echo staged > publication.yaml; git add .", ""},
	} {
		cmd := exec.Command("sh", "-ec", action.script)
		cmd.Dir = execution.AbsPath()
		cmd.Env = execution.GitEnv()
		requireErrorContains(t, cmd.Run(), action.wantErr)
	}
	if changes, err := WorkspaceChanges(execution.AbsPath()); err != nil || len(changes) != 2 {
		t.Fatalf("staged changes = %v, error = %v", changes, err)
	}
	requireErrorContains(t, execution.Close(), "")
	work := operator.AbsPath()
	testhelper.Diff(t, "operator status", "?? operator-untracked.txt", gitIn(t, work, "status", "--porcelain"))
	testhelper.Diff(t, "operator untracked file", "content", readFile(t, filepath.Join(work, "operator-untracked.txt")))
	assertWorkspaceHead(t, operator, head)
	retry := prepareTestExecution(t, operator, workspaceDir, base)
	assertNoWorkspaceChanges(t, retry.AbsPath())
	assertWorkspaceHead(t, retry, base)
}
