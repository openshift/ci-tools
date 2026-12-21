# branchingorchestrator

This package is the `branching-orchestrator` engine, which coordinates the
OCP release branching process across three phases (**pre**, **cut**,
**post**). It invokes the existing branching tools (config-brancher,
branchingconfigmanagers, ci-operator-config-mirror, prcreator and various
make targets) in dependency order, submits PRs to openshift/release and
stays resumable. It runs both locally and inside on-demand Prow jobs.

Parts I and II cover everything an operator needs to run a branching end
to end: the **operator runbook** and the **command reference**. A short
**implementation appendix** points reviewers and maintainers to the code
and historical replay evidence.

---

# Part I: operator runbook

## 1. Overview and mental model

The engine cuts one release, `--version V`, and drives everything that
historically was a hand-run sequence of PRs and Prow job triggers. From the
single `--version` input it derives the full version set with the helpers
from `pkg/api/ocplifecycle` (so X.9 -> X.10 rollovers and cross-major
transitions follow the established rules):

- `Previous` (P) = V-1 minor
- `Current` (C) = V (the release being cut)
- `Next` (N) = C+1 minor (the development release being opened)
- `Future` (F) = N+1 minor (the bootstrap release)

Example: `--version 5.2` means P=5.1, C=5.2, N=5.3, F=5.4: cut 5.2, open
development for 5.3, bootstrap 5.4.

The whole flow is **nine PRs** to openshift/release plus **two external
Prow job triggers** and **one manual checklist item**, ordered across the
three phases:

| # | Step ID | Phase | Kind | Produces |
|---|---|---|---|---|
| 1 | `pre:configs-pr` | pre | publish | PR "Pre branching 5.2 -> 5.3" |
| 2 | `cut:readiness` | cut | manual | checklist item (cut window, PR #62895 disposition) |
| 3 | `cut:main-pr` | cut | publish | PR "Branch OpenShift 5.2 and open development for 5.3" |
| 4 | `cut:image-mirrors-pr` | cut | publish | PR "Branching 5.2: move image mirror latest tags to 5.3" |
| 5 | `cut:merge-blockers` | cut | external | `periodic-openshift-release-merge-blockers` trigger |
| 6 | `post:jira-validation` | post | publish | PR "Configure Jira validation for OpenShift 5.4 branches" |
| 7 | `post:merge-blockers-config` | post | publish | PR "POST-BRANCHING step 2 - Maintain OpenShift 5.4 release merge blockers" |
| 8 | `post:merge-blockers-trigger` | post | external | `periodic-openshift-release-merge-blockers` trigger |
| 9 | `post:fast-forward-config` | post | publish | PR "Fast-forward future OpenShift 5.4 release branches" |
| 10 | `post:auto-config-brancher-config` | post | publish | PR "Maintain OpenShift 5.4 CI configuration automatically" |
| 11 | `post:bootstrap` | post | publish | PR "POST-BRANCHING step 6 - Bootstrap OpenShift 5.4 CI configuration and jobs" |
| 12 | `post:image-mappings` | post | publish | PR "Add versioned 5.4 Quay mirror mappings" |

**State is a cache; GitHub and the repository are the truth.** The engine
persists a JSON state file (per version, under `--state-dir`) recording
step statuses, PR numbers/URLs and receipts, and it writes a markdown
report per phase. But at every phase start it reconciles the publish steps
against GitHub (merged PRs, open PRs) and against the release repo itself
(changes already applied on main), so a lost or stale state file never
causes a duplicate PR and never loses completed work. Every phase run is
resumable: trigger it again and the engine figures out what already
happened.

## 2. Execution modes

**Dry run (the default).** Without `--confirm` no generator tool is
executed and nothing is published: the engine prints the plan (per step:
status, PR title, source branch, gate), reconciles against GitHub when
credentials are configured, validates and fetches the release repo
workspace, and writes the state and report files. Workspace git
operations (the fetch, workspace validation) and the state/report writes
DO happen in a dry run; only step execution and publication are skipped.

**`--confirm`.** Steps execute for real, always in a **disposable clone**
of the release repo (created under `--workspace-dir` or the OS temporary
directory), never in the operator's checkout. Publish steps generate
their changes in the clone, validate them against a per-step allowlist and
publish through prcreator. Publication is **fail-closed**: a prcreator
run whose output carries no parseable PR reference fails the step instead
of guessing, so a step never silently lands in an ambiguous state.

**`--offline`.** No Git fetch, GitHub API queries, publishing, or external
triggers. Local generators and validation still run; successfully
validated publish steps stay Ready with a "publish skipped: offline mode"
receipt. External steps with satisfied prerequisites are checklist items
even if explicitly authorized. The local tree can still confirm that
prerequisite changes are already applied. No real credentials are needed.
Note one wrinkle: with `--confirm` the publish pre-flight still requires
GitHub App authentication values to be non-empty (it cannot know offline
mode will skip prcreator until later), so pass dummy values, e.g.:

```
branching-orchestrator cut --version 5.2 ... --confirm --offline \
  --github-app-id=0 --github-app-private-key-path=/dev/null
```

The pre-flight only checks that the values are non-empty; offline they are
never used.

**External actions** (triggering Prow jobs) are never implied by
`--confirm`. In Prow they are **checklist-only**: the job launcher refuses
to pass external authorization into the branching jobs, so the operator
triggers them with the existing tooling and acknowledges completion (see
the cut-phase procedure below). Locally they run only online when their
step ID is listed in `--authorize-external`. After verifying the Prow job,
acknowledge it with `--mark-external-done=<stepID>=<url>`. The URL is
optional but recommended; `--external-note=<text>` records an extra note.

**Manual gates** are checklist items the engine never executes. The only
one today is `cut:readiness`, acknowledged with `--mark-done=cut:readiness`
(or `MARK_DONE=cut:readiness` through the launcher). Manual marks are
phase-bound: the launcher rejects a `MARK_DONE` entry that is not a manual
step of the phase being triggered. External acknowledgments, in contrast,
are validated against the union of all phases' external steps and can be
replayed across phases (e.g. `cut:merge-blockers` acknowledged during the
cut phase can be replayed when triggering post).

## 3. The Unknown status and escape hatches

**Unknown stops all PR publication for a confirmed online phase run.** If
any step in the phase plan or its unfinished prerequisite chain is
Unknown when execution begins, no PR is published, even for steps that
are Ready. Local generation and validation can still run. The state and
report are saved, Next Actions names the unresolved steps, and the run
exits 1.

Retry online with the same state directory after a transient lookup error
or after completing a prerequisite phase. Online phase runs, including
dry runs, recheck Unknown steps in scope from current evidence. An open
PR becomes WaitingMerge; a merged PR or changes already on main become
Done. Inconclusive discovery leaves a timestamped receipt explaining why.
An existing source ref without a matching PR blocks publication; resolve
the conflicting branch on openshift/release before retrying.
Use the source branch in the plan or report to investigate. If you
independently verify a merge, `--mark-merged=<stepID>` can mark an Unknown
or WaitingMerge publish step from any phase Done. Acknowledgments for saved
Unknown or WaitingMerge steps apply before GitHub discovery, so a recovered
lookup cannot override them. An acknowledged step is not published, and any
other Unknown step in scope still blocks publication. Replaying an already
Done step is harmless.

**Never force-publish past Unknown.** At publication time, the step must
have conclusive evidence from this invocation: no matching open or
historical PR, no saved PR reference, no changes already on main, and
evidence that publication was never attempted. Empty history alone does
not authorize retrying a legacy Ready record or an attempt whose
publisher failed to return a PR reference.

## 4. Day-of procedure, phase by phase

The examples use `--version 5.2` (cut 5.2, open 5.3, bootstrap 5.4) and
the `make branching` launcher from the openshift/release repo, which
creates an on-demand Prow job (`periodic-ocp-branching-<phase>`). All
three phase jobs pass `--github-graphql-endpoint=http://ghproxy/graphql`
for PR history and signed commits. See
section 7 for the local-binary equivalents and the full flag reference.
You can also run the binary directly against a local checkout; the phases
and acknowledgments are identical.

### Pre phase

1. **Build or obtain the tools** the pre phase needs and put them in one
   directory, e.g. `--tools-dir=/usr/local/bin` (or pass individual
   `--tool.<name>=/path` overrides). Resolution order per tool: explicit
   `--tool.<name>` override, then an executable of that name in
   `--tools-dir`, then the PATH. An explicit override must name an executable
   file. Relative override and tools directory paths are resolved from the
   directory where the orchestrator was invoked. The pre phase needs:
   `rpm-deps-mirroring-services`, `generated-release-gating-jobs`,
   `release-controller-config-manager`, `determinize-ci-operator`,
   `ci-operator-prowgen`, `sanitize-prow-jobs`, `python3`, `git` and
   `prcreator`. The cut phase additionally needs `config-brancher` and
   `ci-operator-config-mirror`; both image-mapping steps need
   `promoted-image-governor`. The post bootstrap also needs
   `rpm-deps-mirroring-services`. In a dry run missing tools only warn;
   with `--confirm` the pre-flight lists ALL missing tools at once and
   fails before anything runs.
2. **Trigger the phase** (dry run first is a good habit):

   ```
   make branching PHASE=pre VERSION=5.2            # dry run
   make branching PHASE=pre VERSION=5.2 CONFIRM=true
   ```

   Watch the job at
   `https://prow.ci.openshift.org/?job=periodic-ocp-branching-pre`.
3. **Expect one PR**: "Pre branching 5.2 -> 5.3" (title-derived source
   branch, listed in the plan output), which creates the 5.3 RPM repo
   files, release-gating ci-operator configs and jobs, and the
   release-controller `_releases` configs as a single PR. Review and
   **merge it as a human**; the engine never self-approves or auto-merges.
4. Dry runs cannot detect generator failures because they do not execute
   generators. Use `--confirm --offline` for a local generation rehearsal
   without publication. Failed steps are retried by default on a confirmed run.

### Cut phase

1. **Trigger and acknowledge readiness.** The first cut step is the
   manual checklist item `cut:readiness` (confirm the approved cut
   window, decide the PR #62895 disposition with Test Platform). The
   engine reports it and stops; complete the review, then retrigger with
   the acknowledgment:

   ```
   make branching PHASE=cut VERSION=5.2 CONFIRM=true MARK_DONE=cut:readiness
   ```
2. **`cut:main-pr` produces the main branching PR** ("Branch OpenShift
   5.2 and open development for 5.3", source branch
   `ocp-5.2-to-5.3-branching`). The cut PR is blocked until the pre PR is
   merged and readiness is acknowledged. **Merge the cut PR as a human.**
3. **Retrigger** the cut phase (same command as above; the
   acknowledgment can be repeated harmlessly, and GitHub reconciliation
   sees the merged PR anyway). `cut:image-mirrors-pr` then runs from
   post-merge main and produces "Branching 5.2: move image mirror latest
   tags to 5.3". **Merge it too.** (The scos-5.2 families keep their
   `latest` tag unless `INCLUDE_SCOS=true` is passed; see section 7.)
4. **Trigger the merge-blockers job SEPARATELY.** The
   `cut:merge-blockers` step is external and checklist-only in Prow; the
   engine reports it as gated and does not trigger anything. Trigger the
   job yourself from the release repo:

   ```
   make job JOB=periodic-openshift-release-merge-blockers
   ```

   Verify the Prow job succeeded, then acknowledge the step when
   triggering the next phase:

   ```
   make branching PHASE=post VERSION=5.2 CONFIRM=true \
     MARK_EXTERNAL_DONE=cut:merge-blockers=https://prow.ci.openshift.org/view/...
   ```
5. **Handle the SCOS advisory.** Once `cut:main-pr` merged, the report
   and console output carry the advisory: verify `origin/scos-5.3` on
   app.ci before the OKD branching rehearsals; if absent or incomplete,
   follow the approved ImageStream bootstrap procedure, and check the tag
   coverage against `scos-5.2` including `base-stream10`. The only
   written bootstrap procedure lives in the Centralized Branching V3
   document, which is not committed to any repository; the OKD team owns
   the eventual automation. This is advisory: the OKD SCOS branches do
   not come out of this orchestrator.

### Post phase

The post phase is a chain of six PRs plus one external trigger, in
dependency order. After each human merge, **retrigger** the post phase
(the engine reconciles the merged PR from GitHub and runs the next step
from post-merge main):

1. `post:jira-validation`: "Configure Jira validation for OpenShift 5.4
   branches". **Merge.** Retrigger.
2. `post:merge-blockers-config`: "POST-BRANCHING step 2 - Maintain
   OpenShift 5.4 release merge blockers". **Merge.**
3. `post:merge-blockers-trigger`: external, checklist-only in Prow.
   Trigger it separately with
   `make job JOB=periodic-openshift-release-merge-blockers`, verify it,
   and retrigger with
   `MARK_EXTERNAL_DONE=post:merge-blockers-trigger=<prow url>`.
4. `post:fast-forward-config`: "Fast-forward future OpenShift 5.4 release
   branches" (repo-brancher-controller targets only). **Merge.**
   Retrigger.
5. `post:auto-config-brancher-config`: "Maintain OpenShift 5.4 CI
   configuration automatically". **Merge.** Retrigger.
6. `post:bootstrap`: "POST-BRANCHING step 6 - Bootstrap OpenShift 5.4 CI
   configuration and jobs". **Merge.** Retrigger.
7. `post:image-mappings`: "Add versioned 5.4 Quay mirror mappings".
   **Merge.** Done.

### What "retrigger" means in Prow mode

Every Prow run starts with empty state. Each trigger must carry the manual
and external acknowledgments it still needs (`MARK_DONE` and
`MARK_EXTERNAL_DONE` become `--mark-done` and `--mark-external-done`). The
engine reconstructs publish prerequisites across phases using GitHub and
the committed tree. It can then record a verified external job from its
launcher argument even if it never triggered that job and has no local
record. If prerequisites are not Done, it leaves the external step
unacknowledged and asks you to replay the flag after unblocking it. Keep
passing the `cut:merge-blockers` acknowledgment on post retriggers and
include `post:merge-blockers-trigger` once verified. GitHub PR evidence
does not substitute for an external job acknowledgment.

## 5. Safety invariants

These hold by construction; if one ever appears violated, stop and
investigate rather than working around it.

- **The operator checkout is never mutated.** With `--confirm` every
  generate command and every publication runs in a disposable clone
  (`PrepareExecutionWorkspace`), discarded afterwards. A dry run keeps
  the read-only operator checkout because it executes nothing. The
  post-merge refresh (`git reset --hard origin/main` + `git clean -fd`)
  applies to the disposable workspace only and refuses to run on the
  operator's checkout.
- **Changed-path allowlists gate every publish.** After generating, every
  changed path (from `git status --porcelain`) must match the step's
  allowlist, and no file may be deleted unless its path mentions the
  target version. Any offender fails the step before anything is
  committed or published.
- **Tide files are never touched.** `prow-config`, Tide-related work and
  `determinize-prow-config` are deliberately excluded from every phase.
- **No self-approval, human review only.** The prcreator command carries
  no self-approval flag; every PR is human-reviewed by engine policy,
  and PRs are assigned (default `openshift/test-platform`) for review.
- **Publication is fail-closed.** A publish whose receipts carry no
  parseable PR reference fails the step, never Done or WaitingMerge.
- **Unknown is rechecked online.** A confirmed online run publishes no
  PRs if any Unknown in its plan or unfinished prerequisites remains at
  execution start. A step's saved Ready status does not authorize
  publication without conclusive discovery in the current invocation.
- **Retries happen only at the next confirmed invocation.** A failed
  step stays Failed and exits non-zero in the invocation that failed.
  The next confirmed invocation retries a pre-publication failure once
  its dependencies are Done (keeping its receipts); `--no-retry`
  suppresses retry. For an ambiguous publication, reconcile the PR
  instead of retrying it blindly.
- **Never run the legacy `periodic-openshift-release-fast-forward` job
  manually.** Its ignore list is narrower than the
  repo-brancher-controller's, so it would fast-forward repos the
  controller deliberately excludes. The repo-brancher-controller
  (deployed from `clusters/core-ci`, managed by Argo GitOps with a
  roughly five-minute config reload) performs all forwarding
  continuously; the legacy periodic is obsolete and slated for separate
  decommissioning.

## 6. Known limitations and deferred automation

- **Generator output can differ from hand-tuned historical PRs.** The
  historical-parity replay found drift in release-controller `mirror`,
  `verify`, and `publish` fields and in prowgen job `cluster` placement.
  Review the real-cut offline rehearsal diff before publication. The
  engine's validators catch out-of-scope deletions and fail closed, but
  they cannot replace human review of in-scope changes.
- **External Prow triggers are manual.** In Prow the external steps are
  checklist-only (the launcher strips external authorization); the
  operator triggers the Prow jobs separately and acknowledges them.
- **No persistent shared state.** The state file is pod-local; Prow runs
  do not share it. Resumption relies on GitHub reconciliation plus
  acknowledgment replay through the launcher args.
- **No distributed locking.** The state lock is a local lock file; the
  flow assumes a single operator executing phases serially.
- **Competing bot PRs.** `periodic-prow-auto-config-brancher` runs every
  four hours on weekdays and may have open PRs touching the same files.
  If its PRs conflict with an engine step's changes, the engine blocks on
  the ambiguity (fail-closed). Stop, review the conflicting PR, resolve
  it manually, then retrigger.
- **SCOS imagestream seeding is not automated anywhere**, in this engine
  or elsewhere; the report advisory is the whole story until the OKD
  team automates it.
- **PR #62895** (an old branching follow-up) has its disposition decided
  at the `cut:readiness` review together with Test Platform; it is a
  checklist item, not an engine step.
- **Version-transition overrides for a future 6.0** (cross-major
  rollovers beyond what `pkg/api/ocplifecycle` derives today) must be
  added to `pkg/api` before a 6.0 cut; the engine derives versions from
  those helpers and has no overrides of its own.

---

# Part II: reference

## 7. Command and flag reference

Binary: `cmd/branching-orchestrator`. Container image:
`images/branching-orchestrator`. Commands:

```
branching-orchestrator <pre|cut|post|status> --version 5.2 --release-repo ... --state-dir ... [flags]
```

`pre`, `cut` and `post` plan and execute a phase; `status` prints the
durable state for a version (needs `--state-dir` and `--version`, not a
release repo). Phase runs save state and the report before exiting
non-zero for Failed steps, including failures retained from a previous
invocation. Confirmed online runs also exit non-zero if the current phase
or its unfinished prerequisite chain has any Unknown at execution start.
Confirmed offline runs exit non-zero for Unknown only when it blocks a
publish step of the requested phase (directly or through an unfinished
prerequisite); unrelated Unknown records do not affect their exit code.
Offline never publishes. Dry runs report Unknown without making it an
exit error.

### Binary flags (from `cmd/branching-orchestrator/main.go`)

| Flag | Default | Meaning |
|---|---|---|
| `--version` | (required) | The release to cut, e.g. `5.2` (cut 5.2, open development for 5.3, bootstrap 5.4). |
| `--release-repo` | (required for phases) | Path to a local clone of openshift/release. |
| `--state-dir` | (required) | Directory holding the durable orchestrator state and reports. |
| `--confirm` | `false` | Execute for real, in a disposable clone. Without it the run is a dry run. |
| `--offline` | `false` | No fetch, GitHub API queries, publishing, or external triggers; local tools and validation still run. |
| `--no-retry` | `false` | Keep failed steps Failed instead of retrying them on the next run. |
| `--allow-detached` | `false` | Allow a release repo whose HEAD is not main (e.g. replaying a historical branching). |
| `--authorize-external` | (empty) | Comma-separated external step IDs to authorize in this invocation, e.g. `cut:merge-blockers`. Never implied by `--confirm`. |
| `--command-timeout` | `0` (30m) | Timeout per executed command; zero means the default of 30m. |
| `--assign` | `openshift/test-platform` | Comma-separated assignees for created PRs; empty means no assignee. |
| `--github-app-id` | (empty) | GitHub App ID for publishing and merge reconciliation. Required with `--confirm` when a publish step runs (dummy values suffice with `--offline`). |
| `--github-app-private-key-path` | (empty) | Path to the GitHub App private key. Same requirement as `--github-app-id`. |
| `--github-endpoint` | (empty, repeatable) | GitHub API endpoint, e.g. `https://api.github.com`. |
| `--github-graphql-endpoint` | `https://api.github.com/graphql` | GraphQL endpoint used for branch-filtered PR history and signed commits. |
| `--tools-dir` | (empty) | Directory containing the branching tools; resolved after `--tool.<name>` overrides and before the PATH. |
| `--workspace-dir` | (empty) | Directory the disposable execution workspace is created under with `--confirm`, instead of the OS temporary directory. |
| `--include-scos` | `false` | OKD-timing override: include the `scos-<current>` image families in the latest-tag move of `cut:image-mirrors-pr`. Without it their `latest` stays (the separate OKD SCOS branching moves it later). |
| `--external-trigger.<stepID>` | (empty) | Command that triggers the Prow job of `<stepID>`, overriding the default `hack/job.sh <job>` run in the release repo; split on spaces. One flag per external step: `cut:merge-blockers`, `post:merge-blockers-trigger`. |
| `--mark-merged` | (empty, repeatable) | Confirm the PR merged for a WaitingMerge or Unknown publish step in any phase. Use `STEP=MERGE_SHA` to verify that commit is in the base of dependent steps. |
| `--mark-external-done` | (empty, repeatable) | Verify an external step from any phase once its prerequisites are Done, even with no state record. Append `=<url>` to record a verification URL. |
| `--mark-done` | (empty, repeatable) | Step ID of a manual checklist step completed by the operator, e.g. `cut:readiness`. |
| `--external-note` | (empty) | Note recorded in the receipt of `--mark-external-done`. |
| `--tool.<name>` | (empty) | Path to the `<name>` executable, overriding `--tools-dir` and the PATH. One flag per known tool: `ci-operator-config-mirror`, `ci-operator-prowgen`, `config-brancher`, `determinize-ci-operator`, `generated-release-gating-jobs`, `git`, `prcreator`, `promoted-image-governor`, `python3`, `release-controller-config-manager`, `rpm-deps-mirroring-services`, `sanitize-prow-jobs`. |

### The `make branching` launcher (openshift/release)

The `branching` target of the openshift/release Makefile, backed by
`hack/trigger-branching.sh`, creates an on-demand ProwJob for
`periodic-ocp-branching-<phase>` (these jobs carry a never-matching cron
and are only ever started this way). The launcher validates the
acknowledgments before rendering, patches the job's args, and refuses to
pass any external authorization into the job.

```
make branching PHASE=<pre|cut|post> VERSION=X.Y [CONFIRM=true]
  [MARK_DONE=step1,step2] [MARK_EXTERNAL_DONE=step=url,...]
  [INCLUDE_SCOS=true] [CLUSTER=core-ci]
  [STATE=triggered] [RENDER_ONLY=true]
```

| Variable | Default | Meaning |
|---|---|---|
| `PHASE` | (required) | `pre`, `cut` or `post`. |
| `VERSION` | (required) | `X.Y`, e.g. `5.2`. |
| `CONFIRM` | `false` | Adds `--confirm`. Without it the created job is a dry run. |
| `MARK_DONE` | (empty) | Manual marks, comma-separated, e.g. `cut:readiness`. Phase-bound: only the manual steps of the triggered phase are accepted. |
| `MARK_EXTERNAL_DONE` | (empty) | External acknowledgments, comma-separated `step=url` entries, e.g. `cut:merge-blockers=https://...`. Validated against the union of all phases' external steps, so earlier-phase acknowledgments replay on later phases. |
| `INCLUDE_SCOS` | `false` | Adds `--include-scos`. |
| `CLUSTER` | `core-ci` (only passed when explicitly set) | Prow cluster the ProwJob is created on. |
| `STATE` | `triggered` | Initial ProwJob state. |
| `RENDER_ONLY` | `false` | Print the patched ProwJob YAML without applying it (no `oc` needed), for tests and rehearsals. |

The launcher needs `yq` (and `oc` unless `RENDER_ONLY=true`), plus a
container engine for `mkpj`. Watch the created job at
`https://prow.ci.openshift.org/?job=periodic-ocp-branching-<phase>`.

### Local binary examples

```
# dry run of the pre phase
branching-orchestrator pre --version 5.2 \
  --release-repo $PWD/../release --state-dir ./branching-state --tools-dir /usr/local/bin

# confirmed cut phase with the readiness acknowledged
branching-orchestrator cut --version 5.2 \
  --release-repo $PWD/../release --state-dir ./branching-state --tools-dir /usr/local/bin \
  --confirm --mark-done=cut:readiness \
  --github-app-id=$APP_ID --github-app-private-key-path=$APP_KEY

# offline rehearsal of the cut phase (dummy auth to pass the pre-flight)
branching-orchestrator cut --version 5.2 \
  --release-repo $PWD/../release --state-dir ./branching-state --tools-dir /usr/local/bin \
  --confirm --offline --github-app-id=0 --github-app-private-key-path=/dev/null

# inspect the state
branching-orchestrator status --version 5.2 --state-dir ./branching-state
```

---

# Part III: implementation appendix

## Engine, tools, and PRs

The CLI loads a dependency-ordered phase plan, reconciles it, and runs the
ready steps. Stable step IDs identify state records. Each publish step
runs its editors and generators, validates changed paths and any required
inventory, then hands the validated diff to `prcreator`. The pre phase
has eight generator commands followed, when there is a validated diff
to publish, by a separate publication command.

Confirmed execution uses a disposable clone at the selected base SHA.
Tools never run against the operator's checkout. Before a step that needs
changes from a merged prerequisite PR, the engine refreshes the clone
and checks that the prerequisite merge commit is in its history whenever
a merge SHA is recorded for that prerequisite; a bare step ID in
--mark-merged carries no SHA, so no ancestry check runs for it. Closing
the workspace removes the clone.

The plan pins the PR title and the source branch. The orchestrator uses
`prcreator --create-only` with signed commits, so it refuses to reuse an
existing PR or source ref; generic `prcreator` can instead upsert an
existing matching PR. The orchestrator discovers existing PRs during
reconciliation, not by updating them at publication time. With a nonempty
validated diff, publication must return a parseable PR reference before the
step can wait for a human merge. An empty diff still has to pass validation.

## Durable state invariants

- Per-version JSON is a cache. GitHub is the source of truth for open and
  merged PRs; the release tree can also supply evidence of applied changes.
  An uncertain lookup fails closed, and dependency reconciliation alone
  cannot turn `Unknown` into `Ready`.
- State writes atomically replace the file via a temporary file in the
  same directory. Invalid state is not silently reset. Exclusive lock-file
  creation serializes runs for one version in the same state directory;
  it is not a distributed lock.
- Step records persist status, PR and merge references, timestamps, errors,
  and receipts. The runner records the execution SHA when available and
  retains the last 64 KiB of combined output per command; the state keeps
  the latest 20 receipts per step. Consecutive identical Unknown
  observations share one receipt and increment an observation count.
- A published step waits for a merge; an external trigger waits for
  verification. Acknowledgments carry evidence for manual gates and do
  not authorize an external action or turn a dry run into a confirmed run.

## Editor safety and fixtures

Hand-maintained YAML is edited as text rather than reserialized. Matchers
are bounded to the intended job or child stanza and must match the exact
expected count. The editor stages changes in memory, validates the result,
and writes atomically; idempotent matches support retries. For the embedded
repo-brancher-controller YAML scalar, the editor maps decoded offsets back
to the raw text and verifies the decoded result after splicing, preserving
unrelated bytes and wrapping.

Editor tests compare byte-preserving historical excerpts, retaining the
surrounding stanzas and formatting relevant to each edit. `testdata/` holds
the base fixtures; variants in `fixtures_test.go` are reconstructed with
literal splices that check the expected starting bytes. SHA-256 and
line-count pins verify the full reconstructed bytes before the result is
used as input or as a golden. `TestFixtureSnapshots` independently checks
every reconstruction.

## Replaying historical branching

Use the OCP 5.1 historical replay methodology from the branching review
artifacts (outside this repository): `historical-manifest.md` identifies
the comparison PRs and `loc-baseline/baseline-replay-loc.md` inventories
the replay evidence. `replay-final/engine.sh` and `post.sh` record the
offline engine invocations and synthetic post-phase gate acknowledgments;
`direct.py` and `compare.py` record direct tool and comparison methods.

Recreate the historical release checkouts at the replay base commits
with fresh state and workspace directories. Build the engine and tools
with `-buildvcs=false` and retain debug information for the engine. Run
offline, without live publication or Prow triggers. Capture the execution
clone's HEAD, status, diff, and changed files before cleanup. Compare
with the corresponding historical PRs, distinguishing formatting-only
changes, semantic drift, missing files, and extra output. Keep direct tool
and engine captures separate so a partial run is not mistaken for parity.

**Revalidate the debugger breakpoint before rerunning.** `engine.sh`
generates `capture-*.gdb` with `break workspace.go:241` from an older
revision. The cleanup call in `Workspace.Close` moved from line 241 to
line 237. Verify the pre-cleanup stop against the rebuilt binary's debug
line table and a trial capture that sees the live clone; do not trust
the old line number or a successful process exit on its own.

## Where to look in the code

| Concern | Files |
|---|---|
| CLI, flags, and phase lifecycle | [`cmd/branching-orchestrator/main.go`](../../cmd/branching-orchestrator/main.go) |
| Versions, step identity, dependencies | [`versions.go`](versions.go), [`plan.go`](plan.go) |
| Tool registration, phase commands, external gates | [`steps.go`](steps.go), [`pre.go`](pre.go), [`cut.go`](cut.go), [`post.go`](post.go), [`external.go`](external.go) |
| Workspaces, execution, and generator environment | [`workspace.go`](workspace.go), [`runner.go`](runner.go), [`prowgen.go`](prowgen.go) |
| Editors, path validation, and publication | [`edit.go`](edit.go), [`paths.go`](paths.go), [`publish.go`](publish.go), [`pkg/github/prcreation`](../github/prcreation) |
| Persistence, reconciliation, and reports | [`state.go`](state.go), [`reconcile.go`](reconcile.go), [`githubreconcile.go`](githubreconcile.go), [`report.go`](report.go) |
