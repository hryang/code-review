package ctxpack

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/hryang/code-review/internal/diffpack"
)

const deletedSkeletonMaxBytes = 2 * 1024

var (
	hunkHeaderPattern  = regexp.MustCompile(`^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@`)
	deletedDeclPattern = regexp.MustCompile(`(?i)^(?:(?:export|default|pub|public|private|protected|internal|abstract|final|static|async|declare|sealed|data|open)\s+)*(?:func|fn|type|class|def|interface|struct|enum|const|var|let|trait|impl|module|object|record|CREATE\s+(?:TABLE|INDEX|VIEW|FUNCTION|TRIGGER|TYPE))\b`)
)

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

func buildDeletedFileSkeleton(f *diffFile) string {
	header := fmt.Sprintf("<cr_deleted_file_skeleton path=%q status=\"D\" patch_lines=\"%d-%d\">\n", f.Path, f.StartLine, f.EndLine)
	const footer = "</cr_deleted_file_skeleton>\n"
	budget := deletedSkeletonMaxBytes - len(header) - len(footer)
	if budget < 0 {
		return ""
	}
	var decls strings.Builder
	for idx, rawLine := range strings.Split(f.RawPatch, "\n") {
		if !strings.HasPrefix(rawLine, "-") || strings.HasPrefix(rawLine, "---") {
			continue
		}
		content := rawLine[1:]
		if content == "" || content[0] == ' ' || content[0] == '\t' {
			continue
		}
		if !deletedDeclPattern.MatchString(content) {
			continue
		}
		line := fmt.Sprintf("%s // patch_line=%d\n", content, f.StartLine+idx)
		if decls.Len()+len(line) > budget {
			break
		}
		decls.WriteString(line)
	}
	if decls.Len() == 0 {
		const emptyNote = "# no top-level declarations matched\n"
		if len(emptyNote) <= budget {
			decls.WriteString(emptyNote)
		}
	}
	return header + decls.String() + footer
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
