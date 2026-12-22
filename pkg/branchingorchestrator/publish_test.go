package branchingorchestrator

import (
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

func TestGitHubAuth(t *testing.T) {
	for _, tc := range []struct {
		name       string
		auth       GitHubAuth
		configured bool
		wantErr    string
	}{
		{"complete App auth", GitHubAuth{AppID: "1234", AppPrivateKeyPath: "/key.pem"}, true, ""},
		{"missing App ID", GitHubAuth{AppPrivateKeyPath: "/key.pem"}, false, "missing --github-app-id"},
		{"missing private key path", GitHubAuth{AppID: "1234"}, false, "missing --github-app-private-key-path"},
		{"missing everything lists both flags", GitHubAuth{}, false, "missing --github-app-id, --github-app-private-key-path"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requireErrorContains(t, tc.auth.Validate(), tc.wantErr)
			if got := tc.auth.Configured(); got != tc.configured {
				t.Errorf("Configured() = %t, want %t", got, tc.configured)
			}
		})
	}
}

func TestPrcreatorCommand(t *testing.T) {
	type commandCase struct {
		name                   string
		step                   Step
		opts                   PublishOptions
		branch, appID, keyPath string
		beforeAuth, afterAuth  []string
		preflightErr           string
	}
	auth := GitHubAuth{AppID: "1234", AppPrivateKeyPath: "/key.pem"}
	proxy := GitHubAuth{AppID: "1234", AppPrivateKeyPath: "/key.pem", Endpoints: []string{"http://ghproxy", "https://api.github.com"}, GraphQLEndpoint: "http://ghproxy/graphql"}
	pre := Step{ID: "pre:configs-pr", Phase: PhasePre, Kind: KindPublish, Title: "Pre branching 5.1 -> 5.2", SourceBranch: "pre-branching-5.1-->-5.2"}
	cases := []commandCase{
		{name: "create-only without self-approve, with assignee and ghproxy REST and GraphQL", step: pre, opts: PublishOptions{Assign: "openshift/test-platform", GitHub: proxy}, branch: pre.SourceBranch, appID: "1234", keyPath: "/key.pem", beforeAuth: []string{"--pr-assignee", "openshift/test-platform"}, afterAuth: []string{"--github-endpoint", "http://ghproxy", "--github-endpoint", "https://api.github.com", "--github-graphql-endpoint", "http://ghproxy/graphql"}},
		{name: "default optional flags are absent", step: pre, opts: PublishOptions{GitHub: auth}, branch: pre.SourceBranch, appID: "1234", keyPath: "/key.pem"},
		{name: "auth preflight rejects before resolving tools", step: pre, preflightErr: "--confirm requires GitHub App authentication for prcreator, missing --github-app-id, --github-app-private-key-path"},
	}
	steps, err := AllSteps(versionsFixture())
	requireErrorContains(t, err, "")
	for _, step := range steps {
		if step.Kind == KindPublish {
			branch := step.SourceBranch
			if step.ID == "cut:main-pr" {
				branch = "ocp-5.1-to-5.2-branching"
			}
			cases = append(cases, commandCase{name: "explicit source branch for " + step.ID, step: step, branch: branch})
		}
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.preflightErr != "" {
				got, err := StepImplementations(StepOptions{Confirm: true, Publish: tc.opts}, []Step{tc.step})
				requireErrorContains(t, err, tc.preflightErr)
				if got != nil {
					t.Errorf("got runnable implementations despite auth failure: %v", got)
				}
				return
			}
			want := []string{"--pr-title", tc.step.Title, "--pr-message", "the message", "--git-message", tc.step.Title,
				"--organization", "openshift", "--repo", "release", "--branch", "main", "--pr-source-mode=branch",
				"--github-signed-commits", "--create-only", "--pr-source-branch", tc.branch}
			want = append(want, tc.beforeAuth...)
			want = append(want, "--github-app-id", tc.appID, "--github-app-private-key-path", tc.keyPath)
			want = append(want, tc.afterAuth...)
			command := prcreatorCommand("/tools/prcreator", tc.step, "the message", tc.opts)
			if tc.branch == "" || strings.Contains(strings.Join(command.Args, " "), "--self-approve") {
				t.Errorf("command must set a nonempty source branch and never self-approve: %v", command.Args)
			}
			if diff := cmp.Diff(Command{Path: "/tools/prcreator", Args: want}, command); diff != "" {
				t.Errorf("unexpected command (-want +got):\n%s", diff)
			}
		})
	}
}

func TestPRMessage(t *testing.T) {
	for _, tc := range []struct {
		name    string
		changes []Change
		want    []string
	}{
		{"version, SHA, changed directories and human review", []Change{{Status: "A ", Path: "ci-operator/config/a.yaml"}, {Status: "A ", Path: "ci-operator/config/b.yaml"}, {Status: " M", Path: "core-services/release-controller/c.yaml"}}, []string{
			"pre phase for OpenShift 5.1 (previous: 5.0, next: 5.2, future: 5.3)", "openshift/release main at `abc123`",
			"- ci-operator: 2 file(s)", "- core-services: 1 file(s)", "PRs are human-reviewed; no auto-merge",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			message := PRMessage(PhasePre, versionsFixture(), "abc123", tc.changes)
			for _, want := range tc.want {
				if !strings.Contains(message, want) {
					t.Errorf("message %q lacks %q", message, want)
				}
			}
		})
	}
}

func TestParsePRReference(t *testing.T) {
	for _, tc := range []struct {
		name     string
		receipts []string
		number   int
		url      string
	}{
		{"missing reference", []string{"ran: prcreator\ninfo: all committed, no PR needed"}, 0, ""},
		{"parsed reference", []string{"ran: prcreator\ninfo: PR openshift/release#6001 will merge x into main"}, 6001, "https://github.com/openshift/release/pull/6001"},
		{"last reference wins", []string{"ran: prcreator\ninfo: PR openshift/release#1 will merge x into main", "ran: prcreator\ninfo: PR openshift/release#2 will merge x into main"}, 2, "https://github.com/openshift/release/pull/2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			number, url, found := ParsePRReference(tc.receipts)
			if number != tc.number || url != tc.url || found != (tc.number != 0) {
				t.Errorf("number = %d, url = %q, found = %t; want %d, %q, %t", number, url, found, tc.number, tc.url, tc.number != 0)
			}
		})
	}
}
