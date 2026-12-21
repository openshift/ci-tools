package branchingorchestrator

import (
	"context"
	"fmt"
	"time"

	githubql "github.com/shurcooL/githubv4"
	"github.com/sirupsen/logrus"

	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/prow/pkg/github"
)

// StatusUnknown marks a publish step whose PR state GitHub reconciliation
// could not determine. The record carries the reason and is checked again
// on the next online phase run that includes the step.
const StatusUnknown StepStatus = "Unknown"

// pullRequestClient is the slice of the prow GitHub client the
// reconciliation needs; the github.Client of prow's flagutil satisfies
// it. GetPullRequests returns the OPEN pull requests of a repository and
// works with GitHub App authentication, unlike the search API.
type pullRequestClient interface {
	// GetPullRequests returns the open pull requests of a repository.
	GetPullRequests(org, repo string) ([]github.PullRequest, error)
	// GetPullRequest returns one pull request.
	GetPullRequest(org, repo string, number int) (*github.PullRequest, error)
	// GetRef resolves a git ref in the repository.
	GetRef(org, repo, ref string) (string, error)
}

type pullRequestHistoryClient interface {
	QueryWithGitHubAppsSupport(context.Context, interface{}, map[string]interface{}, string) error
}

// appliedStep is implemented by publish step runners that can detect
// whether their changes are already applied on the workspace, so
// reconciliation can confirm a repository-level no-op for a step whose PR
// is not open anymore, e.g. merged before the state recorded it.
type appliedStep interface {
	// AlreadyApplied reports whether the step's post-application state is
	// present on the workspace.
	AlreadyApplied(ctx context.Context) (bool, error)
}

// GitHubReconciler reconstructs the PR state of the publish steps against
// openshift/release, so phases resume without manual flags and never
// republish work that already has a PR or already landed on main.
type GitHubReconciler struct {
	steps  []Step
	state  *State
	client pullRequestClient
	// implementations holds the step runners of the plan, so the
	// reconciler can ask them whether their changes are already applied
	// on the workspace. A missing detector cannot establish that publication
	// is safe.
	implementations map[string]StepRunner
	phase           Phase
	noRetry         bool
	publishable     sets.Set[string]
}

// NewGitHubReconciler returns a reconciler that queries the given client
// for the PRs of the plan's publish steps. implementations may be nil or
// partial; see GitHubReconciler.implementations.
func NewGitHubReconciler(steps []Step, state *State, client pullRequestClient, implementations map[string]StepRunner) *GitHubReconciler {
	return &GitHubReconciler{steps: steps, state: state, client: client, implementations: implementations}
}

// ReconstructPhase reconciles the current phase and its prerequisites.
// Only this phase can start new work. A nil client checks the workspace
// alone for prerequisites and explicit merge acknowledgment targets.
// It returns the steps with conclusive evidence for new publication in
// this invocation; the set is never nil, even with no client.
func ReconstructPhase(steps []Step, state *State, client pullRequestClient, implementations map[string]StepRunner, phase Phase, noRetry bool, mergeTargets []string) sets.Set[string] {
	if client == nil {
		targets := sets.New[string](mergeTargets...)
		var local []Step
		for _, step := range steps {
			if step.Phase != phase || targets.Has(step.ID) {
				local = append(local, step)
			}
		}
		steps = local
	}
	r := NewGitHubReconciler(steps, state, client, implementations)
	r.phase, r.noRetry = phase, noRetry
	r.publishable = sets.New[string]()
	r.ReconcileMerges()
	return r.publishable
}

// Configured reports whether the GitHub App authentication is complete
// enough for the read-only reconciliation queries.
func (a GitHubAuth) Configured() bool {
	return a.AppID != "" && a.AppPrivateKeyPath != ""
}

// ReconcileMerges reconstructs the PR state of every publish step that
// is not Done, even one whose record is missing entirely (lost state): a
// step with a recorded PR number is looked up directly; a step without
// one is matched against the open PRs of openshift/release by its source
// branch and base branch, and its PR identity is verified against the
// planned title, never via a first-title-hit fallback. When scoped to an
// executing phase, a branch-filtered history lookup also distinguishes
// genuinely new work from closed PRs without a saved reference.
func (r *GitHubReconciler) ReconcileMerges() {
	var open []github.PullRequest
	listed := false
	var listErr error
	for _, step := range r.steps {
		if step.Kind != KindPublish {
			continue
		}
		record, ok := r.state.Steps[step.ID]
		if ok && record.Status == StatusDone {
			continue
		}
		if !ok {
			record = newStepRecord(step)
			if r.phase == "" {
				// The unscoped API cannot distinguish new work from a
				// lost publication receipt; only the CLI checks history.
				record.NeverPublished = false
			}
			r.state.Steps[step.ID] = record
		}
		if r.client == nil {
			if record.Status != StatusWaitingMerge {
				r.reconcileWithoutOpenPR(step, record)
			}
			continue
		}
		if record.PRNumber != 0 {
			pr, err := r.client.GetPullRequest(prOrganization, prRepo, record.PRNumber)
			if err != nil {
				logrus.WithField("step", step.ID).WithError(err).Warn("failed to look up the recorded PR of the step")
				if record.Status != StatusWaitingMerge && record.Status != StatusFailed {
					r.blockUnknown(step, record, fmt.Sprintf("could not look up recorded PR #%d: %v", record.PRNumber, err))
				}
				continue
			}
			if pr == nil || pr.Number != record.PRNumber || pr.Head.Ref != step.SourceBranch || pr.Base.Ref != prBaseBranch || !releaseHead(pr.Head.Repo.FullName) {
				r.blockUnknown(step, record, fmt.Sprintf("recorded PR #%d does not match planned head %s and base %s; verify the saved PR reference", record.PRNumber, step.SourceBranch, prBaseBranch))
				continue
			}
			r.applyMergeState(step, record, pr)
			continue
		}
		if !listed {
			open, listErr = r.client.GetPullRequests(prOrganization, prRepo)
			listed = true
		}
		if listErr != nil {
			r.blockUnknown(step, record, fmt.Sprintf("failed to list the open PRs of openshift/release: %v", listErr))
			continue
		}
		r.discoverPullRequest(step, record, open)
	}
}

// discoverPullRequest reconstructs the PR state of a step without a
// recorded PR from the open PRs of openshift/release. The candidates are
// the open PRs whose head ref is the step's source branch and whose base
// is main: exactly one candidate whose title also matches the planned PR
// title keeps the step WaitingMerge and records the PR reference; more
// than one candidate, or a single candidate whose title does not match,
// is ambiguous and blocks the step. With no candidate at all, a step whose
// changes are already applied on the workspace becomes Done as a
// repository-confirmed no-op. Otherwise PR history may establish that
// the step is new, or discovery leaves it Unknown.
func (r *GitHubReconciler) discoverPullRequest(step Step, record *StepRecord, open []github.PullRequest) {
	var candidates []github.PullRequest
	for i := range open {
		pr := open[i]
		if pr.Head.Ref != step.SourceBranch || pr.Base.Ref != prBaseBranch || !releaseHead(pr.Head.Repo.FullName) {
			continue
		}
		candidates = append(candidates, pr)
	}
	switch {
	case len(candidates) == 1 && candidates[0].Title == step.Title:
		pr := candidates[0]
		record.PRNumber = pr.Number
		record.PRURL = pr.HTMLURL
		record.Status = StatusWaitingMerge
		record.Error = ""
		record.NeverPublished = false
		record.Receipts = append(record.Receipts, fmt.Sprintf("GitHub reconciliation: discovered open PR #%d waiting for the merge", pr.Number))
		logrus.WithField("step", step.ID).Infof("discovered open PR #%d, waiting for the merge", pr.Number)
	case len(candidates) > 1:
		r.blockUnknown(step, record, fmt.Sprintf("%d open PRs share the source branch %s", len(candidates), step.SourceBranch))
	case len(candidates) == 1:
		r.blockUnknown(step, record, fmt.Sprintf("open PR #%d shares the source branch %s but its title %q does not match the planned title %q",
			candidates[0].Number, step.SourceBranch, candidates[0].Title, step.Title))
	default:
		r.reconcileWithoutOpenPR(step, record)
	}
}

// releaseHead accepts same-repository heads, or absent metadata for deleted heads.
func releaseHead(fullName string) bool {
	return fullName == "" || fullName == prOrganization+"/"+prRepo
}

func (r *GitHubReconciler) reconcileWithoutOpenPR(step Step, record *StepRecord) {
	applied, appliedErr := r.changesAlreadyApplied(step)
	if applied && appliedErr == nil {
		record.Status = StatusDone
		record.Error = ""
		record.NeverPublished = false
		now := time.Now().UTC()
		record.EndedAt = &now
		record.Receipts = append(record.Receipts, fmt.Sprintf("GitHub reconciliation: no open PR found for %s and its changes are already applied on current main, marking it Done as a repository-confirmed no-op", step.ID))
		logrus.WithField("step", step.ID).Info("no open PR found and the changes are already applied on current main, the step becomes Done")
		return
	}
	reason := fmt.Sprintf("no open PR was found for the source branch %s and the changes are not applied on current main", step.SourceBranch)
	if appliedErr != nil {
		reason = fmt.Sprintf("could not determine whether changes are applied: %v", appliedErr)
	}
	if client, ok := r.client.(pullRequestHistoryClient); ok && r.phase != "" {
		pr, err := findHistoricalPR(client, step)
		switch {
		case err != nil:
			reason = err.Error()
		case pr != nil:
			r.applyMergeState(step, record, pr)
			return
		case appliedErr == nil && step.Phase == r.phase && record.NeverPublished && record.PRURL == "":
			ref := "heads/" + step.SourceBranch
			if _, err := r.client.GetRef(prOrganization, prRepo, ref); !github.IsNotFound(err) {
				reason := fmt.Sprintf("could not verify that refs/%s is unused: %v", ref, err)
				if err == nil {
					reason = fmt.Sprintf("source ref refs/%s already exists without a matching PR; inspect and resolve the conflicting branch on openshift/release before retrying", ref)
				}
				r.blockUnknown(step, record, reason)
				return
			}
			r.publishable.Insert(step.ID)
			if record.Status == StatusUnknown {
				record.Status = StatusPending // Dependency readiness is computed separately.
				record.Error = ""
			}
			return
		case appliedErr == nil && step.Phase != r.phase:
			reason = fmt.Sprintf("no matching PR or applied changes; run the prerequisite phase %s first", step.Phase)
		case appliedErr == nil:
			reason = "empty PR history and no applied changes, but no reliable evidence that publication was never attempted"
		}
	}
	if r.phase == "" && appliedErr == nil && record.NeverPublished && record.Status != StatusUnknown {
		// Standalone merge checking does not decide whether to start new work.
		// Leave it untouched, without granting phase publication evidence.
		return
	}
	r.blockUnknown(step, record, reason)
}

// findHistoricalPR uses the repository connection, not the eventually
// consistent issue search index. Two results are enough to detect
// ambiguity; this only runs when open discovery and AlreadyApplied could
// not settle the step.
func findHistoricalPR(client pullRequestHistoryClient, step Step) (*github.PullRequest, error) {
	var query struct {
		Repository *struct {
			PullRequests *struct {
				TotalCount *int
				Nodes      []struct {
					Number            int
					Title             string
					URL               string
					State             string
					IsCrossRepository bool
					MergeCommit       *struct{ OID string }
				}
			} `graphql:"pullRequests(first: 2, headRefName: $head, baseRefName: $base)"`
		} `graphql:"repository(owner: $owner, name: $name)"`
	}
	vars := map[string]interface{}{
		"owner": githubql.String(prOrganization), "name": githubql.String(prRepo),
		"head": githubql.String(step.SourceBranch), "base": githubql.String(prBaseBranch),
	}
	if err := client.QueryWithGitHubAppsSupport(context.Background(), &query, vars, prOrganization); err != nil {
		return nil, fmt.Errorf("could not look up PR history for %s: %w", step.SourceBranch, err)
	}
	if query.Repository == nil || query.Repository.PullRequests == nil || query.Repository.PullRequests.TotalCount == nil {
		return nil, fmt.Errorf("incomplete PR history response for %s", step.SourceBranch)
	}
	pulls := query.Repository.PullRequests
	switch {
	case *pulls.TotalCount == 0 && len(pulls.Nodes) == 0:
		return nil, nil
	case *pulls.TotalCount != 1 || len(pulls.Nodes) != 1:
		return nil, fmt.Errorf("ambiguous PR history for %s (%d matching PRs)", step.SourceBranch, *pulls.TotalCount)
	}
	p := pulls.Nodes[0]
	if p.Number <= 0 || p.Title != step.Title || p.IsCrossRepository || (p.State != "OPEN" && p.State != "CLOSED" && p.State != "MERGED") {
		return nil, fmt.Errorf("historical PR #%d on %s does not match the planned PR", p.Number, step.SourceBranch)
	}
	pr := &github.PullRequest{Number: p.Number, Title: p.Title, HTMLURL: p.URL, Merged: p.State == "MERGED"}
	if p.State == "CLOSED" {
		pr.State = "closed"
	}
	if p.MergeCommit != nil {
		pr.MergeSHA = &p.MergeCommit.OID
	}
	return pr, nil
}

// blockUnknown records inconclusive discovery without losing evidence of
// whether publication was attempted.
func (r *GitHubReconciler) blockUnknown(step Step, record *StepRecord, reason string) {
	if r.noRetry && record.Status == StatusFailed {
		return
	}
	record.observeUnknown(time.Now().UTC(), fmt.Sprintf("GitHub reconciliation cannot determine the PR state of %s: %s; publishing is blocked to prevent duplicate PRs", step.ID, reason))
	logrus.WithField("step", step.ID).Warn(record.Error)
}

// changesAlreadyApplied asks the step's implementation whether its
// changes are already applied on the workspace. Online phase runs require
// a detector to conclude that the changes are not applied.
func (r *GitHubReconciler) changesAlreadyApplied(step Step) (bool, error) {
	if detector, ok := r.implementations[step.ID].(appliedStep); ok {
		return detector.AlreadyApplied(context.Background())
	}
	if r.phase != "" && r.client != nil {
		return false, fmt.Errorf("no detector for %s", step.ID)
	}
	return false, nil
}

// applyMergeState records the merge state of the step's recorded PR in
// the step record: a merged PR becomes Done with the merge SHA recorded,
// a closed unmerged PR fails the step as needing human attention and an
// open PR keeps WaitingMerge, filling in a missing PR URL.
func (r *GitHubReconciler) applyMergeState(step Step, record *StepRecord, pr *github.PullRequest) {
	if pr.Merged && (pr.MergeSHA == nil || !mergeSHAPattern.MatchString(*pr.MergeSHA)) {
		r.blockUnknown(step, record, fmt.Sprintf("merged PR #%d did not provide a valid merge SHA; verify the merge before acknowledging it", pr.Number))
		return
	}
	record.NeverPublished = false
	record.Error = ""
	if record.PRNumber == 0 {
		record.PRNumber = pr.Number
	}
	if record.PRURL == "" {
		record.PRURL = pr.HTMLURL
	}
	switch {
	case pr.Merged:
		record.MergeSHA = *pr.MergeSHA
		record.Receipts = append(record.Receipts, fmt.Sprintf("GitHub reconciliation: PR #%d merged as %s", pr.Number, record.MergeSHA))
		record.Status = StatusDone
		now := time.Now().UTC()
		record.EndedAt = &now
		logrus.WithField("step", step.ID).Infof("PR #%d is merged, the step becomes Done", pr.Number)
	case pr.State == "closed":
		record.Status = StatusFailed
		record.Error = fmt.Sprintf("PR #%d was closed without merging; needs human attention", pr.Number)
		logrus.WithField("step", step.ID).Warn(record.Error)
	default:
		record.Status = StatusWaitingMerge
		logrus.WithField("step", step.ID).Infof("PR #%d is still open, waiting for the merge", pr.Number)
	}
}
