package reviewer

import (
	"github.com/hryang/code-review/internal/lens"
)

const (
	maxTurnsStaticComplete   = 4
	maxTurnsStaticIncomplete = 8
	maxTurnsSpec             = 12
	maxTurnsZeroToolRetry    = 1
)

// lensMaxTurns returns the classified hard turn cap for a skill-based Review Lens.
// 0 means unbounded. Verification, architecture, and Lead Reviewer are intentionally unbounded.
func lensMaxTurns(l *lens.ResolvedLens, repoCtx *RepoContextSummary) int {
	if l == nil {
		return 0
	}
	switch l.ID {
	case lensIDVerification, lensIDArchitecture:
		return 0
	case lensIDSpec:
		if repoCtx != nil && repoCtx.SpecDocsComplete && repoCtx.SpecDiffComplete {
			return maxTurnsStaticComplete
		}
		return maxTurnsSpec
	default:
		if repoCtx != nil && repoCtx.ShardPack != nil {
			if repoCtx.ShardPack.Complete {
				return maxTurnsStaticComplete
			}
			return maxTurnsStaticIncomplete
		}
		state := inlineShardStateForPrompt(repoCtx, l)
		if state.applicable && state.complete {
			return maxTurnsStaticComplete
		}
		return maxTurnsStaticIncomplete
	}
}
