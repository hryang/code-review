package ctxpack

import (
	"strconv"
	"strings"

	"github.com/hryang/code-review/internal/diffpack"
)

// FileRange is a normalized repository file path and inclusive 1-based line range.
type FileRange struct {
	Path      string
	StartLine int
	EndLine   int
}

// ParseFileRange parses a "path:line", "path:start-end", or "path:start..end"
// anchor into a normalized FileRange. Invalid input returns ok=false.
func ParseFileRange(anchor string) (FileRange, bool) {
	trimmed := strings.TrimSpace(anchor)
	colon := strings.LastIndexByte(trimmed, ':')
	if colon <= 0 || colon >= len(trimmed)-1 {
		return FileRange{}, false
	}
	rawPath := strings.TrimSpace(trimmed[:colon])
	rawRange := strings.TrimSpace(trimmed[colon+1:])
	startLine, endLine, ok := parseLineRange(rawRange)
	if !ok {
		return FileRange{}, false
	}
	path := diffpack.NormalizeRepoPath(rawPath)
	if path == "" {
		return FileRange{}, false
	}
	return FileRange{Path: path, StartLine: startLine, EndLine: endLine}, true
}

func parseLineRange(raw string) (startLine, endLine int, ok bool) {
	if raw == "" {
		return 0, 0, false
	}
	startRaw, endRaw, hasRange := splitLineRange(raw)
	start, err := strconv.Atoi(startRaw)
	if err != nil || start <= 0 {
		return 0, 0, false
	}
	end := start
	if hasRange {
		parsedEnd, err := strconv.Atoi(endRaw)
		if err != nil || parsedEnd <= 0 || parsedEnd < start {
			return 0, 0, false
		}
		end = parsedEnd
	}
	return start, end, true
}

func splitLineRange(raw string) (startRaw, endRaw string, hasRange bool) {
	if before, after, found := strings.Cut(raw, ".."); found {
		return strings.TrimSpace(before), strings.TrimSpace(after), true
	}
	if before, after, found := strings.Cut(raw, "-"); found {
		return strings.TrimSpace(before), strings.TrimSpace(after), true
	}
	return raw, "", false
}
