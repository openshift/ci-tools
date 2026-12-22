package prcreation

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	githubql "github.com/shurcooL/githubv4"

	"sigs.k8s.io/prow/pkg/github"
)

func TestStagedFileChanges(t *testing.T) {
	for _, tc := range []struct {
		name  string
		decoy bool
	}{
		{name: "binary additions, staged edits, deletions and unsupported modes"},
		{name: "ignores decoy Git repository and index", decoy: true},
	} {
		t.Run(tc.name, func(t *testing.T) { testStagedFileChanges(t, tc.decoy) })
	}
}

// testStagedFileChanges checks index contents against real Git behavior.
func testStagedFileChanges(t *testing.T, decoy bool) {
	dir := t.TempDir()
	t.Chdir(dir)
	runTestGit(t, "init")
	runTestGit(t, "config", "user.name", "test")
	runTestGit(t, "config", "user.email", "test@example.com")
	writeTestFile(t, dir, "old", []byte("original"))
	writeTestFile(t, dir, "deleted", []byte("delete me"))
	runTestGit(t, "add", "-A")
	runTestGit(t, "-c", "commit.gpgsign=false", "commit", "-m", "base")
	writeTestFile(t, dir, "old", []byte("updated"))
	if err := os.Remove("deleted"); err != nil {
		t.Fatal(err)
	}
	binary := []byte{0, 255, 10, 13}
	writeTestFile(t, dir, "new\nfile", binary)
	runTestGit(t, "add", "-A")
	// Read the staged snapshot, not a later working-tree edit.
	writeTestFile(t, dir, "old", []byte("unstaged"))
	if decoy {
		otherDir := t.TempDir()
		runTestGit(t, "-C", otherDir, "init")
		runTestGit(t, "-C", otherDir, "-c", "user.name=test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-m", "decoy")
		t.Setenv("GIT_DIR", filepath.Join(otherDir, ".git"))
		t.Setenv("GIT_WORK_TREE", otherDir)
		t.Setenv("GIT_INDEX_FILE", filepath.Join(otherDir, ".git", "index"))
	}
	changes, err := stagedFileChanges()
	if err != nil {
		t.Fatal(err)
	}
	additions := map[string]string{}
	for _, a := range changes.Additions {
		b, err := base64.StdEncoding.DecodeString(a.Contents)
		if err != nil {
			t.Fatal(err)
		}
		additions[a.Path] = string(b)
	}
	if diff := cmp.Diff(map[string]string{"old": "updated", "new\nfile": string(binary)}, additions); diff != "" {
		t.Errorf("unexpected additions (-want +got):\n%s", diff)
	}
	if len(changes.Deletions) != 1 || changes.Deletions[0].Path != "deleted" {
		t.Fatalf("unexpected deletions: %#v", changes.Deletions)
	}
	if decoy {
		return
	}
	runTestGit(t, "update-index", "--chmod=+x", "old")
	if _, err := stagedFileChanges(); err == nil {
		t.Fatal("expected executable mode rejection")
	}
}

// signingTestClient records branch publication while exercising the real GraphQL encoder.
type signingTestClient struct {
	github.Client
	graphql   *githubql.Client
	events    []string
	refErr    error
	createErr error
	currentPR *github.PullRequest
}

func (c *signingTestClient) CreateRef(_, _, ref, sha string) error {
	if ref == "refs/heads/pr-branch" && c.createErr != nil {
		return c.createErr
	}
	c.events = append(c.events, "create:"+ref+":"+sha)
	return nil
}
func (c *signingTestClient) DeleteRef(_, _, ref string) error {
	c.events = append(c.events, "delete:"+ref)
	return nil
}
func (c *signingTestClient) GetRef(_, _, _ string) (string, error) { return "previous", c.refErr }
func (c *signingTestClient) GetPullRequest(_, _ string, _ int) (*github.PullRequest, error) {
	return c.currentPR, nil
}
func (c *signingTestClient) UpdateRef(_, _, ref, sha string, force bool) error {
	if !force {
		return errors.New("expected branch replacement")
	}
	c.events = append(c.events, "update:"+ref+":"+sha)
	return nil
}
func (c *signingTestClient) MutateWithGitHubAppsSupport(ctx context.Context, m any, input githubql.Input, vars map[string]any, _ string) error {
	return c.graphql.Mutate(ctx, m, input, vars)
}

func TestPublishSignedChanges(t *testing.T) {
	for _, tc := range []struct {
		name, response     string
		expectedHead       string
		closed, merged     bool
		refErr, createErr  error
		wantErr, published bool
	}{
		{name: "owned existing branch", expectedHead: "previous", response: `{"data":{"createCommitOnBranch":{"commit":{"oid":"signed","signature":{"isValid":true}}}}}`, published: true},
		{name: "PR closed while signing", expectedHead: "previous", response: `{"data":{"createCommitOnBranch":{"commit":{"oid":"signed","signature":{"isValid":true}}}}}`, closed: true, wantErr: true},
		{name: "PR merged while signing", expectedHead: "previous", response: `{"data":{"createCommitOnBranch":{"commit":{"oid":"signed","signature":{"isValid":true}}}}}`, closed: true, merged: true, wantErr: true},
		{name: "new branch", response: `{"data":{"createCommitOnBranch":{"commit":{"oid":"signed","signature":{"isValid":true}}}}}`, published: true},
		{name: "fresh publication cannot replace an existing branch", response: `{"data":{"createCommitOnBranch":{"commit":{"oid":"signed","signature":{"isValid":true}}}}}`, createErr: errors.New("reference already exists"), wantErr: true},
		{name: "owned branch advanced", expectedHead: "stale", response: `{"data":{"createCommitOnBranch":{"commit":{"oid":"signed","signature":{"isValid":true}}}}}`, wantErr: true},
		{name: "unsigned", response: `{"data":{"createCommitOnBranch":{"commit":{"oid":"unsigned","signature":null}}}}`, wantErr: true},
		{name: "invalid", response: `{"data":{"createCommitOnBranch":{"commit":{"oid":"invalid","signature":{"isValid":false}}}}}`, wantErr: true},
		{name: "API failure", response: `{"errors":[{"message":"permission denied"}]}`, wantErr: true},
		{name: "lookup failure", expectedHead: "previous", response: `{"data":{"createCommitOnBranch":{"commit":{"oid":"signed","signature":{"isValid":true}}}}}`, refErr: errors.New("permission denied"), wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(signingResponseHandler{t: t, response: tc.response})
			defer server.Close()
			client := &signingTestClient{graphql: githubql.NewEnterpriseClient(server.URL, server.Client()), refErr: tc.refErr, createErr: tc.createErr}
			var pinned *github.PullRequest
			if tc.expectedHead != "" {
				pinned = &github.PullRequest{Number: 42, State: "open"}
				pinned.Head.SHA = tc.expectedHead
				current := *pinned
				if tc.closed {
					current.State = "closed"
				}
				current.Merged = tc.merged
				client.currentPR = &current
			}
			err := publishSignedChanges(client, "org", "repo", "pr-branch", pinned, "base", "title", "body", apiFileChanges{Additions: []apiFileAddition{{Path: "config", Contents: "eA=="}}})
			if (err != nil) != tc.wantErr {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(client.events) < 2 || !strings.HasPrefix(client.events[len(client.events)-1], "delete:heads/prcreator-signing-") {
				t.Fatalf("temporary branch not cleaned: %v", client.events)
			}
			published := false
			for _, event := range client.events {
				if strings.Contains(event, "heads/pr-branch:signed") {
					published = true
				}
			}
			if published != tc.published {
				t.Fatalf("unexpected publication: %v", client.events)
			}
		})
	}
	t.Run("sequential batches", testSignedCommitBatches)
}

// batchedSigningClient applies the mutations to a temporary branch's tree.
type batchedSigningClient struct {
	signingTestClient
	tree      map[string]string
	ref, head string
	mutations int
	invalidAt int
	batch2Err error
}

// CreateRef remembers the temporary branch and rejects publishing a stale head.
func (c *batchedSigningClient) CreateRef(org, repo, ref, sha string) error {
	if c.ref == "" {
		c.ref, c.head = strings.TrimPrefix(ref, "refs/heads/"), sha
	}
	if sha != c.head {
		return fmt.Errorf("create ref for %q, expected head %q", sha, c.head)
	}
	return c.signingTestClient.CreateRef(org, repo, ref, sha)
}

// MutateWithGitHubAppsSupport enforces the branch head precondition and records each commit.
func (c *batchedSigningClient) MutateWithGitHubAppsSupport(_ context.Context, response any, input githubql.Input, _ map[string]any, _ string) error {
	in := input.(CreateCommitOnBranchInput)
	if in.Branch.RefName != c.ref || in.ExpectedHeadOid != c.head {
		return fmt.Errorf("mutation on %q with head %q, expected %q with head %q", in.Branch.RefName, in.ExpectedHeadOid, c.ref, c.head)
	}
	if n := len(in.FileChanges.Additions) + len(in.FileChanges.Deletions); n == 0 || n > 100 {
		return fmt.Errorf("unexpected batch size %d", n)
	}
	if c.mutations == 1 && c.batch2Err != nil {
		return c.batch2Err
	}
	for _, file := range in.FileChanges.Deletions {
		if _, ok := c.tree[file.Path]; !ok {
			return fmt.Errorf("delete missing file %s", file.Path)
		}
		delete(c.tree, file.Path)
	}
	for _, file := range in.FileChanges.Additions {
		data, err := base64.StdEncoding.DecodeString(file.Contents)
		if err != nil {
			return fmt.Errorf("decode %s: %w", file.Path, err)
		}
		c.tree[file.Path] = string(data)
	}
	c.mutations++
	c.head = fmt.Sprintf("signed-%d", c.mutations)
	commit := &response.(*signedCommitMutation).CreateCommitOnBranch.Commit
	commit.Oid = c.head
	commit.Signature = &struct{ IsValid bool }{IsValid: c.mutations != c.invalidAt}
	return nil
}

// testSignedCommitBatches checks publication only after the complete verified tree exists.
func testSignedCommitBatches(t *testing.T) {
	batchErr := errors.New("GitHub API unavailable")
	for _, tc := range []struct {
		name                                   string
		additions, deletions, bytes, invalidAt int
		batch2Err                              error
		wantCommits                            int
	}{
		{name: "small snapshot", additions: 2, deletions: 1, wantCommits: 1},
		{name: "2500 changes", additions: 2200, deletions: 300, wantCommits: 25},
		{name: "encoded size splits a small file count", additions: 3, bytes: 2 << 20, wantCommits: 3},
		{name: "later invalid signature leaves the PR branch unpublished", additions: 201, invalidAt: 2, wantCommits: 2},
		{name: "batch 2 API error leaves the PR branch unpublished", additions: 201, batch2Err: batchErr, wantCommits: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tree := map[string]string{"unchanged": "keep"}
			want := map[string]string{"unchanged": "keep"}
			changes := apiFileChanges{}
			for i := range tc.deletions {
				path := fmt.Sprintf("remove-%d", i)
				tree[path] = "old"
				changes.Deletions = append(changes.Deletions, apiFileDeletion{Path: path})
			}
			for i := range tc.additions {
				path := fmt.Sprintf("config-%d", i)
				value := fmt.Sprintf("new-%d", i) + strings.Repeat("x", tc.bytes)
				tree[path] = "old"
				want[path] = value
				changes.Additions = append(changes.Additions, apiFileAddition{Path: path, Contents: base64.StdEncoding.EncodeToString([]byte(value))})
			}
			client := &batchedSigningClient{tree: tree, invalidAt: tc.invalidAt, batch2Err: tc.batch2Err}
			err := publishSignedChanges(client, "org", "repo", "pr-branch", nil, "base", "title", "body", changes)
			if client.mutations != tc.wantCommits {
				t.Fatalf("mutations = %d, expected %d, error: %v", client.mutations, tc.wantCommits, err)
			}
			wantEvents := []string{"create:refs/heads/" + client.ref + ":base"}
			switch {
			case tc.batch2Err != nil:
				if !errors.Is(err, tc.batch2Err) || !strings.Contains(err.Error(), "create signed commit 2") {
					t.Fatalf("expected API error for batch 2, got %v", err)
				}
			case tc.invalidAt > 0:
				if err == nil || !strings.Contains(err.Error(), "verified signature for commit 2") {
					t.Fatalf("expected signature failure for batch 2, got %v", err)
				}
			default:
				if err != nil {
					t.Fatal(err)
				}
				if diff := cmp.Diff(want, client.tree); diff != "" {
					t.Errorf("unexpected final tree (-want +got):\n%s", diff)
				}
				wantEvents = append(wantEvents, fmt.Sprintf("create:refs/heads/pr-branch:signed-%d", tc.wantCommits))
			}
			wantEvents = append(wantEvents, "delete:heads/"+client.ref)
			if diff := cmp.Diff(wantEvents, client.events); diff != "" {
				t.Errorf("unexpected ref operations (-want +got):\n%s", diff)
			}
		})
	}
}

func TestSignedCommitsRequireAppBranchMode(t *testing.T) {
	for _, tc := range []struct {
		name    string
		options PRCreationOptions
	}{
		{name: "fork mode", options: PRCreationOptions{GitHubSignedCommits: true, PRSourceMode: "fork"}},
		{name: "missing app", options: PRCreationOptions{GitHubSignedCommits: true, PRSourceMode: "branch"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.options.Finalize()
			if err == nil || !strings.Contains(err.Error(), "--github-signed-commits requires") {
				t.Fatalf("unexpected validation: %v", err)
			}
		})
	}
}

// signingResponseHandler checks the actual GraphQL wire format without GitHub credentials.
type signingResponseHandler struct {
	t        *testing.T
	response string
}

func (h signingResponseHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Query     string
		Variables struct {
			Input CreateCommitOnBranchInput `json:"input"`
		} `json:"variables"`
	}
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		h.t.Error(err)
	}
	if !strings.Contains(request.Query, "$input:CreateCommitOnBranchInput!") || !strings.Contains(request.Query, "signature{isValid}") {
		h.t.Errorf("unexpected mutation: %s", request.Query)
	}
	in := request.Variables.Input
	if in.ExpectedHeadOid != "base" || in.Branch.RepositoryNameWithOwner != "org/repo" || !strings.HasPrefix(in.Branch.RefName, "prcreator-signing-") || in.Message.Headline != "title" || in.Message.Body != "body" || len(in.FileChanges.Additions) != 1 {
		h.t.Errorf("unexpected input: %#v", in)
	}
	if _, err := w.Write([]byte(h.response)); err != nil {
		h.t.Error(err)
	}
}

// runTestGit creates deterministic repository fixtures without global Git configuration.
func runTestGit(t *testing.T, args ...string) {
	t.Helper()
	if b, err := exec.Command("git", args...).CombinedOutput(); err != nil {
		t.Fatalf("git %v: %s: %v", args, b, err)
	}
}

// writeTestFile writes binary fixture content relative to a test repository.
func writeTestFile(t *testing.T, dir, name string, data []byte) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
		t.Fatal(err)
	}
}
