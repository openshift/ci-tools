package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/sirupsen/logrus"
	logrustest "github.com/sirupsen/logrus/hooks/test"

	coreapi "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	coreclientset "k8s.io/client-go/kubernetes/typed/core/v1"

	"github.com/openshift/ci-tools/pkg/api"
)

func TestManageCLI(t *testing.T) {
	testCases := []struct {
		testName string
		cliDir   string
		expected string
	}{
		{
			testName: "CLI Directory Set",
			cliDir:   "/usr/local/bin/oc",
			expected: os.Getenv("PATH") + ":/usr/local/bin/oc",
		},
		{
			testName: "CLI Directory Not Set",
			expected: os.Getenv("PATH"),
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.testName, func(t *testing.T) {
			originalPath := os.Getenv("PATH")

			defer os.Setenv("PATH", originalPath)

			cmd := exec.Command("echo")
			cmd.Env = os.Environ()

			if testCase.cliDir != "" {
				os.Setenv(api.CliEnv, testCase.cliDir)
				defer os.Unsetenv(api.CliEnv)
			}

			manageCLI(cmd)

			actualPath := ""
			for _, env := range cmd.Env {
				if after, ok := strings.CutPrefix(env, "PATH="); ok {
					actualPath = after
				}
			}

			if actualPath != testCase.expected {
				t.Fatalf("expected PATH to be %q, got %q", testCase.expected, actualPath)
			}
		})
	}
}

const NonWritableMode os.FileMode = 0555

func TestManageHome(t *testing.T) {
	fileModePtr := func(fm os.FileMode) *os.FileMode { return &fm }

	testCases := []struct {
		testName    string
		homeSet     bool
		expectedEnv []string
		fileMode    *os.FileMode
	}{
		{
			testName: "Home Set",
			homeSet:  true,
		},
		{
			testName:    "Home Not Set",
			homeSet:     false,
			expectedEnv: []string{"HOME=/alabama"},
		},
		{
			testName:    "Home Set Not Writable",
			homeSet:     true,
			expectedEnv: []string{"HOME=/alabama"},
			fileMode:    fileModePtr(NonWritableMode),
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.testName, func(t *testing.T) {
			cmd := exec.Command("fake")
			dir := t.TempDir()

			expectedHome := dir
			if len(testCase.expectedEnv) > 0 {
				for _, env := range testCase.expectedEnv {
					if after, ok := strings.CutPrefix(env, "HOME="); ok {
						expectedHome = after
					}
				}
			}

			if testCase.homeSet {
				os.Setenv("HOME", dir)
			}

			if testCase.fileMode != nil {
				if err := os.Chmod(dir, *testCase.fileMode); err != nil {
					t.Fatalf("Failed to set permission %d on %s: %v", *testCase.fileMode, dir, err)
				}
			}

			home := manageHome(cmd)

			if home != expectedHome {
				t.Fatalf("expected home %q but got %q\n", expectedHome, home)
			}

			if diff := cmp.Diff(cmd.Env, testCase.expectedEnv); diff != "" {
				t.Fatalf("unexpected env: %q\n", diff)
			}
		})
	}
}

// fakeSecretClient is a SecretInterface that records the secrets Update was
// called with and either succeeds or fails. Every other method is
// unimplemented and panics when called.
type fakeSecretClient struct {
	coreclientset.SecretInterface
	fail    bool
	updates []*coreapi.Secret
}

func (c *fakeSecretClient) Update(_ context.Context, secret *coreapi.Secret, _ metav1.UpdateOptions) (*coreapi.Secret, error) {
	c.updates = append(c.updates, secret)
	if c.fail {
		return nil, errors.New("injected secret update failure")
	}
	return secret, nil
}

// loggedError is an error the standard logger emitted, reduced to the parts
// entrypoint-wrapper promises its consumers.
type loggedError struct {
	Message string
	Fields  logrus.Fields
}

// loggedErrors returns the errors hook captured, oldest first.
func loggedErrors(t *testing.T, hook *logrustest.Hook) []loggedError {
	t.Helper()
	var logged []loggedError
	for _, entry := range hook.AllEntries() {
		if entry.Level != logrus.ErrorLevel {
			continue
		}
		logged = append(logged, loggedError{Message: entry.Message, Fields: entry.Data})
	}
	return logged
}

func TestWrappedExitCode(t *testing.T) {
	startFailure := exec.Command("/this-binary-does-not-exist").Run()
	if startFailure == nil {
		t.Fatal("expected starting a non-existent binary to fail")
	}
	exitFailure := exec.Command("/bin/sh", "-c", "exit 3").Run()
	if exitFailure == nil {
		t.Fatal("expected a command exiting 3 to fail")
	}

	testCases := []struct {
		name     string
		exitCode int
		err      error
		expected int
	}{
		{
			name:     "command succeeded",
			exitCode: 0,
			expected: 0,
		},
		{
			name:     "command exited non-zero",
			exitCode: 3,
			err:      exitFailure,
			expected: 3,
		},
		{
			name:     "command exited non-zero through a wrapped error",
			exitCode: 3,
			err:      fmt.Errorf("failed to execute wrapped command: %w", exitFailure),
			expected: 3,
		},
		{
			name:     "command never started",
			exitCode: errorCode,
			err:      startFailure,
			expected: notRunExitCode,
		},
		{
			name:     "wrapper failed before starting the command",
			exitCode: errorCode,
			err:      errors.New("failed to create Git configuration"),
			expected: notRunExitCode,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			if actual := wrappedExitCode(testCase.exitCode, testCase.err); actual != testCase.expected {
				t.Errorf("expected exit code %d, got %d", testCase.expected, actual)
			}
		})
	}
}

// expectedWrapperFailure is the record run is expected to log when the shared
// directory update fails after a wrapped command that exited with the given
// code.
func expectedWrapperFailure(wrappedExitCode int) []loggedError {
	return []loggedError{{
		Message: "Wrapper failed after the wrapped command exited",
		Fields:  logrus.Fields{"phase": sharedDirSecretUpdatePhase, "wrapped_exit_code": wrappedExitCode},
	}}
}

func TestRun(t *testing.T) {
	sharedDirData := map[string][]byte{"shared-file": []byte("shared-content")}

	testCases := []struct {
		name               string
		command            []string
		missingSharedDir   bool
		updateSharedDir    bool
		updateFails        bool
		expectedExitCode   int
		expectedError      string
		expectedSecretData []map[string][]byte
		expectedLogged     []loggedError
	}{
		{
			name:               "wrapped command and shared directory update both succeed",
			command:            []string{"/bin/sh", "-c", "exit 0"},
			updateSharedDir:    true,
			expectedExitCode:   0,
			expectedSecretData: []map[string][]byte{sharedDirData},
		},
		{
			name:               "shared directory update fails after the wrapped command succeeded",
			command:            []string{"/bin/sh", "-c", "exit 0"},
			updateSharedDir:    true,
			updateFails:        true,
			expectedExitCode:   errorCode,
			expectedError:      "failed to create/update secret",
			expectedSecretData: []map[string][]byte{sharedDirData},
			expectedLogged:     expectedWrapperFailure(0),
		},
		{
			name:               "wrapped command fails and shared directory update succeeds",
			command:            []string{"/bin/sh", "-c", "exit 3"},
			updateSharedDir:    true,
			expectedExitCode:   3,
			expectedError:      "failed to execute wrapped command",
			expectedSecretData: []map[string][]byte{sharedDirData},
		},
		{
			name:               "wrapped command and shared directory update both fail",
			command:            []string{"/bin/sh", "-c", "exit 3"},
			updateSharedDir:    true,
			updateFails:        true,
			expectedExitCode:   errorCode,
			expectedError:      "failed to create/update secret",
			expectedSecretData: []map[string][]byte{sharedDirData},
			expectedLogged:     expectedWrapperFailure(3),
		},
		{
			name:               "wrapped command never starts and shared directory update fails",
			command:            []string{"/this-binary-does-not-exist"},
			updateSharedDir:    true,
			updateFails:        true,
			expectedExitCode:   errorCode,
			expectedError:      "failed to start main process",
			expectedSecretData: []map[string][]byte{sharedDirData},
			expectedLogged:     expectedWrapperFailure(notRunExitCode),
		},
		{
			name:             "shared directory update is disabled",
			command:          []string{"/bin/sh", "-c", "exit 0"},
			updateSharedDir:  false,
			updateFails:      true,
			expectedExitCode: 0,
		},
		{
			name:             "shared directory cannot be copied before the wrapped command runs",
			command:          []string{"/bin/sh", "-c", "exit 0"},
			missingSharedDir: true,
			updateSharedDir:  true,
			updateFails:      true,
			expectedExitCode: errorCode,
			expectedError:    "failed to copy secret mount",
		},
	}

	hook := logrustest.NewGlobal()
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			hook.Reset()
			t.Setenv("HOME", t.TempDir())
			srcPath := filepath.Join(t.TempDir(), "shared")
			if !testCase.missingSharedDir {
				if err := os.Mkdir(srcPath, 0755); err != nil {
					t.Fatalf("failed to create the shared directory: %v", err)
				}
				if err := os.WriteFile(filepath.Join(srcPath, "shared-file"), []byte("shared-content"), 0644); err != nil {
					t.Fatalf("failed to seed the shared directory: %v", err)
				}
			}
			client := &fakeSecretClient{fail: testCase.updateFails}
			o := &options{
				name:            "job-name-safe",
				srcPath:         srcPath,
				dstPath:         filepath.Join(t.TempDir(), "secret"),
				updateSharedDir: testCase.updateSharedDir,
				cmd:             testCase.command,
				client:          client,
			}

			exitCode, err := o.run()

			if exitCode != testCase.expectedExitCode {
				t.Errorf("expected exit code %d, got %d", testCase.expectedExitCode, exitCode)
			}
			switch {
			case err == nil && testCase.expectedError != "":
				t.Errorf("expected an error containing %q, got none", testCase.expectedError)
			case err != nil && testCase.expectedError == "":
				t.Errorf("unexpected error: %v", err)
			case err != nil && !strings.Contains(err.Error(), testCase.expectedError):
				t.Errorf("expected an error containing %q, got %q", testCase.expectedError, err.Error())
			}
			var secretData []map[string][]byte
			for _, secret := range client.updates {
				secretData = append(secretData, secret.Data)
			}
			if diff := cmp.Diff(testCase.expectedSecretData, secretData); diff != "" {
				t.Errorf("unexpected secret updates (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(testCase.expectedLogged, loggedErrors(t, hook)); diff != "" {
				t.Errorf("unexpected logged errors (-want +got):\n%s", diff)
			}
		})
	}
}
