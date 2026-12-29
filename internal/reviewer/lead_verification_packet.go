package reviewer

import (
	"fmt"
	"path"
	"regexp"
	"sort"
	"strings"

	"github.com/hryang/code-review/internal/diffpack"
	"github.com/hryang/code-review/internal/protocol"
)

const (
	empiricalCloseTag    = "</cr_empirical_test_run>"
	empiricalTruncNotice = "\n... [empirical output truncated; inspect workspace files in at most 1 parallel Read turn]\n"
)

// leadDeltaHunk is one parsed unified-diff hunk with a readable source line
// span and deterministic changed-symbol index.
type leadDeltaHunk struct {
	Path         string
	OldPath      string
	Status       string
	FileHeader   string
	Raw          string
	OldStart     int
	OldCount     int
	NewStart     int
	NewCount     int
	StartLine    int
	EndLine      int
	AddedLines   int
	DeletedLines int
	EffBytes     int
	Order        int
}

func pendingBlockingFindings(findings []protocol.Finding) []protocol.Finding {
	active := make([]protocol.Finding, 0, len(findings))
	for i := range findings {
		f := &findings[i]
		if f.Severity != protocol.SeverityBlocking {
			continue
		}
		if f.Status != protocol.FindingStatusOpen && f.Status != protocol.FindingStatusPartial {
			continue
		}
		active = append(active, *f)
	}
	return active
}

func parseLeadDeltaHunks(deltaDiff string) []leadDeltaHunk {
	slices := diffpack.SplitUnifiedDiff(deltaDiff, nil)
	if len(slices) == 0 {
		return nil
	}
	out := make([]leadDeltaHunk, 0)
	for i := range slices {
		out = append(out, splitFileSliceIntoHunks(&slices[i], len(out))...)
	}
	return out
}

func splitFileSliceIntoHunks(slice *diffpack.FileSlice, order int) []leadDeltaHunk {
	if slice == nil {
		return nil
	}
	filePath := diffpack.NormalizeRepoPath(slice.Path)
	oldPath := diffpack.NormalizeRepoPath(slice.OldPath)
	lines := strings.SplitAfter(slice.RawPatch, "\n")
	starts := make([]int, 0)
	for i := range lines {
		if strings.HasPrefix(lines[i], "@@ ") {
			starts = append(starts, i)
		}
	}
	if len(starts) == 0 {
		raw := strings.TrimRight(slice.RawPatch, "\n")
		if strings.TrimSpace(raw) == "" {
			return nil
		}
		hunk := leadDeltaHunk{
			Path:      filePath,
			OldPath:   oldPath,
			Status:    slice.Status,
			Raw:       raw + "\n",
			StartLine: 1,
			EndLine:   1,
			EffBytes:  diffpack.EffectivePromptBytes(raw + "\n"),
			Order:     order,
		}
		hunk.AddedLines, hunk.DeletedLines = countHunkDiffLines(hunk.Raw)
		return []leadDeltaHunk{hunk}
	}
	fileHeader := strings.Join(lines[:starts[0]], "")
	out := make([]leadDeltaHunk, 0, len(starts))
	for n, start := range starts {
		end := len(lines)
		if n+1 < len(starts) {
			end = starts[n+1]
		}
		raw := strings.Join(lines[start:end], "")
		raw = strings.TrimLeft(raw, "\n")
		if strings.TrimSpace(raw) == "" {
			continue
		}
		header := strings.TrimSuffix(lines[start], "\n")
		match := hunkHeaderRE.FindStringSubmatch(header)
		if match == nil {
			continue
		}
		oldStart, oldCount := parseHunkSpan(match[1], match[2])
		newStart, newCount := parseHunkSpan(match[3], match[4])
		spanStart, spanEnd := hunkSourceSpan(oldStart, oldCount, newStart, newCount)
		hunk := leadDeltaHunk{
			Path:       filePath,
			OldPath:    oldPath,
			Status:     slice.Status,
			FileHeader: fileHeader,
			Raw:        raw,
			OldStart:   oldStart,
			OldCount:   oldCount,
			NewStart:   newStart,
			NewCount:   newCount,
			StartLine:  spanStart,
			EndLine:    spanEnd,
			EffBytes:   diffpack.EffectivePromptBytes(raw),
			Order:      order + n,
		}
		hunk.AddedLines, hunk.DeletedLines = countHunkDiffLines(raw)
		out = append(out, hunk)
	}
	return out
}

func hunkSourceSpan(oldStart, oldCount, newStart, newCount int) (start, end int) {
	if newCount > 0 {
		start = max(1, newStart)
		end = max(start, newStart+newCount-1)
		return start, end
	}
	start = max(1, oldStart)
	count := max(oldCount, 1)
	end = max(start, oldStart+count-1)
	return start, end
}

func countHunkDiffLines(raw string) (added, deleted int) {
	for line := range strings.SplitSeq(raw, "\n") {
		if strings.HasPrefix(line, "+++ ") || strings.HasPrefix(line, "--- ") {
			continue
		}
		switch {
		case strings.HasPrefix(line, "+"):
			added++
		case strings.HasPrefix(line, "-"):
			deleted++
		}
	}
	return added, deleted
}

func matchingSliceIndices(slices []diffpack.FileSlice, finding *protocol.Finding) []int {
	target := diffpack.NormalizeRepoPath(finding.File)
	if target == "" {
		return nil
	}
	symbols := findingSymbolIdentifiers(finding)
	matched := make([]int, 0)
	for i := range slices {
		if sliceMatchesFindingWithSymbols(&slices[i], finding, target, symbols) {
			matched = append(matched, i)
		}
	}
	return matched
}

func sliceMatchesFinding(s *diffpack.FileSlice, finding *protocol.Finding, target string) bool {
	return sliceMatchesFindingWithSymbols(s, finding, target, findingSymbolIdentifiers(finding))
}

func sliceMatchesFindingWithSymbols(
	s *diffpack.FileSlice,
	_ *protocol.Finding,
	target string,
	symbols []string,
) bool {
	slicePath := diffpack.NormalizeRepoPath(s.Path)
	oldPath := diffpack.NormalizeRepoPath(s.OldPath)
	if slicePath == target || oldPath == target {
		return true
	}
	if pairedTestForTarget(slicePath, target) {
		return true
	}
	hunks := splitFileSliceIntoHunks(s, 0)
	for i := range hunks {
		if hunkModifiesSymbols(&hunks[i], symbols) {
			return true
		}
	}
	return false
}

// testRelatedToFile implements the exact CohesiveStem paired-test layer:
// foo.go pairs only with foo_test.go in the same directory, never with
// unrelated tests in that directory or same-stem tests elsewhere.
func testRelatedToFile(testPath, targetPath string) bool {
	return pairedTestForTarget(testPath, targetPath)
}

func pairedTestForTarget(testPath, targetPath string) bool {
	testNorm := diffpack.NormalizeRepoPath(testPath)
	targetNorm := diffpack.NormalizeRepoPath(targetPath)
	if testNorm == "" || targetNorm == "" || testNorm == targetNorm {
		return false
	}
	if !diffpack.IsTestCodePath(testNorm) || diffpack.IsTestCodePath(targetNorm) {
		return false
	}
	if path.Dir(testNorm) != path.Dir(targetNorm) {
		return false
	}
	testStem := diffpack.CohesiveStem(testNorm)
	targetStem := diffpack.CohesiveStem(targetNorm)
	return testStem != "" && testStem == targetStem
}

// sliceReferencesFinding is retained as the exact layer-3 symbol-link helper;
// path-directory substrings and whole-directory test broadcasts are forbidden.
func sliceReferencesFinding(s *diffpack.FileSlice, finding *protocol.Finding, _ string) bool {
	symbols := findingSymbolIdentifiers(finding)
	hunks := splitFileSliceIntoHunks(s, 0)
	for i := range hunks {
		if hunkModifiesSymbols(&hunks[i], symbols) {
			return true
		}
	}
	return false
}

func hunkMatchesFinding(hunk *leadDeltaHunk, finding *protocol.Finding, target string, symbols []string) bool {
	if hunk == nil || finding == nil {
		return false
	}
	if hunk.Path == target || hunk.OldPath == target {
		return true
	}
	if pairedTestForTarget(hunk.Path, target) {
		return true
	}
	return hunkModifiesSymbols(hunk, symbols)
}

func hunkModifiesSymbols(hunk *leadDeltaHunk, symbols []string) bool {
	if hunk == nil || len(symbols) == 0 {
		return false
	}
	changed := extractHunkChangedSymbols(hunk.Path, hunk.Raw)
	if len(changed) == 0 {
		return false
	}
	for _, symbol := range symbols {
		if changed[symbol] {
			return true
		}
	}
	return false
}

var (
	goIdentifierRE    = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*`)
	nonGoIdentifierRE = regexp.MustCompile(`[A-Za-z_$][A-Za-z0-9_$]*`)
	goDeclSymbolRE    = regexp.MustCompile(`(?m)^\s*(?:func\s+(?:\([^)]*\)\s*)?|type\s+|var\s+|const\s+)([A-Za-z_][A-Za-z0-9_]*)`)
	nonGoDeclSymbolRE = regexp.MustCompile(`(?m)^\s*(?:export\s+)?(?:default\s+)?(?:async\s+)?(?:func|def|function|class|struct|interface|enum|type|const|let|var)\s+([A-Za-z_$][A-Za-z0-9_$]*)`)
	goFuncHeaderRE    = regexp.MustCompile(`func\s+(?:\([^)]*\)\s*)?([A-Za-z_][A-Za-z0-9_]*)`)
)

// extractHunkChangedSymbols deterministically extracts changed symbol
// identifiers from a hunk for Go and non-Go source languages. Only added or
// removed code lines contribute; comments and string literals are stripped.
func extractHunkChangedSymbols(filePath, raw string) map[string]bool {
	if strings.HasSuffix(strings.ToLower(filePath), ".go") {
		return extractGoHunkChangedSymbols(raw)
	}
	return extractNonGoHunkChangedSymbols(raw)
}

func extractGoHunkChangedSymbols(raw string) map[string]bool {
	out := extractHunkHeaderContextSymbols(raw, true)
	var code strings.Builder
	for line := range strings.SplitSeq(raw, "\n") {
		codeLine, ok := changedDiffCodeLine(line)
		if !ok {
			continue
		}
		code.WriteString(codeLine)
		code.WriteByte('\n')
		for _, token := range goIdentifierRE.FindAllString(codeLine, -1) {
			if !goKeyword(token) {
				out[token] = true
			}
		}
	}
	for _, match := range goDeclSymbolRE.FindAllStringSubmatch(code.String(), -1) {
		if len(match) > 1 && match[1] != "" {
			out[match[1]] = true
		}
	}
	return out
}

func extractNonGoHunkChangedSymbols(raw string) map[string]bool {
	out := extractHunkHeaderContextSymbols(raw, false)
	var code strings.Builder
	for line := range strings.SplitSeq(raw, "\n") {
		codeLine, ok := changedDiffCodeLine(line)
		if !ok {
			continue
		}
		code.WriteString(codeLine)
		code.WriteByte('\n')
		for _, token := range nonGoIdentifierRE.FindAllString(codeLine, -1) {
			out[token] = true
		}
	}
	for _, match := range nonGoDeclSymbolRE.FindAllStringSubmatch(code.String(), -1) {
		if len(match) > 1 && match[1] != "" {
			out[match[1]] = true
		}
	}
	return out
}

var hunkContextHeaderRE = regexp.MustCompile(`^@@ [^@]+ @@\s*(.*)$`)

func extractHunkHeaderContextSymbols(raw string, isGo bool) map[string]bool {
	out := make(map[string]bool)
	firstLine, _, _ := strings.Cut(raw, "\n")
	match := hunkContextHeaderRE.FindStringSubmatch(firstLine)
	if len(match) < 2 || strings.TrimSpace(match[1]) == "" {
		return out
	}
	context := match[1]
	if isGo {
		for _, fn := range goFuncHeaderRE.FindAllStringSubmatch(context, -1) {
			if len(fn) > 1 && fn[1] != "" {
				out[fn[1]] = true
			}
		}
		return out
	}
	for _, decl := range nonGoDeclSymbolRE.FindAllStringSubmatch(context, -1) {
		if len(decl) > 1 && decl[1] != "" {
			out[decl[1]] = true
		}
	}
	return out
}

func goKeyword(token string) bool {
	switch token {
	case "break", "default", "func", "interface", "select", "case", "defer", "go", "map", "struct",
		"chan", "else", "goto", "package", "switch", "const", "fallthrough", "if", "range", "type",
		"continue", "for", "import", "return", "var":
		return true
	default:
		return false
	}
}

func changedDiffCodeLine(line string) (string, bool) {
	if strings.HasPrefix(line, "+++ ") || strings.HasPrefix(line, "--- ") || strings.HasPrefix(line, "@@ ") {
		return "", false
	}
	if line == "" || (line[0] != '+' && line[0] != '-') {
		return "", false
	}
	return stripCodeCommentsAndStrings(line[1:], false), true
}

// stripCodeCommentsAndStrings removes single-line comments and string literal
// contents deterministically. fileIsGo toggles Go raw-string/backtick handling.
func stripCodeCommentsAndStrings(line string, _ bool) string {
	var b strings.Builder
	var quote byte
	escaped := false
	for i := range len(line) {
		c := line[i]
		if quote != 0 {
			if escaped {
				escaped = false
				continue
			}
			if c == '\\' && quote != '`' {
				escaped = true
				continue
			}
			if c == quote {
				quote = 0
			}
			continue
		}
		switch c {
		case '"', '\'', '`':
			quote = c
		case '#':
			return b.String()
		case '/':
			if i+1 < len(line) && line[i+1] == '/' {
				return b.String()
			}
			if i+1 < len(line) && line[i+1] == '*' {
				return b.String()
			}
			b.WriteByte(c)
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

// findingSymbolIdentifiers extracts deterministic exact symbol-like identifiers
// from a Finding's title and evidence (anchor context) for layer-3 hunk matching.
func findingSymbolIdentifiers(f *protocol.Finding) []string {
	if f == nil {
		return nil
	}
	seen := make(map[string]bool)
	out := make([]string, 0)
	add := func(token string) {
		token = strings.TrimSpace(token)
		if token == "" || seen[token] {
			return
		}
		seen[token] = true
		out = append(out, token)
	}
	for _, text := range []string{f.Title, f.Evidence} {
		for _, token := range extractIdentifierTokens(text) {
			if isLeadSymbolToken(token) {
				add(token)
			}
		}
		for _, span := range backtickCodeSpans(text) {
			for _, token := range extractIdentifierTokens(span) {
				add(token)
			}
		}
	}
	return out
}

func extractIdentifierTokens(text string) []string {
	fields := strings.FieldsFunc(text, func(r rune) bool {
		return !isLeadWordRune(r) && r != '$'
	})
	out := make([]string, 0, len(fields))
	for _, field := range fields {
		if field != "" {
			out = append(out, field)
		}
	}
	return out
}

func backtickCodeSpans(text string) []string {
	parts := strings.Split(text, "`")
	if len(parts) < 3 {
		return nil
	}
	out := make([]string, 0, len(parts)/2)
	for i := 1; i < len(parts); i += 2 {
		if strings.TrimSpace(parts[i]) != "" {
			out = append(out, parts[i])
		}
	}
	return out
}

// titleIdentifiers extracts symbol-like tokens from a Finding title so delta
// hunks in caller/reference files touching the named symbol are attached.
func titleIdentifiers(title string) []string {
	out := make([]string, 0)
	for _, token := range extractIdentifierTokens(title) {
		if isLeadSymbolToken(token) {
			out = append(out, token)
		}
	}
	return out
}

var nonSymbolStopwords = map[string]bool{
	"The": true, "This": true, "That": true, "With": true, "From": true, "Into": true,
	"Only": true, "Also": true, "Must": true, "Should": true, "Could": true, "Would": true,
	"Have": true, "Been": true, "Were": true, "Will": true, "Does": true, "Each": true,
	"Every": true, "Some": true, "None": true, "True": true, "False": true, "Null": true,
	"When": true, "What": true, "Where": true, "Which": true, "While": true, "After": true,
	"Before": true, "Instead": true, "Missing": true, "Wrong": true, "Stale": true,
	"Return": true, "Returns": true, "Value": true, "Values": true, "Error": true,
	"Errors": true, "Fixed": true, "Fix": true, "Add": true, "Added": true, "Use": true,
	"Used": true, "Make": true, "Makes": true, "Remove": true, "Update": true, "Check": true,
	"Handle": true, "Ensure": true, "Avoid": true, "Never": true, "Always": true,
}

func isLeadSymbolToken(token string) bool {
	if len(token) < 3 || nonSymbolStopwords[token] {
		return false
	}
	if strings.ContainsAny(token, "_$") {
		return true
	}
	hasUpper := false
	hasLower := false
	for i := range len(token) {
		switch {
		case token[i] >= 'A' && token[i] <= 'Z':
			hasUpper = true
		case token[i] >= 'a' && token[i] <= 'z':
			hasLower = true
		}
	}
	if !hasUpper {
		return false
	}
	if !hasLower {
		return len(token) >= 3
	}
	return true
}

func isLeadWordRune(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_'
}

func containsIdentifier(text, ident string) bool {
	for idx := 0; ; {
		pos := strings.Index(text[idx:], ident)
		if pos < 0 {
			return false
		}
		pos += idx
		startOK := pos == 0 || !isLeadIdentChar(text[pos-1])
		end := pos + len(ident)
		endOK := end >= len(text) || !isLeadIdentChar(text[end])
		if startOK && endOK {
			return true
		}
		idx = pos + len(ident)
	}
}

func isLeadIdentChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_' || b == '$'
}

func splitEmpiricalBlock(report string) (openTag, body string) {
	const openPrefix = "<cr_empirical_test_run"
	start := strings.Index(report, openPrefix)
	if start < 0 {
		return "<cr_empirical_test_run>", report
	}
	openEndRel := strings.IndexByte(report[start:], '>')
	if openEndRel < 0 {
		return "<cr_empirical_test_run>", report
	}
	openEnd := start + openEndRel
	openTag = report[start : openEnd+1]
	body = report[openEnd+1:]
	if closeIdx := strings.Index(body, empiricalCloseTag); closeIdx >= 0 {
		return openTag, body[:closeIdx]
	}
	return openTag, body
}

func splitEmpiricalLayers(body string) []string {
	lines := strings.SplitAfter(body, "\n")
	layers := make([]string, 0)
	var current strings.Builder
	for _, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "[layer=") {
			if current.Len() > 0 {
				layers = append(layers, strings.TrimRight(current.String(), "\n"))
				current.Reset()
			}
		}
		current.WriteString(line)
	}
	if current.Len() > 0 {
		layers = append(layers, strings.TrimRight(current.String(), "\n"))
	}
	if len(layers) > 0 && strings.TrimSpace(layers[0]) == "" {
		return layers[1:]
	}
	if len(layers) > 0 && !strings.HasPrefix(strings.TrimSpace(layers[0]), "[layer=") {
		return nil
	}
	return layers
}

func empiricalMatchTokens(finding *protocol.Finding, relatedPaths []string) []string {
	seen := make(map[string]bool)
	tokens := make([]string, 0)
	add := func(raw string) {
		token := strings.TrimSpace(raw)
		if token == "" || token == "." || seen[token] {
			return
		}
		seen[token] = true
		tokens = append(tokens, token)
	}
	target := diffpack.NormalizeRepoPath(finding.File)
	if target != "" {
		add(target)
		add(path.Base(target))
		add(path.Dir(target))
		add(diffpack.CohesiveStem(target))
	}
	for _, ident := range findingSymbolIdentifiers(finding) {
		add(ident)
	}
	for _, related := range relatedPaths {
		norm := diffpack.NormalizeRepoPath(related)
		if norm == "" {
			continue
		}
		add(norm)
		add(path.Base(norm))
		add(diffpack.CohesiveStem(norm))
	}
	sort.Strings(tokens)
	return tokens
}

func textMatchesAnyToken(text string, tokens []string) bool {
	for _, token := range tokens {
		if len(token) >= 3 && containsIdentifier(text, token) {
			return true
		}
	}
	return false
}

func selectEmpiricalRelevant(body string, finding *protocol.Finding, relatedPaths []string) string {
	layers := splitEmpiricalLayers(body)
	if len(layers) == 0 {
		return body
	}
	tokens := empiricalMatchTokens(finding, relatedPaths)
	if len(tokens) == 0 {
		return body
	}
	selected := make([]string, 0, len(layers))
	for i := range layers {
		if textMatchesAnyToken(layers[i], tokens) {
			selected = append(selected, layers[i])
		}
	}
	if len(selected) == 0 {
		return body
	}
	return strings.Join(selected, "\n")
}

func writePacketHistorySummary(b *strings.Builder, f *protocol.Finding) {
	b.WriteString("<history_summary>\n")
	_, _ = fmt.Fprintf(b, "title: %s\n", normalizeLeadFindingTitle(f.Title))
	_, _ = fmt.Fprintf(b, "summary: %s\n", normalizeLeadFindingSummary(f.Summary))
	if strings.TrimSpace(f.Evidence) != "" {
		_, _ = fmt.Fprintf(b, "evidence: %s\n", collapseWhitespace(f.Evidence))
	}
	if strings.TrimSpace(f.RuleOrSpecRef) != "" {
		_, _ = fmt.Fprintf(b, "rule_or_spec_ref: %s\n", collapseWhitespace(f.RuleOrSpecRef))
	}
	_, _ = fmt.Fprintf(b, "verification_level: %s\n", string(f.VerificationLevel))
	if f.OpenedRound > 0 {
		_, _ = fmt.Fprintf(b, "opened_round: %d\n", f.OpenedRound)
	}
	if f.LastReviewerNote != nil && strings.TrimSpace(*f.LastReviewerNote) != "" {
		_, _ = fmt.Fprintf(b, "last_reviewer_note: %s\n", compactLeadNote(*f.LastReviewerNote))
	}
	for i := range f.History {
		h := &f.History[i]
		_, _ = fmt.Fprintf(b, "- history round=%d action=%s next_status=%s author=%s reviewer=%s\n",
			h.Round, string(h.Action), string(h.NextStatus),
			compactLeadNote(h.AuthorSummary), compactLeadNote(h.ReviewerNote))
	}
	b.WriteString("</history_summary>\n")
}

func writePacketAuthorResponse(b *strings.Builder, resp *protocol.FindingResponse) {
	if resp == nil {
		b.WriteString("<author_response present=\"false\">\n(no Author Agent response submitted for this Finding this round)\n</author_response>\n")
		return
	}
	_, _ = fmt.Fprintf(b, "<author_response present=\"true\" action=%q>\n", string(resp.Action))
	_, _ = fmt.Fprintf(b, "summary: %s\n", collapseWhitespace(resp.Summary))
	if resp.Verification != nil {
		_, _ = fmt.Fprintf(b, "verification_command: %s\n", collapseWhitespace(resp.Verification.Command))
		_, _ = fmt.Fprintf(b, "verification_output_summary: %s\n", collapseWhitespace(resp.Verification.OutputSummary))
		_, _ = fmt.Fprintf(b, "unverified_reason: %s\n", collapseWhitespace(resp.Verification.UnverifiedReason))
	}
	if len(resp.EvidenceRefs) > 0 {
		_, _ = fmt.Fprintf(b, "evidence_refs: %s\n", strings.Join(resp.EvidenceRefs, ", "))
	}
	b.WriteString("</author_response>\n")
}
