package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/sirupsen/logrus"

	"sigs.k8s.io/prow/pkg/flagutil"
	"sigs.k8s.io/prow/pkg/github"

	"github.com/openshift/ci-tools/pkg/branchingorchestrator"
)

type options struct {
	version           string
	releaseRepo       string
	stateDir          string
	confirm           bool
	offline           bool
	noRetry           bool
	allowDetached     bool
	authorizeExternal string
	commandTimeout    time.Duration
	assign            string
	githubAppID       string
	githubKeyPath     string
	githubEndpoints   stringSlice
	githubGraphQL     string
	toolsDir          string
	toolOverrides     []string
	workspaceDir      string
	includeScos       bool
	externalTriggers  map[string]string
	markMerged        stringSlice
	markExternalDone  stringSlice
	markDone          stringSlice
	externalNote      string
}

func (o *options) Bind(fs *flag.FlagSet) {
	fs.StringVar(&o.version, "version", "", "The release to cut, e.g. 5.2 (cut 5.2, open development for 5.3, bootstrap 5.4). Required for pre, cut and post.")
	fs.StringVar(&o.releaseRepo, "release-repo", "", "Path to a local clone of openshift/release.")
	fs.StringVar(&o.stateDir, "state-dir", "", "Directory holding the durable orchestrator state. Required.")
	fs.BoolVar(&o.confirm, "confirm", false, "Confirm execution of steps that write or publish anything. Without this flag the orchestrator is a dry run. With --confirm the steps execute in a disposable clone of the release repo, never in the operator's checkout.")
	fs.BoolVar(&o.offline, "offline", false, "Offline mode: no git fetch, GitHub queries, publishing, or external triggers; local tools still run.")
	fs.BoolVar(&o.noRetry, "no-retry", false, "Keep failed steps Failed: re-running a phase does not retry them.")
	fs.BoolVar(&o.allowDetached, "allow-detached", false, "Allow operating on a release repo whose HEAD is not main, e.g. for replaying a historical branching against an old SHA.")
	fs.StringVar(&o.authorizeExternal, "authorize-external", "", "Comma-separated IDs of external steps to authorize in this invocation, e.g. cut:merge-blockers. External steps never run without this, not even with --confirm.")
	fs.DurationVar(&o.commandTimeout, "command-timeout", 0, "Timeout per executed command, e.g. 30m. Zero means the default of 30m.")
	fs.StringVar(&o.assign, "assign", "openshift/test-platform", "Comma-separated assignees for the PRs created by publish steps. Empty means no assignee.")
	fs.StringVar(&o.githubAppID, "github-app-id", "", "ID of the GitHub App used to publish PRs and reconcile merges. Required with --confirm when a publish step runs.")
	fs.StringVar(&o.githubKeyPath, "github-app-private-key-path", "", "Path to the private key of the GitHub App. Required with --confirm when a publish step runs.")
	fs.Var(&o.githubEndpoints, "github-endpoint", "GitHub API endpoint, e.g. https://api.github.com. May be given repeatedly.")
	fs.StringVar(&o.githubGraphQL, "github-graphql-endpoint", "", "GitHub GraphQL endpoint for branch-filtered PR history and signed commits (defaults to https://api.github.com/graphql).")
	fs.StringVar(&o.toolsDir, "tools-dir", "", "Directory containing the branching tools, e.g. the ci-tools binaries. Resolved after --tool.<name> overrides and before the PATH.")
	fs.StringVar(&o.workspaceDir, "workspace-dir", "", "Directory the disposable execution workspace is created under with --confirm, instead of the OS temporary directory.")
	fs.BoolVar(&o.includeScos, "include-scos", false, "Include the scos-<current> image families in the latest-tag move of cut:image-mirrors-pr. Without it their latest tag stays, since the separate OKD SCOS branching moves it later; the PR message carries a review note about it.")
	if o.externalTriggers == nil {
		o.externalTriggers = map[string]string{}
	}
	for _, stepID := range branchingorchestrator.ExternalStepIDs() {
		fs.Var(&externalTriggerFlag{stepID: stepID, overrides: o.externalTriggers}, "external-trigger."+stepID, "Command that triggers the Prow job of "+stepID+", overriding the default `bash hack/job.sh <job>` run in the release repo. The value is split on spaces.")
	}
	fs.Var(&o.markMerged, "mark-merged", "Confirm that a publish step's PR merged, as step[=merge-sha]; accepts WaitingMerge or Unknown steps from any phase. May be given repeatedly.")
	fs.Var(&o.markExternalDone, "mark-external-done", "Confirm an external step from any phase once its prerequisites are Done; append =<url> to record a verification URL. May be given repeatedly.")
	fs.Var(&o.markDone, "mark-done", "Step ID of a manual checklist step completed by the operator, e.g. cut:readiness; marks it Done. May be given repeatedly.")
	fs.StringVar(&o.externalNote, "external-note", "", "Note recorded in the receipt of --mark-external-done, e.g. the Prow job URL.")
	for _, tool := range branchingorchestrator.ToolNames() {
		fs.Var(&toolOverrideFlag{name: tool, overrides: &o.toolOverrides}, "tool."+tool, "Path to the "+tool+" executable, overriding --tools-dir and the PATH.")
	}
}

// stringSlice collects a repeated string flag.
type stringSlice []string

// String renders the collected values comma-separated.
func (s *stringSlice) String() string {
	return strings.Join(*s, ",")
}

// Set appends one value of the repeated flag.
func (s *stringSlice) Set(value string) error {
	*s = append(*s, value)
	return nil
}

// toolOverrideFlag collects the --tool.<name> override of one tool.
type toolOverrideFlag struct {
	name      string
	overrides *[]string
}

// String renders the flag as unset; overrides are applied in order.
func (f *toolOverrideFlag) String() string {
	return ""
}

// Set records the override path for the tool of this flag.
func (f *toolOverrideFlag) Set(value string) error {
	*f.overrides = append(*f.overrides, f.name+"="+value)
	return nil
}

// externalTriggerFlag collects the --external-trigger.<stepID> override of
// one external step.
type externalTriggerFlag struct {
	stepID    string
	overrides map[string]string
}

// String renders the flag as unset.
func (f *externalTriggerFlag) String() string {
	return ""
}

// Set records the trigger command override of the external step.
func (f *externalTriggerFlag) Set(value string) error {
	if strings.TrimSpace(value) == "" {
		return fmt.Errorf("--external-trigger.%s must not be empty", f.stepID)
	}
	f.overrides[f.stepID] = value
	return nil
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	command := os.Args[1]
	switch command {
	case "pre", "cut", "post", "status":
	case "help", "-h", "--help":
		usage()
		return
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n", command)
		usage()
		os.Exit(2)
	}

	var opts options
	fs := flag.NewFlagSet(fmt.Sprintf("branching-orchestrator %s", command), flag.ExitOnError)
	opts.Bind(fs)
	if err := fs.Parse(os.Args[2:]); err != nil {
		logrus.WithError(err).Fatal("failed to parse flags")
	}

	if err := run(command, &opts); err != nil {
		logrus.WithError(err).Fatalf("%s failed", command)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, `usage: branching-orchestrator <command> [flags]

Commands:
  pre      Plan and execute the pre-branching phase.
  cut      Plan and execute the branch-cutting phase.
  post     Plan and execute the post-branching phase.
  status   Print the current state for a version.

Common flags are documented by each command; see --help on a command.`)
}

func run(command string, opts *options) error {
	if opts.stateDir == "" {
		return fmt.Errorf("--state-dir is required")
	}
	if opts.version == "" {
		return fmt.Errorf("--version is required for %s", command)
	}
	versions, err := branchingorchestrator.ResolveVersionSet(opts.version)
	if err != nil {
		return fmt.Errorf("invalid --version: %w", err)
	}
	phase := branchingorchestrator.Phase(command)

	store, err := branchingorchestrator.OpenStore(opts.stateDir, versions.Current)
	if err != nil {
		return err
	}
	defer store.Close()

	state, err := store.LoadOrCreate(versions)
	if err != nil {
		return err
	}

	if command == "status" {
		printState(state)
		return nil
	}

	steps, err := branchingorchestrator.PlanFor(phase, versions)
	if err != nil {
		return err
	}
	allSteps, err := branchingorchestrator.AllSteps(versions)
	if err != nil {
		return fmt.Errorf("invalid plan: %w", err)
	}

	var targets []string
	for _, value := range opts.markMerged {
		stepID, _, _ := strings.Cut(value, "=")
		if err := branchingorchestrator.ValidateStepKind(allSteps, stepID, branchingorchestrator.KindPublish); err != nil {
			return fmt.Errorf("--mark-merged=%s: %w", stepID, err)
		}
		targets = append(targets, stepID)
	}
	externalAcks := map[string][]string{}
	for _, value := range opts.markExternalDone {
		stepID, url, _ := strings.Cut(value, "=")
		if err := branchingorchestrator.ValidateStepKind(allSteps, stepID, branchingorchestrator.KindExternal); err != nil {
			return fmt.Errorf("--mark-external-done=%s: %w", value, err)
		}
		targets = append(targets, stepID)
		externalAcks[stepID] = append(externalAcks[stepID], url)
	}
	scope, err := branchingorchestrator.ReconciliationScope(allSteps, phase, targets, state)
	if err != nil {
		return err
	}
	for _, stepID := range opts.markDone {
		if !isManualStep(allSteps, stepID) {
			return fmt.Errorf("--mark-done=%s: only a manual checklist step can be marked done", stepID)
		}
		if err := branchingorchestrator.MarkManualDone(state, stepID); err != nil {
			return fmt.Errorf("--mark-done=%s: %w", stepID, err)
		}
	}

	if opts.releaseRepo == "" {
		return fmt.Errorf("--release-repo is required for %s", command)
	}
	// The workspace over the operator's checkout is validated (and
	// fetched, unless offline) BEFORE the GitHub reconciliation: the step
	// implementations built on it let the reconciliation confirm
	// already-applied changes, even from an empty state.
	workspace, err := branchingorchestrator.OpenWorkspace(opts.releaseRepo, branchingorchestrator.WorkspaceOptions{
		Offline:       opts.offline,
		AllowDetached: opts.allowDetached,
	})
	if err != nil {
		return err
	}
	baseSHA, err := workspace.Fetch()
	if err != nil {
		return err
	}
	if state.ReleaseRepoSHA == "" {
		state.ReleaseRepoSHA = baseSHA
	}
	// Confirmed execution happens in a disposable clone of the checkout,
	// so the operator's checkout is never executed against or mutated; a
	// dry run keeps the read-only operator checkout, since it executes
	// nothing.
	execution, err := workspace.PrepareExecutionWorkspace(opts.confirm, opts.workspaceDir, baseSHA)
	if err != nil {
		return err
	}
	defer execution.Close()

	// Step implementations plug in here; a step without an entry is
	// reported as not implemented and stays Pending. Construction is the
	// pre-flight: with --confirm it fails hard, before any command runs,
	// on missing GitHub App auth or missing tools. The implementations
	// are built for every step of the phase (not only the ready ones), so
	// the GitHub reconciliation below can ask any of them whether its
	// changes are already applied; ExecuteReady only runs the ready ones.
	tools, err := branchingorchestrator.NewToolResolver(opts.toolOverrides, opts.toolsDir)
	if err != nil {
		return err
	}
	stepOpts := branchingorchestrator.StepOptions{
		Versions:    versions,
		ReleaseRepo: execution.AbsPath(),
		Tools:       tools,
		Confirm:     opts.confirm,
		BaseSHA:     state.ReleaseRepoSHA,
		IncludeScos: opts.includeScos,
		External: branchingorchestrator.ExternalOptions{
			TriggerOverrides: opts.externalTriggers,
		},
		Publish: branchingorchestrator.PublishOptions{
			Assign: opts.assign,
			GitHub: branchingorchestrator.GitHubAuth{
				AppID:             opts.githubAppID,
				AppPrivateKeyPath: opts.githubKeyPath,
				Endpoints:         opts.githubEndpoints,
				GraphQLEndpoint:   opts.githubGraphQL,
			},
		},
	}
	implementations, err := branchingorchestrator.StepImplementations(stepOpts, steps)
	if err != nil {
		return err
	}

	// Apply acknowledgments supported by saved state before discovery can
	// replace that evidence (for example, reset an Unknown step to Pending).
	acknowledger := branchingorchestrator.NewReconciler(scope, state, nil)
	var unresolvedMergeAcks []string
	var unresolvedMergeTargets []string
	for _, value := range opts.markMerged {
		stepID, sha, _ := strings.Cut(value, "=")
		if err := acknowledger.MarkMergedWithSHA(stepID, sha); err != nil {
			// The target is valid, but discovery may still need to establish its status.
			unresolvedMergeAcks = append(unresolvedMergeAcks, value)
			unresolvedMergeTargets = append(unresolvedMergeTargets, stepID)
		}
	}
	if _, err := applyExternalAcks(acknowledger, scope, externalAcks, opts.externalNote); err != nil {
		return err
	}

	var probes []branchingorchestrator.Step
	for _, step := range scope {
		if step.Phase != phase && step.Kind == branchingorchestrator.KindPublish {
			if record := state.Steps[step.ID]; record == nil || record.Status != branchingorchestrator.StatusDone {
				probes = append(probes, step)
			}
		}
	}
	// Earlier phases are probed, never executed. Don't require their
	// generator tools as a condition of checking the committed tree.
	stepOpts.Confirm = false
	probeImplementations, err := branchingorchestrator.StepImplementations(stepOpts, probes)
	if err != nil {
		return err
	}
	for id, implementation := range probeImplementations {
		implementations[id] = implementation
	}

	var client github.Client
	if opts.offline {
		logrus.Info("offline mode: skipping GitHub queries; checking the local tree for prerequisites")
	} else if stepOpts.Publish.GitHub.Configured() {
		client, err = githubClientFor(opts)
		if err != nil {
			return err
		}
	} else {
		logrus.Warn("GitHub queries skipped: no GitHub App credentials configured")
	}
	reconcileImplementations := implementations
	if !opts.confirm && !opts.offline {
		// Without an origin, Fetch uses the checkout's HEAD as the base.
		head, err := workspace.Head()
		if err != nil {
			return err
		}
		if head != baseSHA {
			detectionErr := fmt.Errorf("operator checkout is at %s but origin/main is at %s; repository detection is unavailable until the checkout is updated", head, baseSHA)
			reconcileImplementations = make(map[string]branchingorchestrator.StepRunner, len(implementations))
			for id, implementation := range implementations {
				reconcileImplementations[id] = unavailableDetector{StepRunner: implementation, err: detectionErr}
			}
		}
	}
	publishable := branchingorchestrator.ReconstructPhase(scope, state, client, reconcileImplementations, phase, opts.noRetry || !opts.confirm, unresolvedMergeTargets)

	// On fresh state, discovery can establish a merge target's status or
	// unblock an external acknowledgment. Give those flags another chance.
	for _, value := range unresolvedMergeAcks {
		stepID, sha, _ := strings.Cut(value, "=")
		if err := acknowledger.MarkMergedWithSHA(stepID, sha); err != nil {
			return fmt.Errorf("--mark-merged=%s: %w", value, err)
		}
	}
	deferred, err := applyExternalAcks(acknowledger, scope, externalAcks, opts.externalNote)
	if err != nil {
		return err
	}
	acknowledger.ReconcileAfterExecution()
	var authorized []string
	if !opts.offline {
		authorized = parseAuthorizeExternal(opts.authorizeExternal)
	}
	reconciler := branchingorchestrator.NewReconciler(steps, state, authorized)
	if opts.noRetry || !opts.confirm {
		reconciler.DisableRetry()
	}
	reconciler.Reconcile()

	var unknown []string
	if opts.confirm && !opts.offline {
		// Acknowledgment-only targets are not part of the execution plan.
		phaseScope, err := branchingorchestrator.ReconciliationScope(allSteps, phase, nil, state)
		if err != nil {
			return err
		}
		unknown = branchingorchestrator.UnknownSteps(phaseScope, state)
		if len(unknown) > 0 {
			clear(publishable) // Keep local generation and validation, but do not publish any PR.
		}
	}
	runner := &branchingorchestrator.Runner{Confirm: opts.confirm, Timeout: opts.commandTimeout, Workspace: execution, Offline: opts.offline, Publishable: publishable}
	failed := branchingorchestrator.ExecuteReady(state, reconciler.ReadySteps(), runner, implementations)
	// Re-reconcile so dependents and next actions reflect what just ran.
	acknowledger = branchingorchestrator.NewReconciler(scope, state, authorized)
	acknowledger.ReconcileAfterExecution()

	nextActions := append(acknowledger.NextActionsForPhase(phase), deferred...)
	manualChecklist := branchingorchestrator.ManualChecklist(allSteps, state)
	printPlan(phase, versions, steps, state, opts, nextActions, manualChecklist)

	if err := store.Save(state); err != nil {
		return err
	}
	reportPath, err := branchingorchestrator.WriteReport(opts.stateDir, phase, versions, steps, state, manualChecklist, nextActions)
	if err != nil {
		return err
	}
	logrus.Infof("report written to %s", reportPath)

	if len(failed) > 0 {
		logrus.Warnf("%d step(s) failed in this invocation: %s", len(failed), strings.Join(failed, ", "))
	}
	// The exit code reflects the FINAL state: a failure persisted by an
	// earlier invocation keeps the run non-zero until it is retried or
	// resolved.
	if final := branchingorchestrator.FailedSteps(state); len(final) > 0 {
		return fmt.Errorf("%d step(s) failed: %s", len(final), strings.Join(final, ", "))
	}
	if opts.confirm && opts.offline {
		unknown = branchingorchestrator.UnknownBlockingPublication(steps, scope, state)
	}
	if len(unknown) > 0 {
		return fmt.Errorf("%d step(s) have Unknown PR state: %s", len(unknown), strings.Join(unknown, ", "))
	}
	mode := "dry run"
	if opts.confirm {
		mode = "run"
	}
	logrus.Infof("%s of phase %s for release %s complete; state saved to %s", mode, phase, versions.Current, opts.stateDir)
	return nil
}

// unavailableDetector replaces repository detection for reconciliation against a stale checkout.
type unavailableDetector struct {
	branchingorchestrator.StepRunner
	err error
}

// AlreadyApplied reports why the workspace cannot be used for detection.
func (d unavailableDetector) AlreadyApplied(context.Context) (bool, error) {
	return false, d.err
}

// applyExternalAcks records verified external jobs in dependency order and
// returns replay instructions for acknowledgments still blocked by prerequisites.
func applyExternalAcks(reconciler *branchingorchestrator.Reconciler, scope []branchingorchestrator.Step, acks map[string][]string, note string) ([]string, error) {
	var deferred []string
	for _, step := range scope {
		for _, url := range acks[step.ID] {
			applied, err := reconciler.MarkExternalDone(step.ID, url, note)
			if err != nil {
				return nil, err
			}
			if !applied {
				deferred = append(deferred, fmt.Sprintf("replay --mark-external-done=%s after its prerequisites are Done", step.ID))
			}
		}
	}
	return deferred, nil
}

// isManualStep reports whether the given step ID belongs to a manual
// checklist step of the plan.
func isManualStep(steps []branchingorchestrator.Step, stepID string) bool {
	for _, step := range steps {
		if step.ID == stepID {
			return step.Kind == branchingorchestrator.KindManual
		}
	}
	return false
}

// parseAuthorizeExternal splits the --authorize-external flag into step
// IDs, dropping empty entries.
func parseAuthorizeExternal(value string) []string {
	var ids []string
	for _, id := range strings.Split(value, ",") {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			ids = append(ids, trimmed)
		}
	}
	return ids
}

// githubClientFor returns a GitHub client for the merge reconciliation,
// constructed through prow's flagutil.GitHubOptions from the GitHub flags
// the CLI already takes, so it shares the GitHub App authentication
// machinery with prcreator. The client only performs read-only queries.
func githubClientFor(opts *options) (github.Client, error) {
	ghOptions := &flagutil.GitHubOptions{}
	fs := flag.NewFlagSet("github-reconciliation", flag.ContinueOnError)
	ghOptions.AddFlags(fs)
	args := []string{"--github-app-id", opts.githubAppID, "--github-app-private-key-path", opts.githubKeyPath}
	for _, endpoint := range opts.githubEndpoints {
		args = append(args, "--github-endpoint", endpoint)
	}
	if opts.githubGraphQL != "" {
		args = append(args, "--github-graphql-endpoint", opts.githubGraphQL)
	}
	if err := fs.Parse(args); err != nil {
		return nil, fmt.Errorf("failed to configure the GitHub client: %w", err)
	}
	client, err := ghOptions.GitHubClient(false)
	if err != nil {
		return nil, err
	}
	// An absent source ref is expected during discovery, not a transient error.
	client.SetMax404Retries(0)
	return client, nil
}

// printPlan prints a human-readable plan with per-step statuses. It clearly
// marks the PR title and source branch each publish step would create, what
// it is gated on, a receipts summary, the next actions and the manual
// checklist.
func printPlan(phase branchingorchestrator.Phase, versions *branchingorchestrator.VersionSet, steps []branchingorchestrator.Step, state *branchingorchestrator.State, opts *options, nextActions []string, manualChecklist []branchingorchestrator.Step) {
	fmt.Printf("Branching orchestrator: phase %q for release %s (previous: %s, next: %s, future: %s)\n",
		phase, versions.Current, versions.Previous, versions.Next, versions.Future)
	if !opts.confirm {
		fmt.Println("DRY RUN: no generator tools will be executed and nothing will be published; workspace git operations still run and the state and report files are written. Pass --confirm to execute.")
	}
	fmt.Println()
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "STATUS\tSTEP\tKIND\tGATE\tDETAILS")
	for _, step := range steps {
		record := state.Steps[step.ID]
		status := string(branchingorchestrator.StatusPending)
		if record != nil {
			status = string(record.Status)
		}
		details := step.Description
		if step.Kind == branchingorchestrator.KindPublish {
			details = fmt.Sprintf("PR title: %q | branch: %s | %s", step.Title, step.SourceBranch, step.Description)
		}
		if record != nil {
			if record.PRURL != "" {
				details = fmt.Sprintf("%s | PR: %s", details, record.PRURL)
			} else if record.PRNumber != 0 {
				details = fmt.Sprintf("%s | PR: #%d", details, record.PRNumber)
			}
			if len(record.Receipts) > 0 {
				details = fmt.Sprintf("%s | receipts: %d", details, len(record.Receipts))
			}
			if record.Error != "" {
				details = fmt.Sprintf("%s | error: %s", details, record.Error)
			}
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", status, step.ID, step.Kind, string(step.Gate), details)
	}
	w.Flush()
	// Cross-phase dependencies are listed for visibility.
	var crossPhase []string
	for _, step := range steps {
		for _, dep := range step.DependsOn {
			if !strings.HasPrefix(dep, string(phase)+":") {
				crossPhase = append(crossPhase, fmt.Sprintf("%s depends on %s (previous phase)", step.ID, dep))
			}
		}
	}
	if len(crossPhase) > 0 {
		fmt.Println("\nCross-phase dependencies (must be Done before this phase is executed):")
		for _, line := range crossPhase {
			fmt.Printf("  - %s\n", line)
		}
	}
	fmt.Println("\nNext actions:")
	for _, action := range nextActions {
		fmt.Printf("  - %s\n", action)
	}
	fmt.Println("\nManual checklist:")
	for _, step := range manualChecklist {
		fmt.Printf("  - [ ] %s: %s\n", step.ID, step.Description)
	}
	// Once the main branching PR merged, the OKD SCOS side needs
	// verification before the OKD branching rehearsals.
	if record, ok := state.Steps["cut:main-pr"]; ok && record.Status == branchingorchestrator.StatusDone {
		fmt.Printf("\nAdvisory: %s\n", branchingorchestrator.ScosAdvisory(versions))
	}
}

// printState prints the durable state of a version.
func printState(state *branchingorchestrator.State) {
	fmt.Printf("Branching orchestrator state for release %s (schema %d, last updated %s)\n",
		state.Version, state.SchemaVersion, state.UpdatedAt.Format("2006-01-02 15:04:05 MST"))
	v := state.Versions
	fmt.Printf("Versions: previous=%s current=%s next=%s future=%s\n", v.Previous, v.Current, v.Next, v.Future)
	if state.ReleaseRepoSHA != "" {
		fmt.Printf("Release repo base SHA: %s\n", state.ReleaseRepoSHA)
	}
	fmt.Println()
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "STATUS\tSTEP\tPR\tERROR")
	ids := make([]string, 0, len(state.Steps))
	for id := range state.Steps {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		record := state.Steps[id]
		pr := ""
		if record.PRURL != "" {
			pr = record.PRURL
		} else if record.PRNumber != 0 {
			pr = fmt.Sprintf("#%d", record.PRNumber)
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", record.Status, id, pr, record.Error)
	}
	w.Flush()
}
