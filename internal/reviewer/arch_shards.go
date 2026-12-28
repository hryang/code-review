package reviewer

import (
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/ctxpack"
	"github.com/hryang/code-review/internal/depgraph"
	"github.com/hryang/code-review/internal/diffpack"
	"github.com/hryang/code-review/internal/lens"
	"github.com/hryang/code-review/internal/protocol"
)

func buildArchExplicitT0(ctx *RepoContextSummary) map[string]bool {
	explicitT0 := make(map[string]bool)
	if ctx == nil {
		return explicitT0
	}
	addAll := func(paths []string) {
		for _, p := range paths {
			if norm := normalizeRepoPath(p); norm != "" {
				explicitT0[norm] = true
			}
		}
	}
	addAll(ctx.Architecture.ModifiedDesignDocs)
	addAll(ctx.SpecPaths)
	addAll(ctx.Architecture.UnchangedADRs)
	addAll(ctx.Architecture.UnchangedCanonicalDocs)
	return explicitT0
}

type archCandidateSet struct {
	candidates    []diffpack.FileSlice
	explicitT0    map[string]bool
	excludedLocks int
	excludedTests int
	excludedDocs  int
	totalEff      int
	totalRaw      int
}

func collectArchCandidates(ctx *RepoContextSummary) archCandidateSet {
	cs := archCandidateSet{
		explicitT0: buildArchExplicitT0(ctx),
	}
	allSlices := diffpack.SplitUnifiedDiff(ctx.NetDiff, cs.explicitT0)
	var testSlices []diffpack.FileSlice
	for i := range allSlices {
		sl := allSlices[i]
		switch sl.Tier {
		case diffpack.TierT2ALockfile:
			cs.excludedLocks++
		case diffpack.TierT2BTest:
			testSlices = append(testSlices, sl)
		case diffpack.TierT0DesignOrManifest, diffpack.TierT1Production:
			if diffpack.IsBoilerplateSlice(&sl) {
				cs.excludedDocs++
				continue
			}
			cs.candidates = append(cs.candidates, sl)
			cs.totalEff += diffpack.EffectivePromptBytes(sl.RawPatch)
			cs.totalRaw += len(sl.RawPatch)
		}
	}
	if len(cs.candidates) == 0 && len(testSlices) > 0 {
		for i := range testSlices {
			cs.candidates = append(cs.candidates, testSlices[i])
			cs.totalEff += diffpack.EffectivePromptBytes(testSlices[i].RawPatch)
			cs.totalRaw += len(testSlices[i].RawPatch)
		}
		cs.excludedTests = 0
	} else {
		cs.excludedTests = len(testSlices)
	}
	sortArchCandidatesTopologically(ctx.RepoRoot, cs.candidates)
	return cs
}

func sortArchCandidatesTopologically(repoRoot string, slicesList []diffpack.FileSlice) {
	dirSet := make(map[string]bool)
	for i := range slicesList {
		if slicesList[i].Tier != diffpack.TierT0DesignOrManifest {
			dirSet[path.Dir(normalizeRepoPath(slicesList[i].Path))] = true
		}
	}
	g := depgraph.BuildGraph(repoRoot, dirSet)
	dirOrder := make(map[string]int, len(g.Ordered))
	for i, d := range g.Ordered {
		dirOrder[d] = i
	}
	slices.SortFunc(slicesList, func(a, b diffpack.FileSlice) int {
		if a.Tier != b.Tier {
			return int(a.Tier - b.Tier)
		}
		if a.Tier != diffpack.TierT0DesignOrManifest {
			ai := dirOrderOrFallback(dirOrder, path.Dir(normalizeRepoPath(a.Path)), len(g.Ordered))
			bi := dirOrderOrFallback(dirOrder, path.Dir(normalizeRepoPath(b.Path)), len(g.Ordered))
			if ai != bi {
				return ai - bi
			}
		}
		return strings.Compare(a.Path, b.Path)
	})
}

type rawArchShard struct {
	files []string
	patch strings.Builder
	eff   int
	raw   int
}

func buildArchShardContexts(prep *round1Prep) []RepoContextSummary {
	model := modelFromPrepArchitectureTask(prep)
	return buildArchShardContextsForModel(prep, model)
}

func modelFromPrepArchitectureTask(prep *round1Prep) string {
	if prep != nil {
		for i := range prep.tasks {
			if prep.tasks[i].lens.ID == lensIDArchitecture && strings.TrimSpace(prep.tasks[i].lens.Model) != "" {
				return prep.tasks[i].lens.Model
			}
		}
	}
	return config.DefaultArchitectureModel
}

func resolvedArchitectureModel(lensesList []lens.ResolvedLens, cfg *config.Config) string {
	for i := range lensesList {
		if lensesList[i].ID == lensIDArchitecture && strings.TrimSpace(lensesList[i].Model) != "" {
			return lensesList[i].Model
		}
	}
	if cfg != nil {
		if lensCfg, ok := cfg.Lenses[lensIDArchitecture]; ok && strings.TrimSpace(lensCfg.Model) != "" {
			return lensCfg.Model
		}
	}
	return config.DefaultArchitectureModel
}

func prepArchSourceFS(prep *round1Prep) fs.FS {
	if prep == nil {
		return nil
	}
	if prep.treeFS != nil {
		return prep.treeFS
	}
	if prep.repoCtx.SnapshotFS != nil {
		return prep.repoCtx.SnapshotFS
	}
	root := prep.repoRoot
	if strings.TrimSpace(root) == "" {
		root = prep.repoCtx.RepoRoot
	}
	if strings.TrimSpace(root) != "" && dirExists(root) {
		return os.DirFS(root)
	}
	return nil
}

func archManifestPaths(manifest *DiffManifest) []string {
	paths := make([]string, 0, len(manifest.Files))
	for i := range manifest.Files {
		if norm := normalizeRepoPath(manifest.Files[i].Path); norm != "" {
			paths = append(paths, norm)
		}
	}
	return paths
}

func prepareArchSharedContext(
	base *RepoContextSummary,
	caps archInlineCaps,
	src fs.FS,
	hubSummaries []string,
) (skeleton, authBlock string, omittedAuth []string) {
	authBlock, omittedAuth = archAuthorityForContext(base, caps)
	skeleton = buildArchGlobalSkeleton(base, caps, hubSummaries, src)
	return skeleton, authBlock, omittedAuth
}

func prepareArchSingleContext(
	base *RepoContextSummary,
	model string,
	caps archInlineCaps,
	src fs.FS,
) RepoContextSummary {
	copied := *base
	packed := copied.ArchPackedDiff
	if packed == nil {
		computed := BuildArchitectureDiffPackForModel(&copied, model)
		packed = &computed
	}
	copied.ArchPackedDiff = packed
	authBlock, omittedAuth := archAuthorityForContext(&copied, caps)
	copied.ArchAuthorityBlock = authBlock
	copied.ArchOmittedAuthorityDocs = slices.Clone(omittedAuth)
	copied.ArchAuthorityCapsEff = caps.AuthorityEff
	copied.ArchGlobalSkeleton = buildArchGlobalSkeleton(&copied, caps, nil, src)
	copied.ArchSkeletonCapsEff = caps.SkeletonEff
	copied.ArchHubSummaries = nil
	manifest := archWaveManifest(&copied)
	copied.ArchCrossShardR1 = buildArchSingleCallR1(&copied, archManifestPaths(&manifest), src, caps.R1Eff)
	return copied
}

func buildArchShardContextsForModel(prep *round1Prep, model string) []RepoContextSummary {
	if prep == nil {
		return nil
	}
	caps := archInlineCapsForModel(model)
	src := prepArchSourceFS(prep)
	base := prep.repoCtx
	manifest := archWaveManifest(&base)
	if len(manifest.Files) > 0 {
		base.WaveManifest = manifest
		base.DiffManifest = manifest
	}
	if len(base.WaveChangedSymbols) == 0 {
		base.WaveChangedSymbols = archWaveChangedSymbols(&base, src)
	}
	if base.SnapshotFS == nil {
		base.SnapshotFS = src
	}
	if len(base.Architecture.PackageImports) == 0 && len(manifest.Files) > 0 {
		root := base.RepoRoot
		if strings.TrimSpace(root) == "" {
			root = prep.repoRoot
		}
		if strings.TrimSpace(root) != "" {
			base.Architecture.PackageImports = ExtractPackageImportSummary(root, manifest.Files)
		}
	}
	computed := BuildArchitectureDiffPackForModel(&base, model)
	packed := &computed
	base.ArchPackedDiff = packed
	if packed.Complete && len(packed.Omitted) == 0 && len(base.NetDiff) <= archSingleCallMaxDiffBytes &&
		archAuthorityComplete(&base, caps) {
		return []RepoContextSummary{prepareArchSingleContext(&base, model, caps, src)}
	}
	cs := collectArchCandidates(&base)
	if len(cs.candidates) == 0 {
		return []RepoContextSummary{prepareArchSingleContext(&base, model, caps, src)}
	}
	var edges []ctxpack.CallEdge
	if src != nil && strings.TrimSpace(base.NetDiff) != "" {
		edges = ctxpack.WaveCallEdges(src, base.NetDiff)
	}
	plan := planArchLayout(prep, cs, caps, src)
	if len(plan.shards) == 0 {
		return []RepoContextSummary{prepareArchSingleContext(&base, model, caps, src)}
	}
	skeleton, authBlock, omittedAuth := prepareArchSharedContext(&base, caps, src, plan.hubSummaries)
	out := make([]RepoContextSummary, 0, len(plan.shards))
	for idx := range plan.shards {
		planned := &plan.shards[idx]
		patchStr := planned.patchString()
		copied := base
		copied.NetDiff = patchStr
		copied.DiffManifest = archWaveManifest(&base)
		copied.WaveManifest = archWaveManifest(&base)
		copied.ShardIndex = idx + 1
		copied.TotalShards = len(plan.shards)
		copied.ShardFiles = append([]string(nil), planned.files...)

		var shardPacked diffpack.PackedDiff
		if fitsDualPromptCaps(patchStr, caps.ShardEff, caps.ShardRaw) {
			shardPacked = diffpack.PackedDiff{
				InlineBody:        patchStr,
				Complete:          true,
				ExcludedLockfiles: cs.excludedLocks,
				ExcludedTests:     cs.excludedTests,
				ExcludedDocs:      cs.excludedDocs,
			}
		} else {
			shardPacked = diffpack.PackArchitectureDiff(patchStr, &diffpack.PackOptions{
				MaxBytes:      caps.ShardEff,
				MaxRawBytes:   caps.ShardRaw,
				ExplicitT0:    cs.explicitT0,
				PriorityDirs:  extractPriorityDirsFromImports(base.Architecture.PackageImports),
				PriorityFiles: normalizePathSet(base.Architecture.ContractFiles),
			})
			shardPacked.ExcludedLockfiles = cs.excludedLocks
			shardPacked.ExcludedTests = cs.excludedTests
			shardPacked.ExcludedDocs = cs.excludedDocs
		}
		copied.ArchPackedDiff = &shardPacked
		copied.ArchGlobalSkeleton = skeleton
		copied.ArchSkeletonCapsEff = caps.SkeletonEff
		copied.ArchAuthorityBlock = authBlock
		copied.ArchOmittedAuthorityDocs = slices.Clone(omittedAuth)
		copied.ArchAuthorityCapsEff = caps.AuthorityEff
		copied.ArchHubSummaries = slices.Clone(plan.hubSummaries)
		copied.ArchShardPath = true
		copied.ArchCrossShardR1 = buildArchCrossShardR1(planned.files, edges, caps.R1Eff)
		out = append(out, copied)
	}
	return out
}

func packArchShardsGreedy(candidates []diffpack.FileSlice, caps archInlineCaps) []rawArchShard {
	var rawShards []rawArchShard
	var cur rawArchShard
	flush := func() {
		if len(cur.files) == 0 {
			return
		}
		rawShards = append(rawShards, cur)
		cur = rawArchShard{}
	}
	for i := range candidates {
		sl := candidates[i]
		eff := diffpack.EffectivePromptBytes(sl.RawPatch)
		raw := len(sl.RawPatch)
		if len(cur.files) > 0 && (cur.eff+eff > caps.ShardEff || cur.raw+raw > caps.ShardRaw) {
			flush()
		}
		cur.files = append(cur.files, sl.Path)
		cur.patch.WriteString(sl.RawPatch)
		cur.eff += eff
		cur.raw += raw
	}
	flush()
	return rawShards
}

func archMaxShards(totalEff, totalRaw int, caps archInlineCaps) int {
	effShards := (totalEff + caps.ShardEff - 1) / caps.ShardEff
	rawShards := (totalRaw + caps.ShardRaw - 1) / caps.ShardRaw
	return max(1, max(effShards, rawShards))
}

type archRepacker struct {
	shards    []rawArchShard
	cur       rawArchShard
	maxShards int
	caps      archInlineCaps
}

func (r *archRepacker) appendChunk(filePath, chunk string) {
	eff := diffpack.EffectivePromptBytes(chunk)
	raw := len(chunk)
	if !slices.Contains(r.cur.files, filePath) {
		r.cur.files = append(r.cur.files, filePath)
	}
	r.cur.patch.WriteString(chunk)
	r.cur.eff += eff
	r.cur.raw += raw
}

func (r *archRepacker) flush() {
	if r.cur.patch.Len() == 0 {
		return
	}
	r.shards = append(r.shards, r.cur)
	r.cur = rawArchShard{}
}

func (r *archRepacker) addFile(sl *diffpack.FileSlice) {
	rest := sl.RawPatch
	fileHeader := extractDiffHeader(rest)
	continuationPrefix := ""
	for rest != "" {
		prefix := continuationPrefix
		if len(r.shards) == r.maxShards-1 {
			r.appendChunk(sl.Path, prefix+rest)
			break
		}
		remEff := r.caps.ShardEff - r.cur.eff
		remRaw := r.caps.ShardRaw - r.cur.raw
		candidate := prefix + rest
		if diffpack.EffectivePromptBytes(candidate) <= remEff && len(candidate) <= remRaw {
			r.appendChunk(sl.Path, candidate)
			break
		}
		availEff := remEff - diffpack.EffectivePromptBytes(prefix)
		availRaw := remRaw - len(prefix)
		if availEff <= 0 || availRaw <= 0 {
			r.flush()
			continue
		}
		cut, _ := diffpack.CutDualCapLineAndUTF8Safe(rest, availEff, availRaw)
		if cut == "" {
			r.flush()
			continue
		}
		r.appendChunk(sl.Path, prefix+cut)
		rest = rest[len(cut):]
		if rest != "" {
			if strings.HasPrefix(rest, "@@ ") {
				continuationPrefix = fileHeader
			} else {
				continuationPrefix = fileHeader + lastHunkHeaderLine(cut)
			}
		}
		r.flush()
	}
}

func repackArchShardsToCap(candidates []diffpack.FileSlice, maxShards int, caps archInlineCaps) []rawArchShard {
	r := archRepacker{shards: make([]rawArchShard, 0, maxShards), maxShards: maxShards, caps: caps}
	for i := range candidates {
		r.addFile(&candidates[i])
	}
	r.flush()
	return r.shards
}

func lastHunkHeaderLine(chunk string) string {
	last := ""
	for line := range strings.SplitSeq(chunk, "\n") {
		if strings.HasPrefix(line, "@@ ") {
			last = line + "\n"
		}
	}
	return last
}

func extractDiffHeader(rawPatch string) string {
	var b strings.Builder
	for line := range strings.SplitSeq(rawPatch, "\n") {
		if strings.HasPrefix(line, "@@ ") {
			break
		}
		b.WriteString(line)
		b.WriteByte('\n')
		if strings.HasPrefix(line, "+++ ") {
			break
		}
	}
	return b.String()
}

func mergeLeadRound1Outputs(outputs []protocol.LeadRound1Output) protocol.LeadRound1Output {
	merged := protocol.LeadRound1Output{
		NewFindings:           make([]protocol.LeadNewFinding, 0),
		SuppressedByPrecedent: make([]protocol.SuppressedFinding, 0),
	}
	supSeen := make(map[string]bool)
	for i := range outputs {
		for j := range outputs[i].NewFindings {
			cand := outputs[i].NewFindings[j]
			cand.Lenses = dedupeSortStrings(cand.Lenses)
			cand.VerificationLevel, cand.RequiresVerification = protocol.NormalizeVerification(cand.VerificationLevel, cand.RequiresVerification)
			merged.NewFindings = append(merged.NewFindings, cand)
		}
		for _, sup := range outputs[i].SuppressedByPrecedent {
			key := sup.PrecedentID + "\x00" + sup.Lens + "\x00" + sup.Reason
			if !supSeen[key] {
				supSeen[key] = true
				merged.SuppressedByPrecedent = append(merged.SuppressedByPrecedent, sup)
			}
		}
	}
	return merged
}

func dedupeSortStrings(in []string) []string {
	if len(in) == 0 {
		return []string{}
	}
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		trimmed := strings.TrimSpace(s)
		if trimmed == "" || seen[trimmed] {
			continue
		}
		seen[trimmed] = true
		out = append(out, trimmed)
	}
	slices.Sort(out)
	return out
}
