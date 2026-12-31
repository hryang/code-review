package reviewer

import (
	"slices"
	"strings"

	"github.com/hryang/code-review/internal/ctxpack"
	"github.com/hryang/code-review/internal/diffpack"
	"github.com/hryang/code-review/internal/lens"
	"github.com/hryang/code-review/internal/protocol"
)

const microCorrectnessShardMaxEffBytes = 4 * 1024

// lensReasoningEffort schedules the internal reasoning level for a Review Lens
// invocation based on its epistemic responsibility. It is never user-configurable.
func lensReasoningEffort(l *lens.ResolvedLens, ctx *RepoContextSummary, simplificationEnabled bool) protocol.ReasoningEffort {
	if l == nil {
		return ""
	}
	if l.ResolvedSource == protocol.LensResolvedNativeCmd {
		return ""
	}
	switch l.ID {
	case lensIDSimplification:
		return protocol.ReasoningEffortNone
	case lensIDSpec:
		return protocol.ReasoningEffortMedium
	case lensIDStandards:
		return standardsReasoningEffort(ctx, simplificationEnabled)
	case lensIDArchitecture, lensIDSecurity, lensIDVerification:
		return protocol.ReasoningEffortHigh
	case lensIDCorrectness:
		if isMicroCorrectnessShard(ctx) {
			return protocol.ReasoningEffortMedium
		}
		return protocol.ReasoningEffortHigh
	default:
		return protocol.ReasoningEffortMedium
	}
}

// standardsReasoningEffort implements the standards dispatch matrix:
// zero-canonical-doc fallback (simplification disabled) and non-T0 ordinary
// doc/config shards use None; T0 design and code shards use Medium.
func standardsReasoningEffort(ctx *RepoContextSummary, _ bool) protocol.ReasoningEffort {
	if ctx == nil {
		return protocol.ReasoningEffortMedium
	}
	if !ctx.CanonicalDocs.HasExplicitStandards() && !shardMatchesRulePrecedent(ctx.MatchedPrecedents, shardFilesForEffort(ctx)) {
		return protocol.ReasoningEffortNone
	}
	if standardsShardNeedsMedium(ctx) {
		return protocol.ReasoningEffortMedium
	}
	return protocol.ReasoningEffortNone
}

func standardsShardNeedsMedium(ctx *RepoContextSummary) bool {
	if ctx == nil {
		return true
	}
	if ctx.ShardTierKnown {
		return ctx.ShardTier == 0 || ctx.ShardTier == 1
	}
	files := shardFilesForEffort(ctx)
	if len(files) == 0 {
		return true
	}
	for _, raw := range files {
		norm := normalizeRepoPath(raw)
		if norm == "" {
			continue
		}
		if diffpack.IsPathAuthoritativeDesignDoc(norm) {
			return true
		}
		if diffpack.IsDocPath(norm) || diffpack.IsManifestPath(norm) || diffpack.IsLockfilePath(norm) {
			continue
		}
		return true
	}
	return false
}

// isMicroCorrectnessShard reports whether ctx is a tiny (< 4 KiB effective),
// single-file, zero-contract-change, Complete=true shard eligible to downgrade
// correctness from High to Medium.
func isMicroCorrectnessShard(ctx *RepoContextSummary) bool {
	if ctx == nil || ctx.ShardPack == nil || !ctx.ShardPack.Complete {
		return false
	}
	files := shardFilesForEffort(ctx)
	if len(files) != 1 {
		return false
	}
	eff := shardCompiledEffectiveBytes(ctx)
	if eff <= 0 || eff >= microCorrectnessShardMaxEffBytes {
		return false
	}
	path := normalizeRepoPath(files[0])
	if path == "" {
		return false
	}
	if slices.ContainsFunc(ctx.Architecture.ContractFiles, func(cf string) bool {
		return normalizeRepoPath(cf) == path
	}) {
		return false
	}
	for i := range ctx.WaveChangedSymbols {
		sym := &ctx.WaveChangedSymbols[i]
		if normalizeRepoPath(sym.Path) != path {
			continue
		}
		if sym.Risk <= ctxpack.SymbolRiskContract {
			return false
		}
		switch strings.ToLower(strings.TrimSpace(sym.Change)) {
		case ctxpack.SymbolChangeDeleted, ctxpack.SymbolChangeSignature, ctxpack.SymbolChangeErrorContract,
			ctxpack.SymbolChangeField, ctxpack.SymbolChangeAdded:
			return false
		}
	}
	return true
}

func shardFilesForEffort(ctx *RepoContextSummary) []string {
	if ctx == nil {
		return nil
	}
	if len(ctx.ShardFiles) > 0 {
		return ctx.ShardFiles
	}
	files := make([]string, 0, len(ctx.DiffManifest.Files))
	for i := range ctx.DiffManifest.Files {
		if ctx.DiffManifest.Files[i].Path != "" {
			files = append(files, ctx.DiffManifest.Files[i].Path)
		}
	}
	return files
}

// shardCompiledEffectiveBytes measures the actual compiled shard/prompt payload
// rather than raw diff bytes, so large inlined R0 bodies or prompt context
// cannot be misclassified as a micro shard.
func shardCompiledEffectiveBytes(ctx *RepoContextSummary) int {
	if ctx == nil {
		return 0
	}
	packBody := ""
	if ctx.ShardPack != nil {
		packBody = ctx.ShardPack.Body
	}
	if strings.TrimSpace(packBody) == "" && strings.TrimSpace(ctx.NetDiff) == "" {
		return ctx.ShardEffBytes
	}
	var b strings.Builder
	b.WriteString(globalHeaderForPrompt(ctx))
	b.WriteString("\n")
	writeDiffManifest(&b, &ctx.DiffManifest)
	if strings.TrimSpace(packBody) != "" {
		writeShardContextPack(&b, ctx.ShardPack)
	} else {
		b.WriteString("\n")
		b.WriteString(ctx.NetDiff)
	}
	return diffpack.EffectivePromptBytes(b.String())
}

// round1LeadReasoningEffort schedules Round 1 Lead Reviewer reasoning: routine
// arbitration uses Medium, while cross-lens polarity conflict uses High.
func round1LeadReasoningEffort(route leadRoute) protocol.ReasoningEffort {
	if route.CrossLensConflict || route.Reason == leadTierReasonCrossLensConflict {
		return protocol.ReasoningEffortHigh
	}
	return protocol.ReasoningEffortMedium
}

// replyRoundReasoningEffort schedules Round 2..N Lead Reviewer reasoning:
// rebuttal adjudication, final checks, and cross-lens conflict require high
// effort; routine rounds medium.
func replyRoundReasoningEffort(req *protocol.ReplyRoundRequest) protocol.ReasoningEffort {
	if req == nil {
		return protocol.ReasoningEffortMedium
	}
	if req.IsFinalCheck || hasRebutResponse(req.Responses) || replyHasCrossLensConflict(req) {
		return protocol.ReasoningEffortHigh
	}
	return protocol.ReasoningEffortMedium
}

func replyHasCrossLensConflict(req *protocol.ReplyRoundRequest) bool {
	if req == nil {
		return false
	}
	for i := range req.Findings {
		if len(req.Findings[i].Lenses) >= 2 {
			return true
		}
	}
	return false
}
