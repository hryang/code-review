package reviewer

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/ctxpack"
	"github.com/hryang/code-review/internal/depgraph"
	"github.com/hryang/code-review/internal/diffpack"
	"github.com/hryang/code-review/internal/memory"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/runner"
	"github.com/hryang/code-review/internal/snapshot"
)

const (
	lcuAuthorityMaxEff = 24 * kib
	lcuSpecMaxEff      = 24 * kib
	globalMapMaxEff    = 4 * kib
)

// LCUKind classifies a Logical Change Unit for heavy vs light routing.
type LCUKind string

const (
	// LCUHeavy carries production code or design/contract changes.
	LCUHeavy LCUKind = "heavy"
	// LCULight carries isolated test, fixture, config, or doc changes.
	LCULight LCUKind = "light"
)

// LogicalChangeUnit is one compiled, budget-bounded Stage 0 unit fed to Stage 1 Hunters.
type LogicalChangeUnit struct {
	ID              string
	Kind            LCUKind
	Files           []string
	Patch           string
	ContextPack     ctxpack.Pack
	AuthorityBlock  string
	PrecedentsBlock string
	SpecBlock       string
	NoiseSummary    []string
}

// ChangePlan is the complete Stage 0 compiled representation of a Round 1 review.
type ChangePlan struct {
	RepoRoot          string
	SessionID         string
	BaseRef           string
	TreeSHA           string
	BaseTreeSHA       string
	NetDiff           string
	ChangedFiles      []string
	TreeFS            fs.FS
	OldTreeFS         fs.FS
	Manifest          DiffManifest
	CanonicalDocs     memory.CanonicalDocs
	Precedents        []memory.Precedent
	PrecedentsBlock   string
	SpecDiscovery     SpecDiscovery
	SpecPaths         []string
	GlobalSpecBlock   string
	Security          SecuritySignalResult
	StaticDiagnostics StaticDiagnostics
	GlobalChangeMap   string
	HeavyLCUs         []LogicalChangeUnit
	LightLCUs         []LogicalChangeUnit
	NoiseFiles        []string
	HeavyCapBytes     int
	HeavyCapFiles     int
	closeTree         func()
	closeOldTree      func()
}

// Close releases any underlying Git TreeFS readers.
func (p *ChangePlan) Close() {
	if p == nil {
		return
	}
	if p.closeTree != nil {
		p.closeTree()
		p.closeTree = nil
	}
	if p.closeOldTree != nil {
		p.closeOldTree()
		p.closeOldTree = nil
	}
}

type lcuBudget struct {
	HardBytes int
	MaxFiles  int
}

func resolveHeavyBudget(model string, sess *config.SessionConfig) lcuBudget {
	window := runner.ResolveModelContextWindow("", model)
	b := lcuBudget{HardBytes: 32 * kib, MaxFiles: 6}
	switch {
	case window >= window200K:
		b = lcuBudget{HardBytes: 64 * kib, MaxFiles: 8}
	case window >= window128K:
		b = lcuBudget{HardBytes: 64 * kib, MaxFiles: 10}
	}
	if sess != nil {
		if sess.ShardMaxDiffBytes > 0 && sess.ShardMaxDiffBytesExplicit && sess.ShardMaxDiffBytes < b.HardBytes {
			b.HardBytes = sess.ShardMaxDiffBytes
		}
		if sess.ShardMaxFiles > 0 && sess.ShardMaxFiles != config.DefaultShardMaxFiles && sess.ShardMaxFiles < b.MaxFiles {
			b.MaxFiles = sess.ShardMaxFiles
		}
	}
	return b
}

// CompileChangePlan executes Stage 0 purely in Go (zero LLM tokens).
func CompileChangePlan(
	ctx context.Context,
	req *protocol.Round1Request,
	cfg *config.Config,
	precedents []memory.Precedent,
) (*ChangePlan, error) {
	if req == nil {
		return nil, errors.New("round 1 request is nil")
	}
	repoRoot := filepath.Clean(req.RepoRoot)
	plan := &ChangePlan{
		RepoRoot:     repoRoot,
		SessionID:    req.SessionID,
		BaseRef:      req.BaseRef,
		TreeSHA:      req.TreeSHA,
		BaseTreeSHA:  req.BaseTreeSHA,
		NetDiff:      req.NetDiff,
		ChangedFiles: slices.Clone(req.ChangedFiles),
		Manifest:     BuildDiffManifest(req.NetDiff, req.ChangedFiles),
		Precedents:   slices.Clone(precedents),
	}
	if len(plan.ChangedFiles) == 0 {
		for i := range plan.Manifest.Files {
			plan.ChangedFiles = append(plan.ChangedFiles, plan.Manifest.Files[i].Path)
		}
	}
	openPlanTreeFS(ctx, plan)

	plan.CanonicalDocs = memory.DiscoverCanonicalDocs(repoRoot)
	plan.CanonicalDocs.ScopedInstructions = memory.DiscoverScopedInstructions(plan.TreeFS, repoRoot, plan.ChangedFiles)
	plan.SpecDiscovery = DiscoverSpecs(ctx, repoRoot, req.BaseRef, req.SpecPath, cfg.SpecPaths, plan.ChangedFiles)
	plan.SpecPaths = slices.Clone(plan.SpecDiscovery.Paths)
	plan.GlobalSpecBlock = buildSpecBlock(plan.TreeFS, repoRoot, plan.SpecPaths, lcuSpecMaxEff)
	plan.Security = AnalyzeSecuritySignals(req.NetDiff, plan.ChangedFiles)
	plan.StaticDiagnostics = CollectStaticDiagnostics(ctx, repoRoot, plan.ChangedFiles)

	budget := resolveHeavyBudget(cfg.Models.Heavy.Model, &cfg.Session)
	plan.HeavyCapBytes = budget.HardBytes
	plan.HeavyCapFiles = budget.MaxFiles

	heavySlices, lightSlices, noiseFiles := partitionDiffSlices(req.NetDiff, plan.ChangedFiles)
	plan.NoiseFiles = noiseFiles
	plan.GlobalChangeMap = buildGlobalChangeMap(plan, heavySlices, lightSlices, noiseFiles)
	plan.PrecedentsBlock = renderPrecedentsBlock(memory.MatchPrecedents(plan.Precedents, plan.ChangedFiles))

	compiler := ctxpack.NewCompiler(plan.TreeFS)
	plan.HeavyLCUs = packLCUs(LCUHeavy, heavySlices, budget, compiler, plan)
	lightBudget := lcuBudget{HardBytes: min(budget.HardBytes, 48*kib), MaxFiles: legacyLightMaxFiles(cfg.Models.Heavy.Model, &cfg.Session)}
	plan.LightLCUs = packLCUs(LCULight, lightSlices, lightBudget, compiler, plan)
	return plan, nil
}

func openPlanTreeFS(ctx context.Context, plan *ChangePlan) {
	if looksLikeGitObjectSHA(plan.TreeSHA) {
		if tfs, err := snapshot.OpenTreeFS(ctx, plan.RepoRoot, plan.TreeSHA); err == nil {
			plan.TreeFS = tfs
			plan.closeTree = func() { _ = tfs.Close() }
		}
	}
	if looksLikeGitObjectSHA(plan.BaseTreeSHA) && plan.BaseTreeSHA != plan.TreeSHA {
		if otfs, err := snapshot.OpenTreeFS(ctx, plan.RepoRoot, plan.BaseTreeSHA); err == nil {
			plan.OldTreeFS = otfs
			plan.closeOldTree = func() { _ = otfs.Close() }
		}
	}
}

func partitionDiffSlices(netDiff string, changedFiles []string) (heavy, light []diffpack.FileSlice, noise []string) {
	explicit := make(map[string]bool, len(changedFiles))
	for _, raw := range changedFiles {
		if norm := normalizeRepoPath(raw); norm != "" {
			explicit[norm] = true
		}
	}
	all := diffpack.SplitUnifiedDiff(netDiff, explicit)
	for i := range all {
		sl := all[i]
		norm := normalizeRepoPath(sl.Path)
		if norm == "" {
			continue
		}
		if diffpack.IsLockfilePath(norm) || isGeneratedNoisePath(norm) {
			noise = append(noise, norm)
			continue
		}
		if isLightOnlyPath(norm) {
			light = append(light, sl)
			continue
		}
		heavy = append(heavy, sl)
	}
	return heavy, light, noise
}

func isGeneratedNoisePath(norm string) bool {
	lower := strings.ToLower(norm)
	for _, suffix := range []string{".pb.go", ".pb.gw.go", "_generated.go", ".gen.go", ".gen.ts", ".min.js", ".min.css", ".map"} {
		if strings.HasSuffix(lower, suffix) {
			return true
		}
	}
	return false
}

func isLightOnlyPath(norm string) bool {
	if diffpack.IsDocPath(norm) && !diffpack.IsPathAuthoritativeDesignDoc(norm) {
		return true
	}
	if diffpack.IsTestCodePath(norm) {
		return true
	}
	lower := strings.ToLower(norm)
	for seg := range strings.SplitSeq(path.Dir(lower), "/") {
		switch seg {
		case "testdata", "fixtures", "__fixtures__", "__snapshots__", "mock", "mocks", "__mocks__":
			return true
		}
	}
	return false
}

func legacyLightMaxFiles(model string, sess *config.SessionConfig) int {
	window := runner.ResolveModelContextWindow("", model)
	legacy := 6
	switch {
	case window >= window200K:
		legacy = 18
	case window >= window128K:
		legacy = 10
	}
	if sess != nil && sess.ShardMaxFiles > 0 && sess.ShardMaxFiles != config.DefaultShardMaxFiles && sess.ShardMaxFiles < legacy {
		legacy = sess.ShardMaxFiles
	}
	return max(12, legacy)
}

func balancedHeavyGroups(ordered []diffpack.FileSlice, budget lcuBudget) ([][]diffpack.FileSlice, bool) {
	n := len(ordered)
	if n < 10 || n > 15 {
		return nil, false
	}
	effs := make([]int, n)
	total := 0
	for i := range ordered {
		effs[i] = diffpack.EffectivePromptBytes(ordered[i].RawPatch)
		total += effs[i]
	}
	if total > 2*budget.HardBytes {
		return nil, false
	}
	prefix := make([]int, n+1)
	for i := range effs {
		prefix[i+1] = prefix[i] + effs[i]
	}
	lo := max(1, n-budget.MaxFiles)
	hi := min(n-1, budget.MaxFiles)
	bestK := -1
	bestDiff := n + 1
	for k := lo; k <= hi; k++ {
		leftBytes := prefix[k]
		rightBytes := total - leftBytes
		if leftBytes > budget.HardBytes || rightBytes > budget.HardBytes {
			continue
		}
		diff := absInt(2*k - n)
		if diff < bestDiff || (diff == bestDiff && (bestK < 0 || k < bestK)) {
			bestDiff = diff
			bestK = k
		}
	}
	if bestK < 0 {
		return nil, false
	}
	return [][]diffpack.FileSlice{ordered[:bestK], ordered[bestK:]}, true
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

func packLCUs(
	kind LCUKind,
	slicesList []diffpack.FileSlice,
	budget lcuBudget,
	compiler *ctxpack.Compiler,
	plan *ChangePlan,
) []LogicalChangeUnit {
	if len(slicesList) == 0 {
		return nil
	}
	ordered := slices.Clone(slicesList)
	slices.SortFunc(ordered, func(a, b diffpack.FileSlice) int {
		da, db := path.Dir(normalizeRepoPath(a.Path)), path.Dir(normalizeRepoPath(b.Path))
		if da != db {
			return strings.Compare(da, db)
		}
		return strings.Compare(a.Path, b.Path)
	})

	var groups [][]diffpack.FileSlice
	if kind == LCUHeavy {
		groups, _ = balancedHeavyGroups(ordered, budget)
	}
	if groups == nil {
		var cur []diffpack.FileSlice
		curBytes := 0
		for i := range ordered {
			sl := ordered[i]
			eff := diffpack.EffectivePromptBytes(sl.RawPatch)
			if len(cur) > 0 && (len(cur) >= budget.MaxFiles || curBytes+eff > budget.HardBytes) {
				groups = append(groups, cur)
				cur = nil
				curBytes = 0
			}
			cur = append(cur, sl)
			curBytes += eff
		}
		if len(cur) > 0 {
			groups = append(groups, cur)
		}
	}

	units := make([]LogicalChangeUnit, 0, len(groups))
	for i, group := range groups {
		var files []string
		var patch strings.Builder
		for j := range group {
			files = append(files, normalizeRepoPath(group[j].Path))
			patch.WriteString(group[j].RawPatch)
			if group[j].RawPatch != "" && !strings.HasSuffix(group[j].RawPatch, "\n") {
				patch.WriteByte('\n')
			}
		}
		patchStr := patch.String()
		pack := compiler.CompileLCU(patchStr, budget.HardBytes)
		unit := LogicalChangeUnit{
			ID:              fmt.Sprintf("%s-%02d", kind, i+1),
			Kind:            kind,
			Files:           files,
			Patch:           patchStr,
			ContextPack:     pack,
			AuthorityBlock:  buildAuthorityBlock(plan, files),
			PrecedentsBlock: renderPrecedentsBlock(memory.MatchPrecedents(plan.Precedents, files)),
			NoiseSummary:    plan.NoiseFiles,
		}
		if kind == LCUHeavy && len(groups) == 1 && plan.GlobalSpecBlock != "" {
			unit.SpecBlock = plan.GlobalSpecBlock
		}
		units = append(units, unit)
	}
	return units
}

func buildGlobalChangeMap(plan *ChangePlan, heavy, light []diffpack.FileSlice, noise []string) string {
	var b strings.Builder
	b.WriteString("<global_change_map>\n")
	fmt.Fprintf(&b, "counts: heavy_files=%d light_files=%d stripped_noise=%d\n", len(heavy), len(light), len(noise))
	for i := range plan.Manifest.Files {
		f := &plan.Manifest.Files[i]
		fmt.Fprintf(&b, "- [%s] %s (+%d/-%d)\n", f.Status, f.Path, f.AddedLines, f.DeletedLines)
	}
	if len(plan.CanonicalDocs.ADRs) > 0 {
		WriteStringList(&b, "unchanged_adrs", filterUnchanged(plan.CanonicalDocs.ADRs, plan.ChangedFiles))
	}
	if plan.RepoRoot != "" && len(plan.ChangedFiles) > 0 {
		var changedDirs []string
		seen := make(map[string]bool)
		for _, f := range plan.ChangedFiles {
			d := packageDirOf(f)
			if !seen[d] {
				seen[d] = true
				changedDirs = append(changedDirs, d)
			}
		}
		if archLines := depgraph.SummarizeArchitectureImports(plan.RepoRoot, changedDirs, 2048); len(archLines) > 0 {
			WriteStringList(&b, "architecture_imports", archLines)
		}
	}
	b.WriteString("</global_change_map>\n")
	return capEffectiveText(b.String(), globalMapMaxEff)
}

func filterUnchanged(docs, changed []string) []string {
	set := make(map[string]bool, len(changed))
	for _, f := range changed {
		set[normalizeRepoPath(f)] = true
	}
	var out []string
	for _, d := range docs {
		if !set[normalizeRepoPath(d)] {
			out = append(out, d)
		}
	}
	return out
}

func buildAuthorityBlock(plan *ChangePlan, files []string) string {
	scoped := memory.DiscoverScopedInstructions(plan.TreeFS, plan.RepoRoot, files)
	candidates := make([]string, 0, len(scoped)+5)
	candidates = append(candidates, scoped...)
	for _, rootDoc := range []string{
		plan.CanonicalDocs.CodingStandards,
		plan.CanonicalDocs.Agents,
		plan.CanonicalDocs.Claude,
		plan.CanonicalDocs.Glossary,
	} {
		if rootDoc != "" && !slices.Contains(candidates, rootDoc) {
			candidates = append(candidates, rootDoc)
		}
	}
	if len(candidates) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("<cr_authority_docs>\n")
	used := 0
	for _, rel := range candidates {
		body := readPlanFile(plan.TreeFS, plan.RepoRoot, rel)
		if strings.TrimSpace(body) == "" {
			continue
		}
		entry := fmt.Sprintf("<doc path=%q>\n%s\n</doc>\n", rel, strings.TrimSpace(body))
		eff := diffpack.EffectivePromptBytes(entry)
		if used+eff > lcuAuthorityMaxEff {
			fmt.Fprintf(&b, "<doc_omitted path=%q reason=\"budget\"/>\n", rel)
			continue
		}
		b.WriteString(entry)
		used += eff
	}
	b.WriteString("</cr_authority_docs>\n")
	return b.String()
}

func buildSpecBlock(src fs.FS, repoRoot string, specPaths []string, maxEff int) string {
	if len(specPaths) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("<cr_spec_docs>\n")
	used := 0
	for _, rel := range specPaths {
		body := readPlanFile(src, repoRoot, rel)
		if strings.TrimSpace(body) == "" {
			continue
		}
		entry := fmt.Sprintf("<spec path=%q>\n%s\n</spec>\n", rel, strings.TrimSpace(body))
		eff := diffpack.EffectivePromptBytes(entry)
		if used+eff > maxEff {
			cut := capEffectiveText(body, max(0, maxEff-used-64))
			if cut != "" {
				fmt.Fprintf(&b, "<spec path=%q truncated=\"true\">\n%s\n</spec>\n", rel, cut)
			}
			break
		}
		b.WriteString(entry)
		used += eff
	}
	b.WriteString("</cr_spec_docs>\n")
	return b.String()
}

func renderPrecedentsBlock(precedents []memory.Precedent) string {
	if len(precedents) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("<matched_precedents>\n")
	for i := range precedents {
		p := &precedents[i]
		fmt.Fprintf(&b, "- id=%s kind=%s scope=[%s]: %s\n", p.ID, p.Kind, strings.Join(p.Scope, ","), collapseWhitespace(p.Body))
	}
	b.WriteString("</matched_precedents>\n")
	return b.String()
}

func readPlanFile(src fs.FS, repoRoot, rel string) string {
	if src != nil {
		if data, err := fs.ReadFile(src, rel); err == nil {
			return string(data)
		}
	}
	if strings.TrimSpace(repoRoot) == "" {
		return ""
	}
	full := filepath.Join(filepath.Clean(repoRoot), filepath.FromSlash(rel))
	data, err := fsReadFileFallback(full)
	if err != nil {
		return ""
	}
	return string(data)
}

func capEffectiveText(raw string, maxEff int) string {
	if maxEff <= 0 || diffpack.EffectivePromptBytes(raw) <= maxEff {
		return raw
	}
	cut, _ := diffpack.CutDualCapLineAndUTF8Safe(raw, maxEff, maxEff*4)
	return cut
}
