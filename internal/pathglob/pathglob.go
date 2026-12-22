// Package pathglob provides pure-Go cross-segment path glob matching
// supporting *, ?, [...], and ** across forward-slash path segments.
package pathglob

import (
	"errors"
	"path"
	"strings"
)

// ErrInvalidPattern indicates a malformed glob pattern such as an unclosed character class.
var ErrInvalidPattern = errors.New("invalid glob pattern")

// Match reports whether relPath matches pattern across '/' path segments.
// Both inputs are normalized to clean forward-slash paths before matching.
func Match(pattern, relPath string) (bool, error) {
	normPattern := normalize(pattern)
	normPath := normalize(relPath)

	if normPattern == "" {
		return normPath == "", nil
	}

	patSegs := strings.Split(normPattern, "/")
	if err := validateSegments(patSegs); err != nil {
		return false, err
	}

	pathSegs := []string{}
	if normPath != "" {
		pathSegs = strings.Split(normPath, "/")
	}

	return matchSegments(patSegs, pathSegs)
}

// StaticPrefix returns the longest directory or file path prefix of pattern
// before the first segment containing a glob wildcard (*, ?, [).
// It returns "" when the first segment itself contains a wildcard.
func StaticPrefix(pattern string) string {
	norm := normalize(pattern)
	if norm == "" {
		return ""
	}

	segs := strings.Split(norm, "/")
	var staticSegs []string
	for _, seg := range segs {
		if hasWildcard(seg) {
			break
		}
		staticSegs = append(staticSegs, seg)
	}

	return strings.Join(staticSegs, "/")
}

func normalize(p string) string {
	s := strings.ReplaceAll(p, "\\", "/")
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	cleaned := path.Clean(s)
	cleaned = strings.TrimPrefix(cleaned, "./")
	cleaned = strings.TrimPrefix(cleaned, "/")
	if cleaned == "." {
		return ""
	}
	return cleaned
}

func hasWildcard(seg string) bool {
	return strings.ContainsAny(seg, "*?[")
}

func validateSegments(segs []string) error {
	for _, seg := range segs {
		if seg == "**" {
			continue
		}
		if _, err := path.Match(seg, ""); errors.Is(err, path.ErrBadPattern) {
			return ErrInvalidPattern
		}
	}
	return nil
}

func matchSegments(patSegs, pathSegs []string) (bool, error) {
	m := &segMatcher{
		patSegs:  patSegs,
		pathSegs: pathSegs,
		memo:     make(map[[2]int]bool, (len(patSegs)+1)*(len(pathSegs)+1)),
		visited:  make(map[[2]int]bool, (len(patSegs)+1)*(len(pathSegs)+1)),
	}
	return m.match(0, 0)
}

type segMatcher struct {
	patSegs  []string
	pathSegs []string
	memo     map[[2]int]bool
	visited  map[[2]int]bool
}

func (m *segMatcher) match(pi, xi int) (bool, error) {
	key := [2]int{pi, xi}
	if m.visited[key] {
		return m.memo[key], nil
	}
	m.visited[key] = true

	var (
		ok  bool
		err error
	)
	switch {
	case pi == len(m.patSegs):
		ok = xi == len(m.pathSegs)
	case m.patSegs[pi] == "**":
		ok, err = m.matchDoubleStar(pi, xi)
	case xi == len(m.pathSegs):
		ok = false
	default:
		ok, err = m.matchLiteral(pi, xi)
	}
	if err != nil {
		return false, err
	}
	m.memo[key] = ok
	return ok, nil
}

func (m *segMatcher) matchDoubleStar(pi, xi int) (bool, error) {
	// Skip consecutive ** segments to avoid redundant backtracking.
	nextPI := pi + 1
	for nextPI < len(m.patSegs) && m.patSegs[nextPI] == "**" {
		nextPI++
	}
	ok, err := m.match(nextPI, xi)
	if err != nil || ok {
		return ok, err
	}
	if xi >= len(m.pathSegs) {
		return false, nil
	}
	return m.match(pi, xi+1)
}

func (m *segMatcher) matchLiteral(pi, xi int) (bool, error) {
	matched, err := matchSingleSegment(m.patSegs[pi], m.pathSegs[xi])
	if err != nil || !matched {
		return false, err
	}
	return m.match(pi+1, xi+1)
}

func matchSingleSegment(pat, name string) (bool, error) {
	if !strings.Contains(pat, "**") {
		matched, err := path.Match(pat, name)
		if err != nil {
			return false, ErrInvalidPattern
		}
		return matched, nil
	}
	// Collapse embedded ** within a single segment (e.g., foo**bar) to *.
	collapsed := pat
	for strings.Contains(collapsed, "**") {
		collapsed = strings.ReplaceAll(collapsed, "**", "*")
	}
	matched, err := path.Match(collapsed, name)
	if err != nil {
		return false, ErrInvalidPattern
	}
	return matched, nil
}
