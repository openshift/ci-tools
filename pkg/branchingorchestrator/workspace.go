package branchingorchestrator

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/sirupsen/logrus"

	"k8s.io/apimachinery/pkg/util/sets"
)

// Workspace is the openshift/release checkout the engine operates on.
// The workspace opened over the operator's checkout is validated up front
// and never mutated: generate commands and publication staging run in a
// disposable clone returned by PrepareExecutionWorkspace, where reset and
// clean are allowed because the clone is thrown away afterwards.
type Workspace struct {
	absPath    string
	offline    bool
	hasOrigin  bool
	disposable bool
	openedHead string
	baseSHA    string
	tempDir    string
}

// WorkspaceOptions configures workspace validation and behavior.
type WorkspaceOptions struct {
	// Offline skips the fetch of origin/main, for tests and rehearsal
	// runs against a local checkout.
	Offline bool
	// AllowDetached permits operating when HEAD is not main, e.g. for
	// replaying a historical branching against an old SHA.
	AllowDetached bool
}

// OpenWorkspace validates the git checkout at path and returns the
// workspace for it. It requires a git repository and a clean tree
// (untracked files are tolerated with a warning). With an origin remote it
// also requires a main branch and HEAD on main, unless AllowDetached is
// set. Without an origin remote, e.g. a Prow clone, it requires
// AllowDetached and operates on the checked-out HEAD as the base.
func OpenWorkspace(path string, opts WorkspaceOptions) (*Workspace, error) {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve release repo path %s: %w", path, err)
	}
	if info, err := os.Stat(absPath); err != nil || !info.IsDir() {
		return nil, fmt.Errorf("release repo %s is not a directory", absPath)
	}
	w := &Workspace{absPath: absPath, offline: opts.Offline}

	metadata, err := w.git("rev-parse", "--is-inside-work-tree", "--revs-only", "HEAD", "--abbrev-ref=loose", "HEAD")
	fields := strings.Fields(metadata)
	if err != nil || len(fields) == 0 || fields[0] != "true" {
		return nil, fmt.Errorf("release repo %s is not a git repository", absPath)
	}
	var branch string
	if len(fields) == 3 {
		w.openedHead, branch = fields[1], fields[2]
	}
	remotes, err := w.git("remote")
	if err != nil {
		return nil, fmt.Errorf("failed to list the git remotes of %s: %w", absPath, err)
	}
	w.hasOrigin = sets.New[string](strings.Fields(remotes)...).Has("origin")
	if !w.hasOrigin && !opts.AllowDetached {
		return nil, fmt.Errorf("release repo %s has no origin remote; pass --allow-detached to operate on a Prow-style clone using its HEAD as the base", absPath)
	}
	if w.hasOrigin {
		if branch != "main" {
			if _, err := w.git("rev-parse", "--verify", "refs/heads/main"); err != nil {
				return nil, fmt.Errorf("release repo %s has no main branch: %w", absPath, err)
			}
		}
		if branch == "" {
			return nil, fmt.Errorf("failed to determine the HEAD of %s", absPath)
		}
		if branch != "main" && !opts.AllowDetached {
			if branch == "HEAD" {
				return nil, fmt.Errorf("release repo %s is in detached HEAD state, not on main; pass --allow-detached to operate anyway", absPath)
			}
			return nil, fmt.Errorf("release repo %s is on branch %s, not main; pass --allow-detached to operate anyway", absPath, branch)
		}
	}
	dirty, untracked, err := w.treeStatus()
	if err != nil {
		return nil, err
	}
	if len(dirty) > 0 {
		return nil, fmt.Errorf("release repo %s has staged or unstaged changes to tracked files, refusing to operate:\n%s", absPath, strings.Join(dirty, "\n"))
	}
	if len(untracked) > 0 {
		logrus.Warnf("release repo %s has untracked files which later steps must not collide with: %s", absPath, strings.Join(untracked, ", "))
	}
	return w, nil
}

// treeStatus splits the porcelain status into lines about tracked files
// (staged or unstaged changes, listed with their status) and untracked
// paths.
func (w *Workspace) treeStatus() (dirty, untracked []string, err error) {
	status, err := w.git("status", "--porcelain")
	if err != nil {
		return nil, nil, fmt.Errorf("failed to check the tree status of %s: %w", w.absPath, err)
	}
	for _, line := range strings.Split(status, "\n") {
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "?? ") {
			untracked = append(untracked, strings.TrimSpace(line[3:]))
			continue
		}
		dirty = append(dirty, line)
	}
	return dirty, untracked, nil
}

// Fetch refreshes origin/main and returns the SHA the engine bases its
// work on, to be recorded as the base SHA in the state. Offline it skips
// the fetch and returns the current HEAD, which supports rehearsal and
// historical replay against a local checkout. Without an origin remote,
// e.g. a Prow clone, it skips the fetch and trusts the checked-out HEAD,
// which requires AllowDetached to have been passed to OpenWorkspace.
func (w *Workspace) Fetch() (string, error) {
	if w.offline {
		logrus.Info("offline mode: skipping git fetch, using HEAD as the base SHA")
		if w.openedHead != "" {
			return w.openedHead, nil
		}
		return w.Head()
	}
	if !w.hasOrigin {
		sha := w.openedHead
		if sha == "" {
			var err error
			sha, err = w.Head()
			if err != nil {
				return "", err
			}
		}
		logrus.Warnf("release repo %s has no origin remote, skipping the fetch and trusting the checked-out HEAD %s as the base SHA", w.absPath, sha)
		return sha, nil
	}
	if _, err := w.git("fetch", "origin", "main"); err != nil {
		return "", fmt.Errorf("failed to fetch origin/main in %s: %w", w.absPath, err)
	}
	sha, err := w.git("rev-parse", "origin/main")
	if err != nil {
		return "", fmt.Errorf("failed to resolve origin/main in %s: %w", w.absPath, err)
	}
	return strings.TrimSpace(sha), nil
}

// AbsPath returns the absolute path of the workspace checkout.
func (w *Workspace) AbsPath() string {
	return w.absPath
}

// Head returns the SHA the workspace is currently checked out at, so
// receipts can record the SHA the engine actually executed against.
func (w *Workspace) Head() (string, error) {
	sha, err := w.git("rev-parse", "HEAD")
	if err != nil {
		return "", fmt.Errorf("failed to resolve HEAD of %s: %w", w.absPath, err)
	}
	return strings.TrimSpace(sha), nil
}

// PrepareExecutionWorkspace returns the workspace the engine executes
// generate commands on. Without confirm it returns the operator's checkout
// itself, which is only read, since a dry run executes no commands. With
// confirm it uses the base SHA from Fetch and clones the checkout into a
// fresh directory under workspaceDir, or under the OS temporary directory
// when workspaceDir is empty, checks the clone out (detached) at the base
// SHA and returns a disposable workspace for it, so the operator's
// checkout is never modified. Close discards the clone.
func (w *Workspace) PrepareExecutionWorkspace(confirm bool, workspaceDir, baseSHA string) (*Workspace, error) {
	if !confirm {
		logrus.Infof("dry run: reading the release repo checkout %s without executing any command in it", w.absPath)
		return w, nil
	}
	root := workspaceDir
	if root == "" {
		root = os.TempDir()
	}
	if err := os.MkdirAll(root, 0755); err != nil {
		return nil, fmt.Errorf("failed to create the execution workspace directory %s: %w", root, err)
	}
	root, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("resolve absolute execution workspace directory: %w", err)
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return nil, fmt.Errorf("resolve execution workspace directory: %w", err)
	}
	tmp, err := os.MkdirTemp(root, "branching-orchestrator-")
	if err != nil {
		return nil, fmt.Errorf("failed to create the execution workspace directory under %s: %w", root, err)
	}
	execution := &Workspace{
		absPath:    filepath.Join(tmp, "release"),
		offline:    w.offline,
		hasOrigin:  w.hasOrigin,
		disposable: true,
		baseSHA:    baseSHA,
		tempDir:    tmp,
	}
	cmd := exec.Command("git", "clone", "--quiet", "--no-checkout", w.absPath, execution.absPath)
	cmd.Env = w.GitEnv()
	if out, err := cmd.CombinedOutput(); err != nil {
		execution.Close()
		return nil, fmt.Errorf("failed to clone %s into %s: %w: %s", w.absPath, execution.absPath, err, strings.TrimSpace(string(out)))
	}
	if _, err := execution.verifyRepository(); err != nil {
		execution.Close()
		return nil, err
	}
	// Point the clone at the real remote, so a refresh between steps
	// fetches the live main instead of the operator's local branches.
	if w.hasOrigin {
		url, err := w.git("remote", "get-url", "origin")
		if err != nil {
			execution.Close()
			return nil, fmt.Errorf("failed to resolve the origin URL of %s: %w", w.absPath, err)
		}
		if _, err := execution.git("remote", "set-url", "origin", strings.TrimSpace(url)); err != nil {
			execution.Close()
			return nil, fmt.Errorf("failed to point the execution clone at the origin remote: %w", err)
		}
	}
	if _, err := execution.git("checkout", "--detach", baseSHA); err != nil {
		execution.Close()
		return nil, fmt.Errorf("failed to check out the base %s in the execution workspace: %w", baseSHA, err)
	}
	logrus.Infof("executing generate commands in the disposable clone %s at base %s", execution.absPath, baseSHA)
	return execution, nil
}

// Close discards a disposable execution workspace by removing its
// temporary directory; the workspace over the operator's checkout is left
// in place and Close on it is a no-op.
func (w *Workspace) Close() error {
	if !w.disposable {
		return nil
	}
	return os.RemoveAll(w.tempDir)
}

// verifyRepository refuses to mutate a checkout with Git metadata or a worktree outside it and returns its HEAD SHA, if any.
func (w *Workspace) verifyRepository() (string, error) {
	root, err := filepath.EvalSymlinks(w.absPath)
	if err != nil {
		return "", fmt.Errorf("resolve workspace %s: %w", w.absPath, err)
	}
	if w.disposable && root != w.absPath {
		return "", fmt.Errorf("refusing to mutate %s: disposable workspace resolves to %s", w.absPath, root)
	}
	flags := []string{"--git-dir", "--git-common-dir", "--show-toplevel"}
	out, err := w.git("rev-parse", "--path-format=absolute", flags[0], flags[1], flags[2], "--revs-only", "HEAD")
	if err != nil {
		return "", fmt.Errorf("verify effective repository in %s: %w", root, err)
	}
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if len(lines) < len(flags) {
		return "", fmt.Errorf("verify effective repository in %s: missing repository paths", root)
	}
	if len(lines) != len(flags)+1 || !mergeSHAPattern.MatchString(lines[len(flags)]) || strings.Contains(root, "\n") {
		// Each path may contain newlines; use separately framed outputs when ambiguous.
		lines = nil
		for _, flag := range flags {
			path, err := w.git("rev-parse", "--path-format=absolute", flag)
			if err != nil {
				return "", fmt.Errorf("verify effective repository in %s: %w", root, err)
			}
			lines = append(lines, strings.TrimSuffix(path, "\n"))
		}
		head, err := w.Head()
		if err != nil {
			logrus.WithError(err).Debug("effective repository has no resolved HEAD")
		}
		lines = append(lines, head)
	}
	for i, flag := range flags {
		path, err := filepath.EvalSymlinks(lines[i])
		if err != nil {
			return "", fmt.Errorf("resolve effective repository %s: %w", flag, err)
		}
		rel, err := filepath.Rel(root, path)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || (flag == "--show-toplevel" && rel != ".") {
			return "", fmt.Errorf("refusing to mutate %s: effective repository %s resolves to %s", root, flag, path)
		}
	}
	return lines[len(flags)], nil
}

// Refresh resets a disposable execution workspace to the current
// origin/main: it fetches (skipped offline), hard-resets to the fetched
// SHA, or to the recorded base offline, and removes untracked files. It is
// called between steps whose dependency PRs merged in the meantime, so a
// step like cut:image-mirrors-pr runs from post-merge main. It refuses on
// the workspace over the operator's checkout: reset and clean are only
// allowed inside the engine-owned clone, which is disposable by
// construction, and must never touch the operator's files.
func (w *Workspace) Refresh() error {
	if !w.disposable {
		return fmt.Errorf("refusing to refresh %s: reset and clean are only allowed inside the disposable execution workspace", w.absPath)
	}
	if _, err := w.verifyRepository(); err != nil {
		return err
	}
	target := w.baseSHA
	if !w.offline && w.hasOrigin {
		if _, err := w.git("fetch", "origin", "main"); err != nil {
			return fmt.Errorf("failed to fetch origin/main in %s: %w", w.absPath, err)
		}
		sha, err := w.git("rev-parse", "origin/main")
		if err != nil {
			return fmt.Errorf("failed to resolve origin/main in %s: %w", w.absPath, err)
		}
		target = strings.TrimSpace(sha)
	}
	if _, err := w.git("reset", "--hard", target); err != nil {
		return fmt.Errorf("failed to reset %s to %s: %w", w.absPath, target, err)
	}
	if _, err := w.git("clean", "-fd"); err != nil {
		return fmt.Errorf("failed to clean untracked files in %s: %w", w.absPath, err)
	}
	w.baseSHA = target
	return nil
}

// GitEnv returns the environment used for git commands against the
// workspace. It disables terminal prompts so missing credentials fail promptly.
func (w *Workspace) GitEnv() []string {
	return workspaceEnvironment([]string{"GIT_TERMINAL_PROMPT=0"})
}

// workspaceEnvironment strips Git's repository-local environment and config
// overrides from both the inherited environment and explicit command overlays.
func workspaceEnvironment(overrides []string) []string {
	var env []string
	for _, assignment := range append(os.Environ(), overrides...) {
		key, _, _ := strings.Cut(assignment, "=")
		switch key {
		case "GIT_DIR", "GIT_WORK_TREE", "GIT_IMPLICIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_INDEX_FILE",
			"GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_QUARANTINE_PATH",
			"GIT_NAMESPACE", "GIT_CEILING_DIRECTORIES", "GIT_DISCOVERY_ACROSS_FILESYSTEM",
			"GIT_PREFIX", "GIT_INTERNAL_SUPER_PREFIX", "GIT_GRAFT_FILE", "GIT_SHALLOW_FILE",
			"GIT_REPLACE_REF_BASE", "GIT_NO_REPLACE_OBJECTS", "GIT_CONFIG", "GIT_CONFIG_COUNT", "GIT_CONFIG_PARAMETERS":
			continue
		}
		if strings.HasPrefix(key, "GIT_CONFIG_KEY_") || strings.HasPrefix(key, "GIT_CONFIG_VALUE_") {
			continue
		}
		env = append(env, assignment)
	}
	return env
}

// git runs a git command in the workspace and returns its combined
// output, wrapping failures with the output for diagnosis.
func (w *Workspace) git(args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = w.absPath
	cmd.Env = w.GitEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("git %s failed: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}
