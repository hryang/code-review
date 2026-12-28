package reviewer

import (
	"fmt"
	"strings"
	"testing"

	"github.com/hryang/code-review/internal/ctxpack"
	"github.com/hryang/code-review/internal/diffpack"
)

func TestBuildGlobalHeaderTruncatesDeterministicallyByRisk(t *testing.T) {
	files := make([]DiffFileEntry, 0, 220)
	files = append(files,
		DiffFileEntry{Path: "pkg/zz-deleted.go", Status: "D"},
		DiffFileEntry{Path: "pkg/aa-renamed.go", OldPath: "pkg/aa-old.go", Status: "R"},
		DiffFileEntry{Path: "pkg/mm-contract.go", Status: "M"},
	)
	for i := range 200 {
		files = append(files, DiffFileEntry{
			Path:   fmt.Sprintf("pkg/low-%03d-%s.go", i, strings.Repeat("x", 80)),
			Status: "M",
		})
	}
	symbols := make([]ctxpack.ChangedSymbol, 0, 302)
	symbols = append(symbols,
		ctxpack.ChangedSymbol{Path: "pkg/zz-deleted.go", Line: 3, Symbol: "Gone", Change: "deleted", Risk: ctxpack.SymbolRiskDeleted, Exported: true},
		ctxpack.ChangedSymbol{Path: "pkg/mm-contract.go", Line: 4, Symbol: "Contract", Change: "signature", Risk: ctxpack.SymbolRiskContract, Exported: true},
	)
	for i := range 300 {
		symbols = append(symbols, ctxpack.ChangedSymbol{
			Path: fmt.Sprintf("pkg/low-%03d-%s.go", i, strings.Repeat("x", 80)),
			Line: 5, Symbol: fmt.Sprintf("Low%d", i), Change: "body", Risk: ctxpack.SymbolRiskOther, Exported: true,
		})
	}
	header := buildGlobalHeader(&DiffManifest{Files: files}, symbols)
	again := buildGlobalHeader(&DiffManifest{Files: files}, symbols)
	if header != again {
		t.Fatal("global header must be byte-identical for identical inputs")
	}
	if eff := diffpack.EffectivePromptBytes(header); eff > maxGlobalHeaderEffBytes {
		t.Fatalf("global header effective bytes=%d > %d", eff, maxGlobalHeaderEffBytes)
	}
	for _, want := range []string{
		"- [D] pkg/zz-deleted.go\n",
		"- [R] pkg/aa-old.go -> pkg/aa-renamed.go\n",
		"- [M] pkg/mm-contract.go\n",
		"Gone [deleted]",
		"Contract [signature]",
		"more files omitted",
		"more changed symbols omitted",
	} {
		if !strings.Contains(header, want) {
			t.Errorf("truncated header missing risk-priority marker %q:\n%s", want, header)
		}
	}
	if strings.Contains(header, "Low299 [body]") {
		t.Errorf("lowest-priority tail symbol must be truncated:\n%s", header)
	}
}

func TestBuildGlobalHeaderSmallWaveIsComplete(t *testing.T) {
	manifest := DiffManifest{Files: []DiffFileEntry{
		{Path: "pkg/a/a.go", Status: "M"},
		{Path: "pkg/b/b.go", Status: "A"},
	}}
	symbols := []ctxpack.ChangedSymbol{
		{Path: "pkg/a/a.go", Line: 3, Symbol: "A", Change: "body", Risk: ctxpack.SymbolRiskOther, Exported: true},
	}
	header := buildGlobalHeader(&manifest, symbols)
	for _, want := range []string{
		"<cr_global_header>",
		"[NON-INTERACTIVE HEADLESS CONSTRAINTS]",
		"- [M] pkg/a/a.go",
		"- [A] pkg/b/b.go",
		"- pkg/a/a.go:3 A [body]",
		"</cr_global_header>",
	} {
		if !strings.Contains(header, want) {
			t.Errorf("small header missing %q:\n%s", want, header)
		}
	}
	if strings.Contains(header, "omitted") {
		t.Errorf("small header must not contain omission markers:\n%s", header)
	}
}
