package reviewer

import (
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strings"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/ctxpack"
	"github.com/hryang/code-review/internal/diffpack"
	"github.com/hryang/code-review/internal/lens"
)

func shardPackBudget(lensesList []lens.ResolvedLens) int {
	return SharedPackingProfile(lensesList, config.Default().Session).HardBytes
}

// packReviewShards re-packs prebuilt shards through the single-pass compiler
// using the minimum PackingProfile across lensesList.
func packReviewShards(src fs.FS, shards []ReviewShard, lensesList []lens.ResolvedLens) []ReviewShard {
	profile := SharedPackingProfile(lensesList, config.Default().Session)
	limits := shardPackLimitsFromProfile(profile, config.Default().Session)
	compiler := shardCompiler{src: src, limits: limits}
	out := make([]ReviewShard, 0, len(shards))
	for i := range shards {
		units := shardUnitsFromReviewShard(&shards[i])
		if len(units) == 0 {
			copied := shards[i]
			out = append(out, copied)
			continue
		}
		out = append(out, compiler.packUnits(units)...)
	}
	for i := range out {
		out[i].Index = i + 1
	}
	return out
}

func shardUnitsFromReviewShard(shard *ReviewShard) []shardUnit {
	patchByPath := make(map[string]string)
	weightByPath := make(map[string]int)
	for _, sl := range diffpack.SplitUnifiedDiff(shard.Patch, nil) {
		p := diffpack.NormalizeRepoPath(sl.Path)
		patchByPath[p] += sl.RawPatch
		weightByPath[p] += shardPackingWeight(sl.RawPatch)
	}
	groups := make(map[string]*shardUnit)
	ordered := make([]*shardUnit, 0, len(shard.Files))
	for _, raw := range shard.Files {
		p := diffpack.NormalizeRepoPath(raw)
		if p == "" {
			continue
		}
		dir := path.Dir(p)
		stem := diffpack.CohesiveStem(p)
		key := fmt.Sprintf("%d::%s::%s", shard.Tier, dir, stem)
		u := groups[key]
		if u == nil {
			u = &shardUnit{key: key, dir: dir, tier: shard.Tier}
			groups[key] = u
			ordered = append(ordered, u)
		}
		weight := weightByPath[p]
		u.files = append(u.files, shardFile{path: p, patch: patchByPath[p], effBytes: weight, tier: shard.Tier})
		u.effBytes += weight
	}
	out := make([]shardUnit, 0, len(ordered))
	for _, u := range ordered {
		if u == nil {
			continue
		}
		slices.SortFunc(u.files, func(a, b shardFile) int {
			return strings.Compare(a.path, b.path)
		})
		out = append(out, *u)
	}
	return out
}

// compileReviewShardRecursive compiles a prebuilt shard and, when multi-file
// compilation reports NeedsSplit, recursively splits its files by byte weight.
// Single huge files are allowed to keep their own shard with degraded windows.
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
	copied := *shard
	degraded := pack
	degraded.NeedsSplit = false
	copied.Pack = &degraded
	return []ReviewShard{copied}
}

func splitReviewShard(shard *ReviewShard) []ReviewShard {
	if len(shard.Files) < 2 {
		return nil
	}
	patchByPath := make(map[string]string)
	weightByPath := make(map[string]int)
	for _, slice := range diffpack.SplitUnifiedDiff(shard.Patch, nil) {
		p := diffpack.NormalizeRepoPath(slice.Path)
		patchByPath[p] += slice.RawPatch
		weightByPath[p] += shardPackingWeight(slice.RawPatch)
	}
	files := slices.Clone(shard.Files)
	weights := make([]int, len(files))
	for i := range files {
		weights[i] = weightByPath[diffpack.NormalizeRepoPath(files[i])]
	}
	splitIdx := byteWeightBoundary(weights)
	if splitIdx <= 0 || splitIdx >= len(files) {
		return nil
	}
	makeChild := func(childFiles []string) ReviewShard {
		child := ReviewShard{
			Tier:    shard.Tier,
			Files:   slices.Clone(childFiles),
			PureDoc: shard.PureDoc,
		}
		var patch strings.Builder
		for _, p := range childFiles {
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
	return []ReviewShard{makeChild(files[:splitIdx]), makeChild(files[splitIdx:])}
}
