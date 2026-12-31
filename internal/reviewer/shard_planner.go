package reviewer

import (
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/ctxpack"
	"github.com/hryang/code-review/internal/depgraph"
	"github.com/hryang/code-review/internal/diffpack"
	"github.com/hryang/code-review/internal/lens"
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
	gitlabCIPath:          true,
	"azure-pipelines.yml": true,
	".travis.yml":         true,
}

// ReviewShard is a Round 1 Wave Sweep concurrent static review partition.
type ReviewShard struct {
	Index             int
	Tier              int
	Files             []string
	Patch             string
	EffBytes          int
	PureDoc           bool
	PureTestOrFixture bool
	Pool              string
	Pack              *ctxpack.Pack
	PatchPath         string
}

type shardFile struct {
	path     string
	patch    string
	effBytes int
	tier     int
}

type shardUnit struct {
	key               string
	dir               string
	tier              int
	pureTestOrFixture bool
	files             []shardFile
	effBytes          int
}

// PlanShards partitions changed files into tier-isolated, dependency-ordered
// Review Shards using the default static lens model profile and single-pass
// compile-time packing over the read-only workspace.
func PlanShards(repoRoot, netDiff string, changedFiles []string, cfg config.SessionConfig) []ReviewShard { //nolint:gocritic // value param matches concise planner API
	return planShardsWithProfile(os.DirFS(filepath.Clean(repoRoot)), repoRoot, netDiff, changedFiles, cfg, SharedPackingProfile(nil, cfg))
}

// PlanShardsForLenses builds the single shared static shard tree for all
// enabled non-global Review Lenses, using the minimum PackingProfile among them
// and single-pass compile-time ctxpack confirmation over src.
func PlanShardsForLenses(
	src fs.FS,
	repoRoot, netDiff string,
	changedFiles []string,
	cfg config.SessionConfig, //nolint:gocritic // value param matches concise planner API
	lensesList []lens.ResolvedLens,
) []ReviewShard {
	return planShardsWithProfile(src, repoRoot, netDiff, changedFiles, cfg, SharedPackingProfile(lensesList, cfg))
}

func planShardsWithProfile(
	src fs.FS,
	repoRoot, netDiff string,
	changedFiles []string,
	cfg config.SessionConfig, //nolint:gocritic // value param matches concise planner API
	profile PackingProfile,
) []ReviewShard {
	shards, _ := planShardsWithProfileStats(src, repoRoot, netDiff, changedFiles, cfg, profile)
	return shards
}

// shardPlanStats captures deterministic planner counters for offline complexity
// assertions (single-pass compile reuse and linear compile call count).
type shardPlanStats struct {
	ctxpack.CompileStats

	ChangedFiles     int
	Units            int
	Shards           int
	CompileCalls     int
	CompileCacheHits int
}

func planShardsWithProfileStats(
	src fs.FS,
	repoRoot, netDiff string,
	changedFiles []string,
	cfg config.SessionConfig, //nolint:gocritic // value param matches concise planner API
	profile PackingProfile,
) ([]ReviewShard, shardPlanStats) {
	orderedPaths, patchByPath := collectShardPaths(netDiff, changedFiles)
	if len(orderedPaths) == 0 {
		return nil, shardPlanStats{}
	}
	units := buildShardUnits(repoRoot, orderedPaths, patchByPath)
	sortShardUnits(repoRoot, units)
	limits := shardPackLimitsFromProfile(profile, cfg)
	compiler := shardCompiler{src: src, limits: limits, compiler: ctxpack.NewCompiler(src)}
	shards := compiler.packUnits(units)
	for i := range shards {
		shards[i].Index = i + 1
	}
	stats := shardPlanStats{
		ChangedFiles:     len(orderedPaths),
		Units:            len(units),
		Shards:           len(shards),
		CompileCalls:     compiler.compileCalls,
		CompileCacheHits: compiler.compileCacheHits,
	}
	if compiler.compiler != nil {
		stats.CompileStats = compiler.compiler.Stats()
	}
	return shards, stats
}

type shardPackLimits struct {
	SoftBytes int
	HardBytes int
	MaxFiles  int
}

func shardPackLimitsFromProfile(profile PackingProfile, cfg config.SessionConfig) shardPackLimits { //nolint:gocritic // value param matches concise session API
	hard := max(1, profile.HardBytes)
	soft := max(1, min(profile.SoftBytes, hard))
	maxFiles := max(1, profile.SoftFiles)
	if cfg.ShardMaxFiles > 0 && cfg.ShardMaxFiles < maxFiles {
		maxFiles = cfg.ShardMaxFiles
	}
	return shardPackLimits{SoftBytes: soft, HardBytes: hard, MaxFiles: maxFiles}
}

type shardCompiler struct {
	src              fs.FS
	limits           shardPackLimits
	cache            map[string]ctxpack.Pack
	compiler         *ctxpack.Compiler
	compileCalls     int
	compileCacheHits int
}

func (c *shardCompiler) packUnits(units []shardUnit) []ReviewShard {
	ordered := c.groupUnitsByCompleteness(units)
	var out []ReviewShard
	var cur []shardUnit
	curTier := -1
	curPure := false
	flush := func() {
		if len(cur) == 0 {
			return
		}
		out = append(out, c.finalizeUnits(cur)...)
		cur = nil
		curTier = -1
		curPure = false
	}

	for i := range ordered {
		u := ordered[i]
		if c.unitNeedsSplit(u) {
			flush()
			out = append(out, c.splitAndPackUnit(u)...)
			continue
		}
		if len(cur) == 0 {
			cur = []shardUnit{u}
			curTier = u.tier
			curPure = u.pureTestOrFixture
			continue
		}
		if u.tier != curTier || u.pureTestOrFixture != curPure || c.wouldExceedHardOrFiles(cur, u) {
			flush()
			cur = []shardUnit{u}
			curTier = u.tier
			curPure = u.pureTestOrFixture
			continue
		}
		merged := append(slices.Clone(cur), u)
		mergedPack, ok := c.confirmMerge(cur, u, merged)
		if !ok {
			flush()
			cur = []shardUnit{u}
			curTier = u.tier
			curPure = u.pureTestOrFixture
			continue
		}
		cur = merged
		if diffpack.EffectivePromptBytes(mergedPack.Body) >= c.limits.SoftBytes {
			flush()
		}
	}
	flush()
	return out
}

// groupUnitsByCompleteness orders Complete=true units before Complete=false
// units within each contiguous (tier, dir) run while preserving cross-directory
// dependency order, so alternating complete/incomplete stems in the same
// package merge cleanly into fewer shards without downgrading completeness.
func (c *shardCompiler) groupUnitsByCompleteness(units []shardUnit) []shardUnit {
	if len(units) <= 1 {
		return units
	}
	out := slices.Clone(units)
	for start := 0; start < len(out); {
		end := start + 1
		for end < len(out) && out[end].tier == out[start].tier && out[end].dir == out[start].dir && out[end].pureTestOrFixture == out[start].pureTestOrFixture {
			end++
		}
		if end-start > 1 {
			completeByKey := make(map[string]bool, end-start)
			for i := start; i < end; i++ {
				completeByKey[out[i].key] = c.unitIsComplete(out[i])
			}
			slices.SortStableFunc(out[start:end], func(a, b shardUnit) int {
				ca, cb := completeByKey[a.key], completeByKey[b.key]
				if ca != cb {
					if ca {
						return -1
					}
					return 1
				}
				return strings.Compare(a.key, b.key)
			})
		}
		start = end
	}
	return out
}

func (c *shardCompiler) unitIsComplete(u shardUnit) bool { //nolint:gocritic // shardUnit stays a compact value during packing
	if !completeCapable(u.files) || len(u.files) > c.limits.MaxFiles || u.effBytes > c.limits.HardBytes {
		return false
	}
	return c.compileUnits([]shardUnit{u}).Complete
}

func (c *shardCompiler) splitAndPackUnit(u shardUnit) []ReviewShard { //nolint:gocritic // shardUnit stays a compact value during packing
	left, right, ok := splitUnitByByteWeight(u)
	if !ok {
		return c.finalizeUnits([]shardUnit{u})
	}
	out := c.packUnits([]shardUnit{left})
	return append(out, c.packUnits([]shardUnit{right})...)
}

func (c *shardCompiler) unitNeedsSplit(u shardUnit) bool { //nolint:gocritic // shardUnit stays a compact value during packing
	if len(u.files) <= 1 {
		return false
	}
	return len(u.files) > c.limits.MaxFiles || u.effBytes > c.limits.HardBytes
}

func (c *shardCompiler) wouldExceedHardOrFiles(cur []shardUnit, next shardUnit) bool { //nolint:gocritic // shardUnit stays a compact value during packing
	return len(flattenShardUnits(cur))+len(next.files) > c.limits.MaxFiles ||
		shardLowerBound(cur)+next.effBytes > c.limits.HardBytes
}

func shardLowerBound(units []shardUnit) int {
	total := 0
	for i := range units {
		total += units[i].effBytes
	}
	return total
}

func (c *shardCompiler) confirmMerge(cur []shardUnit, next shardUnit, merged []shardUnit) (ctxpack.Pack, bool) { //nolint:gocritic // shardUnit stays a compact value during packing
	pack := c.compileUnits(merged)
	if pack.NeedsSplit || diffpack.EffectivePromptBytes(pack.Body) > c.limits.HardBytes {
		return pack, false
	}
	if pack.Complete {
		return pack, true
	}
	if completeCapable(flattenShardFiles(cur)) && c.compileUnits(cur).Complete {
		return pack, false
	}
	if completeCapable(next.files) && c.compileUnits([]shardUnit{next}).Complete {
		return pack, false
	}
	return pack, true
}

func (c *shardCompiler) finalizeUnits(units []shardUnit) []ReviewShard {
	if len(units) == 0 {
		return nil
	}
	shard := reviewShardFromUnits(units)
	pack := c.compileShard(shard.Patch)
	if pack.NeedsSplit || diffpack.EffectivePromptBytes(pack.Body) > c.limits.HardBytes {
		if left, right, ok := splitUnitsByByteWeight(units); ok {
			out := c.finalizeUnits(left)
			return append(out, c.finalizeUnits(right)...)
		}
		pack.NeedsSplit = false
	}
	shard.Pack = &pack
	return []ReviewShard{shard}
}

func completeCapable(files []shardFile) bool {
	for i := range files {
		p := diffpack.NormalizeRepoPath(files[i].path)
		if diffpack.IsLockfilePath(p) {
			return false
		}
		if strings.HasSuffix(strings.ToLower(p), ".go") {
			continue
		}
		if !isSelfContainedPath(p) {
			return false
		}
	}
	return len(files) > 0
}

func (c *shardCompiler) compileUnits(units []shardUnit) ctxpack.Pack {
	return c.compileShard(unitsPatch(units))
}

func (c *shardCompiler) compileShard(patch string) ctxpack.Pack {
	if cached, ok := c.cache[patch]; ok {
		c.compileCacheHits++
		return cached
	}
	if c.compiler == nil {
		c.compiler = ctxpack.NewCompiler(c.src)
	}
	pack := c.compiler.Compile(patch, c.limits.HardBytes)
	c.compileCalls++
	if c.cache == nil {
		c.cache = make(map[string]ctxpack.Pack)
	}
	c.cache[patch] = pack
	return pack
}

func reviewShardFromUnits(units []shardUnit) ReviewShard {
	files := flattenShardUnits(units)
	shard := ReviewShard{
		Tier:              units[0].tier,
		Files:             files,
		PureDoc:           units[0].tier == 0 || units[0].tier == 3,
		PureTestOrFixture: units[0].pureTestOrFixture,
	}
	var patch strings.Builder
	for i := range units {
		for j := range units[i].files {
			shard.EffBytes += units[i].files[j].effBytes
			patch.WriteString(units[i].files[j].patch)
		}
	}
	shard.Patch = patch.String()
	return shard
}

func flattenShardFiles(units []shardUnit) []shardFile {
	total := 0
	for i := range units {
		total += len(units[i].files)
	}
	files := make([]shardFile, 0, total)
	for i := range units {
		files = append(files, units[i].files...)
	}
	return files
}

func flattenShardUnits(units []shardUnit) []string {
	total := 0
	for i := range units {
		total += len(units[i].files)
	}
	files := make([]string, 0, total)
	for i := range units {
		for j := range units[i].files {
			files = append(files, units[i].files[j].path)
		}
	}
	return files
}

func unitsPatch(units []shardUnit) string {
	var b strings.Builder
	for i := range units {
		for j := range units[i].files {
			b.WriteString(units[i].files[j].patch)
		}
	}
	return b.String()
}

func splitUnitsByByteWeight(units []shardUnit) (left, right []shardUnit, ok bool) {
	if len(units) == 0 {
		return nil, nil, false
	}
	if len(units) == 1 {
		l, r, splitOK := splitUnitByByteWeight(units[0])
		if !splitOK {
			return nil, nil, false
		}
		return []shardUnit{l}, []shardUnit{r}, true
	}
	weights := make([]int, len(units))
	for i := range units {
		weights[i] = units[i].effBytes
	}
	splitIdx := byteWeightBoundary(weights)
	if splitIdx <= 0 || splitIdx >= len(units) {
		return nil, nil, false
	}
	return slices.Clone(units[:splitIdx]), slices.Clone(units[splitIdx:]), true
}

func splitUnitByByteWeight(u shardUnit) (left, right shardUnit, ok bool) { //nolint:gocritic // shardUnit stays a compact value during packing
	if len(u.files) < 2 {
		return shardUnit{}, shardUnit{}, false
	}
	weights := make([]int, len(u.files))
	for i := range u.files {
		weights[i] = u.files[i].effBytes
	}
	splitIdx := byteWeightBoundary(weights)
	if splitIdx <= 0 || splitIdx >= len(u.files) {
		return shardUnit{}, shardUnit{}, false
	}
	left = u
	left.files = slices.Clone(u.files[:splitIdx])
	left.effBytes = sumShardFileWeight(left.files)
	right = u
	right.files = slices.Clone(u.files[splitIdx:])
	right.effBytes = sumShardFileWeight(right.files)
	return left, right, true
}

// byteWeightBoundary chooses the split boundary between weights that best
// balances cumulative byte weight (ties prefer the earlier boundary). It
// always returns a valid interior boundary when at least two items exist.
func byteWeightBoundary(weights []int) int {
	if len(weights) < 2 {
		return 0
	}
	total := 0
	for _, w := range weights {
		total += w
	}
	if total <= 0 {
		return len(weights) / 2
	}
	bestIdx := 1
	bestDiff := total
	cum := 0
	for i := range len(weights) - 1 {
		cum += weights[i]
		diff := absIntValue(cum*2 - total)
		if diff < bestDiff {
			bestDiff = diff
			bestIdx = i + 1
		}
	}
	return bestIdx
}

func absIntValue(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

func sumShardFileWeight(files []shardFile) int {
	total := 0
	for i := range files {
		total += files[i].effBytes
	}
	return total
}

func isSelfContainedPath(relPath string) bool {
	norm := diffpack.NormalizeRepoPath(relPath)
	if norm == "" || diffpack.IsLockfilePath(norm) || diffpack.IsManifestPath(norm) {
		return diffpack.IsManifestPath(norm)
	}
	switch strings.ToLower(path.Ext(norm)) {
	case ".md", ".txt", ".rst", ".yaml", ".yml", ".json", ".toml":
		return true
	default:
		return false
	}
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
		if a.tier == 1 && a.pureTestOrFixture != b.pureTestOrFixture {
			if a.pureTestOrFixture {
				return 1
			}
			return -1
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
			u = &shardUnit{key: key, dir: dir, tier: tier, pureTestOrFixture: true}
			groups[key] = u
		} else if tier < u.tier {
			u.tier = tier
		}
		if !isTestMockOrFixturePath(p) {
			u.pureTestOrFixture = false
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
	if diffpack.IsTestMockOrFixturePath(norm) && !diffpack.IsManifestPath(norm) && !diffpack.IsContractPath(norm) {
		return 1
	}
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

// isTestMockOrFixturePath delegates to the shared diffpack predicate.
func isTestMockOrFixturePath(relPath string) bool {
	return diffpack.IsTestMockOrFixturePath(relPath)
}
