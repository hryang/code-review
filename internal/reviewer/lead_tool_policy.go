package reviewer

import (
	"strings"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/pricing"
	"github.com/hryang/code-review/internal/protocol"
)

// isStyleOnlyLeadLens reports whether id belongs to a style-only lens whose
// advisory findings are not actionable for the conditional tool policy.
func isStyleOnlyLeadLens(id string) bool {
	switch strings.ToLower(strings.TrimSpace(id)) {
	case lensIDSimplification, lensIDStandards:
		return true
	default:
		return false
	}
}

// isActionableLeadCandidate reports whether c is substantive enough to justify
// conditional source verification in Round 1 Lead Reviewer.
func isActionableLeadCandidate(c *RawCandidate) bool {
	if c == nil {
		return false
	}
	return c.SeverityHint == protocol.SeverityBlocking || !isStyleOnlyLeadLens(c.LensID)
}

func rawCandidateTier(c *RawCandidate) string {
	if c == nil {
		return ""
	}
	if tier := strings.ToLower(strings.TrimSpace(c.LensTier)); tier != "" {
		return tier
	}
	return strings.ToLower(strings.TrimSpace(config.LensTier(c.LensID, "")))
}

// reportHasUnresolvedExternalProse reports whether a non-vendored (ADR-0007
// repo/external/native) report contains unresolved substantive prose that the
// Lead Reviewer fallback path must inspect.
func reportHasUnresolvedExternalProse(rep *LensReport) bool {
	if rep == nil || rep.Source == protocol.LensResolvedVendored {
		return false
	}
	trimmed := strings.ToLower(strings.TrimSpace(rep.Report))
	if trimmed == "" {
		return false
	}
	for _, clean := range []string{"no issues found", "no issues", "no findings", "clean"} {
		if trimmed == clean || strings.Trim(trimmed, ".!") == clean {
			return false
		}
	}
	return true
}

func reportsHaveUnresolvedExternalProse(reports []LensReport) bool {
	for i := range reports {
		if reportHasUnresolvedExternalProse(&reports[i]) {
			return true
		}
	}
	return false
}

// shouldShortCircuitLeadRound1 implements the zero-candidate short-circuit:
// only when prepass clusters are empty AND no unresolved external report prose
// exists. Vendored lenses that parsed to zero candidates are intentionally
// clean and do not block the short-circuit.
func shouldShortCircuitLeadRound1(prepass *LeadPrepassResult, reports []LensReport) bool {
	if prepass != nil && len(prepass.Clusters) > 0 {
		return false
	}
	return !reportsHaveUnresolvedExternalProse(reports)
}

// leadBatchNeedsTools implements the complete binary Round 1 Lead Reviewer tool
// policy from Spec 23.
func leadBatchNeedsTools(clusters []CandidateCluster, reports []LensReport, designDocs []string) bool {
	if len(clusters) == 0 {
		return reportsHaveUnresolvedExternalProse(reports)
	}
	actionable := false
	hasLight := false
	hasZeroToolHeavy := false
	hasUnverified := false
	var all []RawCandidate
	for i := range clusters {
		all = append(all, clusters[i].Candidates...)
	}
	for i := range all {
		cand := &all[i]
		if !isActionableLeadCandidate(cand) {
			continue
		}
		actionable = true
		tier := rawCandidateTier(cand)
		if strings.EqualFold(tier, pricing.TierLight) {
			hasLight = true
		}
		if cand.ZeroTool && (tier == "" || strings.EqualFold(tier, pricing.TierHeavy)) {
			hasZeroToolHeavy = true
		}
		if cand.CitationUnverified || cand.UnverifiedRetry {
			hasUnverified = true
		}
	}
	if !actionable {
		return false
	}
	if hasLight || hasZeroToolHeavy || hasUnverified {
		return true
	}
	if clusterHasPolarityConflict(all) {
		return true
	}
	return round1BatchNeedsAuthorityHeavy(clusters, all, designDocs)
}
