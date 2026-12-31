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
	ordered := uniqueNonEmptyPaths(specPaths)
	res := packDocuments(ordered, maxEff, maxRaw, func(rel string) (string, error) {
		if src == nil {
			return "", fs.ErrNotExist
		}
		data, err := fs.ReadFile(src, rel)
		if err != nil {
			return "", err
		}
		return string(data), nil
	}, docPackOptions{
		openTag:   openFalse,
		closeTag:  specDocsCloseTag,
		docTag:    "spec_doc",
		omitEmpty: true,
	})
	complete = len(res.omitted) == 0 && res.included == len(ordered)
	block = res.block
	if !res.wroteAny {
		block = openFalse + specDocsCloseTag
	}
	if complete {
		block = strings.Replace(block, openFalse, fmt.Sprintf(specDocsOpenTag, true), 1)
	}
	return block, res.omitted, complete, len(block)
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

func writeSpecDocsOnly(b *strings.Builder, ctx *RepoContextSummary) {
	if ctx == nil {
		return
	}
	if ctx.SpecDocsBlock != "" {
		b.WriteString(ctx.SpecDocsBlock)
	}
	if len(ctx.OmittedSpecDocs) > 0 {
		writeStringList(b, "omitted_spec_docs", ctx.OmittedSpecDocs)
	}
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
	if delta := strings.TrimSpace(ctx.SpecDeltaDiff); delta != "" {
		b.WriteString("<spec_delta_diff>\n")
		b.WriteString(delta)
		if !strings.HasSuffix(delta, "\n") {
			b.WriteByte('\n')
		}
		b.WriteString("</spec_delta_diff>\n")
		b.WriteString("rule: Round 2 Spec delta re-review: focus on newly added or modified Spec clauses in <spec_delta_diff> and verify conformance against the latest <cr_spec_docs> and latest <cr_diff>; every finding MUST cite an exact spec_path:start-end clause (for example docs/spec.md:12-18) in rule_or_spec_ref and evidence.\n")
	}
	if len(ctx.SpecDiffUnexpanded) > 0 {
		b.WriteString("<cr_unexpanded_spec_diff>\n")
		for _, pointer := range ctx.SpecDiffUnexpanded {
			_, _ = fmt.Fprintf(b, "- %s\n", pointer)
		}
		b.WriteString("</cr_unexpanded_spec_diff>\n")
	}
	if len(ctx.SpecDeltaUnexpanded) > 0 {
		b.WriteString("<cr_unexpanded_spec_delta_diff>\n")
		for _, pointer := range ctx.SpecDeltaUnexpanded {
			_, _ = fmt.Fprintf(b, "- %s\n", pointer)
		}
		b.WriteString("</cr_unexpanded_spec_delta_diff>\n")
	}
}

func specPromptComplete(ctx *RepoContextSummary) bool {
	return ctx != nil && ctx.SpecDocsComplete && ctx.SpecDiffComplete
}

func specPromptDocsOnly(ctx *RepoContextSummary) bool {
	return ctx != nil && ctx.SpecDiffComplete && !ctx.SpecDocsComplete && len(ctx.OmittedSpecDocs) > 0
}
