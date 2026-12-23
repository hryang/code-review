package reviewer

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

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
	CanonicalDocs        memory.CanonicalDocs
	LinterConfigs        []string
	TrustBoundary        string
	CommitLog            string
	SpecPaths            []string
	MatchedPrecedents    []memory.Precedent
	DiffManifest         DiffManifest
	Architecture         ArchitectureAnalysis
	PatchPath            string
	BaseRef              string
	BatchPhase           protocol.BatchPhase
	BatchIndex           int
	TotalBatches         int
	BatchFiles           []string
	GlobalChangeOverview string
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
		if strings.HasSuffix(lower, ".md") ||
			strings.HasSuffix(lower, ".rst") ||
			strings.HasSuffix(lower, ".txt") && !IsDependencyManifest(norm) {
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
	ctx := in.Context

	b.WriteString("<cr_context>\n")
	_, _ = fmt.Fprintf(&b, "lens_id: %s\n", in.Lens.ID)
	if ctx != nil {
		if ctx.BaseRef != "" {
			_, _ = fmt.Fprintf(&b, "base_ref: %s\n", ctx.BaseRef)
		}
		if ctx.PatchPath != "" {
			_, _ = fmt.Fprintf(&b, "snapshot_patch_path: %s\n", ctx.PatchPath)
		}
	}
	if in.Lens.AxisFocus != "" {
		_, _ = fmt.Fprintf(&b, "axis_focus: %s\n", in.Lens.AxisFocus)
	}
	if len(in.Lens.Command) > 0 && in.Lens.ExternalDir != "" {
		_, _ = fmt.Fprintf(&b, "skill_dir: %s\n", in.Lens.ExternalDir)
		if len(in.Lens.CompanionDirs) > 0 {
			_, _ = fmt.Fprintf(&b, "companion_dirs: %s\n", strings.Join(in.Lens.CompanionDirs, ", "))
		}
	}
	WriteStringList(&b, "asset_dirs", in.AssetDirs)

	b.WriteString("\n[NON-INTERACTIVE HEADLESS CONSTRAINTS]\n")
	b.WriteString("- Automated headless review: do NOT ask the user questions or wait for confirmation.\n")
	b.WriteString("- Read-only workspace: do NOT edit, create, delete, or stage any files in the real repository.\n")
	b.WriteString("- Single-process execution: do NOT spawn nested subagents or multi-model broadcasts.\n")
	b.WriteString("- Use the provided snapshot patch (includes untracked files) and <cr_diff_manifest>; do NOT call private wrapper scripts or run raw git diff.\n")
	b.WriteString("- Large-diff efficiency: when <cr_diff_manifest> lists >15 files or the snapshot patch exceeds ~1,500 lines, do NOT read the entire .patch file linearly chunk-by-chunk. Prioritize high-risk production source files from <cr_diff_manifest> and inspect them directly in parallel batches.\n")
	b.WriteString("- HARD TURN BUDGET (CRITICAL — PROCESS KILLED ON TIMEOUT): Complete all file/patch inspection in at most 5 tool-call turns by batching 8-12 parallel read_file or search calls per turn. When <cr_diff_manifest> lists >20 files, triage and audit the highest-risk production source files first and briefly note skipped low-risk test/doc files rather than reading 100+ files one by one. By turn 6 at the latest, call NO tools and output your complete Markdown review immediately.\n")
	b.WriteString("- Output free-form Markdown findings with exact file paths, line numbers, and concrete source evidence. Do NOT wrap output in JSON.\n")
	if in.Lens.AxisFocus != "" {
		_, _ = fmt.Fprintf(&b, "- AXIS FOCUS LOCK: review ONLY the %q axis. Ignore findings belonging to other axes.\n", in.Lens.AxisFocus)
	}
	if in.Lens.ID == "simplification" {
		b.WriteString("- SIMPLIFICATION MODE LOCK: pragmatic 'full' review mode. Do NOT question whether already-specified business requirements should exist, and do NOT suggest removing trust-boundary validation, error handling, security checks, or accessibility safeguards ('Lazy, Not Sloppy').\n")
	}

	if ctx != nil {
		WriteBatchScopeContext(&b, ctx.BatchPhase, ctx.BatchIndex, ctx.TotalBatches, ctx.BatchFiles, ctx.GlobalChangeOverview)
		writeDiffManifest(&b, &ctx.DiffManifest)
		writeTailoredKnowledgePack(&b, in.Lens, ctx)
	}
	b.WriteString("</cr_context>\n")

	if strings.TrimSpace(in.Lens.SkillContent) != "" {
		b.WriteString("\n<cr_lens_instructions>\n")
		b.WriteString(strings.TrimSpace(in.Lens.SkillContent))
		b.WriteString("\n</cr_lens_instructions>\n")
	}

	WriteCompanionPrinciples(&b, in.Lens.CompanionSkills)

	b.WriteString("\n<cr_execution_override>\n")
	b.WriteString("- Headless read-only single-process review: do NOT call interactive user-prompt tools (ask_question, AskUserQuestion).\n")
	b.WriteString("- Do NOT spawn nested subagents or workflows (invoke_subagent, define_subagent, run_workflow).\n")
	b.WriteString("- Do NOT call exit_plan_mode or enter_plan_mode; deliver your complete Markdown review directly in this turn.\n")
	b.WriteString("- Do NOT edit, create, delete, or stage any files in the reviewed repository.\n")
	b.WriteString("- HARD TURN BUDGET (CRITICAL — PROCESS KILLED ON TIMEOUT): Complete all file/patch inspection in at most 5 tool-call turns by batching 8-12 parallel read_file or search calls per turn. When <cr_diff_manifest> lists >20 files, triage and audit the highest-risk production source files first and briefly note skipped low-risk test/doc files rather than reading 100+ files one by one. By turn 6 at the latest, call NO tools and output your complete Markdown review immediately.\n")
	b.WriteString("- Output your review directly as free-form Markdown in your final message.\n")
	b.WriteString("</cr_execution_override>\n")

	return b.String()
}

// WriteOptionalBlock appends a trimmed non-empty pre-formatted XML/Markdown block.
func WriteOptionalBlock(b *strings.Builder, block string) {
	if trimmed := strings.TrimSpace(block); trimmed != "" {
		b.WriteByte('\n')
		b.WriteString(trimmed)
		b.WriteByte('\n')
	}
}

// WriteBatchScopeContext appends <cr_batch_scope> and <cr_global_change_overview> when batching is active.
func WriteBatchScopeContext(b *strings.Builder, phase protocol.BatchPhase, batchIndex, totalBatches int, batchFiles []string, overview string) {
	if phase == "" {
		return
	}
	b.WriteString("\n<cr_batch_scope>\n")
	_, _ = fmt.Fprintf(b, "phase: %s\n", phase)
	if totalBatches > 0 {
		_, _ = fmt.Fprintf(b, "batch: %d/%d\n", batchIndex, totalBatches)
	}
	WriteStringList(b, "batch_files", batchFiles)
	switch phase {
	case protocol.BatchPhasePackageBatch:
		b.WriteString("rule: Report findings ONLY for incremental changes inside batch_files. You may inspect callers across the full read-only TreeSHA workspace; anchor cross-package breakage on the breaking line in batch_files and cite affected callers in evidence. Do NOT report missing features belonging to pending batches.\n")
	case protocol.BatchPhaseHolisticFinal:
		b.WriteString("rule: Final holistic pass across the full branch change. Prefer snapshot_patch_path and <cr_global_change_overview> for on-demand inspection instead of reading giant inline diffs linearly.\n")
	case protocol.BatchPhaseComplete:
	}
	b.WriteString("</cr_batch_scope>\n")
	WriteOptionalBlock(b, overview)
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
		writeStringList(b, "resolved_spec_paths", ctx.SpecPaths)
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
		oldPath, newPath := parseGitDiffPaths(line)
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

func parseGitDiffPaths(line string) (oldPath, newPath string) {
	rest := strings.TrimPrefix(line, "diff --git ")
	oldPart, newPart, ok := strings.Cut(rest, " b/")
	if !ok {
		return "", ""
	}
	return normalizeRepoPath(strings.TrimPrefix(oldPart, "a/")), normalizeRepoPath(newPart)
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
	lower := strings.ToLower(normalizeRepoPath(relPath))
	var domains []string
	add := func(tag string) {
		if !slices.Contains(domains, tag) {
			domains = append(domains, tag)
		}
	}

	if IsDependencyManifest(lower) {
		add("deps")
	}
	if isDocDomainPath(lower) {
		add("docs")
	}
	if isTestDomainPath(lower) {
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
	return strings.HasSuffix(lower, ".md") ||
		strings.HasSuffix(lower, ".rst") ||
		(strings.HasSuffix(lower, ".txt") && !IsDependencyManifest(lower))
}

func isTestDomainPath(lower string) bool {
	base := path.Base(lower)
	return strings.HasSuffix(lower, "_test.go") ||
		containsAny(lower, ".test.", ".spec.", "/test/", "/tests/", "__tests__/") ||
		strings.HasPrefix(base, "test_")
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
			_, newP := parseGitDiffPaths(line)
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
