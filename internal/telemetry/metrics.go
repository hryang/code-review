package telemetry

import (
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/hryang/code-review/internal/diffpack"
	"github.com/hryang/code-review/internal/protocol"
)

const nearDuplicateLineWindow = 20

// OutcomeMetrics summarizes final-ledger quality metrics recorded in outcomes.jsonl.
type OutcomeMetrics struct {
	NearDuplicatePairs    int
	NearDuplicateRate     float64
	ArchCrossBoundaryRate float64
	LateBlockingFindings  int
	ArchitectureFindings  int
}

var repoPathRE = regexp.MustCompile(`(?i)(?:[a-z0-9_.-]+/)*[a-z0-9_.-]+\.(?:go|py|ts|tsx|js|jsx|mjs|cjs|java|kt|kts|rs|c|h|cc|cpp|hpp|cs|rb|php|swift|scala|sql|proto|yaml|yml|json|toml|md|rst|adoc|txt|sh|bash|zsh|ps1|html|css|scss|lua|dart|ex|exs|erl|hs|clj|vue|svelte)\b`)

// ComputeOutcomeMetrics calculates final-ledger near-duplicate, architecture
// cross-boundary, and late-blocking metrics from persisted Findings.
func ComputeOutcomeMetrics(findings []protocol.Finding) OutcomeMetrics {
	pairs := countNearDuplicatePairs(findings)
	rate := 0.0
	if len(findings) > 0 {
		rate = float64(pairs) / float64(len(findings))
	}
	archTotal, archCross := countArchFindings(findings)
	archRate := 0.0
	if archTotal > 0 {
		archRate = float64(archCross) / float64(archTotal)
	}
	lateBlocking := 0
	for i := range findings {
		f := &findings[i]
		if (f.Severity == protocol.SeverityBlocking && f.OpenedRound > 1) || f.LateBlocking {
			lateBlocking++
		}
	}
	return OutcomeMetrics{
		NearDuplicatePairs:    pairs,
		NearDuplicateRate:     rate,
		ArchCrossBoundaryRate: archRate,
		LateBlockingFindings:  lateBlocking,
		ArchitectureFindings:  archTotal,
	}
}

func countNearDuplicatePairs(findings []protocol.Finding) int {
	pairs := 0
	for i := range findings {
		for j := i + 1; j < len(findings); j++ {
			if isNearDuplicatePair(&findings[i], &findings[j]) {
				pairs++
			}
		}
	}
	return pairs
}

func isNearDuplicatePair(a, b *protocol.Finding) bool {
	if a == nil || b == nil {
		return false
	}
	fileA := normalizeMetricPath(a.File)
	if fileA == "" || fileA != normalizeMetricPath(b.File) {
		return false
	}
	if !differentLensSets(a.Lenses, b.Lenses) {
		return false
	}
	return lineRangesWithinWindow(a.StartLine, a.EndLine, b.StartLine, b.EndLine, nearDuplicateLineWindow)
}

func normalizeMetricPath(raw string) string {
	trimmed := strings.TrimSpace(strings.ReplaceAll(raw, "\\", "/"))
	trimmed = strings.TrimPrefix(trimmed, "./")
	if trimmed == "" || trimmed == "." {
		return ""
	}
	return path.Clean(trimmed)
}

func differentLensSets(a, b []string) bool {
	setA := normalizedLensSet(a)
	setB := normalizedLensSet(b)
	if len(setA) == 0 || len(setB) == 0 {
		return false
	}
	if len(setA) != len(setB) {
		return true
	}
	for i := range setA {
		if setA[i] != setB[i] {
			return true
		}
	}
	return false
}

func normalizedLensSet(lenses []string) []string {
	out := make([]string, 0, len(lenses))
	seen := make(map[string]bool, len(lenses))
	for _, raw := range lenses {
		lens := strings.TrimSpace(raw)
		if lens == "" || seen[lens] {
			continue
		}
		seen[lens] = true
		out = append(out, lens)
	}
	slices.Sort(out)
	return out
}

func lineRangesWithinWindow(s1, e1, s2, e2, window int) bool {
	start1, end1, ok1 := normalizedLineRange(s1, e1)
	start2, end2, ok2 := normalizedLineRange(s2, e2)
	if !ok1 && !ok2 {
		return true
	}
	if !ok1 || !ok2 {
		return false
	}
	return start1 <= end2+window && start2 <= end1+window
}

func normalizedLineRange(start, end int) (startLine, endLine int, ok bool) {
	if start <= 0 && end <= 0 {
		return 0, 0, false
	}
	if start <= 0 {
		start = end
	}
	if end < start {
		end = start
	}
	return start, end, true
}

func countArchFindings(findings []protocol.Finding) (total, cross int) {
	for i := range findings {
		f := &findings[i]
		if !slices.Contains(f.Lenses, "architecture") {
			continue
		}
		total++
		if architectureCrossesBoundary(f) {
			cross++
		}
	}
	return total, cross
}

func architectureCrossesBoundary(f *protocol.Finding) bool {
	refs := referencedRepoPaths(f)
	if len(refs) == 0 {
		return false
	}
	docRefs := 0
	moduleKeys := make(map[string]bool)
	for _, ref := range refs {
		if diffpack.IsDocPath(ref) {
			docRefs++
			continue
		}
		if diffpack.IsLockfilePath(ref) || diffpack.IsManifestPath(ref) {
			continue
		}
		if !looksLikeImplementationPath(ref) {
			continue
		}
		module := path.Dir(ref)
		if module == "" {
			module = "."
		}
		moduleKeys[module] = true
	}
	if docRefs > 0 && len(moduleKeys) > 0 {
		return true
	}
	return len(moduleKeys) >= 2
}

func referencedRepoPaths(f *protocol.Finding) []string {
	fields := []string{f.File, f.RuleOrSpecRef, f.Summary, f.Evidence, f.Title}
	seen := make(map[string]bool)
	var out []string
	for _, field := range fields {
		if field == "" {
			continue
		}
		for _, match := range repoPathRE.FindAllString(field, -1) {
			norm := normalizeMetricPath(match)
			if norm == "" || seen[norm] {
				continue
			}
			seen[norm] = true
			out = append(out, norm)
		}
	}
	return out
}

func looksLikeImplementationPath(ref string) bool {
	ext := strings.ToLower(path.Ext(ref))
	switch ext {
	case ".go", ".py", ".ts", ".tsx", ".js", ".jsx", ".mjs", ".cjs", ".java", ".kt", ".kts",
		".rs", ".c", ".h", ".cc", ".cpp", ".hpp", ".cs", ".rb", ".php", ".swift", ".scala",
		".sql", ".proto", ".sh", ".bash", ".zsh", ".ps1", ".html", ".css", ".scss", ".lua",
		".dart", ".ex", ".exs", ".erl", ".hs", ".clj", ".vue", ".svelte":
		return true
	default:
		return false
	}
}
