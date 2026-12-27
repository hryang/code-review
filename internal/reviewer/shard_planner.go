package reviewer

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/ctxpack"
	"github.com/hryang/code-review/internal/depgraph"
	"github.com/hryang/code-review/internal/diffpack"
)

const shardDocHeadLimit = 8 * 1024

var shardCIConfigDirs = []string{
	".github/",
	".gitlab/",
	".circleci/",
	".buildkite/",
	".devcontainer/",
	".husky/",
}

var shardCIConfigBasenames = map[string]bool{
	".gitlab-ci.yml":      true,
	"azure-pipelines.yml": true,
	".travis.yml":         true,
}

// ReviewShard is a Round 1 Wave Sweep concurrent static review partition.
type ReviewShard struct {
	Index    int
	Tier     int
	Files    []string
	Patch    string
	EffBytes int
	PureDoc  bool
	Pack     *ctxpack.Pack
}

type shardFile struct {
	path     string
	patch    string
	effBytes int
	tier     int
}

type shardUnit struct {
	key      string
	dir      string
	tier     int
	files    []shardFile
	effBytes int
}

// PlanShards partitions changed files into tier-isolated, dependency-ordered
// Review Shards bounded by cfg.ShardMaxDiffBytes (effective bytes) and cfg.ShardMaxFiles.
func PlanShards(repoRoot, netDiff string, changedFiles []string, cfg config.SessionConfig) []ReviewShard { //nolint:gocritic // value param matches concise planner API
	orderedPaths, patchByPath := collectShardPaths(netDiff, changedFiles)
	if len(orderedPaths) == 0 {
		return nil
	}

	units := buildShardUnits(repoRoot, orderedPaths, patchByPath)
	sortShardUnits(repoRoot, units)

	maxBytes := max(1, cfg.ShardMaxDiffBytes)
	maxFiles := max(1, cfg.ShardMaxFiles)
	return packShardUnits(units, maxBytes, maxFiles)
}

func collectShardPaths(netDiff string, changedFiles []string) (orderedPaths []string, patchByPath map[string]string) {
	fileSlices := diffpack.SplitUnifiedDiff(netDiff, nil)
	patchByPath = make(map[string]string, len(fileSlices))
	seen := make(map[string]bool, len(changedFiles)+len(fileSlices))
	orderedPaths = make([]string, 0, len(changedFiles)+len(fileSlices))

	for i := range fileSlices {
		p := normalizeRepoPath(fileSlices[i].Path)
		if p == "" {
			continue
		}
		patchByPath[p] += fileSlices[i].RawPatch
		if !seen[p] {
			seen[p] = true
			orderedPaths = append(orderedPaths, p)
		}
	}
	for _, raw := range changedFiles {
		p := normalizeRepoPath(raw)
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		orderedPaths = append(orderedPaths, p)
	}
	return orderedPaths, patchByPath
}

func sortShardUnits(repoRoot string, units []shardUnit) {
	srcDirSet := make(map[string]bool)
	for i := range units {
		if units[i].tier == 1 && unitHasGraphSource(&units[i]) {
			srcDirSet[units[i].dir] = true
		}
	}

	g := depgraph.BuildGraph(repoRoot, srcDirSet)
	dirOrderIdx := make(map[string]int, len(g.Ordered))
	for i, d := range g.Ordered {
		dirOrderIdx[d] = i
	}

	slices.SortFunc(units, func(a, b shardUnit) int {
		if a.tier != b.tier {
			return a.tier - b.tier
		}
		if a.tier == 1 {
			ai := dirOrderOrFallback(dirOrderIdx, a.dir, len(g.Ordered))
			bi := dirOrderOrFallback(dirOrderIdx, b.dir, len(g.Ordered))
			if ai != bi {
				return ai - bi
			}
		}
		if a.dir != b.dir {
			return strings.Compare(a.dir, b.dir)
		}
		return strings.Compare(a.key, b.key)
	})
}

func unitHasGraphSource(u *shardUnit) bool {
	for j := range u.files {
		if isShardSourceForGraph(u.files[j].path) {
			return true
		}
	}
	return false
}

func dirOrderOrFallback(orderIdx map[string]int, dir string, fallback int) int {
	if idx, ok := orderIdx[dir]; ok {
		return idx
	}
	return fallback
}

const deletedFileShardWeightBytes = 2 * 1024

func buildShardUnits(repoRoot string, paths []string, patchByPath map[string]string) []shardUnit {
	groups := make(map[string]*shardUnit)
	for _, p := range paths {
		patch := patchByPath[p]
		tier := classifyShardTier(repoRoot, p, patch)
		dir := path.Dir(p)
		stem := diffpack.CohesiveStem(p)
		key := fmt.Sprintf("%d::%s::%s", tier, dir, stem)
		weight := shardPackingWeight(patch)
		u := groups[key]
		if u == nil {
			u = &shardUnit{key: key, dir: dir, tier: tier}
			groups[key] = u
		} else if tier < u.tier {
			u.tier = tier
		}
		u.files = append(u.files, shardFile{
			path:     p,
			patch:    patch,
			effBytes: weight,
			tier:     tier,
		})
		u.effBytes += weight
	}

	out := make([]shardUnit, 0, len(groups))
	for _, u := range groups {
		slices.SortFunc(u.files, func(a, b shardFile) int {
			return strings.Compare(a.path, b.path)
		})
		out = append(out, *u)
	}
	return out
}

func shardPackingWeight(patch string) int {
	eff := diffpack.EffectivePromptBytes(patch)
	if isDeletedFilePatch(patch) {
		return min(eff, deletedFileShardWeightBytes)
	}
	return eff
}

func isDeletedFilePatch(patch string) bool {
	slicesList := diffpack.SplitUnifiedDiff(patch, nil)
	for i := range slicesList {
		if slicesList[i].Status == "D" {
			return true
		}
	}
	return false
}

func packShardUnits(units []shardUnit, maxBytes, maxFiles int) []ReviewShard {
	var shards []ReviewShard
	var cur ReviewShard
	var curPatch strings.Builder
	curTier := -1

	flush := func() {
		if len(cur.Files) == 0 {
			return
		}
		cur.Index = len(shards) + 1
		cur.Patch = curPatch.String()
		cur.PureDoc = cur.Tier == 0 || cur.Tier == 3
		shards = append(shards, cur)
		cur = ReviewShard{}
		curPatch.Reset()
	}

	for i := range units {
		u := &units[i]
		tierChange := len(cur.Files) > 0 && u.tier != curTier
		wouldExceed := len(cur.Files) > 0 && (len(cur.Files)+len(u.files) > maxFiles || cur.EffBytes+u.effBytes > maxBytes)
		if tierChange || wouldExceed {
			flush()
		}
		curTier = u.tier
		cur.Tier = u.tier
		for j := range u.files {
			cur.Files = append(cur.Files, u.files[j].path)
			curPatch.WriteString(u.files[j].patch)
			cur.EffBytes += u.files[j].effBytes
		}
	}
	flush()
	return shards
}

func classifyShardTier(repoRoot, relPath, patch string) int {
	norm := diffpack.NormalizeRepoPath(relPath)
	if norm == "" {
		return 1
	}
	if diffpack.IsManifestPath(norm) || diffpack.IsLockfilePath(norm) {
		return 2
	}
	if !diffpack.IsTestFixtureDocPath(norm) {
		if diffpack.IsPathAuthoritativeDesignDoc(norm) {
			return 0
		}
		if diffpack.IsDocPath(norm) && !diffpack.IsExemptNarrativeDocPath(norm) && shardDocHasDesignMarkers(repoRoot, norm, patch) {
			return 0
		}
		if (diffpack.IsExemptNarrativeDocPath(norm) || diffpack.IsDocPath(norm)) && !diffpack.IsRuntimeDocAsset(norm) {
			return 3
		}
	}
	lower := strings.ToLower(norm)
	base := path.Base(lower)
	dir := path.Dir(lower)
	if isShardCIConfig(norm, lower, base, dir) {
		return 2
	}
	return 1
}

func isShardCIConfig(norm, lower, base, dir string) bool {
	if diffpack.IsManifestPath(norm) || diffpack.IsLockfilePath(norm) || shardCIConfigBasenames[base] {
		return true
	}
	for _, prefix := range shardCIConfigDirs {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return dir == "." && (strings.HasPrefix(base, ".") ||
		strings.HasSuffix(base, ".yml") ||
		strings.HasSuffix(base, ".yaml") ||
		strings.HasSuffix(base, ".toml") ||
		strings.HasSuffix(base, ".json"))
}

func shardDocHasDesignMarkers(repoRoot, norm, patch string) bool {
	if patch != "" && diffpack.HasDesignDocMarkers(patch) {
		return true
	}
	if strings.TrimSpace(repoRoot) == "" {
		return false
	}
	f, err := os.Open(filepath.Clean(filepath.Join(filepath.Clean(repoRoot), filepath.FromSlash(norm))))
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	buf := make([]byte, shardDocHeadLimit)
	n, _ := f.Read(buf)
	if n <= 0 {
		return false
	}
	return diffpack.HasDesignDocMarkers(string(buf[:n]))
}

func isShardSourceForGraph(relPath string) bool {
	return !diffpack.IsDocPath(relPath) && !diffpack.IsTestFixtureDocPath(relPath) && !diffpack.IsExemptNarrativeDocPath(relPath)
}

func hasNonTier3Shards(shards []ReviewShard) bool {
	for i := range shards {
		if shards[i].Tier != 3 {
			return true
		}
	}
	return false
}
