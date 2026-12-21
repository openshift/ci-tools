package branchingorchestrator

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// prOrganization, prRepo and prBaseBranch identify where publish steps
// create their PRs: openshift/release, based on main.
const (
	prOrganization = "openshift"
	prRepo         = "release"
	prBaseBranch   = "main"
)

// prReferenceRegexp extracts the PR number from prcreator's success output,
// which prow's bumper logs as "PR org/repo#<number> will merge ...".
var prReferenceRegexp = regexp.MustCompile(`PR [^ ]+#([0-9]+) will merge`)

// GitHubAuth carries the GitHub App authentication prcreator needs to push
// source branches and create PRs.
type GitHubAuth struct {
	// AppID is the ID of the GitHub App, passed as --github-app-id.
	AppID string
	// AppPrivateKeyPath is the path to the App's private key, passed as
	// --github-app-private-key-path.
	AppPrivateKeyPath string
	// Endpoints holds optional GitHub API endpoints, passed as repeated
	// --github-endpoint flags.
	Endpoints []string
	// GraphQLEndpoint is the optional --github-graphql-endpoint for signed commits.
	GraphQLEndpoint string
}

// Validate returns an error when the App authentication is incomplete, so
// publish steps refuse to run with --confirm before executing anything.
func (a GitHubAuth) Validate() error {
	var missing []string
	if a.AppID == "" {
		missing = append(missing, "--github-app-id")
	}
	if a.AppPrivateKeyPath == "" {
		missing = append(missing, "--github-app-private-key-path")
	}
	if len(missing) > 0 {
		return fmt.Errorf("--confirm requires GitHub App authentication for prcreator, missing %s", strings.Join(missing, ", "))
	}
	return nil
}

// PublishOptions configures the prcreator invocation of publish steps.
type PublishOptions struct {
	// Assign holds the comma-separated assignees added to the PR, passed
	// as --pr-assignee; empty means no assignee.
	Assign string
	// GitHub carries the GitHub App authentication flags.
	GitHub GitHubAuth
}

// PRMessage renders the body of the PR of a publish step: the phase and
// version set, the release repo base SHA, a summary of the changed files
// per top-level directory and the review policy note.
func PRMessage(phase Phase, versions *VersionSet, baseSHA string, changes []Change) string {
	var builder strings.Builder
	fmt.Fprintf(&builder, "Branching orchestrator %s phase for OpenShift %s (previous: %s, next: %s, future: %s).\n", phase, versions.Current, versions.Previous, versions.Next, versions.Future)
	if baseSHA != "" {
		fmt.Fprintf(&builder, "\nBased on openshift/release main at `%s`.\n", baseSHA)
	}
	fmt.Fprintf(&builder, "\nChanged files per top-level directory:\n%s\n", ChangedPathSummary(changes))
	builder.WriteString("\nPRs are human-reviewed; no auto-merge.\n")
	return builder.String()
}

// prcreatorCommand builds the prcreator invocation that publishes the
// changes of a step: it commits the validated tree and pushes the step's
// explicit source branch (--pr-source-branch, matching plan.go's
// SourceBranch, e.g. ocp-{C}-to-{N}-branching for cut:main-pr), then
// upserts the PR against openshift/release:main. The command never
// carries --self-approve: PRs are human-reviewed by engine policy.
func prcreatorCommand(tool string, step Step, message string, opts PublishOptions) Command {
	args := []string{
		"--pr-title", step.Title,
		"--pr-message", message,
		"--git-message", step.Title,
		"--organization", prOrganization,
		"--repo", prRepo,
		"--branch", prBaseBranch,
		"--pr-source-mode=branch",
		"--github-signed-commits",
		"--create-only",
	}
	if step.SourceBranch != "" {
		args = append(args, "--pr-source-branch", step.SourceBranch)
	}
	if opts.Assign != "" {
		args = append(args, "--pr-assignee", opts.Assign)
	}
	args = append(args, "--github-app-id", opts.GitHub.AppID, "--github-app-private-key-path", opts.GitHub.AppPrivateKeyPath)
	for _, endpoint := range opts.GitHub.Endpoints {
		args = append(args, "--github-endpoint", endpoint)
	}
	if opts.GitHub.GraphQLEndpoint != "" {
		args = append(args, "--github-graphql-endpoint", opts.GitHub.GraphQLEndpoint)
	}
	return Command{Path: tool, Args: args}
}

// ParsePRReference parses the prcreator receipts into the durable PR
// reference: the number from the last "PR org/repo#<number> will merge"
// line and the canonical URL of the PR. found reports whether the receipts
// carry a PR reference at all.
func ParsePRReference(receipts []string) (number int, url string, found bool) {
	for i := len(receipts) - 1; i >= 0; i-- {
		match := prReferenceRegexp.FindStringSubmatch(receipts[i])
		if match == nil {
			continue
		}
		parsed, err := strconv.Atoi(match[1])
		if err != nil {
			continue
		}
		return parsed, fmt.Sprintf("https://github.com/%s/%s/pull/%d", prOrganization, prRepo, parsed), true
	}
	return 0, "", false
}
