package reviewer

import (
	"math"
	"regexp"
	"slices"
	"strings"

	"github.com/hryang/code-review/internal/diffpack"
	"github.com/hryang/code-review/internal/protocol"
)

// AdvisorySessionCap is the internal per-Review-Session retention cap for
// active advisory Findings. It is intentionally not exposed as a config key.
const AdvisorySessionCap = 15

// AdvisoryCandidate captures the fields used to rank advisory Findings during
// deterministic session-level capping.
type AdvisoryCandidate struct {
	Lenses               []string
	File                 string
	StartLine            int
	EndLine              int
	Title                string
	Evidence             string
	RuleOrSpecRef        string
	SourceHunters        []string
	ClusterMaxPriority   *int
	ClusterMaxConfidence *float64
	Priority             *int
	Confidence           *float64
}

var advisoryEvidencePathLineRE = regexp.MustCompile(`(?i)[a-z0-9_.\-/]+\.[a-z0-9]+:\d+(?:-\d+)?`)

// AdvisoryOrder returns candidate indices sorted from highest to lowest
// advisory priority using the deterministic comparator.
func AdvisoryOrder(candidates []AdvisoryCandidate) []int {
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
	return order
}

// SelectAdvisoryCandidates ranks advisory candidates deterministically by
// cross-hunter consensus desc, dimension weight desc, priority asc, confidence
// desc, concrete citation, then normalized path/start/end/title/original order.
// It returns a keep mask aligned with candidates plus the dropped count.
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
	order := AdvisoryOrder(candidates)
	for i := range limit {
		keep[order[i]] = true
	}
	return keep, len(candidates) - limit
}

// AdvisoryCandidateFromLeadNewFinding builds the ranking input for a Round 1 finding.
func AdvisoryCandidateFromLeadNewFinding(f *protocol.LeadNewFinding) AdvisoryCandidate {
	if f == nil {
		return AdvisoryCandidate{}
	}
	return AdvisoryCandidate{
		Lenses:               slices.Clone(f.Lenses),
		File:                 f.File,
		StartLine:            f.StartLine,
		EndLine:              f.EndLine,
		Title:                f.Title,
		Evidence:             f.Evidence,
		RuleOrSpecRef:        f.RuleOrSpecRef,
		SourceHunters:        slices.Clone(f.SourceHunters),
		ClusterMaxPriority:   cloneIntPtr(f.ClusterMaxPriority),
		ClusterMaxConfidence: cloneFloatPtr(f.ClusterMaxConfidence),
	}
}

// AdvisoryCandidateFromDeltaFinding builds the fallback ranking input for a Round 2 delta.
func AdvisoryCandidateFromDeltaFinding(f *protocol.LeadDeltaFinding) AdvisoryCandidate {
	if f == nil {
		return AdvisoryCandidate{}
	}
	return AdvisoryCandidate{
		Lenses:        slices.Clone(f.Lenses),
		File:          f.File,
		StartLine:     f.StartLine,
		EndLine:       f.EndLine,
		Title:         f.Title,
		Evidence:      f.Evidence,
		RuleOrSpecRef: f.RuleOrSpecRef,
		Priority:      cloneIntPtr(f.Priority),
		Confidence:    cloneFloatPtr(f.Confidence),
	}
}

func cloneIntPtr(p *int) *int {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneFloatPtr(p *float64) *float64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// TrimLeadNewFindingsAdvisories retains at most limit advisory findings using
// the deterministic advisory priority order and returns the sorted active order.
func TrimLeadNewFindingsAdvisories(findings []protocol.LeadNewFinding, limit int) (trimmed []protocol.LeadNewFinding, dropped int) {
	kept, _, dropped := TrimLeadNewFindingsAdvisoriesWithTrimmed(findings, limit)
	return kept, dropped
}

// TrimLeadNewFindingsAdvisoriesWithTrimmed also returns the dropped advisory findings.
func TrimLeadNewFindingsAdvisoriesWithTrimmed(findings []protocol.LeadNewFinding, limit int) (kept, trimmedOff []protocol.LeadNewFinding, dropped int) {
	var out []protocol.LeadNewFinding
	var off []protocol.LeadNewFinding
	out, off, dropped = rankAndTrimAdvisories(
		findings,
		limit,
		func(f *protocol.LeadNewFinding) protocol.FindingSeverity { return f.Severity },
		AdvisoryCandidateFromLeadNewFinding,
	)
	return out, off, dropped
}

// TrimLeadDeltaFindingsAdvisories retains at most limit advisory delta findings
// using the deterministic advisory priority order.
func TrimLeadDeltaFindingsAdvisories(findings []protocol.LeadDeltaFinding, limit int) (trimmed []protocol.LeadDeltaFinding, dropped int) {
	kept, dropped := trimAdvisorySlice(
		findings,
		limit,
		func(f *protocol.LeadDeltaFinding) bool { return isAdvisorySeverity(f.Severity) },
		AdvisoryCandidateFromDeltaFinding,
	)
	return kept, dropped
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
	out, _, dropped := trimAdvisorySliceWithDropped(items, limit, isAdvisory, func(*T) bool { return false }, candidate)
	return out, dropped
}

func trimAdvisorySliceWithDropped[T any](
	items []T,
	limit int,
	isAdvisory func(*T) bool,
	protected func(*T) bool,
	candidate func(*T) AdvisoryCandidate,
) (kept, droppedItems []T, dropped int) {
	advisoryIndices := make([]int, 0, len(items))
	candidates := make([]AdvisoryCandidate, 0, len(items))
	for i := range items {
		if !isAdvisory(&items[i]) || protected(&items[i]) {
			continue
		}
		advisoryIndices = append(advisoryIndices, i)
		candidates = append(candidates, candidate(&items[i]))
	}
	if len(advisoryIndices) == 0 {
		return items, nil, 0
	}
	keep, droppedCount := SelectAdvisoryCandidates(candidates, limit)
	keptAdvisories := make([]T, 0, len(advisoryIndices)-droppedCount)
	droppedAdvisories := make([]T, 0, droppedCount)
	for j, idx := range advisoryIndices {
		if keep[j] {
			keptAdvisories = append(keptAdvisories, items[idx])
		} else {
			droppedAdvisories = append(droppedAdvisories, items[idx])
		}
	}
	// Re-sort surviving advisories into deterministic rank order, then place them
	// into the original advisory slots (preserving non-advisory relative order).
	keptCandidates := make([]AdvisoryCandidate, len(keptAdvisories))
	for i := range keptAdvisories {
		keptCandidates[i] = candidate(&keptAdvisories[i])
	}
	order := make([]int, len(keptAdvisories))
	for i := range order {
		order[i] = i
	}
	slices.SortFunc(order, func(a, b int) int {
		switch {
		case advisoryCandidateBetter(&keptCandidates[a], &keptCandidates[b], a, b):
			return -1
		case advisoryCandidateBetter(&keptCandidates[b], &keptCandidates[a], b, a):
			return 1
		default:
			return 0
		}
	})
	ranked := make([]T, len(keptAdvisories))
	for i, idx := range order {
		ranked[i] = keptAdvisories[idx]
	}
	out := make([]T, 0, len(items)-droppedCount)
	rankPos := 0
	for i := range items {
		if isAdvisory(&items[i]) && !protected(&items[i]) {
			if rankPos < len(ranked) {
				out = append(out, ranked[rankPos])
				rankPos++
			}
			continue
		}
		out = append(out, items[i])
	}
	return out, droppedAdvisories, droppedCount
}

// rankAndTrimAdvisories is used for Round 1 LeadNewFinding advisories.
func rankAndTrimAdvisories[T any](
	items []T,
	limit int,
	severity func(*T) protocol.FindingSeverity,
	candidate func(*T) AdvisoryCandidate,
) (kept, droppedItems []T, dropped int) {
	isAdvisory := func(item *T) bool { return isAdvisorySeverity(severity(item)) }
	protected := func(*T) bool { return false }
	return trimAdvisorySliceWithDropped(items, limit, isAdvisory, protected, candidate)
}

func isAdvisorySeverity(sev protocol.FindingSeverity) bool {
	return sev == protocol.SeverityAdvisory || !sev.Valid()
}

func advisoryCandidateBetter(a, b *AdvisoryCandidate, aIdx, bIdx int) bool {
	// 1. cross-hunter consensus count (fallback 1 when no source cluster metadata exists)
	aConsensus := advisoryConsensusCount(a)
	bConsensus := advisoryConsensusCount(b)
	if aConsensus != bConsensus {
		return aConsensus > bConsensus
	}
	// 2. dimension weight: security > correctness > architecture > spec > standards
	aWeight := advisoryDimensionWeight(a.Lenses)
	bWeight := advisoryDimensionWeight(b.Lenses)
	if aWeight != bWeight {
		return aWeight > bWeight
	}
	// 3. priority (lower integer is higher) then confidence (higher is better)
	aPrio := advisoryPriority(a)
	bPrio := advisoryPriority(b)
	if aPrio != bPrio {
		return aPrio < bPrio
	}
	aConf := advisoryConfidence(a)
	bConf := advisoryConfidence(b)
	if aConf != bConf {
		return aConf > bConf
	}
	// 4. concrete citation
	aHasRef := hasConcreteAdvisoryRef(a)
	bHasRef := hasConcreteAdvisoryRef(b)
	if aHasRef != bHasRef {
		return aHasRef
	}
	// 5. normalized path, start_line, end_line, title, original order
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

func advisoryConsensusCount(c *AdvisoryCandidate) int {
	seen := make(map[string]bool, len(c.SourceHunters))
	for _, raw := range c.SourceHunters {
		h := strings.TrimSpace(raw)
		if h != "" {
			seen[h] = true
		}
	}
	if len(seen) == 0 {
		return 1
	}
	return len(seen)
}

func advisoryDimensionWeight(lenses []string) int {
	best := 0
	for _, raw := range lenses {
		weight := 0
		switch strings.ToLower(strings.TrimSpace(raw)) {
		case "security":
			weight = 5
		case lensIDCorrectness:
			weight = 4
		case "architecture":
			weight = 3
		case lensIDSpec:
			weight = 2
		case "standards":
			weight = 1
		}
		if weight > best {
			best = weight
		}
	}
	return best
}

func advisoryPriority(c *AdvisoryCandidate) int {
	if c.ClusterMaxPriority != nil {
		return *c.ClusterMaxPriority
	}
	if c.Priority != nil {
		return *c.Priority
	}
	return 2
}

func advisoryConfidence(c *AdvisoryCandidate) float64 {
	if c.ClusterMaxConfidence != nil {
		v := *c.ClusterMaxConfidence
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return 0.5
		}
		return v
	}
	if c.Confidence != nil {
		v := *c.Confidence
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return 0.5
		}
		return v
	}
	return 0.5
}

func hasConcreteAdvisoryRef(c *AdvisoryCandidate) bool {
	if strings.TrimSpace(c.RuleOrSpecRef) != "" {
		return true
	}
	evidence := strings.TrimSpace(c.Evidence)
	if evidence == "" {
		return false
	}
	return advisoryEvidencePathLineRE.MatchString(evidence)
}
