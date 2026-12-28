package ctxpack

import (
	"io/fs"
	"strings"

	"github.com/hryang/code-review/internal/diffpack"
)

// R0 snippet forms reported in R0Snippet.Form.
const (
	// R0FormFull means the complete enclosing declaration scope was rendered.
	R0FormFull = "full"
	// R0FormWindow means the snippet degraded to a changed hunk window.
	R0FormWindow = "hunk_window"
	// R0FormUnavailable means no readable snapshot source was available.
	R0FormUnavailable = "unavailable"
)

// R0Snippet is a bounded, line-numbered local R0 excerpt with -/+ diff markers.
type R0Snippet struct {
	Path           string
	AnchorStart    int
	AnchorEnd      int
	ScopeStart     int
	ScopeEnd       int
	Symbol         string
	Form           string
	Body           string
	EffectiveBytes int
	Truncated      bool
}

// ExtractR0Snippet extracts a bounded local R0 excerpt for relPath:startLine..endLine
// from the read-only snapshot filesystem and netDiff. It prefers the full enclosing
// Go function/method/type scope and degrades to a changed hunk window with line
// numbers when the full scope exceeds budget. A positive budget caps both
// effective prompt bytes and raw UTF-8 bytes.
func ExtractR0Snippet(
	src fs.FS,
	netDiff, relPath string,
	startLine, endLine, budget int,
) R0Snippet {
	path := diffpack.NormalizeRepoPath(relPath)
	result := R0Snippet{
		Path:        path,
		AnchorStart: startLine,
		AnchorEnd:   endLine,
		Form:        R0FormUnavailable,
	}
	if path == "" || budget <= 0 {
		return result
	}
	files := parseDiffFiles(netDiff)
	diffFile := findDiffFile(files, path)
	deleted := isDeletedDiffFile(diffFile)
	var data []byte
	var lines []string
	if deleted {
		lines = deletedFileLines(diffFile)
		if len(lines) == 0 {
			return result
		}
		data = []byte(strings.Join(lines, "\n"))
	} else {
		raw, err := readSnapshotFile(src, path)
		if err != nil {
			return result
		}
		data = raw
		lines = splitSourceLines(string(data))
	}
	if len(lines) == 0 {
		return result
	}
	start, end := normalizeLineRange(startLine, endLine, len(lines))
	result.AnchorStart, result.AnchorEnd = start, end
	hunks := diffHunksForPath(files, path)
	goInfo := parseR0GoInfo(path, data)
	var decl *goDeclInfo
	if goInfo != nil {
		decl = enclosingDeclForRange(goInfo, start, end)
	}
	boundStart, boundEnd := 1, len(lines)
	if decl != nil {
		result.ScopeStart, result.ScopeEnd = decl.StartLine, decl.EndLine
		result.Symbol = declSymbol(decl)
		boundStart = max(1, decl.StartLine)
		boundEnd = min(len(lines), decl.EndLine)
		body := renderR0Range(lines, hunks, boundStart, boundEnd, deleted)
		if fitsPromptBudget(body, budget) {
			result.Form = R0FormFull
			result.Body = body
			result.EffectiveBytes = diffpack.EffectivePromptBytes(body)
			return result
		}
	}
	windowStart, windowEnd := start, end
	if decl != nil {
		windowStart, windowEnd = boundStart, boundEnd
	}
	windows := r0ChangedWindows(hunks, windowStart, windowEnd, boundStart, boundEnd, deleted)
	body := renderWindowsWith(windows, func(windowStart, windowEnd int) string {
		return renderR0Range(lines, hunks, windowStart, windowEnd, deleted)
	})
	if fitsPromptBudget(body, budget) {
		result.Form = R0FormWindow
		result.Body = body
		result.EffectiveBytes = diffpack.EffectivePromptBytes(body)
		return result
	}
	target := r0TargetLine(hunks, start, end, boundStart, boundEnd, deleted)
	trimmed := trimR0ToBudget(lines, hunks, target, boundStart, boundEnd, budget, deleted)
	result.Form = R0FormWindow
	result.Body = trimmed
	result.EffectiveBytes = diffpack.EffectivePromptBytes(trimmed)
	result.Truncated = true
	return result
}

// ExtractR0SnippetAt parses a "path:start..end" or "path:line" anchor and
// extracts the bounded local R0 snippet for it.
func ExtractR0SnippetAt(src fs.FS, netDiff, anchor string, budget int) R0Snippet {
	fileRange, ok := ParseFileRange(anchor)
	if !ok {
		return R0Snippet{Form: R0FormUnavailable}
	}
	return ExtractR0Snippet(src, netDiff, fileRange.Path, fileRange.StartLine, fileRange.EndLine, budget)
}

func normalizeLineRange(startLine, endLine, lineCount int) (start, end int) {
	start, end = startLine, endLine
	if start <= 0 {
		start = 1
	}
	if end <= 0 {
		end = start
	}
	if start > end {
		start, end = end, start
	}
	start = min(max(1, start), lineCount)
	end = min(max(1, end), lineCount)
	if start > end {
		start = end
	}
	return start, end
}

func findDiffFile(files []diffFile, path string) *diffFile {
	for i := range files {
		if files[i].Path == path || files[i].OldPath == path {
			return &files[i]
		}
	}
	return nil
}

func diffHunksForPath(files []diffFile, path string) []diffHunk {
	if f := findDiffFile(files, path); f != nil {
		return f.Hunks
	}
	return nil
}

func isDeletedDiffFile(f *diffFile) bool {
	if f == nil {
		return false
	}
	if f.Status == "D" {
		return true
	}
	for line := range strings.SplitSeq(f.RawPatch, "\n") {
		if strings.HasPrefix(line, "@@ ") {
			break
		}
		if line == "+++ /dev/null" {
			return true
		}
	}
	return false
}

func deletedFileLines(f *diffFile) []string {
	if f == nil {
		return nil
	}
	byLine := make(map[int]string)
	maxLine := 0
	for _, hunk := range f.Hunks {
		for _, line := range hunk.Lines {
			if line.Kind != '-' || line.OldLine <= 0 {
				continue
			}
			if _, ok := byLine[line.OldLine]; !ok {
				byLine[line.OldLine] = line.Text
			}
			maxLine = max(maxLine, line.OldLine)
		}
	}
	if maxLine == 0 {
		return splitSourceLines(deletedGoSource(f))
	}
	lines := make([]string, maxLine)
	for line := 1; line <= maxLine; line++ {
		lines[line-1] = byLine[line]
	}
	return lines
}

func parseR0GoInfo(path string, data []byte) *goFileInfo {
	if !strings.HasSuffix(path, ".go") {
		return nil
	}
	info, err := parseGoFile(path, data)
	if err != nil {
		return nil
	}
	return info
}

func enclosingDeclForRange(info *goFileInfo, start, end int) *goDeclInfo {
	if info == nil {
		return nil
	}
	if decl := info.findContainingDecl(start); decl != nil {
		return decl
	}
	return info.findContainingDecl(end)
}

func r0ChangedWindows(
	hunks []diffHunk,
	anchorStart, anchorEnd, boundStart, boundEnd int,
	deleted bool,
) []scopeWindowRange {
	var windows []scopeWindowRange
	for _, hunk := range hunks {
		hunkStart, hunkEnd := hunkSnippetRange(hunk, deleted)
		if hunkEnd < anchorStart || hunkStart > anchorEnd {
			continue
		}
		start := max(boundStart, hunkStart-hunkWindowRadius)
		end := min(boundEnd, hunkEnd+hunkWindowRadius)
		if start > end {
			continue
		}
		windows = appendMergedWindow(windows, scopeWindowRange{Start: start, End: end})
	}
	if len(windows) > 0 {
		return windows
	}
	start := max(boundStart, anchorStart-hunkWindowRadius)
	end := min(boundEnd, anchorEnd+hunkWindowRadius)
	if start > end {
		start, end = max(1, boundStart), max(1, boundEnd)
	}
	return []scopeWindowRange{{Start: start, End: end}}
}

func hunkSnippetRange(hunk diffHunk, deleted bool) (startLine, endLine int) {
	if !deleted {
		return hunkNewRange(hunk)
	}
	if hunk.OldCount <= 0 {
		line := max(1, hunk.OldStart)
		return line, line
	}
	start := max(1, hunk.OldStart)
	return start, start + hunk.OldCount - 1
}

func r0TargetLine(hunks []diffHunk, anchorStart, anchorEnd, boundStart, boundEnd int, deleted bool) int {
	center := anchorStart + (anchorEnd-anchorStart)/2
	best := -1
	bestAnchorTier := 2
	bestDist := 0
	for _, line := range r0ChangedLines(hunks, deleted) {
		if line < boundStart || line > boundEnd {
			continue
		}
		tier := 1
		if line >= anchorStart && line <= anchorEnd {
			tier = 0
		}
		dist := absInt(line - center)
		if best == -1 || tier < bestAnchorTier || (tier == bestAnchorTier && dist < bestDist) {
			best = line
			bestAnchorTier = tier
			bestDist = dist
		}
	}
	if best >= 0 {
		return best
	}
	return min(max(center, boundStart), boundEnd)
}

func r0ChangedLines(hunks []diffHunk, deleted bool) []int {
	if !deleted {
		return r0ChangedNewLines(hunks)
	}
	var lines []int
	for _, hunk := range hunks {
		for _, line := range hunk.Lines {
			if line.Kind == '-' && line.OldLine > 0 {
				lines = append(lines, line.OldLine)
			}
		}
	}
	return lines
}

func r0ChangedNewLines(hunks []diffHunk) []int {
	var lines []int
	for _, hunk := range hunks {
		cursor := max(1, hunk.NewStart)
		for _, line := range hunk.Lines {
			switch line.Kind {
			case ' ':
				cursor = line.NewLine + 1
			case '+':
				lines = append(lines, line.NewLine)
				cursor = line.NewLine + 1
			case '-':
				lines = append(lines, cursor)
			}
		}
	}
	return lines
}

func absInt(value int) int {
	if value < 0 {
		return -value
	}
	return value
}

func renderR0Range(lines []string, hunks []diffHunk, start, end int, deleted bool) string {
	if !deleted {
		return renderMarkedRange(lines, hunks, start, end)
	}
	start = max(1, start)
	end = min(len(lines), end)
	var b strings.Builder
	for line := start; line <= end; line++ {
		b.WriteString(formatLineNumber(line, '-', lines[line-1]))
	}
	return b.String()
}

func trimR0ToBudget(
	lines []string,
	hunks []diffHunk,
	target, boundStart, boundEnd, budget int,
	deleted bool,
) string {
	loBound := max(1, boundStart)
	hiBound := min(len(lines), boundEnd)
	if loBound > hiBound {
		return ""
	}
	target = min(max(target, loBound), hiBound)
	renderRadius := func(radius int) string {
		start := max(loBound, target-radius)
		end := min(hiBound, target+radius)
		return renderR0Range(lines, hunks, start, end, deleted)
	}
	best := renderRadius(0)
	if !fitsPromptBudget(best, budget) {
		cut, _ := diffpack.CutDualCapLineAndUTF8Safe(best, budget, budget)
		return cut
	}
	low, high := 0, max(target-loBound, hiBound-target)
	for low < high {
		mid := (low + high + 1) / 2
		candidate := renderRadius(mid)
		if fitsPromptBudget(candidate, budget) {
			low = mid
			best = candidate
		} else {
			high = mid - 1
		}
	}
	return best
}
