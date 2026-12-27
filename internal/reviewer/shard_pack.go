package reviewer

import (
	"io/fs"
	"slices"
	"strings"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/ctxpack"
	"github.com/hryang/code-review/internal/diffpack"
	"github.com/hryang/code-review/internal/lens"
)

func shardPackBudget(lensesList []lens.ResolvedLens) int {
	minCap := 0
	for i := range lensesList {
		l := &lensesList[i]
		if !l.Enabled || isGlobalWaveLens(l.ID) {
			continue
		}
		capBytes := inlineCapForModel(l.Model)
		if capBytes <= 0 {
			continue
		}
		if minCap == 0 || capBytes < minCap {
			minCap = capBytes
		}
	}
	if minCap == 0 {
		minCap = inlineCapForModel(config.DefaultLensModel)
	}
	return minCap
}

func packReviewShards(src fs.FS, shards []ReviewShard, lensesList []lens.ResolvedLens) []ReviewShard {
	budget := shardPackBudget(lensesList)
	out := make([]ReviewShard, 0, len(shards))
	for i := range shards {
		out = append(out, compileReviewShardRecursive(src, &shards[i], budget)...)
	}
	for i := range out {
		out[i].Index = i + 1
	}
	return out
}

func compileReviewShardRecursive(src fs.FS, shard *ReviewShard, budget int) []ReviewShard {
	pack := ctxpack.Compile(src, shard.Patch, budget)
	if !pack.NeedsSplit {
		copied := *shard
		copied.Pack = &pack
		return []ReviewShard{copied}
	}
	if len(shard.Files) > 1 {
		children := splitReviewShard(shard)
		if len(children) == 2 {
			left := compileReviewShardRecursive(src, &children[0], budget)
			right := compileReviewShardRecursive(src, &children[1], budget)
			return append(left, right...)
		}
	}
	degraded := ctxpack.CompileDegraded(src, shard.Patch, budget)
	copied := *shard
	copied.Pack = &degraded
	return []ReviewShard{copied}
}

func splitReviewShard(shard *ReviewShard) []ReviewShard {
	if len(shard.Files) < 2 {
		return nil
	}
	patchByPath := make(map[string]string)
	for _, slice := range diffpack.SplitUnifiedDiff(shard.Patch, nil) {
		p := diffpack.NormalizeRepoPath(slice.Path)
		patchByPath[p] += slice.RawPatch
	}
	mid := len(shard.Files) / 2
	if mid <= 0 || mid >= len(shard.Files) {
		return nil
	}
	makeChild := func(files []string) ReviewShard {
		child := ReviewShard{
			Tier:    shard.Tier,
			Files:   slices.Clone(files),
			PureDoc: shard.PureDoc,
		}
		var patch strings.Builder
		for _, p := range files {
			norm := diffpack.NormalizeRepoPath(p)
			raw := patchByPath[norm]
			if raw == "" {
				continue
			}
			patch.WriteString(raw)
			child.EffBytes += shardPackingWeight(raw)
		}
		child.Patch = patch.String()
		return child
	}
	return []ReviewShard{makeChild(shard.Files[:mid]), makeChild(shard.Files[mid:])}
}
