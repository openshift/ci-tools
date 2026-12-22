package branchingorchestrator

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"sigs.k8s.io/prow/pkg/github"

	"github.com/openshift/ci-tools/pkg/testhelper"
)

// gitFixtureTests records the names of guarded tests that have already run.
var gitFixtureTests sync.Map

// skipRepeated guards process-heavy tests that build git fixtures: the CI
// unit job runs -race -count=25, and the fixture git operations exhaust the
// pod's process budget when repeated. Each such test runs once per test
// binary; pure-logic tests keep the full repetition.
func skipRepeated(t *testing.T) {
	t.Helper()
	if _, loaded := gitFixtureTests.LoadOrStore(t.Name(), struct{}{}); loaded {
		t.Skip("skipRepeated: git fixture tests run once per test binary")
	}
}

// fakePullRequestClient serves configured REST and GraphQL discovery results and logs lookups.
type fakePullRequestClient struct {
	pulls   []*github.PullRequest
	prs     map[int]*github.PullRequest
	history map[string]string // Branch to a single JSON node; absent entries mean empty history.
	refs    map[string]string
	queries []string
}

// GetPullRequests returns the configured open PRs.
func (c *fakePullRequestClient) GetPullRequests(org, repo string) ([]github.PullRequest, error) {
	c.queries = append(c.queries, "list: "+org+"/"+repo)
	var pulls []github.PullRequest
	for _, pr := range c.pulls {
		pulls = append(pulls, *pr)
	}
	return pulls, nil
}

// GetPullRequest returns the configured recorded PR or not found.
func (c *fakePullRequestClient) GetPullRequest(_, _ string, number int) (*github.PullRequest, error) {
	c.queries = append(c.queries, fmt.Sprintf("pull: %d", number))
	if pr := c.prs[number]; pr != nil {
		return pr, nil
	}
	return nil, github.NewNotFound()
}

// GetRef resolves a configured source ref or returns not found.
func (c *fakePullRequestClient) GetRef(_, _, ref string) (string, error) {
	c.queries = append(c.queries, "ref: "+ref)
	if sha, ok := c.refs[ref]; ok {
		return sha, nil
	}
	return "", github.NewNotFound()
}

// QueryWithGitHubAppsSupport decodes branch history into the production GraphQL response type.
func (c *fakePullRequestClient) QueryWithGitHubAppsSupport(_ context.Context, query interface{}, vars map[string]interface{}, _ string) error {
	head, base := fmt.Sprint(vars["head"]), fmt.Sprint(vars["base"])
	c.queries = append(c.queries, "history: "+head+" -> "+base)
	if node := c.history[head]; node != "" {
		return json.Unmarshal(fmt.Appendf(nil, `{"Repository":{"PullRequests":{"TotalCount":1,"Nodes":[%s]}}}`, node), query)
	}
	return json.Unmarshal([]byte(`{"Repository":{"PullRequests":{"TotalCount":0,"Nodes":[]}}}`), query)
}

// mergedHistory returns the history node of the cut main PR, with its merge commit.
func mergedHistory(number int, sha string) string {
	return fmt.Sprintf(`{"number":%d,"title":%q,"url":"https://example.invalid/%d","state":"MERGED","mergeCommit":{"oid":%q}}`, number, testCutTitle, number, sha)
}

// openPullRequest returns an open PR with the requested head and title against main.
func openPullRequest(number int, title, head string) *github.PullRequest {
	return &github.PullRequest{Number: number, Title: title, State: "open", Head: github.PullRequestBranch{Ref: head}, Base: github.PullRequestBranch{Ref: prBaseBranch}, HTMLURL: fmt.Sprintf("https://github.com/openshift/release/pull/%d", number)}
}

// pullRequest returns the cut main PR with the given merge state.
func pullRequest(number int, state string, merged bool, mergeSHA string) *github.PullRequest {
	pr := openPullRequest(number, testCutTitle, testCutHead)
	pr.State, pr.Merged = state, merged
	if mergeSHA != "" {
		pr.MergeSHA = &mergeSHA
	}
	return pr
}

// cutInputs contains the pre-cut snapshots used by execution and inventory tests.
func cutInputs() map[string]string {
	return map[string]string{jiraLifecycleConfigPath: "jira-lifecycle-config.yaml", repoBrancherManifestPath: "repo-brancher-controller.yaml", infraPeriodicsPath: "infra-periodics.yaml", imageMirroringConfigPath: "image-mirroring-config.yaml"}
}

// seedRepo commits the selected phase inputs and initializes its state.
func seedRepo(t *testing.T, phase Phase, releaseList string) (string, *State) {
	t.Helper()
	repo := createReleaseRepo(t)
	state := stateWith(nil)
	switch phase {
	case PhasePre:
		writeInventoryFiles(t, repo, map[string]string{releaseControllersInitPath: releaseList}, releaseControllersScript+" "+privateMultiJobsScript, "")
	case PhaseCut:
		writeInventoryFiles(t, repo, cutInputs(), privateMultiJobsScript, "")
		state.Steps["cut:readiness"] = &StepRecord{ID: "cut:readiness", Status: StatusDone}
	}
	if phase != "" {
		gitIn(t, repo, "add", ".")
		gitIn(t, repo, "commit", "-m", "seed test fixtures")
		gitIn(t, repo, "push", "origin", "main")
	}
	state.Version, state.Versions = "5.1", *versionsFixture()
	return repo, state
}

// writeTestTools installs stubs with optional marker logging and explicit body overrides.
// An override replaces the default body, including its marker behavior.
func writeTestTools(t *testing.T, dir, markers string, names []string, overrides map[string]string) {
	t.Helper()
	for _, name := range names {
		body, overridden := overrides[name]
		if !overridden && markers != "" {
			body = fmt.Sprintf("echo %q >> %q\n", name, markers)
		}
		writeToolScript(t, dir, name, "#!/bin/sh\nset -e\n"+body)
	}
}

// testPRReference is a successful publication response from the fixture tool.
const testPRReference = "PR openshift/release#5001 will merge fixture into main"

// stubPRCreator records a publication attempt and prints the configured stub output.
func stubPRCreator(markers, output string) string {
	return fmt.Sprintf("echo prcreator >> %q\necho %q\n", markers, output)
}

// testToolResolver opens a resolver for the fixture tools.
func testToolResolver(t *testing.T, dir string, overrides ...string) *ToolResolver {
	t.Helper()
	resolver, err := NewToolResolver(overrides, dir)
	requireErrorContains(t, err, "")
	return resolver
}

// testImplementations constructs step implementations or fails the fixture setup.
func testImplementations(t *testing.T, opts StepOptions, steps []Step) map[string]StepRunner {
	t.Helper()
	implementation, err := StepImplementations(opts, steps)
	requireErrorContains(t, err, "")
	return implementation
}

// assertExecutedStep checks the status, failure set and error of one execution.
func assertExecutedStep(t *testing.T, id string, record *StepRecord, failed []string, want StepStatus, wantErr string) {
	t.Helper()
	wantFailure := ""
	if want == StatusFailed {
		wantFailure = id
	}
	if record == nil || record.Status != want || strings.Join(failed, ",") != wantFailure || !strings.Contains(record.Error, wantErr) || wantErr == "" && record.Error != "" {
		t.Fatalf("record = %+v, failed = %v; want %s and error containing %q", record, failed, want, wantErr)
	}
}

// assertToolCalls compares the complete marker stream; no expected calls means no marker file.
func assertToolCalls(t *testing.T, path, want string) {
	t.Helper()
	if want == "" {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("unexpected marker file: %v", err)
		}
		return
	}
	if got := strings.Join(strings.Fields(readFile(t, path)), " "); got != want {
		t.Fatalf("tool calls = %q, want %q", got, want)
	}
}

// expectedCommand pins the tool and workspace paths independently of production builders.
func expectedCommand(tool string, args ...string) Command {
	return Command{Path: "/tools/" + tool, Dir: "/repo", Args: args}
}

// expectedRPM pins RPM generator arguments and collision tolerance.
func expectedRPM(current string) Command {
	return expectedCommand("rpm-deps-mirroring-services", "--current-release", current, "--release-repo", "/repo").TolerateExisting(existingFileRegexp)
}

// expectedMirror pins the config mirror org and whitelist arguments.
func expectedMirror() Command {
	return expectedCommand("ci-operator-config-mirror", "--config-dir", "/repo/ci-operator/config", "--to-org", "openshift-priv", "--only-org", "openshift", "--whitelist-file", "/repo/core-services/openshift-priv/_whitelist.yaml")
}

// expectedGovernor pins the inputs shared by cut and post image mapping generation.
func expectedGovernor() Command {
	return expectedCommand("promoted-image-governor", "--ci-operator-config-path", "/repo/ci-operator/config", "--release-controller-mirror-config-dir", "/repo/core-services/release-controller/_releases", "--openshift-mapping-dir", "/repo/core-services/image-mirroring/openshift", "--openshift-mapping-config", "/repo/core-services/image-mirroring/openshift/_config.yaml")
}

// expectedRegeneration pins the ordered regeneration suffix, including prowgen's GOPATH shim.
func expectedRegeneration(shim string) []Command {
	prowgen := expectedCommand("ci-operator-prowgen", "--from-release-repo", "--to-release-repo", "--registry", "/repo/ci-operator/step-registry", "--managed-repos-config", "/repo/core-services/prow/_managed-repos.yaml",
		"--known-infra-file", "infra-build-farm-periodics.yaml", "--known-infra-file", "infra-periodics.yaml", "--known-infra-file", "infra-periodics-migrated.yaml", "--known-infra-file", "infra-image-mirroring.yaml", "--known-infra-file", "infra-periodics-origin-release-images.yaml")
	prowgen.Env = []string{"GOPATH=" + shim}
	return []Command{
		expectedCommand("determinize-ci-operator", "--config-dir", "/repo/ci-operator/config", "--confirm"), prowgen,
		expectedCommand("python3", "hack/generators/private-multi-jobs/generate.py", "."),
		expectedCommand("sanitize-prow-jobs", "--prow-jobs-dir", "/repo/ci-operator/jobs", "--config-path", "/repo/core-services/sanitize-prow-jobs/_config.yaml"),
	}
}

// assertPhaseRun compares the complete ordered generation commands from a dry run.
func assertPhaseRun(t *testing.T, phase Phase, id string, want []Command) {
	t.Helper()
	impl, step := phaseStepFixture(t, phase, id)
	before, beforeErr := os.Stat("/repo")
	got, err := impl.Run(step)
	requireErrorContains(t, err, "")
	for i := range got {
		if filepath.IsAbs(got[i].Path) {
			got[i].Path = filepath.Join("/tools", filepath.Base(got[i].Path))
		}
	}
	testhelper.Diff(t, "commands", want, got)
	after, afterErr := os.Stat("/repo")
	if beforeErr == nil && afterErr == nil {
		if !os.SameFile(before, after) || before.ModTime() != after.ModTime() || before.Mode() != after.Mode() {
			t.Error("dry run changed /repo")
		}
	} else if os.IsNotExist(beforeErr) != os.IsNotExist(afterErr) || (beforeErr == nil) != (afterErr == nil) {
		t.Errorf("dry run changed /repo: stat before: %v; stat after: %v", beforeErr, afterErr)
	}
}

// assertAlreadyApplied checks workspace detection without accepting an inspection error.
func assertAlreadyApplied(t *testing.T, impl StepRunner, want bool) {
	t.Helper()
	got, err := impl.(appliedStep).AlreadyApplied(context.Background())
	requireErrorContains(t, err, "")
	if got != want {
		t.Errorf("AlreadyApplied() = %t, want %t", got, want)
	}
}

// deleteTrackedTestFile lets validation distinguish a deletion from an absent inventory item.
func deleteTrackedTestFile(t *testing.T, dir, path string) {
	t.Helper()
	writeRepoFile(t, dir, path)
	gitIn(t, dir, "add", path)
	gitIn(t, dir, "commit", "-m", "seed tracked artifact")
	requireErrorContains(t, os.Remove(filepath.Join(dir, path)), "")
}

// writeInventoryFiles installs named fixtures, plain artifacts and an optional tracked deletion.
func writeInventoryFiles(t *testing.T, dir string, fixtures map[string]string, files, deleted string) {
	t.Helper()
	for path, fixture := range fixtures {
		writeFixtureFile(t, filepath.Join(dir, path), fixture)
	}
	for _, path := range strings.Fields(files) {
		writeRepoFile(t, dir, path)
	}
	if deleted != "" {
		deleteTrackedTestFile(t, dir, deleted)
	}
}

// assertEditRollback runs a file editor and checks the original bytes survive the failure.
func assertEditRollback(t *testing.T, path, before, wantErr string, edit func(string) ([]EditReceipt, error)) {
	t.Helper()
	requireErrorContains(t, os.WriteFile(path, []byte(before), 0644), "")
	_, err := edit(path)
	requireErrorContains(t, err, wantErr)
	testhelper.Diff(t, "file after failed edit", before, readFile(t, path))
}

// requirePublishCommand returns the single command emitted by a publication fixture.
func requirePublishCommand(t *testing.T, impl StepRunner, step Step) Command {
	t.Helper()
	publisher := impl.(PublishStepRunner)
	changes, err := publisher.PendingChanges()
	requireErrorContains(t, err, "")
	commands, err := publisher.PublishCommands(step, changes)
	requireErrorContains(t, err, "")
	if len(commands) != 1 {
		t.Fatalf("expected one publication command, got %v", commands)
	}
	return commands[0]
}

// assertContains checks that every fragment appears in the supplied text.
func assertContains(t *testing.T, got string, fragments ...string) {
	t.Helper()
	for _, fragment := range fragments {
		if !strings.Contains(got, fragment) {
			t.Errorf("missing %q in %q", fragment, got)
		}
	}
}

// lineEdit binds a LineEditor method to the file-edit signature used by the fixture helper.
type lineEdit func(*LineEditor) error

// apply invokes the edit through the production file writer.
func (edit lineEdit) apply(path string) ([]EditReceipt, error) {
	return ApplyFileEdits(path, edit)
}

// assertEditorFixture checks the pinned output, exact edit count and byte-identical no-op replay.
func assertEditorFixture(t *testing.T, path, fixture, golden string, count int, edit func(string) ([]EditReceipt, error)) []EditReceipt {
	t.Helper()
	writeFixtureFile(t, path, fixture)
	want := fixtureContent(t, golden)
	var first []EditReceipt
	for _, edits := range []int{count, 0} {
		receipts, err := edit(path)
		requireErrorContains(t, err, "")
		if len(receipts) != edits {
			t.Fatalf("receipts = %v, want exactly %d", receipts, edits)
		}
		testhelper.Diff(t, "edited file", want, readFile(t, path))
		if edits != 0 {
			first = receipts
		}
	}
	return first
}

// editorVersions binds version pairs for file editors that operate on embedded config.
type editorVersions struct{ from, to string }

// releaseList inserts a version in the hardcoded release list.
func (v editorVersions) releaseList(path string) ([]EditReceipt, error) {
	return applyReleasesAddEdit(path, v.to)
}

// cutController adds cut versions to the repo-brancher configuration.
func (v editorVersions) cutController(path string) ([]EditReceipt, error) {
	return applyRepoBrancherEdits(path, v.from, v.to)
}

// postController adds the future release to both controller forward families.
func (v editorVersions) postController(path string) ([]EditReceipt, error) {
	return applyRepoBrancherPostEdits(path, v.from, v.to)
}
