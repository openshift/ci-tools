package branchingorchestrator

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/openshift/ci-tools/pkg/testhelper"
)

// writeFixtureFile writes a base or reconstructed fixture, creating parent directories.
func writeFixtureFile(t *testing.T, path, name string) {
	t.Helper()
	requireErrorContains(t, os.MkdirAll(filepath.Dir(path), 0755), "")
	requireErrorContains(t, os.WriteFile(path, []byte(fixtureContent(t, name)), 0644), "")
}

// quotedScalarOf extracts the controller manifest's embedded config with the YAML library.
func quotedScalarOf(t *testing.T, manifest string) string {
	t.Helper()
	var parsed struct {
		Data map[string]string `json:"data"`
	}
	requireErrorContains(t, yaml.Unmarshal([]byte(firstYAMLDocument(manifest)), &parsed), "")
	return parsed.Data["config.yaml"]
}

func TestLineEditor(t *testing.T) {
	const path = "/repo/file.yaml"
	const content = "a: 1\nb: 2\nc: 3\n"
	const images = "  \"5.1\":\n  - \"5.1\"\n  - latest\n  \"5.2\":\n  - \"5.2\"\n  - \"5.2.0\"\n"
	for _, tc := range []struct {
		name, input, want, wantErr string
		matcher                    LineMatcher
		count                      int
		replace                    LineTransform
		insertLatest, rerun        bool
		receipts                   []EditReceipt
	}{
		{name: "replace one line", input: content, want: "a: 11\nb: 2\nc: 3\n", matcher: LineMatcher{Pattern: `^a: 1$`}, count: 1, replace: lineReplacer{"1", "11"}.transform, receipts: []EditReceipt{{File: path, Old: "a: 1", New: "a: 11"}}},
		{name: "empty replacement deletes the line", input: "a: 1\nb: 2\n", want: "b: 2\n", matcher: LineMatcher{Pattern: `^a:`}, count: 1, replace: lineReplacer{"a: 1", ""}.transform, receipts: []EditReceipt{{File: path, Old: "a: 1"}}},
		{name: "empty replacements delete adjacent lines", input: "a\na\nb\n", want: "b\n", matcher: LineMatcher{Pattern: `^a$`}, count: 2, replace: lineReplacer{"a", ""}.transform, receipts: []EditReceipt{{File: path, Old: "a"}, {File: path, Old: "a"}}},
		{name: "replace every match", input: content, want: "a: 91\nb: 92\nc: 93\n", matcher: LineMatcher{Pattern: `: [0-9]+$`}, count: 3, replace: lineReplacer{": ", ": 9"}.transform, receipts: []EditReceipt{{File: path, Old: "a: 1", New: "a: 91"}, {File: path, Old: "b: 2", New: "b: 92"}, {File: path, Old: "c: 3", New: "c: 93"}}},
		{name: "range bounds", input: content, want: "a: 1\nb: 2\nc: 9\n", matcher: LineMatcher{Range: LineRange{From: 2, To: 3}, Pattern: `: [0-9]+$`}, count: 1, replace: lineReplacer{"3", "9"}.transform, receipts: []EditReceipt{{File: path, Old: "c: 3", New: "c: 9"}}},
		{name: "count mismatch changes nothing", input: content, want: content, matcher: LineMatcher{Pattern: `^a: 1$`}, count: 2, replace: lineReplacer{"1", "11"}.transform, wantErr: `1 lines match "^a: 1$", expected exactly 2`},
		{name: "no match gives a diff-style error", input: content, want: content, matcher: LineMatcher{Pattern: `^missing: true$`}, count: 1, replace: lineReplacer{"1", "11"}.transform, wantErr: "(no matching lines)"},
		{name: "ambiguous replacement is all-or-nothing", input: content, want: content, matcher: LineMatcher{Pattern: `^[bc]:`}, count: 1, replace: strings.ToUpper, wantErr: `2 lines match "^[bc]:", expected exactly 1`},
		{name: "contextual receipts and idempotent rerun", input: "a: 1\nb: 2\nc: 2\n", want: "a: 1\nb: 9\nc: 9\n", matcher: LineMatcher{Pattern: `^([bc]): (2|9)$`, Context: "b/c stanza"}, count: 2, replace: lineReplacer{"2", "9"}.transform, rerun: true, receipts: []EditReceipt{{File: path, Context: "b/c stanza", Old: "b: 2", New: "b: 9"}, {File: path, Context: "b/c stanza", Old: "c: 2", New: "c: 9"}}},
		{name: "delete and insert move latest between stanzas", input: images, want: "  \"5.1\":\n  - \"5.1\"\n  \"5.2\":\n  - \"5.2\"\n  - \"5.2.0\"\n  - latest\n", matcher: LineMatcher{Range: LineRange{From: 1, To: 3}, Pattern: `^  - latest$`, Context: `images."5.1"`}, count: 1, insertLatest: true, receipts: []EditReceipt{{File: path, Context: `images."5.1"`, Old: "  - latest"}, {File: path, Context: `images."5.2"`, New: "  - latest"}}},
		{name: "delete count mismatch changes nothing", input: "a\nb\n", want: "a\nb\n", matcher: LineMatcher{Pattern: `^a$`}, count: 2, wantErr: "expected exactly 2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			editor := NewLineEditor(path, tc.input)
			if tc.replace != nil {
				requireErrorContains(t, editor.Replace(tc.matcher, tc.count, tc.replace), tc.wantErr)
			} else {
				requireErrorContains(t, editor.Delete(tc.matcher, tc.count), tc.wantErr)
			}
			if tc.insertLatest {
				editor.InsertAt(5, `images."5.2"`, []string{"  - latest"})
			}
			assertLineEdit(t, editor, tc.want, tc.receipts)
			if tc.rerun {
				requireErrorContains(t, editor.Replace(tc.matcher, tc.count, tc.replace), "")
				assertLineEdit(t, editor, tc.want, tc.receipts)
			}
		})
	}
}

// assertLineEdit compares both in-memory output and edit receipts.
func assertLineEdit(t *testing.T, editor *LineEditor, want string, receipts []EditReceipt) {
	t.Helper()
	testhelper.Diff(t, "content", want, editor.Content())
	testhelper.Diff(t, "receipts", receipts, editor.Receipts())
}

func TestJobStanza(t *testing.T) {
	const spec = "  spec:\n    containers:\n    - args:\n      - --future-release=5.1\n"
	const before = "periodics:\n- agent: kubernetes\n  name: periodic-first\n" + spec
	const after = "- annotations:\n    description: sibling\n  name: periodic-second-sibling\n" + spec
	const target = `^  name: periodic-second$`
	for _, tc := range []struct {
		name, header, sibling, pattern, wantErr string
		want                                    LineRange
	}{
		{"interval first", "- interval: 1h\n  name: periodic-second\n", after, target, "", LineRange{7, 13}},
		{"name-first target", "- name: periodic-second\n  interval: 1h\n", after, target, "", LineRange{7, 13}},
		{"name-first sibling boundary", "- interval: 1h\n  name: periodic-second\n", "- name: periodic-second-sibling\n  interval: 1h\n" + spec, target, "", LineRange{7, 13}},
		{"missing job", "", after, `^  name: periodic-missing$`, "0 lines match", LineRange{}},
		{"ambiguous job", "", after, `^  name: periodic-(first|second-sibling)$`, "2 lines match", LineRange{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			middle := tc.header
			if middle != "" {
				middle += spec
			}
			editor := NewLineEditor("/repo/jobs.yaml", before+middle+tc.sibling)
			got, err := editor.JobStanza(tc.pattern)
			requireErrorContains(t, err, tc.wantErr)
			testhelper.Diff(t, "job stanza", tc.want, got)
			if tc.wantErr == "" {
				requireErrorContains(t, (postPeriodicsFutureEditor{job: "periodic-second", next: "5.1", future: "5.2"}).Edit(editor), "")
				want := before + strings.Replace(middle, "5.1", "5.2", 1) + tc.sibling
				testhelper.Diff(t, "content", want, editor.Content())
			}
		})
	}
}

func TestChildStanza(t *testing.T) {
	for _, tc := range []struct {
		name, content, wantErr string
		want                   LineRange
	}{
		{"contiguous map", "default:\n  main:\n    target: 5.2\n  master:\n    target: 5.1\n", "", LineRange{2, 3}},
		{"whitespace and unindented comments are not boundaries", "default:\n  \n# Main branch settings\n  main:\n   \n# Work on 5.2\n    target: 5.2\n  master:\n    target: 5.1\n", "", LineRange{4, 7}},
		{"ambiguous child", "default:\n  main:\n  main:\n", "expected exactly one", LineRange{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NewLineEditor("/repo/config.yaml", tc.content).ChildStanza(`^default:$`, `^  main:$`)
			requireErrorContains(t, err, tc.wantErr)
			testhelper.Diff(t, "child stanza", tc.want, got)
		})
	}
}

func TestDecodeQuotedScalar(t *testing.T) {
	manifest := fixtureContent(t, "repo-brancher-controller-post-cut.yaml")
	_, scalar, ok := strings.Cut(manifest, `config.yaml: `)
	if !ok {
		t.Fatal("fixture has no config.yaml scalar")
	}
	for _, tc := range []struct{ name, input, want, wantErr, escaped string }{
		{"wrapped manifest agrees with YAML library", scalar, quotedScalarOf(t, manifest), "", ""},
		{"not a quoted scalar", "config", "", "no double-quoted scalar", ""},
		{"unterminated", `"abc`, "", "unterminated double-quoted scalar", ""},
		{"unsupported escape", `"a\q"`, "", "unsupported escape", ""},
		{name: "quotes, newline and backslash", want: "a \"quoted\"\nvalue\\", escaped: `a \"quoted\"\nvalue\\`},
		{name: "tab round-trip", want: "a\tb", escaped: `a\tb`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := tc.input
			if tc.escaped != "" {
				escaped := escapeQuotedScalar(tc.want)
				testhelper.Diff(t, "encoded scalar", tc.escaped, escaped)
				input = `"` + escaped + `"`
			}
			got, _, err := decodeQuotedScalar(input)
			requireErrorContains(t, err, tc.wantErr)
			testhelper.Diff(t, "decoded scalar", tc.want, got)
		})
	}
}

func TestApplyEmbeddedScalarEdits(t *testing.T) {
	const head = "data:\n  config.yaml: "
	const manifest = head + `"version: old\nrelease_branches:\n  version: hidden\n"` + "\n"
	const updated = head + `"version: new\nrelease_branches:\n  version: hidden\n"` + "\n"
	const bound = "release_branches:"
	edit := embeddedScalarEdit{"version: old", "version: new", 1, bound, "version"}
	for _, tc := range []struct {
		name, input string
		edit        embeddedScalarEdit
		wantErr     string
	}{
		{"already applied is a no-op", updated, edit, ""},
		{"unexpected occurrence count", manifest, embeddedScalarEdit{"version: missing", "version: new", 1, bound, "version"}, `0 occurrences of "version: missing" before "release_branches:", expected exactly 1`},
		{"occurrences after the bound are not counted", manifest, embeddedScalarEdit{"version: hidden", "version: new", 1, bound, "version"}, "expected exactly 1"},
		{"missing stanza boundary", strings.Replace(manifest, bound, "other:", 1), edit, `no "release_branches:" stanza boundary`},
		{"multiple scalar prefixes are ambiguous", manifest + "---\n" + manifest, edit, "2 occurrences of the embedded scalar prefix"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, receipts, err := applyEmbeddedScalarEdits("/repo/controller.yaml", tc.input, `config.yaml: `, []embeddedScalarEdit{tc.edit})
			requireErrorContains(t, err, tc.wantErr)
			want := tc.input
			if tc.wantErr != "" {
				want = ""
			}
			if got != want || len(receipts) != 0 {
				t.Errorf("content = %q, receipts = %v; want %q and no receipts", got, receipts, want)
			}
		})
	}
}

// uppercaseConfig applies one idempotent line rewrite.
func uppercaseConfig(editor *LineEditor) error {
	return editor.Replace(LineMatcher{Pattern: `(?i)^a: .*$`}, 1, strings.ToUpper)
}

// breakConfig inserts a tab-indented line that fails YAML validation.
func breakConfig(editor *LineEditor) error {
	editor.InsertAt(0, "", []string{"\tbroken: yes"})
	return nil
}

// failAfterEditing mutates the in-memory file before a subsequent edit fails.
func failAfterEditing(editor *LineEditor) error {
	editor.InsertAt(0, "", []string{"inserted: yes"})
	return editor.Delete(LineMatcher{Pattern: `^missing:`}, 1)
}

func TestApplyFileEdits(t *testing.T) {
	for _, tc := range []struct {
		name, input, want, wantErr string
		edit                       func(*LineEditor) error
		changed                    bool
	}{
		{"valid edits are written with a receipt", "a: b\n", "A: B\n", "", uppercaseConfig, true},
		{"idempotent rerun has no receipts", "A: B\n", "A: B\n", "", uppercaseConfig, false},
		{"invalid YAML is not written", "a: b\n", "a: b\n", "does not parse as YAML", breakConfig, false},
		{"multi-edit is all-or-nothing", "a: b\n", "a: b\n", "expected exactly 1", failAfterEditing, false},
		{"missing file fails", "", "", "failed to read", uppercaseConfig, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if tc.input != "" {
				requireErrorContains(t, os.WriteFile(path, []byte(tc.input), 0644), "")
			}
			receipts, err := ApplyFileEdits(path, tc.edit)
			requireErrorContains(t, err, tc.wantErr)
			var want []EditReceipt
			if tc.changed {
				want = []EditReceipt{{File: path, Old: "a: b", New: "A: B"}}
			}
			testhelper.Diff(t, "receipts", want, receipts)
			if tc.input != "" && readFile(t, path) != tc.want {
				t.Errorf("file does not contain %q", tc.want)
			}
		})
	}
}

func TestEditReceiptString(t *testing.T) {
	for _, tc := range []struct {
		name    string
		receipt EditReceipt
		want    string
	}{
		{"with context", EditReceipt{File: "/repo/config.yaml", Context: "main/master target_version", Old: "target_version: 5.1.0", New: "target_version: 5.2.0"}, `edited /repo/config.yaml [main/master target_version]: "target_version: 5.1.0" -> "target_version: 5.2.0"`},
		{"no context", EditReceipt{File: "/repo/config.yaml", Old: "a", New: "b"}, `edited /repo/config.yaml: "a" -> "b"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.receipt.String(); got != tc.want {
				t.Errorf("String() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestFirstYAMLDocument(t *testing.T) {
	for _, tc := range []struct{ name, input, want string }{
		{"multiple documents", "a: 1\n---\nb: 2\n", "a: 1"},
		{"single document", "a: 1\n", "a: 1\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testhelper.Diff(t, "first document", tc.want, firstYAMLDocument(tc.input))
		})
	}
}

func TestFindAll(t *testing.T) {
	for _, tc := range []struct {
		name, input, needle string
		want                []int
	}{
		{"repeated substring", "aXbXcXd", "X", []int{1, 3, 5}},
		{"no matches", "abc", "z", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testhelper.Diff(t, "indexes", tc.want, findAll(tc.input, tc.needle))
		})
	}
}
