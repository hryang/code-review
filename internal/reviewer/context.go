package reviewer

import (
	"fmt"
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
	maxTrustDocBytes     = 4 * 1024
	maxDepHighlightBytes = 2 * 1024
	maxDepHighlightLines = 40
	maxSummarySnippetLen = 300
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
	"pyproject.toml":       true,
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
	"pyproject.toml":    true,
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
	CanonicalDocs     memory.CanonicalDocs
	LinterConfigs     []string
	TrustBoundary     string
	CommitLog         string
	SpecPaths         []string
	MatchedPrecedents []memory.Precedent
	DiffManifest      DiffManifest
	Architecture      ArchitectureAnalysis
	PatchPath         string
	BaseRef           string
	RepoRoot          string
	NetDiff           string
	ShardIndex        int
	TotalShards       int
	ShardFiles        []string
	ShardEffBytes     int
	ShardPack         *ctxpack.Pack
	SpecDocsBlock     string
	OmittedSpecDocs   []string
	SpecDocsComplete  bool
	SpecDocsBytes     int
	SpecDocsOmitted   int
	SpecInlineDiff    string
	SpecDiffComplete  bool
	ArchPackedDiff    *diffpack.PackedDiff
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
	hasCmdDir := dirExists(filepath.Join(root, "cmd"))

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
	b.WriteString("<cr_context>\n")
	_, _ = fmt.Fprintf(b, "lens_id: %s\n", in.Lens.ID)
	writeContextPathLines(b, ctx)
	if in.Lens.AxisFocus != "" {
		_, _ = fmt.Fprintf(b, "axis_focus: %s\n", in.Lens.AxisFocus)
	}
	writeLensSkillDirs(b, in.Lens)
	WriteStringList(b, "asset_dirs", in.AssetDirs)

	var archPacked diffpack.PackedDiff
	var authBlock string
	var omittedAuthDocs []string
	if ctx != nil {
		if ctx.ArchPackedDiff != nil {
			archPacked = *ctx.ArchPackedDiff
		} else {
			archPacked = BuildArchitectureDiffPackForModel(ctx, in.Lens.Model)
		}
		authBlock, omittedAuthDocs = BuildAuthorityDocsBlock(
			ctx.RepoRoot,
			&ctx.CanonicalDocs,
			ctx.Architecture.UnchangedCanonicalDocs,
			ctx.Architecture.UnchangedADRs,
			archInlineCapsForModel(in.Lens.Model).AuthorityEff,
		)
	}
	authComplete := len(omittedAuthDocs) == 0

	b.WriteString("\n[NON-INTERACTIVE HEADLESS CONSTRAINTS]\n")
	writeCommonConstraintBullets(b)
	writeArchTurnBudget(b, archPacked.Complete, authComplete)
	writeOutputMarkdownConstraint(b)
	writeLensSpecificLocks(b, in.Lens)

	writeLensContextBody(b, in.Lens, ctx, true, &archPacked, authBlock, omittedAuthDocs)
	b.WriteString("</cr_context>\n")
	writePromptInstructions(b, in.Lens)
	writeExecutionOverride(b, true, archPacked.Complete, authComplete, nil, false, false, false)
}

func writeRegularLensPrompt(b *strings.Builder, in *LensPromptInput) {
	ctx := in.Context
	isSpec := in.Lens.ID == lensIDSpec
	var pack *ctxpack.Pack
	if !isSpec {
		pack = shardPackForPrompt(ctx, in.Lens)
	}

	b.WriteString("<cr_context>\n")
	writeContextPathLines(b, ctx)
	b.WriteString("\n[NON-INTERACTIVE HEADLESS CONSTRAINTS]\n")
	writeCommonConstraintBullets(b)
	writeOutputMarkdownConstraint(b)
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
		writeSpecTurnBudget(b, specPromptComplete(ctx), ctx != nil && ctx.SpecDiffComplete)
	} else {
		writeShardPackTurnBudget(b, pack)
	}
	if ctx != nil {
		writeTailoredKnowledgePack(b, in.Lens, ctx)
	}
	b.WriteString("</cr_context>\n")
	writePromptInstructions(b, in.Lens)
	writeExecutionOverride(b, false, false, false, pack, isSpec, specPromptComplete(ctx), ctx != nil && ctx.SpecDiffComplete)
}

func shardPackForPrompt(ctx *RepoContextSummary, l *lens.ResolvedLens) *ctxpack.Pack {
	if ctx == nil {
		return nil
	}
	if ctx.ShardPack != nil {
		return ctx.ShardPack
	}
	budget := inlineCapForModel(l.Model)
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

func writeSpecTurnBudget(b *strings.Builder, complete, diffComplete bool) {
	if complete {
		b.WriteString("- HARD TURN BUDGET: " + promptContextComplete + "\n")
		return
	}
	if diffComplete {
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
}

func writeExecutionOverride(b *strings.Builder, isArch, archDiffComplete, authComplete bool, pack *ctxpack.Pack, isSpec, specComplete, specDiffComplete bool) {
	b.WriteString("\n<cr_execution_override>\n")
	b.WriteString("- Headless read-only single-process review: do NOT call interactive user-prompt tools (ask_question, AskUserQuestion).\n")
	b.WriteString("- Do NOT spawn nested subagents or workflows (invoke_subagent, define_subagent, run_workflow).\n")
	b.WriteString("- Do NOT call exit_plan_mode or enter_plan_mode; deliver your complete Markdown review directly in this turn.\n")
	b.WriteString("- Do NOT edit, create, delete, or stage any files in the reviewed repository.\n")
	switch {
	case isArch:
		writeArchTurnBudget(b, archDiffComplete, authComplete)
	case isSpec:
		writeSpecTurnBudget(b, specComplete, specDiffComplete)
	case pack != nil:
		writeShardPackTurnBudget(b, pack)
	default:
		writeDefaultLensTurnBudget(b, false)
	}
	b.WriteString("- Output your review directly as free-form Markdown in your final message.\n")
	b.WriteString("</cr_execution_override>\n")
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
	b.WriteString("\n<cr_diff_manifest>\n")
	if len(m.Domains) > 0 {
		_, _ = fmt.Fprintf(b, "domains: %s\n", strings.Join(m.Domains, ", "))
	}
	for i := range m.Files {
		f := &m.Files[i]
		domainStr := strings.Join(f.Domains, ",")
		if domainStr == "" {
			domainStr = "general"
		}
		_, _ = fmt.Fprintf(b, "- [%s] %s (+%d/-%d) domains=[%s]",
			f.Status, f.Path, f.AddedLines, f.DeletedLines, domainStr)
		if len(f.FocusRanges) > 0 {
			_, _ = fmt.Fprintf(b, " ranges=[%s]", strings.Join(f.FocusRanges, ", "))
		}
		b.WriteByte('\n')
	}
	b.WriteString("</cr_diff_manifest>\n")
}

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
		b.WriteString("rule: Repository canonical docs and active Precedents override generic baselines. Skip style/formatting issues enforced by the listed linter_configs.\n")
		writePrecedentsSection(b, ctx.MatchedPrecedents, "")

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

	case "correctness":
		writeCommitLogSection(b, ctx.CommitLog)
		if len(ctx.SpecPaths) > 0 {
			writeStringList(b, "spec_paths", ctx.SpecPaths)
		}
		writePrecedentsSection(b, ctx.MatchedPrecedents, protocol.PrecedentKindRule)
		b.WriteString("note: Companion checklist.md (when present) is mounted read-only via --add-dir.\n")

	case "simplification":
		writeStringList(b, "focus_ranges", ctx.DiffManifest.FocusRanges)
		writeStringList(b, "canonical_docs", ctx.CanonicalDocs.All())
		if len(ctx.SpecPaths) > 0 {
			writeStringList(b, "spec_boundary_paths", ctx.SpecPaths)
		}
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
		b.WriteString("rule: Report blocking findings only with a concrete Untrusted Source -> unescaped -> Sensitive Sink reachable dataflow or hardcoded secret.\n")
		b.WriteString("note: Security references/ directory (when present) is mounted read-only via --add-dir.\n")

	case lensIDVerification:
		writeStringList(b, "canonical_docs", ctx.CanonicalDocs.All())
		if len(ctx.SpecPaths) > 0 {
			writeStringList(b, "spec_paths", ctx.SpecPaths)
		}
		writePrecedentsSection(b, ctx.MatchedPrecedents, protocol.PrecedentKindRule)

	default:
		writeStringList(b, "canonical_docs", ctx.CanonicalDocs.All())
		if len(ctx.SpecPaths) > 0 {
			writeStringList(b, "spec_paths", ctx.SpecPaths)
		}
		writeCommitLogSection(b, ctx.CommitLog)
		writePrecedentsSection(b, ctx.MatchedPrecedents, "")
	}
	b.WriteString("</cr_knowledge_pack>\n")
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

func writeCommitLogSection(b *strings.Builder, commitLog string) {
	if strings.TrimSpace(commitLog) == "" {
		return
	}
	b.WriteString("commit_log:\n")
	for line := range strings.SplitSeq(strings.TrimSpace(commitLog), "\n") {
		_, _ = fmt.Fprintf(b, "  %s\n", line)
	}
}

func writeDepHighlights(b *strings.Builder, m *DiffManifest) {
	if len(m.DepChanges) == 0 {
		return
	}
	writeStringList(b, "dependency_manifest_changes", m.DepChanges)
	if strings.TrimSpace(m.DepSummary) != "" {
		b.WriteString("dependency_diff_highlights:\n")
		b.WriteString(m.DepSummary)
		if !strings.HasSuffix(m.DepSummary, "\n") {
			b.WriteByte('\n')
		}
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
	b.WriteString("matched_precedents:\n")
	for i := range selected {
		p := &selected[i]
		_, _ = fmt.Fprintf(b, "  - id: %s | kind: %s | scope: [%s]\n",
			p.ID, p.Kind, strings.Join(p.Scope, ", "))
		if p.Body != "" {
			for line := range strings.SplitSeq(p.Body, "\n") {
				_, _ = fmt.Fprintf(b, "    %s\n", line)
			}
		}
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
	if p == "/dev/null" {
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
		add("tests")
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
		!slices.Contains(existing, "tests")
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
		if strings.HasPrefix(line, "+++") || strings.HasPrefix(line, "---") {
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

func firstMeaningfulParagraph(text string) string {
	for line := range strings.SplitSeq(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, "---") || strings.HasPrefix(trimmed, "```") {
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
	explicitT0 := make(map[string]bool)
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

	const openTag = "<cr_authority_docs>\n"
	const closeTag = "</cr_authority_docs>\n"
	cleanRoot := filepath.Clean(repoRoot)
	var b strings.Builder
	b.WriteString(openTag)
	usedEff := diffpack.EffectivePromptBytes(openTag) + diffpack.EffectivePromptBytes(closeTag)
	usedRaw := len(openTag) + len(closeTag)
	wroteAny := false
	firstNonEmptyRel := ""
	firstNonEmptyData := ""

	for _, rel := range ordered {
		data := readBoundedFile(filepath.Join(cleanRoot, filepath.FromSlash(rel)), maxRawBytes+1)
		if strings.TrimSpace(data) == "" {
			continue
		}
		if firstNonEmptyRel == "" {
			firstNonEmptyRel = rel
			firstNonEmptyData = data
		}
		var fits bool
		usedEff, usedRaw, wroteAny, fits = appendAuthorityDocFull(&b, rel, data, maxBytes, maxRawBytes, usedEff, usedRaw, wroteAny)
		if !fits {
			omittedDocs = append(omittedDocs, rel)
			continue
		}
	}

	if !wroteAny && firstNonEmptyRel != "" {
		_, _, wroteAny = appendAuthorityDocTruncated(&b, firstNonEmptyRel, firstNonEmptyData, maxBytes, maxRawBytes, usedEff, usedRaw)
	}
	if !wroteAny {
		return "", omittedDocs
	}
	b.WriteString(closeTag)
	return b.String(), omittedDocs
}

func appendAuthorityDocFull(b *strings.Builder, rel, data string, maxEff, maxRaw, usedEff, usedRaw int, wroteAny bool) (nextEff, nextRaw int, nextWrote, fits bool) {
	header := fmt.Sprintf("<authority_doc path=%q>\n", rel)
	footer := "\n</authority_doc>\n"
	trimmed := strings.TrimRight(data, "\n")
	entryEff := diffpack.EffectivePromptBytes(header) + diffpack.EffectivePromptBytes(trimmed) + diffpack.EffectivePromptBytes(footer)
	entryRaw := len(header) + len(trimmed) + len(footer)
	if usedEff+entryEff <= maxEff && usedRaw+entryRaw <= maxRaw {
		b.WriteString(header)
		b.WriteString(trimmed)
		b.WriteString(footer)
		return usedEff + entryEff, usedRaw + entryRaw, true, true
	}
	return usedEff, usedRaw, wroteAny, false
}

func appendAuthorityDocTruncated(b *strings.Builder, rel, data string, maxEff, maxRaw, usedEff, usedRaw int) (nextEff, nextRaw int, wrote bool) {
	header := fmt.Sprintf("<authority_doc path=%q truncated=\"true\">\n", rel)
	footer := "\n</authority_doc>\n"
	trimmed := strings.TrimRight(data, "\n")
	availEff := maxEff - usedEff - diffpack.EffectivePromptBytes(header) - diffpack.EffectivePromptBytes(footer)
	availRaw := maxRaw - usedRaw - len(header) - len(footer)
	if availEff <= 0 || availRaw <= 0 {
		return usedEff, usedRaw, false
	}
	if cut, _ := diffpack.CutDualCapLineAndUTF8Safe(trimmed, availEff, availRaw); cut != "" {
		b.WriteString(header)
		b.WriteString(cut)
		b.WriteString(footer)
		return usedEff + diffpack.EffectivePromptBytes(header) + diffpack.EffectivePromptBytes(cut) + diffpack.EffectivePromptBytes(footer),
			usedRaw + len(header) + len(cut) + len(footer), true
	}
	return usedEff, usedRaw, false
}

func writeDefaultLensTurnBudget(b *strings.Builder, includeLargeDiff bool) {
	if includeLargeDiff {
		b.WriteString("- Large-diff efficiency: when <cr_diff_manifest> lists >15 files or the snapshot patch exceeds ~1,500 lines, do NOT read the entire .patch file linearly chunk-by-chunk. Prioritize high-risk production source files from <cr_diff_manifest> and inspect them directly in parallel batches.\n")
	}
	b.WriteString("- HARD TURN BUDGET (CRITICAL — PROCESS KILLED ON TIMEOUT): Complete all file/patch inspection in at most 3 tool-call turns by batching 8-12 parallel read_file or search calls per turn. When <cr_diff_manifest> lists >20 files, triage and audit the highest-risk production source files first and briefly note skipped low-risk test/doc files rather than reading 100+ files one by one. By turn 4 at the latest, call NO tools and output your complete Markdown review immediately.\n")
}

func writeLensContextBody(b *strings.Builder, l *lens.ResolvedLens, ctx *RepoContextSummary, isArch bool, archPacked *diffpack.PackedDiff, authBlock string, omittedAuthDocs []string) {
	if ctx == nil {
		return
	}
	writeShardScopeContext(b, ctx.ShardIndex, ctx.TotalShards, ctx.ShardFiles)
	writeDiffManifest(b, &ctx.DiffManifest)
	writeTailoredKnowledgePack(b, l, ctx)
	if isArch {
		writeArchContextSections(b, archPacked, authBlock, omittedAuthDocs)
	}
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

func writeArchTurnBudget(b *strings.Builder, diffComplete, authComplete bool) {
	if diffComplete && authComplete {
		b.WriteString("- HARD TURN BUDGET (CRITICAL — PROCESS KILLED ON TIMEOUT): All non-test, non-lockfile changes and core authority docs are 100% inlined in <cr_inline_production_diff complete=\"true\"> and <cr_authority_docs>. Do NOT call tools to read snapshot_patch_path or re-read already-inlined files. Use at most 2 parallel read-only tool turns ONLY to inspect unchanged cross-package callers/definitions if needed; by turn 3 at the latest (or turn 1 if inline context suffices), call NO tools and output your complete Markdown review immediately.\n")
		return
	}
	if diffComplete {
		b.WriteString("- HARD TURN BUDGET (CRITICAL — PROCESS KILLED ON TIMEOUT): All non-test, non-lockfile changes are 100% inlined in <cr_inline_production_diff complete=\"true\">. Do NOT call tools to read snapshot_patch_path or re-read already-inlined diff files. Some authority docs exceeded the 32 KiB budget and are listed in omitted_authority_docs; use at most 2 parallel read-only tool turns to inspect relevant omitted_authority_docs and unchanged cross-package callers if needed; by turn 3 at the latest, call NO tools and output your complete Markdown review immediately.\n")
		return
	}
	b.WriteString("- HARD TURN BUDGET (CRITICAL — PROCESS KILLED ON TIMEOUT): Some production/design files exceeded the 160 KiB inline budget and are listed with exact line ranges in <cr_omitted_production_files>. Do NOT read snapshot_patch_path linearly chunk-by-chunk. Use at most 2 parallel ranged read turns targeting those patch_lines ranges, any omitted_authority_docs, and critical unchanged callers; by turn 3 at the latest, call NO tools and output your complete Markdown review immediately.\n")
}

func writeArchContextSections(b *strings.Builder, packed *diffpack.PackedDiff, authBlock string, omittedAuthDocs []string) {
	if authBlock != "" {
		b.WriteByte('\n')
		b.WriteString(authBlock)
	}
	if len(omittedAuthDocs) > 0 {
		writeStringList(b, "omitted_authority_docs", omittedAuthDocs)
	}
	if packed == nil || (packed.InlineBody == "" && packed.ExcludedLockfiles == 0 && packed.ExcludedTests == 0 && packed.ExcludedDocs == 0 && len(packed.Omitted) == 0) {
		return
	}
	_, _ = fmt.Fprintf(b, "\n<cr_inline_production_diff complete=\"%t\" excluded_lockfiles=\"%d\" excluded_test_files=\"%d\" excluded_non_design_docs=\"%d\">\n",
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
