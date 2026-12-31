package reviewer

import (
	"regexp"
	"strings"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/memory"
	"github.com/hryang/code-review/internal/pricing"
	"github.com/hryang/code-review/internal/protocol"
)

// leadPureLightClusterDowngradeEnabled is the internal calibrated switch that
// governs whether a Round 1 batch containing only light-tier candidates may
// route to models.light. It deliberately remains false until Ticket 10's
// offline replay calibration confirms blocking-verdict consistency.
const leadPureLightClusterDowngradeEnabled = false

const (
	leadTierReasonExplicitLock           = "explicit_lock"
	leadTierReasonHeavySourceCandidate   = "heavy_source_candidate"
	leadTierReasonCrossLensConflict      = "cross_lens_conflict"
	leadTierReasonAuthorityOrImmunity    = "authority_or_immunity"
	leadTierReasonPureLightCluster       = "pure_light_cluster"
	leadTierReasonRoutineFixVerification = "routine_fix_verification"
	leadTierReasonFinalCheck             = "is_final_check"
	leadTierReasonRebuttal               = "rebuttal"
	leadTierReasonHeavySourceFinding     = "heavy_source_finding"
	leadTierReasonEmpiricalTestFailed    = "empirical_test_failed"
	leadTierReasonSpecRerun              = "spec_rerun"
	leadTierReasonTier0Delta             = "tier0_delta"
	leadTierReasonArchitectureSignals    = "architecture_signals"
	leadTierReasonTestDeletions          = "test_deletions"
)

// leadRoute is the fully resolved Runner + Model + telemetry reason for one
// Lead Reviewer invocation.
type leadRoute struct {
	Runner            string
	Model             string
	Tier              string
	Reason            string
	CrossLensConflict bool
}

const (
	keepPolarityCJKRE   = "\u4fdd\u7559|\u7ef4\u6301|\u8981\u6c42|\u65b0\u589e|\u6dfb\u52a0|\u5951\u7ea6|\u5fc5\u987b"
	removePolarityCJKRE = "\u5220\u9664|\u79fb\u9664|\u7b80\u5316|\u5197\u4f59|\u591a\u4f59|\u7cbe\u7b80|\u6298\u53e0"
)

var (
	candidateKeepPolarityRE   = regexp.MustCompile(`(?i)(?:\b(?:keep|keeps|kept|retain|retains|retained|preserve|preserves|preserved|require|requires|required|add|adds|added|introduce|introduces|introduced|restore|restores|maintain|maintains|maintained|enforce|enforces|enforced|guarantee|guarantees|guaranteed|must\s+(?:be\s+)?(?:keep|kept|retain|retained|preserve|preserved|add|introduce|restore|maintain|maintained|enforce|enforced|guarantee|guaranteed))\b|` + keepPolarityCJKRE + `)`)
	candidateRemovePolarityRE = regexp.MustCompile(`(?i)(?:\b(?:remove|removes|removed|removal|removals|delete|deletes|deleted|deletion|deletions|drop|drops|dropped|simplify|simplifies|simplified|simplification|simplifications|eliminate|eliminates|eliminated|redundant|redundancy|unnecessary|unused|over-?engineer(?:ed|ing)?|yagni|collapse|collapses|fold|folds|inline|inlines|strip|strips|trim|trims)\b|` + removePolarityCJKRE + `)`)
	negatedRemovalRE          = regexp.MustCompile(`(?i)\b(?:(?:do\s+not|don't|must\s+not|should\s+not|never|cannot|can't|not|rather\s+than|instead\s+of|avoid)\s+)(?:remove|delete|drop|simplify|eliminate|collapse|fold|strip|trim)\b`)
	removalDominantRE         = regexp.MustCompile(`(?i)(?:\b(?:remove|remove[sd]?|delete[sd]?|drop(?:ped)?|simplif(?:y|ies|ied|ication)|redundant|unnecessary|over-?engineer(?:ed|ing)?|yagni|unused)\b|` + removePolarityCJKRE + `)`)
	authorityReferenceRE      = regexp.MustCompile(`(?i)(?:docs/adr/|adr[-\s]?\d{3,4}|precedents?/[a-z0-9]|precedent\s+[a-z0-9][a-z0-9_-]*)`)
)

type candidatePolarity int

const (
	polarityNeutral candidatePolarity = iota
	polarityKeep
	polarityRemove
)

func candidatePolarityOf(c *RawCandidate) candidatePolarity {
	if c == nil {
		return polarityNeutral
	}
	text := strings.ToLower(strings.TrimSpace(c.Claim + " " + c.Evidence))
	if text == "" {
		return polarityNeutral
	}
	keep := candidateKeepPolarityRE.MatchString(text)
	remove := candidateRemovePolarityRE.MatchString(text)
	if remove && negatedRemovalRE.MatchString(text) {
		remove = false
	}
	switch {
	case keep && !remove:
		return polarityKeep
	case remove && !keep:
		return polarityRemove
	case keep && remove && removalDominantRE.MatchString(text):
		return polarityRemove
	default:
		return polarityNeutral
	}
}

func candidatesCrossLensPolarityConflict(a, b *RawCandidate) bool {
	if a == nil || b == nil {
		return false
	}
	if config.CanonicalRunnerName(a.LensID) == config.CanonicalRunnerName(b.LensID) {
		return false
	}
	pa, pb := candidatePolarityOf(a), candidatePolarityOf(b)
	if pa == polarityNeutral || pb == polarityNeutral || pa == pb {
		return false
	}
	return sameConflictTarget(a, b)
}

func sameConflictTarget(a, b *RawCandidate) bool {
	fa, fb := normalizeRepoPath(a.File), normalizeRepoPath(b.File)
	if fa != "" && fb != "" {
		return fa == fb
	}
	if sa := strings.TrimSpace(a.Symbol); sa != "" && strings.EqualFold(sa, strings.TrimSpace(b.Symbol)) {
		return true
	}
	return fa == "" && fb == ""
}

func clusterHasHeavyCandidate(cands []RawCandidate) bool {
	for i := range cands {
		if cands[i].LensTier == pricing.TierHeavy || cands[i].LensID == config.LensIDArchitecture {
			return true
		}
	}
	return false
}

func collectCandidatePolarities(cands []RawCandidate) (polarities []candidatePolarity, lensIDs []string, bothPresent bool) {
	polarities = make([]candidatePolarity, len(cands))
	lensIDs = make([]string, len(cands))
	hasKeep := false
	hasRemove := false
	for i := range cands {
		p := candidatePolarityOf(&cands[i])
		polarities[i] = p
		lensIDs[i] = config.CanonicalRunnerName(cands[i].LensID)
		switch p {
		case polarityKeep:
			hasKeep = true
		case polarityRemove:
			hasRemove = true
		case polarityNeutral:
		}
	}
	return polarities, lensIDs, hasKeep && hasRemove
}

func clusterHasPolarityConflict(cands []RawCandidate) bool {
	if len(cands) < 2 {
		return false
	}
	polarities, lensIDs, bothPresent := collectCandidatePolarities(cands)
	if !bothPresent {
		return false
	}
	for i := range cands {
		if polarities[i] == polarityNeutral {
			continue
		}
		for j := i + 1; j < len(cands); j++ {
			if polarities[j] == polarityNeutral || polarities[i] == polarities[j] || lensIDs[i] == lensIDs[j] {
				continue
			}
			if sameConflictTarget(&cands[i], &cands[j]) {
				return true
			}
		}
	}
	return false
}

func candidateReferencesAuthority(c *RawCandidate) bool {
	if c == nil {
		return false
	}
	text := strings.TrimSpace(c.RuleOrSpecRef + " " + c.Claim + " " + c.Evidence)
	return authorityReferenceRE.MatchString(text)
}

func explicitLeadRoute(cfg *config.Config) (leadRoute, bool) {
	if cfg == nil || (!cfg.LeadReviewer.RunnerExplicit && !cfg.LeadReviewer.ModelExplicit && !directLeadConfigLocked(cfg)) {
		return leadRoute{}, false
	}
	return leadRoute{
		Runner: defaultIfEmpty(cfg.LeadReviewer.Runner, config.DefaultRunner),
		Model:  strings.TrimSpace(cfg.LeadReviewer.Model),
		Reason: leadTierReasonExplicitLock,
	}, true
}

// directLeadConfigLocked recognizes programmatic explicit lead configuration
// (for callers constructing Config directly rather than via YAML Load) without
// misclassifying the LeadReviewer copy produced by applyLeadModelRouting.
func directLeadConfigLocked(cfg *config.Config) bool {
	if cfg == nil {
		return false
	}
	runner := config.CanonicalRunnerName(cfg.LeadReviewer.Runner)
	defaultRunner := config.CanonicalRunnerName(config.DefaultRunner)
	leadDefault := runner == defaultRunner && cfg.LeadReviewer.Model == config.DefaultLeadModel
	if leadDefault {
		return false
	}
	heavyCopy := runner == config.CanonicalRunnerName(cfg.Models.Heavy.Runner) && cfg.LeadReviewer.Model == cfg.Models.Heavy.Model
	return !heavyCopy
}

func resolveLeadTierRoute(cfg *config.Config, tier, reason string) leadRoute {
	runnerName := config.DefaultRunner
	model := ""
	if cfg != nil {
		tierCfg := cfg.Models.Light
		if tier == pricing.TierHeavy {
			tierCfg = cfg.Models.Heavy
		}
		runnerName = defaultIfEmpty(tierCfg.Runner, config.DefaultRunner)
		model = strings.TrimSpace(tierCfg.Model)
	}
	if model == "" && config.CanonicalRunnerName(runnerName) == config.CanonicalRunnerName(config.DefaultRunner) {
		if tier == pricing.TierHeavy {
			model = config.DefaultArchitectureModel
		} else {
			model = config.DefaultLensModel
		}
	}
	return leadRoute{Runner: runnerName, Model: model, Tier: tier, Reason: reason}
}

func selectRound1LeadRoute(cfg *config.Config, clusters []CandidateCluster, designDocs []string) leadRoute {
	allCands := make([]RawCandidate, 0)
	for i := range clusters {
		allCands = append(allCands, clusters[i].Candidates...)
	}
	conflict := clusterHasPolarityConflict(allCands)
	if route, ok := explicitLeadRoute(cfg); ok {
		route.CrossLensConflict = conflict
		return route
	}
	if clusterHasHeavyCandidate(allCands) {
		route := resolveLeadTierRoute(cfg, pricing.TierHeavy, leadTierReasonHeavySourceCandidate)
		route.CrossLensConflict = conflict
		return route
	}
	if conflict {
		route := resolveLeadTierRoute(cfg, pricing.TierHeavy, leadTierReasonCrossLensConflict)
		route.CrossLensConflict = true
		return route
	}
	if round1BatchNeedsAuthorityHeavy(clusters, allCands, designDocs) {
		route := resolveLeadTierRoute(cfg, pricing.TierHeavy, leadTierReasonAuthorityOrImmunity)
		route.CrossLensConflict = conflict
		return route
	}
	if leadPureLightClusterDowngradeEnabled {
		route := resolveLeadTierRoute(cfg, pricing.TierLight, leadTierReasonPureLightCluster)
		route.CrossLensConflict = conflict
		return route
	}
	route := resolveLeadTierRoute(cfg, pricing.TierHeavy, leadTierReasonPureLightCluster)
	route.CrossLensConflict = conflict
	return route
}

func round1BatchNeedsAuthorityHeavy(clusters []CandidateCluster, cands []RawCandidate, designDocs []string) bool {
	designSet := normalizePathSet(designDocs)
	for i := range clusters {
		if clusters[i].RequiresHeavy || len(clusters[i].MatchedPrecedents) > 0 {
			return true
		}
	}
	for i := range cands {
		cand := &cands[i]
		if designSet[normalizeRepoPath(cand.File)] || candidateReferencesAuthority(cand) {
			return true
		}
	}
	return false
}

func selectReplyLeadRoute(
	cfg *config.Config,
	req *protocol.ReplyRoundRequest,
	docs *memory.CanonicalDocs,
	replyVerify *ReplyVerificationOutcome,
) leadRoute {
	if route, ok := explicitLeadRoute(cfg); ok {
		return route
	}
	if req == nil {
		return resolveLeadTierRoute(cfg, pricing.TierLight, leadTierReasonRoutineFixVerification)
	}
	switch {
	case req.IsFinalCheck:
		return resolveLeadTierRoute(cfg, pricing.TierHeavy, leadTierReasonFinalCheck)
	case hasRebutResponse(req.Responses):
		return resolveLeadTierRoute(cfg, pricing.TierHeavy, leadTierReasonRebuttal)
	case hasActiveHeavyFinding(req.Findings, cfg):
		return resolveLeadTierRoute(cfg, pricing.TierHeavy, leadTierReasonHeavySourceFinding)
	case replyHardFailure(replyVerify, req.EmpiricalTestReport):
		return resolveLeadTierRoute(cfg, pricing.TierHeavy, leadTierReasonEmpiricalTestFailed)
	case deltaTouchesTier0(req.RepoRoot, req.DeltaDiff):
		return resolveLeadTierRoute(cfg, pricing.TierHeavy, leadTierReasonTier0Delta)
	case specRerunTriggered(req):
		return resolveLeadTierRoute(cfg, pricing.TierHeavy, leadTierReasonSpecRerun)
	case deltaHasArchSignals(req.RepoRoot, req.DeltaDiff, docs):
		return resolveLeadTierRoute(cfg, pricing.TierHeavy, leadTierReasonArchitectureSignals)
	case deltaDeletesTests(req.DeltaDiff):
		return resolveLeadTierRoute(cfg, pricing.TierHeavy, leadTierReasonTestDeletions)
	default:
		return resolveLeadTierRoute(cfg, pricing.TierLight, leadTierReasonRoutineFixVerification)
	}
}

func replyHardFailure(replyVerify *ReplyVerificationOutcome, empiricalReport string) bool {
	if replyVerify != nil && replyVerify.HardFailure {
		return true
	}
	return strings.Contains(empiricalReport, `hard_failure="true"`)
}

// selectReplyLeadModel preserves the model/reason projection used by focused
// unit tests while routing selects Runner + Model together.
func selectReplyLeadModel(
	cfg *config.Config,
	_ string,
	req *protocol.ReplyRoundRequest,
	docs *memory.CanonicalDocs,
	replyVerify *ReplyVerificationOutcome,
) (model, reason string) {
	route := selectReplyLeadRoute(cfg, req, docs, replyVerify)
	return route.Model, route.Reason
}
