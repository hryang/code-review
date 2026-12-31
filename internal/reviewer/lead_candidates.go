package reviewer

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/diffpack"
	"github.com/hryang/code-review/internal/memory"
	"github.com/hryang/code-review/internal/protocol"
)

const (
	maxCandidateClaimBytes       = 512
	maxCandidateEvidenceEffBytes = 8 * 1024
	minFallbackParagraphEffBytes = 40
	minFallbackParagraphWords    = 3
)

// RawCandidate is one normalized Review Lens finding candidate produced by the
// Go-side zero-token preprocessing pipeline before clustering.
type RawCandidate struct {
	CandidateID         string                      `json:"candidate_id"`
	LensID              string                      `json:"lens_id"`
	LensTier            string                      `json:"lens_tier"`
	Source              protocol.LensResolvedSource `json:"source"`
	UnverifiedRetry     bool                        `json:"unverified_retry,omitempty"`
	ZeroTool            bool                        `json:"zero_tool,omitempty"`
	SeverityHint        protocol.FindingSeverity    `json:"severity_hint"`
	File                string                      `json:"file"`
	StartLine           int                         `json:"start_line"`
	EndLine             int                         `json:"end_line"`
	Symbol              string                      `json:"symbol"`
	Claim               string                      `json:"claim"`
	Evidence            string                      `json:"evidence"`
	RuleOrSpecRef       string                      `json:"rule_or_spec_ref"`
	BoundaryCrossed     string                      `json:"boundary_crossed"`
	CitationUnverified  bool                        `json:"citation_unverified,omitempty"`
	MatchedExemptionIDs []string                    `json:"matched_exemption_ids,omitempty"`
}

// CandidateCluster is a connected component of same-root-cause candidates that
// must always stay together in one Lead Reviewer batch.
type CandidateCluster struct {
	ClusterID         string             `json:"cluster_id"`
	PrimaryPackage    string             `json:"primary_package"`
	Candidates        []RawCandidate     `json:"candidates"`
	MatchedPrecedents []memory.Precedent `json:"matched_precedents,omitempty"`
	CodeSnippetR0     string             `json:"code_snippet_r0,omitempty"`
	R0Path            string             `json:"r0_path,omitempty"`
	R0StartLine       int                `json:"r0_start_line,omitempty"`
	R0EndLine         int                `json:"r0_end_line,omitempty"`
	R0Form            string             `json:"r0_form,omitempty"`
	R0Truncated       bool               `json:"r0_truncated,omitempty"`
	RequiresHeavy     bool               `json:"requires_heavy"`
}

var (
	markdownHeadingRE = regexp.MustCompile(`^(#{1,6})\s+(.*)$`)
	markdownBulletRE  = regexp.MustCompile(`^([ \t]*)(?:[-*+]|\d+[.)])\s+(.*)$`)
	pathLineAnchorRE  = regexp.MustCompile(`(?m)(?:^|[\s\x60"'({\[|,;>])((?:[A-Za-z0-9_.-]+/)*[A-Za-z0-9_.-]+\.[A-Za-z0-9]+|(?:[A-Za-z0-9_.-]+/)+[A-Za-z0-9_.-]+|(?:Makefile|Dockerfile|LICENSE)):[Ll]?(\d+)(?:-(?:[Ll])?(\d+))?`)
	severityTagRE     = regexp.MustCompile(`(?i)\[(blocking|advisory|critical|informational|high|medium|low)\]`)
	ratingRE          = regexp.MustCompile(`(?i)\(\s*\d+(?:\.\d+)?\s*/\s*10\s*\)`)
	keyValueLineRE    = regexp.MustCompile(`(?i)^\s*(?:[-*+]\s+)?(?:\*\*)?(location|path|file|severity|evidence|trigger/trace|trigger|trace|proof|quote|rule_or_spec_ref|rule|spec_ref|standard|boundary_crossed|boundary|symbol|title|claim)(?:\*\*)?\s*:\s*(?:\*\*)?\s*(.*)$`)
	ruleRefRE         = regexp.MustCompile(`(?i)(docs/(?:specs|adr)/[A-Za-z0-9_./-]+\.md|CODING_STANDARDS\.md|GLOSSARY\.md|CONTRIBUTING\.md|Precedent\s+[a-z0-9][a-z0-9_-]*)`)
	boilerplateLineRE = regexp.MustCompile(`(?i)^(?:pr type:|pre-landing review:|no issues|no findings|no architectural issues|no spec issues|no standards issues|clean review|lgtm|all findings inspected|review ok|verdict:|lean:|not checked:|what this change does:|looks good)`)
)

type pathAnchor struct {
	Path      string
	StartLine int
	EndLine   int
}

type markdownEntry struct {
	heading     string
	lines       []string
	fromList    bool
	fromHeading bool
	baseIndent  int
}

type entryParser struct {
	entries []markdownEntry
	current *markdownEntry
	heading string
	inFence bool
}

func (p *entryParser) consumeLine(raw string) {
	trimmed := strings.TrimSpace(raw)
	if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
		p.inFence = !p.inFence
		p.appendCurrent(raw)
		return
	}
	if !p.inFence && p.consumeHeadingOrBullet(raw, trimmed) {
		return
	}
	if trimmed == "" {
		p.consumeBlank(raw)
		return
	}
	if p.current == nil {
		p.current = &markdownEntry{heading: p.heading, lines: []string{raw}}
		return
	}
	p.appendCurrent(raw)
}

func (p *entryParser) consumeHeadingOrBullet(raw, trimmed string) bool {
	if m := markdownHeadingRE.FindStringSubmatch(trimmed); m != nil {
		p.flush()
		p.heading = strings.TrimSpace(m[2])
		if len(findPathAnchors(p.heading)) > 0 {
			p.current = &markdownEntry{heading: p.heading, lines: []string{trimmed}, fromHeading: true}
		}
		return true
	}
	m := markdownBulletRE.FindStringSubmatch(raw)
	if m == nil {
		return false
	}
	bulletBody := strings.TrimSpace(m[2])
	if isContainerHeadingBullet(bulletBody) {
		p.flush()
		p.heading = cleanSectionLabel(bulletBody)
		return true
	}
	indent := len(strings.ReplaceAll(m[1], "\t", "    "))
	if keyValueLineRE.MatchString(strings.TrimSpace(raw)) {
		if p.current == nil {
			p.current = &markdownEntry{heading: p.heading, lines: []string{raw}, fromList: true, baseIndent: indent}
			return true
		}
		p.appendCurrent(raw)
		return true
	}
	if p.current != nil && ((p.current.fromList && indent > p.current.baseIndent) || p.current.fromHeading) {
		p.appendCurrent(raw)
		return true
	}
	p.flush()
	p.current = &markdownEntry{heading: p.heading, lines: []string{raw}, fromList: true, baseIndent: indent}
	return true
}

func (p *entryParser) consumeBlank(raw string) {
	if p.current != nil && p.current.fromHeading {
		p.appendCurrent(raw)
		return
	}
	p.flush()
}

func (p *entryParser) appendCurrent(raw string) {
	if p.current == nil {
		return
	}
	p.current.lines = append(p.current.lines, raw)
}

func (p *entryParser) flush() {
	if p.current == nil {
		return
	}
	p.entries = append(p.entries, *p.current)
	p.current = nil
}

func isContainerHeadingBullet(bulletBody string) bool {
	if bulletBody == "" || keyValueLineRE.MatchString(bulletBody) || len(findPathAnchors(bulletBody)) > 0 {
		return false
	}
	switch cleanSectionLabel(bulletBody) {
	case "findings", "issues", "verified findings":
		return true
	default:
		return false
	}
}

func cleanSectionLabel(raw string) string {
	cleaned := strings.Trim(strings.TrimSpace(raw), "*_ \t:")
	return strings.ToLower(strings.Join(strings.Fields(cleaned), " "))
}

func extractMarkdownEntries(report string) []markdownEntry {
	normalized := strings.ReplaceAll(report, "\r\n", "\n")
	var state entryParser
	for line := range strings.SplitSeq(normalized, "\n") {
		state.consumeLine(line)
	}
	state.flush()
	return state.entries
}

// NormalizeLensReports converts raw Review Lens Markdown reports into
// deterministic RawCandidates. It supports both compact structured entries
// emitted by mounted vendored lenses and free-form external SKILL.md or native
// command Markdown reports without changing their inputs.
func NormalizeLensReports(reports []LensReport, opts *LeadPrepassOptions) []RawCandidate {
	out := make([]RawCandidate, 0)
	var tiers map[string]string
	if opts != nil {
		tiers = opts.LensTiers
	}
	for i := range reports {
		rep := &reports[i]
		tier := leadCandidateTier(rep, tiers)
		entries := extractMarkdownEntries(rep.Report)
		before := len(out)
		for j := range entries {
			cand, ok := candidateFromEntry(entries[j], rep, tier, len(out)+1)
			if ok {
				out = append(out, cand)
			}
		}
		if len(out) == before {
			if cand, ok := fallbackReportCandidate(rep, tier, len(out)+1); ok {
				out = append(out, cand)
			}
		}
	}
	return out
}

func leadCandidateTier(rep *LensReport, tiers map[string]string) string {
	if rep != nil {
		if tier := strings.ToLower(strings.TrimSpace(rep.LensTier)); tier != "" {
			return tier
		}
	}
	if rep != nil && tiers != nil {
		if tier := strings.ToLower(strings.TrimSpace(tiers[rep.LensID])); tier != "" {
			return tier
		}
	}
	if rep == nil {
		return ""
	}
	return config.LensTier(rep.LensID, "")
}

var candidateDimensionTagRE = regexp.MustCompile(`(?i)\[(correctness|security|spec|architecture)\]`)

func candidateDimensionLensID(entry markdownEntry, rep *LensReport) string {
	base := ""
	if rep != nil {
		base = rep.LensID
	}
	if len(entry.lines) == 0 {
		return base
	}
	// Only inspect the entry's leading line/heading for the optional primary
	// dimension tag so source excerpts mentioning e.g. [security] do not
	// reclassify a candidate.
	sample := entry.lines[0]
	if entry.heading != "" {
		sample = entry.heading + "\n" + sample
	}
	if m := candidateDimensionTagRE.FindStringSubmatch(sample); len(m) == 2 {
		tag := strings.ToLower(m[1])
		if tag != base && (rep == nil || !slices.Contains(rep.AbsorbedLenses, tag)) {
			return base
		}
		return tag
	}
	return base
}

func candidateFromEntry(entry markdownEntry, rep *LensReport, tier string, seq int) (RawCandidate, bool) {
	fields := parseEntryFields(entry)
	anchor, hasAnchor := primaryEntryAnchor(entry, &fields)
	claim := cleanCandidateClaim(fields.claim)
	if claim == "" {
		claim = cleanCandidateClaim(extractEntryClaim(entry, &fields))
	}
	evidence := resolveEntryEvidence(entry, &fields)
	evidenceMeaningful := meaningfulEvidence(evidence)
	if claim == "" && evidenceMeaningful {
		claim = firstEvidenceClaim(evidence)
	}
	isFindingShape := hasAnchor || fields.structured || fields.severityExplicit
	if !isFindingShape && !isSubstantiveFallback(evidence) {
		return RawCandidate{}, false
	}
	if !evidenceMeaningful {
		evidence = ""
	}
	cand := RawCandidate{
		CandidateID:     fmt.Sprintf("candidate-%03d", seq),
		LensID:          candidateDimensionLensID(entry, rep),
		LensTier:        tier,
		Source:          rep.Source,
		UnverifiedRetry: rep.UnverifiedRetry,
		ZeroTool:        rep.ZeroTool,
		SeverityHint:    resolveSeverityHint(&fields, claim),
		File:            "",
		StartLine:       0,
		EndLine:         0,
		Symbol:          strings.TrimSpace(fields.symbol),
		Claim:           capPromptText(claim, maxCandidateClaimBytes),
		Evidence:        capPromptText(evidence, maxCandidateEvidenceEffBytes),
		RuleOrSpecRef:   normalizeOptionalField(fields.ruleRef),
		BoundaryCrossed: normalizeOptionalField(fields.boundary),
	}
	if hasAnchor {
		cand.File = anchor.Path
		cand.StartLine = anchor.StartLine
		cand.EndLine = anchor.EndLine
	}
	if cand.RuleOrSpecRef == "" {
		cand.RuleOrSpecRef = findRuleRef(strings.Join(entry.lines, "\n"))
	}
	return cand, true
}

func fallbackReportCandidate(rep *LensReport, tier string, seq int) (RawCandidate, bool) {
	trimmed := strings.TrimSpace(rep.Report)
	if !isSubstantiveFallback(trimmed) {
		return RawCandidate{}, false
	}
	return RawCandidate{
		CandidateID:  fmt.Sprintf("candidate-%03d", seq),
		LensID:       rep.LensID,
		LensTier:     tier,
		Source:       rep.Source,
		ZeroTool:     rep.ZeroTool,
		SeverityHint: protocol.SeverityAdvisory,
		Claim:        capPromptText(firstEvidenceClaim(trimmed), maxCandidateClaimBytes),
		Evidence:     capPromptText(trimmed, maxCandidateEvidenceEffBytes),
	}, true
}

type entryFields struct {
	claim            string
	evidence         string
	ruleRef          string
	boundary         string
	symbol           string
	severity         protocol.FindingSeverity
	severityExplicit bool
	structured       bool
	pipeStructured   bool
	explicitEvidence bool
	keyLocation      *pathAnchor
}

func parseEntryFields(entry markdownEntry) entryFields {
	var fields entryFields
	for _, line := range entry.lines {
		if parsed, ok := parsePipeEntryLine(line); ok {
			mergePipeFields(&fields, &parsed)
		}
		if kv, ok := parseKeyValueLine(line); ok {
			applyKeyValue(&fields, kv)
		}
	}
	if fields.severity == "" {
		text := entryText(entry)
		if detected := detectSeverityFromText(text); detected != "" && meaningfulSeverityText(strings.Join(entry.lines, "\n")) {
			fields.severity = detected
			fields.severityExplicit = true
		}
	}
	return fields
}

func meaningfulSeverityText(text string) bool {
	if !meaningfulEvidence(text) {
		return false
	}
	for line := range strings.SplitSeq(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		body := strings.TrimSpace(strings.TrimLeft(trimmed, "-*+> \t"))
		if body == "" || boilerplateLineRE.MatchString(body) || isNegatedSeverityLine(body) {
			continue
		}
		if meaningfulEvidence(body) {
			return true
		}
	}
	return false
}

func isNegatedSeverityLine(body string) bool {
	lower := strings.ToLower(body)
	for _, token := range []string{"no blocking", "no critical", "no high", "no advisory", "no issues", "no findings"} {
		if strings.Contains(lower, token) {
			return true
		}
	}
	return false
}

func mergePipeFields(fields, parsed *entryFields) {
	if parsed.claim != "" && fields.claim == "" {
		fields.claim = parsed.claim
	}
	if parsed.explicitEvidence && !fields.explicitEvidence {
		fields.explicitEvidence = true
		fields.evidence = parsed.evidence
	} else if parsed.evidence != "" && fields.evidence == "" {
		fields.evidence = parsed.evidence
	}
	if parsed.ruleRef != "" && fields.ruleRef == "" {
		fields.ruleRef = parsed.ruleRef
	}
	if parsed.boundary != "" && fields.boundary == "" {
		fields.boundary = parsed.boundary
	}
	if parsed.severity != "" && fields.severity == "" {
		fields.severity = parsed.severity
		fields.severityExplicit = true
	}
	if parsed.keyLocation != nil && fields.keyLocation == nil {
		fields.keyLocation = parsed.keyLocation
	}
	fields.structured = true
	fields.pipeStructured = true
}

type keyValue struct {
	key   string
	value string
}

func parseKeyValueLine(line string) (keyValue, bool) {
	m := keyValueLineRE.FindStringSubmatch(strings.TrimSpace(line))
	if m == nil {
		return keyValue{}, false
	}
	key := strings.ToLower(strings.TrimSpace(m[1]))
	value := strings.TrimSpace(m[2])
	return keyValue{key: key, value: value}, true
}

func applyKeyValue(fields *entryFields, kv keyValue) {
	switch kv.key {
	case "location", "path", "file":
		if fields.keyLocation == nil {
			if anchors := findPathAnchors(kv.value); len(anchors) > 0 {
				anchor := anchors[0]
				fields.keyLocation = &anchor
			}
		}
	case "severity":
		fields.severityExplicit = true
		if kv.value != "" {
			fields.severity = parseSeverityToken(kv.value)
		}
	case "evidence", "trigger/trace", "trigger", "trace", "proof", "quote":
		fields.explicitEvidence = true
		if kv.value != "" {
			if fields.evidence != "" {
				fields.evidence += "\n"
			}
			fields.evidence += kv.value
		}
	case "rule_or_spec_ref", "rule", "spec_ref", "standard":
		if fields.ruleRef == "" {
			fields.ruleRef = kv.value
		}
	case "boundary_crossed", "boundary":
		if fields.boundary == "" {
			fields.boundary = kv.value
		}
	case "symbol":
		if fields.symbol == "" {
			fields.symbol = kv.value
		}
	case "title", "claim":
		if fields.claim == "" {
			fields.claim = kv.value
		}
	}
	fields.structured = true
}

func parsePipeEntryLine(line string) (entryFields, bool) {
	bullet := markdownBulletRE.FindStringSubmatch(line)
	if bullet == nil {
		return entryFields{}, false
	}
	body := strings.TrimSpace(bullet[2])
	if !strings.Contains(body, "|") {
		return entryFields{}, false
	}
	parts := strings.Split(body, "|")
	if len(parts) < 2 || strings.TrimSpace(parts[len(parts)-1]) == tripleDash {
		return entryFields{}, false
	}
	var fields entryFields
	fields.structured = true
	fields.pipeStructured = true
	head := strings.TrimSpace(parts[0])
	fields.severity, fields.severityExplicit = parseExplicitSeverity(head)
	if anchors := findPathAnchors(head); len(anchors) > 0 {
		anchor := anchors[0]
		fields.keyLocation = &anchor
	}
	fields.claim = cleanCandidateClaim(parts[1])
	for i := 2; i < len(parts); i++ {
		part := strings.TrimSpace(parts[i])
		if part == "" {
			continue
		}
		key, value, found := strings.Cut(part, ":")
		if !found {
			applyPipeBareField(&fields, part)
			continue
		}
		cleanKey := strings.ToLower(strings.Trim(strings.TrimSpace(key), "* "))
		cleanValue := strings.TrimSpace(strings.Trim(value, "* "))
		applyKeyValue(&fields, keyValue{key: cleanKey, value: cleanValue})
	}
	if fields.claim == "" {
		fields.claim = cleanCandidateClaim(head)
	}
	return fields, true
}

func applyPipeBareField(fields *entryFields, part string) {
	if fields.claim == "" {
		fields.claim = cleanCandidateClaim(part)
		return
	}
	if fields.evidence == "" {
		fields.evidence = part
		fields.explicitEvidence = true
	}
}

func primaryEntryAnchor(entry markdownEntry, fields *entryFields) (pathAnchor, bool) {
	if fields.keyLocation != nil {
		return *fields.keyLocation, true
	}
	var parts []string
	if entry.heading != "" && !entry.fromHeading {
		parts = append(parts, entry.heading)
	}
	parts = append(parts, entry.lines...)
	anchors := findPathAnchors(strings.Join(parts, "\n"))
	if len(anchors) == 0 {
		return pathAnchor{}, false
	}
	return anchors[0], true
}

func resolveEntryEvidence(entry markdownEntry, fields *entryFields) string {
	if fields.explicitEvidence || fields.pipeStructured {
		return strings.TrimSpace(fields.evidence)
	}
	body := entryEvidenceBody(entry)
	if body != "" {
		return strings.TrimSpace(body)
	}
	if entry.fromList {
		remainder := entryLineRemainder(entry.lines)
		if isSubstantiveFallback(remainder) {
			return strings.TrimSpace(remainder)
		}
	}
	return ""
}

func entryEvidenceBody(entry markdownEntry) string {
	lines := entry.lines
	if entry.fromHeading && len(lines) > 0 {
		lines = lines[1:]
	}
	varying := make([]string, 0, len(lines))
	for _, line := range lines {
		if strings.TrimSpace(line) != "" {
			varying = append(varying, strings.TrimRight(line, " \t"))
		}
	}
	return strings.Join(varying, "\n")
}

func entryLineRemainder(lines []string) string {
	for _, raw := range lines {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		text := cleanCandidateClaim(raw)
		if text != "" {
			return text
		}
	}
	return ""
}

func entryText(entry markdownEntry) string {
	var b strings.Builder
	if entry.heading != "" && !entry.fromHeading {
		b.WriteString(entry.heading)
		b.WriteByte('\n')
	}
	for _, line := range entry.lines {
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return b.String()
}

func extractEntryClaim(entry markdownEntry, fields *entryFields) string {
	if fields.claim != "" {
		return fields.claim
	}
	if entry.fromHeading && len(entry.lines) > 0 {
		if claim := cleanCandidateClaim(entry.lines[0]); claim != "" {
			return claim
		}
	}
	if entry.heading != "" && !isGenericHeading(entry.heading) {
		return cleanCandidateClaim(entry.heading)
	}
	for _, line := range entry.lines {
		if claim := cleanCandidateClaim(line); claim != "" {
			return claim
		}
	}
	return ""
}

func resolveSeverityHint(fields *entryFields, claim string) protocol.FindingSeverity {
	if fields.severity != "" {
		return fields.severity
	}
	if detected := detectSeverityFromText(claim); detected != "" && meaningfulSeverityText(claim) {
		return detected
	}
	return protocol.SeverityAdvisory
}

func parseExplicitSeverity(text string) (protocol.FindingSeverity, bool) {
	if m := severityTagRE.FindStringSubmatch(text); m != nil {
		return mapSeverityWord(m[1]), true
	}
	lower := strings.ToLower(strings.TrimSpace(text))
	switch {
	case strings.HasPrefix(lower, "blocking"), strings.HasPrefix(lower, "critical"),
		strings.HasPrefix(lower, "advisory"), strings.HasPrefix(lower, "informational"):
		return mapSeverityWord(lower), true
	default:
		return "", false
	}
}

func detectSeverityFromText(text string) protocol.FindingSeverity {
	if m := severityTagRE.FindStringSubmatch(text); m != nil {
		return mapSeverityWord(m[1])
	}
	lower := strings.ToLower(text)
	if containsBlockingToken(lower) {
		return protocol.SeverityBlocking
	}
	return ""
}

func containsBlockingToken(lower string) bool {
	for _, token := range []string{"must fix", "blocking", "critical"} {
		idx := strings.Index(lower, token)
		if idx < 0 {
			continue
		}
		before := runeBefore(lower, idx)
		if before != '-' && before != '_' && !unicode.IsLetter(before) {
			return true
		}
	}
	return false
}

func runeBefore(s string, idx int) rune {
	if idx <= 0 {
		return 0
	}
	runes := []rune(s[:idx])
	if len(runes) == 0 {
		return 0
	}
	return runes[len(runes)-1]
}

func mapSeverityWord(word string) protocol.FindingSeverity {
	switch strings.ToLower(strings.TrimSpace(word)) {
	case "blocking", "critical", "high", "must fix":
		return protocol.SeverityBlocking
	default:
		return protocol.SeverityAdvisory
	}
}

func parseSeverityToken(value string) protocol.FindingSeverity {
	if sev, ok := parseExplicitSeverity(value); ok {
		return sev
	}
	if detected := detectSeverityFromText(value); detected != "" {
		return detected
	}
	return protocol.SeverityAdvisory
}

func findPathAnchors(text string) []pathAnchor {
	matches := pathLineAnchorRE.FindAllStringSubmatch(text, -1)
	out := make([]pathAnchor, 0, len(matches))
	for _, match := range matches {
		if len(match) < 4 {
			continue
		}
		if strings.Contains(match[1], "://") {
			continue
		}
		norm := diffpack.NormalizeRepoPath(match[1])
		if norm == "" {
			continue
		}
		start, err := strconv.Atoi(match[2])
		if err != nil || start <= 0 {
			continue
		}
		end := start
		if match[3] != "" {
			if parsedEnd, endErr := strconv.Atoi(match[3]); endErr == nil && parsedEnd >= start {
				end = parsedEnd
			}
		}
		out = append(out, pathAnchor{Path: norm, StartLine: start, EndLine: end})
	}
	return out
}

func cleanCandidateClaim(raw string) string {
	text := strings.TrimSpace(raw)
	if text == "" {
		return ""
	}
	text = strings.TrimLeft(text, "# \t")
	if m := markdownBulletRE.FindStringSubmatch(text); m != nil {
		text = m[2]
	}
	text = pathLineAnchorRE.ReplaceAllStringFunc(text, func(match string) string {
		if len(findPathAnchors(match)) > 0 {
			return " "
		}
		return match
	})
	text = severityTagRE.ReplaceAllString(text, " ")
	text = ratingRE.ReplaceAllString(text, " ")
	text = strings.ReplaceAll(text, "**", "")
	text = strings.ReplaceAll(text, "__", "")
	text = strings.ReplaceAll(text, "`", "")
	text = strings.TrimSpace(text)
	text = strings.TrimLeft(text, "-:–—| \t")
	text = strings.TrimRight(text, "-:–—| \t")
	text = strings.Join(strings.Fields(text), " ")
	if boilerplateLineRE.MatchString(text) {
		return ""
	}
	return text
}

func meaningfulEvidence(evidence string) bool {
	trimmed := strings.TrimSpace(evidence)
	if trimmed == "" {
		return false
	}
	withoutAnchors := pathLineAnchorRE.ReplaceAllStringFunc(trimmed, func(match string) string {
		if len(findPathAnchors(match)) > 0 {
			return " "
		}
		return match
	})
	withoutAnchors = severityTagRE.ReplaceAllString(withoutAnchors, " ")
	withoutAnchors = ratingRE.ReplaceAllString(withoutAnchors, " ")
	withoutAnchors = strings.Trim(withoutAnchors, " \t\r\n-–—:|`*")
	if withoutAnchors == "" {
		return false
	}
	hasLetter := false
	for _, r := range withoutAnchors {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			hasLetter = true
			break
		}
	}
	return hasLetter
}

func firstEvidenceClaim(evidence string) string {
	for line := range strings.SplitSeq(evidence, "\n") {
		cleaned := cleanCandidateClaim(line)
		if cleaned != "" {
			return cleaned
		}
	}
	return cleanCandidateClaim(evidence)
}

func isSubstantiveFallback(text string) bool {
	cleanedLines := make([]string, 0)
	for line := range strings.SplitSeq(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, "```") {
			continue
		}
		if boilerplateLineRE.MatchString(strings.TrimLeft(trimmed, "-*+> \t")) {
			continue
		}
		cleanedLines = append(cleanedLines, trimmed)
	}
	joined := strings.TrimSpace(strings.Join(cleanedLines, "\n"))
	if joined == "" {
		return false
	}
	if boilerplateLineRE.MatchString(joined) {
		return false
	}
	if len(strings.Fields(joined)) < minFallbackParagraphWords {
		return false
	}
	return diffpack.EffectivePromptBytes(joined) >= minFallbackParagraphEffBytes
}

func isGenericHeading(heading string) bool {
	lower := strings.ToLower(strings.TrimSpace(strings.Trim(heading, "#: ")))
	switch lower {
	case "findings", "issues", "spec", "standards", "correctness", "security", "simplification",
		"architecture", "verification", "summary", "review", "spec review axis", "standards review axis",
		"simplification & lean review", "pre-landing correctness review":
		return true
	}
	return boilerplateLineRE.MatchString(heading)
}

func findRuleRef(text string) string {
	m := ruleRefRE.FindStringSubmatch(text)
	if m == nil {
		return ""
	}
	return strings.TrimSpace(m[1])
}

func normalizeOptionalField(value string) string {
	trimmed := strings.TrimSpace(value)
	switch strings.ToLower(trimmed) {
	case "", "-", "none", "n/a", "na", "nil", "—":
		return ""
	default:
		return trimmed
	}
}

const leadPromptTruncSuffix = "\n[... truncated by Lead preprocessing]"

func capPromptText(text string, maxEffBytes int) string {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" || maxEffBytes < 0 {
		return trimmed
	}
	if diffpack.EffectivePromptBytes(trimmed) <= maxEffBytes {
		return trimmed
	}
	suffixEff := diffpack.EffectivePromptBytes(leadPromptTruncSuffix)
	if maxEffBytes <= suffixEff {
		return ""
	}
	cut, _ := diffpack.CutDualCapLineAndUTF8Safe(trimmed, maxEffBytes-suffixEff, len(trimmed))
	cut = strings.TrimRight(cut, " \t\r\n")
	if cut == "" {
		return ""
	}
	return cut + leadPromptTruncSuffix
}
