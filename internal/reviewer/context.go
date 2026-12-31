package reviewer

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/ctxpack"
	"github.com/hryang/code-review/internal/diffpack"
	"github.com/hryang/code-review/internal/lens"
	"github.com/hryang/code-review/internal/memory"
	"github.com/hryang/code-review/internal/protocol"
)

const (
	verificationTestsScope = "tests"
	maxTrustDocBytes       = 4 * 1024
	maxDepHighlightBytes   = 2 * 1024
	maxDepHighlightLines   = 40
	maxSummarySnippetLen   = 300
	authorityDocsOpenTag   = "<cr_authority_docs>\n"
	authorityDocsCloseTag  = "</cr_authority_docs>\n"
	authorityDocTag        = "authority_doc"
)

var exactLinterConfigs = map[string]bool{
	".golangci.yml":        true,
	".golangci.yaml":       true,
	".golangci.json":       true,
	".editorconfig":        true,
	"biome.json":           true,
	"biome.jsonc":          true,
	"tsconfig.json":        true,
	"ruff.toml":            true,
	".ruff.toml":           true,
	pyprojectManifest:      true,
	"setup.cfg":            true,
	".flake8":              true,
	"rustfmt.toml":         true,
	".rustfmt.toml":        true,
	"clippy.toml":          true,
	".clippy.toml":         true,
	"prettier.config.js":   true,
	"prettier.config.mjs":  true,
	"prettier.config.cjs":  true,
	".prettierrc":          true,
	".prettierrc.js":       true,
	".prettierrc.cjs":      true,
	".prettierrc.json":     true,
	".prettierrc.yml":      true,
	".prettierrc.yaml":     true,
	"eslint.config.js":     true,
	"eslint.config.mjs":    true,
	"eslint.config.cjs":    true,
	"eslint.config.ts":     true,
	"eslint.config.mts":    true,
	"eslint.config.cts":    true,
	".eslintrc":            true,
	".eslintrc.js":         true,
	".eslintrc.cjs":        true,
	".eslintrc.json":       true,
	".eslintrc.yml":        true,
	".eslintrc.yaml":       true,
	".markdownlint.json":   true,
	".markdownlint.yml":    true,
	".markdownlint.yaml":   true,
	".stylelintrc":         true,
	".stylelintrc.json":    true,
	"shellcheckrc":         true,
	".shellcheckrc":        true,
	"golangci-lint.yml":    true,
	"golangci-lint.yaml":   true,
	"golangci-lint.toml":   true,
	"golangci-lint.json":   true,
	".golangci.toml":       true,
	"revive.toml":          true,
	"checkstyle.xml":       true,
	"spotbugs-exclude.xml": true,
	"tslint.json":          true,
}

var exactDependencyManifests = map[string]bool{
	"go.mod":            true,
	"go.sum":            true,
	"package.json":      true,
	"package-lock.json": true,
	"pnpm-lock.yaml":    true,
	"yarn.lock":         true,
	"cargo.toml":        true,
	"cargo.lock":        true,
	pyprojectManifest:   true,
	"poetry.lock":       true,
	"uv.lock":           true,
}

// DiffFileEntry describes one changed file inside a compiled <cr_diff_manifest>.
type DiffFileEntry struct {
	Path         string
	OldPath      string
	Status       string
	AddedLines   int
	DeletedLines int
	FocusRanges  []string
	Domains      []string
}

// DiffManifest summarizes changed files, exact line focus ranges, domain tags,
// and dependency manifest highlights derived from NetDiff.
type DiffManifest struct {
	Files       []DiffFileEntry
	FocusRanges []string
	DepChanges  []string
	DepSummary  string
	Domains     []string
}

// RepoContextSummary aggregates pre-compiled repository facts shared across lenses.
type RepoContextSummary struct {
	CanonicalDocs                 memory.CanonicalDocs
	LinterConfigs                 []string
	TrustBoundary                 string
	CommitLog                     string
	SpecPaths                     []string
	MatchedPrecedents             []memory.Precedent
	DiffManifest                  DiffManifest
	Architecture                  ArchitectureAnalysis
	PatchPath                     string
	BaseRef                       string
	RepoRoot                      string
	NetDiff                       string
	ShardIndex                    int
	TotalShards                   int
	ShardFiles                    []string
	ShardEffBytes                 int
	ShardTier                     int
	ShardTierKnown                bool
	ShardPack                     *ctxpack.Pack
	SpecDocsBlock                 string
	OmittedSpecDocs               []string
	SpecDocsComplete              bool
	SpecDocsBytes                 int
	SpecDocsOmitted               int
	SpecInlineDiff                string
	SpecDiffComplete              bool
	SpecDiffUnexpanded            []string
	SpecDeltaDiff                 string
	SpecDeltaUnexpanded           []string
	ArchPackedDiff                *diffpack.PackedDiff
	WaveManifest                  DiffManifest
	WaveChangedSymbols            []ctxpack.ChangedSymbol
	GlobalHeader                  string
	SnapshotFS                    fs.FS
	StandardsAuthorityBlock       string
	StandardsOmittedAuthorityDocs []string
	StandardsAuthorityPrepared    bool
	ArchGlobalSkeleton            string
	StaticDiagnostics             string
	StaticDiagnosticsDigest       string
	ArchAuthorityBlock            string
	ArchOmittedAuthorityDocs      []string
	ArchAuthorityCapsEff          int
	ArchSkeletonCapsEff           int
	ArchCrossShardR1              string
	ArchHubSummaries              []string
	ArchShardPath                 bool
	AbsorbedLenses                []string
	SecuritySignals               []string
}

// LensPromptInput carries the data required to render a tailored <cr_context> lens prompt.
type LensPromptInput struct {
	Lens      *lens.ResolvedLens
	Context   *RepoContextSummary
	AssetDirs []string
}

// DetectLinterConfigs scans repoRoot for recognized linter and formatter configuration files.
func DetectLinterConfigs(repoRoot string) []string {
	entries, err := os.ReadDir(filepath.Clean(repoRoot))
	if err != nil {
		return nil
	}

	found := make([]string, 0)
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		lower := strings.ToLower(name)
		if exactLinterConfigs[lower] ||
			strings.HasPrefix(lower, "eslint.config.") ||
			strings.HasPrefix(lower, ".eslintrc") ||
			strings.HasPrefix(lower, "prettier") ||
			strings.HasPrefix(lower, ".prettier") {
			found = append(found, name)
		}
	}
	slices.Sort(found)
	return found
}

// IsDependencyManifest reports whether relPath names a supported dependency manifest or lockfile.
func IsDependencyManifest(relPath string) bool {
	base := strings.ToLower(path.Base(normalizeRepoPath(relPath)))
	if exactDependencyManifests[base] {
		return true
	}
	return strings.HasPrefix(base, "requirements") && strings.HasSuffix(base, ".txt")
}

// HasCodeOrBuildChanges reports whether changedFiles contains any non-documentation
// source or build file warranting execution-based verification.
func HasCodeOrBuildChanges(changedFiles []string) bool {
	for _, raw := range changedFiles {
		norm := normalizeRepoPath(raw)
		if norm == "" {
			continue
		}
		lower := strings.ToLower(norm)
		if isDocFile(lower) && !IsDependencyManifest(norm) {
			continue
		}
		if strings.HasPrefix(lower, "license") || strings.HasPrefix(path.Base(lower), "license") {
			continue
		}
		return true
	}
	return false
}

// BuildProjectTrustBoundary extracts a concise project form and trust-boundary
// summary from README.md, docs/architecture-blueprint.md, and docs/adr/*.md.
func BuildProjectTrustBoundary(repoRoot string, docs *memory.CanonicalDocs) string {
	root := filepath.Clean(repoRoot)
	var corpus strings.Builder
	var docSources []string

	addDoc := func(rel string) {
		if rel == "" {
			return
		}
		data := readBoundedFile(filepath.Join(root, filepath.FromSlash(rel)), maxTrustDocBytes)
		if data == "" {
			return
		}
		docSources = append(docSources, rel)
		corpus.WriteString(data)
		corpus.WriteByte('\n')
	}

	if docs != nil {
		addDoc(docs.Readme)
		addDoc(docs.ArchitectureBlueprint)
		for i := 0; i < len(docs.ADRs) && i < 3; i++ {
			addDoc(docs.ADRs[i])
		}
	}

	lower := strings.ToLower(corpus.String())
	hasCmdDir := len(docSources) > 0 && dirExists(filepath.Join(root, "cmd"))

	isCLI := hasCmdDir || containsAny(lower, "cli", "command-line", "command line", "subcommand", "terminal")
	isWeb := containsAny(lower, "http server", "web service", "web server", "rest api", "graphql", "grpc", "multi-tenant", "public endpoint", "listenandserve")
	isLib := containsAny(lower, "library", "sdk", "reusable package")

	var form string
	switch {
	case isCLI && isWeb:
		form = "Hybrid CLI tool and network/API service (distinguish local developer CLI flags/paths from remotely exposed API inputs; only untrusted external/network inputs cross the remote trust boundary)."
	case isCLI:
		form = "Local CLI tool (developer-invoked command-line arguments, local config files, and local repo paths are trusted local inputs — do NOT falsely classify local CLI arguments as remote command injection or arbitrary remote file read unless an explicit untrusted remote boundary exists)."
	case isWeb:
		form = "Web/API network service (HTTP/RPC inputs, headers, payloads, and multi-tenant identifiers are untrusted attacker-controlled sources requiring validation and sanitization before reaching sensitive sinks)."
	case isLib:
		form = "Library / SDK (public exported function parameters may come from untrusted caller contexts; evaluate dataflow from exported boundaries to sensitive sinks)."
	default:
		form = "General software repository (evaluate actual attacker-controlled sources before flagging sensitive sinks; cite concrete source-to-sink reachability)."
	}

	var b strings.Builder
	b.WriteString("Project form: ")
	b.WriteString(form)
	if len(docSources) > 0 {
		b.WriteString("\nSources: ")
		b.WriteString(strings.Join(docSources, ", "))
	}
	if snippet := firstMeaningfulParagraph(corpus.String()); snippet != "" {
		b.WriteString("\nSummary: ")
		b.WriteString(snippet)
	}
	return b.String()
}

// BuildDiffManifest parses netDiff and changedFiles into a structured summary
// containing A/M/D/R status, line counts, focus_ranges (path:start-end), domain tags,
// and dependency manifest diff highlights.
func BuildDiffManifest(netDiff string, changedFiles []string) DiffManifest {
	parsed := parseDiffManifestFiles(netDiff)

	seen := make(map[string]bool, len(changedFiles)+len(parsed))
	entries := make([]DiffFileEntry, 0, len(changedFiles)+len(parsed))

	for _, raw := range changedFiles {
		norm := normalizeRepoPath(raw)
		if norm == "" || seen[norm] {
			continue
		}
		seen[norm] = true
		if entry, ok := parsed[norm]; ok {
			entries = append(entries, finalizeDiffEntry(entry))
			continue
		}
		entries = append(entries, finalizeDiffEntry(&rawDiffEntry{
			path:   norm,
			status: "M",
		}))
	}

	for norm, entry := range parsed {
		if seen[norm] {
			continue
		}
		seen[norm] = true
		entries = append(entries, finalizeDiffEntry(entry))
	}

	slices.SortFunc(entries, func(a, b DiffFileEntry) int {
		return strings.Compare(a.Path, b.Path)
	})

	var allFocus []string
	var depChanges []string
	var allDomains []string
	domainSeen := make(map[string]bool)

	for i := range entries {
		e := &entries[i]
		allFocus = append(allFocus, e.FocusRanges...)
		if IsDependencyManifest(e.Path) {
			depChanges = append(depChanges, e.Path)
		}
		for _, d := range e.Domains {
			if !domainSeen[d] {
				domainSeen[d] = true
				allDomains = append(allDomains, d)
			}
		}
	}
	slices.Sort(allDomains)

	return DiffManifest{
		Files:       entries,
		FocusRanges: allFocus,
		DepChanges:  depChanges,
		DepSummary:  extractDependencyHighlights(netDiff, depChanges),
		Domains:     allDomains,
	}
}

// BuildLensPrompt wraps lens SkillContent in a non-interactive read-only
// <cr_context> envelope tailored to the specific Review Lens.
func BuildLensPrompt(in *LensPromptInput) string {
	if in == nil || in.Lens == nil {
		return ""
	}
	var b strings.Builder
	if in.Lens.ID == lensIDArchitecture {
		writeArchitectureLensPrompt(&b, in)
		return b.String()
	}
	writeRegularLensPrompt(&b, in)
	return b.String()
}

func writeArchitectureLensPrompt(b *strings.Builder, in *LensPromptInput) {
	ctx := in.Context
	caps := archInlineCapsForModel(in.Lens.Model)
	var archPacked diffpack.PackedDiff
	var skeleton, authBlock string
	var omittedAuthDocs []string
	if ctx != nil {
		if ctx.ArchPackedDiff != nil {
			archPacked = *ctx.ArchPackedDiff
		} else {
			archPacked = BuildArchitectureDiffPackForModel(ctx, in.Lens.Model)
		}
		skeleton = archGlobalSkeletonForPrompt(ctx, caps)
		authBlock, omittedAuthDocs = archAuthorityForContext(ctx, caps)
	} else {
		skeleton = buildArchGlobalSkeleton(nil, caps, nil, nil)
	}
	authComplete := len(omittedAuthDocs) == 0
	specAbsorbedComplete := true
	if ctx != nil {
		if slices.Contains(in.Lens.AbsorbedLenses, lensIDSpec) || slices.Contains(ctx.AbsorbedLenses, lensIDSpec) {
			specAbsorbedComplete = ctx.SpecDocsComplete
		}
	}
	zeroTool := in.Lens.ZeroTool || (ctx != nil && !ctx.ArchShardPath && archPacked.Complete && len(archPacked.Omitted) == 0 && authComplete && specAbsorbedComplete && ctx.TotalShards <= 1)

	b.WriteString("<cr_context>\n")
	// Layer 1 + Layer 2: byte-identical shared prefix before snapshot/staging
	// paths, shard index, and shard-specific payload.
	b.WriteString(skeleton)
	if !strings.HasSuffix(skeleton, "\n") {
		b.WriteByte('\n')
	}
	if authBlock != "" {
		b.WriteString(authBlock)
		if !strings.HasSuffix(authBlock, "\n") {
			b.WriteByte('\n')
		}
	} else {
		b.WriteString("<cr_authority_docs>\n</cr_authority_docs>\n")
	}
	if len(omittedAuthDocs) > 0 {
		writeStringList(b, "omitted_authority_docs", omittedAuthDocs)
	}
	writeContextPathLines(b, ctx)
	_, _ = fmt.Fprintf(b, "lens_id: %s\n", in.Lens.ID)
	if in.Lens.AxisFocus != "" {
		_, _ = fmt.Fprintf(b, "axis_focus: %s\n", in.Lens.AxisFocus)
	}
	writeLensSkillDirs(b, in.Lens)
	WriteStringList(b, "asset_dirs", in.AssetDirs)

	b.WriteString("\n[NON-INTERACTIVE HEADLESS CONSTRAINTS]\n")
	writeCommonConstraintBullets(b)
	writeArchTurnBudget(b, zeroTool)
	writeOutputMarkdownConstraint(b)
	writeArchitectureOutputContract(b)
	writeLensSpecificLocks(b, in.Lens)

	if ctx != nil {
		writeTailoredKnowledgePack(b, in.Lens, ctx)
		if ctx.StaticDiagnostics != "" {
			b.WriteString("\n")
			b.WriteString(strings.TrimSpace(ctx.StaticDiagnostics))
			b.WriteByte('\n')
		}
		writeShardScopeContext(b, ctx.ShardIndex, ctx.TotalShards, ctx.ShardFiles)
		writeArchShardPayload(b, ctx, &archPacked, omittedAuthDocs, caps)
	}
	b.WriteString("</cr_context>\n")
	writePromptInstructions(b, in.Lens)
	writeExecutionOverride(b, in.Lens, ctx, true, zeroTool, nil, false, false, false)
}

//nolint:gocognit,nestif // prompt assembly keeps XML sections in contract order
func writeRegularLensPrompt(b *strings.Builder, in *LensPromptInput) {
	ctx := in.Context
	isSpec := in.Lens.ID == lensIDSpec
	var pack *ctxpack.Pack
	if !isSpec {
		pack = shardPackForPrompt(ctx, in.Lens)
	}

	b.WriteString("<cr_context>\n")
	if !isSpec {
		b.WriteString(globalHeaderForPrompt(ctx))
		if ctx != nil {
			if ctx.ArchGlobalSkeleton != "" {
				b.WriteString(ctx.ArchGlobalSkeleton)
				if !strings.HasSuffix(ctx.ArchGlobalSkeleton, "\n") {
					b.WriteByte('\n')
				}
			}
			if ctx.ArchAuthorityBlock != "" {
				b.WriteString(ctx.ArchAuthorityBlock)
				if !strings.HasSuffix(ctx.ArchAuthorityBlock, "\n") {
					b.WriteByte('\n')
				}
			}
		}
	}
	writeContextPathLines(b, ctx)
	if isSpec {
		b.WriteString("\n[NON-INTERACTIVE HEADLESS CONSTRAINTS]\n")
		writeCommonConstraintBullets(b)
		writeOutputMarkdownConstraint(b)
	}
	if ctx != nil {
		writeShardScopeContext(b, ctx.ShardIndex, ctx.TotalShards, ctx.ShardFiles)
		writeDiffManifest(b, &ctx.DiffManifest)
	}
	if !isSpec {
		writeShardContextPack(b, pack)
	}

	_, _ = fmt.Fprintf(b, "lens_id: %s\n", in.Lens.ID)
	if in.Lens.AxisFocus != "" {
		_, _ = fmt.Fprintf(b, "axis_focus: %s\n", in.Lens.AxisFocus)
	}
	writeLensSkillDirs(b, in.Lens)
	WriteStringList(b, "asset_dirs", in.AssetDirs)
	writeLensSpecificLocks(b, in.Lens)
	if isSpec {
		writeSpecTurnBudget(b, specPromptComplete(ctx), specPromptDocsOnly(ctx))
	} else {
		writeShardPackTurnBudget(b, pack)
	}
	if ctx != nil {
		writeTailoredKnowledgePack(b, in.Lens, ctx)
		if slices.Contains(in.Lens.AbsorbedLenses, lensIDArchitecture) {
			writeAbsorbedArchitecturePayload(b, in.Lens, ctx)
		}
		if ctx.StaticDiagnostics != "" && (in.Lens.HeavyHost || in.Lens.ID == lensIDCorrectness || slices.Contains(in.Lens.AbsorbedLenses, lensIDArchitecture)) {
			b.WriteString("\n")
			b.WriteString(strings.TrimSpace(ctx.StaticDiagnostics))
			b.WriteByte('\n')
		}
	}
	b.WriteString("</cr_context>\n")
	writePromptInstructions(b, in.Lens)
	writeExecutionOverride(b, in.Lens, ctx, false, false, pack, isSpec, specPromptComplete(ctx), specPromptDocsOnly(ctx))
}

func globalHeaderForPrompt(ctx *RepoContextSummary) string {
	if ctx == nil {
		return buildGlobalHeader(nil, nil)
	}
	if ctx.GlobalHeader != "" {
		return ctx.GlobalHeader
	}
	manifest := ctx.WaveManifest
	if len(manifest.Files) == 0 && len(ctx.DiffManifest.Files) > 0 {
		manifest = ctx.DiffManifest
	}
	return buildGlobalHeader(&manifest, ctx.WaveChangedSymbols)
}

func shardPackForPrompt(ctx *RepoContextSummary, l *lens.ResolvedLens) *ctxpack.Pack {
	if ctx == nil {
		return nil
	}
	if ctx.ShardPack != nil {
		return ctx.ShardPack
	}
	budget := PackingProfileForModel(l.Model).HardBytes
	pack := ctxpack.Compile(nil, ctx.NetDiff, budget)
	return &pack
}

func writeShardContextPack(b *strings.Builder, pack *ctxpack.Pack) {
	if pack == nil {
		return
	}
	b.WriteByte('\n')
	b.WriteString(strings.TrimSpace(pack.Body))
	b.WriteByte('\n')
}

func writeShardPackTurnBudget(b *strings.Builder, pack *ctxpack.Pack) {
	if pack != nil && pack.Complete {
		b.WriteString("- HARD TURN BUDGET: " + promptContextComplete + "\n")
		return
	}
	b.WriteString("- HARD TURN BUDGET: " + promptContextIncomplete + "\n")
}

func writeSpecTurnBudget(b *strings.Builder, complete, docsOnly bool) {
	if complete {
		b.WriteString("- HARD TURN BUDGET: " + promptContextComplete + "\n")
		return
	}
	if docsOnly {
		b.WriteString("- HARD TURN BUDGET: " + promptSpecDocsOnly + "\n")
		return
	}
	b.WriteString("- HARD TURN BUDGET: " + promptSpecIncomplete + "\n")
}

func writeContextPathLines(b *strings.Builder, ctx *RepoContextSummary) {
	if ctx == nil {
		return
	}
	if ctx.BaseRef != "" {
		_, _ = fmt.Fprintf(b, "base_ref: %s\n", ctx.BaseRef)
	}
	if ctx.PatchPath != "" {
		_, _ = fmt.Fprintf(b, "snapshot_patch_path: %s\n", ctx.PatchPath)
	}
}

func writeCommonConstraintBullets(b *strings.Builder) {
	b.WriteString("- Automated headless review: do NOT ask the user questions or wait for confirmation.\n")
	b.WriteString("- Read-only workspace: do NOT edit, create, delete, or stage any files in the real repository.\n")
	b.WriteString("- Single-process execution: do NOT spawn nested subagents or multi-model broadcasts.\n")
	b.WriteString("- Use the provided snapshot patch (includes untracked files) and <cr_diff_manifest>; do NOT call private wrapper scripts or run raw git diff.\n")
}

func writeOutputMarkdownConstraint(b *strings.Builder) {
	b.WriteString("- Output free-form Markdown findings with exact file paths, line numbers, and concrete source evidence. Do NOT wrap output in JSON.\n")
}

func writeLensSkillDirs(b *strings.Builder, l *lens.ResolvedLens) {
	if len(l.Command) > 0 && l.ExternalDir != "" {
		_, _ = fmt.Fprintf(b, "skill_dir: %s\n", l.ExternalDir)
		if len(l.CompanionDirs) > 0 {
			_, _ = fmt.Fprintf(b, "companion_dirs: %s\n", strings.Join(l.CompanionDirs, ", "))
		}
	}
}

func writeLensSpecificLocks(b *strings.Builder, l *lens.ResolvedLens) {
	if l.AxisFocus != "" {
		_, _ = fmt.Fprintf(b, "- AXIS FOCUS LOCK: review ONLY the %q axis. Ignore findings belonging to other axes.\n", l.AxisFocus)
	}
	if l.ID == lensIDSimplification {
		b.WriteString("- SIMPLIFICATION MODE LOCK: pragmatic 'full' review mode. Do NOT question whether already-specified business requirements should exist, and do NOT suggest removing trust-boundary validation, error handling, security checks, or accessibility safeguards ('Lazy, Not Sloppy').\n")
	}
}

func writePromptInstructions(b *strings.Builder, l *lens.ResolvedLens) {
	if strings.TrimSpace(l.SkillContent) != "" {
		b.WriteString("\n<cr_lens_instructions>\n")
		b.WriteString(strings.TrimSpace(l.SkillContent))
		b.WriteString("\n</cr_lens_instructions>\n")
	}
	WriteCompanionPrinciples(b, l.CompanionSkills)
	writeCandidateOutputContract(b, l)
}

func writeExecutionOverride(b *strings.Builder, l *lens.ResolvedLens, ctx *RepoContextSummary, isArch, archZeroTool bool, pack *ctxpack.Pack, isSpec, specComplete, specDocsOnly bool) {
	isSimplification := l != nil && l.ID == lensIDSimplification
	isStandards := l != nil && l.ID == lensIDStandards
	disableToolsLocked := shouldDisableSkillLensTools(l, ctx)
	b.WriteString("\n<cr_execution_override>\n")
	b.WriteString("- Headless read-only single-process review: do NOT call interactive user-prompt tools (ask_question, AskUserQuestion).\n")
	b.WriteString("- Do NOT spawn nested subagents or workflows (invoke_subagent, define_subagent, run_workflow).\n")
	b.WriteString("- Do NOT call exit_plan_mode or enter_plan_mode; deliver your complete Markdown review directly in this turn.\n")
	b.WriteString("- Do NOT edit, create, delete, or stage any files in the reviewed repository.\n")
	if isSimplification {
		b.WriteString("- SIMPLIFICATION RESPONSIBILITY BOUNDARY: Requirement conformance and `Out of Scope` are exclusively owned by the dedicated `spec` Review Lens; do NOT call tools to read any `Spec` document. Single-implementation interfaces or abstractions may be reported as `advisory` ONLY when no in-package test double exists and there is no cross-package contract role.\n")
	}
	if isStandards {
		b.WriteString("- STANDARDS RESPONSIBILITY BOUNDARY: Generic code smells and code simplification are exclusively owned by the `simplification` Review Lens; do NOT report generic Fowler smells or simplification suggestions here. Do NOT raise retroactive blocking findings against archived or superseded historical `Spec` documents; audit only documented repository standards and active `rule` Precedents.\n")
	}
	switch {
	case isArch:
		writeArchTurnBudget(b, archZeroTool)
	case isSpec:
		writeSpecTurnBudget(b, specComplete, specDocsOnly)
	case l != nil && l.HeavyHost && !disableToolsLocked:
		b.WriteString("- HARD TURN BUDGET (CRITICAL): DisableTools=false, MaxTurns=10. The primary diff and R0/R1 context are pre-inlined; use parallel Read/Grep/Glob ONLY for 2–3 hop unmodified caller chains, cross-file state asymmetry, and <cr_unexpanded> pointers. Do NOT re-read inlined files or diff.\n")
	case pack != nil && disableToolsLocked && !pack.Complete:
		b.WriteString("- HARD TURN BUDGET: " + promptContextZeroToolLocked + "\n")
	case pack != nil:
		writeShardPackTurnBudget(b, pack)
	default:
		if disableToolsLocked {
			b.WriteString("- HARD TURN BUDGET: " + promptContextZeroToolLocked + "\n")
		} else {
			writeDefaultLensTurnBudget(b, false)
		}
	}
	if zeroToolComplete(isArch, archZeroTool, isSpec, specComplete, pack) && (l == nil || !l.HeavyHost || disableToolsLocked) {
		b.WriteString(promptNegativeStopContract)
	}
	b.WriteString("- Output your review directly as free-form Markdown in your final message.\n")
	b.WriteString("</cr_execution_override>\n")
}

func zeroToolComplete(isArch, archZeroTool, isSpec, specComplete bool, pack *ctxpack.Pack) bool {
	if isArch && archZeroTool {
		return true
	}
	if isSpec && specComplete {
		return true
	}
	return pack != nil && pack.Complete
}

// WriteOptionalBlock appends a trimmed non-empty pre-formatted XML/Markdown block.
func WriteOptionalBlock(b *strings.Builder, block string) {
	if trimmed := strings.TrimSpace(block); trimmed != "" {
		b.WriteByte('\n')
		b.WriteString(trimmed)
		b.WriteByte('\n')
	}
}

func writeShardScopeContext(b *strings.Builder, shardIndex, totalShards int, shardFiles []string) {
	if totalShards <= 1 || len(shardFiles) == 0 {
		return
	}
	b.WriteString("\n<cr_shard_scope>\n")
	_, _ = fmt.Fprintf(b, "shard: %d/%d\n", shardIndex, totalShards)
	WriteStringList(b, "shard_files", shardFiles)
	b.WriteString("rule: Report findings ONLY for incremental changes inside shard_files. You may inspect callers across the full read-only workspace; anchor cross-package breakage on the breaking line in shard_files and cite affected callers in evidence.\n")
	b.WriteString("</cr_shard_scope>\n")
}

func writeDiffManifest(b *strings.Builder, m *DiffManifest) {
	var local strings.Builder
	local.WriteString("\n<cr_diff_manifest>\n")
	if len(m.Domains) > 0 {
		_, _ = fmt.Fprintf(&local, "domains: %s\n", strings.Join(m.Domains, ", "))
	}
	const closing = "</cr_diff_manifest>\n"
	for i := range m.Files {
		f := &m.Files[i]
		domainStr := strings.Join(f.Domains, ",")
		if domainStr == "" {
			domainStr = "general"
		}
		line := fmt.Sprintf("- [%s] %s (+%d/-%d) domains=[%s]",
			f.Status, f.Path, f.AddedLines, f.DeletedLines, domainStr)
		if len(f.FocusRanges) > 0 {
			line += fmt.Sprintf(" ranges=[%s]", strings.Join(f.FocusRanges, ", "))
		}
		if diffpack.EffectivePromptBytes(local.String()+line+"\n"+closing) > 4*1024 {
			break
		}
		local.WriteString(line)
		local.WriteByte('\n')
	}
	local.WriteString(closing)
	if diffpack.EffectivePromptBytes(local.String()) > 4*1024 {
		return
	}
	b.WriteString(local.String())
}

//nolint:gocognit,gocyclo // deterministic per-lens knowledge pack switch
func writeTailoredKnowledgePack(b *strings.Builder, l *lens.ResolvedLens, ctx *RepoContextSummary) {
	b.WriteString("\n<cr_knowledge_pack>\n")
	switch l.ID {
	case lensIDSpec:
		writeSpecDocsAndDiff(b, ctx)
		writeCommitLogSection(b, ctx.CommitLog)
		b.WriteString("rule: Cite verbatim spec excerpts for every gap, semantic mismatch, or out-of-scope addition.\n")

	case "standards":
		writeStringList(b, "canonical_docs", ctx.CanonicalDocs.All())
		writeStringList(b, "linter_configs", ctx.LinterConfigs)
		authBlock, omittedAuthDocs := standardsAuthorityForContext(ctx)
		if authBlock != "" {
			if !strings.HasSuffix(authBlock, "\n") {
				authBlock += "\n"
			}
			b.WriteString(authBlock)
			if len(omittedAuthDocs) > 0 {
				writeStringList(b, "omitted_authority_docs", omittedAuthDocs)
			}
			b.WriteString("rule: All documents inside <cr_authority_docs> are already inlined in full; do NOT call Read to re-read any document already present in <cr_authority_docs> or <cr_shard_context>.\n")
		}
		b.WriteString("rule: Repository canonical docs and active Precedents override generic baselines. Skip style/formatting issues enforced by the listed linter_configs.\n")
		writePrecedentsSection(b, ctx.MatchedPrecedents, "")
		writePrecedentGuidanceRules(b, ctx.MatchedPrecedents, true, true)

	case lensIDArchitecture:
		signals := ctx.Architecture.Signals
		if len(signals) == 0 {
			signals = []string{archExplicitConfigFallback}
		}
		writeStringList(b, "architecture_signals", signals)
		writeStringList(b, "unchanged_adrs", ctx.Architecture.UnchangedADRs)
		writeStringList(b, "modified_design_docs", ctx.Architecture.ModifiedDesignDocs)
		writeStringList(b, "canonical_docs", ctx.Architecture.UnchangedCanonicalDocs)
		if len(ctx.SpecPaths) > 0 {
			writeStringList(b, "spec_paths", ctx.SpecPaths)
		}
		writeStringList(b, "package_imports", ctx.Architecture.PackageImports)
		if ctx.TrustBoundary != "" {
			b.WriteString("project_trust_boundary:\n")
			b.WriteString(ctx.TrustBoundary)
			b.WriteByte('\n')
		}
		writeCommitLogSection(b, ctx.CommitLog)
		writeDepHighlights(b, &ctx.DiffManifest)
		writePrecedentsSection(b, ctx.MatchedPrecedents, "")
		b.WriteString("rule: unchanged_adrs, canonical_docs, and active Precedents are binding authority. modified_design_docs are subjects under audit and MUST NOT self-exempt broken invariants or falsified [P1..P4] flaws.\n")
		if len(ctx.Architecture.UnchangedADRs) > 0 {
			b.WriteString("rule: Unchanged ADR trade-off immunity: an unchanged ADR that explicitly chooses a trade-off within its stated envelope is binding authority; do NOT report inherent downsides of that declared trade-off as findings.\n")
		}
		writePrecedentGuidanceRules(b, ctx.MatchedPrecedents, true, true)
		if slices.Contains(l.AbsorbedLenses, lensIDSpec) {
			writeSpecDocsOnly(b, ctx)
			b.WriteString("rule: Cite verbatim spec excerpts for every gap, semantic mismatch, or out-of-scope addition.\n")
		}

	case "correctness":
		writeCommitLogSection(b, ctx.CommitLog)
		writePrecedentsSection(b, ctx.MatchedPrecedents, protocol.PrecedentKindRule)
		writePrecedentGuidanceRules(b, ctx.MatchedPrecedents, false, true)
		b.WriteString("note: This SKILL.md compiles the complete checklist rules; execute Pass 1, Pass 2, Severity Calibration, and Pre-clean checks directly without calling Read on checklist.md, and bound any tool inspection on incomplete packs strictly to shard_files, inlined R0/R1 callers, and <cr_unexpanded> items.\n")
		for _, dim := range l.AbsorbedLenses {
			switch dim {
			case lensIDSecurity:
				writeBoundedTextSection(b, "project_trust_boundary", ctx.TrustBoundary, 1024)
				writeBoundedStringList(b, "sensitive_files", filterSensitiveFiles(ctx.DiffManifest.Files))
				writeBoundedStringList(b, "security_signals", ctx.SecuritySignals)
				writeSecurityDomainChecklist(b, ctx.SecuritySignals)
				writeDepHighlights(b, &ctx.DiffManifest)
				writePrecedentsSection(b, ctx.MatchedPrecedents, protocol.PrecedentKindExemption)
				writePrecedentGuidanceRules(b, ctx.MatchedPrecedents, true, false)
				b.WriteString("rule: Report blocking findings only with a concrete Untrusted Source -> unescaped -> Sensitive Sink reachable dataflow or hardcoded secret.\n")
			case lensIDArchitecture:
				signals := ctx.Architecture.Signals
				if len(signals) == 0 {
					signals = []string{archExplicitConfigFallback}
				}
				writeBoundedStringList(b, "architecture_signals", signals)
				writeBoundedStringList(b, "unchanged_adrs", ctx.Architecture.UnchangedADRs)
				writeBoundedStringList(b, "modified_design_docs", ctx.Architecture.ModifiedDesignDocs)
				writeBoundedStringList(b, "canonical_docs", ctx.Architecture.UnchangedCanonicalDocs)
				if len(ctx.SpecPaths) > 0 {
					writeBoundedStringList(b, "spec_paths", ctx.SpecPaths)
				}
				writeBoundedTextSection(b, "project_trust_boundary", ctx.TrustBoundary, 1024)
				writeDepHighlights(b, &ctx.DiffManifest)
				writePrecedentsSection(b, ctx.MatchedPrecedents, "")
				writePrecedentGuidanceRules(b, ctx.MatchedPrecedents, true, true)
				b.WriteString("rule: unchanged_adrs, canonical_docs, and active Precedents are binding authority. modified_design_docs are subjects under audit and MUST NOT self-exempt broken invariants or falsified [P1..P4] flaws.\n")
				if len(ctx.Architecture.UnchangedADRs) > 0 {
					b.WriteString("rule: Unchanged ADR trade-off immunity: an unchanged ADR that explicitly chooses a trade-off within its stated envelope is binding authority; do NOT report inherent downsides of that declared trade-off as findings.\n")
				}
			case lensIDSpec:
				writeSpecDocsOnly(b, ctx)
				b.WriteString("rule: Cite verbatim spec excerpts for every gap, semantic mismatch, or out-of-scope addition.\n")
			}
		}

	case "simplification":
		writeStringList(b, "focus_ranges", ctx.DiffManifest.FocusRanges)
		writeStringList(b, "canonical_docs", ctx.CanonicalDocs.All())
		writeDepHighlights(b, &ctx.DiffManifest)
		b.WriteString("note: Companion ponytail principles (when present) are mounted read-only via --add-dir.\n")

	case "security":
		if ctx.TrustBoundary != "" {
			b.WriteString("project_trust_boundary:\n")
			b.WriteString(ctx.TrustBoundary)
			b.WriteByte('\n')
		}
		sensitiveFiles := filterSensitiveFiles(ctx.DiffManifest.Files)
		writeStringList(b, "sensitive_files", sensitiveFiles)
		writeDepHighlights(b, &ctx.DiffManifest)
		writePrecedentsSection(b, ctx.MatchedPrecedents, protocol.PrecedentKindExemption)
		writePrecedentGuidanceRules(b, ctx.MatchedPrecedents, true, false)
		b.WriteString("rule: Report blocking findings only with a concrete Untrusted Source -> unescaped -> Sensitive Sink reachable dataflow or hardcoded secret.\n")
		b.WriteString("note: Security references/ directory (when present) is mounted read-only via --add-dir.\n")

	case lensIDVerification:
		writeStringList(b, "canonical_docs", ctx.CanonicalDocs.All())
		if len(ctx.SpecPaths) > 0 {
			writeStringList(b, "spec_paths", ctx.SpecPaths)
		}
		writePrecedentsSection(b, ctx.MatchedPrecedents, protocol.PrecedentKindRule)
		writePrecedentGuidanceRules(b, ctx.MatchedPrecedents, false, true)

	default:
		writeStringList(b, "canonical_docs", ctx.CanonicalDocs.All())
		writeCommitLogSection(b, ctx.CommitLog)
		writePrecedentsSection(b, ctx.MatchedPrecedents, "")
		writePrecedentGuidanceRules(b, ctx.MatchedPrecedents, true, true)
	}
	b.WriteString("</cr_knowledge_pack>\n")
}

func writeSecurityDomainChecklist(b *strings.Builder, domains []string) {
	if len(domains) == 0 {
		return
	}
	summaries := map[string]string{
		string(SecurityDomainAuthSession):             "auth_session: verify session fixation, missing/weak authentication, credential comparison, logout state, and privilege checks on every protected path.",
		string(SecurityDomainWebHTTPHeadersCORS):      "web_http_headers_cors: verify CORS origins/credentials, CSRF protection, framing/CSP headers, and open-redirect handling.",
		string(SecurityDomainInjectionSQLExec):        "injection_sql_exec: verify untrusted input reaches SQL/shell/template/eval sinks only through parameterization or strict escaping.",
		string(SecurityDomainFilesystemPathTraversal): "filesystem_path_traversal: verify user-controlled paths are normalized and confined to an allowed root before filesystem access.",
		string(SecurityDomainTLSCryptoSecrets):        "tls_crypto_secrets: verify TLS verification, approved crypto primitives, secret redaction, and no hardcoded credentials.",
		string(SecurityDomainDependencySupplyChainCI): "dependency_supply_chain_ci: verify dependency pins, install hooks, workflow permissions, and untrusted pull_request_target checkout safety.",
	}
	written := 0
	b.WriteString("security_checklist:\n")
	for _, domain := range domains {
		entry, ok := summaries[domain]
		if !ok {
			continue
		}
		if diffpack.EffectivePromptBytes(entry) > 1536 {
			entry, _ = diffpack.CutDualCapLineAndUTF8Safe(entry, 1536, 4096)
		}
		if written+diffpack.EffectivePromptBytes(entry)+1 > 6*1024 {
			break
		}
		written += diffpack.EffectivePromptBytes(entry) + 1
		b.WriteString("  - ")
		b.WriteString(entry)
		b.WriteByte('\n')
	}
}

func hasPrecedentOfKind(precedents []memory.Precedent, kind protocol.PrecedentKind) bool {
	for i := range precedents {
		if precedents[i].Kind == kind {
			return true
		}
	}
	return false
}

func writePrecedentGuidanceRules(b *strings.Builder, precedents []memory.Precedent, emitExemption, emitRule bool) {
	if emitExemption && hasPrecedentOfKind(precedents, protocol.PrecedentKindExemption) {
		b.WriteString("rule: Exemption auditability: active kind=exemption precedents are arbitrated and logged by Lead Reviewer — do NOT silently omit a candidate solely because an exemption precedent matches; still emit the candidate bullet (citing Rule: Precedent <id>) so Lead Reviewer can verify scope/body alignment and record suppressed_by_precedent.\n")
	}
	if emitRule && hasPrecedentOfKind(precedents, protocol.PrecedentKindRule) {
		b.WriteString("rule: Rule precedent operational scope: enforce a kind=rule precedent ONLY on functions/types that directly perform the regulated operation (e.g., batch/memory caps on batch accumulators or writers taking item collections, never on stateless SQL/string formatters; process-group flags on command-spawn sites). Never raise speculative rule-precedent findings on unrelated helpers merely sharing the directory glob.\n")
	}
}

// WriteCompanionPrinciples renders mandatory companion principle SKILL.md bodies
// directly into a lens prompt so models receive them with zero extra read turns.
func WriteCompanionPrinciples(b *strings.Builder, skills []lens.CompanionSkill) {
	if len(skills) == 0 {
		return
	}
	var written bool
	for i := range skills {
		body := strings.TrimSpace(skills[i].Content)
		if body == "" {
			continue
		}
		if !written {
			b.WriteString("\n<cr_companion_principles>\n")
			written = true
		}
		_, _ = fmt.Fprintf(b, "<companion_skill name=%q>\n%s\n</companion_skill>\n", skills[i].Name, body)
	}
	if written {
		b.WriteString("</cr_companion_principles>\n")
	}
}

// WriteStringList renders a YAML-style key/list block when items is non-empty.
func WriteStringList(b *strings.Builder, key string, items []string) {
	if len(items) == 0 {
		return
	}
	_, _ = fmt.Fprintf(b, "%s:\n", key)
	for _, item := range items {
		_, _ = fmt.Fprintf(b, "  - %s\n", item)
	}
}

func writeStringList(b *strings.Builder, key string, items []string) {
	WriteStringList(b, key, items)
}

func writeBoundedStringList(b *strings.Builder, key string, items []string) {
	if len(items) == 0 {
		return
	}
	var local strings.Builder
	local.WriteString(key)
	local.WriteString(":\n")
	for _, item := range items {
		trial := local.String() + "  - " + item + "\n"
		if diffpack.EffectivePromptBytes(trial) > 2*1024 {
			break
		}
		local.WriteString("  - ")
		local.WriteString(item)
		local.WriteByte('\n')
	}
	b.WriteString(local.String())
}

func writeBoundedTextSection(b *strings.Builder, header, body string, maxEff int) {
	if strings.TrimSpace(body) == "" {
		return
	}
	var local strings.Builder
	local.WriteString(header)
	local.WriteString(":\n")
	local.WriteString(strings.TrimSpace(body))
	local.WriteByte('\n')
	prefix, _ := diffpack.CutDualCapLineAndUTF8Safe(local.String(), maxEff, maxEff*2)
	if strings.TrimSpace(prefix) == "" {
		return
	}
	b.WriteString(prefix)
	if !strings.HasSuffix(prefix, "\n") {
		b.WriteByte('\n')
	}
}

func writeCommitLogSection(b *strings.Builder, commitLog string) {
	if strings.TrimSpace(commitLog) == "" {
		return
	}
	writeBoundedTextSection(b, "commit_log", commitLog, 2*1024)
}

func writeDepHighlights(b *strings.Builder, m *DiffManifest) {
	if len(m.DepChanges) == 0 {
		return
	}
	writeBoundedStringList(b, "dependency_manifest_changes", m.DepChanges)
	if strings.TrimSpace(m.DepSummary) != "" {
		writeBoundedTextSection(b, "dependency_diff_highlights", m.DepSummary, 2*1024)
	}
}

func writePrecedentsSection(b *strings.Builder, precedents []memory.Precedent, filterKind protocol.PrecedentKind) {
	var selected []memory.Precedent
	for i := range precedents {
		if filterKind == "" || precedents[i].Kind == filterKind {
			selected = append(selected, precedents[i])
		}
	}
	if len(selected) == 0 {
		return
	}
	var local strings.Builder
	local.WriteString("matched_precedents:\n")
	for i := range selected {
		p := &selected[i]
		_, _ = fmt.Fprintf(&local, "  - id: %s | kind: %s | scope: [%s]\n",
			p.ID, p.Kind, strings.Join(p.Scope, ", "))
		if p.Body != "" {
			for line := range strings.SplitSeq(p.Body, "\n") {
				_, _ = fmt.Fprintf(&local, "    %s\n", line)
			}
		}
		if diffpack.EffectivePromptBytes(local.String()) > 2*1024 {
			break
		}
	}
	prefix, _ := diffpack.CutDualCapLineAndUTF8Safe(local.String(), 2*1024, 4*1024)
	b.WriteString(prefix)
	if prefix != "" && !strings.HasSuffix(prefix, "\n") {
		b.WriteByte('\n')
	}
}

func filterSensitiveFiles(files []DiffFileEntry) []string {
	var out []string
	for i := range files {
		f := &files[i]
		if slices.Contains(f.Domains, "auth") ||
			slices.Contains(f.Domains, "sql") ||
			slices.Contains(f.Domains, "deps") ||
			strings.Contains(strings.ToLower(f.Path), "/api/") ||
			strings.HasPrefix(strings.ToLower(f.Path), "api/") {
			out = append(out, f.Path)
		}
	}
	return out
}

type lineInterval struct {
	start int
	end   int
}

type rawDiffEntry struct {
	path    string
	oldPath string
	status  string
	added   int
	deleted int
	ranges  []lineInterval
}

func parseDiffManifestFiles(netDiff string) map[string]*rawDiffEntry {
	result := make(map[string]*rawDiffEntry)
	state := manifestParserState{result: result}

	for line := range strings.SplitSeq(netDiff, "\n") {
		state.consumeLine(line)
	}
	state.finalizeHunk()
	return result
}

type manifestParserState struct {
	result            map[string]*rawDiffEntry
	current           *rawDiffEntry
	pendingRenameFrom string
	inHunk            bool
	newLine           int
	hunkAdded         bool
	hunkDeleted       bool
}

func (s *manifestParserState) finalizeHunk() {
	if s.inHunk && s.current != nil && s.hunkDeleted && !s.hunkAdded {
		pos := max(1, s.newLine)
		s.current.ranges = append(s.current.ranges, lineInterval{start: pos, end: pos})
	}
	s.inHunk = false
	s.hunkAdded = false
	s.hunkDeleted = false
}

func (s *manifestParserState) consumeLine(line string) {
	switch {
	case strings.HasPrefix(line, "diff --git "):
		s.finalizeHunk()
		oldPath, newPath := diffpack.ParseGitDiffPaths(line)
		s.current = nil
		s.pendingRenameFrom = ""
		target := newPath
		if target == "" {
			target = oldPath
		}
		if target != "" {
			s.current = ensureRawEntry(s.result, target)
			if oldPath != "" && newPath != "" && oldPath != newPath {
				s.current.oldPath = oldPath
			}
		}
	case strings.HasPrefix(line, "new file mode "):
		if s.current != nil {
			s.current.status = "A"
		}
	case strings.HasPrefix(line, "deleted file mode "):
		if s.current != nil {
			s.current.status = "D"
		}
	case strings.HasPrefix(line, "rename from "):
		s.pendingRenameFrom = normalizeRepoPath(strings.TrimPrefix(line, "rename from "))
	case strings.HasPrefix(line, "rename to "):
		s.handleRenameTo(strings.TrimPrefix(line, "rename to "))
	case strings.HasPrefix(line, "+++ "):
		s.handlePlusHeader(strings.TrimPrefix(line, "+++ "))
	case strings.HasPrefix(line, "@@ "):
		s.finalizeHunk()
		if start, ok := parseUnifiedHunkStart(line); ok {
			s.inHunk = true
			s.newLine = start
		}
	case s.inHunk && s.current != nil:
		s.newLine, s.hunkAdded, s.hunkDeleted = applyManifestHunkLine(line, s.current, s.newLine, s.hunkAdded, s.hunkDeleted)
	}
}

func (s *manifestParserState) handleRenameTo(raw string) {
	target := normalizeRepoPath(raw)
	if target == "" {
		return
	}
	old := s.pendingRenameFrom
	if old == "" && s.current != nil {
		if s.current.oldPath != "" {
			old = s.current.oldPath
		} else if s.current.path != target {
			old = s.current.path
		}
	}
	if s.current != nil && s.current.path != target {
		delete(s.result, s.current.path)
	}
	s.current = ensureRawEntry(s.result, target)
	s.current.status = "R"
	if old != "" && old != target {
		s.current.oldPath = old
	}
	s.pendingRenameFrom = ""
}

func (s *manifestParserState) handlePlusHeader(raw string) {
	p := strings.TrimSpace(raw)
	if len(p) >= 2 && p[0] == '"' && p[len(p)-1] == '"' {
		if unq, err := strconv.Unquote(p); err == nil {
			p = unq
		}
	}
	if p == devNullPath {
		return
	}
	if norm := normalizeRepoPath(strings.TrimPrefix(p, "b/")); norm != "" {
		s.current = ensureRawEntry(s.result, norm)
	}
}

func ensureRawEntry(m map[string]*rawDiffEntry, p string) *rawDiffEntry {
	if e, ok := m[p]; ok {
		return e
	}
	e := &rawDiffEntry{path: p, status: "M"}
	m[p] = e
	return e
}

func applyManifestHunkLine(line string, entry *rawDiffEntry, newLine int, hunkAdded, hunkDeleted bool) (nextLine int, added, deleted bool) {
	if line == "" || strings.HasPrefix(line, `\`) {
		return newLine, hunkAdded, hunkDeleted
	}
	switch line[0] {
	case '+':
		entry.added++
		pos := max(1, newLine)
		entry.ranges = append(entry.ranges, lineInterval{start: pos, end: pos})
		return newLine + 1, true, hunkDeleted
	case '-':
		entry.deleted++
		return newLine, hunkAdded, true
	case ' ':
		if hunkDeleted && !hunkAdded {
			pos := max(1, newLine)
			entry.ranges = append(entry.ranges, lineInterval{start: pos, end: pos})
		}
		return newLine + 1, false, false
	default:
		return newLine, hunkAdded, hunkDeleted
	}
}

func finalizeDiffEntry(raw *rawDiffEntry) DiffFileEntry {
	intervals := coalesceIntervals(raw.ranges)
	focus := make([]string, 0, len(intervals))
	for _, iv := range intervals {
		focus = append(focus, fmt.Sprintf("%s:%d-%d", raw.path, iv.start, iv.end))
	}
	return DiffFileEntry{
		Path:         raw.path,
		OldPath:      raw.oldPath,
		Status:       raw.status,
		AddedLines:   raw.added,
		DeletedLines: raw.deleted,
		FocusRanges:  focus,
		Domains:      classifyFileDomains(raw.path),
	}
}

func coalesceIntervals(in []lineInterval) []lineInterval {
	if len(in) == 0 {
		return nil
	}
	slices.SortFunc(in, func(a, b lineInterval) int {
		if a.start != b.start {
			return a.start - b.start
		}
		return a.end - b.end
	})
	merged := []lineInterval{in[0]}
	for _, iv := range in[1:] {
		last := &merged[len(merged)-1]
		if iv.start <= last.end+1 {
			if iv.end > last.end {
				last.end = iv.end
			}
			continue
		}
		merged = append(merged, iv)
	}
	return merged
}

func parseUnifiedHunkStart(line string) (int, bool) {
	_, rest, ok := strings.Cut(line, " +")
	if !ok {
		return 0, false
	}
	endIdx := strings.IndexAny(rest, ", ")
	if endIdx < 0 {
		return 0, false
	}
	start, err := strconv.Atoi(rest[:endIdx])
	if err != nil {
		return 0, false
	}
	return start, true
}

func classifyFileDomains(relPath string) []string {
	norm := normalizeRepoPath(relPath)
	lower := strings.ToLower(norm)
	var domains []string
	add := func(tag string) {
		if !slices.Contains(domains, tag) {
			domains = append(domains, tag)
		}
	}

	if IsDependencyManifest(lower) {
		add("deps")
	}
	if isDocDomainPath(norm) {
		add("docs")
	}
	if isTestDomainPath(norm) {
		add(verificationTestsScope)
	}
	if containsAny(lower, "auth", "oauth", "jwt", "session", "token", "rbac", "acl", "perm", "login", "secret", "crypt", "cred", "tls") {
		add("auth")
	}
	if strings.HasSuffix(lower, ".sql") || containsAny(lower, "/sql/", "migration", "schema", "query", "store", "db/") {
		add("sql")
	}
	if isFrontendDomainPath(lower) {
		add("frontend")
	}
	if isBackendDomainPath(lower, domains) {
		add("backend")
	}
	return domains
}

func isDocDomainPath(lower string) bool {
	return diffpack.IsDocPath(lower)
}

func isTestDomainPath(lower string) bool {
	return diffpack.IsTestCodePath(lower)
}

func isFrontendDomainPath(lower string) bool {
	return hasAnySuffix(lower, ".tsx", ".jsx", ".vue", ".svelte", ".css", ".scss", ".html") ||
		containsAny(lower, "/frontend/", "/web/", "/ui/", "/components/")
}

func isBackendDomainPath(lower string, existing []string) bool {
	if hasAnySuffix(lower, ".go", ".py", ".rs", ".java", ".rb", ".php", ".c", ".cpp", ".h") {
		return true
	}
	return hasAnySuffix(lower, ".js", ".ts") &&
		!slices.Contains(existing, "frontend") &&
		!slices.Contains(existing, verificationTestsScope)
}

func extractDependencyHighlights(netDiff string, depFiles []string) string {
	if len(depFiles) == 0 || strings.TrimSpace(netDiff) == "" {
		return ""
	}
	depSet := make(map[string]bool, len(depFiles))
	for _, f := range depFiles {
		depSet[normalizeRepoPath(f)] = true
	}

	var b strings.Builder
	activeFile := ""
	lines := 0
	for line := range strings.SplitSeq(netDiff, "\n") {
		if strings.HasPrefix(line, "diff --git ") {
			_, newP := diffpack.ParseGitDiffPaths(line)
			if depSet[newP] {
				activeFile = newP
				_, _ = fmt.Fprintf(&b, "  [%s]\n", newP)
			} else {
				activeFile = ""
			}
			continue
		}
		if activeFile == "" {
			continue
		}
		if strings.HasPrefix(line, "+++") || strings.HasPrefix(line, tripleDash) {
			continue
		}
		if !strings.HasPrefix(line, "+") && !strings.HasPrefix(line, "-") {
			continue
		}
		if lines >= maxDepHighlightLines || b.Len() >= maxDepHighlightBytes {
			b.WriteString("  ... (truncated)\n")
			break
		}
		_, _ = fmt.Fprintf(&b, "  %s\n", line)
		lines++
	}
	return strings.TrimRight(b.String(), "\n")
}

func readBoundedFile(fullPath string, limit int) string {
	clean := filepath.Clean(fullPath)
	f, err := os.Open(clean)
	if err != nil {
		return ""
	}
	defer func() {
		_ = f.Close()
	}()
	buf := make([]byte, limit)
	n, _ := f.Read(buf)
	if n == 0 {
		return ""
	}
	return string(buf[:n])
}

func readBoundedFSFile(src fs.FS, relPath string, limit int) string {
	if src == nil || limit <= 0 {
		return ""
	}
	norm := normalizeRepoPath(relPath)
	if norm == "" {
		return ""
	}
	f, err := src.Open(norm)
	if err != nil {
		return ""
	}
	defer func() {
		_ = f.Close()
	}()
	data, err := io.ReadAll(io.LimitReader(f, int64(limit)))
	if err != nil || len(data) == 0 {
		return ""
	}
	return string(data)
}

func firstMeaningfulParagraph(text string) string {
	for line := range strings.SplitSeq(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, tripleDash) || strings.HasPrefix(trimmed, "```") {
			continue
		}
		if len(trimmed) > maxSummarySnippetLen {
			return trimmed[:maxSummarySnippetLen] + "..."
		}
		return trimmed
	}
	return ""
}

func dirExists(p string) bool {
	info, err := os.Stat(filepath.Clean(p))
	return err == nil && info != nil && info.IsDir()
}

func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

func hasAnySuffix(s string, suffixes ...string) bool {
	for _, suf := range suffixes {
		if strings.HasSuffix(s, suf) {
			return true
		}
	}
	return false
}

// BuildArchitectureDiffPack packs ctx.NetDiff losslessly by whole-file tier
// (T0 design/spec/manifest, T1 all-language production code) within the
// default 200k+ model budgets (160 KiB effective / 240 KiB raw).
func BuildArchitectureDiffPack(ctx *RepoContextSummary) diffpack.PackedDiff {
	return BuildArchitectureDiffPackForModel(ctx, config.DefaultArchitectureModel)
}

// BuildArchitectureDiffPackForModel packs ctx.NetDiff using the one-way
// downward-clamped inline budgets for model's context window.
func BuildArchitectureDiffPackForModel(ctx *RepoContextSummary, model string) diffpack.PackedDiff {
	if ctx == nil || strings.TrimSpace(ctx.NetDiff) == "" {
		return diffpack.PackedDiff{Complete: true}
	}
	explicitT0 := buildArchExplicitT0(ctx)

	caps := archInlineCapsForModel(model)
	return diffpack.PackArchitectureDiff(ctx.NetDiff, &diffpack.PackOptions{
		MaxBytes:      caps.InlineEff,
		MaxRawBytes:   caps.InlineRaw,
		ExplicitT0:    explicitT0,
		PriorityDirs:  extractPriorityDirsFromImports(ctx.Architecture.PackageImports),
		PriorityFiles: normalizePathSet(ctx.Architecture.ContractFiles),
	})
}

func extractPriorityDirsFromImports(lines []string) map[string]bool {
	if len(lines) == 0 {
		return nil
	}
	dirs := make(map[string]bool)
	for _, line := range lines {
		if rest, ok := strings.CutPrefix(line, "[cycle] "); ok {
			for part := range strings.SplitSeq(rest, " <-> ") {
				if p := strings.TrimSpace(part); p != "" {
					dirs[p] = true
				}
			}
			continue
		}
		if lhs, _, ok := strings.Cut(line, " -> "); ok {
			if p := strings.TrimSpace(lhs); p != "" {
				dirs[p] = true
			}
		}
	}
	return dirs
}

// BuildAuthorityDocsBlock reads and greedily packs unchanged canonical docs and ADRs
// within dual effective/raw byte caps (default 32 KiB effective / 48 KiB raw),
// returning the XML block and any skipped/truncated paths.
func BuildAuthorityDocsBlock(repoRoot string, docs *memory.CanonicalDocs, unchangedCanonical, unchangedADRs []string, maxBytes int) (inlinedBlock string, omittedDocs []string) {
	if strings.TrimSpace(repoRoot) == "" || docs == nil {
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
	cleanRoot := filepath.Clean(repoRoot)
	res := packDocuments(ordered, maxBytes, maxRawBytes, func(rel string) (string, error) {
		return readBoundedFile(filepath.Join(cleanRoot, filepath.FromSlash(rel)), maxRawBytes+1), nil
	}, docPackOptions{
		openTag:       authorityDocsOpenTag,
		closeTag:      authorityDocsCloseTag,
		docTag:        authorityDocTag,
		truncateFirst: false,
	})
	return res.block, res.omitted
}

const maxStandardsAuthorityDocsBytes = 48 * 1024

// BuildStandardsAuthorityDocsBlock reads and greedily packs discovered
// governance/standards CanonicalDocs (excluding ArchitectureBlueprint, and
// falling back to README only when no other governance doc exists) within dual
// effective/raw byte caps so code shards see the latest rules.
func BuildStandardsAuthorityDocsBlock(src fs.FS, repoRoot string, docs *memory.CanonicalDocs, maxBytes int) (inlinedBlock string, omittedDocs []string) {
	if docs == nil {
		return "", nil
	}
	if maxBytes <= 0 {
		maxBytes = maxStandardsAuthorityDocsBytes
	}
	maxRawBytes := maxBytes + maxBytes/2
	ordered := collectStandardsAuthorityDocOrder(docs)
	if len(ordered) == 0 {
		return "", nil
	}
	if src == nil {
		if strings.TrimSpace(repoRoot) == "" {
			return "", nil
		}
		src = os.DirFS(filepath.Clean(repoRoot))
	}
	res := packDocuments(ordered, maxBytes, maxRawBytes, func(rel string) (string, error) {
		return readBoundedFSFile(src, rel, maxRawBytes+1), nil
	}, docPackOptions{
		openTag:       authorityDocsOpenTag,
		closeTag:      authorityDocsCloseTag,
		docTag:        authorityDocTag,
		truncateFirst: false,
	})
	return res.block, res.omitted
}

func collectStandardsAuthorityDocOrder(docs *memory.CanonicalDocs) []string {
	if docs == nil {
		return nil
	}
	seen := make(map[string]bool)
	var ordered []string
	add := func(rel string) {
		norm := normalizeRepoPath(rel)
		if norm == "" || seen[norm] {
			return
		}
		seen[norm] = true
		ordered = append(ordered, norm)
	}
	for _, p := range []string{
		docs.CodingStandards,
		docs.Agents,
		docs.Claude,
		docs.Glossary,
	} {
		add(p)
	}
	for _, adr := range docs.ADRs {
		add(adr)
	}
	if docs.HasExplicitStandards() {
		add(docs.Contributing)
	}
	return ordered
}

func standardsAuthorityForContext(ctx *RepoContextSummary) (inlinedBlock string, omittedDocs []string) {
	if ctx == nil {
		return "", nil
	}
	if ctx.StandardsAuthorityPrepared {
		return ctx.StandardsAuthorityBlock, ctx.StandardsOmittedAuthorityDocs
	}
	if ctx.SnapshotFS == nil && strings.TrimSpace(ctx.RepoRoot) == "" {
		return "", nil
	}
	return BuildStandardsAuthorityDocsBlock(ctx.SnapshotFS, ctx.RepoRoot, &ctx.CanonicalDocs, maxStandardsAuthorityDocsBytes)
}

func standardsAuthorityDocsComplete(ctx *RepoContextSummary) bool {
	if ctx == nil {
		return false
	}
	if len(collectStandardsAuthorityDocOrder(&ctx.CanonicalDocs)) == 0 {
		return true
	}
	return ctx.StandardsAuthorityPrepared && len(ctx.StandardsOmittedAuthorityDocs) == 0
}

func writeDefaultLensTurnBudget(b *strings.Builder, includeLargeDiff bool) {
	if includeLargeDiff {
		b.WriteString("- Large-diff efficiency: when <cr_diff_manifest> lists >15 files or the snapshot patch exceeds ~1,500 lines, do NOT read the entire .patch file linearly chunk-by-chunk. Prioritize high-risk production source files from <cr_diff_manifest> and inspect them directly in parallel batches.\n")
	}
	b.WriteString("- HARD TURN BUDGET (CRITICAL — PROCESS KILLED ON TIMEOUT): Complete all file/patch inspection in at most 3 tool-call turns by batching 8-12 parallel read_file or search calls per turn. When <cr_diff_manifest> lists >20 files, triage and audit the highest-risk production source files first and briefly note skipped low-risk test/doc files rather than reading 100+ files one by one. By turn 4 at the latest, call NO tools and output your complete Markdown review immediately.\n")
}

func collectAuthorityDocOrder(docs *memory.CanonicalDocs, unchangedADRs []string, allowed map[string]bool) []string {
	seen := make(map[string]bool, len(allowed))
	var ordered []string
	add := func(rel string) {
		norm := normalizeRepoPath(rel)
		if norm == "" || !allowed[norm] || seen[norm] {
			return
		}
		seen[norm] = true
		ordered = append(ordered, norm)
	}
	add(docs.Glossary)
	add(docs.CodingStandards)
	add(docs.ArchitectureBlueprint)
	for _, adr := range unchangedADRs {
		add(adr)
	}
	return ordered
}

func writeArchTurnBudget(b *strings.Builder, zeroTool bool) {
	if zeroTool {
		b.WriteString("- HARD TURN BUDGET (CRITICAL): ZERO tool turns (MaxTurns=1). All modified T0/T1 changes and binding authority docs are fully inlined in the shard payload and authority docs above. Do NOT call read_file, search, or any tool; output your complete single-root-cause Markdown review immediately.\n")
		return
	}
	b.WriteString("- HARD TURN BUDGET (CRITICAL): at most 1 parallel Read turn (MaxTurns=2) ONLY for exact paths/line ranges listed in the omitted production/authority entries or files named in the full-wave <cr_diff_manifest> that live in another shard. Do NOT read snapshot_patch_path linearly or re-read already-inlined content; after at most 1 parallel Read turn, call NO tools and output your complete single-root-cause Markdown review immediately.\n")
}

func writeArchitectureOutputContract(b *strings.Builder) {
	b.WriteString("\n[ARCHITECTURE OUTPUT CONTRACT — STAGE D CROSS-BOUNDARY COMPACT]\n")
	b.WriteString("- Report exactly one root cause per finding; NEVER combine multiple issues into a single (A)(B) compound entry.\n")
	b.WriteString("- Keep each title <= 80 characters, each falsification chain <= 3 steps (Trigger -> State Trace -> Broken Invariant), and each fix direction <= 2 sentences.\n")
	b.WriteString("- Stage D scope: report only (1) dependency topology across >= 2 packages (package import-graph defects: cycles, layer inversions, forbidden cross-layer imports — NEVER T1 <-> T1 1-hop function return-value, boolean, or unit/scale mismatches across an unchanged valid import direction when no T0 doc/ADR/spec or persistent state schema is violated; P4 swallowed root-cause errors that discard an underlying error without wrapping remain valid P4 architectural defects), (2) T0 design/spec <-> T1 implementation contract mismatches, and (3) cross-round persistent state lifecycle evolution.\n")
	b.WriteString("- For a localized T1 <-> T1 1-hop caller/callee mismatch across a valid unchanged import edge, output `No architectural issues found.` (owned by `correctness` via whole-repo R1; P4 swallowed root-cause errors remain valid P4 architectural defects).\n")
	b.WriteString("- Every finding MUST declare the exact module or document boundary crossed using repository-relative file paths with extensions on both sides (for example `Boundary: docs/specs/20-shard-context-pack-and-turn-caps/spec.md <-> internal/reviewer/zero_tool_retry.go` or `Boundary: internal/cli/cmd_resolve.go <-> internal/session/store.go`); NEVER use bare shorthand like `Spec 20` or `ADR-0011` without the `.md` path. Pure doc-to-doc broken Markdown links with zero implementation files belong to `standards`, NOT `architecture`. A finding with no crossed boundary is outside architecture scope.\n")
	b.WriteString("- Localized implementation-level defects are owned by `correctness` (with whole-repo R1); do NOT report them here and do NOT emit handoff placeholders.\n")
	b.WriteString("- Report non-dominated architectural trade-offs in a separate `trade-off escalation` channel with pros/cons; NEVER mark them blocking.\n")
}

func writeAbsorbedArchitecturePayload(b *strings.Builder, l *lens.ResolvedLens, ctx *RepoContextSummary) {
	_ = l
	if ctx == nil {
		return
	}
	if ctx.ArchPackedDiff == nil && strings.TrimSpace(ctx.ArchCrossShardR1) == "" {
		writeArchitectureOutputContract(b)
		return
	}
	writeArchShardPayload(b, ctx, ctx.ArchPackedDiff, ctx.ArchOmittedAuthorityDocs, archInlineCaps{})
	writeArchitectureOutputContract(b)
}

func writeArchShardPayload(
	b *strings.Builder,
	ctx *RepoContextSummary,
	packed *diffpack.PackedDiff,
	omittedAuthDocs []string,
	caps archInlineCaps,
) {
	_ = caps
	hasDiff := packed != nil && (packed.InlineBody != "" || packed.ExcludedLockfiles > 0 || packed.ExcludedTests > 0 || packed.ExcludedDocs > 0 || len(packed.Omitted) > 0)
	r1 := strings.TrimSpace(ctx.ArchCrossShardR1)
	if !hasDiff && r1 == "" && len(omittedAuthDocs) == 0 {
		return
	}
	b.WriteString("\n<cr_arch_shard_payload>\n")
	if hasDiff {
		_, _ = fmt.Fprintf(b, "<cr_inline_production_diff complete=\"%t\" excluded_lockfiles=\"%d\" excluded_test_files=\"%d\" excluded_non_design_docs=\"%d\">\n",
			packed.Complete, packed.ExcludedLockfiles, packed.ExcludedTests, packed.ExcludedDocs)
		if packed.InlineBody != "" {
			b.WriteString(packed.InlineBody)
			if !strings.HasSuffix(packed.InlineBody, "\n") {
				b.WriteByte('\n')
			}
		}
		b.WriteString("</cr_inline_production_diff>\n")
		if !packed.Complete && len(packed.Omitted) > 0 {
			b.WriteString("\n<cr_omitted_production_files>\n")
			for i := range packed.Omitted {
				om := &packed.Omitted[i]
				_, _ = fmt.Fprintf(b, "- [%s] %s (+%d/-%d) patch_lines=%d-%d\n",
					om.Status, om.Path, om.AddedLines, om.DeletedLines, om.StartLine, om.EndLine)
			}
			b.WriteString("</cr_omitted_production_files>\n")
		}
	}
	if r1 != "" {
		b.WriteString("\n")
		b.WriteString(r1)
		if !strings.HasSuffix(r1, "\n") {
			b.WriteByte('\n')
		}
	}
	b.WriteString("</cr_arch_shard_payload>\n")
}
