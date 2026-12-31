// Package diffpack implements language-agnostic, lossless whole-file Unified Diff
// tiering (T0 design/manifest, T1 production, T2A lockfiles, T2B tests), byte-budgeted
// packing with exact patch line-range indexes, and UTF-8-safe truncation helpers.
package diffpack

import (
	"cmp"
	"path"
	"slices"
	"strconv"
	"strings"
)

const (
	// MaxArchInlineDiffBytes is the 160 KiB effective-byte lossless first-turn inline diff budget for architecture.
	MaxArchInlineDiffBytes = 160 * 1024
	// MaxArchInlineDiffRawBytes is the 240 KiB (1.5x) physical UTF-8 byte ceiling for inline architecture diffs.
	MaxArchInlineDiffRawBytes = 240 * 1024
	// MaxArchAuthorityDocsBytes is the 32 KiB effective-byte inline budget for unchanged binding canonical docs and ADRs.
	MaxArchAuthorityDocsBytes = 32 * 1024
	// MaxArchAuthorityDocsRawBytes is the 48 KiB (1.5x) physical UTF-8 byte ceiling for unchanged authority docs.
	MaxArchAuthorityDocsRawBytes = 48 * 1024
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
	"package.resolved":    true,
	"module.bazel.lock":   true,
	"conan.lock":          true,
	"deno.lock":           true,
}

var manifestBasenames = map[string]bool{
	"go.mod":                   true,
	"go.work":                  true,
	"package.json":             true,
	"cargo.toml":               true,
	"pyproject.toml":           true,
	"setup.py":                 true,
	"setup.cfg":                true,
	"gemfile":                  true,
	"composer.json":            true,
	"pom.xml":                  true,
	"build.gradle":             true,
	"build.gradle.kts":         true,
	"settings.gradle":          true,
	"settings.gradle.kts":      true,
	"build.sbt":                true,
	"project.clj":              true,
	"deps.edn":                 true,
	"cmakelists.txt":           true,
	"meson.build":              true,
	"meson_options.txt":        true,
	"conanfile.txt":            true,
	"conanfile.py":             true,
	"vcpkg.json":               true,
	"makefile":                 true,
	"gnumakefile":              true,
	"justfile":                 true,
	"taskfile.yml":             true,
	"taskfile.yaml":            true,
	"procfile":                 true,
	"build.bazel":              true,
	"workspace":                true,
	"workspace.bazel":          true,
	"module.bazel":             true,
	"package.swift":            true,
	"mix.exs":                  true,
	"pubspec.yaml":             true,
	"flake.nix":                true,
	"dockerfile":               true,
	"containerfile":            true,
	"docker-compose.yml":       true,
	"docker-compose.yaml":      true,
	"jenkinsfile":              true,
	"turbo.json":               true,
	"nx.json":                  true,
	"lerna.json":               true,
	"deno.json":                true,
	"deno.jsonc":               true,
	"jsr.json":                 true,
	"pnpm-workspace.yaml":      true,
	"tsconfig.json":            true,
	"directory.build.props":    true,
	"directory.build.targets":  true,
	"directory.packages.props": true,
	"nuget.config":             true,
	"global.json":              true,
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
	MaxRawBytes      int
	ExplicitT0       map[string]bool
	PriorityDirs     map[string]bool
	PriorityFiles    map[string]bool
	ArchCoveredPaths map[string]bool
	PinnedPaths      map[string]bool
}

// PackedDiff holds the packed inline body, completeness indicator, excluded counts,
// and exact patch line-range index for any omitted files.
type PackedDiff struct {
	InlineBody        string
	Complete          bool
	ExcludedLockfiles int
	ExcludedTests     int
	ExcludedDocs      int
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
	if (strings.HasPrefix(base, "requirements") || strings.HasPrefix(base, "constraints")) && strings.HasSuffix(base, ".txt") {
		return true
	}
	return hasAnySuffix(base, ".csproj", ".fsproj", ".vbproj", ".sln", ".slnx")
}

func hasAnySuffix(s string, suffixes ...string) bool {
	for _, suf := range suffixes {
		if strings.HasSuffix(s, suf) {
			return true
		}
	}
	return false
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
	if hasCamelCaseTestSuffix(path.Base(norm)) {
		return true
	}
	if hasTestDirSegment(lower) {
		return true
	}
	if path.Ext(lower) == ".rb" {
		return strings.HasPrefix(lower, "spec/") || strings.Contains(lower, "/spec/")
	}
	return false
}

func hasCamelCaseTestSuffix(rawBase string) bool {
	ext := path.Ext(rawBase)
	if ext == "" {
		return false
	}
	stem := strings.TrimSuffix(rawBase, ext)
	for _, suf := range []string{"Tests", "Test"} {
		if strings.HasSuffix(stem, suf) && len(stem) > len(suf) {
			prev := stem[len(stem)-len(suf)-1]
			if isASCIIAlnum(prev) {
				return true
			}
		}
	}
	return false
}

func isASCIIAlnum(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

func hasTestDirSegment(normLower string) bool {
	dir := path.Dir(normLower)
	if dir == "." {
		return false
	}
	for seg := range strings.SplitSeq(dir, "/") {
		if seg == "test" || seg == "tests" || seg == "__tests__" ||
			strings.HasSuffix(seg, ".test") || strings.HasSuffix(seg, ".tests") ||
			strings.HasSuffix(seg, "unittests") || strings.HasSuffix(seg, "integrationtests") {
			return true
		}
	}
	return false
}

// CohesiveStem returns a language-agnostic lowercase grouping stem that pairs
// production source files with their companion test files in the same directory.
func CohesiveStem(relPath string) string {
	rawBase := path.Base(NormalizeRepoPath(relPath))
	ext := path.Ext(rawBase)
	stem := strings.TrimSuffix(rawBase, ext)
	for _, suf := range []string{"Tests", "Test"} {
		if strings.HasSuffix(stem, suf) && len(stem) > len(suf) && isASCIIAlnum(stem[len(stem)-len(suf)-1]) {
			stem = strings.TrimSuffix(stem, suf)
			break
		}
	}
	lower := strings.ToLower(stem)
	if strings.HasPrefix(lower, "test_") && len(lower) > len("test_") {
		return strings.TrimPrefix(lower, "test_")
	}
	for _, suf := range []string{"_tests", "_test", "_spec", ".test", ".spec"} {
		if strings.HasSuffix(lower, suf) && len(lower) > len(suf) {
			return strings.TrimSuffix(lower, suf)
		}
	}
	return lower
}

// IsContractPath reports whether relPath names a non-test schema or interface
// contract file. Test, fixture, snapshot, and mock paths are excluded; a
// .spec. suffix is allowed only for contract candidates such as
// api/openapi.spec.yaml.
func IsContractPath(relPath string) bool { //nolint:gocyclo // explicit contract-vs-fixture precedence matrix
	norm := NormalizeRepoPath(relPath)
	if norm == "" || IsLockfilePath(norm) || IsDocPath(norm) {
		return false
	}
	lower := strings.ToLower(norm)
	base := path.Base(lower)
	ext := path.Ext(lower)
	contractCandidate := contractExts[ext] ||
		((strings.Contains(base, "openapi") || strings.Contains(base, "swagger")) &&
			(ext == ".yaml" || ext == ".yml" || ext == ".json" || ext == ".proto" || ext == ".graphql" || ext == ".gql" || ext == ".sql"))
	if !contractCandidate {
		return false
	}
	if isTestMockOrFixturePathWithoutContract(lower) {
		return false
	}
	if hasCamelCaseTestSuffix(path.Base(norm)) || strings.Contains(base, "_spec.") {
		return false
	}
	if strings.Contains(base, "_test.") || strings.Contains(base, "_tests.") ||
		strings.HasPrefix(base, "test_") || strings.Contains(base, "mock_") ||
		strings.Contains(base, "_mock.") || strings.Contains(base, "_mocks.") || strings.HasSuffix(base, ".snap") {
		return false
	}
	return true
}

// IsTestMockOrFixturePath reports whether relPath is a test/mock/fixture asset
// under the deterministic Spec 23 predicate. Contract files are excluded.
func IsTestMockOrFixturePath(relPath string) bool {
	norm := NormalizeRepoPath(relPath)
	if norm == "" || IsContractPath(norm) {
		return false
	}
	return IsTestCodePath(norm) || isTestMockOrFixturePathWithoutContract(strings.ToLower(norm))
}

func isTestMockOrFixturePathWithoutContract(lower string) bool {
	base := path.Base(lower)
	if strings.HasSuffix(base, ".snap") {
		return true
	}
	for seg := range strings.SplitSeq(path.Dir(lower), "/") {
		switch seg {
		case "test", "tests", "__tests__", "testdata", "fixtures", "__fixtures__", "__snapshots__", "mock", "mocks", "__mocks__":
			return true
		}
		if strings.HasSuffix(seg, ".test") || strings.HasSuffix(seg, ".tests") ||
			strings.HasSuffix(seg, "unittests") || strings.HasSuffix(seg, "integrationtests") {
			return true
		}
	}
	if strings.Contains(base, "_test.") || strings.Contains(base, "_tests.") ||
		strings.Contains(base, ".test.") || strings.HasPrefix(base, "test_") ||
		strings.Contains(base, "_spec.") ||
		strings.Contains(base, "mock_") || strings.Contains(base, "_mock.") || strings.Contains(base, "_mocks.") {
		return true
	}
	if hasCamelCaseTestSuffix(path.Base(lower)) {
		return true
	}
	if path.Dir(lower) == "." || path.Dir(lower) == "" {
		return false
	}
	return false
}

// ClassifyPath assigns a language-agnostic Tier using strict precedence:
// lockfiles (T2A) -> explicit T0 -> test fixture docs (T2B) -> manifests & path-authoritative design docs (T0) ->
// exempt narrative/ordinary docs (T1, boilerplate) & runtime/skill doc assets (T1, non-boilerplate) ->
// contracts (T0) -> test code / mock / fixture (T2B) -> default production source fallback (T1).
// Marker-based promotion of non-exempt documentation hunks happens in SplitUnifiedDiff.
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
	if IsTestFixtureDocPath(norm) {
		return TierT2BTest
	}
	if IsPathAuthoritativeDesignDoc(norm) || IsManifestPath(norm) {
		return TierT0DesignOrManifest
	}
	if IsExemptNarrativeDocPath(norm) || IsDocPath(norm) {
		return TierT1Production
	}
	if IsContractPath(norm) {
		return TierT0DesignOrManifest
	}
	if IsTestCodePath(norm) || isTestMockOrFixturePathWithoutContract(lower) {
		return TierT2BTest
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
		if cur.Tier == TierT1Production && IsDocPath(cur.Path) && !IsExemptNarrativeDocPath(cur.Path) && HasDesignDocMarkers(cur.RawPatch) {
			cur.Tier = TierT0DesignOrManifest
		}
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

// IsBoilerplateSlice reports whether s is a non-design boilerplate/ordinary doc
// slice (not a runtime/skill doc asset) that should be excluded from architecture inline diffs.
func IsBoilerplateSlice(s *FileSlice) bool {
	return s != nil && s.Tier == TierT1Production && (IsExemptNarrativeDocPath(s.Path) || IsDocPath(s.Path)) && !IsRuntimeDocAsset(s.Path)
}

// TotalT0T1DualBytes returns the aggregate effective and raw diff byte sizes of all
// non-boilerplate T0 and T1 slices.
func TotalT0T1DualBytes(slicesList []FileSlice) (eff, raw int) {
	for i := range slicesList {
		if (slicesList[i].Tier == TierT0DesignOrManifest || slicesList[i].Tier == TierT1Production) && !IsBoilerplateSlice(&slicesList[i]) {
			eff += EffectivePromptBytes(slicesList[i].RawPatch)
			raw += len(slicesList[i].RawPatch)
		}
	}
	return eff, raw
}

// TotalT0T1Bytes returns the aggregate effective prompt byte size of all non-boilerplate T0 and T1 slices.
func TotalT0T1Bytes(slicesList []FileSlice) int {
	eff, _ := TotalT0T1DualBytes(slicesList)
	return eff
}

// PackArchitectureDiff packs whole-file T0 and T1 Unified Diff slices within
// dual effective/raw byte caps (default 160 KiB effective / 240 KiB raw) without
// stripping function bodies. When no non-boilerplate T0/T1 slice exists and tests
// exist, T2B test slices are promoted ahead of boilerplate docs so always:true
// receives the most relevant inline context while preserving pure-README fallbacks.
type resolvedPackOptions struct {
	maxEff      int
	maxRaw      int
	explicitT0  map[string]bool
	prioDirs    map[string]bool
	prioFiles   map[string]bool
	archCovered map[string]bool
	pinned      map[string]bool
}

func resolvePackOptions(opts *PackOptions) resolvedPackOptions {
	res := resolvedPackOptions{
		maxEff: MaxArchInlineDiffBytes,
		maxRaw: MaxArchInlineDiffRawBytes,
	}
	if opts == nil {
		return res
	}
	if opts.MaxBytes > 0 {
		res.maxEff = opts.MaxBytes
		res.maxRaw = res.maxEff + res.maxEff/2
	}
	if opts.MaxRawBytes > 0 {
		res.maxRaw = opts.MaxRawBytes
	}
	res.explicitT0 = opts.ExplicitT0
	res.prioDirs = opts.PriorityDirs
	res.prioFiles = opts.PriorityFiles
	res.archCovered = opts.ArchCoveredPaths
	res.pinned = opts.PinnedPaths
	return res
}

func PackArchitectureDiff(netDiff string, opts *PackOptions) PackedDiff {
	resolved := resolvePackOptions(opts)
	maxEff, maxRaw := resolved.maxEff, resolved.maxRaw
	explicitT0 := resolved.explicitT0
	prioDirs, prioFiles := resolved.prioDirs, resolved.prioFiles
	archCovered, pinned := resolved.archCovered, resolved.pinned

	all := SplitUnifiedDiff(netDiff, explicitT0)
	var candidates, testSlices []FileSlice
	res := PackedDiff{Complete: true}

	hasRealCandidate := false
	for i := range all {
		s := &all[i]
		switch s.Tier {
		case TierT2ALockfile:
			res.ExcludedLockfiles++
		case TierT2BTest:
			testSlices = append(testSlices, *s)
		case TierT0DesignOrManifest, TierT1Production:
			if IsBoilerplateSlice(s) {
				res.ExcludedDocs++
				continue
			}
			candidates = append(candidates, *s)
			hasRealCandidate = true
		}
	}

	if !hasRealCandidate && len(testSlices) > 0 {
		candidates = append(testSlices, candidates...)
		res.ExcludedTests = 0
	} else {
		res.ExcludedTests = len(testSlices)
	}
	if len(candidates) == 0 {
		return res
	}

	sortPackCandidates(candidates, prioDirs, prioFiles, archCovered, pinned)
	packOrderedCandidates(candidates, maxEff, maxRaw, &res)
	return res
}

func packTierRank(s *FileSlice, archCovered, pinned map[string]bool) int {
	if IsBoilerplateSlice(s) {
		return 3
	}
	if len(archCovered) > 0 && archCovered[s.Path] {
		if len(pinned) > 0 && pinned[s.Path] {
			return 1
		}
		return 2
	}
	return 0
}

func sortPackCandidates(candidates []FileSlice, prioDirs, prioFiles, archCovered, pinned map[string]bool) {
	slices.SortStableFunc(candidates, func(a, b FileSlice) int {
		if cmpRank := cmp.Compare(packTierRank(&a, archCovered, pinned), packTierRank(&b, archCovered, pinned)); cmpRank != 0 {
			return cmpRank
		}
		aT0 := a.Tier == TierT0DesignOrManifest
		if cmpT0 := boolRank(!aT0, b.Tier != TierT0DesignOrManifest); cmpT0 != 0 {
			return cmpT0
		}
		if !aT0 {
			if cmpPrio := boolRank(!isPrioritySlice(&a, prioDirs, prioFiles), !isPrioritySlice(&b, prioDirs, prioFiles)); cmpPrio != 0 {
				return cmpPrio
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

func packOrderedCandidates(candidates []FileSlice, maxEff, maxRaw int, res *PackedDiff) {
	var body strings.Builder
	usedEff := 0
	usedRaw := 0
	for i := range candidates {
		c := &candidates[i]
		chunk := c.RawPatch
		chunkEff := EffectivePromptBytes(chunk)
		chunkRaw := len(chunk)
		if usedRaw == 0 && (chunkEff > maxEff || chunkRaw > maxRaw) {
			prefix, includedLines := CutDualCapLineAndUTF8Safe(chunk, maxEff, maxRaw)
			body.WriteString(prefix)
			usedEff += EffectivePromptBytes(prefix)
			usedRaw += len(prefix)
			if !IsBoilerplateSlice(c) {
				res.Complete = false
			}
			res.Omitted = append(res.Omitted, OmittedFile{
				Path:         c.Path,
				Status:       c.Status,
				AddedLines:   c.AddedLines,
				DeletedLines: c.DeletedLines,
				StartLine:    min(c.EndLine, c.StartLine+includedLines),
				EndLine:      c.EndLine,
				Boilerplate:  IsBoilerplateSlice(c),
			})
			continue
		}
		if usedEff+chunkEff > maxEff || usedRaw+chunkRaw > maxRaw {
			if !IsBoilerplateSlice(c) {
				res.Complete = false
			}
			appendOmitted(res, candidates[i:i+1])
			continue
		}
		body.WriteString(chunk)
		usedEff += chunkEff
		usedRaw += chunkRaw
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
			Boilerplate:  IsBoilerplateSlice(c),
		})
	}
}

func cutLineAndUTF8Safe(s string, maxBytes int) (prefix string, fullLines int) {
	return CutDualCapLineAndUTF8Safe(s, maxBytes, maxBytes)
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
