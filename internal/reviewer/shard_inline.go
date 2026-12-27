package reviewer

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/hryang/code-review/internal/diffpack"
	"github.com/hryang/code-review/internal/lens"
)

const deletedSkeletonMaxBytes = 2 * 1024

// deletedDeclPattern matches language-agnostic top-level declaration lines in
// deleted files while skipping indented nested declarations and comments.
var deletedDeclPattern = regexp.MustCompile(`(?i)^(?:(?:export|default|pub|public|private|protected|internal|abstract|final|static|async|declare|sealed|data|open)\s+)*(?:func|fn|type|class|def|interface|struct|enum|const|var|let|trait|impl|module|object|record|CREATE\s+(?:TABLE|INDEX|VIEW|FUNCTION|TRIGGER|TYPE))\b`)

type inlineShardState struct {
	applicable bool
	complete   bool
}

func inlineShardStateForPrompt(ctx *RepoContextSummary, l *lens.ResolvedLens) inlineShardState {
	if ctx == nil || l == nil || l.ID == lensIDArchitecture || len(ctx.ShardFiles) == 0 {
		return inlineShardState{}
	}
	shardEff := ctx.ShardEffBytes
	if shardEff <= 0 {
		shardEff = inlineShardWeight(ctx.NetDiff)
	}
	if shardEff > inlineCapForModel(l.Model) {
		return inlineShardState{applicable: true, complete: false}
	}
	excludedLockfiles, hasDeleted := inlineShardExclusions(ctx.NetDiff)
	return inlineShardState{applicable: true, complete: excludedLockfiles == 0 && !hasDeleted}
}

func inlineShardExclusions(netDiff string) (excludedLockfiles int, hasDeleted bool) {
	for _, sl := range diffpack.SplitUnifiedDiff(netDiff, nil) {
		if sl.Tier == diffpack.TierT2ALockfile || diffpack.IsLockfilePath(sl.Path) {
			excludedLockfiles++
			continue
		}
		if sl.Status == "D" {
			hasDeleted = true
		}
	}
	return excludedLockfiles, hasDeleted
}

func inlineShardWeight(netDiff string) int {
	slicesList := diffpack.SplitUnifiedDiff(netDiff, nil)
	total := 0
	for i := range slicesList {
		sl := &slicesList[i]
		eff := diffpack.EffectivePromptBytes(sl.RawPatch)
		if sl.Status == "D" {
			eff = min(eff, deletedFileShardWeightBytes)
		}
		total += eff
	}
	return total
}

func buildInlineShardDiff(netDiff string) (body string, excludedLockfiles int, hasDeleted bool) {
	slicesList := diffpack.SplitUnifiedDiff(netDiff, nil)
	var b strings.Builder
	for i := range slicesList {
		sl := &slicesList[i]
		if sl.Tier == diffpack.TierT2ALockfile || diffpack.IsLockfilePath(sl.Path) {
			excludedLockfiles++
			continue
		}
		if sl.Status == "D" {
			hasDeleted = true
			b.WriteString(buildDeletedFileSkeleton(sl))
			continue
		}
		b.WriteString(sl.RawPatch)
		if !strings.HasSuffix(sl.RawPatch, "\n") {
			b.WriteByte('\n')
		}
	}
	return b.String(), excludedLockfiles, hasDeleted
}

func buildDeletedFileSkeleton(sl *diffpack.FileSlice) string {
	header := fmt.Sprintf("<cr_deleted_file_skeleton path=%q status=\"D\" patch_lines=\"%d-%d\">\n", sl.Path, sl.StartLine, sl.EndLine)
	const footer = "</cr_deleted_file_skeleton>\n"
	budget := deletedSkeletonMaxBytes - len(header) - len(footer)
	if budget < 0 {
		return ""
	}

	var decls strings.Builder
	for idx, rawLine := range strings.Split(sl.RawPatch, "\n") {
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
		line := fmt.Sprintf("%s // patch_line=%d\n", content, sl.StartLine+idx)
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
