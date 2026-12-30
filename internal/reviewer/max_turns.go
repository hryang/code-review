package reviewer

import (
	"github.com/hryang/code-review/internal/lens"
)

const (
	maxTurnsStaticComplete   = 4
	maxTurnsStaticIncomplete = 8
	maxTurnsSpecDocsOnly     = 6
	maxTurnsSpec             = 12
	maxTurnsArchComplete     = 2
	maxTurnsArchIncomplete   = 2
	maxTurnsZeroToolRetry    = 1
)

// lensMaxTurns returns the classified hard turn cap for a skill-based Review Lens.
// 0 means unbounded. Verification and Lead Reviewer are intentionally unbounded.
func lensMaxTurns(l *lens.ResolvedLens, repoCtx *RepoContextSummary) int {
	if l == nil {
		return 0
	}
	switch l.ID {
	case lensIDVerification:
		return 0
	case lensIDArchitecture:
		if archPromptComplete(repoCtx, l.Model) {
			return maxTurnsArchComplete
		}
		return maxTurnsArchIncomplete
	case lensIDSpec:
		if repoCtx != nil && repoCtx.SpecDiffComplete {
			if repoCtx.SpecDocsComplete {
				return maxTurnsStaticComplete
			}
			if len(repoCtx.OmittedSpecDocs) > 0 {
				return maxTurnsSpecDocsOnly
			}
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
