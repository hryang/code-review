package diffpack

import (
	"path"
	"slices"
	"strings"
	"unicode/utf8"
)

var governanceDocBasenames = map[string]bool{
	"coding_standards.md": true,
	"glossary.md":         true,
	"contributing.md":     true,
	"agents.md":           true,
	"claude.md":           true,
}

var authoritativeDocDirs = []string{
	"docs/specs/",
	"specs/",
	"docs/adr/",
	"adr/",
	"docs/adrs/",
	"adrs/",
	"rfcs/",
	"proposals/",
	"design/",
	"docs/agents/",
}

// designDocMarkers contains English and Chinese structured architecture/design
// section markers. All ASCII entries must remain lowercase. Chinese entries use
// \uXXXX escapes so source files stay strictly ASCII.
var designDocMarkers = []string{
	// English structural markers.
	"problem statement",
	"considered options",
	"out of scope",
	"implementation decisions",
	"## decision",
	"### decision",
	"invariant",
	"schema",
	"adr-",
	"```mermaid",
	"status: accepted",
	"status: proposed",
	// Chinese structural markers:
	// problem statement, background & goals, solution overview, overall solution
	"\u95ee\u9898\u9648\u8ff0",
	"\u80cc\u666f\u4e0e\u76ee\u6807",
	"\u65b9\u6848\u6982\u8ff0",
	"\u603b\u4f53\u65b9\u6848",
	// considered options, implementation decisions, architecture decisions, architecture design
	"\u5907\u9009\u65b9\u6848",
	"\u5b9e\u73b0\u51b3\u7b56",
	"\u67b6\u6784\u51b3\u7b56",
	"\u67b6\u6784\u8bbe\u8ba1",
	// core invariant, state invariant, invariant
	"\u6838\u5fc3\u4e0d\u53d8\u91cf",
	"\u72b6\u6001\u4e0d\u53d8\u91cf",
	"\u4e0d\u53d8\u91cf",
	// out of scope, non-goals, self-falsification receipt
	"\u4e0d\u5728\u8303\u56f4\u5185",
	"\u4e0d\u505a\u4ec0\u4e48",
	"\u81ea\u8bc1\u4f2a\u56de\u6267",
}

// EffectivePromptBytes computes the positive, additive prompt byte weight of s
// across UTF-8 decoded units: each unit (including an invalid single byte) adds
// min(utf8_byte_size, 2). ASCII bytes weigh 1; 2-, 3-, and 4-byte UTF-8 runes
// (including CJK ideographs and fullwidth punctuation) weigh 2.
func EffectivePromptBytes(s string) int {
	total := 0
	for i := 0; i < len(s); {
		_, size := utf8.DecodeRuneInString(s[i:])
		if size > 2 {
			total += 2
		} else {
			total += size
		}
		i += size
	}
	return total
}

// CutDualCapLineAndUTF8Safe returns the longest prefix of s satisfying both
// EffectivePromptBytes(prefix) <= maxEff and len(prefix) <= maxRaw, cutting
// on a newline boundary when available or the last complete UTF-8 rune boundary
// for a single overlong line. It also returns the number of complete '\n' lines included.
func CutDualCapLineAndUTF8Safe(s string, maxEff, maxRaw int) (prefix string, fullLines int) {
	if maxEff <= 0 || maxRaw <= 0 || s == "" {
		return "", 0
	}
	if len(s) <= maxRaw && EffectivePromptBytes(s) <= maxEff {
		return s, strings.Count(s, "\n")
	}

	eff := 0
	lastNL := -1
	lastRuneEnd := 0
	for i := 0; i < len(s); {
		_, size := utf8.DecodeRuneInString(s[i:])
		weight := min(size, 2)
		if i+size > maxRaw || eff+weight > maxEff {
			break
		}
		eff += weight
		if s[i] == '\n' {
			lastNL = i + 1
		}
		i += size
		lastRuneEnd = i
	}
	if lastNL >= 0 {
		prefix = s[:lastNL]
		return prefix, strings.Count(prefix, "\n")
	}
	return s[:lastRuneEnd], 0
}

// IsTestFixtureDocPath reports whether relPath names a documentation or snapshot
// test fixture (inside testdata/, fixtures/, __fixtures__/, __snapshots__/, or
// matching *_test.<docExt> / *.snap).
func IsTestFixtureDocPath(relPath string) bool {
	norm := NormalizeRepoPath(relPath)
	if norm == "" || IsLockfilePath(norm) || IsManifestPath(norm) {
		return false
	}
	lower := strings.ToLower(norm)
	ext := path.Ext(lower)
	if ext == ".snap" {
		return true
	}
	if !docExts[ext] {
		return false
	}
	base := path.Base(lower)
	if strings.HasSuffix(strings.TrimSuffix(base, ext), "_test") {
		return true
	}
	return hasPathSegment(lower, "testdata", "fixtures", "__fixtures__", "__snapshots__")
}

// IsGovernanceDocBasename reports whether relPath has a canonical governance
// document basename (CODING_STANDARDS.md, GLOSSARY.md, CONTRIBUTING.md, AGENTS.md, CLAUDE.md).
func IsGovernanceDocBasename(relPath string) bool {
	norm := NormalizeRepoPath(relPath)
	if norm == "" {
		return false
	}
	return governanceDocBasenames[strings.ToLower(path.Base(norm))]
}

// IsPathAuthoritativeDesignDoc reports whether relPath is an authoritative design,
// spec, ADR, governance, or test-plan document solely from its normalized path.
// Test fixture docs are excluded so they remain in TierT2BTest.
func IsPathAuthoritativeDesignDoc(relPath string) bool {
	norm := NormalizeRepoPath(relPath)
	if norm == "" || IsLockfilePath(norm) || IsManifestPath(norm) || IsTestFixtureDocPath(norm) {
		return false
	}
	if IsGovernanceDocBasename(norm) {
		return true
	}
	lower := strings.ToLower(norm)
	if !docExts[path.Ext(lower)] {
		return false
	}
	if lower == "docs/architecture-blueprint.md" {
		return true
	}
	for _, dir := range authoritativeDocDirs {
		if strings.HasPrefix(lower, dir) || strings.Contains(lower, "/"+dir) {
			return true
		}
	}
	return strings.Contains(path.Base(lower), "test-plan")
}

// IsReadmeDocPath reports whether relPath names a README documentation file in any
// language variant (readme.<ext>, readme_*, readme-*, readme.*).
func IsReadmeDocPath(relPath string) bool {
	norm := NormalizeRepoPath(relPath)
	if norm == "" || !IsDocPath(norm) {
		return false
	}
	ext := strings.ToLower(path.Ext(norm))
	stem := strings.TrimSuffix(strings.ToLower(path.Base(norm)), ext)
	return stem == "readme" ||
		strings.HasPrefix(stem, "readme_") ||
		strings.HasPrefix(stem, "readme-") ||
		strings.HasPrefix(stem, "readme.")
}

// IsExemptNarrativeDocPath reports whether relPath is exempt from design-doc marker
// scanning (CHANGELOG*, LICENSE*, COPYING*, and all README* variants).
func IsExemptNarrativeDocPath(relPath string) bool {
	return IsNonDesignDocPath(relPath) || IsReadmeDocPath(relPath)
}

// HasDesignDocMarkers reports whether text contains any English or Chinese
// structured architecture/design-doc marker (ASCII case-insensitive).
func HasDesignDocMarkers(text string) bool {
	if strings.TrimSpace(text) == "" {
		return false
	}
	lower := strings.ToLower(text)
	for _, m := range designDocMarkers {
		if strings.Contains(lower, m) {
			return true
		}
	}
	return false
}

var proseDocRoots = map[string]bool{
	".":      true,
	"doc":    true,
	"docs":   true,
	"notes":  true,
	"guide":  true,
	"guides": true,
	"manual": true,
	"wiki":   true,
}

var runtimeSkillRoots = []string{
	".agents",
	".qoder",
	".claude",
	".cursor",
	"skills",
	"vendored",
}

// IsRuntimeDocAsset reports whether relPath is a non-exempt, non-fixture
// documentation-extension asset shipped as a skill/prompt file or embedded
// code-tree text resource rather than ordinary prose documentation.
func IsRuntimeDocAsset(relPath string) bool {
	norm := NormalizeRepoPath(relPath)
	if norm == "" || !IsDocPath(norm) || IsExemptNarrativeDocPath(norm) || IsTestFixtureDocPath(norm) {
		return false
	}
	lower := strings.ToLower(norm)
	if path.Base(lower) == "skill.md" {
		return true
	}
	if hasPathSegment(lower, runtimeSkillRoots...) {
		return true
	}
	top, _, hasSlash := strings.Cut(lower, "/")
	return hasSlash && !proseDocRoots[top] && path.Ext(lower) == ".txt"
}

func hasPathSegment(normLower string, targets ...string) bool {
	dir := path.Dir(normLower)
	if dir == "." {
		return false
	}
	for seg := range strings.SplitSeq(dir, "/") {
		if slices.Contains(targets, seg) {
			return true
		}
	}
	return false
}
