package branchingorchestrator

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp/cmpopts"

	"github.com/openshift/ci-tools/pkg/testhelper"
)

// plannedStep returns a named step from the version 5.1 phase plan.
func plannedStep(t *testing.T, phase Phase, id string) Step {
	t.Helper()
	steps, err := PlanFor(phase, versionsFixture())
	requireErrorContains(t, err, "")
	for _, step := range steps {
		if step.ID == id {
			return step
		}
	}
	t.Fatalf("no %s step in the %s plan", id, phase)
	return Step{}
}

// phaseStepFixture wires a phase step with pinned paths for command and message assertions.
func phaseStepFixture(t *testing.T, phase Phase, id string, repo ...string) (StepRunner, Step) {
	t.Helper()
	step := plannedStep(t, phase, id)
	opts := StepOptions{Versions: versionsFixture(), ReleaseRepo: "/repo", BaseSHA: "abc123", Publish: testPublishOptions()}
	if len(repo) != 0 {
		opts.ReleaseRepo = repo[0]
	}
	tools := t.TempDir()
	for _, tool := range ToolNames() {
		writeToolScript(t, tools, tool, "#!/bin/sh\nexit 0\n")
	}
	opts.Tools = testToolResolver(t, tools)
	return testImplementations(t, opts, []Step{step})[id], step
}

// testPublishOptions supplies inert GitHub App options for local command tests.
func testPublishOptions() PublishOptions {
	return PublishOptions{Assign: "openshift/test-platform", GitHub: GitHubAuth{AppID: "1234", AppPrivateKeyPath: "/key.pem"}}
}

func TestStepImplementations(t *testing.T) {
	const regenerate = "determinize-ci-operator python3 sanitize-prow-jobs"
	const main = "ci-operator-config-mirror ci-operator-prowgen config-brancher " + regenerate + " prcreator"
	const job = "periodic-openshift-release-merge-blockers"
	const cut, post = "cut:merge-blockers", "post:merge-blockers-trigger"
	for _, tc := range []struct {
		name, id, tools, wantErr string
		phase                    Phase
		dry, noAuth, noTools     bool
		external                 *externalTriggerCase
	}{
		{name: "pre confirms with exactly its tools", id: "pre:configs-pr", phase: PhasePre, tools: "ci-operator-prowgen generated-release-gating-jobs git " + regenerate + " prcreator release-controller-config-manager rpm-deps-mirroring-services"},
		{name: "missing auth fails before tool resolution", id: "pre:configs-pr", phase: PhasePre, noAuth: true, noTools: true, wantErr: "--confirm requires GitHub App authentication"},
		{name: "missing tools in confirm mode", id: "pre:configs-pr", phase: PhasePre, noTools: true, wantErr: "missing tools:"},
		{name: "pre dry-run tool fallback", id: "pre:configs-pr", phase: PhasePre, dry: true, noTools: true},
		{name: "cut main", id: testCutMain, phase: PhaseCut, tools: main},
		{name: "cut main dry-run tool fallback", id: testCutMain, phase: PhaseCut, dry: true, noTools: true},
		{name: "cut mirrors", id: "cut:image-mirrors-pr", phase: PhaseCut, tools: "prcreator promoted-image-governor"},
		{name: "cut external needs no auth or tools", id: cut, phase: PhaseCut, noAuth: true, external: &externalTriggerCase{argv: "hack/job.sh " + job}},
		{name: "post jira", id: "post:jira-validation", phase: PhasePost, tools: "prcreator"},
		{name: "post merge blockers config", id: "post:merge-blockers-config", phase: PhasePost, tools: "prcreator"},
		{name: "post fast forward config", id: "post:fast-forward-config", phase: PhasePost, tools: "prcreator"},
		{name: "post auto config brancher", id: "post:auto-config-brancher-config", phase: PhasePost, tools: "prcreator"},
		{name: "post image mappings", id: "post:image-mappings", phase: PhasePost, tools: "prcreator promoted-image-governor"},
		{name: "post bootstrap", id: "post:bootstrap", phase: PhasePost, tools: main + " rpm-deps-mirroring-services"},
		{name: "post external needs no auth or tools", id: post, phase: PhasePost, noAuth: true, external: &externalTriggerCase{argv: "hack/job.sh " + job}},
		{name: "trigger override", id: cut, phase: PhaseCut, noAuth: true, external: &externalTriggerCase{argv: "/tools/trigger.sh --job " + job, override: true}},
		{name: "missing stanza fails pre-flight", id: cut, phase: PhaseCut, noAuth: true, external: &externalTriggerCase{remove: "  name: " + job + "\n", wantErr: "no such job stanza"}},
		{name: "missing periodics file fails pre-flight", id: cut, phase: PhaseCut, noAuth: true, external: &externalTriggerCase{wantErr: "failed to pre-flight the Prow job"}},
		{name: "unknown step is not registered", id: "post:unknown", phase: PhasePost, noAuth: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			step := Step{ID: tc.id, Phase: tc.phase, Kind: KindPublish}
			if tc.id != "post:unknown" {
				step = plannedStep(t, tc.phase, tc.id)
			}
			dir := t.TempDir()
			tools := strings.Fields(tc.tools)
			if !tc.noTools {
				writeTestTools(t, dir, "", tools, nil)
				testhelper.Diff(t, "tools", tools, toolsForSteps([]Step{step}), cmpopts.SortSlices(strings.Compare), cmpopts.EquateEmpty())
			}
			opts := StepOptions{Versions: versionsFixture(), ReleaseRepo: dir, Tools: testToolResolver(t, dir), Confirm: !tc.dry}
			if !tc.noAuth {
				opts.Publish = testPublishOptions()
			}
			if tc.external != nil && tc.external.override {
				opts.External.TriggerOverrides = map[string]string{tc.id: tc.external.argv}
			}
			got, err := StepImplementations(opts, []Step{step})
			requireErrorContains(t, err, tc.wantErr)
			if tc.wantErr != "" {
				return
			}
			want := 1
			if tc.id == "post:unknown" {
				want = 0
			}
			if len(got) != want || want == 1 && got[tc.id] == nil {
				t.Fatalf("implemented %v, want %d entries for %s", got, want, tc.id)
			}
			if tc.external != nil {
				tc.external.check(t, got[tc.id], step, opts.ReleaseRepo)
			}
		})
	}
}

// externalTriggerCase verifies commands and pre-flight errors of registered external steps.
type externalTriggerCase struct {
	argv, remove, wantErr string
	override              bool
}

// check runs the external implementation against the requested periodics fixture.
func (tc externalTriggerCase) check(t *testing.T, impl StepRunner, step Step, dir string) {
	t.Helper()
	var want []Command
	if tc.argv != "" || tc.remove != "" {
		path := filepath.Join(dir, infraPeriodicsPath)
		writeFixtureFile(t, path, "infra-periodics.yaml")
		if tc.remove != "" {
			body := readFile(t, path)
			assertContains(t, body, tc.remove)
			requireErrorContains(t, os.WriteFile(path, []byte(strings.Replace(body, tc.remove, "", 1)), 0644), "")
		}
	}
	if argv := strings.Fields(tc.argv); len(argv) > 0 {
		want = []Command{{Path: argv[0], Args: argv[1:], Dir: dir}}
	}
	got, err := impl.Run(step)
	requireErrorContains(t, err, tc.wantErr)
	testhelper.Diff(t, "trigger commands", want, got)
}

func TestMarkManualDone(t *testing.T) {
	for _, tc := range []struct {
		name, id string
		status   StepStatus
		wantErr  string
	}{
		{name: "missing manual record becomes Done and deduplicates the receipt", id: "cut:readiness"},
		{name: "failed manual record becomes Done", id: "cut:readiness", status: StatusFailed},
		{name: "engine-owned publish step cannot be marked done", id: testCutMain, status: StatusWaitingMerge, wantErr: "only a Pending or Failed manual step"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := stateWith(nil)
			if tc.status != "" {
				state.Steps[tc.id] = &StepRecord{ID: tc.id, Status: tc.status}
			}
			for range 2 {
				requireErrorContains(t, MarkManualDone(state, tc.id), tc.wantErr)
			}
			record := state.Steps[tc.id]
			if tc.wantErr != "" {
				if record.Status != tc.status || len(record.Receipts) != 0 {
					t.Fatalf("record changed: %+v", record)
				}
				return
			}
			if record.Status != StatusDone || len(record.Receipts) != 1 || !strings.Contains(record.Receipts[0], "completed by the operator") {
				t.Fatalf("record = %+v, want Done with one receipt", record)
			}
		})
	}
}

func TestPublishStep(t *testing.T) {
	skipRepeated(t)
	const generated = "rpm-deps-mirroring-services generated-release-gating-jobs release-controller-config-manager python3 determinize-ci-operator ci-operator-prowgen python3 sanitize-prow-jobs"
	const noChanges = "no changes to publish (idempotent rerun)"
	for _, tc := range []struct {
		name, inventory, change, reference, tools, receipt, wantErr string
		dry, offline                                                bool
		want                                                        StepStatus
		pr                                                          int
	}{
		{name: "dry run never invokes prcreator", dry: true, want: StatusReady},
		{name: "confirm publishes and waits for merge", inventory: "complete", change: "ci-operator/config/generated.yaml", reference: "PR openshift/release#4242 will merge pre into main", tools: generated + " prcreator", want: StatusWaitingMerge, pr: 4242},
		{name: "offline gating keeps Ready with skip receipt", inventory: "complete", change: "ci-operator/config/generated.yaml", offline: true, tools: generated, want: StatusReady, receipt: "publish skipped: offline mode"},
		{name: "missing PR reference fails closed", inventory: "complete", change: "ci-operator/config/generated.yaml", reference: "all committed, no PR needed", tools: generated + " prcreator", want: StatusFailed, wantErr: "failing the step instead of assuming a no-op"},
		{name: "validation before publication blocks invalid changes", inventory: "complete", change: imageMirroringConfigPath, tools: generated, want: StatusFailed, wantErr: "nothing was published"},
		{name: "empty diff with incomplete inventory fails before no-op", inventory: "partial", tools: generated, want: StatusFailed, wantErr: "scos _releases ci-arm64 config"},
		{name: "committed complete inventory is a no-op with a receipt", inventory: "complete", tools: generated, want: StatusDone, receipt: noChanges},
		{name: "no changes becomes Done with no-op receipt", inventory: "none", want: StatusDone, receipt: noChanges},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tools, markers := t.TempDir(), filepath.Join(t.TempDir(), "calls")
			if tc.inventory == "none" {
				step := Step{ID: "publish", Kind: KindPublish}
				publisher := &stubPublisher{noChanges: true, tool: filepath.Join(tools, "prcreator")}
				writeTestTools(t, tools, markers, []string{"prcreator"}, nil)
				record := &StepRecord{ID: step.ID}
				status, err := publishStep(record, step, publisher, &Runner{Confirm: true})
				requireErrorContains(t, err, "")
				if status != tc.want || !slices.Equal(record.Receipts, []string{tc.receipt}) || record.PRNumber != 0 || record.PRURL != "" {
					t.Fatalf("status = %s, record = %+v, want Done with no-op receipt and no PR", status, record)
				}
				assertToolCalls(t, markers, "")
				return
			}
			repo, state := seedRepo(t, PhasePre, "release-controllers-init-golden.py")
			switch tc.inventory {
			case "complete":
				writePreInventory(t, repo)
			case "partial":
				writePartialPreInventory(t, repo)
			}
			if tc.inventory != "" {
				gitIn(t, repo, "add", ".")
				gitIn(t, repo, "commit", "-m", "commit pre inventory")
			}
			overrides := map[string]string{"prcreator": stubPRCreator(markers, tc.reference)}
			if tc.change != "" {
				overrides["rpm-deps-mirroring-services"] = fmt.Sprintf("echo rpm-deps-mirroring-services >> %q\nmkdir -p %q\necho generated > %q\n", markers, filepath.Dir(tc.change), tc.change)
			}
			writeTestTools(t, tools, markers, ToolNames(), overrides)
			step := plannedStep(t, PhasePre, "pre:configs-pr")
			state.Steps[step.ID] = &StepRecord{ID: step.ID, Status: StatusReady}
			opts := StepOptions{Versions: versionsFixture(), ReleaseRepo: repo, Confirm: !tc.dry, Tools: testToolResolver(t, tools), Publish: testPublishOptions()}
			failed := ExecuteReady(state, []Step{step}, &Runner{Confirm: !tc.dry, Offline: tc.offline}, testImplementations(t, opts, []Step{step}))
			record := state.Steps[step.ID]
			assertExecutedStep(t, step.ID, record, failed, tc.want, tc.wantErr)
			assertToolCalls(t, markers, tc.tools)
			if tc.receipt != "" && !slices.Contains(record.Receipts, tc.receipt) {
				t.Errorf("missing %q: %v", tc.receipt, record.Receipts)
			}
			wantURL := ""
			if tc.pr != 0 {
				wantURL = fmt.Sprintf("https://github.com/openshift/release/pull/%d", tc.pr)
			}
			if record.PRNumber != tc.pr || record.PRURL != wantURL {
				t.Errorf("PR = %d/%q, want %d/%q", record.PRNumber, record.PRURL, tc.pr, wantURL)
			}
			if tc.inventory == "partial" {
				if !strings.Contains(record.Error, "missing expected pre-phase artifacts") || gitIn(t, repo, "status", "--porcelain") != "" {
					t.Fatalf("expected missing-artifact failure on a clean worktree: %+v", record)
				}
			}
			if tc.name == "missing PR reference fails closed" && !strings.Contains(record.Error, "no PR reference") {
				t.Errorf("wrong publication error: %s", record.Error)
			}
		})
	}
}
