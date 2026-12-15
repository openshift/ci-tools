package main

import (
	"os"
	"os/exec"
	"slices"
	"testing"
)

func TestConfigBrancherArgs(t *testing.T) {
	testCases := []struct {
		name         string
		repositories []string
		want         []string
	}{
		{
			name: "use the config brancher defaults",
			want: []string{
				"--confirm",
			},
		},
		{
			name: "forward each repository exception",
			repositories: []string{
				"openshift/etcd",
				"openshift/hypershift",
			},
			want: []string{
				"--skip-derived-config-branch", "openshift/etcd",
				"--skip-derived-config-branch", "openshift/hypershift",
				"--confirm",
			},
		},
	}

	for _, testCase := range testCases {
		var opts options
		opts.CurrentRelease = "5.2"
		if err := opts.FutureReleases.Set("5.3"); err != nil {
			t.Fatalf("%s: set future release: %v", testCase.name, err)
		}
		for _, repo := range testCase.repositories {
			if err := opts.skipDerivedConfigBranches.Set(repo); err != nil {
				t.Fatalf("%s: add repository %q: %v", testCase.name, repo, err)
			}
		}
		want := append([]string{
			"--config-dir", "./ci-operator/config",
			"--current-release", "5.2",
			"--skip-periodics",
			"--future-release", "5.3",
		}, testCase.want...)
		if got := opts.configBrancherArgs(); !slices.Equal(got, want) {
			t.Errorf("%s: config-brancher args = %v, want %v", testCase.name, got, want)
		}
	}
}

func TestRunSteps(t *testing.T) {
	testCases := []struct {
		name     string
		commands [][]string

		expectNeedsPushing bool
	}{
		{
			name:     "Command changes something",
			commands: [][]string{{"bash", "-c", "echo change >file"}},

			expectNeedsPushing: true,
		},
		{
			name:     "Command doesn't change anything",
			commands: [][]string{{"true", "true"}},

			expectNeedsPushing: false,
		},
		{
			name:               "First command changes, second reverts, no push",
			commands:           [][]string{{"bash", "-c", "echo change >file"}, {"git", "revert", "HEAD"}},
			expectNeedsPushing: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {

			wd, err := os.Getwd()
			if err != nil {
				t.Fatalf("failed to get current workdir: %v", err)
			}
			t.Cleanup(func() {
				if err := os.Chdir(wd); err != nil {
					t.Errorf("failed to chdir back to original working dir: %v", err)
				}
			})

			tempDir := t.TempDir()
			if err := os.Chdir(tempDir); err != nil {
				t.Fatalf("failed to chdir into tempdir: %v", err)
			}
			for _, cmd := range [][]string{
				{"init"},
				{"config", "user.name", "test"},
				{"config", "user.email", "test@example.com"},
				{"commit", "--allow-empty", "--message", "init"},
			} {
				if out, err := exec.Command("git", cmd...).CombinedOutput(); err != nil {
					t.Fatalf("git command %q failed: %v, out: %s", cmd, err, string(out))
				}
			}
			var steps []step
			for _, command := range tc.commands {
				steps = append(steps, step{command: command[0], arguments: command[1:]})
			}

			needsPushing, err := runSteps(steps, "tests <test@test.com>", os.Stdout, os.Stderr)
			if err != nil {
				t.Fatalf("runSteps failed: %v", err)
			}
			if needsPushing != tc.expectNeedsPushing {
				t.Errorf("expectNeedsPushing: %t, needsPushing: %t", tc.expectNeedsPushing, needsPushing)
			}
		})
	}
}
