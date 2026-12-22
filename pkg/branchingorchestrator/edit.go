package branchingorchestrator

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"sigs.k8s.io/yaml"
)

// EditReceipt records one applied surgical edit: the file, a context
// identifying the edited spot and the old and new text.
type EditReceipt struct {
	// File is the path of the edited file.
	File string `json:"file"`
	// Context identifies the edited spot, e.g. the job stanza or the
	// image family.
	Context string `json:"context,omitempty"`
	// Old is the text before the edit; empty for a pure insertion.
	Old string `json:"old,omitempty"`
	// New is the text after the edit; empty for a pure deletion.
	New string `json:"new,omitempty"`
}

// String renders the receipt as one line for the durable state.
func (r EditReceipt) String() string {
	context := r.Context
	if context != "" {
		context = fmt.Sprintf(" [%s]", context)
	}
	return fmt.Sprintf("edited %s%s: %q -> %q", r.File, context, r.Old, r.New)
}

// fileEdit describes an atomic file operation and its prerequisite path,
// relative to the release repo root.
type fileEdit struct {
	path  string
	apply func(string) ([]EditReceipt, error)
}

// applyFile records this edit directly in the step's receipts as soon as
// its file operation succeeds.
func (e fileEdit) applyFile(repo string, record *StepRecord) error {
	path := filepath.Join(repo, e.path)
	receipts, err := e.apply(path)
	if err != nil {
		return fmt.Errorf("edit failed for %s: %w", path, err)
	}
	for _, receipt := range receipts {
		record.Receipts = append(record.Receipts, receipt.String())
	}
	return nil
}

// LineEditor applies line-oriented surgical edits to the content of one
// file. It never round-trips the content through a YAML serializer, so
// hand-maintained files keep their exact formatting outside the edited
// lines. Edits are all-or-nothing: they are applied to an in-memory copy
// and the caller writes the result back only after every edit succeeded.
type LineEditor struct {
	path     string
	lines    []string
	receipts []EditReceipt
}

// NewLineEditor returns an editor for the content of the file at path.
func NewLineEditor(path, content string) *LineEditor {
	return &LineEditor{path: path, lines: strings.Split(content, "\n")}
}

// Content returns the current content with all applied edits.
func (e *LineEditor) Content() string {
	return strings.Join(e.lines, "\n")
}

// Receipts returns the receipts of the applied edits, in order.
func (e *LineEditor) Receipts() []EditReceipt {
	return e.receipts
}

// LineRange is a half-open range of line indexes, [From, To); a negative
// or zero To selects the whole content.
type LineRange struct {
	// From is the first line index of the range.
	From int
	// To is the line index one past the last line of the range; zero or
	// negative means unbounded.
	To int
}

// LineMatcher selects the lines an edit applies to: those within Range
// matching the regular expression Pattern.
type LineMatcher struct {
	// Range bounds the search; a negative From or To means unbounded.
	Range LineRange
	// Pattern is a regular expression matched against each line.
	Pattern string
	// Context identifies the edited spot in the receipts.
	Context string
}

// LineTransform rewrites one matched line; an empty result deletes it.
type LineTransform func(line string) string

// FindLine returns the index of the single line matching pattern; it
// errors when the line is missing or ambiguous.
func (e *LineEditor) FindLine(pattern string) (int, error) {
	matches := e.Matching(pattern)
	if len(matches) != 1 {
		return -1, fmt.Errorf("%s: %d lines match %q, expected exactly one", e.path, len(matches), pattern)
	}
	return matches[0], nil
}

// Matching returns the indexes of all lines matching pattern, in order.
func (e *LineEditor) Matching(pattern string) []int {
	matcher := regexp.MustCompile(pattern)
	var matches []int
	for i, line := range e.lines {
		if matcher.MatchString(line) {
			matches = append(matches, i)
		}
	}
	return matches
}

// JobStanza returns the line range of the job stanza whose name line
// matches namePattern, treating a leading list marker on the name line as
// indentation. The range starts at the job's leading list item and ends
// at the next job or the end of the content. Bounding
// edits this way keeps sibling jobs, e.g. a *-5.0-to-4.23 instance of the
// same job, and neighboring jobs untouched.
func (e *LineEditor) JobStanza(namePattern string) (LineRange, error) {
	matcher := regexp.MustCompile(namePattern)
	var matches []int
	jobIndent := 0
	for i, line := range e.lines {
		indent := indentOf(line)
		itemIndent := max(0, indent-2)
		matched := matcher.MatchString(line)
		if strings.HasPrefix(line[indent:], "- name:") {
			matched = matched || matcher.MatchString(line[:indent]+"  "+line[indent+2:])
			itemIndent = indent
		}
		if matched {
			matches = append(matches, i)
			jobIndent = itemIndent
		}
	}
	if len(matches) != 1 {
		return LineRange{}, fmt.Errorf("%s: %d lines match %q, expected exactly one", e.path, len(matches), namePattern)
	}
	target := matches[0]
	jobStarts := e.Matching(`^` + strings.Repeat(" ", jobIndent) + `- [^\s:]+:(?:\s|$)`)
	from, to := 0, len(e.lines)
	for _, index := range jobStarts {
		if index > target {
			to = index
			break
		}
		from = index
	}
	return LineRange{From: from, To: to}, nil
}

// indentOf returns the number of leading spaces of line.
func indentOf(line string) int {
	return len(line) - len(strings.TrimLeft(line, " "))
}

// ChildStanza returns the line range of the child map entry whose key line
// matches keyPattern inside the map stanza introduced by parentPattern,
// e.g. the `main:` entry of the top-level `default:` map: from the line
// after the key up to the next key line at the child's or a shallower
// indent level, i.e. the next sibling or the end of the parent map. The
// key must appear exactly once inside the parent stanza, so bounding edits
// this way keeps same-named entries of other stanzas and sibling entries
// untouched.
func (e *LineEditor) ChildStanza(parentPattern, keyPattern string) (LineRange, error) {
	parent, err := e.FindLine(parentPattern)
	if err != nil {
		return LineRange{}, err
	}
	parentIndent := indentOf(e.lines[parent])
	parentEnd := len(e.lines)
	for i := parent + 1; i < len(e.lines); i++ {
		if trimmed := strings.TrimSpace(e.lines[i]); trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if indentOf(e.lines[i]) <= parentIndent {
			parentEnd = i
			break
		}
	}
	keys := e.matchingLines(LineMatcher{Range: LineRange{From: parent + 1, To: parentEnd}, Pattern: keyPattern})
	if len(keys) != 1 {
		return LineRange{}, fmt.Errorf("%s: %d lines match %q inside the stanza introduced by %q, expected exactly one:\n%s", e.path, len(keys), keyPattern, parentPattern, e.renderLines(keys))
	}
	key := keys[0]
	keyIndent := indentOf(e.lines[key])
	to := parentEnd
	for i := key + 1; i < parentEnd; i++ {
		if trimmed := strings.TrimSpace(e.lines[i]); trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if indentOf(e.lines[i]) <= keyIndent {
			to = i
			break
		}
	}
	return LineRange{From: key + 1, To: to}, nil
}

// Replace rewrites every line matched by matcher with the result of
// transform. The number of matched lines must equal expected exactly,
// otherwise the edit fails with the matched lines and nothing changes.
// Empty results delete the matched line. Other unchanged lines produce no receipt.
func (e *LineEditor) Replace(matcher LineMatcher, expected int, transform LineTransform) error {
	matches := e.matchingLines(matcher)
	if len(matches) != expected {
		return fmt.Errorf("%s: %d lines match %q, expected exactly %d:\n%s", e.path, len(matches), matcher.Pattern, expected, e.renderLines(matches))
	}
	removed := 0
	for _, index := range matches {
		index -= removed
		updated := transform(e.lines[index])
		if updated != "" && updated == e.lines[index] {
			continue
		}
		e.receipts = append(e.receipts, EditReceipt{File: e.path, Context: matcher.Context, Old: e.lines[index], New: updated})
		if updated == "" {
			e.lines = append(e.lines[:index], e.lines[index+1:]...)
			removed++
			continue
		}
		e.lines[index] = updated
	}
	return nil
}

// Delete removes every line matched by matcher. The number of matched
// lines must equal expected exactly, otherwise nothing changes.
func (e *LineEditor) Delete(matcher LineMatcher, expected int) error {
	matches := e.matchingLines(matcher)
	if len(matches) != expected {
		return fmt.Errorf("%s: %d lines match %q, expected exactly %d:\n%s", e.path, len(matches), matcher.Pattern, expected, e.renderLines(matches))
	}
	for i := len(matches) - 1; i >= 0; i-- {
		index := matches[i]
		e.receipts = append(e.receipts, EditReceipt{File: e.path, Context: matcher.Context, Old: e.lines[index]})
		e.lines = append(e.lines[:index], e.lines[index+1:]...)
	}
	return nil
}

// InsertAt inserts lines at the given index, recording a receipt per
// inserted line with the given context.
func (e *LineEditor) InsertAt(index int, context string, lines []string) {
	updated := append([]string{}, e.lines[:index]...)
	updated = append(updated, lines...)
	updated = append(updated, e.lines[index:]...)
	e.lines = updated
	for _, line := range lines {
		e.receipts = append(e.receipts, EditReceipt{File: e.path, Context: context, New: line})
	}
}

// matchingLines returns the indexes of the lines matching the matcher,
// honoring its range bounds.
func (e *LineEditor) matchingLines(matcher LineMatcher) []int {
	from, to := matcher.Range.From, matcher.Range.To
	if from < 0 {
		from = 0
	}
	if to <= 0 || to > len(e.lines) {
		to = len(e.lines)
	}
	pattern := regexp.MustCompile(matcher.Pattern)
	var matches []int
	for i := from; i < to; i++ {
		if pattern.MatchString(e.lines[i]) {
			matches = append(matches, i)
		}
	}
	return matches
}

// renderLines renders the given lines with their indexes, for error
// messages.
func (e *LineEditor) renderLines(indexes []int) string {
	if len(indexes) == 0 {
		return "  (no matching lines)"
	}
	var rendered []string
	for _, index := range indexes {
		rendered = append(rendered, fmt.Sprintf("  %d: %s", index+1, e.lines[index]))
	}
	return strings.Join(rendered, "\n")
}

// lineReplacer rewrites lines by replacing one substring with another.
type lineReplacer struct {
	old string
	new string
}

// transform applies the replacement to one line.
func (r lineReplacer) transform(line string) string {
	return strings.ReplaceAll(line, r.old, r.new)
}

// ApplyFileEdits reads the file at path, applies the edit function to a
// LineEditor of its content, validates that the result still parses as
// YAML and writes it back atomically. The file is left untouched when any
// edit fails or the result does not parse; the receipts of the applied
// edits are returned. An idempotent rerun whose edits are already applied
// succeeds without writing and returns no receipts.
func ApplyFileEdits(path string, edit func(*LineEditor) error) ([]EditReceipt, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read %s: %w", path, err)
	}
	editor := NewLineEditor(path, string(content))
	if err := edit(editor); err != nil {
		return nil, err
	}
	updated := editor.Content()
	if updated == string(content) {
		return editor.Receipts(), nil
	}
	if err := validateYAML(path, updated); err != nil {
		return nil, err
	}
	if err := writeFileAtomic(path, []byte(updated), 0644); err != nil {
		return nil, err
	}
	return editor.Receipts(), nil
}

// validateYAML checks that content parses as YAML, so a broken edit never
// reaches the file.
func validateYAML(path, content string) error {
	var parsed interface{}
	if err := yaml.Unmarshal([]byte(content), &parsed); err != nil {
		return fmt.Errorf("%s does not parse as YAML after the edits, nothing was written: %w", path, err)
	}
	return nil
}

// writeFileAtomic writes content to path via a temporary file in the same
// directory and a rename, so a crash mid-write never leaves a partial
// file behind.
func writeFileAtomic(path string, content []byte, mode os.FileMode) error {
	return writeFileAtomicWithRename(path, content, mode, false, os.Rename)
}

// writeFileAtomicWithRename atomically replaces path using rename, optionally
// syncing the temporary file first.
func writeFileAtomicWithRename(path string, content []byte, mode os.FileMode, syncData bool, rename func(string, string) error) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("failed to create a temp file in %s: %w", dir, err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(content); err != nil {
		tmp.Close()
		return fmt.Errorf("failed to write %s: %w", tmpName, err)
	}
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return fmt.Errorf("failed to set the mode of %s: %w", tmpName, err)
	}
	if syncData {
		if err := tmp.Sync(); err != nil {
			tmp.Close()
			return fmt.Errorf("failed to sync %s: %w", tmpName, err)
		}
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("failed to close %s: %w", tmpName, err)
	}
	if err := rename(tmpName, path); err != nil {
		return fmt.Errorf("failed to move %s to %s: %w", tmpName, path, err)
	}
	return nil
}

// embeddedScalarEdit describes one replacement inside the double-quoted
// YAML scalar embedded in a manifest, e.g. the config.yaml value of the
// repo-brancher-controller ConfigMap: Old is replaced by New, both in the
// decoded scalar content, expecting exactly Expected occurrences before
// the first Bound marker (when set).
type embeddedScalarEdit struct {
	old      string
	new      string
	expected int
	bound    string
	context  string
}

// applyEmbeddedScalarFile edits the embedded config.yaml scalar in path,
// writing atomically only when the content changes.
func applyEmbeddedScalarFile(path string, edits []embeddedScalarEdit) ([]EditReceipt, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read %s: %w", path, err)
	}
	updated, receipts, err := applyEmbeddedScalarEdits(path, string(content), `config.yaml: `, edits)
	if err != nil {
		return nil, err
	}
	if updated == string(content) {
		return receipts, nil
	}
	if err := writeFileAtomic(path, []byte(updated), 0644); err != nil {
		return nil, err
	}
	return receipts, nil
}

// scalarSplice is one raw-text replacement: the raw byte range
// [Start, End) of the original content is replaced by Text.
type scalarSplice struct {
	start int
	end   int
	text  string
}

// applyEmbeddedScalarEdits applies the edits to the double-quoted YAML
// scalar introduced by prefix (e.g. `config.yaml: "`) in the manifest
// content. The replacements are spliced into the raw text, so untouched
// formatting, including the original line wrapping of the scalar, is
// preserved byte-for-byte. The result is verified by decoding the spliced
// scalar again and parsing the manifest as YAML; any mismatch or
// unexpected occurrence count is an error and leaves nothing to write.
func applyEmbeddedScalarEdits(path, content, prefix string, edits []embeddedScalarEdit) (string, []EditReceipt, error) {
	// The scalar must be introduced by exactly one prefix occurrence: a
	// manifest with several matching keys is ambiguous and must not be
	// edited by silently picking the first textual hit.
	prefixes := findAll(content, prefix)
	if len(prefixes) != 1 {
		return "", nil, fmt.Errorf("%s: %d occurrences of the embedded scalar prefix %q, expected exactly one", path, len(prefixes), prefix)
	}
	prefixAt := prefixes[0]
	scalarStart := prefixAt + len(prefix)
	decoded, offsets, err := decodeQuotedScalar(content[scalarStart:])
	if err != nil {
		return "", nil, fmt.Errorf("%s: %w", path, err)
	}

	// expectedDecoded is what the scalar must decode to after the edits;
	// computing it independently of the splicing verifies the offsets.
	expectedDecoded := decoded
	var splices []scalarSplice
	var receipts []EditReceipt
	for _, edit := range edits {
		limit := len(decoded)
		if edit.bound != "" {
			boundAt := strings.Index(decoded, edit.bound)
			if boundAt < 0 {
				return "", nil, fmt.Errorf("%s: no %q stanza boundary in the embedded scalar to bound the edit of %q", path, edit.bound, edit.old)
			}
			limit = boundAt
		}
		occurrences := findAll(decoded[:limit], edit.old)
		if len(occurrences) == 0 {
			// Idempotent rerun: the edit is already applied.
			if len(findAll(decoded[:limit], edit.new)) == edit.expected {
				continue
			}
			return "", nil, fmt.Errorf("%s: %d occurrences of %q before %q, expected exactly %d", path, len(occurrences), edit.old, edit.bound, edit.expected)
		}
		if len(occurrences) != edit.expected {
			return "", nil, fmt.Errorf("%s: %d occurrences of %q before %q, expected exactly %d", path, len(occurrences), edit.old, edit.bound, edit.expected)
		}
		for _, at := range occurrences {
			splices = append(splices, scalarSplice{
				start: scalarStart + offsets[at],
				end:   scalarStart + offsets[at+len(edit.old)],
				text:  escapeQuotedScalar(edit.new),
			})
		}
		expectedDecoded = replaceAllN(expectedDecoded, edit.old, edit.new, edit.expected, edit.bound)
		receipts = append(receipts, EditReceipt{File: path, Context: edit.context, Old: edit.old, New: edit.new})
	}

	sort.Slice(splices, func(i, j int) bool { return splices[i].start < splices[j].start })
	var builder strings.Builder
	cursor := 0
	for _, splice := range splices {
		if splice.start < cursor {
			return "", nil, fmt.Errorf("%s: edits overlap at byte %d", path, splice.start)
		}
		builder.WriteString(content[cursor:splice.start])
		builder.WriteString(splice.text)
		cursor = splice.end
	}
	builder.WriteString(content[cursor:])
	updated := builder.String()

	// Verify the splicing by decoding the updated scalar and comparing it
	// with the independently computed expectation.
	updatedPrefixes := findAll(updated, prefix)
	if len(updatedPrefixes) != 1 {
		return "", nil, fmt.Errorf("%s: the edited manifest lost its embedded scalar", path)
	}
	updatedDecoded, _, err := decodeQuotedScalar(updated[updatedPrefixes[0]+len(prefix):])
	if err != nil {
		return "", nil, fmt.Errorf("%s: %w", path, err)
	}
	if updatedDecoded != expectedDecoded {
		return "", nil, fmt.Errorf("%s: the spliced scalar does not decode to the expected content", path)
	}
	var parsed map[string]interface{}
	if err := yaml.Unmarshal([]byte(firstYAMLDocument(updated)), &parsed); err != nil {
		return "", nil, fmt.Errorf("%s does not parse as YAML after the edits, nothing was written: %w", path, err)
	}
	data, ok := parsed["data"].(map[string]interface{})
	if !ok {
		return "", nil, fmt.Errorf("%s: the edited manifest has no data map", path)
	}
	for _, value := range data {
		config, isString := value.(string)
		if !isString {
			continue
		}
		var parsedConfig interface{}
		if err := yaml.Unmarshal([]byte(config), &parsedConfig); err != nil {
			return "", nil, fmt.Errorf("%s: the embedded config does not parse as YAML after the edits, nothing was written: %w", path, err)
		}
	}
	return updated, receipts, nil
}

// firstYAMLDocument returns the content up to the first document
// separator, so multi-document manifests validate one document at a time.
func firstYAMLDocument(content string) string {
	if parts := strings.SplitN(content, "\n---\n", 2); len(parts) == 2 {
		return parts[0]
	}
	return content
}

// findAll returns the starting indexes of every occurrence of needle in
// haystack.
func findAll(haystack, needle string) []int {
	var indexes []int
	for at := 0; at < len(haystack); {
		found := strings.Index(haystack[at:], needle)
		if found < 0 {
			break
		}
		indexes = append(indexes, at+found)
		at += found + len(needle)
	}
	return indexes
}

// replaceAllN replaces the first expected occurrences of old with new
// before the first bound marker, mirroring the scalar edits in decoded
// space for the post-edit verification.
func replaceAllN(content, old, new string, expected int, bound string) string {
	limit := len(content)
	if bound != "" {
		if boundAt := strings.Index(content, bound); boundAt >= 0 {
			limit = boundAt
		}
	}
	head := content[:limit]
	tail := content[limit:]
	for i := 0; i < expected; i++ {
		head = strings.Replace(head, old, new, 1)
	}
	return head + tail
}

// decodeQuotedScalar decodes the double-quoted YAML scalar starting at
// the beginning of data. It returns the decoded content and, for every
// decoded byte, the raw offset where it starts (plus one entry pointing
// at the closing quote), so callers can splice replacements into the raw
// text. It handles the escapes and line folding the serializers of these
// manifests produce: \n, \", \\, escaped spaces and tabs, escaped line
// breaks (a backslash at the end of a raw line) and folded line breaks (a
// raw newline, which decodes to a single space with the next line's
// leading whitespace stripped).
func decodeQuotedScalar(data string) (string, []int, error) {
	if len(data) == 0 || data[0] != '"' {
		return "", nil, fmt.Errorf("no double-quoted scalar at the start of the data")
	}
	var decoded []byte
	offsets := make([]int, 0, len(data))
	i := 1
	for i < len(data) {
		switch data[i] {
		case '"':
			offsets = append(offsets, i)
			return string(decoded), offsets, nil
		case '\\':
			if i+1 >= len(data) {
				return "", nil, fmt.Errorf("unterminated escape at the end of the scalar")
			}
			switch data[i+1] {
			case 'n':
				decoded = append(decoded, '\n')
				offsets = append(offsets, i)
				i += 2
			case '"':
				decoded = append(decoded, '"')
				offsets = append(offsets, i)
				i += 2
			case '\\':
				decoded = append(decoded, '\\')
				offsets = append(offsets, i)
				i += 2
			case ' ':
				decoded = append(decoded, ' ')
				offsets = append(offsets, i)
				i += 2
			case 't', '\t':
				decoded = append(decoded, '\t')
				offsets = append(offsets, i)
				i += 2
			case '\n':
				// An escaped line break produces nothing; the next
				// line's leading whitespace is stripped.
				i += 2
				for i < len(data) && (data[i] == ' ' || data[i] == '\t') {
					i++
				}
			default:
				return "", nil, fmt.Errorf("unsupported escape %q in the scalar", data[i:i+2])
			}
		case '\n':
			// A folded line break decodes to a single space; the next
			// line's leading whitespace is stripped.
			decoded = append(decoded, ' ')
			offsets = append(offsets, i)
			i++
			for i < len(data) && (data[i] == ' ' || data[i] == '\t') {
				i++
			}
		default:
			decoded = append(decoded, data[i])
			offsets = append(offsets, i)
			i++
		}
	}
	return "", nil, fmt.Errorf("unterminated double-quoted scalar")
}

// escapeQuotedScalar encodes text for splicing into a double-quoted YAML
// scalar: quotes, backslashes, newlines and tabs become their escaped forms.
// The result carries no line wrapping; the surrounding raw text keeps its
// original wrapping.
func escapeQuotedScalar(text string) string {
	var builder strings.Builder
	for i := 0; i < len(text); i++ {
		switch text[i] {
		case '"':
			builder.WriteString(`\"`)
		case '\\':
			builder.WriteString(`\\`)
		case '\n':
			builder.WriteString(`\n`)
		case '\t':
			builder.WriteString(`\t`)
		default:
			builder.WriteByte(text[i])
		}
	}
	return builder.String()
}
