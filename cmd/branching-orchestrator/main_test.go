package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	bo "github.com/openshift/ci-tools/pkg/branchingorchestrator"
)

const (
	cutMain     = "cut:main-pr"
	cutMirrors  = "cut:image-mirrors-pr"
	cutExternal = "cut:merge-blockers"
	postJira    = "post:jira-validation"
	jobURL      = "https://example.invalid/verified-cut-job"
	mainHead    = "ocp-5.1-to-5.2-branching"
	mirrorsHead = "branching-5.1--move-image-mirror-latest-tags-to-5.2"
	readiness   = "--mark-done=cut:readiness"
	externalAck = "--mark-external-done=" + cutExternal + "=" + jobURL
	published   = "PR openshift/release#5001"
)

// cliScenariosRan avoids exhausting the CI pod's process limit under -count=25.
// The scenarios spawn the real binary and dozens of git processes per iteration;
// pkg/branchingorchestrator retains the repetition coverage.
var cliScenariosRan atomic.Bool

// TestBranchingOrchestratorCLI invokes a separately built production binary.
// Git operations are real; GitHub, generators, and publication are local fixtures.
func TestBranchingOrchestratorCLI(t *testing.T) {
	if cliScenariosRan.Swap(true) {
		t.Skip("process-heavy CLI scenarios run once per test binary; pkg/branchingorchestrator retains the -count repetition")
	}
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_SYSTEM", "/dev/null")
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	root := t.TempDir()
	binary := filepath.Join(root, "branching-orchestrator")
	command(t, "", "go", "build", "-buildvcs=false", "-o", binary, ".")
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(root, "fixture-key.pem")
	write(t, keyPath, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}), 0600)

	t.Run("fresh-pod-progression", func(t *testing.T) {
		f := newCLIFixture(t, binary, keyPath)
		f.run("cut", "cut-pod-1", true, readiness).check(t, 0, cutMain, bo.StatusWaitingMerge, "")
		f.mergeAfter(1)

		// Start both follow-ups with an empty state directory, as the launcher
		// does. The second cut pod only has the manual and external flags.
		cut2 := f.run("cut", "cut-pod-2", true, readiness, externalAck)
		cut2.check(t, 0, cutMain, bo.StatusDone, "repository-confirmed no-op")
		cut2.check(t, 0, cutExternal, bo.StatusDone, jobURL)
		cut2.check(t, 0, cutMirrors, bo.StatusWaitingMerge, "scos-5.1 'latest' intentionally NOT moved")
		f.mergeAfter(2)

		const gate = "post:merge-blockers-trigger"
		beforePost := f.optionalOutput("calls")
		postSteps := []string{postJira, "post:merge-blockers-config", gate, "post:fast-forward-config", "post:auto-config-brancher-config", "post:bootstrap", "post:image-mappings"}
		publications := 2
		args := []string{externalAck}
		for i, step := range postSteps {
			post := f.run("post", fmt.Sprintf("post-pod-%d", i), true, args...)
			for _, id := range []string{cutMain, cutMirrors} {
				post.check(t, 0, id, bo.StatusDone, "repository-confirmed no-op")
			}
			post.check(t, 0, cutExternal, bo.StatusDone, jobURL)
			if step == gate {
				post.check(t, 0, gate, bo.StatusWaitingExternal, "complete external step")
				post.check(t, 0, postSteps[i+1], bo.StatusBlocked, gate)
				f.checkCalls("prcreator", publications)
				args = append(args, "--mark-external-done="+gate+"="+jobURL)
				continue
			}
			if i > 2 {
				post.check(t, 0, gate, bo.StatusDone, jobURL)
			}
			post.check(t, 0, step, bo.StatusWaitingMerge, published)
			publications++
			f.mergeAfter(publications)
		}
		done := f.run("post", "post-complete", true, args...)
		for _, step := range postSteps {
			done.check(t, 0, step, bo.StatusDone, "")
		}
		f.checkCalls("prcreator", 8)
		f.checkCalls("trigger", 0)
		wantTools := "prcreator prcreator prcreator prcreator config-brancher ci-operator-config-mirror rpm-deps-mirroring-services determinize-ci-operator ci-operator-prowgen python3 sanitize-prow-jobs prcreator promoted-image-governor prcreator"
		if got := strings.Join(strings.Fields(strings.TrimPrefix(f.optionalOutput("calls"), beforePost)), " "); got != wantTools {
			t.Fatalf("post tools = %s, want %s", got, wantTools)
		}
	})

	t.Run("offline-checklist", func(t *testing.T) {
		f := newCLIFixture(t, binary, keyPath)
		f.seed("checklist", map[string]bo.StepStatus{cutMain: bo.StatusDone, cutMirrors: bo.StatusDone, postJira: bo.StatusUnknown})
		waiting := f.run("cut", "checklist", false, f.authorizeTrigger()...)
		waiting.check(t, 0, cutExternal, bo.StatusWaitingExternal, "complete external step")
		waiting.check(t, 0, postJira, bo.StatusUnknown, "offline mode")
		f.run("cut", "checklist", false, externalAck).check(t, 0, cutExternal, bo.StatusDone, jobURL)
		f.checkCalls("trigger", 0)
		f.checkCalls("prcreator", 0)
	})

	t.Run("retry", func(t *testing.T) {
		f := newCLIFixture(t, binary, keyPath)
		f.failTool = "config-brancher"
		f.run("cut", "fail", true, readiness).check(t, 1, cutMain, bo.StatusFailed, "exit status 73")
		f.failTool = ""
		f.run("cut", "fail", true, "--no-retry").check(t, 1, cutMain, bo.StatusFailed, "exit status 73")
		f.checkCalls("config-brancher", 1)
		f.checkCalls("prcreator", 0)
		f.run("cut", "fail", true).check(t, 0, cutMain, bo.StatusWaitingMerge, "exit status 73")
		f.checkCalls("config-brancher", 2)
		f.checkCalls("prcreator", 1)
	})

	t.Run("ambiguous-publication", func(t *testing.T) {
		f := newCLIFixture(t, binary, keyPath)
		f.noReference = true
		f.run("cut", "missing-pr", true, readiness).check(t, 1, cutMain, bo.StatusFailed, "prcreator reported no PR reference")
		f.noReference = false
		f.run("cut", "missing-pr", true).check(t, 1, cutMain, bo.StatusUnknown, "Unknown PR state")
		f.checkCalls("prcreator", 1)
	})

	for _, tc := range []struct {
		name, failedBranch, unknownStep string
		wantMain                        bo.StepStatus
	}{
		{"discovery-outage/sibling-fail-stops-publication", mirrorsHead, cutMirrors, bo.StatusReady},
		{"discovery-outage/main-recovers-saved-state", mainHead, cutMain, bo.StatusUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCLIFixture(t, binary, keyPath)
			f.setHistory(tc.failedBranch, historyOutage)
			first := f.run("cut", "outage", true, readiness)
			first.check(t, 1, cutMain, tc.wantMain, "Unknown PR state")
			first.check(t, 1, tc.unknownStep, bo.StatusUnknown, "resolve the Unknown PR state of "+tc.unknownStep)
			f.checkCalls("prcreator", 0)
			if tc.wantMain == bo.StatusReady {
				f.checkCalls("config-brancher", 1)
			}
			record := first.state.Steps[tc.unknownStep]
			if !record.NeverPublished || len(record.Receipts) != 1 {
				t.Fatalf("missing never-published evidence or outage receipt: %+v", record)
			}
			receipt := record.Receipts[0]
			stamp, reason, _ := strings.Cut(receipt, ": ")
			if _, err := time.Parse(time.RFC3339Nano, stamp); err != nil || reason != record.Error || !strings.Contains(reason, "fixture transient history outage") {
				t.Fatalf("expected a timestamped history outage receipt, got %q (saved error: %q)", receipt, record.Error)
			}

			f.setHistory(tc.failedBranch, "")
			recovered := f.run("cut", "outage", true)
			recovered.check(t, 0, cutMain, bo.StatusWaitingMerge, published)
			recovered.check(t, 0, cutMirrors, bo.StatusBlocked, cutMain)
			f.checkCalls("prcreator", 1)
			if record := recovered.state.Steps[tc.unknownStep]; record.Error != "" || !slices.Contains(record.Receipts, receipt) {
				t.Fatalf("recovery did not clear the error and retain %q: %+v", receipt, record)
			}
		})
	}

	for _, tc := range []struct {
		name                        string
		waitingMerge, siblingOutage bool
		code, pr, publications      int
	}{
		{name: "merge-ack/saved-unknown", publications: 1},
		{name: "merge-ack/saved-waiting-merge", waitingMerge: true, pr: 5001, publications: 2},
		{name: "merge-ack/persistent-sibling", siblingOutage: true, code: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCLIFixture(t, binary, keyPath)
			if tc.waitingMerge {
				f.run("cut", "ack", true, readiness).check(t, 0, cutMain, bo.StatusWaitingMerge, published)
				f.setHistory("5001", `{"number":5001,"state":"open","html_url":"https://example.invalid/5001"}`)
			} else {
				f.setHistory(mainHead, historyOutage)
				if tc.siblingOutage {
					f.setHistory(mirrorsHead, historyOutage)
				}
				f.run("cut", "ack", true, readiness).check(t, 1, cutMain, bo.StatusUnknown, "fixture transient history outage")
				f.setHistory(mainHead, "")
			}
			generated := f.calls("config-brancher")
			res := f.run("cut", "ack", true, "--mark-merged="+cutMain)
			res.check(t, tc.code, cutMain, bo.StatusDone, "operator verified "+cutMain+" merged")
			record := res.state.Steps[cutMain]
			if record.Error != "" || record.NeverPublished || record.PRNumber != tc.pr {
				t.Fatalf("unexpected acknowledged record: %+v", record)
			}
			f.checkCalls("config-brancher", generated)
			f.checkCalls("prcreator", tc.publications)
			if tc.siblingOutage {
				res.check(t, 1, cutMirrors, bo.StatusUnknown, "step(s) have Unknown PR state: "+cutMirrors)
				return
			}
			res.check(t, 0, cutMirrors, bo.StatusWaitingMerge, "--pr-source-branch "+mirrorsHead)
		})
	}

	t.Run("external-ack", func(t *testing.T) {
		f := newCLIFixture(t, binary, keyPath)
		// PR discovery does not assign Unknown to external steps; seed a saved record.
		f.seed("ack", map[string]bo.StepStatus{cutMain: bo.StatusDone, cutExternal: bo.StatusUnknown})
		f.setHistory(mirrorsHead, historyOutage)
		f.run("cut", "ack", true).check(t, 1, cutExternal, bo.StatusUnknown, "fixture transient history outage")

		f.setHistory(mirrorsHead, "")
		res := f.run("cut", "ack", true, append(f.authorizeTrigger(), externalAck)...)
		res.check(t, 0, cutExternal, bo.StatusDone, "external step "+cutExternal+" verified as done by the operator: "+jobURL)
		res.check(t, 0, cutMirrors, bo.StatusWaitingMerge, published)
		if receipts := res.state.Steps[cutExternal].Receipts; len(receipts) != 1 || !strings.Contains(receipts[0], jobURL) {
			t.Fatalf("expected one external URL receipt, got %v", receipts)
		}
		f.checkCalls("trigger", 0)
		f.checkCalls("prcreator", 1)
	})

	for _, tc := range []struct {
		name    string
		offline bool
	}{
		{name: "premature-post/heals-on-same-state"},
		{name: "premature-post/offline-ack-deferred", offline: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCLIFixture(t, binary, keyPath)
			res := f.run("post", "same-state", true, externalAck)
			res.check(t, 1, cutMain, bo.StatusUnknown, "resolve the Unknown PR state of "+cutMain)
			res.check(t, 1, cutMirrors, bo.StatusUnknown, "resolve the Unknown PR state of "+cutMirrors)
			res.check(t, 1, cutExternal, bo.StatusBlocked, "replay --mark-external-done="+cutExternal)
			res.check(t, 1, postJira, bo.StatusBlocked, cutMirrors+": Unknown")
			f.checkCalls("prcreator", 0)
			if tc.offline {
				f.run("post", "same-state", false, externalAck).check(t, 1, cutMain, bo.StatusUnknown, "Unknown PR state")
				res = f.run("post", "same-state", false, externalAck, "--mark-merged="+cutMain, "--mark-merged="+cutMirrors)
				res.check(t, 0, cutMain, bo.StatusDone, "operator verified "+cutMain+" merged")
				res.check(t, 0, cutExternal, bo.StatusDone, jobURL)
				res.check(t, 0, postJira, bo.StatusReady, "publish skipped: offline mode")
				f.checkCalls("prcreator", 0)
				return
			}
			for _, cut := range []struct{ id, head, flag string }{{cutMain, mainHead, readiness}, {cutMirrors, mirrorsHead, externalAck}} {
				f.run("cut", "same-state", true, cut.flag).check(t, 0, cut.id, bo.StatusWaitingMerge, published)
				f.mergeRecordedPR(cut.head)
			}
			post := f.run("post", "same-state", true)
			post.check(t, 0, cutMirrors, bo.StatusDone, "PR #5001 merged")
			post.check(t, 0, postJira, bo.StatusWaitingMerge, published)
			f.checkCalls("prcreator", 3)
		})
	}

	t.Run("dry-run-recovery", func(t *testing.T) {
		f := newCLIFixture(t, binary, keyPath)
		f.setHistory(mainHead, historyOutage)
		f.run("cut", "dry", true, "--confirm=false").check(t, 0, cutMain, bo.StatusUnknown, "fixture transient history outage")
		f.setHistory(mainHead, `{"number":4010,"title":"Branch OpenShift 5.1 and open development for 5.2","url":"https://example.invalid/4010","state":"OPEN"}`)
		res := f.run("cut", "dry", true, "--confirm=false")
		res.check(t, 0, cutMain, bo.StatusWaitingMerge, "merge PR #4010")
		if record, calls := res.state.Steps[cutMain], f.optionalOutput("calls"); record.PRNumber != 4010 || record.PRURL != "https://example.invalid/4010" || record.Error != "" || calls != "" {
			t.Fatalf("dry run did not resolve Unknown read-only: %+v\n%s", record, calls)
		}
	})

	t.Run("dry-run-stale-checkout", func(t *testing.T) {
		f := newCLIFixture(t, binary, keyPath)
		origin := filepath.Join(f.root, "origin.git")
		command(t, f.root, "git", "init", "--bare", origin)
		command(t, f.repo, "git", "remote", "add", "origin", origin)
		stale := strings.TrimSpace(command(t, f.repo, "git", "rev-parse", "HEAD"))
		// Only the stale checkout has the complete pre-branching inventory.
		command(t, f.repo, "git", "rm", "core-services/release-controller/_releases/release-ocp-5.2.json")
		f.commitIndex("remove pre-branching artifact upstream")
		base := strings.TrimSpace(command(t, f.repo, "git", "rev-parse", "HEAD"))
		command(t, f.repo, "git", "-c", "maintenance.auto=false", "push", "origin", "main")
		const step = "pre:configs-pr"
		for _, tc := range []struct {
			name, ref, wantErr string
			wantStatus         bo.StepStatus
		}{
			{name: "one commit behind", ref: stale, wantStatus: bo.StatusUnknown, wantErr: fmt.Sprintf("operator checkout is at %s but origin/main is at %s; repository detection is unavailable until the checkout is updated", stale, base)},
			{name: "updated to origin/main", ref: "origin/main", wantStatus: bo.StatusReady},
		} {
			t.Run(tc.name, func(t *testing.T) {
				command(t, f.repo, "git", "reset", "--hard", tc.ref)
				res := f.run("pre", "dry", true, "--confirm=false")
				res.check(t, 0, step, tc.wantStatus, tc.wantErr)
				if got := res.state.Steps[step].Error; !strings.Contains(got, tc.wantErr) || tc.wantErr == "" && got != "" {
					t.Fatalf("saved error = %q, want %q", got, tc.wantErr)
				}
				if calls := f.optionalOutput("calls"); calls != "" {
					t.Fatalf("dry run executed tools: %s", calls)
				}
			})
		}
	})
}

const historyOutage = `{"errors":[{"message":"fixture transient history outage"}]}`

type cliFixture struct {
	t                                  *testing.T
	binary, root, repo, tools, keyPath string
	server                             *httptest.Server
	failTool                           string
	noReference                        bool
	historyMu                          sync.Mutex
	history                            map[string]string
}

func newCLIFixture(t *testing.T, binary, keyPath string) *cliFixture {
	t.Helper()
	root := t.TempDir()
	f := &cliFixture{t: t, binary: binary, keyPath: keyPath, root: root, repo: filepath.Join(root, "release"), tools: filepath.Join(root, "tools"), history: map[string]string{}}
	command(t, root, "git", "init", "-b", "main", f.repo)
	for path, name := range map[string]string{
		"clusters/core-ci/repo-brancher-controller/repo-brancher-controller.yaml": "repo-brancher-controller.yaml",
		"ci-operator/jobs/infra-periodics.yaml":                                   "infra-periodics.yaml",
		"core-services/image-mirroring/openshift/_config.yaml":                    "image-mirroring-config.yaml",
		// The golden generator config already carries the {N} entry, so the
		// pre edit is a no-op; the scripts only need to exist for the
		// prerequisite pre-flight, the stub python3 never executes them.
		"hack/generators/release-controllers/config/__init__.py": "release-controllers-init-golden.py",
	} {
		write(t, filepath.Join(f.repo, path), fixtureBytes(t, name), 0644)
	}
	for _, path := range []string{
		"hack/generators/release-controllers/generate-release-controllers.py",
		"hack/generators/private-multi-jobs/generate.py",
	} {
		write(t, filepath.Join(f.repo, path), []byte("#!/usr/bin/env python3\n"), 0644)
	}
	writePreInventory(t, f.repo)
	// The excerpt includes the openshift-5.2 anchor the post edit
	// needs. Restore the two pre-cut default target versions.
	jira := strings.Replace(string(fixtureBytes(t, "jira-lifecycle-config-post.yaml")), "    target_version: 5.2.0", "    target_version: 5.1.0", 2)
	write(t, filepath.Join(f.repo, "core-services/jira-lifecycle-plugin/config.yaml"), []byte(jira), 0644)
	f.commit("pre-cut fixtures")
	for _, name := range append(bo.ToolNames(), "trigger") {
		write(t, filepath.Join(f.tools, name), []byte(`#!/bin/sh
set -eu
name=${0##*/}
echo "$name" >> "$FIXTURE_ROOT/calls"
if [ "$name" = "$FAIL_TOOL" ]; then exit 73; fi
case "$name:$*" in
config-brancher:*--skip-periodics*)
  config=ci-operator/config/openshift/api
  jobs=ci-operator/jobs/openshift/api
  repos=core-services/release-controller/_repos
  mkdir -p "$config" "$jobs" "$repos"
  touch "$config/openshift-api-release-5.3.yaml" "$jobs/openshift-api-release-5.3-presubmits.yaml" "$repos/ocp-5.3-default.repo"
  ;;
promoted-image-governor:*)
  for family in 5_3 sriov-5_3 metallb-5_3 ptp-5_3; do
    echo governor > "core-services/image-mirroring/openshift/mapping_origin_$family"
  done
  ;;
prcreator:*)
  git add -A
  git diff --cached --binary HEAD > "$FIXTURE_ROOT/published.diff"
  printf '%s\n' "$*" > "$FIXTURE_ROOT/pr-args"
  if [ "$NO_REFERENCE" = false ]; then echo 'PR openshift/release#5001 will merge fixture into main'; fi
  ;;
esac
`), 0755)
	}
	f.server = httptest.NewServer(http.HandlerFunc(f.serveGitHub))
	t.Cleanup(f.server.Close)
	return f
}

func (f *cliFixture) setHistory(branch, pr string) {
	f.historyMu.Lock()
	defer f.historyMu.Unlock()
	f.history[branch] = pr
}

// authorizeTrigger supplies an authorization and the local trigger override.
func (f *cliFixture) authorizeTrigger() []string {
	return []string{"--authorize-external=" + cutExternal, "--external-trigger." + cutExternal + "=" + filepath.Join(f.tools, "trigger")}
}

func (f *cliFixture) serveGitHub(w http.ResponseWriter, r *http.Request) {
	f.historyMu.Lock()
	defer f.historyMu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case "/app":
		fmt.Fprint(w, `{"id":1234,"slug":"branching-fixture"}`)
	case "/app/installations":
		fmt.Fprint(w, `[{"id":1,"account":{"login":"openshift"}}]`)
	case "/app/installations/1/access_tokens":
		w.WriteHeader(http.StatusCreated)
		fmt.Fprintf(w, `{"token":"local-fixture-token","expires_at":%q}`, time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
	case "/repos/openshift/release/pulls":
		fmt.Fprint(w, `[]`)
	case "/repos/openshift/release/pulls/5001":
		pr := f.history["5001"]
		if pr == "" {
			f.t.Error("unexpected lookup for PR #5001")
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, pr)
	case "/graphql":
		var request struct{ Variables map[string]string }
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.Variables["base"] != "main" || request.Variables["head"] == "" {
			f.t.Errorf("invalid branch-filtered GraphQL request: %+v, %v", request, err)
			http.Error(w, "invalid fixture request", http.StatusBadRequest)
			return
		}
		pr := f.history[request.Variables["head"]]
		switch pr {
		case historyOutage:
			fmt.Fprint(w, pr)
		case "":
			fmt.Fprint(w, `{"data":{"repository":{"pullRequests":{"totalCount":0,"nodes":[]}}}}`)
		default:
			fmt.Fprintf(w, `{"data":{"repository":{"pullRequests":{"totalCount":1,"nodes":[%s]}}}}`, pr)
		}
	default:
		if !strings.HasPrefix(r.URL.Path, "/repos/openshift/release/git/refs/heads/") {
			f.t.Errorf("unexpected GitHub fixture request: %s %s", r.Method, r.URL)
		}
		http.NotFound(w, r)
	}
}

func (f *cliFixture) seed(dir string, statuses map[string]bo.StepStatus) {
	f.t.Helper()
	state := bo.State{Version: "5.1", SchemaVersion: 1, Steps: map[string]*bo.StepRecord{}}
	for id, status := range statuses {
		state.Steps[id] = &bo.StepRecord{ID: id, Status: status}
	}
	data, err := json.Marshal(&state)
	if err != nil {
		f.t.Fatal(err)
	}
	write(f.t, f.statePath(dir), data, 0644)
}

func (f *cliFixture) statePath(dir string) string {
	return filepath.Join(f.root, dir, "branching-orchestrator-5.1.json")
}

func (f *cliFixture) commit(message string) {
	f.t.Helper()
	command(f.t, f.repo, "git", "add", "-A")
	f.commitIndex(message)
}

// commitIndex commits the staged fixture without spawning auto maintenance.
func (f *cliFixture) commitIndex(message string) {
	f.t.Helper()
	command(f.t, f.repo, "git", "-c", "maintenance.auto=false", "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", message)
}

func (f *cliFixture) merge() {
	f.t.Helper()
	command(f.t, f.repo, "git", "apply", "--index", filepath.Join(f.root, "published.diff"))
	f.commitIndex("simulated PR merge")
}

// mergeAfter checks the total publication count before applying the captured diff.
func (f *cliFixture) mergeAfter(publications int) {
	f.t.Helper()
	f.checkCalls("prcreator", publications)
	f.merge()
}

// mergeRecordedPR merges the captured changes and exposes their SHA by PR number.
func (f *cliFixture) mergeRecordedPR(head string) {
	f.t.Helper()
	f.merge()
	sha := strings.TrimSpace(command(f.t, f.repo, "git", "rev-parse", "HEAD"))
	f.setHistory("5001", fmt.Sprintf(`{"number":5001,"state":"closed","merged":true,"merge_commit_sha":%q,"html_url":"https://example.invalid/5001","head":{"ref":%q},"base":{"ref":"main"}}`, sha, head))
}

// optionalOutput reads a tool artifact that is absent until the tool runs.
func (f *cliFixture) optionalOutput(name string) string {
	f.t.Helper()
	data, err := os.ReadFile(filepath.Join(f.root, name))
	if err != nil && !os.IsNotExist(err) {
		f.t.Fatal(err)
	}
	return string(data)
}

func (f *cliFixture) calls(tool string) int {
	f.t.Helper()
	count := 0
	for _, call := range strings.Fields(f.optionalOutput("calls")) {
		if call == tool {
			count++
		}
	}
	return count
}

// checkCalls checks the number of invocations of one tool in the fixture.
func (f *cliFixture) checkCalls(tool string, want int) {
	f.t.Helper()
	if got := f.calls(tool); got != want {
		f.t.Fatalf("%s ran %d times, want %d:\n%s", tool, got, want, f.optionalOutput("calls"))
	}
}

type cliResult struct {
	code   int
	output string
	state  bo.State
	prArgs string
}

func (f *cliFixture) run(phase, stateDir string, online bool, extra ...string) cliResult {
	f.t.Helper()
	args := []string{phase, "--version=5.1", "--release-repo=" + f.repo, "--state-dir=" + filepath.Join(f.root, stateDir), "--allow-detached", "--confirm", "--tools-dir=" + f.tools, "--github-app-id=1234", "--github-app-private-key-path=" + f.keyPath, "--github-endpoint=" + f.server.URL, "--github-graphql-endpoint=" + f.server.URL + "/graphql"}
	if !online {
		args = append(args, "--offline")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, f.binary, append(args, extra...)...)
	cmd.Env = append(os.Environ(), "TMPDIR="+f.root, "FIXTURE_ROOT="+f.root, "FAIL_TOOL="+f.failTool, fmt.Sprintf("NO_REFERENCE=%t", f.noReference))
	output, err := cmd.CombinedOutput()
	result := cliResult{output: string(output)}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		result.code = exit.ExitCode()
	} else if err != nil {
		f.t.Fatalf("%s: %v\n%s", args, err, output)
	}
	data, err := os.ReadFile(f.statePath(stateDir))
	if err != nil {
		f.t.Fatalf("no persisted state: %v\n%s", err, output)
	}
	if err := json.Unmarshal(data, &result.state); err != nil {
		f.t.Fatal(err)
	}
	result.prArgs = f.optionalOutput("pr-args")
	return result
}

func (r cliResult) check(t *testing.T, code int, id string, status bo.StepStatus, text string) {
	t.Helper()
	record := r.state.Steps[id]
	if r.code != code || record == nil || record.Status != status {
		t.Fatalf("exit %d, %s=%+v; want exit %d and %s\n%s", r.code, id, record, code, status, r.output)
	}
	if all := r.output + "\n" + strings.Join(record.Receipts, "\n") + "\n" + r.prArgs; !strings.Contains(all, text) {
		t.Fatalf("missing %q in output/receipts:\n%s", text, all)
	}
}

func fixtureBytes(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "pkg", "branchingorchestrator", "testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// writePreInventory marks the checkout as having completed pre-branching.
func writePreInventory(t *testing.T, repo string) {
	t.Helper()
	for _, path := range []string{
		"core-services/release-controller/_releases/release-ocp-5.2.json",
		"core-services/release-controller/_releases/priv/release-ocp-5.2.json",
		"core-services/release-controller/_releases/release-okd-scos-5.2-art.json",
		"core-services/release-controller/_releases/release-okd-scos-5.2-art-arm64.json",
		"core-services/release-controller/_releases/release-okd-scos-5.2-ci.json",
		"core-services/release-controller/_releases/release-okd-scos-5.2-ci-arm64.json",
		"core-services/release-controller/_repos/ocp-5.2-default.repo",
		"clusters/build-clusters/build01/release-controller/rpms-ocp-5.2.yaml",
	} {
		write(t, filepath.Join(repo, path), []byte("{}\n"), 0644)
	}
	for repoName, jobs := range map[string][]string{
		"release":    {"ci-5.2", "nightly-5.2", "okd-scos-5.2", "cnv-nightly-5.2"},
		"multiarch":  {"nightly-5.2"},
		"hypershift": {"periodics"},
	} {
		stem := "openshift-" + repoName + "-release-5.2"
		var names strings.Builder
		for _, job := range jobs {
			write(t, filepath.Join(repo, "ci-operator/config/openshift", repoName, stem+"__"+job+".yaml"), []byte("{}\n"), 0644)
			fmt.Fprintf(&names, "\n  name: periodic-ci-%s-%s-fixture\n", stem, job)
		}
		write(t, filepath.Join(repo, "ci-operator/jobs/openshift", repoName, stem+"-periodics.yaml"), []byte(names.String()), 0644)
	}
}

func write(t *testing.T, path string, data []byte, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, mode); err != nil {
		t.Fatal(err)
	}
}

func command(t *testing.T, dir, name string, args ...string) string {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	cmd.Env = (&bo.Workspace{}).GitEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %v: %v\n%s", name, args, err, out)
	}
	return string(out)
}
