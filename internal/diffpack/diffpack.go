// Package diffpack implements language-agnostic, lossless whole-file Unified Diff
// tiering (T0 design/manifest, T1 production, T2A lockfiles, T2B tests), byte-budgeted
// packing with exact patch line-range indexes, and UTF-8-safe truncation helpers.
package diffpack

import (
	"path"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	// MaxArchInlineDiffBytes is the 160 KiB lossless first-turn inline diff budget for architecture.
	MaxArchInlineDiffBytes = 160 * 1024
	// BatchDeferArchMaxBytes is the 128 KiB threshold (80% of 160 KiB) below which pure-code
	// package batches defer architecture review to holistic_final.
	BatchDeferArchMaxBytes = 128 * 1024
	// MaxArchAuthorityDocsBytes is the 32 KiB inline budget for unchanged binding canonical docs and ADRs.
	MaxArchAuthorityDocsBytes = 32 * 1024
)

// Tier classifies a changed file solely from language-agnostic path conventions.
type Tier int

const (
	// TierT0DesignOrManifest covers design/spec/governance docs, interface contracts, and build manifests.
	TierT0DesignOrManifest Tier = iota
	// TierT1Production covers all non-lockfile, non-test, non-doc source files in any language.
	TierT1Production
	// TierT2ALockfile covers package-manager lockfiles and checksum manifests.
	TierT2ALockfile
	// TierT2BTest covers non-document test source files.
	TierT2BTest
)

var lockfileBasenames = map[string]bool{
	"go.sum":              true,
	"go.work.sum":         true,
	"package-lock.json":   true,
	"npm-shrinkwrap.json": true,
	"pnpm-lock.yaml":      true,
	"yarn.lock":           true,
	"bun.lock":            true,
	"bun.lockb":           true,
	"cargo.lock":          true,
	"poetry.lock":         true,
	"uv.lock":             true,
	"pipfile.lock":        true,
	"pdm.lock":            true,
	"gemfile.lock":        true,
	"composer.lock":       true,
	"podfile.lock":        true,
	"packages.lock.json":  true,
	"gradle.lockfile":     true,
	"flake.lock":          true,
	"mix.lock":            true,
	"pubspec.lock":        true,
}

var manifestBasenames = map[string]bool{
	"go.mod":              true,
	"go.work":             true,
	"package.json":        true,
	"cargo.toml":          true,
	"pyproject.toml":      true,
	"setup.py":            true,
	"setup.cfg":           true,
	"gemfile":             true,
	"composer.json":       true,
	"pom.xml":             true,
	"build.gradle":        true,
	"build.gradle.kts":    true,
	"settings.gradle":     true,
	"settings.gradle.kts": true,
	"cmakelists.txt":      true,
	"makefile":            true,
	"gnumakefile":         true,
	"build.bazel":         true,
	"workspace":           true,
	"dockerfile":          true,
	"docker-compose.yml":  true,
	"docker-compose.yaml": true,
	"turbo.json":          true,
	"pnpm-workspace.yaml": true,
	"tsconfig.json":       true,
}

var contractExts = map[string]bool{
	".proto":   true,
	".graphql": true,
	".gql":     true,
	".sql":     true,
}

var docExts = map[string]bool{
	".md":   true,
	".rst":  true,
	".adoc": true,
	".txt":  true,
}

// FileSlice holds one verbatim per-file Unified Diff block and its 1-based line
// range within the original snapshot patch file.
type FileSlice struct {
	Path         string
	OldPath      string
	Status       string
	AddedLines   int
	DeletedLines int
	StartLine    int
	EndLine      int
	RawPatch     string
	Tier         Tier
}

// OmittedFile records a production or design file not fully inlined along with
// its exact 1-based line range inside snapshot_patch_path.
type OmittedFile struct {
	Path         string
	Status       string
	AddedLines   int
	DeletedLines int
	StartLine    int
	EndLine      int
	Boilerplate  bool
}

// PackOptions configures lossless whole-file packing for architecture prompts.
type PackOptions struct {
	MaxBytes         int
	ExplicitT0       map[string]bool
	PriorityDirs     map[string]bool
	PriorityFiles    map[string]bool
	ArchCoveredPaths map[string]bool
}

// PackedDiff holds the packed inline body, completeness indicator, excluded counts,
// and exact patch line-range index for any omitted files.
type PackedDiff struct {
	InlineBody        string
	Complete          bool
	ExcludedLockfiles int
	ExcludedTests     int
	Omitted           []OmittedFile
}

// NormalizeRepoPath unquotes Git C-quoted path tokens if needed, converts
// backslashes to forward slashes, cleans the path, and trims leading "./" and "/".
func NormalizeRepoPath(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) >= 2 && trimmed[0] == '"' && trimmed[len(trimmed)-1] == '"' {
		if unq, err := strconv.Unquote(trimmed); err == nil {
			trimmed = unq
		}
	}
	trimmed = strings.ReplaceAll(strings.TrimSpace(trimmed), `\`, "/")
	trimmed = strings.TrimPrefix(trimmed, "./")
	trimmed = strings.TrimPrefix(trimmed, "/")
	if trimmed == "" {
		return ""
	}
	cleaned := path.Clean(trimmed)
	cleaned = strings.TrimPrefix(cleaned, "./")
	cleaned = strings.TrimPrefix(cleaned, "/")
	return cleaned
}

// IsLockfilePath reports whether relPath names a package-manager lockfile or checksum manifest.
func IsLockfilePath(relPath string) bool {
	norm := NormalizeRepoPath(relPath)
	if norm == "" {
		return false
	}
	return lockfileBasenames[strings.ToLower(path.Base(norm))]
}

// IsManifestPath reports whether relPath names a build or dependency manifest (non-lockfile).
func IsManifestPath(relPath string) bool {
	norm := NormalizeRepoPath(relPath)
	if norm == "" {
		return false
	}
	base := strings.ToLower(path.Base(norm))
	if manifestBasenames[base] {
		return true
	}
	return strings.HasPrefix(base, "requirements") && strings.HasSuffix(base, ".txt")
}

// IsNonDesignDocPath reports whether relPath names non-design boilerplate documentation
// (CHANGELOG, LICENSE*, COPYING* with no extension or a doc extension).
func IsNonDesignDocPath(relPath string) bool {
	norm := NormalizeRepoPath(relPath)
	ext := strings.ToLower(path.Ext(norm))
	if norm == "" || (ext != "" && !docExts[ext]) {
		return false
	}
	s := strings.TrimSuffix(strings.ToLower(path.Base(norm)), ext)
	return s == "changelog" || s == "license" || s == "copying" ||
		strings.HasPrefix(s, "license-") || strings.HasPrefix(s, "license_") ||
		strings.HasPrefix(s, "copying-") || strings.HasPrefix(s, "copying_")
}

// IsDocPath reports whether relPath names a documentation file (.md, .rst, .adoc, .txt)
// excluding manifests and lockfiles.
func IsDocPath(relPath string) bool {
	norm := NormalizeRepoPath(relPath)
	if norm == "" || IsLockfilePath(norm) || IsManifestPath(norm) {
		return false
	}
	return docExts[strings.ToLower(path.Ext(norm))]
}

// IsTestCodePath reports whether relPath names a non-document test source file across languages.
// Directory matching on spec/ is restricted to Ruby .rb files so production packages like
// internal/spec/engine.go or api/spec/v3.yaml are never misclassified as tests.
func IsTestCodePath(relPath string) bool {
	norm := NormalizeRepoPath(relPath)
	if norm == "" || IsLockfilePath(norm) || IsManifestPath(norm) || IsDocPath(norm) {
		return false
	}
	lower := strings.ToLower(norm)
	base := path.Base(lower)
	if strings.Contains(base, "_test.") ||
		strings.Contains(base, "_tests.") ||
		strings.Contains(base, ".test.") ||
		strings.Contains(base, ".spec.") ||
		strings.HasPrefix(base, "test_") ||
		strings.HasSuffix(base, "_spec.rb") {
		return true
	}
	if strings.HasPrefix(lower, "test/") ||
		strings.HasPrefix(lower, "tests/") ||
		strings.HasPrefix(lower, "__tests__/") ||
		strings.Contains(lower, "/test/") ||
		strings.Contains(lower, "/tests/") ||
		strings.Contains(lower, "/__tests__/") {
		return true
	}
	if path.Ext(lower) == ".rb" {
		return strings.HasPrefix(lower, "spec/") || strings.Contains(lower, "/spec/")
	}
	return false
}

// IsContractPath reports whether relPath names a non-test schema or interface contract file.
func IsContractPath(relPath string) bool {
	norm := NormalizeRepoPath(relPath)
	if norm == "" || IsLockfilePath(norm) || IsDocPath(norm) || IsTestCodePath(norm) {
		return false
	}
	lower := strings.ToLower(norm)
	if contractExts[path.Ext(lower)] {
		return true
	}
	base := path.Base(lower)
	return strings.Contains(base, "openapi") || strings.Contains(base, "swagger")
}

// ClassifyPath assigns a language-agnostic Tier using strict precedence:
// lockfiles (T2A) -> explicit T0 -> non-design docs (T1, deprioritized) -> design docs/manifests (T0) ->
// test code (T2B) -> contracts (T0) -> default production source fallback (T1).
func ClassifyPath(relPath string, explicitT0 map[string]bool) Tier {
	norm := NormalizeRepoPath(relPath)
	if norm == "" {
		return TierT1Production
	}
	lower := strings.ToLower(norm)

	if IsLockfilePath(norm) {
		return TierT2ALockfile
	}
	if explicitT0 != nil && (explicitT0[norm] || explicitT0[lower]) {
		return TierT0DesignOrManifest
	}
	if IsNonDesignDocPath(norm) {
		return TierT1Production
	}
	if IsDocPath(norm) || IsManifestPath(norm) {
		return TierT0DesignOrManifest
	}
	if IsTestCodePath(norm) {
		return TierT2BTest
	}
	if IsContractPath(norm) {
		return TierT0DesignOrManifest
	}
	return TierT1Production
}

// SplitUnifiedDiff splits netDiff strictly on "diff --git " boundaries while
// preserving every hunk byte verbatim and recording 1-based inclusive StartLine..EndLine.
func SplitUnifiedDiff(netDiff string, explicitT0Paths map[string]bool) []FileSlice {
	if strings.TrimSpace(netDiff) == "" {
		return nil
	}

	var out []FileSlice
	var cur *FileSlice
	var buf strings.Builder
	inHunk := false
	lineNo := 0

	flush := func() {
		if cur == nil {
			return
		}
		cur.RawPatch = buf.String()
		cur.Tier = ClassifyPath(cur.Path, explicitT0Paths)
		out = append(out, *cur)
		buf.Reset()
		cur = nil
		inHunk = false
	}

	pos := 0
	for pos < len(netDiff) {
		nl := strings.IndexByte(netDiff[pos:], '\n')
		var lineWithNL, line string
		if nl >= 0 {
			lineWithNL = netDiff[pos : pos+nl+1]
			line = netDiff[pos : pos+nl]
			pos += nl + 1
		} else {
			lineWithNL = netDiff[pos:]
			line = lineWithNL
			pos = len(netDiff)
		}
		lineNo++

		if strings.HasPrefix(line, "diff --git ") {
			flush()
			oldP, newP := ParseGitDiffPaths(line)
			target := newP
			if target == "" {
				target = oldP
			}
			cur = &FileSlice{
				Path:      target,
				OldPath:   oldP,
				Status:    "M",
				StartLine: lineNo,
				EndLine:   lineNo,
			}
			buf.WriteString(lineWithNL)
			continue
		}
		if cur == nil {
			continue
		}
		cur.EndLine = lineNo
		buf.WriteString(lineWithNL)
		inHunk = updateSliceMetadata(cur, line, inHunk)
	}
	flush()
	return out
}

func updateSliceMetadata(cur *FileSlice, line string, inHunk bool) bool {
	switch {
	case strings.HasPrefix(line, "new file mode "):
		cur.Status = "A"
	case strings.HasPrefix(line, "deleted file mode "):
		cur.Status = "D"
	case strings.HasPrefix(line, "rename from "):
		cur.OldPath = NormalizeRepoPath(strings.TrimPrefix(line, "rename from "))
	case strings.HasPrefix(line, "rename to "):
		cur.Path = NormalizeRepoPath(strings.TrimPrefix(line, "rename to "))
		cur.Status = "R"
	case strings.HasPrefix(line, "@@ "):
		return true
	case inHunk && line != "" && !strings.HasPrefix(line, `\`):
		switch line[0] {
		case '+':
			cur.AddedLines++
		case '-':
			cur.DeletedLines++
		}
	}
	return inHunk
}

func isBoilerplateSlice(s *FileSlice) bool {
	return s.Tier == TierT1Production && IsNonDesignDocPath(s.Path)
}

// TotalT0T1Bytes returns the aggregate raw diff byte size of all T0 and T1 slices.
func TotalT0T1Bytes(slicesList []FileSlice) int {
	total := 0
	for i := range slicesList {
		if (slicesList[i].Tier == TierT0DesignOrManifest || slicesList[i].Tier == TierT1Production) && !isBoilerplateSlice(&slicesList[i]) {
			total += len(slicesList[i].RawPatch)
		}
	}
	return total
}

// PackArchitectureDiff packs whole-file T0 and T1 Unified Diff slices within
// opts.MaxBytes (default 160 KiB) without stripping function bodies.
// When T0+T1 is empty and tests exist, T2B test slices are promoted so always:true
// on test-only changes still receives inline diff context.
func PackArchitectureDiff(netDiff string, opts *PackOptions) PackedDiff {
	maxBytes := MaxArchInlineDiffBytes
	var explicitT0, prioDirs, prioFiles, archCovered map[string]bool
	if opts != nil {
		if opts.MaxBytes > 0 {
			maxBytes = opts.MaxBytes
		}
		explicitT0 = opts.ExplicitT0
		prioDirs = opts.PriorityDirs
		prioFiles = opts.PriorityFiles
		archCovered = opts.ArchCoveredPaths
	}

	all := SplitUnifiedDiff(netDiff, explicitT0)
	var candidates, testSlices []FileSlice
	res := PackedDiff{Complete: true}

	for i := range all {
		s := &all[i]
		switch s.Tier {
		case TierT2ALockfile:
			res.ExcludedLockfiles++
		case TierT2BTest:
			testSlices = append(testSlices, *s)
		case TierT0DesignOrManifest, TierT1Production:
			candidates = append(candidates, *s)
		}
	}

	if len(candidates) == 0 && len(testSlices) > 0 {
		candidates = testSlices
		res.ExcludedTests = 0
	} else {
		res.ExcludedTests = len(testSlices)
	}
	if len(candidates) == 0 {
		return res
	}

	sortPackCandidates(candidates, prioDirs, prioFiles, archCovered)
	packOrderedCandidates(candidates, maxBytes, &res)
	return res
}

func sortPackCandidates(candidates []FileSlice, prioDirs, prioFiles, archCovered map[string]bool) {
	slices.SortStableFunc(candidates, func(a, b FileSlice) int {
		if cmp := boolRank(isBoilerplateSlice(&a), isBoilerplateSlice(&b)); cmp != 0 {
			return cmp
		}
		if len(archCovered) > 0 {
			if cmp := boolRank(archCovered[a.Path], archCovered[b.Path]); cmp != 0 {
				return cmp
			}
		}
		aT0 := a.Tier == TierT0DesignOrManifest
		if cmp := boolRank(!aT0, b.Tier != TierT0DesignOrManifest); cmp != 0 {
			return cmp
		}
		if !aT0 {
			if cmp := boolRank(!isPrioritySlice(&a, prioDirs, prioFiles), !isPrioritySlice(&b, prioDirs, prioFiles)); cmp != 0 {
				return cmp
			}
		}
		return strings.Compare(a.Path, b.Path)
	})
}

func boolRank(a, b bool) int {
	if a == b {
		return 0
	}
	if !a {
		return -1
	}
	return 1
}

func isPrioritySlice(s *FileSlice, prioDirs, prioFiles map[string]bool) bool {
	if prioFiles != nil && prioFiles[s.Path] {
		return true
	}
	if prioDirs != nil && prioDirs[path.Dir(s.Path)] {
		return true
	}
	return false
}

func packOrderedCandidates(candidates []FileSlice, maxBytes int, res *PackedDiff) {
	var body strings.Builder
	used := 0
	for i := range candidates {
		c := &candidates[i]
		chunk := c.RawPatch
		if used == 0 && len(chunk) > maxBytes {
			prefix, includedLines := cutLineAndUTF8Safe(chunk, maxBytes)
			body.WriteString(prefix)
			used += len(prefix)
			if !isBoilerplateSlice(c) {
				res.Complete = false
			}
			res.Omitted = append(res.Omitted, OmittedFile{
				Path:         c.Path,
				Status:       c.Status,
				AddedLines:   c.AddedLines,
				DeletedLines: c.DeletedLines,
				StartLine:    min(c.EndLine, c.StartLine+includedLines),
				EndLine:      c.EndLine,
				Boilerplate:  isBoilerplateSlice(c),
			})
			continue
		}
		if used+len(chunk) > maxBytes {
			if !isBoilerplateSlice(c) {
				res.Complete = false
			}
			appendOmitted(res, candidates[i:i+1])
			continue
		}
		body.WriteString(chunk)
		used += len(chunk)
	}
	res.InlineBody = body.String()
}

func appendOmitted(res *PackedDiff, rest []FileSlice) {
	for i := range rest {
		c := &rest[i]
		res.Omitted = append(res.Omitted, OmittedFile{
			Path:         c.Path,
			Status:       c.Status,
			AddedLines:   c.AddedLines,
			DeletedLines: c.DeletedLines,
			StartLine:    c.StartLine,
			EndLine:      c.EndLine,
			Boilerplate:  isBoilerplateSlice(c),
		})
	}
}

func cutLineAndUTF8Safe(s string, maxBytes int) (prefix string, fullLines int) {
	if len(s) <= maxBytes || maxBytes <= 0 {
		if maxBytes <= 0 {
			return "", 0
		}
		return s, strings.Count(s, "\n")
	}
	cut := strings.LastIndexByte(s[:maxBytes], '\n')
	if cut >= 0 {
		prefix = s[:cut+1]
		return prefix, strings.Count(prefix, "\n")
	}
	cut = maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut], 0
}

// TruncateUTF8LineSafe truncates s to at most maxBytes at a newline or UTF-8 rune boundary.
func TruncateUTF8LineSafe(s string, maxBytes int) string {
	prefix, _ := cutLineAndUTF8Safe(s, maxBytes)
	return prefix
}

// ParseGitDiffPaths extracts normalized old/new repository paths from a "diff --git " header,
// supporting standard unquoted headers, symmetric paths with spaces, and Git C-quoted paths.
func ParseGitDiffPaths(line string) (oldPath, newPath string) {
	rest := strings.TrimPrefix(line, "diff --git ")
	if strings.ContainsRune(rest, '"') {
		tok1, rem, ok1 := takeGitPathToken(rest)
		tok2, _, ok2 := takeGitPathToken(rem)
		if ok1 && ok2 {
			return stripGitPrefixAndNorm(tok1, "a/"), stripGitPrefixAndNorm(tok2, "b/")
		}
	}
	// Symmetric unquoted path fallback (handles spaces when old == new).
	const sep = " b/"
	if strings.HasPrefix(rest, "a/") {
		body := rest[2:]
		if len(body) > len(sep) && (len(body)-len(sep))%2 == 0 {
			half := (len(body) - len(sep)) / 2
			if body[half:half+len(sep)] == sep && body[:half] == body[half+len(sep):] {
				norm := NormalizeRepoPath(body[:half])
				return norm, norm
			}
		}
	}
	oldPart, newPart, ok := strings.Cut(rest, sep)
	if !ok {
		return "", ""
	}
	return stripGitPrefixAndNorm(oldPart, "a/"), NormalizeRepoPath(newPart)
}

func takeGitPathToken(s string) (tok, rest string, ok bool) {
	trimmed := strings.TrimLeft(s, " \t")
	if trimmed == "" {
		return "", "", false
	}
	if trimmed[0] == '"' {
		for i := 1; i < len(trimmed); i++ {
			if trimmed[i] == '\\' && i+1 < len(trimmed) {
				i++
				continue
			}
			if trimmed[i] == '"' {
				raw := trimmed[:i+1]
				if unq, err := strconv.Unquote(raw); err == nil {
					return unq, trimmed[i+1:], true
				}
				return raw[1 : len(raw)-1], trimmed[i+1:], true
			}
		}
		return "", "", false
	}
	sp := strings.IndexAny(trimmed, " \t")
	if sp < 0 {
		return trimmed, "", true
	}
	return trimmed[:sp], trimmed[sp:], true
}

func stripGitPrefixAndNorm(raw, prefix string) string {
	return NormalizeRepoPath(strings.TrimPrefix(raw, prefix))
}
