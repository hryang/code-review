package reviewer

import (
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/hryang/code-review/internal/depgraph"
	"github.com/hryang/code-review/internal/diffpack"
)

var (
	archPathTokenRE    = regexp.MustCompile(`[A-Za-z0-9_.\-]+(?:/[A-Za-z0-9_.\-]+)+`)
	archGoExportRE     = regexp.MustCompile(`(?m)^\+?\s*(?:func\s+(?:\([^)]*\)\s*)?|type\s+|var\s+|const\s+)([A-Z][A-Za-z0-9_]*)`)
	archSiteTokenLimit = 48
)

type archPlannedEntry struct {
	path     string
	raw      string
	eff      int
	rawBytes int
	isT0     bool
}

type archPlannedShard struct {
	files    []string
	entries  []archPlannedEntry
	eff      int
	rawBytes int
	t0Eff    map[string]int
}

func (s *archPlannedShard) addEntry(relPath, raw string, isT0 bool) {
	norm := normalizeRepoPath(relPath)
	if norm == "" || raw == "" {
		return
	}
	if !strings.HasSuffix(raw, "\n") {
		raw += "\n"
	}
	eff := diffpack.EffectivePromptBytes(raw)
	s.entries = append(s.entries, archPlannedEntry{
		path:     norm,
		raw:      raw,
		eff:      eff,
		rawBytes: len(raw),
		isT0:     isT0,
	})
	if !slices.Contains(s.files, norm) {
		s.files = append(s.files, norm)
	}
	s.eff += eff
	s.rawBytes += len(raw)
	if isT0 {
		if s.t0Eff == nil {
			s.t0Eff = make(map[string]int)
		}
		s.t0Eff[norm] += eff
	}
}

func (s *archPlannedShard) fits(eff, rawBytes int, caps archInlineCaps) bool {
	return s.eff+eff <= caps.ShardEff && s.rawBytes+rawBytes <= caps.ShardRaw
}

func (s *archPlannedShard) patchString() string {
	var b strings.Builder
	for i := range s.entries {
		raw := s.entries[i].raw
		b.WriteString(raw)
		if raw != "" && !strings.HasSuffix(raw, "\n") {
			b.WriteByte('\n')
		}
	}
	return b.String()
}

func (s *archPlannedShard) removePath(relPath string) {
	norm := normalizeRepoPath(relPath)
	kept := make([]archPlannedEntry, 0, len(s.entries))
	for i := range s.entries {
		if s.entries[i].path == norm {
			continue
		}
		kept = append(kept, s.entries[i])
	}
	s.entries = kept
	s.files = s.files[:0]
	s.eff, s.rawBytes = 0, 0
	s.t0Eff = nil
	for i := range s.entries {
		e := &s.entries[i]
		if !slices.Contains(s.files, e.path) {
			s.files = append(s.files, e.path)
		}
		s.eff += e.eff
		s.rawBytes += e.rawBytes
		if e.isT0 {
			if s.t0Eff == nil {
				s.t0Eff = make(map[string]int)
			}
			s.t0Eff[e.path] += e.eff
		}
	}
}

type archColocationPlan struct {
	shards       []archPlannedShard
	hubSummaries []string
	hubDocs      map[string]bool
	hubSections  map[string][]archDocSection
}

type archComponent struct {
	files   []diffpack.FileSlice
	t0Count int
	t1Count int
	minIdx  int
}

type unionFind struct {
	parent map[string]string
}

func newUnionFind() *unionFind {
	return &unionFind{parent: make(map[string]string)}
}

func (u *unionFind) find(x string) string {
	root, ok := u.parent[x]
	if !ok {
		u.parent[x] = x
		return x
	}
	for root != u.parent[root] {
		root = u.parent[root]
	}
	for x != root {
		next := u.parent[x]
		u.parent[x] = root
		x = next
	}
	return root
}

func (u *unionFind) union(a, b string) {
	if a == "" || b == "" {
		return
	}
	ra, rb := u.find(a), u.find(b)
	if ra == rb {
		return
	}
	if ra < rb {
		u.parent[rb] = ra
		return
	}
	u.parent[ra] = rb
}

type archRefIndex struct {
	direct   map[string]map[string]bool
	expanded map[string]map[string]bool
	hubDocs  map[string]bool
}

func planArchLayout(
	prep *round1Prep,
	cs archCandidateSet,
	caps archInlineCaps,
	src fs.FS,
) archColocationPlan {
	ctx := &prep.repoCtx
	archRoot := prep.repoRoot
	if strings.TrimSpace(archRoot) == "" {
		archRoot = ctx.RepoRoot
	}
	t0ByPath := make(map[string]diffpack.FileSlice)
	t1ByPath := make(map[string]diffpack.FileSlice)
	var t0Slices, t1Slices []diffpack.FileSlice
	for i := range cs.candidates {
		sl := cs.candidates[i]
		norm := normalizeRepoPath(sl.Path)
		if sl.Tier == diffpack.TierT0DesignOrManifest {
			t0ByPath[norm] = sl
			t0Slices = append(t0Slices, sl)
			continue
		}
		t1ByPath[norm] = sl
		t1Slices = append(t1Slices, sl)
	}

	symbolsByPath := archSymbolsByPath(ctx, src, t1Slices)
	refs := indexArchT0References(archRoot, t0Slices, t1Slices, symbolsByPath, src)
	virtualT1 := packArchShardsGreedy(t1Slices, caps)
	assignT0ShardRefs(refs, virtualT1, caps)

	components := buildArchComponents(cs.candidates, t1ByPath, refs)
	shards := packArchComponents(components, caps)
	maxShards := archMaxShards(cs.totalEff, cs.totalRaw, caps)
	if len(shards) > maxShards && !componentsHaveCodeDocCoLocation(components) {
		ordered := orderedArchCandidates(components)
		repacked := repackArchShardsToCap(ordered, maxShards, caps)
		if len(repacked) > 0 {
			shards = repackedToPlanned(repacked, buildArchExplicitT0(ctx))
		}
	}

	plan := archColocationPlan{shards: shards, hubDocs: refs.hubDocs}
	plan.attachHubDocs(t0ByPath, refs, caps, src)
	plan.enforceT0Inflation(t0ByPath, cs.totalEff)
	return plan
}

func archSymbolsByPath(ctx *RepoContextSummary, src fs.FS, t1Slices []diffpack.FileSlice) map[string][]string {
	out := make(map[string][]string)
	add := func(rel, name string) {
		norm := normalizeRepoPath(rel)
		if norm == "" || name == "" {
			return
		}
		if !slices.Contains(out[norm], name) {
			out[norm] = append(out[norm], name)
		}
	}
	symbols := archWaveChangedSymbols(ctx, src)
	for i := range symbols {
		sym := &symbols[i]
		add(sym.Path, sym.Name)
	}
	for i := range t1Slices {
		sl := &t1Slices[i]
		for _, m := range archGoExportRE.FindAllStringSubmatch(sl.RawPatch, -1) {
			if len(m) >= 2 {
				add(sl.Path, m[1])
			}
		}
	}
	return out
}

func indexArchT0References(
	repoRoot string,
	t0Slices, t1Slices []diffpack.FileSlice,
	symbolsByPath map[string][]string,
	src fs.FS,
) archRefIndex {
	refs := archRefIndex{
		direct:   make(map[string]map[string]bool),
		expanded: make(map[string]map[string]bool),
		hubDocs:  make(map[string]bool),
	}
	dirToPaths, t1DirSet := archT1DirIndex(t1Slices)
	graph := archDepGraph(repoRoot, t1DirSet)
	for i := range t0Slices {
		sl := &t0Slices[i]
		norm := normalizeRepoPath(sl.Path)
		text := readArchDocContent(src, norm, sl.RawPatch) + "\n" + sl.RawPatch
		direct := archDirectRefs(text, t1Slices, symbolsByPath)
		refs.direct[norm] = direct
		refs.expanded[norm] = archExpandRefs(direct, graph, dirToPaths)
	}
	return refs
}

func archT1DirIndex(t1Slices []diffpack.FileSlice) (dirToPaths map[string][]string, dirSet map[string]bool) {
	dirToPaths = make(map[string][]string)
	dirSet = make(map[string]bool)
	for i := range t1Slices {
		norm := normalizeRepoPath(t1Slices[i].Path)
		dir := path.Dir(norm)
		dirToPaths[dir] = append(dirToPaths[dir], norm)
		if dir != "" && dir != "." {
			dirSet[dir] = true
		}
	}
	return dirToPaths, dirSet
}

func archDepGraph(repoRoot string, t1DirSet map[string]bool) *depgraph.Graph {
	if strings.TrimSpace(repoRoot) == "" || len(t1DirSet) == 0 {
		return &depgraph.Graph{}
	}
	graph := depgraph.BuildGraph(repoRoot, t1DirSet)
	return &graph
}

func archDirectRefs(text string, t1Slices []diffpack.FileSlice, symbolsByPath map[string][]string) map[string]bool {
	direct := make(map[string]bool)
	pathTokens := archPathTokens(text)
	for j := range t1Slices {
		t1Path := normalizeRepoPath(t1Slices[j].Path)
		t1Dir := path.Dir(t1Path)
		if t0TextMatchesT1(text, pathTokens, t1Path, t1Dir, symbolsByPath[t1Path]) {
			direct[t1Path] = true
		}
	}
	return direct
}

func archExpandRefs(direct map[string]bool, graph *depgraph.Graph, dirToPaths map[string][]string) map[string]bool {
	expanded := make(map[string]bool, len(direct))
	for p := range direct {
		expanded[p] = true
	}
	if len(graph.Dirs) == 0 {
		return expanded
	}
	dirs := make(map[string]bool)
	for p := range direct {
		dirs[path.Dir(p)] = true
	}
	for dir := range dirs {
		for _, dep := range graph.Deps[dir] {
			for _, p := range dirToPaths[dep] {
				expanded[p] = true
			}
		}
		for _, dep := range graph.RevDeps[dir] {
			for _, p := range dirToPaths[dep] {
				expanded[p] = true
			}
		}
	}
	return expanded
}

func t0TextMatchesT1(text string, pathTokens map[string]bool, t1Path, t1Dir string, symbols []string) bool {
	if t1Path == "" {
		return false
	}
	if pathTokens[t1Path] || strings.Contains(text, t1Path) {
		return true
	}
	if t1Dir != "" && t1Dir != "." {
		if pathTokens[t1Dir] || strings.Contains(text, t1Dir) {
			return true
		}
	}
	for _, sym := range symbols {
		if len(sym) >= 3 && containsIdentifierToken(text, sym) {
			return true
		}
	}
	return false
}

func archPathTokens(text string) map[string]bool {
	out := make(map[string]bool)
	for _, tok := range archPathTokenRE.FindAllString(text, -1) {
		norm := strings.Trim(tok, ".,;:()[]{}`'\"")
		norm = normalizeRepoPath(norm)
		if norm != "" {
			out[norm] = true
		}
		if dir := path.Dir(norm); dir != "" && dir != "." {
			out[dir] = true
		}
	}
	return out
}

func containsIdentifierToken(text, ident string) bool {
	for idx := 0; idx < len(text); {
		pos := strings.Index(text[idx:], ident)
		if pos < 0 {
			return false
		}
		pos += idx
		beforeOK := pos == 0 || !isIdentByte(text[pos-1])
		after := pos + len(ident)
		afterOK := after >= len(text) || !isIdentByte(text[after])
		if beforeOK && afterOK {
			return true
		}
		idx = pos + len(ident)
	}
	return false
}

func isIdentByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') ||
		(b >= '0' && b <= '9') || b == '_'
}

func assignT0ShardRefs(refs archRefIndex, virtualT1 []rawArchShard, caps archInlineCaps) {
	if len(virtualT1) == 0 {
		return
	}
	_ = caps
	shardOf := make(map[string]int)
	for i := range virtualT1 {
		for _, f := range virtualT1[i].files {
			shardOf[normalizeRepoPath(f)] = i
		}
	}
	for doc, direct := range refs.direct {
		shards := make(map[int]bool)
		for p := range direct {
			if idx, ok := shardOf[p]; ok {
				shards[idx] = true
			}
		}
		if len(shards) >= archHubMinCodeShards {
			refs.hubDocs[doc] = true
		}
	}
}

func buildArchComponents(
	candidates []diffpack.FileSlice,
	t1ByPath map[string]diffpack.FileSlice,
	refs archRefIndex,
) []archComponent {
	idxByPath := make(map[string]int, len(candidates))
	for i := range candidates {
		if norm := normalizeRepoPath(candidates[i].Path); norm != "" {
			idxByPath[norm] = i
		}
	}
	uf := buildArchComponentUnion(candidates, t1ByPath, refs)
	comps := collectArchComponents(candidates, idxByPath, refs, uf)
	slices.SortStableFunc(comps, compareArchComponents)
	return comps
}

func buildArchComponentUnion(
	candidates []diffpack.FileSlice,
	t1ByPath map[string]diffpack.FileSlice,
	refs archRefIndex,
) *unionFind {
	uf := newUnionFind()
	for i := range candidates {
		sl := &candidates[i]
		if sl.Tier != diffpack.TierT0DesignOrManifest {
			continue
		}
		norm := normalizeRepoPath(sl.Path)
		if refs.hubDocs[norm] {
			continue
		}
		for ref := range refs.expanded[norm] {
			if _, ok := t1ByPath[ref]; ok {
				uf.union(norm, ref)
			}
		}
	}
	return uf
}

func collectArchComponents(
	candidates []diffpack.FileSlice,
	idxByPath map[string]int,
	refs archRefIndex,
	uf *unionFind,
) []archComponent {
	byRoot := make(map[string][]diffpack.FileSlice)
	order := make([]string, 0)
	for i := range candidates {
		sl := &candidates[i]
		norm := normalizeRepoPath(sl.Path)
		if norm == "" {
			continue
		}
		if sl.Tier == diffpack.TierT0DesignOrManifest && refs.hubDocs[norm] {
			continue
		}
		root := uf.find(norm)
		if _, ok := byRoot[root]; !ok {
			order = append(order, root)
		}
		byRoot[root] = append(byRoot[root], *sl)
	}
	comps := make([]archComponent, 0, len(byRoot))
	for _, root := range order {
		comps = append(comps, finalizeArchComponent(byRoot[root], idxByPath, len(candidates)))
	}
	return comps
}

func finalizeArchComponent(files []diffpack.FileSlice, idxByPath map[string]int, fallbackIdx int) archComponent {
	comp := archComponent{minIdx: fallbackIdx}
	for i := range files {
		norm := normalizeRepoPath(files[i].Path)
		if idx, ok := idxByPath[norm]; ok && idx < comp.minIdx {
			comp.minIdx = idx
		}
		if files[i].Tier == diffpack.TierT0DesignOrManifest {
			comp.t0Count++
		} else {
			comp.t1Count++
		}
	}
	slices.SortStableFunc(files, func(a, b diffpack.FileSlice) int {
		return compareComponentFiles(&a, &b, idxByPath)
	})
	comp.files = files
	return comp
}

func compareComponentFiles(a, b *diffpack.FileSlice, idxByPath map[string]int) int {
	aT0 := a.Tier == diffpack.TierT0DesignOrManifest
	bT0 := b.Tier == diffpack.TierT0DesignOrManifest
	if aT0 != bT0 {
		if aT0 {
			return -1
		}
		return 1
	}
	if aT0 {
		return strings.Compare(a.Path, b.Path)
	}
	ai, aok := idxByPath[normalizeRepoPath(a.Path)]
	bi, bok := idxByPath[normalizeRepoPath(b.Path)]
	if aok && bok && ai != bi {
		return ai - bi
	}
	return strings.Compare(a.Path, b.Path)
}

func compareArchComponents(a, b archComponent) int {
	rank := func(c archComponent) int {
		switch {
		case c.t0Count > 0 && c.t1Count > 0:
			return 0
		case c.t1Count > 0:
			return 1
		default:
			return 2
		}
	}
	ra, rb := rank(a), rank(b)
	if ra != rb {
		return ra - rb
	}
	if ra == 1 {
		if a.minIdx != b.minIdx {
			return a.minIdx - b.minIdx
		}
	}
	firstA, firstB := "", ""
	if len(a.files) > 0 {
		firstA = a.files[0].Path
	}
	if len(b.files) > 0 {
		firstB = b.files[0].Path
	}
	return strings.Compare(firstA, firstB)
}

func componentsHaveCodeDocCoLocation(comps []archComponent) bool {
	for i := range comps {
		if comps[i].t0Count > 0 && comps[i].t1Count > 0 {
			return true
		}
	}
	return false
}

func orderedArchCandidates(comps []archComponent) []diffpack.FileSlice {
	out := make([]diffpack.FileSlice, 0)
	for i := range comps {
		out = append(out, comps[i].files...)
	}
	return out
}

func packArchComponents(comps []archComponent, caps archInlineCaps) []archPlannedShard {
	packer := archShardPacker{caps: caps}
	for i := range comps {
		packer.addComponent(&comps[i])
	}
	return packer.shards
}

type archShardPacker struct {
	shards []archPlannedShard
	caps   archInlineCaps
}

func (p *archShardPacker) addComponent(comp *archComponent) {
	compEff, compRaw := componentDualBytes(comp)
	if compEff <= p.caps.ShardEff && compRaw <= p.caps.ShardRaw {
		p.addWholeComponent(comp, compEff, compRaw)
		return
	}
	subShards := splitOversizedArchComponent(comp, p.caps)
	for i := range subShards {
		p.addSubShard(&subShards[i])
	}
}

func componentDualBytes(comp *archComponent) (eff, rawBytes int) {
	eff, rawBytes = 0, 0
	for j := range comp.files {
		eff += diffpack.EffectivePromptBytes(comp.files[j].RawPatch)
		rawBytes += len(comp.files[j].RawPatch)
	}
	return eff, rawBytes
}

func (p *archShardPacker) addWholeComponent(comp *archComponent, compEff, compRaw int) {
	if idx := firstFittingShard(p.shards, compEff, compRaw, p.caps); idx >= 0 {
		for j := range comp.files {
			sl := &comp.files[j]
			p.shards[idx].addEntry(sl.Path, sl.RawPatch, sl.Tier == diffpack.TierT0DesignOrManifest)
		}
		return
	}
	var s archPlannedShard
	for j := range comp.files {
		sl := &comp.files[j]
		s.addEntry(sl.Path, sl.RawPatch, sl.Tier == diffpack.TierT0DesignOrManifest)
	}
	p.shards = append(p.shards, s)
}

func (p *archShardPacker) addSubShard(sub *archPlannedShard) {
	if idx := firstFittingShard(p.shards, sub.eff, sub.rawBytes, p.caps); idx >= 0 {
		for j := range sub.entries {
			e := &sub.entries[j]
			p.shards[idx].addEntry(e.path, e.raw, e.isT0)
		}
		return
	}
	p.shards = append(p.shards, *sub)
}

func firstFittingShard(shards []archPlannedShard, eff, rawBytes int, caps archInlineCaps) int {
	for i := range shards {
		if shards[i].fits(eff, rawBytes, caps) {
			return i
		}
	}
	return -1
}

func splitOversizedArchComponent(comp *archComponent, caps archInlineCaps) []archPlannedShard {
	var out []archPlannedShard
	var cur archPlannedShard
	flush := func() {
		if len(cur.entries) == 0 {
			return
		}
		out = append(out, cur)
		cur = archPlannedShard{}
	}
	for i := range comp.files {
		sl := &comp.files[i]
		isT0 := sl.Tier == diffpack.TierT0DesignOrManifest
		eff := diffpack.EffectivePromptBytes(sl.RawPatch)
		rawBytes := len(sl.RawPatch)
		if eff <= caps.ShardEff && rawBytes <= caps.ShardRaw {
			if len(cur.entries) > 0 && !cur.fits(eff, rawBytes, caps) {
				flush()
			}
			cur.addEntry(sl.Path, sl.RawPatch, isT0)
			continue
		}
		chunks := splitDiffChunks(sl.RawPatch, caps)
		for _, chunk := range chunks {
			cEff := diffpack.EffectivePromptBytes(chunk)
			cRaw := len(chunk)
			if len(cur.entries) > 0 && !cur.fits(cEff, cRaw, caps) {
				flush()
			}
			cur.addEntry(sl.Path, chunk, isT0)
		}
	}
	flush()
	return out
}

func splitDiffChunks(rawPatch string, caps archInlineCaps) []string {
	header := extractDiffHeader(rawPatch)
	rest := rawPatch
	continuation := ""
	activeHunk := ""
	var chunks []string
	for rest != "" {
		prefix := continuation
		prefixEff := diffpack.EffectivePromptBytes(prefix)
		prefixRaw := len(prefix)
		if fitsDualPromptCaps(prefix+rest, caps.ShardEff, caps.ShardRaw) {
			chunks = append(chunks, prefix+rest)
			break
		}
		availEff := caps.ShardEff - prefixEff
		availRaw := caps.ShardRaw - prefixRaw
		if availEff <= 0 || availRaw <= 0 {
			prefix = ""
			availEff = caps.ShardEff
			availRaw = caps.ShardRaw
		}
		cut, _ := diffpack.CutDualCapLineAndUTF8Safe(rest, availEff, availRaw)
		if cut == "" {
			break
		}
		chunk := prefix + cut
		if !fitsDualPromptCaps(chunk, caps.ShardEff, caps.ShardRaw) {
			cut, _ = diffpack.CutDualCapLineAndUTF8Safe(rest, caps.ShardEff, caps.ShardRaw)
			if cut == "" {
				break
			}
			chunk = cut
		}
		chunks = append(chunks, chunk)
		if hunk := lastHunkHeaderLine(chunk); hunk != "" {
			activeHunk = hunk
		}
		rest = rest[len(cut):]
		if rest != "" {
			if strings.HasPrefix(rest, "@@ ") {
				continuation = header
			} else {
				continuation = header + activeHunk
			}
		}
	}
	return chunks
}

func repackedToPlanned(rawShards []rawArchShard, explicitT0 map[string]bool) []archPlannedShard {
	out := make([]archPlannedShard, 0, len(rawShards))
	for i := range rawShards {
		rs := &rawShards[i]
		var planned archPlannedShard
		patchStr := rs.patch.String()
		for _, sl := range diffpack.SplitUnifiedDiff(patchStr, explicitT0) {
			isT0 := sl.Tier == diffpack.TierT0DesignOrManifest
			planned.addEntry(sl.Path, sl.RawPatch, isT0)
		}
		if len(planned.entries) == 0 {
			for _, f := range rs.files {
				planned.files = append(planned.files, normalizeRepoPath(f))
			}
		}
		out = append(out, planned)
	}
	return out
}

func (p *archColocationPlan) attachHubDocs(
	t0ByPath map[string]diffpack.FileSlice,
	refs archRefIndex,
	caps archInlineCaps,
	src fs.FS,
) {
	if len(p.hubDocs) == 0 {
		return
	}
	hubPaths := make([]string, 0, len(p.hubDocs))
	for doc := range p.hubDocs {
		hubPaths = append(hubPaths, doc)
	}
	slices.Sort(hubPaths)
	for _, doc := range hubPaths {
		sl, ok := t0ByPath[doc]
		if !ok {
			continue
		}
		direct := refs.direct[doc]
		targetShards := hubTargetShards(p.shards, direct)
		content, fromSource := readArchDocContentWithSource(src, doc, sl.RawPatch)
		sections := parseMarkdownSections(content)
		if fromSource {
			if p.hubSections == nil {
				p.hubSections = make(map[string][]archDocSection)
			}
			p.hubSections[doc] = sections
		}
		assigned := assignHubSections(sections, p.shards, targetShards, sl.Path)
		sliceCount := 0
		for shardIdx, ranges := range assigned {
			if len(ranges) == 0 || shardIdx < 0 || shardIdx >= len(p.shards) {
				continue
			}
			merged := mergeLineIntervals(ranges)
			sliced := sliceDiffToLineRanges(sl.RawPatch, merged)
			if sliced == "" {
				continue
			}
			eff := diffpack.EffectivePromptBytes(sliced)
			if !p.shards[shardIdx].fits(eff, len(sliced), caps) {
				continue
			}
			p.shards[shardIdx].addEntry(doc, sliced, true)
			sliceCount++
		}
		p.hubSummaries = append(p.hubSummaries, archHubSummaryLine(doc, sl.StartLine, sl.EndLine, sections, len(targetShards), sliceCount))
	}
}

func hubTargetShards(shards []archPlannedShard, direct map[string]bool) []int {
	var out []int
	for i := range shards {
		for j := range shards[i].entries {
			e := &shards[i].entries[j]
			if e.isT0 {
				continue
			}
			if direct[e.path] {
				out = append(out, i)
				break
			}
		}
	}
	return out
}

func assignHubSections(
	sections []archDocSection,
	shards []archPlannedShard,
	targetShards []int,
	docPath string,
) map[int][]lineInterval {
	assigned := make(map[int][]lineInterval)
	if len(sections) == 0 || len(targetShards) == 0 {
		return assigned
	}
	leafCount := 0
	for i := range sections {
		if !archSectionHasChild(sections, i) {
			leafCount++
		}
	}
	if leafCount <= 1 {
		// A hub document without multiple heading-scoped sections cannot be
		// sliced by chapter; degrade to the global skeleton summary instead of
		// copying the entire document into one shard.
		return assigned
	}
	tokensByShard := make(map[int][]string, len(targetShards))
	for _, idx := range targetShards {
		if idx < 0 || idx >= len(shards) {
			continue
		}
		tokensByShard[idx] = archShardTokens(shards[idx], docPath)
	}
	for i := range sections {
		sec := &sections[i]
		if archSectionHasChild(sections, i) {
			continue
		}
		bodyLower := strings.ToLower(sec.Body)
		bestShard := -1
		bestScore := 0
		for _, idx := range targetShards {
			tokens := tokensByShard[idx]
			score := archSectionMatchScore(bodyLower, tokens)
			if score > bestScore || (score == bestScore && score > 0 && (bestShard < 0 || idx < bestShard)) {
				bestScore = score
				bestShard = idx
			}
		}
		if bestShard >= 0 && bestScore > 0 {
			assigned[bestShard] = append(assigned[bestShard], lineInterval{start: sec.StartLine, end: sec.EndLine})
		}
	}
	return assigned
}

func archSectionHasChild(sections []archDocSection, idx int) bool {
	if idx < 0 || idx >= len(sections) {
		return false
	}
	sec := &sections[idx]
	return idx+1 < len(sections) && sections[idx+1].StartLine <= sec.EndLine
}

func archShardTokens(shard archPlannedShard, skipPath string) []string {
	seen := make(map[string]bool)
	var tokens []string
	add := func(tok string) {
		tok = strings.ToLower(strings.TrimSpace(tok))
		if len(tok) < 3 || seen[tok] || strings.EqualFold(tok, skipPath) {
			return
		}
		seen[tok] = true
		if len(tokens) < archSiteTokenLimit {
			tokens = append(tokens, tok)
		}
	}
	for i := range shard.entries {
		e := &shard.entries[i]
		if e.isT0 {
			continue
		}
		add(e.path)
		dir := path.Dir(e.path)
		if dir != "." {
			add(dir)
			add(path.Base(dir))
		}
	}
	return tokens
}

func archSectionMatchScore(bodyLower string, tokens []string) int {
	score := 0
	for _, tok := range tokens {
		if strings.Contains(bodyLower, tok) {
			score++
		}
	}
	return score
}

func mergeLineIntervals(ranges []lineInterval) []lineInterval {
	if len(ranges) == 0 {
		return nil
	}
	sorted := slices.Clone(ranges)
	slices.SortFunc(sorted, func(a, b lineInterval) int {
		if a.start != b.start {
			return a.start - b.start
		}
		return a.end - b.end
	})
	out := []lineInterval{sorted[0]}
	for _, next := range sorted[1:] {
		last := &out[len(out)-1]
		if next.start <= last.end+1 {
			last.end = max(last.end, next.end)
			continue
		}
		out = append(out, next)
	}
	return out
}

func archHubSummaryLine(doc string, patchStart, patchEnd int, sections []archDocSection, targetCount, sliceCount int) string {
	var refs []string
	for i := range sections {
		if len(refs) >= 6 {
			break
		}
		sec := &sections[i]
		if sec.StartLine > 0 && sec.EndLine >= sec.StartLine {
			refs = append(refs, fmt.Sprintf("%s (L%d-L%d)", sec.Heading, sec.StartLine, sec.EndLine))
			continue
		}
		if sec.Heading != "" {
			refs = append(refs, sec.Heading)
		}
	}
	lineRef := ""
	if len(sections) > 0 && sections[0].StartLine > 0 && sections[0].EndLine >= sections[0].StartLine {
		lineRef = fmt.Sprintf("%s:%d-%d", doc, sections[0].StartLine, sections[0].EndLine)
	} else if patchStart > 0 && patchEnd >= patchStart {
		lineRef = fmt.Sprintf("%s:%d-%d", doc, patchStart, patchEnd)
	}
	suffix := "; Read on demand"
	if lineRef != "" {
		suffix = "; Read " + lineRef + " on demand"
	}
	return fmt.Sprintf("- [hub] %s referenced by %d code shard(s); %d section slice(s); outline: %s%s",
		doc, targetCount, sliceCount, strings.Join(refs, "; "), suffix)
}

func (p *archColocationPlan) enforceT0Inflation(t0ByPath map[string]diffpack.FileSlice, dedupT0T1Eff int) {
	limit := dedupT0T1Eff * 25 / 100
	origEff := make(map[string]int, len(t0ByPath))
	for doc, sl := range t0ByPath {
		origEff[doc] = diffpack.EffectivePromptBytes(sl.RawPatch)
	}
	for {
		excesses, totalExcess := p.archT0CopyExcesses(origEff)
		if totalExcess <= limit || len(excesses) == 0 {
			return
		}
		slices.SortFunc(excesses, compareArchExcessDocs)
		dropped := excesses[0].path
		for i := range p.shards {
			p.shards[i].removePath(dropped)
		}
		p.recordDowngradedHubSummary(dropped, t0ByPath)
	}
}

type archExcessDoc struct {
	path   string
	excess int
}

func compareArchExcessDocs(a, b archExcessDoc) int {
	if a.excess != b.excess {
		return b.excess - a.excess
	}
	return strings.Compare(a.path, b.path)
}

func (p *archColocationPlan) archT0CopyExcesses(origEff map[string]int) (excesses []archExcessDoc, totalExcess int) {
	included := make(map[string]int)
	for i := range p.shards {
		for doc, eff := range p.shards[i].t0Eff {
			included[doc] += eff
		}
	}
	excesses = make([]archExcessDoc, 0)
	totalExcess = 0
	for doc, inc := range included {
		orig, ok := origEff[doc]
		if ok && inc > orig {
			excesses = append(excesses, archExcessDoc{path: doc, excess: inc - orig})
			totalExcess += inc - orig
		}
	}
	return excesses, totalExcess
}

func (p *archColocationPlan) recordDowngradedHubSummary(doc string, t0ByPath map[string]diffpack.FileSlice) {
	p.hubDocs[doc] = true
	sl, ok := t0ByPath[doc]
	if !ok {
		return
	}
	sections := p.hubSections[doc]
	summary := archHubSummaryLine(doc, sl.StartLine, sl.EndLine, sections, 0, 0)
	if !slices.Contains(p.hubSummaries, summary) {
		p.hubSummaries = append(p.hubSummaries, summary)
	}
}
