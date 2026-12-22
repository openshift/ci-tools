package branchingorchestrator

import (
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/sirupsen/logrus"
)

// prePhaseTools lists the executables the pre phase needs. They are
// resolved up front so a run fails before executing anything when one of
// them is missing.
var prePhaseTools = []string{
	"rpm-deps-mirroring-services",
	"generated-release-gating-jobs",
	"release-controller-config-manager",
	"determinize-ci-operator",
	"ci-operator-prowgen",
	"sanitize-prow-jobs",
	"python3",
	"git",
	"prcreator",
}

// laterPhaseTools lists the executables the cut and post phases will need.
// They are already part of tool resolution so their --tool.<name> override
// flags exist.
var laterPhaseTools = []string{
	"ci-operator-config-mirror",
	"config-brancher",
	"promoted-image-governor",
}

// cutMainStepTools lists the executables the cut:main-pr step invokes.
var cutMainStepTools = []string{
	"config-brancher",
	"ci-operator-config-mirror",
	"determinize-ci-operator",
	"ci-operator-prowgen",
	"python3",
	"sanitize-prow-jobs",
	"prcreator",
}

// cutImageMirrorsStepTools lists the executables the cut:image-mirrors-pr
// step invokes.
var cutImageMirrorsStepTools = []string{
	"promoted-image-governor",
	"prcreator",
}

// postEditStepTools lists the executables the edit-only post-branching
// steps (jira-validation, merge-blockers-config, fast-forward-config,
// auto-config-brancher-config) invoke.
var postEditStepTools = []string{
	"prcreator",
}

// postImageMappingsStepTools lists the executables the post:image-mappings
// step invokes.
var postImageMappingsStepTools = []string{
	"promoted-image-governor",
	"prcreator",
}

// postBootstrapStepTools lists the executables the post:bootstrap step
// invokes.
var postBootstrapStepTools = []string{
	"config-brancher",
	"ci-operator-config-mirror",
	"rpm-deps-mirroring-services",
	"determinize-ci-operator",
	"ci-operator-prowgen",
	"python3",
	"sanitize-prow-jobs",
	"prcreator",
}

// ToolNames returns every tool name the orchestrator knows, sorted, for
// registering the --tool.<name> override flags.
func ToolNames() []string {
	names := append(append([]string{}, prePhaseTools...), laterPhaseTools...)
	sort.Strings(names)
	return names
}

// ToolResolver maps tool names to executable paths. An explicit override
// (from --tool.<name>=/path) wins, then the tools dir (--tools-dir), then a
// PATH lookup.
type ToolResolver struct {
	overrides map[string]string
	toolsDir  string
}

// NewToolResolver returns a resolver applying the explicit overrides
// (entries of the form name=path, later entries win) before falling back to
// the tools dir and the PATH.
func NewToolResolver(overrides []string, toolsDir string) (*ToolResolver, error) {
	resolver := &ToolResolver{overrides: map[string]string{}, toolsDir: toolsDir}
	for _, override := range overrides {
		name, toolPath, found := strings.Cut(override, "=")
		if !found || name == "" || toolPath == "" {
			return nil, fmt.Errorf("invalid tool override %q, expected --tool.<name>=/path", override)
		}
		resolver.overrides[name] = toolPath
	}
	return resolver, nil
}

// toolPath resolves one tool name to its executable path: the explicit
// override first, then an executable file of that name in the tools dir,
// then the PATH.
func (r *ToolResolver) toolPath(name string) (string, error) {
	if override, ok := r.overrides[name]; ok {
		if isExecutable(override) {
			return filepath.Abs(override)
		}
		return "", fmt.Errorf("tool override %s is not executable", override)
	}
	if r.toolsDir != "" {
		candidate := filepath.Join(r.toolsDir, name)
		if isExecutable(candidate) {
			return filepath.Abs(candidate)
		}
	}
	return exec.LookPath(name)
}

// isExecutable reports whether path names a regular file with an execute bit.
func isExecutable(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && info.Mode()&0111 != 0
}

// Resolve resolves all given tool names, failing with an error that lists
// every missing tool, so a run aborts before executing anything.
func (r *ToolResolver) Resolve(names []string) (map[string]string, error) {
	paths := make(map[string]string, len(names))
	var missing []string
	for _, name := range names {
		resolved, err := r.toolPath(name)
		if err != nil {
			missing = append(missing, name)
			continue
		}
		paths[name] = resolved
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return nil, fmt.Errorf("missing tools: %s (provide them with --tool.<name>=/path, --tools-dir or the PATH)", strings.Join(missing, ", "))
	}
	return paths, nil
}

// ResolveDryRun resolves the given tool names for printing commands without
// executing them: a tool that cannot be found maps to its bare name so the
// command list stays printable. The missing names are returned so the
// caller can warn about them.
func (r *ToolResolver) ResolveDryRun(names []string) (map[string]string, []string) {
	paths := make(map[string]string, len(names))
	var missing []string
	for _, name := range names {
		resolved, err := r.toolPath(name)
		if err != nil {
			paths[name] = name
			missing = append(missing, name)
			continue
		}
		paths[name] = resolved
	}
	return paths, missing
}

// Change is one entry of the git porcelain status of the workspace.
type Change struct {
	// Status holds the two-letter porcelain status, e.g. "A ", " M", "??" or "R ".
	Status string
	// Path is the path of the changed file; for renames it is the new path.
	Path string
	// RenamedFrom is the previous path of a rename, empty otherwise.
	RenamedFrom string
}

// WorkspaceChanges returns the porcelain changes of the git repository at
// dir, including every untracked file individually, so a completely new
// directory is not collapsed into a single entry. It uses the NUL-delimited
// porcelain format, so paths with spaces or unusual characters are literal
// and rename entries are unambiguous.
func WorkspaceChanges(dir string) ([]Change, error) {
	cmd := exec.Command("git", "status", "--porcelain", "-z", "--untracked-files=all")
	cmd.Dir = dir
	cmd.Env = workspaceEnvironment(nil)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("failed to check the tree status of %s: %w: %s", dir, err, strings.TrimSpace(string(out)))
	}
	return ParsePorcelainZ(string(out)), nil
}

// ParsePorcelainZ parses NUL-delimited git status --porcelain -z output
// into changes. Every entry is a "XY <path>" record terminated by a NUL
// byte, with the paths taken literally (no quoting or escaping), so names
// with spaces or unusual characters survive intact. Rename and copy
// entries carry a second NUL-terminated field holding the original path,
// which ends up in RenamedFrom, with Path being the new path.
func ParsePorcelainZ(status string) []Change {
	fields := strings.Split(status, "\x00")
	var changes []Change
	for i := 0; i < len(fields); i++ {
		field := fields[i]
		if len(field) < 3 {
			continue
		}
		change := Change{Status: field[:2], Path: field[3:]}
		if strings.ContainsAny(change.Status, "RC") && i+1 < len(fields) {
			change.RenamedFrom = fields[i+1]
			i++
		}
		changes = append(changes, change)
	}
	return changes
}

// stepAllowlist holds the changed-path allowlist per step ID: a change is
// allowed when its path matches one of the entries, where "*" matches
// exactly one path segment and the entry matches a path prefix.
var stepAllowlist = map[string][]string{
	"pre:configs-pr": {
		"ci-operator/config/",
		"ci-operator/jobs/",
		"core-services/release-controller/",
		"clusters/build-clusters/*/release-controller/",
		"clusters/app.ci/release-controller/",
		"hack/generators/release-controllers/",
	},
	"cut:main-pr": {
		"ci-operator/config/",
		"ci-operator/jobs/",
		"core-services/jira-lifecycle-plugin/config.yaml",
		"clusters/core-ci/repo-brancher-controller/",
	},
	"cut:image-mirrors-pr": {
		"core-services/image-mirroring/",
	},
	"post:jira-validation": {
		"core-services/jira-lifecycle-plugin/config.yaml",
	},
	"post:merge-blockers-config": {
		"ci-operator/jobs/infra-periodics.yaml",
	},
	"post:fast-forward-config": {
		"clusters/core-ci/repo-brancher-controller/",
	},
	"post:auto-config-brancher-config": {
		"ci-operator/jobs/infra-periodics.yaml",
	},
	"post:image-mappings": {
		"core-services/image-mirroring/",
	},
	"post:bootstrap": {
		"ci-operator/config/",
		"ci-operator/jobs/",
		"core-services/release-controller/_repos/",
	},
}

// ValidateChangedPaths validates the porcelain changes of a step: every
// changed path must match the step's allowlist and no file may be deleted
// unless its path mentions the next version, since deleting old-version
// files is a red flag. It returns an error listing the offending paths.
func ValidateChangedPaths(stepID, nextVersion string, changes []Change) error {
	version := regexp.MustCompile(`(^|[^0-9])` + regexp.QuoteMeta(nextVersion) + `([^0-9]|$)`)
	var outside, deleted []string
	for _, change := range changes {
		paths := []string{change.Path}
		if change.RenamedFrom != "" {
			paths = append(paths, change.RenamedFrom)
		}
		for _, changed := range paths {
			if !pathAllowed(changed, stepAllowlist[stepID]) {
				outside = append(outside, changed)
			}
		}
		if isDeletion(change) {
			deletedFrom := change.Path
			if strings.Contains(change.Status, "R") && change.RenamedFrom != "" {
				deletedFrom = change.RenamedFrom
			}
			if nextVersion == "" || !version.MatchString(deletedFrom) {
				deleted = append(deleted, deletedFrom)
			}
		}
	}
	var errs []string
	if len(outside) > 0 {
		sort.Strings(outside)
		errs = append(errs, fmt.Sprintf("changed paths outside the allowlist of step %s:\n  %s", stepID, strings.Join(outside, "\n  ")))
	}
	if len(deleted) > 0 {
		sort.Strings(deleted)
		errs = append(errs, fmt.Sprintf("deleted files not mentioning the next version %s:\n  %s", nextVersion, strings.Join(deleted, "\n  ")))
	}
	if len(errs) > 0 {
		return fmt.Errorf("%s", strings.Join(errs, "\n"))
	}
	return nil
}

// isDeletion reports whether the change deletes a tracked file, either
// outright or as the source side of a rename.
func isDeletion(change Change) bool {
	if strings.Contains(change.Status, "D") {
		return true
	}
	return strings.Contains(change.Status, "R") && change.RenamedFrom != ""
}

// pathAllowed reports whether the changed path matches one of the allowlist
// entries. An entry matches a path prefix, with "*" matching exactly one
// path segment.
func pathAllowed(changed string, entries []string) bool {
	for _, entry := range entries {
		if matchesPathPrefix(changed, strings.TrimSuffix(entry, "/")) {
			return true
		}
	}
	return false
}

// matchesPathPrefix reports whether the path starts with the pattern
// segments, "*" in the pattern matching exactly one path segment.
func matchesPathPrefix(changed, pattern string) bool {
	pathSegments := strings.Split(changed, "/")
	patternSegments := strings.Split(pattern, "/")
	if len(pathSegments) < len(patternSegments) {
		return false
	}
	for i, segment := range patternSegments {
		matched, err := path.Match(segment, pathSegments[i])
		if err != nil || !matched {
			return false
		}
	}
	return true
}

// ChangedPathSummary renders the changed file count per top-level directory,
// for the PR message.
func ChangedPathSummary(changes []Change) string {
	counts := map[string]int{}
	for _, change := range changes {
		topLevel := "(root)"
		if segments := strings.SplitN(change.Path, "/", 2); len(segments) == 2 {
			topLevel = segments[0]
		}
		counts[topLevel]++
	}
	dirs := make([]string, 0, len(counts))
	for dir := range counts {
		dirs = append(dirs, dir)
	}
	sort.Strings(dirs)
	var lines []string
	for _, dir := range dirs {
		lines = append(lines, fmt.Sprintf("- %s: %d file(s)", dir, counts[dir]))
	}
	if len(lines) == 0 {
		return "- (no changes)"
	}
	return strings.Join(lines, "\n")
}

// resolveTools resolves the given tool names for the run mode: with confirm
// it fails hard listing every missing tool, in a dry run it falls back to
// the bare tool names and warns, so the command list stays printable.
func resolveTools(resolver *ToolResolver, confirm bool, names []string) (map[string]string, error) {
	if resolver == nil {
		resolver = &ToolResolver{}
	}
	if confirm {
		return resolver.Resolve(names)
	}
	paths, missing := resolver.ResolveDryRun(names)
	if len(missing) > 0 {
		sort.Strings(missing)
		logrus.Warnf("tools not found, printing their bare names: %s", strings.Join(missing, ", "))
	}
	return paths, nil
}
