package reviewer

import (
	"fmt"
	"path"
	"slices"
	"strings"
	"unicode"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/depgraph"
	"github.com/hryang/code-review/internal/diffpack"
	"github.com/hryang/code-review/internal/lens"
	"github.com/hryang/code-review/internal/protocol"
)

const (
	leadReportChunkTriggerBytes = 96 * 1024
	leadReportChunkMaxBytes     = 80 * 1024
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

func buildArchShardContextsForModel(prep *round1Prep, model string) []RepoContextSummary {
	if prep == nil {
		return nil
	}
	if prep.repoCtx.ArchPackedDiff == nil || prep.repoCtx.ArchPackedDiff.Complete {
		return []RepoContextSummary{prep.repoCtx}
	}
	cs := collectArchCandidates(&prep.repoCtx)
	if len(cs.candidates) == 0 {
		return []RepoContextSummary{prep.repoCtx}
	}

	caps := archInlineCapsForModel(model)
	rawShards := packArchShardsGreedy(cs.candidates, caps)
	maxShards := archMaxShards(cs.totalEff, cs.totalRaw, caps)
	if len(rawShards) > maxShards {
		rawShards = repackArchShardsToCap(cs.candidates, maxShards, caps)
	}

	out := make([]RepoContextSummary, 0, len(rawShards))
	for idx := range rawShards {
		rs := &rawShards[idx]
		patchStr := rs.patch.String()
		copied := prep.repoCtx
		copied.NetDiff = patchStr
		copied.DiffManifest = BuildDiffManifest(patchStr, rs.files)
		copied.ShardIndex = idx + 1
		copied.TotalShards = len(rawShards)
		copied.ShardFiles = slices.Clone(rs.files)

		var packed diffpack.PackedDiff
		if rs.eff <= caps.ShardEff && rs.raw <= caps.ShardRaw {
			packed = diffpack.PackedDiff{
				InlineBody:        patchStr,
				Complete:          true,
				ExcludedLockfiles: cs.excludedLocks,
				ExcludedTests:     cs.excludedTests,
				ExcludedDocs:      cs.excludedDocs,
			}
		} else {
			packed = diffpack.PackArchitectureDiff(patchStr, &diffpack.PackOptions{
				MaxBytes:      caps.ShardEff,
				MaxRawBytes:   caps.ShardRaw,
				ExplicitT0:    cs.explicitT0,
				PriorityDirs:  extractPriorityDirsFromImports(prep.repoCtx.Architecture.PackageImports),
				PriorityFiles: normalizePathSet(prep.repoCtx.Architecture.ContractFiles),
			})
			packed.ExcludedLockfiles = cs.excludedLocks
			packed.ExcludedTests = cs.excludedTests
			packed.ExcludedDocs = cs.excludedDocs
		}
		copied.ArchPackedDiff = &packed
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

func renderedReportLen(rep *LensReport) int {
	return len(fmt.Sprintf("<lens_report id=%q source=%q>\n%s\n</lens_report>\n",
		rep.LensID, rep.Source, strings.TrimSpace(rep.Report)))
}

func chunkLensReports(reports []LensReport) [][]LensReport {
	if len(reports) == 0 {
		return [][]LensReport{{}}
	}
	total := 0
	for i := range reports {
		total += renderedReportLen(&reports[i])
	}
	if total <= leadReportChunkTriggerBytes {
		return [][]LensReport{reports}
	}

	var chunks [][]LensReport
	var cur []LensReport
	curBytes := 0
	for i := range reports {
		rLen := renderedReportLen(&reports[i])
		if len(cur) > 0 && curBytes+rLen > leadReportChunkMaxBytes {
			chunks = append(chunks, cur)
			cur = nil
			curBytes = 0
		}
		cur = append(cur, reports[i])
		curBytes += rLen
	}
	if len(cur) > 0 {
		chunks = append(chunks, cur)
	}
	return chunks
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
			if idx := findMatchingFinding(merged.NewFindings, &cand); idx >= 0 {
				mergeFindingInto(&merged.NewFindings[idx], &cand)
				continue
			}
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

func findMatchingFinding(existing []protocol.LeadNewFinding, cand *protocol.LeadNewFinding) int {
	candFile := normalizeRepoPath(cand.File)
	candTitle := normalizeFindingTitle(cand.Title)
	for i := range existing {
		ex := &existing[i]
		if normalizeRepoPath(ex.File) != candFile {
			continue
		}
		if normalizeFindingTitle(ex.Title) != candTitle {
			continue
		}
		if lineRangesOverlap(ex.StartLine, ex.EndLine, cand.StartLine, cand.EndLine) {
			return i
		}
	}
	return -1
}

func lineRangesOverlap(s1, e1, s2, e2 int) bool {
	if s1 <= 0 && e1 <= 0 && s2 <= 0 && e2 <= 0 {
		return true
	}
	if s1 <= 0 {
		s1 = e1
	}
	if e1 < s1 {
		e1 = s1
	}
	if s2 <= 0 {
		s2 = e2
	}
	if e2 < s2 {
		e2 = s2
	}
	return s1 <= e2 && s2 <= e1
}

func normalizeFindingTitle(title string) string {
	var b strings.Builder
	b.Grow(len(title))
	prevSpace := false
	for _, r := range strings.ToLower(title) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
			prevSpace = false
			continue
		}
		if !prevSpace && b.Len() > 0 {
			b.WriteByte(' ')
			prevSpace = true
		}
	}
	return strings.TrimSpace(b.String())
}

func mergeFindingInto(dst, src *protocol.LeadNewFinding) {
	dst.Lenses = dedupeSortStrings(slices.Concat(dst.Lenses, src.Lenses))
	if src.Severity == protocol.SeverityBlocking {
		dst.Severity = protocol.SeverityBlocking
	}
	dstLvl, _ := protocol.NormalizeVerification(dst.VerificationLevel, dst.RequiresVerification)
	srcLvl, _ := protocol.NormalizeVerification(src.VerificationLevel, src.RequiresVerification)
	if verificationRank(srcLvl) > verificationRank(dstLvl) {
		dst.VerificationLevel = srcLvl
		dst.RequiresVerification = srcLvl != protocol.VerificationLevelNone
	}
	if src.StartLine > 0 && (dst.StartLine <= 0 || src.StartLine < dst.StartLine) {
		dst.StartLine = src.StartLine
	}
	if src.EndLine > dst.EndLine {
		dst.EndLine = src.EndLine
	}
	if len(strings.TrimSpace(src.Summary)) > len(strings.TrimSpace(dst.Summary)) {
		dst.Summary = src.Summary
	}
	if srcEv := strings.TrimSpace(src.Evidence); srcEv != "" && !strings.Contains(dst.Evidence, srcEv) {
		if strings.TrimSpace(dst.Evidence) == "" {
			dst.Evidence = srcEv
		} else {
			dst.Evidence += "\n" + srcEv
		}
	}
	if strings.TrimSpace(dst.RuleOrSpecRef) == "" && strings.TrimSpace(src.RuleOrSpecRef) != "" {
		dst.RuleOrSpecRef = src.RuleOrSpecRef
	}
}

func verificationRank(lvl protocol.VerificationLevel) int {
	switch lvl {
	case protocol.VerificationLevelNewRegressionTest:
		return 2
	case protocol.VerificationLevelExistingChecks:
		return 1
	default:
		return 0
	}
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
