package reviewer

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/hryang/code-review/internal/ctxpack"
	"github.com/hryang/code-review/internal/diffpack"
	"github.com/hryang/code-review/internal/lens"
	"github.com/hryang/code-review/internal/memory"
)

const (
	archSingleCallMaxDiffBytes = 150 * 1024
	archHubMinCodeShards       = 3
)

var (
	archT0KeyLineRE   = regexp.MustCompile(`^\s*(?:[-*+]\s+)?` + "`?" + `([A-Za-z_][A-Za-z0-9_.\-/]*)` + "`?" + `\s*(?::|=|->)\s*\S`)
	archT0JSONKeyRE   = regexp.MustCompile(`^\s*"([A-Za-z0-9_.\-]+)"\s*:`)
	archHeadingLineRE = regexp.MustCompile(`^(#{1,6})\s+(.*)$`)
)

// archContextSourceFS returns the read-only snapshot filesystem available for
// context compilation, preferring the supplied snapshot over a repo-root view.
func archContextSourceFS(ctx *RepoContextSummary) fs.FS {
	if ctx == nil {
		return nil
	}
	if ctx.SnapshotFS != nil {
		return ctx.SnapshotFS
	}
	if strings.TrimSpace(ctx.RepoRoot) != "" && dirExists(ctx.RepoRoot) {
		return os.DirFS(ctx.RepoRoot)
	}
	return nil
}

// archWaveManifest returns the full-wave diff manifest shared by every
// architecture shard. It never falls back to shard-local files when a wave
// manifest is available.
func archWaveManifest(ctx *RepoContextSummary) DiffManifest {
	if ctx == nil {
		return DiffManifest{}
	}
	if len(ctx.WaveManifest.Files) > 0 {
		return ctx.WaveManifest
	}
	if len(ctx.DiffManifest.Files) > 0 {
		return ctx.DiffManifest
	}
	return BuildDiffManifest(ctx.NetDiff, ctx.ShardFiles)
}

func archWaveChangedSymbols(ctx *RepoContextSummary, src fs.FS) []ctxpack.ChangedSymbol {
	if ctx == nil {
		return nil
	}
	if len(ctx.WaveChangedSymbols) > 0 {
		return ctx.WaveChangedSymbols
	}
	if src != nil && strings.TrimSpace(ctx.NetDiff) != "" {
		return ctxpack.ChangedSymbolIndex(src, ctx.NetDiff)
	}
	return nil
}

func archGlobalSkeletonForPrompt(ctx *RepoContextSummary, caps archInlineCaps) string {
	if ctx != nil && ctx.ArchGlobalSkeleton != "" {
		if ctx.ArchSkeletonCapsEff == caps.SkeletonEff {
			return ctx.ArchGlobalSkeleton
		}
		if ctx.ArchSkeletonCapsEff == 0 && fitsDualPromptCaps(ctx.ArchGlobalSkeleton, caps.SkeletonEff, caps.SkeletonRaw) {
			return ctx.ArchGlobalSkeleton
		}
	}
	if ctx == nil {
		return buildArchGlobalSkeleton(nil, caps, nil, nil)
	}
	return buildArchGlobalSkeleton(ctx, caps, ctx.ArchHubSummaries, archContextSourceFS(ctx))
}

func archAuthorityForContext(ctx *RepoContextSummary, caps archInlineCaps) (block string, omitted []string) {
	if ctx == nil {
		return "", nil
	}
	if ctx.ArchAuthorityBlock != "" && archPrecomputedAuthorityUsable(ctx, caps) {
		return ctx.ArchAuthorityBlock, ctx.ArchOmittedAuthorityDocs
	}
	if src := archContextSourceFS(ctx); src != nil {
		return buildAuthorityDocsBlockFromFS(
			src,
			&ctx.CanonicalDocs,
			ctx.Architecture.UnchangedCanonicalDocs,
			ctx.Architecture.UnchangedADRs,
			caps.AuthorityEff,
		)
	}
	if strings.TrimSpace(ctx.RepoRoot) != "" {
		return BuildAuthorityDocsBlock(
			ctx.RepoRoot,
			&ctx.CanonicalDocs,
			ctx.Architecture.UnchangedCanonicalDocs,
			ctx.Architecture.UnchangedADRs,
			caps.AuthorityEff,
		)
	}
	return ctx.ArchAuthorityBlock, ctx.ArchOmittedAuthorityDocs
}

func buildAuthorityDocsBlockFromFS(
	src fs.FS,
	docs *memory.CanonicalDocs,
	unchangedCanonical, unchangedADRs []string,
	maxBytes int,
) (block string, omitted []string) {
	if src == nil || docs == nil {
		return "", nil
	}
	if maxBytes <= 0 {
		maxBytes = diffpack.MaxArchAuthorityDocsBytes
	}
	maxRawBytes := maxBytes + maxBytes/2
	allowed := normalizePathSet(unchangedCanonical)
	for _, adr := range unchangedADRs {
		if norm := normalizeRepoPath(adr); norm != "" {
			allowed[norm] = true
		}
	}
	if len(allowed) == 0 {
		return "", nil
	}
	ordered := collectAuthorityDocOrder(docs, unchangedADRs, allowed)
	if len(ordered) == 0 {
		return "", nil
	}
	res := packDocuments(ordered, maxBytes, maxRawBytes, func(rel string) (string, error) {
		f, err := src.Open(path.Clean(rel))
		if err != nil {
			return "", err
		}
		defer func() { _ = f.Close() }()
		data, err := io.ReadAll(io.LimitReader(f, int64(maxRawBytes)+1))
		if err != nil {
			return "", err
		}
		return string(data), nil
	}, docPackOptions{
		openTag:       authorityDocsOpenTag,
		closeTag:      authorityDocsCloseTag,
		docTag:        authorityDocTag,
		truncateFirst: false,
	})
	return res.block, res.omitted
}

func archPrecomputedAuthorityUsable(ctx *RepoContextSummary, caps archInlineCaps) bool {
	if ctx == nil || ctx.ArchAuthorityBlock == "" {
		return false
	}
	if ctx.ArchAuthorityCapsEff == caps.AuthorityEff {
		return true
	}
	return ctx.ArchAuthorityCapsEff == 0 && fitsDualPromptCaps(ctx.ArchAuthorityBlock, caps.AuthorityEff, caps.AuthorityRaw)
}

func archAuthorityComplete(ctx *RepoContextSummary, caps archInlineCaps) bool {
	if ctx == nil {
		return false
	}
	if len(ctx.ArchOmittedAuthorityDocs) > 0 {
		return false
	}
	if ctx.ArchAuthorityBlock != "" && archPrecomputedAuthorityUsable(ctx, caps) {
		return true
	}
	if archContextSourceFS(ctx) == nil {
		return false
	}
	_, omitted := archAuthorityForContext(ctx, caps)
	return len(omitted) == 0
}

func archPayloadComplete(ctx *RepoContextSummary, model string) bool {
	if ctx == nil {
		return false
	}
	packed := ctx.ArchPackedDiff
	if packed == nil {
		computed := BuildArchitectureDiffPackForModel(ctx, model)
		packed = &computed
	}
	return packed.Complete && len(packed.Omitted) == 0
}

// archPromptComplete reports whether this architecture invocation has a fully
// inlined payload, complete authority docs, and no remote shard to consult,
// qualifying for a zero-tool direct review with MaxTurns=2.
func archPromptComplete(ctx *RepoContextSummary, model string) bool {
	if ctx == nil || ctx.ArchShardPath || ctx.TotalShards > 1 || !archPayloadComplete(ctx, model) {
		return false
	}
	if slices.Contains(ctx.AbsorbedLenses, lensIDSpec) && !ctx.SpecDocsComplete {
		return false
	}
	if ctx.NetDiff != "" && len(ctx.NetDiff) > archSingleCallMaxDiffBytes {
		return false
	}
	return archAuthorityComplete(ctx, archInlineCapsForModel(model))
}

func archPromptCompleteForLens(l *lens.ResolvedLens, ctx *RepoContextSummary, model string) bool {
	if l != nil && slices.Contains(l.AbsorbedLenses, lensIDSpec) && (ctx == nil || !ctx.SpecDocsComplete) {
		return false
	}
	return archPromptComplete(ctx, model)
}

func buildArchGlobalSkeleton(
	ctx *RepoContextSummary,
	caps archInlineCaps,
	hubSummaries []string,
	src fs.FS,
) string {
	var sections []string
	manifest := archWaveManifest(ctx)
	manifestSection := strings.TrimSpace(renderDiffManifestBlock(&manifest))
	if manifestSection != "" {
		sections = append(sections, manifestSection+"\n")
	}
	if ctx != nil && len(ctx.Architecture.PackageImports) > 0 {
		var b strings.Builder
		b.WriteString("package_imports:\n")
		for _, line := range ctx.Architecture.PackageImports {
			_, _ = fmt.Fprintf(&b, "  - %s\n", line)
		}
		sections = append(sections, b.String())
	}
	t0Lines := buildChangedT0Outline(archFullNetDiff(ctx), buildArchExplicitT0(ctx), src)
	t0Lines = append(append([]string{}, hubSummaries...), t0Lines...)
	if len(t0Lines) > 0 {
		var b strings.Builder
		b.WriteString("modified_t0_outline:\n")
		for _, line := range t0Lines {
			b.WriteString(line)
			if !strings.HasSuffix(line, "\n") {
				b.WriteByte('\n')
			}
		}
		sections = append(sections, b.String())
	}
	if ctx != nil {
		symbols := archWaveChangedSymbols(ctx, src)
		if len(symbols) > 0 {
			body, _ := ctxpack.RenderChangedSymbolIndex(symbols, 0)
			if strings.TrimSpace(body) != "" {
				sections = append(sections, "changed_exported_symbols:\n"+body)
			}
		}
	}
	return wrapArchSkeleton(sections, caps)
}

func archFullNetDiff(ctx *RepoContextSummary) string {
	if ctx == nil {
		return ""
	}
	if strings.TrimSpace(ctx.NetDiff) != "" {
		return ctx.NetDiff
	}
	return ""
}

func wrapArchSkeleton(sections []string, caps archInlineCaps) string {
	const openTag = "<cr_arch_global_skeleton>\n"
	const closeTag = "</cr_arch_global_skeleton>\n"
	fullBody := strings.Join(sections, "\n")
	full := openTag + fullBody + closeTag
	if fitsDualPromptCaps(full, caps.SkeletonEff, caps.SkeletonRaw) {
		return full
	}

	budget := dualPromptBudget{maxEff: caps.SkeletonEff, maxRaw: caps.SkeletonRaw}
	budget.add(openTag)
	budget.add(closeTag)
	var b strings.Builder
	b.WriteString(openTag)
	usedSections := 0
	for i := range sections {
		sec := sectionAt(sections, i)
		if sec == "" {
			continue
		}
		var fitted string
		if usedSections == 0 && strings.HasPrefix(sec, "<cr_diff_manifest>") {
			fitted = fitSkeletonManifest(sec, caps, &budget)
		} else {
			fitted = fitSkeletonSection(sec, i, len(sections), caps, &budget)
		}
		if fitted == "" {
			continue
		}
		b.WriteString(fitted)
		budget.add(fitted)
		usedSections++
	}
	b.WriteString(closeTag)
	return b.String()
}

func fitSkeletonManifest(sec string, caps archInlineCaps, budget *dualPromptBudget) string {
	// Keep the full-wave manifest intact whenever a small reserve for the
	// remaining skeleton sections can still fit; only truncate it when the
	// manifest alone approaches the skeleton caps.
	maxEff, maxRaw := budget.remaining()
	reserveEff := max(caps.SkeletonEff/10, 512)
	reserveRaw := max(caps.SkeletonRaw/10, 512)
	manifestCapEff := max(0, caps.SkeletonEff-reserveEff)
	manifestCapRaw := max(0, caps.SkeletonRaw-reserveRaw)
	if maxEff > manifestCapEff {
		maxEff = manifestCapEff
	}
	if maxRaw > manifestCapRaw {
		maxRaw = manifestCapRaw
	}
	return trimManifestSection(sec, maxEff, maxRaw)
}

func fitSkeletonSection(sec string, idx, total int, caps archInlineCaps, budget *dualPromptBudget) string {
	maxEff, maxRaw := budget.remaining()
	if idx < total-1 {
		shareEff, shareRaw := caps.SkeletonEff/4, caps.SkeletonRaw/4
		if maxEff > shareEff {
			maxEff = shareEff
		}
		if maxRaw > shareRaw {
			maxRaw = shareRaw
		}
	}
	if maxEff <= 0 || maxRaw <= 0 {
		return ""
	}
	return trimPromptSection(sec, maxEff, maxRaw, "entries omitted")
}

func sectionAt(sections []string, idx int) string {
	if idx < 0 || idx >= len(sections) {
		return ""
	}
	return sections[idx]
}

func fitsDualPromptCaps(s string, maxEff, maxRaw int) bool {
	return diffpack.EffectivePromptBytes(s) <= maxEff && len(s) <= maxRaw
}

type dualPromptBudget struct {
	eff    int
	raw    int
	maxEff int
	maxRaw int
}

func (b *dualPromptBudget) add(s string) {
	b.eff += diffpack.EffectivePromptBytes(s)
	b.raw += len(s)
}

func (b *dualPromptBudget) remaining() (eff, raw int) {
	return max(0, b.maxEff-b.eff), max(0, b.maxRaw-b.raw)
}

func trimManifestSection(section string, maxEff, maxRaw int) string {
	const openHeader = "<cr_diff_manifest>"
	const closeFooter = "</cr_diff_manifest>"
	if fitsDualPromptCaps(section, maxEff, maxRaw) {
		return section
	}
	lines := strings.SplitAfter(section, "\n")
	for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
		lines = lines[:len(lines)-1]
	}
	if len(lines) == 0 {
		return ""
	}
	header := ""
	footer := ""
	startIdx := 0
	endIdx := len(lines)
	if strings.HasPrefix(strings.TrimSpace(lines[0]), openHeader) {
		header = lines[0]
		startIdx = 1
	}
	if endIdx > startIdx && strings.HasPrefix(strings.TrimSpace(lines[endIdx-1]), closeFooter) {
		footer = lines[endIdx-1]
		endIdx--
	}
	middle := lines[startIdx:endIdx]
	markerFor := func(count int) string {
		return fmt.Sprintf("- ... (%d more files omitted)\n", count)
	}
	usedEff := diffpack.EffectivePromptBytes(header) + diffpack.EffectivePromptBytes(footer)
	usedRaw := len(header) + len(footer)
	var b strings.Builder
	b.WriteString(header)
	kept := 0
	for i := range middle {
		line := middle[i]
		if line == "" {
			continue
		}
		remaining := len(middle) - i - 1
		marker := ""
		if remaining > 0 {
			marker = markerFor(remaining)
		}
		lineEff, lineRaw := diffpack.EffectivePromptBytes(line), len(line)
		if usedEff+lineEff+diffpack.EffectivePromptBytes(marker) > maxEff ||
			usedRaw+lineRaw+len(marker) > maxRaw {
			break
		}
		b.WriteString(line)
		usedEff += lineEff
		usedRaw += lineRaw
		kept++
	}
	omitted := len(middle) - kept
	if kept == 0 && header == "" && footer == "" {
		return ""
	}
	if omitted > 0 {
		marker := markerFor(omitted)
		if usedEff+diffpack.EffectivePromptBytes(marker) <= maxEff && usedRaw+len(marker) <= maxRaw {
			b.WriteString(marker)
		}
	}
	b.WriteString(footer)
	if !fitsDualPromptCaps(b.String(), maxEff, maxRaw) {
		return ""
	}
	return b.String()
}

func trimPromptSection(section string, maxEff, maxRaw int, omittedLabel string) string {
	if section == "" || maxEff <= 0 || maxRaw <= 0 {
		return ""
	}
	if fitsDualPromptCaps(section, maxEff, maxRaw) {
		return section
	}
	lines := strings.SplitAfter(section, "\n")
	markerFor := func(count int) string {
		return fmt.Sprintf("... (%d more %s)\n", count, omittedLabel)
	}
	// Prefer keeping the opening heading line, then as many lines as fit.
	kept := make([]string, 0, len(lines))
	usedEff, usedRaw := 0, 0
	for i := range lines {
		line := lines[i]
		if line == "" {
			continue
		}
		remainingLines := len(lines) - i - 1
		markerReserve := ""
		if remainingLines > 0 {
			markerReserve = markerFor(remainingLines)
		}
		lineEff, lineRaw := diffpack.EffectivePromptBytes(line), len(line)
		reserveEff := diffpack.EffectivePromptBytes(markerReserve)
		reserveRaw := len(markerReserve)
		if usedEff+lineEff+reserveEff > maxEff || usedRaw+lineRaw+reserveRaw > maxRaw {
			break
		}
		kept = append(kept, line)
		usedEff += lineEff
		usedRaw += lineRaw
	}
	if len(kept) == 0 {
		return ""
	}
	omitted := len(lines) - len(kept)
	var b strings.Builder
	for _, line := range kept {
		b.WriteString(line)
	}
	if omitted > 0 {
		marker := markerFor(omitted)
		if fitsDualPromptCaps(b.String()+marker, maxEff, maxRaw) {
			b.WriteString(marker)
		}
	}
	return b.String()
}

func renderDiffManifestBlock(m *DiffManifest) string {
	if m == nil || len(m.Files) == 0 {
		return ""
	}
	var b strings.Builder
	writeDiffManifest(&b, m)
	return b.String()
}

func buildChangedT0Outline(netDiff string, explicitT0 map[string]bool, src fs.FS) []string {
	if strings.TrimSpace(netDiff) == "" {
		return nil
	}
	var out []string
	for _, sl := range diffpack.SplitUnifiedDiff(netDiff, explicitT0) {
		if sl.Tier != diffpack.TierT0DesignOrManifest || diffpack.IsBoilerplateSlice(&sl) {
			continue
		}
		status := sl.Status
		if status == "" {
			status = "M"
		}
		out = append(out, fmt.Sprintf("- [%s] %s (+%d/-%d) patch_lines=%d-%d",
			status, normalizeRepoPath(sl.Path), sl.AddedLines, sl.DeletedLines, sl.StartLine, sl.EndLine))
		details := t0OutlineDetailLines(sl.RawPatch)
		details = append(details, t0DocHeadingsFromSource(src, sl.Path, details)...)
		if len(details) > 16 {
			details = details[:16]
		}
		out = append(out, details...)
	}
	return out
}

func t0DocHeadingsFromSource(src fs.FS, relPath string, existing []string) []string {
	if src == nil {
		return nil
	}
	norm := normalizeRepoPath(relPath)
	if norm == "" {
		return nil
	}
	data, err := fs.ReadFile(src, path.Clean(norm))
	if err != nil || len(data) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(existing))
	for _, line := range existing {
		seen[strings.TrimSpace(line)] = true
	}
	var out []string
	for sections := parseMarkdownSections(string(data)); len(sections) > 0; {
		sec := sections[0]
		sections = sections[1:]
		if seen[sec.Heading] {
			continue
		}
		out = append(out, fmt.Sprintf("  # %s (L%d)", sec.Heading, sec.StartLine))
		if len(out) >= 8 {
			break
		}
	}
	return out
}

func t0OutlineDetailLines(rawPatch string) []string {
	const maxDetailLines = 12
	var out []string
	inHunk := false
	for line := range strings.SplitSeq(rawPatch, "\n") {
		switch {
		case strings.HasPrefix(line, "diff --git "):
			continue
		case strings.HasPrefix(line, "@@ "):
			inHunk = true
			continue
		case !inHunk:
			continue
		case strings.HasPrefix(line, "+++ ") || strings.HasPrefix(line, "--- "):
			continue
		case len(line) < 2 || (line[0] != '+' && line[0] != '-'):
			continue
		}
		body := line[1:]
		if detail, ok := t0OutlineDetail(body); ok {
			out = append(out, fmt.Sprintf("  %c %s", line[0], detail))
			if len(out) >= maxDetailLines {
				break
			}
		}
	}
	return out
}

func t0OutlineDetail(body string) (string, bool) {
	trimmed := strings.TrimSpace(body)
	if trimmed == "" {
		return "", false
	}
	if archHeadingLineRE.MatchString(trimmed) {
		return strings.Join(strings.Fields(trimmed), " "), true
	}
	if m := archT0JSONKeyRE.FindStringSubmatch(body); len(m) == 2 {
		return strings.Join(strings.Fields(trimmed), " "), true
	}
	if m := archT0KeyLineRE.FindStringSubmatch(body); len(m) == 2 {
		return strings.Join(strings.Fields(trimmed), " "), true
	}
	return "", false
}

func buildArchCrossShardR1(shardFiles []string, edges []ctxpack.CallEdge, maxEff int) string {
	if len(edges) == 0 || maxEff <= 0 {
		return ""
	}
	inShard := archShardFileSet(shardFiles)
	acc := newArchR1Accumulator(maxEff)
	for i := range edges {
		acc.addEdge(&edges[i], inShard)
	}
	return acc.render()
}

func archShardFileSet(shardFiles []string) map[string]bool {
	inShard := make(map[string]bool, len(shardFiles))
	for _, p := range shardFiles {
		if norm := normalizeRepoPath(p); norm != "" {
			inShard[norm] = true
		}
	}
	return inShard
}

type archR1Accumulator struct {
	b            strings.Builder
	usedEff      int
	usedRaw      int
	maxEff       int
	omittedSites int
	emitted      bool
}

func newArchR1Accumulator(maxEff int) *archR1Accumulator {
	acc := &archR1Accumulator{maxEff: maxEff}
	const openTag = "<cr_cross_shard_r1>\n"
	acc.usedEff = diffpack.EffectivePromptBytes(openTag)
	acc.usedRaw = len(openTag)
	acc.b.WriteString(openTag)
	return acc
}

func (a *archR1Accumulator) addEdge(edge *ctxpack.CallEdge, inShard map[string]bool) {
	defPath := normalizeRepoPath(edge.DefPath)
	if defPath == "" || !inShard[defPath] {
		return
	}
	for j := range edge.Sites {
		a.addSite(edge, &edge.Sites[j], inShard)
	}
}

func (a *archR1Accumulator) addSite(edge *ctxpack.CallEdge, site *ctxpack.CallSite, inShard map[string]bool) {
	sitePath := normalizeRepoPath(site.Path)
	if sitePath == "" || inShard[sitePath] || site.IsTest {
		return
	}
	entry := renderCrossShardSite(edge, site)
	if entry == "" {
		return
	}
	const closeTag = "</cr_cross_shard_r1>\n"
	if a.usedEff+diffpack.EffectivePromptBytes(entry)+diffpack.EffectivePromptBytes(closeTag) > a.maxEff ||
		a.usedRaw+len(entry)+len(closeTag) > a.maxEff {
		a.omittedSites++
		return
	}
	a.b.WriteString(entry)
	a.usedEff += diffpack.EffectivePromptBytes(entry)
	a.usedRaw += len(entry)
	a.emitted = true
}

func (a *archR1Accumulator) render() string {
	if !a.emitted {
		return ""
	}
	const closeTag = "</cr_cross_shard_r1>\n"
	if a.omittedSites > 0 {
		marker := fmt.Sprintf("... (%d more cross-shard caller sites omitted)\n", a.omittedSites)
		if a.usedEff+diffpack.EffectivePromptBytes(marker)+diffpack.EffectivePromptBytes(closeTag) <= a.maxEff &&
			a.usedRaw+len(marker)+len(closeTag) <= a.maxEff {
			a.b.WriteString(marker)
		}
	}
	a.b.WriteString(closeTag)
	return a.b.String()
}

func renderCrossShardSite(edge *ctxpack.CallEdge, site *ctxpack.CallSite) string {
	var b strings.Builder
	_, _ = fmt.Fprintf(&b, "- symbol %s [%s] defined at %s; caller %s:%d-%d (%s)\n",
		edge.Symbol, edge.ChangeKind, normalizeRepoPath(edge.DefPath),
		normalizeRepoPath(site.Path), site.StartLine, site.EndLine, site.Function)
	body := strings.TrimRight(site.Body, "\n")
	if body != "" {
		b.WriteString(body)
		b.WriteByte('\n')
	}
	return b.String()
}

func buildArchSingleCallR1(ctx *RepoContextSummary, shardFiles []string, src fs.FS, maxEff int) string {
	if src == nil || ctx == nil || strings.TrimSpace(ctx.NetDiff) == "" {
		return ""
	}
	edges := ctxpack.WaveCallEdges(src, ctx.NetDiff)
	return buildArchCrossShardR1(shardFiles, edges, maxEff)
}

// sliceDiffToLineRanges keeps the file headers and every hunk whose old or new
// line span intersects any selected range. All '-' and '+' lines inside kept
// hunks are preserved verbatim.
func sliceDiffToLineRanges(rawPatch string, ranges []lineInterval) string {
	if len(ranges) == 0 {
		return ""
	}
	lines := strings.SplitAfter(rawPatch, "\n")
	var out strings.Builder
	var header strings.Builder
	inHeader := true
	headerWritten := false
	keepHunk := false
	for i := range lines {
		line := lines[i]
		switch {
		case strings.HasPrefix(line, "diff --git "):
			inHeader = true
			headerWritten = false
			header.Reset()
			header.WriteString(line)
			continue
		case strings.HasPrefix(line, "@@ "):
			inHeader = false
			newStart, newCount, oldStart, oldCount, ok := parseUnifiedHunkSpan(line)
			keepHunk = ok && hunkIntersectsRanges(newStart, newCount, oldStart, oldCount, ranges)
			if keepHunk {
				if !headerWritten {
					out.WriteString(header.String())
					headerWritten = true
				}
				out.WriteString(line)
			}
			continue
		case inHeader:
			header.WriteString(line)
			continue
		}
		if keepHunk {
			out.WriteString(line)
		}
	}
	return out.String()
}

func parseUnifiedHunkSpan(line string) (newStart, newCount, oldStart, oldCount int, ok bool) {
	rest := strings.TrimSpace(strings.TrimPrefix(line, "@@ "))
	oldPart, after, found := strings.Cut(rest, " ")
	if !found {
		return 0, 0, 0, 0, false
	}
	newPart, _, _ := strings.Cut(after, " @@")
	oldStart, oldCount, ok = parseHunkRangeToken(oldPart)
	if !ok {
		return 0, 0, 0, 0, false
	}
	newStart, newCount, ok = parseHunkRangeToken(newPart)
	if !ok {
		return 0, 0, 0, 0, false
	}
	return newStart, newCount, oldStart, oldCount, true
}

func parseHunkRangeToken(token string) (start, count int, ok bool) {
	token = strings.TrimSpace(token)
	token = strings.TrimPrefix(token, "-")
	token = strings.TrimPrefix(token, "+")
	if token == "" {
		return 0, 0, false
	}
	startPart, countPart, hasCount := strings.Cut(token, ",")
	start, err := strconv.Atoi(startPart)
	if err != nil {
		return 0, 0, false
	}
	count = 1
	if hasCount {
		parsed, countErr := strconv.Atoi(countPart)
		if countErr != nil {
			return 0, 0, false
		}
		count = parsed
	}
	return start, count, true
}

func hunkIntersectsRanges(newStart, newCount, oldStart, oldCount int, ranges []lineInterval) bool {
	newEnd := newStart + max(newCount, 1) - 1
	oldEnd := oldStart + max(oldCount, 1) - 1
	for _, r := range ranges {
		if newStart <= r.end && newEnd >= r.start {
			return true
		}
		if oldStart <= r.end && oldEnd >= r.start {
			return true
		}
	}
	return false
}

// archDocSection is one Markdown heading-scoped region of a modified T0 doc.
type archDocSection struct {
	Heading   string
	Level     int
	StartLine int
	EndLine   int
	Body      string
}

func parseMarkdownSections(content string) []archDocSection {
	lines := strings.Split(content, "\n")
	type headingInfo struct {
		level int
		text  string
		line  int
	}
	var headings []headingInfo
	for i := range lines {
		if m := archHeadingLineRE.FindStringSubmatch(strings.TrimSpace(lines[i])); len(m) == 3 {
			headings = append(headings, headingInfo{level: len(m[1]), text: strings.TrimSpace(m[2]), line: i + 1})
		}
	}
	sections := make([]archDocSection, 0, len(headings))
	for i := range headings {
		end := len(lines)
		for j := i + 1; j < len(headings); j++ {
			if headings[j].level <= headings[i].level {
				end = headings[j].line - 1
				break
			}
		}
		body := strings.Join(lines[headings[i].line-1:min(end, len(lines))], "\n")
		sections = append(sections, archDocSection{
			Heading:   headings[i].text,
			Level:     headings[i].level,
			StartLine: headings[i].line,
			EndLine:   end,
			Body:      body,
		})
	}
	return sections
}

func readArchDocContent(src fs.FS, relPath, rawPatch string) string {
	content, _ := readArchDocContentWithSource(src, relPath, rawPatch)
	return content
}

func readArchDocContentWithSource(src fs.FS, relPath, rawPatch string) (string, bool) {
	norm := normalizeRepoPath(relPath)
	if src != nil && norm != "" {
		if data, err := fs.ReadFile(src, path.Clean(norm)); err == nil && len(data) > 0 {
			return string(data), true
		}
	}
	// Degrade to changed lines when no snapshot file is available (in-memory
	// tests still get deterministic outlines and heading scopes).
	var b strings.Builder
	inHunk := false
	for line := range strings.SplitSeq(rawPatch, "\n") {
		if strings.HasPrefix(line, "@@ ") {
			inHunk = true
			continue
		}
		if !inHunk || strings.HasPrefix(line, "+++ ") || strings.HasPrefix(line, "--- ") {
			continue
		}
		if strings.HasPrefix(line, "+") || strings.HasPrefix(line, " ") {
			b.WriteString(line[1:])
			b.WriteByte('\n')
		}
	}
	return b.String(), false
}
