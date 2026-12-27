package ctxpack

import (
	"regexp"
	"strconv"
	"strings"

	"github.com/hryang/code-review/internal/diffpack"
)

var hunkHeaderPattern = regexp.MustCompile(`^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@`)

type diffFile struct {
	Path      string
	OldPath   string
	Status    string
	RawPatch  string
	StartLine int
	EndLine   int
	Hunks     []diffHunk
}

type diffHunk struct {
	OldStart int
	OldCount int
	NewStart int
	NewCount int
	Lines    []hunkLine
}

type hunkLine struct {
	Kind    byte // ' ', '+', '-'
	Text    string
	OldLine int
	NewLine int
}

func parseDiffFiles(netDiff string) []diffFile {
	slicesList := diffpack.SplitUnifiedDiff(netDiff, nil)
	out := make([]diffFile, 0, len(slicesList))
	for i := range slicesList {
		sl := &slicesList[i]
		f := diffFile{
			Path:      diffpack.NormalizeRepoPath(sl.Path),
			OldPath:   diffpack.NormalizeRepoPath(sl.OldPath),
			Status:    sl.Status,
			RawPatch:  sl.RawPatch,
			StartLine: sl.StartLine,
			EndLine:   sl.EndLine,
			Hunks:     parseHunks(sl.RawPatch),
		}
		out = append(out, f)
	}
	return out
}

func parseHunks(rawPatch string) []diffHunk {
	var hunks []diffHunk
	var cur *diffHunk
	oldLine, newLine := 0, 0
	for line := range strings.SplitSeq(rawPatch, "\n") {
		if strings.HasPrefix(line, "@@ ") {
			if cur != nil {
				hunks = append(hunks, *cur)
			}
			h, ok := parseHunkHeader(line)
			if !ok {
				cur = nil
				continue
			}
			cur = &h
			oldLine = h.OldStart
			newLine = h.NewStart
			continue
		}
		if cur == nil || line == "" || strings.HasPrefix(line, `\`) {
			continue
		}
		switch line[0] {
		case ' ':
			cur.Lines = append(cur.Lines, hunkLine{Kind: ' ', Text: line[1:], OldLine: oldLine, NewLine: newLine})
			oldLine++
			newLine++
		case '-':
			cur.Lines = append(cur.Lines, hunkLine{Kind: '-', Text: line[1:], OldLine: oldLine})
			oldLine++
		case '+':
			cur.Lines = append(cur.Lines, hunkLine{Kind: '+', Text: line[1:], NewLine: newLine})
			newLine++
		}
	}
	if cur != nil {
		hunks = append(hunks, *cur)
	}
	return hunks
}

func parseHunkHeader(line string) (diffHunk, bool) {
	m := hunkHeaderPattern.FindStringSubmatch(line)
	if len(m) != 5 {
		return diffHunk{}, false
	}
	oldStart, err1 := strconv.Atoi(m[1])
	newStart, err2 := strconv.Atoi(m[3])
	if err1 != nil || err2 != nil {
		return diffHunk{}, false
	}
	oldCount := 1
	if m[2] != "" {
		if parsed, err := strconv.Atoi(m[2]); err == nil {
			oldCount = parsed
		}
	}
	newCount := 1
	if m[4] != "" {
		if parsed, err := strconv.Atoi(m[4]); err == nil {
			newCount = parsed
		}
	}
	return diffHunk{OldStart: oldStart, OldCount: oldCount, NewStart: newStart, NewCount: newCount}, true
}

func deletedGoSource(f *diffFile) string {
	var b strings.Builder
	for line := range strings.SplitSeq(f.RawPatch, "\n") {
		if strings.HasPrefix(line, "-") && !strings.HasPrefix(line, "---") {
			b.WriteString(line[1:])
			b.WriteByte('\n')
		}
	}
	return b.String()
}
