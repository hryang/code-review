// Package upgrade implements offline-testable release checking, SHA-256
// verification, safe archive extraction, and atomic self-replacement for cr.
package upgrade

import (
	"strconv"
	"strings"
)

// SemVer represents a parsed semantic version with optional prerelease tag.
type SemVer struct {
	Major      int
	Minor      int
	Patch      int
	Prerelease string
}

// ParseSemVer parses a semantic version string with an optional leading "v",
// MAJOR.MINOR.PATCH core, optional prerelease suffix, and optional build
// metadata. Non-semver strings (such as "dev" or "unknown") return ok=false.
func ParseSemVer(raw string) (SemVer, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return SemVer{}, false
	}
	s = strings.TrimPrefix(s, "v")
	s, _, _ = strings.Cut(s, "+")

	core, pre, hasPre := strings.Cut(s, "-")
	if hasPre && !isValidPrerelease(pre) {
		return SemVer{}, false
	}

	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return SemVer{}, false
	}

	major, ok := parseNumericPart(parts[0])
	if !ok {
		return SemVer{}, false
	}
	minor, ok := parseNumericPart(parts[1])
	if !ok {
		return SemVer{}, false
	}
	patch, ok := parseNumericPart(parts[2])
	if !ok {
		return SemVer{}, false
	}

	return SemVer{
		Major:      major,
		Minor:      minor,
		Patch:      patch,
		Prerelease: pre,
	}, true
}

// Compare compares v against other following SemVer 2.0.0 precedence rules.
// It returns -1 if v < other, 0 if v == other, and +1 if v > other.
func (v SemVer) Compare(other SemVer) int {
	if c := compareInts(v.Major, other.Major); c != 0 {
		return c
	}
	if c := compareInts(v.Minor, other.Minor); c != 0 {
		return c
	}
	if c := compareInts(v.Patch, other.Patch); c != 0 {
		return c
	}
	return comparePrerelease(v.Prerelease, other.Prerelease)
}

// IsUpgradeAvailable reports whether latest represents a newer version than
// current. Non-semver current versions (e.g. "dev") are treated as upgradeable
// when latest is a valid semantic version.
func IsUpgradeAvailable(current, latest string) bool {
	latestVer, latestOK := ParseSemVer(latest)
	if !latestOK {
		return false
	}
	currentVer, currentOK := ParseSemVer(current)
	if !currentOK {
		return true
	}
	return currentVer.Compare(latestVer) < 0
}

// normalizeTag returns a version string guaranteed to carry a leading "v".
func normalizeTag(version string) string {
	trimmed := strings.TrimSpace(version)
	if trimmed == "" {
		return ""
	}
	return "v" + strings.TrimPrefix(trimmed, "v")
}

func parseNumericPart(s string) (int, bool) {
	if !isAllASCIIDigits(s) {
		return 0, false
	}
	if len(s) > 1 && s[0] == '0' {
		return 0, false
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

func isValidPrerelease(pre string) bool {
	if pre == "" {
		return false
	}
	for id := range strings.SplitSeq(pre, ".") {
		if id == "" {
			return false
		}
		for i := range len(id) {
			ch := id[i]
			isAlphaNum := (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9')
			if !isAlphaNum && ch != '-' {
				return false
			}
		}
	}
	return true
}

func comparePrerelease(a, b string) int {
	if a == b {
		return 0
	}
	if a == "" {
		return 1
	}
	if b == "" {
		return -1
	}

	partsA := strings.Split(a, ".")
	partsB := strings.Split(b, ".")
	limit := min(len(partsA), len(partsB))
	for i := range limit {
		if partsA[i] == partsB[i] {
			continue
		}
		return compareIdentifier(partsA[i], partsB[i])
	}
	return compareInts(len(partsA), len(partsB))
}

func compareIdentifier(a, b string) int {
	numA := isAllASCIIDigits(a)
	numB := isAllASCIIDigits(b)
	switch {
	case numA && numB:
		return compareNumericStrings(a, b)
	case numA:
		return -1
	case numB:
		return 1
	default:
		return strings.Compare(a, b)
	}
}

func compareNumericStrings(a, b string) int {
	ta := strings.TrimLeft(a, "0")
	tb := strings.TrimLeft(b, "0")
	if ta == "" {
		ta = "0"
	}
	if tb == "" {
		tb = "0"
	}
	if c := compareInts(len(ta), len(tb)); c != 0 {
		return c
	}
	return strings.Compare(ta, tb)
}

func isAllASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func compareInts(a, b int) int {
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}
