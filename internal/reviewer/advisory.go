package reviewer

import (
	"regexp"
	"slices"
	"strings"

	"github.com/hryang/code-review/internal/diffpack"
	"github.com/hryang/code-review/internal/protocol"
)

// AdvisorySessionCap is the internal per-Review-Session retention cap for
// advisory Findings. It is intentionally not exposed as a config key.
const AdvisorySessionCap = 10

// AdvisoryCandidate captures the fields used to rank advisory Findings during
// deterministic session-level capping.
type AdvisoryCandidate struct {
	Lenses        []string
	File          string
	StartLine     int
	EndLine       int
	Title         string
	Evidence      string
	RuleOrSpecRef string
}

var (
	advisoryEvidencePathLineRE = regexp.MustCompile(`(?i)[a-z0-9_.\-/]+\.[a-z0-9]+:\d+(?:-\d+)?`)
	advisoryEvidencePathRE     = regexp.MustCompile(`(?i)(?:[a-z0-9_.\-]+/)+[a-z0-9_.\-]+|[a-z0-9_.\-]+\.(?:go|md|txt|json|ya?ml|toml|py|js|ts|tsx|jsx|java|kt|rs|rb|sh|sql|patch|proto|c|cc|cpp|h|hpp|css|html)`)
)

// SelectAdvisoryCandidates ranks advisory candidates deterministically by
// multi-lens consensus count desc, explicit rule/spec or concrete evidence ref,
// then normalized path and start line lexicographic order. It returns a keep
// mask aligned with candidates plus the dropped count.
func SelectAdvisoryCandidates(candidates []AdvisoryCandidate, limit int) (keep []bool, dropped int) {
	keep = make([]bool, len(candidates))
	if limit < 0 {
		limit = 0
	}
	if len(candidates) <= limit {
		for i := range keep {
			keep[i] = true
		}
		return keep, 0
	}
	order := make([]int, len(candidates))
	for i := range order {
		order[i] = i
	}
	slices.SortFunc(order, func(a, b int) int {
		switch {
		case advisoryCandidateBetter(&candidates[a], &candidates[b], a, b):
			return -1
		case advisoryCandidateBetter(&candidates[b], &candidates[a], b, a):
			return 1
		default:
			return 0
		}
	})
	for i := range limit {
		keep[order[i]] = true
	}
	return keep, len(candidates) - limit
}

// TrimLeadNewFindingsAdvisories retains at most limit advisory findings using
// the deterministic advisory priority order, preserving input relative order.
func TrimLeadNewFindingsAdvisories(findings []protocol.LeadNewFinding, limit int) (trimmed []protocol.LeadNewFinding, dropped int) {
	return trimAdvisorySlice(
		findings,
		limit,
		func(f *protocol.LeadNewFinding) bool { return isAdvisorySeverity(f.Severity) },
		func(f *protocol.LeadNewFinding) AdvisoryCandidate {
			return AdvisoryCandidate{
				Lenses:        f.Lenses,
				File:          f.File,
				StartLine:     f.StartLine,
				EndLine:       f.EndLine,
				Title:         f.Title,
				Evidence:      f.Evidence,
				RuleOrSpecRef: f.RuleOrSpecRef,
			}
		},
	)
}

// TrimLeadDeltaFindingsAdvisories retains at most limit advisory delta findings
// using the deterministic advisory priority order, preserving input order.
func TrimLeadDeltaFindingsAdvisories(findings []protocol.LeadDeltaFinding, limit int) (trimmed []protocol.LeadDeltaFinding, dropped int) {
	return trimAdvisorySlice(
		findings,
		limit,
		func(f *protocol.LeadDeltaFinding) bool { return isAdvisorySeverity(f.Severity) },
		func(f *protocol.LeadDeltaFinding) AdvisoryCandidate {
			return AdvisoryCandidate{
				Lenses:        f.Lenses,
				File:          f.File,
				StartLine:     f.StartLine,
				EndLine:       f.EndLine,
				Title:         f.Title,
				Evidence:      f.Evidence,
				RuleOrSpecRef: f.RuleOrSpecRef,
			}
		},
	)
}

// CountAdvisoryFindings returns the number of retained advisory Findings.
func CountAdvisoryFindings(findings []protocol.Finding) int {
	count := 0
	for i := range findings {
		if isAdvisorySeverity(findings[i].Severity) {
			count++
		}
	}
	return count
}

func trimAdvisorySlice[T any](
	items []T,
	limit int,
	isAdvisory func(*T) bool,
	candidate func(*T) AdvisoryCandidate,
) (kept []T, dropped int) {
	advisoryIndices := make([]int, 0, len(items))
	candidates := make([]AdvisoryCandidate, 0, len(items))
	for i := range items {
		if !isAdvisory(&items[i]) {
			continue
		}
		advisoryIndices = append(advisoryIndices, i)
		candidates = append(candidates, candidate(&items[i]))
	}
	keep, droppedCount := SelectAdvisoryCandidates(candidates, limit)
	if droppedCount == 0 {
		return items, 0
	}
	keepByIndex := make(map[int]bool, len(advisoryIndices))
	for j, idx := range advisoryIndices {
		if keep[j] {
			keepByIndex[idx] = true
		}
	}
	out := make([]T, 0, len(items)-droppedCount)
	for i := range items {
		if isAdvisory(&items[i]) && !keepByIndex[i] {
			continue
		}
		out = append(out, items[i])
	}
	return out, droppedCount
}

func isAdvisorySeverity(sev protocol.FindingSeverity) bool {
	return sev == protocol.SeverityAdvisory || !sev.Valid()
}

func advisoryCandidateBetter(a, b *AdvisoryCandidate, aIdx, bIdx int) bool {
	aConsensus := advisoryConsensusCount(a.Lenses)
	bConsensus := advisoryConsensusCount(b.Lenses)
	if aConsensus != bConsensus {
		return aConsensus > bConsensus
	}
	aHasRef := hasConcreteAdvisoryRef(a)
	bHasRef := hasConcreteAdvisoryRef(b)
	if aHasRef != bHasRef {
		return aHasRef
	}
	aPath := diffpack.NormalizeRepoPath(a.File)
	bPath := diffpack.NormalizeRepoPath(b.File)
	if aPath != bPath {
		return aPath < bPath
	}
	if a.StartLine != b.StartLine {
		return a.StartLine < b.StartLine
	}
	if a.EndLine != b.EndLine {
		return a.EndLine < b.EndLine
	}
	if a.Title != b.Title {
		return a.Title < b.Title
	}
	return aIdx < bIdx
}

func advisoryConsensusCount(lenses []string) int {
	seen := make(map[string]bool, len(lenses))
	for _, raw := range lenses {
		lensID := strings.TrimSpace(raw)
		if lensID != "" {
			seen[lensID] = true
		}
	}
	return len(seen)
}

func hasConcreteAdvisoryRef(c *AdvisoryCandidate) bool {
	if strings.TrimSpace(c.RuleOrSpecRef) != "" {
		return true
	}
	evidence := strings.TrimSpace(c.Evidence)
	if evidence == "" {
		return false
	}
	return advisoryEvidencePathLineRE.MatchString(evidence) || advisoryEvidencePathRE.MatchString(evidence)
}
