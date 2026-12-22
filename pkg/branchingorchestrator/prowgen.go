package branchingorchestrator

import (
	"fmt"
	"os"
	"path/filepath"
)

// appendJobRegen appends the shared job-regeneration sequence to commands.
func appendJobRegen(commands []Command, tools map[string]string, repo string) ([]Command, error) {
	prowgen, err := prowgenCommand(tools["ci-operator-prowgen"], repo)
	if err != nil {
		return nil, err
	}
	return append(commands,
		Command{
			Path: tools["determinize-ci-operator"],
			Args: []string{"--config-dir", filepath.Join(repo, "ci-operator", "config"), "--confirm"},
		},
		prowgen,
		Command{
			Path: tools["python3"],
			Args: []string{privateMultiJobsScript, "."},
		},
		Command{
			Path: tools["sanitize-prow-jobs"],
			Args: []string{"--prow-jobs-dir", filepath.Join(repo, "ci-operator", "jobs"), "--config-path", filepath.Join(repo, "core-services", "sanitize-prow-jobs", "_config.yaml")},
		},
	), nil
}

// goPathShimDir creates the per-run GOPATH shim directory for
// ci-operator-prowgen; a hook so tests can pin its location.
var goPathShimDir = defaultGoPathShimDir

// defaultGoPathShimDir creates a unique temp directory named
// branching-gopath-*, the GOPATH shim of one prowgen invocation.
func defaultGoPathShimDir() (string, error) {
	return os.MkdirTemp("", "branching-gopath-")
}

// prowgenCommand builds the ci-operator-prowgen invocation regenerating
// the job files of the release repo workspace at repo. prowgen ignores
// the workspace path for --from-release-repo/--to-release-repo and
// resolves both under $GOPATH/src/github.com/openshift/release (see
// cmd/ci-operator-prowgen), so the command carries a per-run GOPATH shim
// whose src/github.com/openshift/release entry is a symlink to the
// workspace; this also works when the workspace is a worktree at an
// arbitrary path. The absolute --registry and --managed-repos-config
// arguments keep pointing at the real workspace. The shim directory is a
// temp dir that is deliberately not cleaned up, so post-mortems can
// follow the symlink; it holds nothing but the directory tree with the
// symlink.
func prowgenCommand(tool, repo string) (Command, error) {
	shim, err := goPathShimDir()
	if err != nil {
		return Command{}, fmt.Errorf("failed to create the GOPATH shim for ci-operator-prowgen: %w", err)
	}
	releaseLinkParent := filepath.Join(shim, "src", "github.com", "openshift")
	if err := os.MkdirAll(releaseLinkParent, 0755); err != nil {
		return Command{}, fmt.Errorf("failed to create %s: %w", releaseLinkParent, err)
	}
	releaseLink := filepath.Join(releaseLinkParent, "release")
	if err := os.Symlink(repo, releaseLink); err != nil {
		return Command{}, fmt.Errorf("failed to symlink %s to the release repo %s: %w", releaseLink, repo, err)
	}
	return Command{
		Path: tool,
		Args: []string{
			"--from-release-repo", "--to-release-repo",
			"--registry", filepath.Join(repo, "ci-operator", "step-registry"),
			"--managed-repos-config", filepath.Join(repo, "core-services", "prow", "_managed-repos.yaml"),
			"--known-infra-file", "infra-build-farm-periodics.yaml",
			"--known-infra-file", "infra-periodics.yaml",
			"--known-infra-file", "infra-periodics-migrated.yaml",
			"--known-infra-file", "infra-image-mirroring.yaml",
			"--known-infra-file", "infra-periodics-origin-release-images.yaml",
		},
		Env: []string{"GOPATH=" + shim},
	}, nil
}
