package reviewer

import (
	"fmt"
	"strings"
	"testing"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/diffpack"
	"github.com/hryang/code-review/internal/lens"
)

func TestArchInlineCapsAndInlineCapTables(t *testing.T) {
	kb := 1024
	tests := []struct {
		name      string
		model     string
		wantArch  archInlineCaps
		wantLight int
	}{
		{
			name:      "200k or larger keeps full caps",
			model:     "gemini-4-carbon-high",
			wantArch:  archInlineCaps{InlineEff: 160 * kb, InlineRaw: 240 * kb, ShardEff: 120 * kb, ShardRaw: 180 * kb, AuthorityEff: 32 * kb, AuthorityRaw: 48 * kb, SkeletonEff: 24 * kb, SkeletonRaw: 36 * kb, R1Eff: 12 * kb},
			wantLight: 64 * kb,
		},
		{
			name:      "200k claude keeps full caps",
			model:     "claude-sonnet-4-5",
			wantArch:  archInlineCaps{InlineEff: 160 * kb, InlineRaw: 240 * kb, ShardEff: 120 * kb, ShardRaw: 180 * kb, AuthorityEff: 32 * kb, AuthorityRaw: 48 * kb, SkeletonEff: 24 * kb, SkeletonRaw: 36 * kb, R1Eff: 12 * kb},
			wantLight: 64 * kb,
		},
		{
			name:      "128k deepseek downclamps",
			model:     "deepseek-reasoner",
			wantArch:  archInlineCaps{InlineEff: 96 * kb, InlineRaw: 144 * kb, ShardEff: 72 * kb, ShardRaw: 108 * kb, AuthorityEff: 20 * kb, AuthorityRaw: 30 * kb, SkeletonEff: 14 * kb, SkeletonRaw: 21 * kb, R1Eff: 8 * kb},
			wantLight: 64 * kb,
		},
		{
			name:      "unknown model conservatively downclamps to 128k row",
			model:     "custom-private-model",
			wantArch:  archInlineCaps{InlineEff: 96 * kb, InlineRaw: 144 * kb, ShardEff: 72 * kb, ShardRaw: 108 * kb, AuthorityEff: 20 * kb, AuthorityRaw: 30 * kb, SkeletonEff: 14 * kb, SkeletonRaw: 21 * kb, R1Eff: 8 * kb},
			wantLight: 64 * kb,
		},
		{
			name:      "64k model downclamps further",
			model:     "custom-64k",
			wantArch:  archInlineCaps{InlineEff: 48 * kb, InlineRaw: 72 * kb, ShardEff: 36 * kb, ShardRaw: 54 * kb, AuthorityEff: 12 * kb, AuthorityRaw: 18 * kb, SkeletonEff: 8 * kb, SkeletonRaw: 12 * kb, R1Eff: 4 * kb},
			wantLight: 32 * kb,
		},
		{
			name:      "32k light shard clamps to 16 KiB",
			model:     "custom-32k",
			wantArch:  archInlineCaps{InlineEff: 48 * kb, InlineRaw: 72 * kb, ShardEff: 36 * kb, ShardRaw: 54 * kb, AuthorityEff: 12 * kb, AuthorityRaw: 18 * kb, SkeletonEff: 8 * kb, SkeletonRaw: 12 * kb, R1Eff: 4 * kb},
			wantLight: 16 * kb,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := archInlineCapsForModel(tc.model); got != tc.wantArch {
				t.Errorf("archInlineCapsForModel(%q) = %+v, want %+v", tc.model, got, tc.wantArch)
			}
			if got := inlineCapForModel(tc.model); got != tc.wantLight {
				t.Errorf("inlineCapForModel(%q) = %d, want %d", tc.model, got, tc.wantLight)
			}
		})
	}
}

func TestArchitecturePackingAndPromptDownClampAt128K(t *testing.T) {
	bigDiff := buildBigSingleFileDiff("pkg/big.go", 1500)
	ctx := &RepoContextSummary{NetDiff: bigDiff}

	packed128 := BuildArchitectureDiffPackForModel(ctx, "deepseek-reasoner")
	if packed128.Complete {
		t.Fatal("expected 128k model to mark 120 KiB diff incomplete")
	}
	if eff := diffpack.EffectivePromptBytes(packed128.InlineBody); eff > 96*1024 {
		t.Fatalf("128k inline effective bytes = %d, want <= 98304", eff)
	}
	if raw := len(packed128.InlineBody); raw > 144*1024 {
		t.Fatalf("128k inline raw bytes = %d, want <= 147456", raw)
	}

	packed200 := BuildArchitectureDiffPack(ctx)
	if !packed200.Complete {
		t.Fatal("expected default 200k+ model to inline 120 KiB diff losslessly")
	}

	prompt128 := BuildLensPrompt(&LensPromptInput{
		Lens:    &lens.ResolvedLens{ID: config.LensIDArchitecture, Model: "deepseek-reasoner"},
		Context: &RepoContextSummary{NetDiff: bigDiff},
	})
	if !strings.Contains(prompt128, `<cr_inline_production_diff complete="false"`) {
		t.Errorf("128k architecture prompt must use down-clamped pack (complete=false)")
	}
	prompt200 := BuildLensPrompt(&LensPromptInput{
		Lens:    &lens.ResolvedLens{ID: config.LensIDArchitecture, Model: "gemini-4-carbon-high"},
		Context: &RepoContextSummary{NetDiff: bigDiff},
	})
	if !strings.Contains(prompt200, `<cr_inline_production_diff complete="true"`) {
		t.Errorf("200k architecture prompt must inline losslessly (complete=true)")
	}
}

func TestArchShardsAndBreakerShareDownClampedCap(t *testing.T) {
	netDiff := buildBigSingleFileDiff("internal/p0/svc.go", 760) +
		buildBigSingleFileDiff("internal/p1/svc.go", 760) +
		buildBigSingleFileDiff("internal/p2/svc.go", 760)
	const model = "deepseek-reasoner"
	prep := &round1Prep{
		repoRoot: t.TempDir(),
		repoCtx: RepoContextSummary{
			NetDiff:        netDiff,
			ArchPackedDiff: &diffpack.PackedDiff{Complete: false},
		},
	}

	ctxs := buildArchShardContextsForModel(prep, model)
	if len(ctxs) != 3 {
		t.Fatalf("expected 3 arch shards under 84 KiB cap, got %d", len(ctxs))
	}
	for i := range ctxs {
		prep.tasks = append(prep.tasks, waveTask{
			lens:    lens.ResolvedLens{ID: lensIDArchitecture, Runner: "claude", Model: model},
			repoCtx: &ctxs[i],
		})
	}
	if err := validateWaveCircuitBreakers(prep); err != nil {
		t.Fatalf("breaker 3 must share the 84 KiB down-clamped cap and allow 3 shards: %v", err)
	}
}

func buildBigSingleFileDiff(path string, lines int) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "diff --git a/%s b/%s\n--- a/%s\n+++ b/%s\n@@ -1,1 +1,%d @@\n", path, path, path, path, lines)
	line := "+// " + strings.Repeat("x", 76) + "\n"
	for range lines {
		sb.WriteString(line)
	}
	return sb.String()
}

func TestArchRepackContinuationChunksKeepValidHeadersAndManifestRanges(t *testing.T) {
	netDiff := buildBigSingleFileDiff("internal/p0/svc.go", 1000) +
		buildBigSingleFileDiff("internal/p1/svc.go", 1000) +
		buildBigSingleFileDiff("internal/p2/svc.go", 1000)
	prep := &round1Prep{
		repoRoot: t.TempDir(),
		repoCtx: RepoContextSummary{
			NetDiff:        netDiff,
			ArchPackedDiff: &diffpack.PackedDiff{Complete: false},
		},
	}
	ctxs := buildArchShardContexts(prep)
	if len(ctxs) != 2 {
		t.Fatalf("expected repack into 2 shards, got %d", len(ctxs))
	}
	for i := range ctxs {
		manifest := BuildDiffManifest(ctxs[i].NetDiff, ctxs[i].ShardFiles)
		for _, file := range manifest.Files {
			if file.AddedLines+file.DeletedLines == 0 {
				t.Errorf("shard %d file %s lost manifest line counts: %+v", i, file.Path, file)
			}
		}
	}
}
