package branchingorchestrator

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"sigs.k8s.io/prow/pkg/github"
)

const (
	testCutMain  = "cut:main-pr"
	testCutHead  = "ocp-5.1-to-5.2-branching"
	testCutTitle = "Branch OpenShift 5.1 and open development for 5.2"
	testMergeSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
)

// TestReconcileMerges checks PR identity, merge outcomes and eligibility after discovery.
func TestReconcileMerges(t *testing.T) {
	open := openPullRequest(5001, testCutTitle, testCutHead)
	open.Head.Repo.FullName = "openshift/release"
	wrongBase, fork := *open, *open
	wrongBase.Base.Ref = "other"
	sha := testMergeSHA
	wrongBase.Merged, wrongBase.MergeSHA = true, &sha
	fork.Head.Repo.FullName = "other/release"
	main := Step{ID: testCutMain, Kind: KindPublish, Phase: PhaseCut, Title: testCutTitle, SourceBranch: testCutHead}
	for _, tc := range []struct {
		name                                     string
		prior                                    StepStatus
		open                                     []*github.PullRequest
		recorded                                 *github.PullRequest
		number                                   int
		applied                                  fakeAppliedStep
		want                                     StepStatus
		wantPR                                   int
		wantSHA, wantErr, receipt                string
		neverPublished, noRetry, reconcile, skip bool
		queries                                  []string
	}{
		{name: "discovery matches exact head and base, clearing stale error and publication evidence", prior: StatusUnknown, open: []*github.PullRequest{&wrongBase, openPullRequest(5002, testCutTitle, "unrelated"), open}, neverPublished: true, want: StatusWaitingMerge, wantPR: 5001, receipt: "discovered open PR #5001"},
		{name: "legacy Ready without receipt discovers open PR", prior: StatusReady, open: []*github.PullRequest{open}, want: StatusWaitingMerge, wantPR: 5001},
		{name: "recorded open PR restores missing URL", prior: StatusWaitingMerge, number: 5001, recorded: open, want: StatusWaitingMerge, wantPR: 5001},
		{name: "recorded merged PR records SHA", prior: StatusWaitingMerge, number: 5001, recorded: pullRequest(5001, "closed", true, testMergeSHA), want: StatusDone, wantPR: 5001, wantSHA: testMergeSHA, receipt: "PR #5001 merged as " + testMergeSHA},
		{name: "recorded merged PR without SHA cannot unblock dependents", prior: StatusWaitingMerge, number: 5001, recorded: pullRequest(5001, "closed", true, ""), want: StatusUnknown, wantPR: 5001, wantErr: "did not provide a valid merge SHA"},
		{name: "recorded closed unmerged PR fails", prior: StatusWaitingMerge, number: 5001, recorded: pullRequest(5001, "closed", false, ""), want: StatusFailed, wantPR: 5001, wantErr: "was closed without merging"},
		{name: "recorded PR not found stays WaitingMerge", prior: StatusWaitingMerge, number: 4040, want: StatusWaitingMerge, wantPR: 4040},
		{name: "recorded wrong base is untrusted", prior: StatusWaitingMerge, number: 5001, recorded: &wrongBase, want: StatusUnknown, wantPR: 5001, wantErr: "does not match planned head"},
		{name: "fork PR head-repo rejection", prior: StatusPending, open: []*github.PullRequest{&fork}, want: StatusUnknown, wantErr: "no open PR was found"},
		{name: "recorded fork PR head-repo rejection", prior: StatusWaitingMerge, number: 5001, recorded: &fork, want: StatusUnknown, wantPR: 5001, wantErr: "does not match planned head"},
		{name: "same-head title mismatch is ambiguous", prior: StatusPending, open: []*github.PullRequest{openPullRequest(5002, "wrong title", testCutHead)}, want: StatusUnknown, wantErr: "does not match the planned title"},
		{name: "two matching heads are ambiguous", open: []*github.PullRequest{open, openPullRequest(5002, testCutTitle, testCutHead)}, want: StatusUnknown, wantErr: "2 open PRs share the source branch"},
		{name: "already applied on main becomes Done", applied: fakeAppliedStep{applied: true}, want: StatusDone, receipt: "repository-confirmed no-op"},
		{name: "fail-closed discovery blocks confirmed publication", prior: StatusReady, want: StatusUnknown, wantErr: "publishing is blocked to prevent duplicate PRs", reconcile: true},
		{name: "failed detector leaves Unknown", applied: fakeAppliedStep{err: fmt.Errorf("detection exploded")}, want: StatusUnknown, wantErr: "could not determine whether changes are applied: detection exploded"},
		{name: "default retry restores Ready when dependencies are Done", prior: StatusFailed, neverPublished: true, reconcile: true, want: StatusReady},
		{name: "no-retry keeps failure terminal", prior: StatusFailed, neverPublished: true, reconcile: true, noRetry: true, want: StatusFailed},
		{name: "open PR list fetched once for multiple publish steps", want: StatusUnknown, wantErr: "no open PR was found", queries: []string{"list: openshift/release"}},
		{name: "Done and non-publish steps are not queried", prior: StatusDone, want: StatusDone, skip: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			steps := []Step{{ID: "manual", Kind: KindManual}, main}
			if tc.queries != nil {
				steps = append(steps, Step{ID: "sibling", Kind: KindPublish})
			}
			state := stateWith(map[string]StepStatus{"manual": StatusDone})
			if tc.prior != "" {
				state.Steps[main.ID] = &StepRecord{ID: main.ID, Status: tc.prior, PRNumber: tc.number, NeverPublished: tc.neverPublished}
				if tc.prior == StatusUnknown {
					state.Steps[main.ID].Error = "previous discovery error"
				}
			}
			client := &fakePullRequestClient{pulls: tc.open, prs: map[int]*github.PullRequest{tc.number: tc.recorded}}
			NewGitHubReconciler(steps, state, client, map[string]StepRunner{main.ID: &tc.applied}).ReconcileMerges()
			if tc.reconcile {
				steps[1].DependsOn = []string{"manual"}
				r := NewReconciler(steps, state, nil)
				if tc.noRetry {
					r.DisableRetry()
				}
				r.Reconcile()
				if tc.want == StatusUnknown && len(r.ReadySteps()) != 0 {
					t.Fatal("Unknown publish step became executable")
				}
			}
			record := state.Steps[main.ID]
			if record.Status != tc.want || record.PRNumber != tc.wantPR || record.MergeSHA != tc.wantSHA {
				t.Fatalf("unexpected record: %+v", record)
			}
			if tc.wantErr == "" && record.Error != "" || !strings.Contains(record.Error, tc.wantErr) {
				t.Errorf("error = %q, want %q", record.Error, tc.wantErr)
			}
			if !strings.Contains(strings.Join(record.Receipts, "\n"), tc.receipt) {
				t.Errorf("receipts = %v, want %q", record.Receipts, tc.receipt)
			}
			if tc.want == StatusWaitingMerge && tc.wantPR == 5001 && (record.PRURL != open.HTMLURL || record.NeverPublished) {
				t.Errorf("unexpected publication evidence: %+v", record)
			}
			if tc.queries != nil || tc.skip {
				if diff := cmp.Diff(tc.queries, client.queries); diff != "" {
					t.Errorf("queries (-want +got):\n%s", diff)
				}
			}
		})
	}
}

// TestReconstructPhase checks that only conclusive discovery authorizes new publication.
func TestReconstructPhase(t *testing.T) {
	step := Step{ID: testCutMain, Kind: KindPublish, Phase: PhaseCut, SourceBranch: testCutHead, Title: testCutTitle}
	wrongBase := openPullRequest(5100, testCutTitle, testCutHead)
	wrongBase.Base.Ref = "other"
	const conflict = "already exists without a matching PR"
	for _, tc := range []struct {
		name                                         string
		prior, want                                  StepStatus
		open                                         *github.PullRequest
		history                                      string
		existingRef, neverPublished, wantPublishable bool
		legacyRecovery                               bool
		wantPR                                       int
		wantErr, wantReceipt                         string
	}{
		{name: "legacy Ready without evidence and empty history fails closed", prior: StatusReady, want: StatusUnknown, wantErr: "no reliable evidence that publication was never attempted"},
		{name: "legacy Ready recovers from Unknown with matching merged history", prior: StatusReady, legacyRecovery: true, want: StatusDone, wantPR: 4001, history: mergedHistory(4001, testMergeSHA), wantReceipt: "PR #4001 merged as " + testMergeSHA},
		{name: "existing source ref without matching PR blocks create-only publication", prior: StatusReady, want: StatusUnknown, existingRef: true, neverPublished: true, wantErr: conflict, wantReceipt: "resolve the conflicting branch"},
		{name: "same head on different base is not a match and existing ref remains ambiguous", prior: StatusReady, want: StatusUnknown, open: wrongBase, existingRef: true, neverPublished: true, wantErr: conflict, wantReceipt: "resolve the conflicting branch"},
		{name: "empty history and absent ref establish never-published evidence", prior: StatusUnknown, neverPublished: true, want: StatusPending, wantPublishable: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := stateWith(map[string]StepStatus{step.ID: tc.prior})
			record := state.Steps[step.ID]
			record.NeverPublished = tc.neverPublished
			implementations := map[string]StepRunner{step.ID: &fakeAppliedStep{}}
			if tc.legacyRecovery {
				got := ReconstructPhase([]Step{step}, state, &fakePullRequestClient{}, implementations, PhaseCut, false, nil)
				if len(got) != 0 || record.Status != StatusUnknown || record.PRNumber != 0 {
					t.Fatalf("empty history authorized legacy Ready: %+v, publishable = %v", record, got)
				}
			}
			if tc.prior == StatusUnknown {
				record.observeUnknown(time.Unix(1, 0).UTC(), "previous discovery error")
			}
			client := &fakePullRequestClient{history: map[string]string{step.SourceBranch: tc.history}}
			if tc.open != nil {
				client.pulls = []*github.PullRequest{tc.open}
			}
			if tc.existingRef {
				client.refs = map[string]string{"heads/" + step.SourceBranch: "existing"}
			}
			got := ReconstructPhase([]Step{step}, state, client, implementations, PhaseCut, false, nil)
			if got.Has(step.ID) != tc.wantPublishable || record.Status != tc.want || record.PRNumber != tc.wantPR || record.NeverPublished != tc.neverPublished {
				t.Fatalf("record = %+v, publication evidence = %v", record, got)
			}
			if tc.wantErr == "" && record.Error != "" || !strings.Contains(record.Error, tc.wantErr) || !strings.Contains(strings.Join(record.Receipts, "\n"), tc.wantReceipt) {
				t.Errorf("error = %q, receipts = %v; want %q and %q", record.Error, record.Receipts, tc.wantErr, tc.wantReceipt)
			}
			if tc.wantPR != 0 && (record.MergeSHA != testMergeSHA || record.PRURL != "https://example.invalid/4001") {
				t.Errorf("historical PR evidence not restored: %+v", record)
			}
			if tc.wantPR == 0 && record.PRURL != "" {
				t.Errorf("unexpected PR URL: %q", record.PRURL)
			}
			wantQueries := []string{"list: openshift/release", "history: " + step.SourceBranch + " -> main"}
			if tc.existingRef || tc.wantPublishable {
				wantQueries = append(wantQueries, "ref: heads/"+step.SourceBranch)
			}
			if diff := cmp.Diff(wantQueries, client.queries); diff != "" {
				t.Errorf("queries (-want +got):\n%s", diff)
			}
		})
	}
}

// fakeAppliedStep reports an already-applied result without running external tools.
type fakeAppliedStep struct {
	applied bool
	err     error
}

// Run returns no commands because this fake only serves discovery.
func (s *fakeAppliedStep) Run(Step) ([]Command, error) { return nil, nil }

// AlreadyApplied returns the configured detection result.
func (s *fakeAppliedStep) AlreadyApplied(context.Context) (bool, error) { return s.applied, s.err }
