package branchingorchestrator

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// maxErrorChars bounds the error excerpt of a step in the report, so a
// chatty failure cannot bloat it.
const maxErrorChars = 120

// reportFileName is the name of the phase report inside the state dir.
func reportFileName(phase Phase) string {
	return fmt.Sprintf("report-%s.md", phase)
}

// WriteReport writes the markdown report of a phase into dir (named
// report-{phase}.md) and returns its path. The report lists every step of
// the phase with its status, PR title and source branch, gate and a
// receipts summary, followed by the next actions, the advisories and the
// manual checklist (whose readiness item carries the PR #62895
// disposition). It carries no confidential data and no notification
// content (no emails, Slack, DPP tickets): no tokens and no command
// output beyond a receipts count and a bounded error excerpt.
func WriteReport(dir string, phase Phase, versions *VersionSet, steps []Step, state *State, manualChecklist []Step, nextActions []string) (string, error) {
	var builder strings.Builder
	fmt.Fprintf(&builder, "# Branching orchestrator: %s phase for release %s\n\n", phase, versions.Current)
	fmt.Fprintf(&builder, "Versions: previous=%s current=%s next=%s future=%s\n\n", versions.Previous, versions.Current, versions.Next, versions.Future)
	if state.ReleaseRepoSHA != "" {
		fmt.Fprintf(&builder, "Release repo base SHA: `%s`\n\n", state.ReleaseRepoSHA)
	}
	fmt.Fprintf(&builder, "State last updated: %s\n\n", state.UpdatedAt.Format("2006-01-02 15:04 MST"))

	fmt.Fprintln(&builder, "| Status | Step | Kind | Gate | PR title | Source branch | PR | Receipts | Notes |")
	fmt.Fprintln(&builder, "|---|---|---|---|---|---|---|---|---|")
	for _, step := range steps {
		record := state.Steps[step.ID]
		status, pr, receipts, notes := string(StatusPending), "n/a", "0", ""
		if record != nil {
			status = string(record.Status)
			if record.PRNumber != 0 {
				pr = fmt.Sprintf("#%d", record.PRNumber)
				if record.PRURL != "" {
					pr = fmt.Sprintf("[#%d](%s)", record.PRNumber, record.PRURL)
				}
			}
			receipts = fmt.Sprintf("%d", len(record.Receipts))
			notes = errorExcerpt(record.Error)
		}
		gate := string(step.Gate)
		if gate == "" {
			gate = "n/a"
		}
		fmt.Fprintf(&builder, "| %s | %s | %s | %s | %s | %s | %s | %s | %s |\n",
			status, step.ID, step.Kind, gate, step.Title, step.SourceBranch, pr, receipts, notes)
	}

	builder.WriteString("\n## Next actions\n\n")
	if len(nextActions) == 0 {
		builder.WriteString("Nothing to do.\n")
	}
	for _, action := range nextActions {
		fmt.Fprintf(&builder, "- %s\n", action)
	}

	if advisories := reportAdvisories(versions, state); len(advisories) > 0 {
		builder.WriteString("\n## Advisories\n\n")
		for _, advisory := range advisories {
			fmt.Fprintf(&builder, "- %s\n", advisory)
		}
	}

	builder.WriteString("\n## Manual checklist\n\n")
	if len(manualChecklist) == 0 {
		builder.WriteString("Nothing to do.\n")
	}
	for _, step := range manualChecklist {
		fmt.Fprintf(&builder, "- [ ] %s: %s\n", step.ID, step.Description)
	}

	path := filepath.Join(dir, reportFileName(phase))
	if err := os.WriteFile(path, []byte(builder.String()), 0644); err != nil {
		return "", fmt.Errorf("failed to write the report to %s: %w", path, err)
	}
	return path, nil
}

// reportAdvisories returns the review advisories of the current state:
// once the main branching PR merged, the OKD SCOS side of the cut needs
// verification before the OKD branching rehearsals. Advisories are review
// hints for the operator, never notifications.
func reportAdvisories(versions *VersionSet, state *State) []string {
	record, ok := state.Steps["cut:main-pr"]
	if !ok || record.Status != StatusDone {
		return nil
	}
	return []string{ScosAdvisory(versions)}
}

// ScosAdvisory renders the advisory emitted once cut:main-pr merged: the
// OKD SCOS branches do not come out of this orchestrator, so their
// presence on the cluster must be verified before the OKD branching
// rehearsals, with a comparison of the tag coverage against the previous
// SCOS release.
func ScosAdvisory(versions *VersionSet) string {
	return fmt.Sprintf("Verify origin/scos-%s on app.ci before OKD branching rehearsals: if absent or incomplete, follow the approved ImageStream bootstrap procedure (see runbook); check tag coverage vs scos-%s incl. base-stream10.", versions.Next, versions.Current)
}

// errorExcerpt renders the first line of a step error, bounded, so a
// failure is visible in the report without dumping captured output.
func errorExcerpt(message string) string {
	if message == "" {
		return ""
	}
	excerpt := strings.SplitN(message, "\n", 2)[0]
	if len(excerpt) > maxErrorChars {
		excerpt = excerpt[:maxErrorChars] + "..."
	}
	return excerpt
}
