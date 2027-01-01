package reviewer

import (
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/hryang/code-review/internal/diffpack"
	"github.com/hryang/code-review/internal/memory"
	"github.com/hryang/code-review/internal/protocol"
)

const (
	gateHunkPadLines    = 5
	gateClusterLineDist = 6
)

type lineSpan struct {
	start int
	end   int
}

type candidateCluster struct {
	ID            string
	Package       string
	File          string
	StartLine     int
	EndLine       int
	MaxPriority   int
	MaxConfidence float64
	Dimensions    []string
	Hunters       []string
	CrossFamily   bool
	Findings      []hunterCandidate
}

type gateResult struct {
	Clusters       []candidateCluster
	Suppressed     []protocol.SuppressedFinding
	RawCount       int
	ValidCount     int
	DroppedOffDiff int
	Dropped        []protocol.Stage2ADroppedEntry
}

var (
	diffHunkHeaderRE = regexp.MustCompile(`^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@`)
	identTokenRE     = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]{4,}`)
)

func runDeterministicGate(plan *ChangePlan, raw []hunterCandidate) gateResult {
	res := gateResult{RawCount: len(raw), Dropped: []protocol.Stage2ADroppedEntry{}}
	recordDrop := func(rawFile string, line int, reason, precedentID string) {
		res.Dropped = append(res.Dropped, protocol.Stage2ADroppedEntry{
			File: rawFile, Line: max(0, line), CandidateCount: 1, Reason: reason, PrecedentID: precedentID,
		})
	}
	if len(raw) == 0 {
		return res
	}

	hunksByFile, deletedFiles, symbols := indexDiffCausality(plan.NetDiff)
	changedSet := make(map[string]bool, len(plan.ChangedFiles))
	for _, f := range plan.ChangedFiles {
		if norm := normalizeRepoPath(f); norm != "" {
			changedSet[norm] = true
		}
	}

	lineCountCache := make(map[string]int)
	var survivors []gatedCandidate

	for i := range raw {
		c := raw[i]
		norm := normalizeRepoPath(c.File)
		if norm == "" {
			recordDrop(c.File, c.StartLine, "invalid_file", "")
			continue
		}
		isDeleted := deletedFiles[norm]
		lineCount, exists := probeFileLineCount(plan, norm, isDeleted, lineCountCache)
		if !exists {
			if changedSet[norm] {
				recordDrop(norm, c.StartLine, "missing_content", "")
			} else {
				recordDrop(norm, c.StartLine, "invalid_file", "")
			}
			continue
		}
		if lineCount == 0 {
			recordDrop(norm, c.StartLine, "missing_content", "")
			continue
		}
		c.File = norm
		c.StartLine, c.EndLine = clampCandidateLines(c.StartLine, c.EndLine, lineCount)

		onDiff := isOnDiff(norm, c.StartLine, c.EndLine, hunksByFile, changedSet, isDeleted)
		citesDiff := citesDiffCausality(&c, changedSet, symbols)
		if !onDiff && !citesDiff {
			res.DroppedOffDiff++
			recordDrop(norm, c.StartLine, "off_diff", "")
			continue
		}

		if sup, matched := matchExemptionPrecedent(plan.Precedents, &c); matched {
			res.Suppressed = append(res.Suppressed, sup)
			recordDrop(norm, c.StartLine, "precedent", sup.PrecedentID)
			continue
		}

		res.ValidCount++
		survivors = append(survivors, gatedCandidate{
			cand:   c,
			onDiff: onDiff,
		})
	}

	res.Clusters = clusterCandidates(survivors)
	return res
}

type gatedCandidate struct {
	cand   hunterCandidate
	onDiff bool
}

func indexDiffCausality(netDiff string) (hunks map[string][]lineSpan, deleted, symbols map[string]bool) {
	hunks = make(map[string][]lineSpan)
	deleted = make(map[string]bool)
	symbols = make(map[string]bool)

	var cur string
	for line := range strings.SplitSeq(netDiff, "\n") {
		if strings.HasPrefix(line, "diff --git ") {
			_, newP := diffpack.ParseGitDiffPaths(line)
			cur = newP
			continue
		}
		if cur == "" {
			continue
		}
		if strings.HasPrefix(line, "deleted file mode") {
			deleted[cur] = true
			continue
		}
		if m := diffHunkHeaderRE.FindStringSubmatch(line); len(m) == 5 {
			if sp, ok := parseDiffHunkSpan(m); ok {
				hunks[cur] = append(hunks[cur], sp)
			}
			if rest := line[len(m[0]):]; strings.TrimSpace(rest) != "" {
				extractDiffSymbols(rest, symbols)
			}
			continue
		}
		extractDiffLineSymbols(line, symbols)
	}
	return hunks, deleted, symbols
}

func parseDiffHunkSpan(m []string) (lineSpan, bool) {
	start, err := strconv.Atoi(m[3])
	if err != nil {
		return lineSpan{}, false
	}
	span := 1
	if m[4] != "" {
		if n, parseErr := strconv.Atoi(m[4]); parseErr == nil {
			span = max(1, n)
		}
	}
	return lineSpan{start: max(1, start), end: max(1, start) + span - 1}, true
}

func extractDiffLineSymbols(line string, symbols map[string]bool) {
	isMod := (strings.HasPrefix(line, "+") && !strings.HasPrefix(line, "+++")) ||
		(strings.HasPrefix(line, "-") && !strings.HasPrefix(line, "---"))
	if isMod {
		extractDiffSymbols(line[1:], symbols)
		return
	}
	if strings.HasPrefix(line, " ") && isDeclContextLine(line[1:]) {
		extractDiffSymbols(line[1:], symbols)
	}
}

func extractDiffSymbols(text string, symbols map[string]bool) {
	for _, tok := range identTokenRE.FindAllString(text, -1) {
		if !isCommonCodeKeyword(tok) {
			symbols[tok] = true
		}
	}
}

func isDeclContextLine(line string) bool {
	trimmed := strings.TrimSpace(line)
	for _, prefix := range []string{"func ", "fn ", "pub fn ", "def ", "async def ", "class ", "type ", "struct ", "interface "} {
		if strings.HasPrefix(trimmed, prefix) {
			return true
		}
	}
	return false
}

func isCommonCodeKeyword(tok string) bool {
	switch strings.ToLower(tok) {
	case "return", statusError, "string", "struct", "interface", "package", "import", "const",
		"false", "elseif", "switch", "default", "break", "continue", "defer", "range",
		"select", "function", "class", "async", "await", "export", "public", "private",
		"static", "final", "value", "index", "count", "bytes", "lines", "context", "result":
		return true
	default:
		return false
	}
}

func probeFileLineCount(plan *ChangePlan, rel string, isDeleted bool, cache map[string]int) (int, bool) {
	if n, ok := cache[rel]; ok {
		return n, n >= 0
	}
	src := plan.TreeFS
	if isDeleted && plan.OldTreeFS != nil {
		src = plan.OldTreeFS
	}
	var body string
	if src != nil {
		if data, err := fs.ReadFile(src, rel); err == nil {
			body = string(data)
		}
	}
	if body == "" && !isDeleted {
		body = readPlanFile(nil, plan.RepoRoot, rel)
	}
	if body == "" {
		if src != nil {
			if info, err := fs.Stat(src, rel); err == nil && !info.IsDir() {
				cache[rel] = 0
				return 0, true
			}
		}
		cache[rel] = -1
		return 0, false
	}
	lines := strings.Count(body, "\n") + 1
	cache[rel] = lines
	return lines, true
}

func clampCandidateLines(start, end, lineCount int) (s, e int) {
	s, e = start, end
	if s <= 0 && e > 0 {
		s = e
	}
	if e <= 0 && s > 0 {
		e = s
	}
	if s <= 0 {
		s, e = 1, 1
	}
	if e < s {
		s, e = e, s
	}
	if lineCount > 0 {
		if s > lineCount {
			s = lineCount
		}
		if e > lineCount {
			e = lineCount
		}
	}
	return s, e
}

func isOnDiff(rel string, start, end int, hunks map[string][]lineSpan, changed map[string]bool, isDeleted bool) bool {
	if isDeleted {
		return true
	}
	spans := hunks[rel]
	if len(spans) == 0 {
		return changed[rel]
	}
	for _, sp := range spans {
		if start <= sp.end+gateHunkPadLines && end >= max(1, sp.start-gateHunkPadLines) {
			return true
		}
	}
	return false
}

func citesDiffCausality(c *hunterCandidate, changed, symbols map[string]bool) bool {
	blob := c.Summary + "\n" + c.Evidence + "\n" + c.Title
	for rel := range changed {
		if rel == c.File {
			continue
		}
		if strings.Contains(blob, rel) {
			return true
		}
		base := path.Base(rel)
		if len(base) >= 6 && strings.Contains(blob, base) {
			return true
		}
	}
	for _, tok := range identTokenRE.FindAllString(blob, -1) {
		if symbols[tok] {
			return true
		}
	}
	return false
}

func matchExemptionPrecedent(precedents []memory.Precedent, c *hunterCandidate) (protocol.SuppressedFinding, bool) {
	blob := strings.ToLower(c.Title + " " + c.Summary + " " + c.Evidence + " " + c.RuleOrSpecRef)
	for i := range precedents {
		p := &precedents[i]
		if p.Kind != protocol.PrecedentKindExemption {
			continue
		}
		if !precedentScopeMatches(p, c) {
			continue
		}
		matched := strings.Contains(strings.ToLower(c.RuleOrSpecRef), strings.ToLower(p.ID))
		if !matched {
			matched = precedentBodyMatches(p.Body, blob)
		}
		if matched {
			return protocol.SuppressedFinding{
				PrecedentID: p.ID,
				Lens:        c.Dimension,
				Reason:      truncateUTF8Bytes(collapseWhitespace(p.Body), 180),
				File:        c.File,
				StartLine:   c.StartLine,
				EndLine:     c.EndLine,
			}, true
		}
	}
	return protocol.SuppressedFinding{}, false
}

func precedentScopeMatches(p *memory.Precedent, c *hunterCandidate) bool {
	if len(p.Scope) == 0 {
		return true
	}
	scopeHit := false
	for _, raw := range p.Scope {
		pat := strings.TrimSpace(raw)
		if pat == "" {
			continue
		}
		if ok, _ := path.Match(pat, c.File); ok || strings.HasPrefix(c.File, strings.TrimSuffix(pat, "*")) {
			scopeHit = true
			break
		}
		if pat == path.Dir(c.File) || pat == "." || pat == "*" || pat == "**" {
			scopeHit = true
			break
		}
	}
	if !scopeHit {
		return false
	}
	if p.LineStart > 0 && p.LineEnd >= p.LineStart {
		return c.StartLine <= p.LineEnd && c.EndLine >= p.LineStart
	}
	return true
}

func precedentBodyMatches(body, blob string) bool {
	hits := 0
	seen := make(map[string]bool)
	for _, tok := range identTokenRE.FindAllString(strings.ToLower(body), -1) {
		if seen[tok] || isCommonCodeKeyword(tok) {
			continue
		}
		seen[tok] = true
		if strings.Contains(blob, tok) {
			hits++
			if hits >= 2 {
				return true
			}
		}
	}
	return false
}

func clusterCandidates(items []gatedCandidate) []candidateCluster {
	if len(items) == 0 {
		return nil
	}
	ordered := slices.Clone(items)
	slices.SortFunc(ordered, func(a, b gatedCandidate) int {
		if a.cand.File != b.cand.File {
			return strings.Compare(a.cand.File, b.cand.File)
		}
		if a.cand.StartLine != b.cand.StartLine {
			return a.cand.StartLine - b.cand.StartLine
		}
		return a.cand.Priority - b.cand.Priority
	})

	clusters := make([]candidateCluster, 0)
	for i := range ordered {
		c := ordered[i].cand
		placed := false
		for j := range clusters {
			cl := &clusters[j]
			if cl.File != c.File {
				continue
			}
			if c.StartLine <= cl.EndLine+gateClusterLineDist && c.EndLine >= max(1, cl.StartLine-gateClusterLineDist) {
				mergeIntoCluster(cl, &c)
				placed = true
				break
			}
		}
		if !placed {
			clusters = append(clusters, candidateCluster{
				ID:            fmt.Sprintf("C-%03d", len(clusters)+1),
				Package:       packageDirOf(c.File),
				File:          c.File,
				StartLine:     c.StartLine,
				EndLine:       c.EndLine,
				MaxPriority:   c.Priority,
				MaxConfidence: c.Confidence,
				Dimensions:    uniqueAppend(nil, c.Dimension),
				Hunters:       uniqueAppend(nil, hunterMetadataID(c.HunterID, c.LCUID)),
				Findings:      []hunterCandidate{c},
			})
		}
	}
	return clusters
}

func mergeIntoCluster(cl *candidateCluster, c *hunterCandidate) {
	if c.StartLine < cl.StartLine {
		cl.StartLine = c.StartLine
	}
	if c.EndLine > cl.EndLine {
		cl.EndLine = c.EndLine
	}
	if c.Priority < cl.MaxPriority {
		cl.MaxPriority = c.Priority
	}
	if c.Confidence > cl.MaxConfidence {
		cl.MaxConfidence = c.Confidence
	}
	cl.Dimensions = uniqueAppend(cl.Dimensions, c.Dimension)
	prevRunner := cl.Findings[0].RunnerName
	if c.RunnerName != "" && prevRunner != "" && !strings.EqualFold(c.RunnerName, prevRunner) {
		cl.CrossFamily = true
	}
	cl.Hunters = uniqueAppend(cl.Hunters, hunterMetadataID(c.HunterID, c.LCUID))
	cl.Findings = append(cl.Findings, *c)
}

func uniqueAppend(dst []string, val string) []string {
	v := strings.TrimSpace(val)
	if v == "" || slices.Contains(dst, v) {
		return dst
	}
	return append(dst, v)
}

func hunterMetadataID(hunterID, lcuID string) string {
	h := strings.TrimSpace(hunterID)
	l := strings.TrimSpace(lcuID)
	if l != "" && l != "global" {
		if h == "" {
			return l
		}
		return h + ":" + l
	}
	return h
}
