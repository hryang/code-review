package reviewer

import (
	"fmt"
	"io/fs"
	"strings"

	"github.com/hryang/code-review/internal/diffpack"
	"github.com/hryang/code-review/internal/lens"
)

const (
	specDocsOpenTag  = "<cr_spec_docs complete=\"%t\">\n"
	specDocsCloseTag = "</cr_spec_docs>\n"
)

// BuildSpecDocsBlock reads resolved spec documents from the snapshot filesystem
// and greedily inlines whole documents within the architecture authority dual
// caps. Documents that do not fit are omitted whole (never truncated).
func BuildSpecDocsBlock(src fs.FS, specPaths []string, model string) (block string, omitted []string, complete bool, byteCount int) {
	caps := archInlineCapsForModel(model)
	maxEff := caps.AuthorityEff
	maxRaw := caps.AuthorityRaw
	if maxEff <= 0 {
		maxEff = diffpack.MaxArchAuthorityDocsBytes
	}
	if maxRaw <= 0 {
		maxRaw = diffpack.MaxArchAuthorityDocsRawBytes
	}
	openFalse := fmt.Sprintf(specDocsOpenTag, false)
	openTrue := fmt.Sprintf(specDocsOpenTag, true)
	baseEff := diffpack.EffectivePromptBytes(openFalse) + diffpack.EffectivePromptBytes(specDocsCloseTag)
	baseRaw := len(openFalse) + len(specDocsCloseTag)
	usedEff, usedRaw := baseEff, baseRaw
	var body strings.Builder
	included := 0
	ordered := uniqueNonEmptyPaths(specPaths)
	for _, rel := range ordered {
		data, err := readSpecDocSnapshot(src, rel)
		if err != nil || strings.TrimSpace(data) == "" {
			omitted = append(omitted, rel)
			continue
		}
		header := fmt.Sprintf("<spec_doc path=%q>\n", rel)
		footer := "\n</spec_doc>\n"
		trimmed := strings.TrimRight(data, "\n")
		entryEff := diffpack.EffectivePromptBytes(header) + diffpack.EffectivePromptBytes(trimmed) + diffpack.EffectivePromptBytes(footer)
		entryRaw := len(header) + len(trimmed) + len(footer)
		if usedEff+entryEff > maxEff || usedRaw+entryRaw > maxRaw {
			omitted = append(omitted, rel)
			continue
		}
		body.WriteString(header)
		body.WriteString(trimmed)
		body.WriteString(footer)
		usedEff += entryEff
		usedRaw += entryRaw
		included++
	}
	complete = len(omitted) == 0 && included == len(ordered)
	openTag := openFalse
	if complete {
		openTag = openTrue
	}
	var out strings.Builder
	out.WriteString(openTag)
	out.WriteString(body.String())
	out.WriteString(specDocsCloseTag)
	block = out.String()
	byteCount = len(block)
	return block, omitted, complete, byteCount
}

func readSpecDocSnapshot(src fs.FS, rel string) (string, error) {
	if src == nil {
		return "", fs.ErrNotExist
	}
	data, err := fs.ReadFile(src, rel)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func uniqueNonEmptyPaths(paths []string) []string {
	seen := make(map[string]bool)
	out := make([]string, 0, len(paths))
	for _, raw := range paths {
		p := normalizeRepoPath(raw)
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	return out
}

func resolvedSpecLensModel(lensesList []lens.ResolvedLens) string {
	for i := range lensesList {
		if lensesList[i].ID == lensIDSpec && strings.TrimSpace(lensesList[i].Model) != "" {
			return lensesList[i].Model
		}
	}
	return ""
}

func writeSpecDocsAndDiff(b *strings.Builder, ctx *RepoContextSummary) {
	if ctx == nil {
		return
	}
	if ctx.SpecDocsBlock != "" {
		b.WriteString(ctx.SpecDocsBlock)
	}
	if len(ctx.OmittedSpecDocs) > 0 {
		writeStringList(b, "omitted_spec_docs", ctx.OmittedSpecDocs)
	}
	if ctx.SpecInlineDiff != "" {
		b.WriteString("<cr_diff>\n")
		b.WriteString(ctx.SpecInlineDiff)
		if !strings.HasSuffix(ctx.SpecInlineDiff, "\n") {
			b.WriteByte('\n')
		}
		b.WriteString("</cr_diff>\n")
	}
}

func specPromptComplete(ctx *RepoContextSummary) bool {
	return ctx != nil && ctx.SpecDocsComplete && ctx.SpecDiffComplete
}
