package reviewer

import (
	"fmt"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/hryang/code-review/internal/diffpack"
)

var specHunkHeaderPattern = regexp.MustCompile(`^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@`)

var productionSourceExts = map[string]bool{
	".go":      true,
	".py":      true,
	".pyi":     true,
	".ts":      true,
	".tsx":     true,
	".js":      true,
	".jsx":     true,
	".mjs":     true,
	".cjs":     true,
	".rs":      true,
	".java":    true,
	".kt":      true,
	".kts":     true,
	".rb":      true,
	".php":     true,
	".c":       true,
	".cc":      true,
	".cpp":     true,
	".cxx":     true,
	".h":       true,
	".hpp":     true,
	".cs":      true,
	".swift":   true,
	".scala":   true,
	".sh":      true,
	".bash":    true,
	".zsh":     true,
	".sql":     true,
	".proto":   true,
	".graphql": true,
	".gql":     true,
}

// ProgressiveSpecDiff is the deterministic, priority-ordered spec diff inline
// result within a model budget, including exact unexpanded pointers.
type ProgressiveSpecDiff struct {
	Body     string
	Pointers []string
	Complete bool
}

type progressiveHunk struct {
	bucket    int
	path      string
	header    string
	headerEff int
	raw       string
	effBytes  int
	newStart  int
	newEnd    int
	order     int
}

type progressivePointer struct {
	path   string
	bytes  int
	ranges []string
}

// BuildProgressiveSpecDiff deterministically inlines diff hunks by bucket
// priority (production source > tests > docs/config/other), then normalized
// path, then new-file start line. Lockfiles and pure deletions are skipped.
// Hunks that do not fit the budget are reported through exact path/bytes/line
// range pointers instead of collapsing the inline body to zero bytes.
func BuildProgressiveSpecDiff(netDiff string, budget int) ProgressiveSpecDiff {
	entries := collectProgressiveHunks(netDiff)
	if len(entries) == 0 {
		return ProgressiveSpecDiff{Complete: true}
	}
	selected, body := selectProgressiveHunks(entries, budget)
	pointers := buildProgressivePointers(entries, selected)
	return ProgressiveSpecDiff{
		Body:     body,
		Pointers: pointers,
		Complete: len(pointers) == 0,
	}
}

func collectProgressiveHunks(netDiff string) []*progressiveHunk {
	slicesList := diffpack.SplitUnifiedDiff(netDiff, nil)
	var entries []*progressiveHunk
	order := 0
	for i := range slicesList {
		slice := &slicesList[i]
		entryPath := diffpack.NormalizeRepoPath(slice.Path)
		if entryPath == "" || diffpack.IsLockfilePath(entryPath) ||
			slice.Tier == diffpack.TierT2ALockfile || slice.Status == "D" {
			continue
		}
		bucket := specDiffBucket(entryPath)
		fileEntries, nextOrder := parseProgressiveFileHunks(slice.RawPatch, entryPath, bucket, order)
		order = nextOrder
		entries = append(entries, fileEntries...)
	}
	sortProgressiveHunks(entries)
	return entries
}

func parseProgressiveFileHunks(rawPatch, entryPath string, bucket, order int) (result []*progressiveHunk, nextOrder int) {
	lines := splitLinesKeepEnds(rawPatch)
	header, hunks := splitFileHeaderAndHunks(lines)
	headerEff := diffpack.EffectivePromptBytes(header)
	var out []*progressiveHunk
	for i := range hunks {
		h := &hunks[i]
		if h.added == 0 {
			continue
		}
		newEnd := h.newStart + max(h.newCount, 1) - 1
		out = append(out, &progressiveHunk{
			bucket:    bucket,
			path:      entryPath,
			header:    header,
			headerEff: headerEff,
			raw:       h.raw,
			effBytes:  diffpack.EffectivePromptBytes(h.raw),
			newStart:  h.newStart,
			newEnd:    max(newEnd, h.newStart),
			order:     order + i,
		})
	}
	return out, order + len(hunks)
}

type rawProgressiveHunk struct {
	raw      string
	newStart int
	newCount int
	added    int
	deleted  int
}

func splitFileHeaderAndHunks(lines []string) (string, []rawProgressiveHunk) {
	var header strings.Builder
	var out []rawProgressiveHunk
	var cur *rawProgressiveHunk
	flush := func() {
		if cur != nil {
			out = append(out, *cur)
			cur = nil
		}
	}
	for _, line := range lines {
		if strings.HasPrefix(line, "@@ ") {
			flush()
			newStart, newCount, ok := parseProgressiveHunkHeader(line)
			if !ok {
				continue
			}
			cur = &rawProgressiveHunk{raw: line, newStart: newStart, newCount: newCount}
			continue
		}
		if cur == nil {
			header.WriteString(line)
			continue
		}
		cur.raw += line
		switch {
		case strings.HasPrefix(line, "+"):
			cur.added++
		case strings.HasPrefix(line, "-"):
			cur.deleted++
		}
	}
	flush()
	return header.String(), out
}

func parseProgressiveHunkHeader(line string) (newStart, newCount int, ok bool) {
	m := specHunkHeaderPattern.FindStringSubmatch(line)
	if len(m) != 5 {
		return 0, 0, false
	}
	start, err := strconv.Atoi(m[3])
	if err != nil {
		return 0, 0, false
	}
	count := 1
	if m[4] != "" {
		parsed, countErr := strconv.Atoi(m[4])
		if countErr != nil {
			return 0, 0, false
		}
		count = parsed
	}
	return max(start, 1), count, true
}

func sortProgressiveHunks(entries []*progressiveHunk) {
	slices.SortFunc(entries, func(a, b *progressiveHunk) int {
		if a.bucket != b.bucket {
			return a.bucket - b.bucket
		}
		if a.path != b.path {
			return strings.Compare(a.path, b.path)
		}
		if a.newStart != b.newStart {
			return a.newStart - b.newStart
		}
		return a.order - b.order
	})
}

func selectProgressiveHunks(entries []*progressiveHunk, budget int) (selected map[int]bool, body string) {
	selected = make(map[int]bool)
	if budget <= 0 {
		return selected, ""
	}
	headerSelected := make(map[string]bool)
	used := 0
	for i := range entries {
		h := entries[i]
		cost := h.effBytes
		if !headerSelected[h.path] {
			cost += h.headerEff
		}
		if used+cost > budget {
			continue
		}
		selected[i] = true
		headerSelected[h.path] = true
		used += cost
	}
	if len(selected) == 0 && budget > 0 {
		return selected, progressiveFallbackSnippet(entries[0], budget)
	}
	return selected, renderSelectedProgressiveHunks(entries, selected)
}

func renderSelectedProgressiveHunks(entries []*progressiveHunk, selected map[int]bool) string {
	var b strings.Builder
	wroteHeader := make(map[string]bool)
	for i := range entries {
		if !selected[i] {
			continue
		}
		h := entries[i]
		if !wroteHeader[h.path] {
			b.WriteString(h.header)
			wroteHeader[h.path] = true
		}
		b.WriteString(h.raw)
	}
	return b.String()
}

func progressiveFallbackSnippet(first *progressiveHunk, budget int) string {
	var b strings.Builder
	remaining := budget
	if first.headerEff <= remaining {
		b.WriteString(first.header)
		remaining -= first.headerEff
	}
	if remaining > 0 {
		part, _ := diffpack.CutDualCapLineAndUTF8Safe(first.raw, remaining, remaining)
		b.WriteString(part)
	}
	return b.String()
}

func buildProgressivePointers(entries []*progressiveHunk, selected map[int]bool) []string {
	var ordered []*progressivePointer
	byPath := make(map[string]*progressivePointer)
	for i := range entries {
		if selected[i] {
			continue
		}
		h := entries[i]
		p := byPath[h.path]
		if p == nil {
			p = &progressivePointer{path: h.path}
			byPath[h.path] = p
			ordered = append(ordered, p)
		}
		p.bytes += len(h.raw)
		lineRange := fmt.Sprintf("%d-%d", h.newStart, h.newEnd)
		if !slices.Contains(p.ranges, lineRange) {
			p.ranges = append(p.ranges, lineRange)
		}
	}
	pointers := make([]string, 0, len(ordered))
	for _, agg := range ordered {
		if agg == nil {
			continue
		}
		pointers = append(pointers, fmt.Sprintf("path=%q bytes=%d lines=%s hunks=%d",
			agg.path, agg.bytes, strings.Join(agg.ranges, ","), len(agg.ranges)))
	}
	return pointers
}

func specDiffBucket(relPath string) int {
	norm := diffpack.NormalizeRepoPath(relPath)
	if norm == "" {
		return 2
	}
	if diffpack.IsTestCodePath(norm) || diffpack.IsTestFixtureDocPath(norm) {
		return 1
	}
	if diffpack.IsDocPath(norm) || diffpack.IsManifestPath(norm) {
		return 2
	}
	if productionSourceExts[strings.ToLower(path.Ext(norm))] {
		return 0
	}
	return 2
}

func splitLinesKeepEnds(s string) []string {
	var out []string
	for s != "" {
		idx := strings.IndexByte(s, '\n')
		if idx < 0 {
			out = append(out, s)
			break
		}
		out = append(out, s[:idx+1])
		s = s[idx+1:]
	}
	return out
}
