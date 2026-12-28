package reviewer

import (
	"fmt"
	"path"
	"strings"

	"github.com/hryang/code-review/internal/diffpack"
	"github.com/hryang/code-review/internal/protocol"
)

type leadVerificationPacket struct {
	finding   protocol.Finding
	response  *protocol.FindingResponse
	slices    []diffpack.FileSlice
	empirical string
}

type leadRound2VerificationPlan struct {
	packets             []leadVerificationPacket
	unownedSlices       []diffpack.FileSlice
	unownedTotalEff     int
	unownedTruncated    bool
	truncated           bool
	empiricalReport     string
	fullEmpiricalReport string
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

func buildLeadRound2VerificationPlan(req *protocol.ReplyRoundRequest) leadRound2VerificationPlan {
	plan := leadRound2VerificationPlan{}
	if req == nil {
		return plan
	}
	plan.empiricalReport = strings.TrimSpace(req.EmpiricalTestReport)
	slices := diffpack.SplitUnifiedDiff(req.DeltaDiff, nil)
	if slices == nil {
		slices = []diffpack.FileSlice{}
	}
	assigned := make([]bool, len(slices))
	responses := make(map[string]*protocol.FindingResponse, len(req.Responses))
	for i := range req.Responses {
		resp := &req.Responses[i]
		responses[resp.FindingID] = resp
	}
	active := pendingBlockingFindings(req.Findings)
	for i := range active {
		finding := &active[i]
		packet, matched := buildVerificationPacket(finding, responses[finding.ID], slices, &plan)
		for _, idx := range matched {
			assigned[idx] = true
		}
		plan.packets = append(plan.packets, packet)
	}
	for i := range slices {
		if assigned[i] {
			continue
		}
		plan.unownedSlices = append(plan.unownedSlices, slices[i])
		plan.unownedTotalEff += diffpack.EffectivePromptBytes(slices[i].RawPatch)
	}
	plan.unownedTruncated = plan.unownedTotalEff > leadUnownedDeltaBudget
	plan.truncated = plan.truncated || plan.unownedTruncated
	if plan.empiricalReport != "" && !plan.empiricalFullyRepresented() {
		full, truncated := boundEmpiricalReport(plan.empiricalReport)
		plan.fullEmpiricalReport = full
		if truncated {
			plan.truncated = true
		}
	}
	return plan
}

// empiricalFullyRepresented reports whether every empirical report layer is
// already inlined verbatim in at least one verification packet.
func (p *leadRound2VerificationPlan) empiricalFullyRepresented() bool {
	if p == nil || len(p.packets) == 0 || strings.TrimSpace(p.empiricalReport) == "" {
		return false
	}
	_, body := splitEmpiricalBlock(p.empiricalReport)
	layers := splitEmpiricalLayers(body)
	if len(layers) == 0 {
		target := strings.TrimSpace(body)
		if target == "" {
			return false
		}
		for i := range p.packets {
			if strings.Contains(p.packets[i].empirical, target) {
				return true
			}
		}
		return false
	}
	for _, layer := range layers {
		target := strings.TrimSpace(layer)
		if target == "" {
			continue
		}
		covered := false
		for i := range p.packets {
			if strings.Contains(p.packets[i].empirical, target) {
				covered = true
				break
			}
		}
		if !covered {
			return false
		}
	}
	return true
}

func buildVerificationPacket(
	finding *protocol.Finding,
	resp *protocol.FindingResponse,
	slices []diffpack.FileSlice,
	plan *leadRound2VerificationPlan,
) (result leadVerificationPacket, matchedIdx []int) {
	matchedIdx = matchingSliceIndices(slices, finding)
	matchedSlices := make([]diffpack.FileSlice, 0, len(matchedIdx))
	matchedPaths := make([]string, 0, len(matchedIdx))
	for _, idx := range matchedIdx {
		matchedSlices = append(matchedSlices, slices[idx])
		matchedPaths = append(matchedPaths, slices[idx].Path)
	}
	empirical, empiricalTruncated := renderEmpiricalForFinding(plan.empiricalReport, finding, matchedPaths)
	if empiricalTruncated {
		plan.truncated = true
	}
	return leadVerificationPacket{
		finding:   *finding,
		response:  resp,
		slices:    matchedSlices,
		empirical: empirical,
	}, matchedIdx
}

func matchingSliceIndices(slices []diffpack.FileSlice, finding *protocol.Finding) []int {
	target := diffpack.NormalizeRepoPath(finding.File)
	if target == "" {
		return nil
	}
	matched := make([]int, 0)
	for i := range slices {
		if sliceMatchesFinding(&slices[i], finding, target) {
			matched = append(matched, i)
		}
	}
	return matched
}

func sliceMatchesFinding(s *diffpack.FileSlice, finding *protocol.Finding, target string) bool {
	slicePath := diffpack.NormalizeRepoPath(s.Path)
	oldPath := diffpack.NormalizeRepoPath(s.OldPath)
	if slicePath == target || oldPath == target {
		return true
	}
	if diffpack.IsTestCodePath(slicePath) && testRelatedToFile(slicePath, target) {
		return true
	}
	return sliceReferencesFinding(s, finding, target)
}

func testRelatedToFile(testPath, targetPath string) bool {
	if path.Dir(testPath) == path.Dir(targetPath) {
		return true
	}
	stem := diffpack.CohesiveStem(testPath)
	return stem != "" && stem == diffpack.CohesiveStem(targetPath)
}

func sliceReferencesFinding(s *diffpack.FileSlice, finding *protocol.Finding, target string) bool {
	raw := s.RawPatch
	if strings.Contains(raw, target) {
		return true
	}
	if dir := path.Dir(target); dir != "." && len(dir) >= 3 && strings.Contains(raw, dir) {
		return true
	}
	if base := path.Base(target); base != "" && len(base) >= 4 && strings.Contains(raw, base) {
		return true
	}
	for _, candidate := range titleIdentifiers(finding.Title) {
		if containsIdentifier(raw, candidate) {
			return true
		}
	}
	return false
}

const (
	empiricalCloseTag    = "</cr_empirical_test_run>"
	empiricalTruncNotice = "\n... [empirical output truncated; inspect workspace files in at most 1 parallel Read turn]\n"
)

// titleIdentifiers extracts symbol-like tokens from a Finding title so delta
// hunks in caller/reference files touching the named symbol are attached.
func titleIdentifiers(title string) []string {
	fields := strings.FieldsFunc(collapseWhitespace(title), func(r rune) bool {
		return !isLeadWordRune(r)
	})
	out := make([]string, 0, len(fields))
	for _, field := range fields {
		if len(field) >= 4 && isLeadSymbolToken(field) {
			out = append(out, field)
		}
	}
	return out
}

func isLeadSymbolToken(token string) bool {
	if strings.Contains(token, "_") {
		return true
	}
	for i := range len(token) {
		if token[i] >= 'A' && token[i] <= 'Z' {
			return true
		}
	}
	return false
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
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

// renderEmpiricalForFinding selects the empirical test-run layers relevant to
// one finding (matching its file, package, symbol, or related test/reference
// paths). When layers cannot be correlated, the bounded whole report is kept so
// evidence is never silently dropped.
func renderEmpiricalForFinding(report string, finding *protocol.Finding, relatedPaths []string) (string, bool) {
	report = strings.TrimSpace(report)
	if report == "" || finding == nil {
		return "", false
	}
	openTag, body := splitEmpiricalBlock(report)
	selected := selectEmpiricalRelevant(body, finding, relatedPaths)
	rendered := openTag + "\n" + strings.TrimSpace(selected) + "\n" + empiricalCloseTag
	if len(rendered) <= leadEmpiricalMaxBytes && diffpack.EffectivePromptBytes(rendered) <= leadEmpiricalMaxBytes {
		return rendered, false
	}
	limitEff := max(leadEmpiricalMaxBytes-len(openTag)-len(empiricalCloseTag)-diffpack.EffectivePromptBytes(empiricalTruncNotice)-2, 0)
	limitRaw := max(leadEmpiricalMaxBytes-len(openTag)-len(empiricalCloseTag)-len(empiricalTruncNotice)-2, 0)
	cut, _ := diffpack.CutDualCapLineAndUTF8Safe(body, limitEff, limitRaw)
	rendered = openTag + "\n" + strings.TrimSpace(cut) + empiricalTruncNotice + empiricalCloseTag
	return rendered, true
}

// boundEmpiricalReport keeps the complete empirical report when it fits the
// empirical budget, otherwise returns a bounded truncated rendering once.
func boundEmpiricalReport(report string) (string, bool) {
	report = strings.TrimSpace(report)
	if report == "" {
		return "", false
	}
	if len(report) <= leadEmpiricalMaxBytes && diffpack.EffectivePromptBytes(report) <= leadEmpiricalMaxBytes {
		return report, false
	}
	openTag, body := splitEmpiricalBlock(report)
	limitEff := max(leadEmpiricalMaxBytes-len(openTag)-len(empiricalCloseTag)-diffpack.EffectivePromptBytes(empiricalTruncNotice)-2, 0)
	limitRaw := max(leadEmpiricalMaxBytes-len(openTag)-len(empiricalCloseTag)-len(empiricalTruncNotice)-2, 0)
	cut, _ := diffpack.CutDualCapLineAndUTF8Safe(body, limitEff, limitRaw)
	rendered := openTag + "\n" + strings.TrimSpace(cut) + empiricalTruncNotice + empiricalCloseTag
	return rendered, true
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
	for _, ident := range titleIdentifiers(finding.Title) {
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

func writeVerificationPackets(b *strings.Builder, plan *leadRound2VerificationPlan, touchedTests map[string]bool) {
	if plan == nil || len(plan.packets) == 0 {
		return
	}
	for i := range plan.packets {
		writeVerificationPacket(b, &plan.packets[i], touchedTests)
	}
}

func writeVerificationPacket(b *strings.Builder, packet *leadVerificationPacket, touchedTests map[string]bool) {
	f := &packet.finding
	_, _ = fmt.Fprintf(b, "\n<verification_packet finding_id=%q status=%q severity=%q location=%q>\n",
		f.ID, string(f.Status), string(f.Severity), formatAnchorLocation(f))
	writePacketHistorySummary(b, f)
	writePacketAuthorResponse(b, packet.response)
	writePacketDeltaHunks(b, packet, touchedTests)
	if packet.empirical != "" {
		b.WriteString(packet.empirical)
		if !strings.HasSuffix(packet.empirical, "\n") {
			b.WriteByte('\n')
		}
	}
	b.WriteString("</verification_packet>\n")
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

func writePacketDeltaHunks(b *strings.Builder, packet *leadVerificationPacket, touchedTests map[string]bool) {
	touched := false
	if touchedTests != nil {
		touched = touchedTests[packet.finding.ID]
	}
	_, _ = fmt.Fprintf(b, "<delta_hunks count=\"%d\" tests_touched=\"%t\">\n", len(packet.slices), touched)
	if len(packet.slices) == 0 {
		b.WriteString("(no delta hunks touched the Finding's original file or its related tests/references this round)\n")
	}
	for i := range packet.slices {
		slice := &packet.slices[i]
		_, _ = fmt.Fprintf(b, "<delta_hunk path=%q>\n", slice.Path)
		b.WriteString(strings.TrimRight(slice.RawPatch, "\n"))
		b.WriteString("\n</delta_hunk>\n")
	}
	b.WriteString("</delta_hunks>\n")
}

func writeUnownedDeltaSummary(b *strings.Builder, plan *leadRound2VerificationPlan) {
	if plan == nil || len(plan.unownedSlices) == 0 {
		return
	}
	truncated := plan.unownedTruncated
	_, _ = fmt.Fprintf(b, "\n<unowned_delta_summary truncated=\"%t\" effective_bytes=\"%d\">\n",
		truncated, plan.unownedTotalEff)
	b.WriteString("<manifest>\n")
	for i := range plan.unownedSlices {
		slice := &plan.unownedSlices[i]
		_, _ = fmt.Fprintf(b, "- [%s] %s (+%d/-%d)\n", slice.Status, slice.Path, slice.AddedLines, slice.DeletedLines)
	}
	b.WriteString("</manifest>\n")
	combined := combineSlicePatches(plan.unownedSlices)
	if truncated {
		combined, _ = diffpack.CutDualCapLineAndUTF8Safe(combined, leadUnownedDeltaBudget, leadUnownedDeltaBudget)
	}
	if strings.TrimSpace(combined) != "" {
		b.WriteString("<patch>\n")
		b.WriteString(strings.TrimRight(combined, "\n"))
		b.WriteString("\n</patch>\n")
	}
	if truncated {
		b.WriteString("... [unowned delta exceeded 16 KiB and was truncated; inspect listed files in at most 1 parallel Read turn]\n")
	}
	b.WriteString("</unowned_delta_summary>\n")
}

func combineSlicePatches(slices []diffpack.FileSlice) string {
	var b strings.Builder
	for i := range slices {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(strings.TrimRight(slices[i].RawPatch, "\n"))
		if i < len(slices)-1 {
			b.WriteByte('\n')
		}
	}
	return b.String()
}
