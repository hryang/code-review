package reviewer

import (
	"github.com/hryang/code-review/internal/diffpack"
	"github.com/hryang/code-review/internal/lens"
)

type inlineShardState struct {
	applicable bool
	complete   bool
}

func inlineShardStateForPrompt(ctx *RepoContextSummary, l *lens.ResolvedLens) inlineShardState {
	if ctx == nil || l == nil || l.ID == lensIDArchitecture || len(ctx.ShardFiles) == 0 {
		return inlineShardState{}
	}
	shardEff := ctx.ShardEffBytes
	if shardEff <= 0 {
		shardEff = inlineShardWeight(ctx.NetDiff)
	}
	if shardEff > PackingProfileForModel(l.Model).HardBytes {
		return inlineShardState{applicable: true, complete: false}
	}
	excludedLockfiles, hasDeleted := inlineShardExclusions(ctx.NetDiff)
	return inlineShardState{applicable: true, complete: excludedLockfiles == 0 && !hasDeleted}
}

func inlineShardExclusions(netDiff string) (excludedLockfiles int, hasDeleted bool) {
	for _, sl := range diffpack.SplitUnifiedDiff(netDiff, nil) {
		if sl.Tier == diffpack.TierT2ALockfile || diffpack.IsLockfilePath(sl.Path) {
			excludedLockfiles++
			continue
		}
		if sl.Status == "D" {
			hasDeleted = true
		}
	}
	return excludedLockfiles, hasDeleted
}

func inlineShardWeight(netDiff string) int {
	slicesList := diffpack.SplitUnifiedDiff(netDiff, nil)
	total := 0
	for i := range slicesList {
		sl := &slicesList[i]
		eff := diffpack.EffectivePromptBytes(sl.RawPatch)
		if sl.Status == "D" {
			eff = min(eff, deletedFileShardWeightBytes)
		}
		total += eff
	}
	return total
}
