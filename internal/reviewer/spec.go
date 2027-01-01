package reviewer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/hryang/code-review/internal/diffpack"
	"github.com/hryang/code-review/internal/procgroup"
	"github.com/hryang/code-review/internal/protocol"
)

const (
	maxSpecCandidates = 5
	maxFrontmatterBuf = 8 * 1024
	maxCommitLogLines = 50
)

var (
	ticketRefPattern = regexp.MustCompile(`(?i)(?:#(\d+)|(?:ticket|issue)[-_/\s]+(\d+)|([a-z][a-z0-9]+-\d+))`)
	slugSplitPattern = regexp.MustCompile(`[^a-z0-9]+`)
)

var branchStopWords = map[string]bool{
	"feat":                 true,
	"feature":              true,
	"fix":                  true,
	"bugfix":               true,
	"hotfix":               true,
	"chore":                true,
	"docs":                 true,
	"doc":                  true,
	"refactor":             true,
	"test":                 true,
	verificationTestsScope: true,
	"branch":               true,
	"ticket":               true,
	"issue":                true,
	"wip":                  true,
	"main":                 true,
	"master":               true,
	"develop":              true,
	"dev":                  true,
	"head":                 true,
	"add":                  true,
	"update":               true,
	"with":                 true,
	"from":                 true,
	"into":                 true,
	"for":                  true,
	"and":                  true,
	"the":                  true,
}

// SpecDiscovery captures the outcome of four-tier repo-wide spec resolution.
type SpecDiscovery struct {
	Found            bool
	Paths            []string
	ResolvedSpecPath string
	Tier             int
	Warning          *protocol.Warning
}

// DiscoverSpecs resolves design/requirement specification documents using strict
// four-tier priority without ever fabricating a synthetic spec from the diff:
//  1. Explicit --spec flag or cfg.SpecPaths
//  2. Design/requirement *.md files added or modified in the current NetDiff
//  3. Repo-wide tracked *.md files matching branch slug or commit ticket refs
//  4. Not found (returns Found: false with WarningSpecSourceNotFound)
func DiscoverSpecs(
	ctx context.Context,
	repoRoot, baseRef, explicitFlag string,
	cfgSpecPaths, changedFiles []string,
) SpecDiscovery {
	root := filepath.Clean(repoRoot)

	// Tier 1: explicit --spec flag or configured spec_paths.
	if paths := resolveTier1Specs(root, explicitFlag, cfgSpecPaths); len(paths) > 0 {
		return SpecDiscovery{
			Found:            true,
			Paths:            paths,
			ResolvedSpecPath: paths[0],
			Tier:             1,
		}
	}

	// Tier 2: design/requirement *.md modified/added in current NetDiff.
	if paths := resolveTier2Specs(root, changedFiles); len(paths) > 0 {
		return SpecDiscovery{
			Found:            true,
			Paths:            paths,
			ResolvedSpecPath: paths[0],
			Tier:             2,
		}
	}

	// Tier 3: repo-wide tracked *.md matched against branch slug or commit refs.
	if paths := resolveTier3Specs(ctx, root, baseRef); len(paths) > 0 {
		return SpecDiscovery{
			Found:            true,
			Paths:            paths,
			ResolvedSpecPath: paths[0],
			Tier:             3,
		}
	}

	// Tier 4: absent — never fabricate a synthetic spec from the diff.
	return SpecDiscovery{
		Found: false,
		Tier:  0,
		Warning: &protocol.Warning{
			Code:    protocol.WarningSpecSourceNotFound,
			Lens:    lensIDSpec,
			Message: "No spec document found via --spec, config spec_paths, modified design docs, or repo-wide tracked *.md matching. Use --spec <path> to specify an existing document or run /to-spec to author a spec first; the spec lens was skipped and no synthetic spec was fabricated.",
		},
	}
}

// DiscoverTouchedSpecPaths returns candidate Spec documents among changedFiles
// using the same Tier 2 auto-discovery heuristic as Round 1 (max 5, ranked).
func DiscoverTouchedSpecPaths(repoRoot string, changedFiles []string) []string {
	return resolveTier2Specs(repoRoot, changedFiles)
}

func resolveTier1Specs(repoRoot, explicitFlag string, cfgSpecPaths []string) []string {
	if trimmed := strings.TrimSpace(explicitFlag); trimmed != "" {
		if rel, ok := resolveExistingSpecPath(repoRoot, trimmed); ok {
			return []string{rel}
		}
	}

	var found []string
	seen := make(map[string]bool, len(cfgSpecPaths))
	for _, raw := range cfgSpecPaths {
		rel, ok := resolveExistingSpecPath(repoRoot, raw)
		if !ok || seen[rel] {
			continue
		}
		seen[rel] = true
		found = append(found, rel)
		if len(found) >= maxSpecCandidates {
			break
		}
	}
	return found
}

func resolveExistingSpecPath(repoRoot, raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false
	}

	var full string
	var rel string
	if filepath.IsAbs(trimmed) {
		full = filepath.Clean(trimmed)
		if r, err := filepath.Rel(repoRoot, full); err == nil && !strings.HasPrefix(r, "..") {
			rel = filepath.ToSlash(r)
		} else {
			rel = filepath.ToSlash(full)
		}
	} else {
		rel = normalizeRepoPath(trimmed)
		full = filepath.Clean(filepath.Join(repoRoot, filepath.FromSlash(rel)))
	}

	info, err := os.Stat(full)
	if err != nil || info.IsDir() {
		return "", false
	}
	return rel, true
}

func resolveTier2Specs(repoRoot string, changedFiles []string) []string {
	seen := make(map[string]bool)
	candidates := make([]string, 0)
	for _, raw := range changedFiles {
		rel := normalizeRepoPath(raw)
		if !isCandidateSpecFile(rel) || seen[rel] {
			continue
		}
		full := filepath.Clean(filepath.Join(repoRoot, filepath.FromSlash(rel)))
		info, err := os.Stat(full)
		if err != nil || info.IsDir() || !isTier2SpecCandidate(rel, full) {
			continue
		}
		seen[rel] = true
		candidates = append(candidates, rel)
	}
	if len(candidates) == 0 {
		return nil
	}

	slices.SortFunc(candidates, func(a, b string) int {
		pa, pb := specPathPriority(a), specPathPriority(b)
		if pa != pb {
			return pb - pa
		}
		return strings.Compare(a, b)
	})
	if len(candidates) > maxSpecCandidates {
		candidates = candidates[:maxSpecCandidates]
	}
	return candidates
}

type scoredSpec struct {
	path  string
	score int
}

func resolveTier3Specs(ctx context.Context, repoRoot, baseRef string) []string {
	tracked, err := listTrackedMarkdown(ctx, repoRoot)
	if err != nil || len(tracked) == 0 {
		return nil
	}

	branch := readCurrentBranch(ctx, repoRoot)
	commitLog := readCommitLog(ctx, repoRoot, baseRef)
	signals := extractSpecSignals(branch, commitLog)
	if len(signals.branchTokens) == 0 && len(signals.commitTokens) == 0 && len(signals.ticketRefs) == 0 {
		return nil
	}

	scored := make([]scoredSpec, 0)
	for _, rel := range tracked {
		if !isCandidateSpecFile(rel) {
			continue
		}
		full := filepath.Clean(filepath.Join(repoRoot, filepath.FromSlash(rel)))
		frontmatter, h1 := readMarkdownMetadata(full)
		score := scoreSpecCandidate(rel, frontmatter, h1, &signals)
		if score > 0 {
			scored = append(scored, scoredSpec{path: rel, score: score})
		}
	}
	if len(scored) == 0 {
		return nil
	}

	slices.SortFunc(scored, func(a, b scoredSpec) int {
		if a.score != b.score {
			return b.score - a.score
		}
		return strings.Compare(a.path, b.path)
	})

	limit := min(len(scored), maxSpecCandidates)
	out := make([]string, limit)
	for i := range limit {
		out[i] = scored[i].path
	}
	return out
}

type specSignals struct {
	branchTokens []string
	commitTokens []string
	ticketRefs   []string
}

func extractSpecSignals(branch, commitLog string) specSignals {
	var sig specSignals
	branchLower := strings.ToLower(strings.TrimSpace(branch))
	if branchLower != "" && branchLower != "head" && !branchStopWords[branchLower] {
		sig.branchTokens = tokenizeSlug(branchLower, 3)
		sig.ticketRefs = append(sig.ticketRefs, extractTicketRefs(branchLower)...)
	}

	if strings.TrimSpace(commitLog) != "" {
		sig.ticketRefs = append(sig.ticketRefs, extractTicketRefs(commitLog)...)
		sig.commitTokens = tokenizeSlug(strings.ToLower(commitLog), 4)
	}

	sig.branchTokens = dedupeStrings(sig.branchTokens)
	sig.commitTokens = dedupeStrings(sig.commitTokens)
	sig.ticketRefs = dedupeStrings(sig.ticketRefs)
	return sig
}

func extractTicketRefs(text string) []string {
	matches := ticketRefPattern.FindAllStringSubmatch(text, -1)
	refs := make([]string, 0, len(matches))
	for _, m := range matches {
		for _, g := range m[1:] {
			if g != "" {
				refs = append(refs, strings.ToLower(g))
			}
		}
	}
	return refs
}

func tokenizeSlug(text string, minLen int) []string {
	parts := slugSplitPattern.Split(text, -1)
	tokens := make([]string, 0, len(parts))
	for _, p := range parts {
		if len(p) < minLen || branchStopWords[p] {
			continue
		}
		tokens = append(tokens, p)
	}
	return tokens
}

func scoreSpecCandidate(relPath, frontmatter, h1 string, sig *specSignals) int {
	pathLower := strings.ToLower(relPath)
	baseLower := strings.ToLower(path.Base(relPath))
	fmLower := strings.ToLower(frontmatter)
	h1Lower := strings.ToLower(h1)

	score := 0
	for _, ref := range sig.ticketRefs {
		if containsWordToken(baseLower, ref) || containsWordToken(pathLower, ref) {
			score += 10
		}
		if containsWordToken(fmLower, ref) {
			score += 8
		}
		if containsWordToken(h1Lower, ref) {
			score += 8
		}
	}

	for _, tok := range sig.branchTokens {
		if strings.Contains(baseLower, tok) {
			score += 5
		} else if strings.Contains(pathLower, tok) {
			score += 3
		}
		if strings.Contains(fmLower, tok) {
			score += 3
		}
		if strings.Contains(h1Lower, tok) {
			score += 4
		}
	}

	for _, tok := range sig.commitTokens {
		if strings.Contains(baseLower, tok) {
			score += 3
		}
		if strings.Contains(fmLower, tok) {
			score += 2
		}
		if strings.Contains(h1Lower, tok) {
			score += 2
		}
	}

	if score > 0 {
		score += specPathPriority(relPath)
	}
	return score
}

func containsWordToken(haystack, token string) bool {
	if haystack == "" || token == "" {
		return false
	}
	parts := slugSplitPattern.Split(haystack, -1)
	return slices.Contains(parts, token)
}

func isCandidateSpecFile(relPath string) bool {
	norm := normalizeRepoPath(relPath)
	lower := strings.ToLower(norm)
	if !strings.HasSuffix(lower, ".md") {
		return false
	}
	if strings.HasPrefix(lower, ".review/") || strings.Contains(lower, "/.review/") {
		return false
	}
	if diffpack.IsTestFixtureDocPath(norm) || diffpack.IsExemptNarrativeDocPath(norm) || diffpack.IsGovernanceDocBasename(norm) {
		return false
	}
	return true
}

func isTier2SpecCandidate(rel, full string) bool {
	if isADRPath(rel) {
		return false
	}
	if specPathPriority(rel) > 0 {
		return true
	}
	return diffpack.HasDesignDocMarkers(readBoundedFile(full, maxFrontmatterBuf))
}

func specPathPriority(relPath string) int {
	lower := strings.ToLower(relPath)
	priority := 0
	for _, dir := range []string{"docs/specs/", "specs/", "rfcs/", "proposals/", "design/"} {
		if strings.Contains(lower, dir) {
			priority += 2
			break
		}
	}
	base := strings.ToLower(path.Base(relPath))
	for _, kw := range []string{lensIDSpec, "rfc", "design", "proposal"} {
		if strings.Contains(base, kw) {
			priority++
			break
		}
	}
	return priority
}

func readMarkdownMetadata(fullPath string) (frontmatter, h1 string) {
	clean := filepath.Clean(fullPath)
	f, err := os.Open(clean)
	if err != nil {
		return "", ""
	}
	defer func() {
		_ = f.Close()
	}()

	buf := make([]byte, maxFrontmatterBuf)
	n, _ := f.Read(buf)
	if n == 0 {
		return "", ""
	}
	text := strings.ReplaceAll(string(buf[:n]), "\r\n", "\n")
	lines := strings.Split(text, "\n")

	startIdx := 0
	if len(lines) > 0 && strings.TrimSpace(lines[0]) == tripleDash {
		for i := 1; i < len(lines); i++ {
			if strings.TrimSpace(lines[i]) == tripleDash {
				frontmatter = strings.Join(lines[1:i], "\n")
				startIdx = i + 1
				break
			}
		}
	}

	for i := startIdx; i < len(lines); i++ {
		trimmed := strings.TrimSpace(lines[i])
		if heading, ok := strings.CutPrefix(trimmed, "# "); ok {
			h1 = strings.TrimSpace(heading)
			break
		}
	}
	return frontmatter, h1
}

func listTrackedMarkdown(ctx context.Context, repoRoot string) ([]string, error) {
	out, err := gitCommandOutput(ctx, repoRoot, "ls-files", "-z", "--", "*.md")
	if err != nil {
		return nil, err
	}
	raw := bytes.Split(out, []byte{0})
	files := make([]string, 0, len(raw))
	for _, tok := range raw {
		if len(tok) == 0 {
			continue
		}
		files = append(files, normalizeRepoPath(string(tok)))
	}
	return files, nil
}

func readCurrentBranch(ctx context.Context, repoRoot string) string {
	out, err := gitCommandOutput(ctx, repoRoot, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func readCommitLog(ctx context.Context, repoRoot, baseRef string) string {
	limit := fmt.Sprintf("-n%d", maxCommitLogLines)
	if strings.TrimSpace(baseRef) != "" {
		revRange := strings.TrimSpace(baseRef) + "..HEAD"
		if out, err := gitCommandOutput(ctx, repoRoot, "log", revRange, "--oneline", limit); err == nil {
			return strings.TrimSpace(string(out))
		}
	}
	out, err := gitCommandOutput(ctx, repoRoot, "log", "--oneline", "-n10")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func gitCommandOutput(ctx context.Context, repoRoot string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	procgroup.Configure(cmd, 0)
	cmd.Dir = filepath.Clean(repoRoot)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, fmt.Errorf("git %s timed out: %w", strings.Join(args, " "), ctx.Err())
		}
		return nil, fmt.Errorf("git %s failed: %s: %w", strings.Join(args, " "), strings.TrimSpace(stderr.String()), err)
	}
	return stdout.Bytes(), nil
}

func normalizeRepoPath(p string) string {
	return diffpack.NormalizeRepoPath(p)
}

func dedupeStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

const tripleDash = "---"

func isADRPath(relPath string) bool {
	lower := strings.ToLower(normalizeRepoPath(relPath))
	if strings.Contains(lower, "/adr/") || strings.HasPrefix(lower, "adr/") || strings.Contains(lower, "docs/adr/") {
		return true
	}
	base := path.Base(lower)
	return strings.HasPrefix(base, "adr-") || strings.HasPrefix(base, "adr_")
}

func readBoundedFile(fullPath string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	f, err := os.Open(filepath.Clean(fullPath))
	if err != nil {
		return ""
	}
	defer func() {
		_ = f.Close()
	}()
	buf := make([]byte, maxBytes)
	n, _ := f.Read(buf)
	if n <= 0 {
		return ""
	}
	return string(buf[:n])
}
