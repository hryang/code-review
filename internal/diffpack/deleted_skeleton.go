package diffpack

import (
	"fmt"
	"regexp"
	"strings"
)

const deletedSkeletonMaxBytes = 2 * 1024

// deletedDeclPattern matches language-agnostic top-level declaration lines in
// deleted files while skipping indented nested declarations and comments.
var deletedDeclPattern = regexp.MustCompile(`(?i)^(?:(?:export|default|pub|public|private|protected|internal|abstract|final|static|async|declare|sealed|data|open)\s+)*(?:func|fn|type|class|def|interface|struct|enum|const|var|let|trait|impl|module|object|record|CREATE\s+(?:TABLE|INDEX|VIEW|FUNCTION|TRIGGER|TYPE))\b`)

// DeletedFilePatch identifies a deleted file's raw patch and patch line range.
type DeletedFilePatch struct {
	Path      string
	RawPatch  string
	StartLine int
	EndLine   int
}

// BuildDeletedFileSkeleton renders a <=2 KiB summary of top-level declarations
// for a deleted file patch, preserving patch line numbers for follow-up reads.
func BuildDeletedFileSkeleton(patch DeletedFilePatch) string {
	header := fmt.Sprintf("<cr_deleted_file_skeleton path=%q status=\"D\" patch_lines=\"%d-%d\">\n", patch.Path, patch.StartLine, patch.EndLine)
	const footer = "</cr_deleted_file_skeleton>\n"
	budget := deletedSkeletonMaxBytes - len(header) - len(footer)
	if budget < 0 {
		return ""
	}

	var decls strings.Builder
	for idx, rawLine := range strings.Split(patch.RawPatch, "\n") {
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
		line := fmt.Sprintf("%s // patch_line=%d\n", content, patch.StartLine+idx)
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
