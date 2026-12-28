package reviewer

import (
	"strings"
	"testing"
	"testing/fstest"

	"github.com/hryang/code-review/internal/lens"
)

func TestBuildSpecDocsBlockCompleteAndOmittedWholeDocs(t *testing.T) {
	t.Run("two docs fit complete", func(t *testing.T) {
		src := fstest.MapFS{
			"docs/a.md": {Data: []byte("# Spec A\n\nSENTINEL_SPEC_A\n")},
			"docs/b.md": {Data: []byte("# Spec B\n\nSENTINEL_SPEC_B\n")},
		}
		block, omitted, complete, bytes := BuildSpecDocsBlock(src, []string{"docs/a.md", "docs/b.md"}, "gemini-helium-high")
		if !complete || len(omitted) != 0 {
			t.Fatalf("expected complete docs: omitted=%v", omitted)
		}
		if bytes == 0 || !strings.Contains(block, `<cr_spec_docs complete="true">`) {
			t.Fatalf("unexpected block: %s", block)
		}
		for _, want := range []string{"SENTINEL_SPEC_A", "SENTINEL_SPEC_B", `<spec_doc path="docs/a.md">`} {
			if !strings.Contains(block, want) {
				t.Errorf("block missing %q:\n%s", want, block)
			}
		}
	})
	t.Run("over budget omits whole document without truncation", func(t *testing.T) {
		docA := "SENTINEL_FULL_DOC_A\n" + strings.Repeat("a", 8000)
		docB := "SENTINEL_FULL_DOC_B\n" + strings.Repeat("b", 8000)
		src := fstest.MapFS{
			"docs/a.md": {Data: []byte(docA)},
			"docs/b.md": {Data: []byte(docB)},
		}
		// custom-32k clamps authority docs to the 64k row (12 KiB effective / 18 KiB raw).
		block, omitted, complete, _ := BuildSpecDocsBlock(src, []string{"docs/a.md", "docs/b.md"}, "custom-32k")
		if complete {
			t.Fatal("expected incomplete spec docs block")
		}
		if len(omitted) != 1 || omitted[0] != "docs/b.md" {
			t.Fatalf("omitted=%v, want [docs/b.md]", omitted)
		}
		if !strings.Contains(block, `<cr_spec_docs complete="false">`) {
			t.Fatalf("expected complete=false block:\n%s", block)
		}
		if !strings.Contains(block, "SENTINEL_FULL_DOC_A") {
			t.Fatalf("doc A should be inlined whole")
		}
		if strings.Contains(block, "SENTINEL_FULL_DOC_B") || strings.Contains(block, "bbbbbb") {
			t.Fatalf("omitted doc B must not be partially inlined:\n%s", block)
		}
	})
}

func TestSpecLensPromptUsesSpecDocsAndDiffInline(t *testing.T) {
	baseCtx := &RepoContextSummary{
		BaseRef:          "main",
		PatchPath:        "/state/round-1.patch",
		SpecPaths:        []string{"docs/a.md"},
		SpecDocsBlock:    "<cr_spec_docs complete=\"true\">\n<spec_doc path=\"docs/a.md\">\nSENTINEL_SPEC_BODY\n</spec_doc>\n</cr_spec_docs>\n",
		SpecDocsComplete: true,
		SpecInlineDiff:   "diff --git a/a.go b/a.go\n+SENTINEL_INLINE_DIFF\n",
		SpecDiffComplete: true,
	}
	prompt := BuildLensPrompt(&LensPromptInput{
		Lens:    &lens.ResolvedLens{ID: lensIDSpec, Model: "gemini-helium-high", SkillContent: "# spec"},
		Context: baseCtx,
	})
	for _, want := range []string{
		`<cr_spec_docs complete="true">`,
		"SENTINEL_SPEC_BODY",
		"SENTINEL_INLINE_DIFF",
		promptContextComplete,
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("spec prompt missing %q:\n%s", want, prompt)
		}
	}
	if strings.Contains(prompt, "resolved_spec_paths") {
		t.Fatalf("resolved_spec_paths must be replaced by cr_spec_docs:\n%s", prompt)
	}
	if got := lensMaxTurns(&lens.ResolvedLens{ID: lensIDSpec}, baseCtx); got != 4 {
		t.Fatalf("spec max turns complete=%d, want 4", got)
	}
	// Diff complete with only exact-path omitted_spec_docs tightens to MaxTurns 6.
	baseCtx.SpecDocsComplete = false
	baseCtx.OmittedSpecDocs = []string{"docs/big.md"}
	baseCtx.SpecDocsBlock = "<cr_spec_docs complete=\"false\">\n</cr_spec_docs>\n"
	if got := lensMaxTurns(&lens.ResolvedLens{ID: lensIDSpec}, baseCtx); got != 6 {
		t.Fatalf("spec max turns docs omitted only=%d, want 6", got)
	}
	docsOnlyPrompt := BuildLensPrompt(&LensPromptInput{
		Lens:    &lens.ResolvedLens{ID: lensIDSpec, Model: "gemini-helium-high", SkillContent: "# spec"},
		Context: baseCtx,
	})
	if strings.Contains(docsOnlyPrompt, promptContextComplete) {
		t.Fatalf("docs-only spec prompt must not claim complete context:\n%s", docsOnlyPrompt)
	}
	if !strings.Contains(docsOnlyPrompt, "omitted_spec_docs") || !strings.Contains(docsOnlyPrompt, "docs/big.md") {
		t.Fatalf("docs-only spec prompt missing omitted docs:\n%s", docsOnlyPrompt)
	}
	if !strings.Contains(docsOnlyPrompt, promptSpecDocsOnly) {
		t.Fatalf("docs-only spec prompt missing 1-turn Read budget phrase:\n%s", docsOnlyPrompt)
	}
	baseCtx.SpecDiffComplete = false
	if got := lensMaxTurns(&lens.ResolvedLens{ID: lensIDSpec}, baseCtx); got != 12 {
		t.Fatalf("spec max turns diff incomplete=%d, want 12", got)
	}
	baseCtx.SpecInlineDiff = ""
	incompletePrompt := BuildLensPrompt(&LensPromptInput{
		Lens:    &lens.ResolvedLens{ID: lensIDSpec, Model: "gemini-helium-high", SkillContent: "# spec"},
		Context: baseCtx,
	})
	if strings.Contains(incompletePrompt, promptContextComplete) {
		t.Fatalf("incomplete spec prompt must not claim complete context:\n%s", incompletePrompt)
	}
	if !strings.Contains(incompletePrompt, "omitted_spec_docs") || !strings.Contains(incompletePrompt, "docs/big.md") {
		t.Fatalf("incomplete spec prompt missing omitted docs:\n%s", incompletePrompt)
	}
}
