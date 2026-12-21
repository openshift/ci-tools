package branchingorchestrator

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sirupsen/logrus"

	"github.com/openshift/ci-tools/pkg/testhelper"
)

// TestRunnerRunCommands covers execution and streamed error discrimination independently of capture.
func TestRunnerRunCommands(t *testing.T) {
	collision := existingFileRegexp
	for _, tc := range []struct {
		name, script, pattern, wantErr, output, omitted string
		commands                                        []Command
		dry, sentinel, truncated                        bool
		timeout                                         time.Duration
	}{
		{name: "dry run executes nothing", commands: []Command{{Path: "touch", Args: []string{"sentinel"}}}, dry: true, output: "dry-run: touch sentinel"},
		{name: "confirm executes a command", commands: []Command{{Path: "touch", Args: []string{"sentinel"}}}, sentinel: true},
		{name: "captures stdout", script: "echo hello", output: "hello"},
		{name: "captures stderr on failure", script: "echo boom >&2; exit 3", wantErr: "boom", output: "boom"},
		{name: "single existing error is tolerated", script: "echo 'file cluster-foo already exists' >&2; exit 1", pattern: "already exists", output: "failed"},
		{name: "all collision errors in a bumper aggregate are tolerated", script: `printf '%s\n' 'time="2026-01-01T00:00:00Z" level=info msg="bumping config"' 'time="2026-01-01T00:00:00Z" level=warning msg="file a already exists, skipping"' 'time="2026-01-01T00:00:00Z" level=fatal msg="failed to reconcile the status" error="bumper: [file a already exists, file b already exists]"'; exit 1`, pattern: collision},
		{name: "mixed collision aggregate fails", script: `printf '%s\n' 'time="2026-01-01T00:00:00Z" level=fatal msg="failed to reconcile the status" error="bumper: [file a already exists, marshall obj: permission denied]"'; exit 1`, pattern: collision, wantErr: "permission denied"},
		{name: "30 KiB RPM-like aggregate of collisions is tolerated", commands: []Command{bulkCollisionCommand(20, 0, ":")}},
		{name: "30 KiB RPM-like aggregate with a buried real error fails", commands: []Command{bulkCollisionCommand(20, 10, `printf '%s' ', permission denied'`)}, wantErr: "permission denied"},
		{name: "streamed collision-only aggregate larger than the retained tail is tolerated", commands: []Command{bulkCollisionCommand(48, 0, ":")}, truncated: true},
		{name: "streamed real error missing from the retained tail still fails", commands: []Command{bulkCollisionCommand(48, 1, `printf '\n%s\n' 'EARLY REAL ERROR' >&2; printf '%s' 'file tail already exists'`)}, wantErr: "output truncated", truncated: true, omitted: "EARLY REAL ERROR"},
		{name: "truncated stream with informational output is not tolerated", commands: []Command{bulkCollisionCommand(48, 1, `printf '\n%s\n' 'time="2026-01-01T00:00:00Z" level=info msg="bumping config"'; printf '%s' 'file tail already exists'`)}, wantErr: "output truncated", truncated: true},
		{name: "level token in the message does not hide a real error", script: `printf '%s\n' 'file a already exists' 'time="2026-01-01T00:00:00Z" level=error msg=" level=info permission denied"'; exit 1`, pattern: collision, wantErr: "permission denied"},
		{name: "child Git environment is scrubbed including overrides", commands: []Command{{Path: "sh", Env: []string{"GIT_DIR=/decoy", "GIT_WORK_TREE=/decoy", "GIT_INDEX_FILE=/decoy/index", "GIT_TERMINAL_PROMPT=0"}, Args: []string{"-c", `test -z "${GIT_DIR+x}${GIT_WORK_TREE+x}${GIT_INDEX_FILE+x}" && test "$GIT_TERMINAL_PROMPT" = 0`}}}},
		{name: "hard failure stops subsequent commands", commands: []Command{{Path: "false"}, {Path: "touch", Args: []string{"sentinel"}}}, wantErr: "command false failed"},
		{name: "timeout kills the command", commands: []Command{{Path: "sleep", Args: []string{"5"}}}, timeout: 100 * time.Millisecond, wantErr: "timed out"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			commands := tc.commands
			if tc.script != "" {
				commands = []Command{{Path: "sh", Args: []string{"-c", tc.script}, TolerateExistingPattern: tc.pattern}}
			}
			for i := range commands {
				commands[i].Dir = dir
			}
			logger := logrus.New()
			logger.SetOutput(io.Discard)
			runner := &Runner{Confirm: !tc.dry, Timeout: tc.timeout, Log: logrus.NewEntry(logger)}
			receipts, err := runner.RunCommands(Step{ID: "test:step"}, commands)
			requireErrorContains(t, err, tc.wantErr)
			if len(receipts) != 1 || !strings.Contains(receipts[0], tc.output) {
				t.Fatalf("receipts = %v, want one with %q", receipts, tc.output)
			}
			_, tail, truncated := strings.Cut(receipts[0], "\n[output truncated;")
			if truncated != tc.truncated || truncated && (len(tail) > maxOutputBytes+100 || tc.omitted != "" && strings.Contains(tail, tc.omitted)) {
				t.Errorf("receipt truncated=%t (want %t), tail bytes=%d; must omit %q", truncated, tc.truncated, len(tail), tc.omitted)
			}
			_, err = os.Stat(filepath.Join(dir, "sentinel"))
			if tc.sentinel && err != nil || !tc.sentinel && !os.IsNotExist(err) {
				t.Errorf("sentinel wanted=%t, stat error=%v", tc.sentinel, err)
			}
		})
	}
}

// bulkCollisionCommand emits a bumper aggregate larger than the old capture
// limit and exits 1, with an optional injection after the indicated iteration.
func bulkCollisionCommand(entries, after int, inject string) Command {
	script := fmt.Sprintf(`
path=$(printf '%%01500d' 0)
printf 'file %%s already exists' "$path"
for i in $(seq %d); do
  printf ', file %%s/%%s already exists' "$path" "$i"
  if [ "$i" -eq %d ]; then
    %s
  fi
done
exit 1`, entries-1, after, inject)
	return (Command{Path: "sh", Args: []string{"-c", script}}).TolerateExisting(existingFileRegexp)
}

// recordingStepRunner is a fake step implementation returning fixed
// commands.
type recordingStepRunner struct {
	commands []Command
	err      error
}

// Run returns the fixed commands of the fake step.
func (r *recordingStepRunner) Run(Step) ([]Command, error) { return r.commands, r.err }

// TestExecuteReady covers executor transitions and the side effects allowed at each gate.
func TestExecuteReady(t *testing.T) {
	skipRepeated(t)
	const external = "cut:merge-blockers"
	const mirrors = "cut:image-mirrors-pr"
	const pre = "pre:configs-pr"
	const verify = "verify the Prow job, then re-run with --mark-external-done="
	const cutTools = "config-brancher ci-operator-config-mirror determinize-ci-operator ci-operator-prowgen python3 sanitize-prow-jobs prcreator"
	for _, tc := range []struct {
		name, id, missing, variant, wantErr, calls string
		want                                       StepStatus
	}{
		{name: "no implementation stays Pending", id: "manual", want: StatusPending},
		{name: "dry run stays Ready", id: "manual", variant: "dry", want: StatusReady},
		{name: "confirmed generate step becomes Done with execution SHA receipt", id: "manual", variant: "generate", want: StatusDone},
		{name: "confirmed non-publishing runner for a publish step waits", id: "manual", variant: "publish", want: StatusWaitingMerge},
		{name: "failing generate command becomes Failed", id: "manual", variant: "command failure", want: StatusFailed, wantErr: "boom"},
		{name: "broken command construction becomes Failed", id: "manual", variant: "broken", want: StatusFailed, wantErr: "broken"},
		{name: "external authorization gating does not trigger", id: external, want: StatusWaitingExternal},
		{name: "external authorization triggers and waits for verification with receipt", id: external, variant: "authorized", want: StatusWaitingExternalVerification, calls: external},
		{name: "offline external gating suppresses authorized trigger", id: external, variant: "offline", want: StatusWaitingExternal},
		{name: "failed external trigger is retried with receipts retained", id: external, variant: "retry", want: StatusWaitingExternalVerification, calls: external},
		{name: "prerequisite pre-flight zero writes: private jobs script", id: pre, missing: privateMultiJobsScript, want: StatusFailed, wantErr: "missing prerequisite:"},
		{name: "prerequisite pre-flight zero writes: controller script", id: pre, missing: releaseControllersScript, want: StatusFailed, wantErr: "missing prerequisite:"},
		{name: "prerequisite pre-flight zero writes: cut controller", id: testCutMain, missing: repoBrancherManifestPath, want: StatusFailed, wantErr: "missing prerequisite:"},
		{name: "controller failure after Jira edit retains per-edit receipts", id: testCutMain, variant: "malformed", want: StatusFailed, wantErr: "edit failed for "},
		{name: "controller disappears after pre-flight and retains per-edit receipts", id: testCutMain, variant: "disappears", want: StatusFailed, wantErr: "edit failed for "},
		{name: "cut regeneration sees Jira controller and periodics edits before publication", id: testCutMain, variant: "publish", want: StatusWaitingMerge, calls: cutTools},
	} {
		t.Run(tc.name, func(t *testing.T) {
			phase := map[string]Phase{pre: PhasePre, external: PhaseCut, testCutMain: PhaseCut}[tc.id]
			repo, state := seedRepo(t, phase, "release-controllers-init.py")
			workspace := openTestWorkspace(t, repo, WorkspaceOptions{Offline: phase == PhaseCut})
			operator := repo
			if tc.id == testCutMain {
				workspace = prepareTestExecution(t, workspace, t.TempDir(), fetchTestBase(t, workspace))
				repo = workspace.AbsPath()
			}
			tools := t.TempDir()
			markers := filepath.Join(tools, "calls")
			runner := &Runner{Confirm: tc.variant != "dry", Workspace: workspace, Offline: tc.variant == "offline"}
			step := Step{ID: tc.id, Kind: KindManual, Phase: PhaseCut}
			if phase != "" {
				step = plannedStep(t, phase, tc.id)
			}
			implementations := map[string]StepRunner{}
			ready := []Step{step}
			switch tc.id {
			case "manual":
				fake := &recordingStepRunner{commands: []Command{{Path: "true"}}}
				switch tc.variant {
				case "dry":
					fake.commands = []Command{{Path: "touch", Args: []string{markers}}}
				case "publish":
					step.Kind = KindPublish
				case "command failure":
					fake.commands = []Command{{Path: "sh", Args: []string{"-c", "echo boom; exit 3"}}}
				case "broken":
					fake.err = fmt.Errorf("broken")
				}
				if tc.variant != "" {
					implementations[tc.id] = fake
				}
				ready[0] = step
			case external:
				for _, id := range []string{testCutMain, mirrors} {
					state.Steps[id] = &StepRecord{ID: id, Status: StatusDone}
				}
				var authorized []string
				if tc.variant != "" {
					authorized = []string{external}
				}
				reconciler := NewReconciler([]Step{step}, state, authorized)
				reconciler.Reconcile()
				ready = reconciler.ReadySteps()
				opts := StepOptions{ReleaseRepo: repo, Confirm: true, External: ExternalOptions{TriggerOverrides: map[string]string{external: filepath.Join(tools, "trigger") + " " + external}}}
				if tc.variant == "retry" {
					writeToolScript(t, tools, "trigger", "#!/bin/sh\necho boom >&2\nexit 3\n")
					failed := ExecuteReady(state, ready, runner, testImplementations(t, opts, ready))
					assertExecutedStep(t, external, state.Steps[external], failed, StatusFailed, "boom")
					reconciler.Reconcile()
					ready = reconciler.ReadySteps()
				}
				writeToolScript(t, tools, "trigger", fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$*\" >> %q\necho triggered\n", markers))
				implementations = testImplementations(t, opts, ready)
				if tc.variant == "" && (len(ready) != 0 || implementations[external] != nil) {
					t.Fatal("unauthorized step became executable")
				}
			default:
				if tc.missing != "" {
					gitIn(t, repo, "rm", tc.missing)
					gitIn(t, repo, "commit", "-m", "remove required input")
				}
				if tc.variant == "malformed" {
					requireErrorContains(t, os.WriteFile(filepath.Join(repo, repoBrancherManifestPath), []byte("kind: ConfigMap\n"), 0644), "")
					gitIn(t, repo, "commit", "-am", "malformed controller fixture")
				}
				overrides := map[string]string{"prcreator": stubPRCreator(markers, testPRReference)}
				if tc.variant == "publish" {
					overrides["config-brancher"] = cutEditGuard(t, markers)
				}
				writeTestTools(t, tools, markers, ToolNames(), overrides)
				opts := StepOptions{Versions: versionsFixture(), ReleaseRepo: repo, Confirm: true, Tools: testToolResolver(t, tools), Publish: testPublishOptions()}
				implementations = testImplementations(t, opts, ready)
				if tc.variant == "disappears" {
					implementations[tc.id] = disappearingCutController{implementations[tc.id].(*cutMainStep)}
				}
			}
			if tc.id != external {
				state.Steps[tc.id] = &StepRecord{ID: tc.id, Status: StatusReady}
			}
			failed := ExecuteReady(state, ready, runner, implementations)
			record := state.Steps[tc.id]
			assertExecutedStep(t, tc.id, record, failed, tc.want, tc.wantErr)
			assertToolCalls(t, markers, tc.calls)
			receipts := strings.Join(record.Receipts, "\n")
			switch {
			case tc.missing != "":
				if record.Error != "missing prerequisite: "+filepath.Join(repo, tc.missing) || len(record.Receipts) != 0 || gitIn(t, repo, "status", "--porcelain") != "" {
					t.Fatalf("pre-flight changed the workspace or receipts: %+v", record)
				}
			case tc.id == testCutMain:
				assertCutEditReceipts(t, repo, record, tc.variant)
				testhelper.Diff(t, "operator status", "", gitIn(t, operator, "status", "--porcelain"))
			case tc.want == StatusWaitingExternalVerification:
				if strings.Count(receipts, verify+external) != 1 || !strings.Contains(receipts, "triggered") || tc.variant == "retry" && strings.Count(receipts, "boom") != 1 {
					t.Errorf("trigger receipts: %v", record.Receipts)
				}
			case tc.variant == "generate":
				assertContains(t, receipts, "executed against release repo commit "+gitIn(t, repo, "rev-parse", "HEAD"))
			}
		})
	}
}

// disappearingCutController loses its manifest after pre-flight, before the surgical edits.
type disappearingCutController struct{ *cutMainStep }

// Run removes the controller manifest before returning the generation commands.
func (s disappearingCutController) Run(step Step) ([]Command, error) {
	if err := os.Remove(filepath.Join(s.releaseRepo, repoBrancherManifestPath)); err != nil {
		return nil, err
	}
	return s.cutMainStep.Run(step)
}

// cutEditGuard returns a generator stub that refuses stale inputs to regeneration.
func cutEditGuard(t *testing.T, markers string) string {
	t.Helper()
	var script strings.Builder
	for _, pair := range [][2]string{{jiraLifecycleConfigPath, "jira-lifecycle-config-cut.yaml"}, {repoBrancherManifestPath, "repo-brancher-controller-post-cut.yaml"}, {infraPeriodicsPath, "infra-periodics-cut.yaml"}} {
		path := filepath.Join(t.TempDir(), "golden")
		writeFixtureFile(t, path, pair[1])
		fmt.Fprintf(&script, "cmp %q %q\n", pair[0], path)
	}
	fmt.Fprintf(&script, "echo config-brancher >> %q\n", markers)
	return script.String()
}

// assertCutEditReceipts checks the exact edit count and failed-edit recovery evidence.
func assertCutEditReceipts(t *testing.T, repo string, record *StepRecord, variant string) {
	t.Helper()
	var edits []string
	for _, receipt := range record.Receipts {
		if strings.HasPrefix(receipt, "edited ") {
			edits = append(edits, receipt)
		}
	}
	if variant == "publish" {
		if len(edits) != 9 || record.PRNumber != 5001 {
			t.Errorf("expected nine edits and the published PR: %+v", record)
		}
		return
	}
	if len(edits) != 2 || !strings.Contains(record.Error, "edit failed for "+filepath.Join(repo, repoBrancherManifestPath)) || !strings.Contains(record.Error, "applied edits remain uncommitted in the disposable workspace:\n"+strings.Join(edits, "\n")) {
		t.Errorf("expected both Jira receipts in the failure: %+v", record)
	}
	testhelper.Diff(t, "Jira edits", fixtureContent(t, "jira-lifecycle-config-cut.yaml"), readFile(t, filepath.Join(repo, jiraLifecycleConfigPath)))
	want := "M " + jiraLifecycleConfigPath
	if variant == "disappears" {
		want = "D " + repoBrancherManifestPath + "\n " + want
	}
	testhelper.Diff(t, "dirty paths", want, gitIn(t, repo, "status", "--porcelain"))
}

// TestPrepareStepWorkspace drives the ancestry gate through dependent execution and publication.
func TestPrepareStepWorkspace(t *testing.T) {
	skipRepeated(t)
	for _, tc := range []struct {
		name                            string
		mode                            repoMode
		missing, acknowledged, operator bool
		wantErr                         string
	}{
		{name: "originless dependent blocks when detected merge is missing", mode: originlessDetached, missing: true, wantErr: "request a fresh Prow job"},
		{name: "originless dependent runs when detected merge is an ancestor", mode: originlessDetached},
		{name: "originless dependent blocks when acknowledged merge is missing", mode: originlessDetached, missing: true, acknowledged: true, wantErr: "request a fresh Prow job"},
		{name: "refresh after merged dependency advances origin main and rechecks ancestry", mode: cleanMain},
		{name: "refresh refuses operator checkout before running dependent", mode: dirtyUntracked, operator: true, wantErr: "refusing to refresh"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			work := createReleaseRepo(t, tc.mode)
			workspace := openTestWorkspace(t, work, WorkspaceOptions{AllowDetached: true})
			base := fetchTestBase(t, workspace)
			execution := workspace
			if !tc.operator {
				execution = prepareTestExecution(t, workspace, t.TempDir(), base)
			}
			sha := base
			if tc.missing {
				sha = testMergeSHA
			}
			if tc.mode == cleanMain {
				sha = advanceOrigin(t, work)
			}
			main := Step{ID: testCutMain, Kind: KindPublish, Phase: PhaseCut, SourceBranch: testCutHead, Title: testCutTitle}
			dependent := Step{ID: "cut:image-mirrors-pr", Kind: KindPublish, Phase: PhaseCut, DependsOn: []string{main.ID}}
			state := stateWith(map[string]StepStatus{main.ID: StatusWaitingMerge, dependent.ID: StatusReady})
			wantReceipt := "PR #4001 merged as " + sha
			if tc.acknowledged {
				requireErrorContains(t, NewReconciler([]Step{main}, state, nil).MarkMergedWithSHA(main.ID, sha), "")
				wantReceipt = "operator verified " + main.ID + " merged"
			} else {
				ReconstructPhase([]Step{main}, state, &fakePullRequestClient{history: map[string]string{main.SourceBranch: mergedHistory(4001, sha)}}, map[string]StepRunner{main.ID: &fakeAppliedStep{}}, PhaseCut, false, nil)
			}
			if record := state.Steps[main.ID]; record.Status != StatusDone || record.MergeSHA != sha || !strings.Contains(strings.Join(record.Receipts, "\n"), wantReceipt) {
				t.Fatalf("unexpected prerequisite: %+v", record)
			}
			publisher, markers := recordingPublisher(t, "generator")
			failed := ExecuteReady(state, []Step{dependent}, &Runner{Confirm: true, Workspace: execution}, map[string]StepRunner{dependent.ID: publisher})
			record := state.Steps[dependent.ID]
			if tc.wantErr != "" {
				if strings.Join(failed, ",") != dependent.ID || record.Status != StatusFailed || !strings.Contains(record.Error, tc.wantErr) || tc.missing && !strings.Contains(record.Error, "generation base predates prerequisite merge "+sha) {
					t.Fatalf("dependent = %+v, failures = %v", record, failed)
				}
				assertToolCalls(t, markers, "")
				if tc.operator {
					readFile(t, filepath.Join(work, "operator-untracked.txt"))
				}
				return
			}
			if len(failed) != 0 || record.Status != StatusWaitingMerge || record.PRNumber != 5001 || readFile(t, markers) != "generator\nprcreator\n" {
				t.Fatalf("dependent = %+v, failures = %v", record, failed)
			}
			assertWorkspaceHead(t, execution, sha)
		})
	}
}

// stubPublisher supplies a fixed change set and a local publication command.
type stubPublisher struct {
	recordingStepRunner
	tool      string
	noChanges bool
}

// PendingChanges represents the change that would be published.
func (p *stubPublisher) PendingChanges() ([]Change, error) {
	if p.noChanges {
		return nil, nil
	}
	return []Change{{Path: "fixture"}}, nil
}

// ValidateChanges accepts the fixed change.
func (p *stubPublisher) ValidateChanges(Step, []Change) error { return nil }

// PublishCommands returns the recording prcreator stub.
func (p *stubPublisher) PublishCommands(Step, []Change) ([]Command, error) {
	return []Command{{Path: p.tool}}, nil
}

// recordingPublisher returns a publisher with recording generation and publication tools.
func recordingPublisher(t *testing.T, generator string) (*stubPublisher, string) {
	t.Helper()
	dir := t.TempDir()
	markers := filepath.Join(dir, "calls")
	writeTestTools(t, dir, markers, []string{generator, "prcreator"}, map[string]string{"prcreator": stubPRCreator(markers, testPRReference)})
	return &stubPublisher{recordingStepRunner: recordingStepRunner{commands: []Command{{Path: filepath.Join(dir, generator)}}}, tool: filepath.Join(dir, "prcreator")}, markers
}

func TestNeedsRefresh(t *testing.T) {
	state := &State{Steps: map[string]*StepRecord{
		"cut:main-pr":     {ID: "cut:main-pr", Status: StatusDone, PRNumber: 5001},
		"cut:readiness":   {ID: "cut:readiness", Status: StatusDone},
		"cut:unmerged-pr": {ID: "cut:unmerged-pr", Status: StatusWaitingMerge, PRNumber: 5002},
	}}
	testCases := []struct {
		name string
		step Step
		want bool
	}{
		{name: "a merged publish dependency requires a refresh", step: Step{ID: "cut:image-mirrors-pr", DependsOn: []string{"cut:main-pr"}}, want: true},
		{name: "a dependency without a PR reference needs no refresh", step: Step{ID: "cut:main-pr", DependsOn: []string{"cut:readiness"}}},
		{name: "an unmerged PR dependency needs no refresh", step: Step{ID: "cut:next", DependsOn: []string{"cut:unmerged-pr"}}},
		{name: "a step without dependencies needs no refresh", step: Step{ID: "cut:standalone"}},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			testhelper.Diff(t, "needsRefresh", tc.want, needsRefresh(state, tc.step))
		})
	}
}
