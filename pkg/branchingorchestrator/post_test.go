package branchingorchestrator

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openshift/ci-tools/pkg/testhelper"
)

func TestPostStepRun(t *testing.T) {
	bootstrap := []Command{expectedCommand("config-brancher", "--config-dir", "/repo/ci-operator/config", "--current-release", "5.2", "--future-release", "5.3", "--skip-periodics", "--confirm"), expectedMirror(), expectedRPM("5.2")}
	for _, tc := range []struct {
		id   string
		want []Command
	}{
		{id: "post:jira-validation"}, {id: "post:merge-blockers-config"}, {id: "post:fast-forward-config"}, {id: "post:auto-config-brancher-config"},
		{id: "post:image-mappings", want: []Command{expectedGovernor()}},
		{id: "post:bootstrap", want: append(bootstrap, expectedRegeneration(pinGoPathShim(t))...)},
	} {
		t.Run(tc.id, func(t *testing.T) { assertPhaseRun(t, PhasePost, tc.id, tc.want) })
	}
}

func TestPostStepPublishCommands(t *testing.T) {
	skipRepeated(t)
	dir := createReleaseRepo(t)
	writeRepoFile(t, dir, "ci-operator/config/openshift/api/openshift-api-release-5.3.yaml")

	testCases := []struct {
		name     string
		stepID   string
		wantNote string
	}{
		{name: "an edit step publishes a plain PR message", stepID: "post:jira-validation"},
		{
			name:   "post:bootstrap carries the manual follow-up review notes",
			stepID: "post:bootstrap",
			wantNote: "Manual follow-ups historically needed after this generated baseline:\n" +
				"- Carry job customizations over from the master/main jobs (the 5.1-cut precedent carried variants manually).\n" +
				"- Verify the release inputs.\n" +
				"- Check the non-x86 RHEL 8 NFV repo paths for omission.",
		},
		{
			name:   "post:fast-forward-config carries the legacy periodic decommissioning note",
			stepID: "post:fast-forward-config",
			wantNote: "The legacy periodic-openshift-release-fast-forward job is obsolete " +
				"(repo-brancher-controller performs continuous forwarding with a broader ignore list) " +
				"and is flagged for separate decommissioning.",
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			implementation, step := phaseStepFixture(t, PhasePost, tc.stepID, dir)
			command := requirePublishCommand(t, implementation, step)
			testhelper.Diff(t, "command Dir", dir, command.Dir)
			message := strings.Join(command.Args, "\n")
			assertContains(t, message, "Branching orchestrator post phase for OpenShift 5.1")
			assertContains(t, strings.Join(command.Args, " "), "--pr-title "+step.Title)
			if tc.wantNote == "" {
				if strings.Contains(message, "Manual follow-ups") {
					t.Errorf("args = %v, expected no manual follow-up note", command.Args)
				}
				return
			}
			assertContains(t, message, tc.wantNote)
		})
	}
}

func TestPostInventory(t *testing.T) {
	skipRepeated(t)
	const jira, merge, forward, auto, images, bootstrap = "post:jira-validation", "post:merge-blockers-config", "post:fast-forward-config", "post:auto-config-brancher-config", "post:image-mappings", "post:bootstrap"
	const config = "ci-operator/config/openshift/api/openshift-api-release-5.3.yaml"
	const jobs = "ci-operator/jobs/openshift/api/openshift-api-release-5.3-presubmits.yaml"
	const repos = "core-services/release-controller/_repos/ocp-5.3-default.repo"
	const release = "core-services/release-controller/_releases/foo.yaml"
	const ocp, sriov, metallb, ptp, scos = "mapping_origin_5_3", "mapping_origin_sriov-5_3", "mapping_origin_metallb-5_3", "mapping_origin_ptp-5_3", "mapping_origin_scos-5_3"
	const mappings = ocp + " " + sriov + " " + metallb + " " + ptp
	const outside = "changed paths outside the allowlist of step "
	type inventoryCase struct {
		name, id, files, deleted, path, fixture, wantErr string
		applied, badScos                                 bool
	}
	cases := []inventoryCase{
		{name: "Jira complete", id: jira, path: jiraLifecycleConfigPath, fixture: "jira-lifecycle-config-main.yaml", applied: true},
		{name: "Jira before post", id: jira, path: jiraLifecycleConfigPath, fixture: "jira-lifecycle-config-post.yaml"},
		{name: "Jira rejects periodics change", id: jira, files: infraPeriodicsPath, wantErr: outside + jira},
		{name: "merge-blockers complete", id: merge, path: infraPeriodicsPath, fixture: "infra-periodics-post-golden.yaml", applied: true},
		{name: "merge-blockers before post", id: merge, path: infraPeriodicsPath, fixture: "infra-periodics-cut.yaml"},
		{name: "merge-blockers rejects Jira change", id: merge, files: jiraLifecycleConfigPath, wantErr: outside + merge},
		{name: "fast-forward complete", id: forward, path: repoBrancherManifestPath, fixture: "repo-brancher-controller-post-golden.yaml", applied: true},
		{name: "fast-forward before post", id: forward, path: repoBrancherManifestPath, fixture: "repo-brancher-controller-post-cut.yaml"},
		{name: "fast-forward rejects legacy periodic edit", id: forward, files: infraPeriodicsPath, wantErr: outside + forward},
		{name: "fast-forward rejects config changes", id: forward, files: config, wantErr: outside + forward},
		{name: "auto config brancher complete", id: auto, path: infraPeriodicsPath, fixture: "infra-periodics-post-golden.yaml", applied: true},
		{name: "auto config brancher before post", id: auto, path: infraPeriodicsPath, fixture: "infra-periodics-cut.yaml"},
		{name: "mapping inventory complete without optional SCOS", id: images, files: mappings, applied: true},
		{name: "mapping inventory complete with optional SCOS", id: images, files: mappings + " " + scos, applied: true},
		{name: "mapping sections alone", id: images, wantErr: ocp},
		{name: "mapping sections before post", id: images, files: mappings, path: imageMirroringConfigPath, fixture: "image-mirroring-config-cut.yaml", wantErr: "incomplete 5.3 image mappings inventory"},
		{name: "optional SCOS mapping must be a file", id: images, files: mappings, wantErr: scos, badScos: true},
		{name: "mappings rejects release-controller changes", id: images, files: release, wantErr: outside + images},
		{name: "bootstrap complete", id: bootstrap, files: config + " " + jobs + " " + repos, applied: true},
		{name: "bootstrap configs alone leaves mappings blocked", id: bootstrap, files: config, wantErr: "generated jobs"},
		{name: "bootstrap missing configs", id: bootstrap, files: jobs + " " + repos, wantErr: "ci-operator configs"},
		{name: "bootstrap missing jobs", id: bootstrap, files: config + " " + repos, wantErr: "generated jobs"},
		{name: "bootstrap missing RPM repos", id: bootstrap, files: config + " " + jobs, wantErr: "_repos RPM repo files"},
		{name: "bootstrap unprepared", id: bootstrap, wantErr: "missing bootstrap artifacts"},
		{name: "bootstrap rejects releases changes", id: bootstrap, files: release, wantErr: outside + bootstrap},
		{name: "bootstrap rejects old-version deletion", id: bootstrap, deleted: "ci-operator/config/openshift/api/openshift-api-release-5.2.yaml", wantErr: "deleted files not mentioning the next version 5.3"},
	}
	for _, missing := range strings.Fields(mappings) {
		var rest []string
		for _, file := range strings.Fields(mappings) {
			if file != missing {
				rest = append(rest, file)
			}
		}
		cases = append(cases, inventoryCase{name: "missing " + missing, id: images, files: strings.Join(rest, " "), wantErr: missing})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := createReleaseRepo(t)
			if tc.id == images && tc.fixture == "" {
				tc.path, tc.fixture = imageMirroringConfigPath, "image-mirroring-config-post-golden.yaml"
			}
			if tc.fixture != "" {
				writeFixtureFile(t, filepath.Join(dir, tc.path), tc.fixture)
			}
			for _, file := range strings.Fields(tc.files) {
				if strings.HasPrefix(file, "mapping_origin_") {
					file = filepath.Join(filepath.Dir(imageMirroringConfigPath), file)
				}
				writeRepoFile(t, dir, file)
			}
			if tc.deleted != "" {
				deleteTrackedTestFile(t, dir, tc.deleted)
			}
			if tc.badScos {
				requireErrorContains(t, os.Mkdir(filepath.Join(dir, filepath.Dir(imageMirroringConfigPath), scos), 0755), "")
			}
			impl, step := phaseStepFixture(t, PhasePost, tc.id, dir)
			publisher := impl.(PublishStepRunner)
			changes, err := publisher.PendingChanges()
			requireErrorContains(t, err, "")
			requireErrorContains(t, publisher.ValidateChanges(step, changes), tc.wantErr)
			if !tc.badScos {
				assertAlreadyApplied(t, impl, tc.applied)
			}
			if tc.id == bootstrap && tc.files == config {
				dependent := Step{ID: images, Kind: KindPublish, Phase: PhasePost, DependsOn: []string{step.ID}}
				state := stateWith(nil)
				NewGitHubReconciler([]Step{step}, state, nil, map[string]StepRunner{step.ID: impl}).ReconcileMerges()
				NewReconciler([]Step{step, dependent}, state, nil).Reconcile()
				if got := state.Steps[dependent.ID].Status; got != StatusBlocked {
					t.Errorf("partial bootstrap left mappings %s, want Blocked", got)
				}
			}
		})
	}
}

func TestJiraValidationConfigEditor(t *testing.T) {
	for _, tc := range []struct{ name, fixture, golden, next, future, futureTarget string }{
		{name: "the synthetic post-cut fixture adds the two stanzas", fixture: "jira-lifecycle-config-post.yaml", golden: "jira-lifecycle-config-main.yaml", next: "5.2", future: "5.3", futureTarget: "5.4.0"},
		{"the real current-main config adds the 5.4 stanzas after the 5.3 ones", "jira-lifecycle-config-main-cut.yaml", "jira-lifecycle-config-main-post.yaml", "5.3", "5.4", "5.5.0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			editor := jiraValidationConfigEditor{next: tc.next, future: tc.future, futureTarget: tc.futureTarget}
			receipts := assertEditorFixture(t, path, tc.fixture, tc.golden, 36, lineEdit(editor.Edit).apply)
			wantContexts := []string{fmt.Sprintf("default.openshift-%s", tc.future), fmt.Sprintf("default.release-%s", tc.future)}
			if receipts[0].Context != wantContexts[0] || receipts[18].Context != wantContexts[1] {
				t.Errorf("receipt contexts = %q, %q, expected the two stanza contexts", receipts[0].Context, receipts[18].Context)
			}
			if receipts[0].New != fmt.Sprintf("  openshift-%s:", tc.future) || receipts[15].New != fmt.Sprintf("    - %s", tc.futureTarget) || receipts[16].New != fmt.Sprintf("    target_version: %s.0", tc.future) {
				t.Errorf("unexpected stanza receipts: %v", receipts[:18])
			}
		})
	}

	// A nested override elsewhere in the file must not suppress the
	// missing default entry: the existence check is anchored to the
	// default stanza and the exact child indent.
	t.Run("a nested override does not suppress the default insertion", func(t *testing.T) {
		content := "default:\n" +
			"  openshift-5.2:\n    target_version: 5.2.0\n" +
			"  release-5.2:\n    target_version: 5.2.0\n" +
			"other:\n" +
			"  nested:\n" +
			"    openshift-5.3:\n      target_version: 9.9.0\n"
		path := filepath.Join(t.TempDir(), "config.yaml")
		requireErrorContains(t, os.WriteFile(path, []byte(content), 0644), "")
		if _, err := ApplyFileEdits(path, jiraValidationConfigEditor{next: "5.2", future: "5.3", futureTarget: "5.4.0"}.Edit); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		updated := readFile(t, path)
		assertContains(t, updated, "  openshift-5.3:\n", "    target_version: 5.3.0\n")
		if strings.Count(updated, "openshift-5.3:") != 2 {
			t.Errorf("updated config must keep the nested override and add exactly one default entry:\n%s", updated)
		}
		nested := strings.Index(updated, "other:")
		defaults := strings.Index(updated, "openshift-5.3:")
		if nested < defaults {
			t.Errorf("the default entry must be inserted before the other stanza:\n%s", updated)
		}
	})

	// A config without the openshift-{N} anchor fails without touching
	// the file.
	path := filepath.Join(t.TempDir(), "config.yaml")
	before := strings.Replace(fixtureContent(t, "jira-lifecycle-config-post.yaml"), "  openshift-5.2:\n", "  openshift-5.9:\n", 1)
	assertEditRollback(t, path, before, "expected exactly one", lineEdit(jiraValidationConfigEditor{next: "5.2", future: "5.3", futureTarget: "5.4.0"}.Edit).apply)
}

func TestPostPeriodicsFutureEditor(t *testing.T) {
	path := filepath.Join(t.TempDir(), "infra-periodics.yaml")
	writeFixtureFile(t, path, "infra-periodics-post-input.yaml")

	// Each editor bumps exactly one line of its own stanza; the 4.x
	// entries and BOTH legacy fast-forward instances stay byte-for-byte,
	// since the legacy fast-forward periodic is obsolete and no longer
	// maintained by the orchestrator.
	jobs := []string{"periodic-openshift-release-merge-blockers", "periodic-prow-auto-config-brancher"}
	for _, replay := range []bool{false, true} {
		for _, job := range jobs {
			got, err := ApplyFileEdits(path, postPeriodicsFutureEditor{job: job, next: "5.2", future: "5.3"}.Edit)
			requireErrorContains(t, err, "")
			var want []EditReceipt
			if !replay {
				want = []EditReceipt{{File: path, Context: job + " future-release", Old: "      - --future-release=5.2", New: "      - --future-release=5.3"}}
			}
			testhelper.Diff(t, job+" receipts", want, got)
		}
		testhelper.Diff(t, "edited config", fixtureContent(t, "infra-periodics-post-golden.yaml"), readFile(t, path))
	}

	// A stanza whose {N} future-release entry is missing fails without
	// touching the file.
	editor := NewLineEditor(path, fixtureContent(t, "infra-periodics-cut.yaml"))
	stanza, err := editor.JobStanza(`^  name: periodic-openshift-release-merge-blockers$`)
	requireErrorContains(t, err, "")
	requireErrorContains(t, editor.Delete(LineMatcher{Range: stanza, Pattern: `^      - --future-release=5\.2$`, Context: "merge-blockers future-release"}, 1), "")
	assertEditRollback(t, path, editor.Content(), "expected exactly 1", lineEdit(postPeriodicsFutureEditor{job: "periodic-openshift-release-merge-blockers", next: "5.2", future: "5.3"}.Edit).apply)
}

func TestApplyRepoBrancherPostEdits(t *testing.T) {
	t.Run("the post edit appends the future release to both forward families", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "repo-brancher-controller.yaml")
		assertEditorFixture(t, path, "repo-brancher-controller-post-cut.yaml", "repo-brancher-controller-post-golden.yaml", 2, editorVersions{"5.2", "5.3"}.postController)
		// configs_promoting_to and the release_branches section stay
		// untouched; the decoded targets match the current real config.
		config := quotedScalarOf(t, readFile(t, path))
		assertContains(t, config, "configs_promoting_to: \"5.2\"\n")
		assertContains(t, config, "targets:\n    - \"5.2\"\n    - \"5.3\"\n    ignore:", "targets:\n    - \"5.2\"\n    - \"5.3\"\n    only:")
		assertContains(t, config, "release_branches:\n- source: \"5.0\"")
		assertContains(t, config, "targets:\n    - \"4.23\"\n    ignore:")
	})

	t.Run("a manifest without the expected content fails and is not written", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "repo-brancher-controller.yaml")
		// The pre-cut fixture still carries both releases in the target
		// lists, so the post edit cannot find its anchor.
		assertEditRollback(t, path, fixtureContent(t, "repo-brancher-controller.yaml"), "expected exactly 1", editorVersions{"5.2", "5.3"}.postController)
	})
}

func TestImageMappingsConfigEditor(t *testing.T) {
	path := filepath.Join(t.TempDir(), "_config.yaml")
	editor := imageMappingsConfigEditor{next: "5.2", future: "5.3"}
	receipts := assertEditorFixture(t, path, "image-mirroring-config-cut.yaml", "image-mirroring-config-post-golden.yaml", 15, lineEdit(editor.Edit).apply)
	for _, receipt := range receipts {
		if strings.Contains(receipt.New, "latest") {
			t.Errorf("receipt %v introduces a latest tag", receipt)
		}
	}
	updated := readFile(t, path)
	for _, key := range []string{`"5.3":`, `"sriov-5.3":`, `"metallb-5.3":`, `"ptp-5.3":`, `"scos-5.3":`} {
		assertContains(t, updated, "  "+key+"\n")
	}

	// A config without the {N} anchor family fails without touching the
	// file.
	lineEditor := NewLineEditor(path, fixtureContent(t, "image-mirroring-config-cut.yaml"))
	for i, line := range lineEditor.lines {
		if line == `  "metallb-5.2":` {
			lineEditor.lines = append(lineEditor.lines[:i], lineEditor.lines[i+4:]...)
			break
		}
	}
	assertEditRollback(t, path, lineEditor.Content(), `no "metallb-5.2" image family`, lineEdit(editor.Edit).apply)
}

// readyIDs renders the IDs of the given steps.
func readyIDs(steps []Step) []string {
	var ids []string
	for _, step := range steps {
		ids = append(ids, step.ID)
	}
	return ids
}
