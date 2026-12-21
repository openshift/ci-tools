package branchingorchestrator

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
)

// fixtureSplice replaces complete physical lines, including their terminators.
// Insertions replace a nonempty anchor with the anchor and the inserted text.
type fixtureSplice struct {
	line          int // one-based position in the kept base
	before, after string
}

// fixtureVariant describes a historical excerpt reconstructed from a kept base.
type fixtureVariant struct {
	name, base, sha256 string
	lines              int
	splices            []fixtureSplice
}

// fixtureContent returns the complete fixture bytes, verifying any reconstruction
// against the historical excerpt before the caller can use it.
func fixtureContent(t *testing.T, name string) string {
	t.Helper()
	for _, variant := range fixtureVariants() {
		if name == variant.name {
			return reconstructFixture(t, variant)
		}
	}
	return readFixtureBase(t, name)
}

// readFixtureBase reads an intact fixture directly from testdata.
func readFixtureBase(t *testing.T, name string) string {
	t.Helper()
	content, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("failed to read the %s fixture: %v", name, err)
	}
	return string(content)
}

// reconstructFixture applies nonoverlapping edits in descending base position
// order and checks the full bytes and newline count against the pinned excerpt.
func reconstructFixture(t *testing.T, variant fixtureVariant) string {
	t.Helper()
	lines := slices.Collect(strings.Lines(readFixtureBase(t, variant.base)))
	edits := slices.Clone(variant.splices)
	sort.Slice(edits, func(i, j int) bool { return edits[i].line > edits[j].line })
	limit := len(lines)
	for _, edit := range edits {
		start := edit.line - 1
		before := slices.Collect(strings.Lines(edit.before))
		end := start + len(before)
		if start < 0 || len(before) == 0 || end > limit {
			t.Fatalf("fixture %s: invalid or overlapping splice at %s:%d", variant.name, variant.base, edit.line)
		}
		if got := lines[start:end]; !slices.Equal(got, before) {
			t.Fatalf("fixture %s: unexpected bytes at %s:%d: want %q, got %q", variant.name, variant.base, edit.line, edit.before, strings.Join(got, ""))
		}
		lines = slices.Replace(lines, start, end, slices.Collect(strings.Lines(edit.after))...)
		limit = start
	}
	content := strings.Join(lines, "")
	if hash, count := fmt.Sprintf("%x", sha256.Sum256([]byte(content))), strings.Count(content, "\n"); hash != variant.sha256 || count != variant.lines {
		t.Fatalf("fixture %s: want SHA-256 %s (%d lines), got %s (%d lines)", variant.name, variant.sha256, variant.lines, hash, count)
	}
	return content
}

// TestFixtureSnapshots verifies every pinned reconstruction independently of its callers.
func TestFixtureSnapshots(t *testing.T) {
	for _, variant := range fixtureVariants() {
		t.Run(variant.name, func(t *testing.T) {
			reconstructFixture(t, variant)
		})
	}
}

// fixtureVariants records literal edits and pins from byte-preserving excerpts
// of the original fixtures at 7ba36ea0a.
func fixtureVariants() []fixtureVariant {
	const jiraPostBase = "jira-lifecycle-config-post.yaml"
	const validationStanza = `  %s-%s:
    dependent_bug_states:
    - status: MODIFIED
    - status: ON_QA
    - status: VERIFIED
    - status: RELEASE PENDING
    - resolution: ERRATA
      status: CLOSED
    - resolution: CURRENT RELEASE
      status: CLOSED
    - resolution: DONE
      status: CLOSED
    - resolution: DONE-ERRATA
      status: CLOSED
    dependent_bug_target_versions:
    - %s.0
    target_version: %s.0
    validate_by_default: true
`
	openshift53 := fmt.Sprintf(validationStanza, "openshift", "5.3", "5.4", "5.3")
	openshift54 := fmt.Sprintf(validationStanza, "openshift", "5.4", "5.5", "5.4")
	release53 := fmt.Sprintf(validationStanza, "release", "5.3", "5.4", "5.3")
	release54 := fmt.Sprintf(validationStanza, "release", "5.4", "5.5", "5.4")
	const openshiftAnchor = "  release-4.6:\n"
	const releaseAnchor = "orgs:\n"
	jiraOpenshift := fixtureSplice{146, openshiftAnchor, openshift53 + openshiftAnchor}
	jiraRelease := fixtureSplice{212, releaseAnchor, release53 + releaseAnchor}
	jiraMainTarget := fixtureSplice{56, "    target_version: 5.2.0\n", "    target_version: 5.3.0\n"}
	jiraReleaseTarget := fixtureSplice{75, "    target_version: 5.2.0\n", "    target_version: 5.3.0\n"}

	const controllerBase = "repo-brancher-controller.yaml"
	const releaseTargets = `    \ family: release\n    targets:\n    - \"5.1\"\n    - \"5.2\"\n    ignore:\n \` + "\n"
	const openshiftTargets = `    \  - family: openshift\n    targets:\n    - \"5.1\"\n    - \"5.2\"\n    only:\n\` + "\n"
	controllerDefault := fixtureSplice{10,
		`  config.yaml: "default_branch:\n  configs_promoting_to: \"5.1\"\n  forward:\n  -\` + "\n",
		`  config.yaml: "default_branch:\n  configs_promoting_to: \"5.2\"\n  forward:\n  -\` + "\n",
	}

	const periodicsBase = "infra-periodics.yaml"
	const current51 = "      - --current-release=5.1\n"
	const current52 = "      - --current-release=5.2\n"
	const future52 = "      - --future-release=5.2\n"
	const future53 = "      - --future-release=5.3\n"
	periodicsRef := fixtureSplice{11, "  - base_ref: openshift-5.1\n", "  - base_ref: openshift-5.2\n"}
	periodicsCurrent := fixtureSplice{30, current51, current52}
	periodicsApprove := fixtureSplice{32, "      - --self-approve=true\n", "      - --self-approve=false\n"}
	periodicsBlockers := fixtureSplice{106, current51, current52}
	// The post input already has this legacy fast-forward update. Neither post editor should touch it.
	periodicsFastForward := fixtureSplice{53, current51, current52}

	const mirrorBase = "image-mirroring-config.yaml"
	const latest = "  - latest\n"
	const ocp52 = "  \"5.2\":\n  - \"5.2\"\n  - \"5.2.0\"\n"
	const sriov52 = "  \"sriov-5.2\":\n  - \"5.2\"\n  - \"5.2.0\"\n"
	const metallb52 = "  \"metallb-5.2\":\n  - \"5.2\"\n  - \"5.2.0\"\n"
	const ptp52 = "  \"ptp-5.2\":\n  - \"5.2\"\n  - \"5.2.0\"\n"
	const scos52 = "  \"scos-5.2\":\n  - \"5.2\"\n  - \"5.2.0\"\n"
	mirrorCut := []fixtureSplice{
		{15, latest + ocp52, ocp52 + latest},
		{31, latest + sriov52, sriov52 + latest},
		{41, latest + metallb52, metallb52 + latest},
		{51, latest + ptp52, ptp52 + latest},
	}

	return []fixtureVariant{
		{"jira-lifecycle-config-main.yaml", jiraPostBase, "6bd1b009cab06b6dbf82e2d2b8fde0fc1bc6178a5719a8f2a959ce29b83b2980", 339, []fixtureSplice{jiraOpenshift, jiraRelease}},
		{"jira-lifecycle-config-main-cut.yaml", jiraPostBase, "378a32357c4d6c19bb34c3c821284642fdea774cc1536a77f785e861caa8307f", 339, []fixtureSplice{jiraOpenshift, jiraRelease, jiraMainTarget, jiraReleaseTarget}},
		{"jira-lifecycle-config-main-post.yaml", jiraPostBase, "680baf760ba3f0a32afca4b229fafea7be304db1689eaab6bfea6a29476830bd", 375, []fixtureSplice{
			{146, openshiftAnchor, openshift53 + openshift54 + openshiftAnchor},
			{212, releaseAnchor, release53 + release54 + releaseAnchor},
			jiraMainTarget, jiraReleaseTarget,
		}},
		{"jira-lifecycle-config-cut.yaml", "jira-lifecycle-config.yaml", "055af05b8fc849c596963e90a13bc450898f39c60306b4133ad1ae2dd5ab18d1", 115, []fixtureSplice{
			{56, "    target_version: 5.1.0\n", "    target_version: 5.2.0\n"},
			{75, "    target_version: 5.1.0\n", "    target_version: 5.2.0\n"},
		}},
		{"repo-brancher-controller-post-cut.yaml", controllerBase, "5f3ae48589c9ba4a10ea60bb41f25d896697b556f169c21ac3de02bbd64aca48", 45, []fixtureSplice{
			controllerDefault,
			{11, releaseTargets, `    \ family: release\n    targets:\n    - \"5.2\"\n    ignore:\n \` + "\n"},
			{14, openshiftTargets, `    \  - family: openshift\n    targets:\n    - \"5.2\"\n    only:\n\` + "\n"},
		}},
		{"repo-brancher-controller-post-golden.yaml", controllerBase, "403a747b97c027b0606cd7ca7b62f759abdcf75144e48c6d6d0de359c8ae33b4", 45, []fixtureSplice{
			controllerDefault,
			{11, releaseTargets, `    \ family: release\n    targets:\n    - \"5.2\"\n    - \"5.3\"\n    ignore:\n \` + "\n"},
			{14, openshiftTargets, `    \  - family: openshift\n    targets:\n    - \"5.2\"\n    - \"5.3\"\n    only:\n\` + "\n"},
		}},
		{"infra-periodics-cut.yaml", periodicsBase, "40aa217c142b67f4e1758c9afbbf2961a1be35c49f7172fbb7e3f92287cbb6e1", 110, []fixtureSplice{periodicsRef, periodicsCurrent, periodicsApprove, periodicsBlockers}},
		{"infra-periodics-post-golden.yaml", periodicsBase, "e3d1c4ee8725ef529aca4e2a33e4b87f0da85740d119c29054fe2acb72c97703", 110, []fixtureSplice{
			periodicsRef, periodicsCurrent, periodicsApprove, periodicsBlockers, periodicsFastForward,
			{31, future52, future53}, {108, future52, future53},
		}},
		// This pin is for the old writePostPeriodicsFixture output, not a historical file.
		{"infra-periodics-post-input.yaml", periodicsBase, "e9d6166429ed233fd47a68b6e13f387d348c1e0749f75be7d70f6e58d29d129c", 110, []fixtureSplice{periodicsRef, periodicsCurrent, periodicsApprove, periodicsBlockers, periodicsFastForward}},
		{"image-mirroring-config-cut.yaml", mirrorBase, "6d0ad34ba8b991cbfa72ae415c349df8fa017a4d7ff5df7f7bc8887853d738b6", 64, mirrorCut},
		{"image-mirroring-config-cut-include-scos.yaml", mirrorBase, "5bb39512f8d205a55aae3dfbab70d0ed8a6250dfc8d14e08405dc42a84461683", 64, append(mirrorCut, fixtureSplice{61, latest + scos52, scos52 + latest})},
		{"image-mirroring-config-post-golden.yaml", mirrorBase, "3c79265ff088dad7bbf5c8f2ce15cc7daf44682bda7a73ecc63e547fa88d4997", 79, []fixtureSplice{
			{15, latest + ocp52, ocp52 + latest + "  \"5.3\":\n  - \"5.3\"\n  - \"5.3.0\"\n"},
			{31, latest + sriov52, sriov52 + latest + "  \"sriov-5.3\":\n  - \"5.3\"\n  - \"5.3.0\"\n"},
			{41, latest + metallb52, metallb52 + latest + "  \"metallb-5.3\":\n  - \"5.3\"\n  - \"5.3.0\"\n"},
			{51, latest + ptp52, ptp52 + latest + "  \"ptp-5.3\":\n  - \"5.3\"\n  - \"5.3.0\"\n"},
			{62, scos52, scos52 + "  \"scos-5.3\":\n  - \"5.3\"\n  - \"5.3.0\"\n"},
		}},
	}
}
