package branchingorchestrator

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/sirupsen/logrus"

	"k8s.io/apimachinery/pkg/util/sets"
)

// defaultCommandTimeout bounds a single command execution.
const defaultCommandTimeout = 30 * time.Minute

// maxOutputBytes is the amount of captured command output kept per command.
const maxOutputBytes = 64 * 1024

// Command is one external command a step executes.
type Command struct {
	// Path is the executable to run.
	Path string
	// Args are the arguments of the executable.
	Args []string
	// Dir is the working directory of the command; empty means the current
	// directory of the orchestrator process.
	Dir string
	// Env holds additional environment variables set on top of the
	// inherited environment of the orchestrator process.
	Env []string
	// TolerateExistingPattern is a regexp that marks a failed command as
	// successful when the streamed output identifies only existing-file
	// collisions, e.g. a bumper rerun reporting that a file already exists.
	TolerateExistingPattern string
}

// TolerateExisting returns a copy of the command that can tolerate exit 1
// when its streamed errors all match pattern.
func (c Command) TolerateExisting(pattern string) Command {
	c.TolerateExistingPattern = pattern
	return c
}

// StepRunner returns the commands a step executes. Step implementations
// plug in here; the runner owns command and edit execution.
type StepRunner interface {
	// Run returns the commands to execute for the step.
	Run(step Step) ([]Command, error)
}

// Runner executes step commands sequentially. Without Confirm it is a dry
// run: commands are logged but never executed.
type Runner struct {
	// Confirm executes the commands; without it they are only printed.
	Confirm bool
	// Timeout bounds each command; zero means defaultCommandTimeout.
	Timeout time.Duration
	// Log receives the streamed command output; defaults to the standard
	// logrus logger.
	Log *logrus.Entry
	// Workspace is the release repo checkout the steps operate on; when
	// set, a step whose dependency PR merged in the meantime starts from
	// a workspace refreshed to post-merge main. Nil disables refreshing,
	// e.g. in unit tests without a git fixture.
	Workspace *Workspace
	// Offline skips prcreator and external triggers. Local generator tools
	// and validation still run.
	Offline bool
	// Publishable is the phase run's in-memory allowlist from PR discovery.
	// An empty set forbids publication. Nil is for standalone step execution
	// where the caller, rather than phase reconciliation, owns PR discovery.
	Publishable sets.Set[string]
}

// timeout returns the configured per-command timeout.
func (r *Runner) timeout() time.Duration {
	timeout := defaultCommandTimeout
	if r.Timeout > 0 {
		timeout = r.Timeout
	}
	return timeout
}

// log returns the log entry command output is streamed into.
func (r *Runner) log() *logrus.Entry {
	log := r.Log
	if log == nil {
		log = logrus.NewEntry(logrus.StandardLogger())
	}
	return log
}

// RunCommands runs the commands of one step sequentially and returns one
// receipt per command for the durable state. In dry-run mode nothing is
// executed and the receipts record what would have run. Execution stops at
// the first failing command unless its streamed errors qualify for collision
// tolerance; the returned error carries the captured output.
func (r *Runner) RunCommands(step Step, commands []Command) ([]string, error) {
	log := r.log().WithField("step", step.ID)
	receipts := make([]string, 0, len(commands))
	for _, command := range commands {
		if !r.Confirm {
			log.Infof("dry run: %s", commandString(command))
			receipts = append(receipts, fmt.Sprintf("dry-run: %s", commandString(command)))
			continue
		}
		output, err := r.execute(command, log)
		var exit *exec.ExitError
		tolerated := errors.As(err, &exit) && exit.ExitCode() == 1 && output.collisions.tolerates(output.truncated)
		receipts = append(receipts, receipt(command, output, err, tolerated))
		if err == nil {
			continue
		}
		if tolerated {
			log.WithError(err).Infof("command %s failed as expected for already existing work, continuing", commandString(command))
			continue
		}
		return receipts, fmt.Errorf("command %s failed: %w; captured output:\n%s", commandString(command), err, output.diagnostics())
	}
	return receipts, nil
}

// execute runs one command to completion, streaming its combined output
// into the log, assessing collisions independently of the bounded capture
// tail. A command exceeding the timeout is killed and reported as timed out.
func (r *Runner) execute(command Command, log *logrus.Entry) (commandOutput, error) {
	timeout := r.timeout()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, command.Path, command.Args...)
	cmd.Dir = command.Dir
	cmd.Env = workspaceEnvironment(command.Env)
	capture := &tailBuffer{limit: maxOutputBytes}
	lines := &lineLogger{log: log.WithField("command", commandString(command))}
	if command.TolerateExistingPattern != "" {
		pattern, err := regexp.Compile(command.TolerateExistingPattern)
		if err != nil {
			return commandOutput{}, fmt.Errorf("invalid existing-file tolerance pattern: %w", err)
		}
		lines.collisions.pattern = pattern
	}
	cmd.Stdout = io.MultiWriter(lines, capture)
	cmd.Stderr = cmd.Stdout
	cmd.WaitDelay = 5 * time.Second
	err := cmd.Start()
	if err == nil {
		err = cmd.Wait()
		lines.flush()
	}
	if ctx.Err() == context.DeadlineExceeded {
		err = fmt.Errorf("command timed out after %s: %w", timeout, ctx.Err())
	}
	return commandOutput{tail: string(capture.buf), truncated: capture.truncated, collisions: lines.collisions}, err
}

// commandOutput holds the bounded diagnostics and the assessment of the full stream.
type commandOutput struct {
	tail       string
	truncated  bool
	collisions collisionAssessment
}

// diagnostics reports whether the captured output omits any earlier bytes.
func (o commandOutput) diagnostics() string {
	if o.truncated {
		return fmt.Sprintf("[output truncated; retained last %d bytes]\n%s", maxOutputBytes, o.tail)
	}
	return o.tail
}

// collisionAssessment classifies each complete line before capture can drop it.
type collisionAssessment struct {
	pattern       *regexp.Regexp
	matchingLines int
	unexpected    bool
	informational bool
}

// logrusRecordPrefix extracts the log level from the text formatter's fields,
// not from arbitrary text in the log message.
var logrusRecordPrefix = regexp.MustCompile(`^time=(?:"[^"]*"|\S+) level=(\w+) `)

// observe classifies plain errors and the bumper's structured logrus output.
func (a *collisionAssessment) observe(line string) {
	if a.pattern == nil {
		return
	}
	line = strings.TrimSpace(line)
	if line == "" {
		return
	}
	if fields := logrusRecordPrefix.FindStringSubmatch(line); fields != nil {
		switch fields[1] {
		case "info", "debug", "trace":
			a.informational = true
			return
		case "warning":
			message, err := strconv.Unquote(strings.TrimPrefix(line[len(fields[0]):], "msg="))
			collision, ok := strings.CutSuffix(message, ", skipping")
			if err != nil || !ok || !a.pattern.MatchString(collision) {
				a.unexpected = true
			}
			return // The warning alone is not evidence for tolerating a failure.
		case "fatal":
			_, field, _ := strings.Cut(line[len(fields[0]):], " error=")
			failure, err := strconv.Unquote(field)
			if err != nil {
				a.unexpected = true
				return
			}
			line = failure
		default:
			a.unexpected = true
			return
		}
	} else if strings.HasPrefix(line, "time=") {
		a.unexpected = true
		return
	}
	line = strings.TrimPrefix(line, "bumper: ")
	if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
		line = line[1 : len(line)-1]
	}
	for failure := range strings.SplitSeq(line, ", ") {
		for entry := range strings.SplitSeq(failure, "\n") {
			if !a.pattern.MatchString(entry) {
				a.unexpected = true
				return
			}
		}
	}
	a.matchingLines++
}

// tolerates allows only collision failures. When the receipt is truncated,
// additionally require that every nonblank line was accounted for as a collision.
func (a collisionAssessment) tolerates(truncated bool) bool {
	return a.matchingLines > 0 && !a.unexpected && !(truncated && a.informational)
}

// receipt renders the durable record of one command execution: the command
// line, its failure (if any) and the captured output.
func receipt(command Command, output commandOutput, err error, tolerated bool) string {
	var builder strings.Builder
	fmt.Fprintf(&builder, "ran: %s", commandString(command))
	if err != nil {
		fmt.Fprintf(&builder, " (failed: %v)", err)
	}
	if tolerated {
		fmt.Fprintf(&builder, " (tolerated: %d collision error line(s))", output.collisions.matchingLines)
	}
	if trimmed := strings.TrimSpace(output.diagnostics()); trimmed != "" {
		fmt.Fprintf(&builder, "\n%s", trimmed)
	}
	return builder.String()
}

// commandString renders a command as a single line for logs and receipts.
func commandString(command Command) string {
	return strings.Join(append([]string{command.Path}, command.Args...), " ")
}

// ExecuteReady runs the ready steps through their registered step runners,
// updating the state records. Steps without a registered runner are logged
// as not implemented and stay Pending. A publish step with a
// PublishStepRunner validates its generated changes and runs prcreator
// after its generate commands succeed, recording the PR reference and
// ending up WaitingMerge because its PR must be merged by a human; an
// external step ends up WaitingExternalVerification, awaiting the
// operator's verification of the Prow job it triggered. With Confirm set
// and a Workspace configured, the execution HEAD is resolved first and
// recorded in the receipts, so the durable state shows which release repo
// commit the step actually executed against; a step whose dependency PRs
// merged (Done with a PR reference) additionally refreshes the workspace
// to post-merge main first. A publish step whose workspace carries no
// changes is an idempotent no-op and ends up Done; a prcreator success
// without a parseable PR reference fails the step (fail-closed
// publication, see publishStep). With Offline set, the prcreator
// invocation of a publish step is skipped: the step stays Ready with a
// receipt saying so. The same applies when the phase's publication
// allowlist does not contain the step. In dry-run mode nothing is executed
// and no status is changed. It returns the IDs of steps that ran and failed.
func ExecuteReady(state *State, ready []Step, runner *Runner, implementations map[string]StepRunner) []string {
	var failed []string
	for _, step := range ready {
		record := state.Steps[step.ID]
		if record == nil {
			record = newStepRecord(step)
			state.Steps[step.ID] = record
		}
		if runner.Offline && step.Kind == KindExternal {
			record.Status = StatusWaitingExternal
			continue
		}
		implementation, ok := implementations[step.ID]
		if !ok {
			runner.log().WithField("step", step.ID).Info("step is not implemented yet, staying Pending")
			record.Status = StatusPending
			continue
		}
		var executionSHA string
		if runner.Confirm && runner.Workspace != nil {
			var err error
			executionSHA, err = prepareStepWorkspace(state, step, runner.Workspace)
			if err != nil {
				record.Status = StatusFailed
				record.Error = err.Error()
				record.Receipts = append(record.Receipts, record.Error)
				failed = append(failed, step.ID)
				continue
			}
		}
		var preparation stepPreparation
		if prepared, ok := implementation.(preparedStep); ok {
			preparation = prepared.preparation()
		}
		if runner.Confirm {
			if err := preparation.check(); err != nil {
				record.Status = StatusFailed
				record.Error = err.Error()
				failed = append(failed, step.ID)
				continue
			}
		}
		commands, err := implementation.Run(step)
		if err != nil {
			record.Status = StatusFailed
			record.Error = err.Error()
			failed = append(failed, step.ID)
			continue
		}
		publish, isPublish := implementation.(PublishStepRunner)
		isPublish = isPublish && step.Kind == KindPublish
		if !runner.Confirm {
			for _, edit := range preparation.edits {
				runner.log().WithField("step", step.ID).Infof("dry run: would surgically edit %s", edit.path)
			}
			if _, err := runner.RunCommands(step, commands); err != nil {
				runner.log().WithField("step", step.ID).WithError(err).Warn("failed to plan the dry-run commands")
			}
			if isPublish {
				changes, err := publish.PendingChanges()
				if err != nil {
					runner.log().WithField("step", step.ID).WithError(err).Warn("failed to inspect pending changes")
					continue
				}
				publishCommands, err := publish.PublishCommands(step, changes)
				if err != nil {
					runner.log().WithField("step", step.ID).WithError(err).Warn("failed to build the publish command")
				} else if _, err := runner.RunCommands(step, publishCommands); err != nil {
					runner.log().WithField("step", step.ID).WithError(err).Warn("failed to plan the dry-run publish command")
				}
			}
			continue
		}
		now := time.Now().UTC()
		record.Status = StatusRunning
		record.StartedAt = &now
		record.Error = ""
		if executionSHA != "" {
			record.Receipts = append(record.Receipts, fmt.Sprintf("executed against release repo commit %s", executionSHA))
		}
		firstEditReceipt := len(record.Receipts)
		for _, edit := range preparation.edits {
			if err = edit.applyFile(preparation.repo, record); err != nil {
				break
			}
		}
		if err != nil {
			record.Status = StatusFailed
			record.Error = err.Error()
			if applied := record.Receipts[firstEditReceipt:]; len(applied) != 0 {
				record.Error += "; applied edits remain uncommitted in the disposable workspace:\n" + strings.Join(applied, "\n")
			} else {
				record.Error += "; no edits were applied"
			}
			ended := time.Now().UTC()
			record.EndedAt = &ended
			failed = append(failed, step.ID)
			continue
		}
		receipts, runErr := runner.RunCommands(step, commands)
		record.Receipts = append(record.Receipts, receipts...)
		switch {
		case runErr != nil:
			record.Status = StatusFailed
			record.Error = runErr.Error()
			failed = append(failed, step.ID)
		case isPublish:
			status, err := publishStep(record, step, publish, runner)
			record.Status = status
			if err != nil {
				record.Error = err.Error()
				failed = append(failed, step.ID)
			}
		case step.Kind == KindExternal:
			record.Status = StatusWaitingExternalVerification
			record.Receipts = append(record.Receipts, fmt.Sprintf("triggered at %s; verify the Prow job, then re-run with --mark-external-done=%s[=<url>]", now.Format(time.RFC3339), step.ID))
		default:
			record.Status = StatusDone
			if step.Kind == KindPublish {
				// A publish step without a PublishStepRunner
				// implementation still ends up waiting for its merge.
				record.Status = StatusWaitingMerge
			}
		}
		ended := time.Now().UTC()
		record.EndedAt = &ended
	}
	return failed
}

// publishStep validates the changes a publish step generated, runs its
// prcreator command and records the published PR reference in the step
// record. It returns Ready when publication is disabled, or Done when
// there are no changes. A successful publication returns WaitingMerge.
// A prcreator run that succeeded without a parseable PR reference
// is an error instead of a no-op (fail-closed publication): with a
// non-empty validated diff the PR state is unknown, and reporting Done or
// WaitingMerge risks either losing the work or creating a duplicate PR,
// so the step fails and needs human attention.
func publishStep(record *StepRecord, step Step, publish PublishStepRunner, runner *Runner) (StepStatus, error) {
	changes, err := publish.PendingChanges()
	if err != nil {
		return StatusFailed, err
	}
	if err := publish.ValidateChanges(step, changes); err != nil {
		return StatusFailed, fmt.Errorf("the generated changes are invalid, nothing was published: %w", err)
	}
	if runner.Offline {
		record.Receipts = append(record.Receipts, "publish skipped: offline mode")
		return StatusReady, nil
	}
	if runner.Publishable != nil && !runner.Publishable.Has(step.ID) {
		record.Receipts = append(record.Receipts, "publish skipped: this invocation did not authorize publication after PR reconciliation")
		return StatusReady, nil
	}
	if len(changes) == 0 {
		record.Receipts = append(record.Receipts, "no changes to publish (idempotent rerun)")
		return StatusDone, nil
	}
	commands, err := publish.PublishCommands(step, changes)
	if err != nil {
		return StatusFailed, err
	}
	record.NeverPublished = false
	receipts, runErr := runner.RunCommands(step, commands)
	record.Receipts = append(record.Receipts, receipts...)
	if runErr != nil {
		return StatusFailed, runErr
	}
	number, url, found := ParsePRReference(receipts)
	record.PRNumber = number
	record.PRURL = url
	if !found {
		return StatusFailed, fmt.Errorf("prcreator reported no PR reference for source branch %s with PR title %q although %d file(s) changed; the PR state is unknown, failing the step instead of assuming a no-op", step.SourceBranch, step.Title, len(changes))
	}
	return StatusWaitingMerge, nil
}

// lineLogger logs every complete line written to it.
type lineLogger struct {
	log        *logrus.Entry
	line       []byte
	collisions collisionAssessment
}

// Write splits the written bytes into lines and logs each of them.
func (l *lineLogger) Write(p []byte) (int, error) {
	remaining := p
	for len(remaining) != 0 {
		index := bytes.IndexByte(remaining, '\n')
		if index < 0 {
			l.line = append(l.line, remaining...)
			break
		}
		l.emit(string(append(l.line, remaining[:index]...)))
		l.line = l.line[:0]
		remaining = remaining[index+1:]
	}
	return len(p), nil
}

// flush logs a trailing line fragment that was not newline-terminated.
func (l *lineLogger) flush() {
	if len(l.line) == 0 {
		return
	}
	l.emit(string(l.line))
	l.line = nil
}

// emit assesses and logs one complete line.
func (l *lineLogger) emit(line string) {
	l.collisions.observe(line)
	l.log.Info(line)
}

// tailBuffer keeps the tail of everything written to it, at most limit
// bytes, so a chatty command cannot grow the receipts unboundedly.
type tailBuffer struct {
	buf       []byte
	limit     int
	truncated bool
}

// Write retains the written bytes, dropping the oldest ones beyond the
// limit.
func (t *tailBuffer) Write(p []byte) (int, error) {
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.limit {
		t.buf = t.buf[len(t.buf)-t.limit:]
		t.truncated = true
	}
	return len(p), nil
}

// needsRefresh reports whether the step depends on a publish step whose
// PR has been merged: its record is Done and carries a PR reference. Such
// a step must run from a workspace reset to post-merge main, because its
// dependency changed origin/main in the meantime.
func needsRefresh(state *State, step Step) bool {
	for _, dep := range step.DependsOn {
		record, ok := state.Steps[dep]
		if !ok || record.Status != StatusDone {
			continue
		}
		if record.PRNumber != 0 || record.PRURL != "" || record.prerequisiteMergeSHA() != "" {
			return true
		}
	}
	return false
}

// prepareStepWorkspace verifies isolation, refreshes if needed, and checks prerequisite merges.
func prepareStepWorkspace(state *State, step Step, workspace *Workspace) (string, error) {
	var head string
	if needsRefresh(state, step) {
		if err := workspace.Refresh(); err != nil {
			return "", fmt.Errorf("failed to refresh the workspace to post-merge main: %w", err)
		}
		head = workspace.baseSHA
	} else {
		var err error
		head, err = workspace.verifyRepository()
		if err != nil {
			return "", err
		}
	}
	for _, dep := range step.DependsOn {
		record := state.Steps[dep]
		if record == nil || record.Status != StatusDone {
			continue
		}
		sha := record.prerequisiteMergeSHA()
		if sha == "" {
			continue
		}
		if !mergeSHAPattern.MatchString(sha) {
			return "", fmt.Errorf("invalid prerequisite merge SHA %q from %s", sha, dep)
		}
		if _, err := workspace.git("merge-base", "--is-ancestor", sha, "HEAD"); err != nil {
			action := "verify the merge SHA and origin/main before retrying"
			if !workspace.hasOrigin {
				action = "request a fresh Prow job"
			}
			return "", fmt.Errorf("generation base predates prerequisite merge %s; %s: %w", sha, action, err)
		}
	}
	return head, nil
}
