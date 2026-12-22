package branchingorchestrator

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

// shimFixture returns a pinned shim directory or a configured creation error.
type shimFixture struct {
	dir string
	err error
}

// create supplies the configured shim result to prowgenCommand.
func (s shimFixture) create() (string, error) { return s.dir, s.err }

// install replaces the shim factory for this test and restores it on cleanup.
func (s shimFixture) install(t *testing.T) {
	t.Helper()
	original := goPathShimDir
	goPathShimDir = s.create
	t.Cleanup(func() { goPathShimDir = original })
}

// pinGoPathShim returns a fixed GOPATH for command-list assertions.
func pinGoPathShim(t *testing.T) string {
	t.Helper()
	s := shimFixture{dir: t.TempDir()}
	s.install(t)
	return s.dir
}

// TestProwgenCommand checks GOPATH-based repo resolution and shim errors.
func TestProwgenCommand(t *testing.T) {
	for _, tc := range []struct {
		name, wantErr string
		blocked, fail bool
	}{
		{name: "real GOPATH path resolves to the workspace and env points at shim"},
		{name: "shim creation failure", fail: true, wantErr: "GOPATH shim"},
		{name: "preexisting release path blocks symlink", blocked: true, wantErr: "symlink"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const tool = "/tools/ci-operator-prowgen"
			repo := t.TempDir()
			shim := shimFixture{dir: t.TempDir()}
			if tc.fail {
				shim.err = os.ErrPermission
			}
			shim.install(t)
			const releaseLink = "src/github.com/openshift/release"
			if tc.blocked {
				writeRepoFile(t, shim.dir, releaseLink)
			}
			cmd, err := prowgenCommand(tool, repo)
			if tc.wantErr != "" {
				requireErrorContains(t, err, tc.wantErr)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if cmd.Path != tool {
				t.Errorf("tool = %s, want %s", cmd.Path, tool)
			}
			if diff := cmp.Diff([]string{"GOPATH=" + shim.dir}, cmd.Env); diff != "" {
				t.Fatalf("env (-want +got):\n%s", diff)
			}
			gopath := strings.TrimPrefix(cmd.Env[0], "GOPATH=")
			link := filepath.Join(gopath, releaseLink)
			if target, err := os.Readlink(link); err != nil || target != repo {
				t.Fatalf("shim target = %q, error = %v, want %s", target, err, repo)
			}
			if target, err := os.Stat(link); err != nil || !target.IsDir() {
				t.Fatalf("shim does not resolve into the workspace: %v", err)
			}
			for _, flag := range []string{"--from-release-repo --to-release-repo", "--registry " + filepath.Join(repo, "ci-operator", "step-registry"), "--managed-repos-config " + filepath.Join(repo, "core-services", "prow", "_managed-repos.yaml")} {
				if !strings.Contains(strings.Join(cmd.Args, " "), flag) {
					t.Errorf("args = %v, want %q", cmd.Args, flag)
				}
			}
		})
	}
}
