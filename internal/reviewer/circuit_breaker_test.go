package reviewer

import (
	"fmt"
	"strings"
	"testing"

	"github.com/hryang/code-review/internal/diffpack"
	"github.com/hryang/code-review/internal/lens"
)

func TestValidateWaveCircuitBreakersArchDocLockfileAndShardCap(t *testing.T) {
	t.Run("breaker 2 rejects non-design prose doc and lockfile in arch inline diff", func(t *testing.T) {
		for _, badPath := range []string{"README.md", "docs/user-guide-zh.md", "pnpm-lock.yaml"} {
			prep := &round1Prep{
				repoRoot: t.TempDir(),
				tasks: []waveTask{{
					lens: lens.ResolvedLens{ID: lensIDArchitecture, Runner: "agy", Model: "gemini-4-carbon-high"},
					repoCtx: &RepoContextSummary{
						ArchPackedDiff: &diffpack.PackedDiff{
							InlineBody: fmt.Sprintf("diff --git a/%s b/%s\n@@ -1 +1 @@\n+noise\n", badPath, badPath),
							Complete:   true,
						},
					},
				}},
			}
			if err := validateWaveCircuitBreakers(prep); err == nil {
				t.Errorf("expected breaker 2 error for %s in arch inline diff", badPath)
			}
		}

		// Marker-promoted T0 doc outside docs/specs/ must NOT false-trip breaker 2.
		promoted := &round1Prep{
			repoRoot: t.TempDir(),
			tasks: []waveTask{{
				lens: lens.ResolvedLens{ID: lensIDArchitecture, Runner: "agy", Model: "gemini-4-carbon-high"},
				repoCtx: &RepoContextSummary{
					ArchPackedDiff: &diffpack.PackedDiff{
						InlineBody: "diff --git a/docs/custom-rfc.md b/docs/custom-rfc.md\n@@ -1 +1 @@\n+## Problem Statement\n",
						Complete:   true,
					},
				},
			}},
		}
		if err := validateWaveCircuitBreakers(promoted); err != nil {
			t.Errorf("marker-promoted T0 doc falsely tripped breaker 2: %v", err)
		}
	})

	t.Run("breaker 3 rejects carbon arch shard count exceeding ceil(uncoveredEff/140KiB)", func(t *testing.T) {
		smallDiff := "diff --git a/pkg/a/a.go b/pkg/a/a.go\n@@ -1 +1 @@\n+" + strings.Repeat("a", 50*1024) + "\n"
		archTask := waveTask{
			lens:    lens.ResolvedLens{ID: lensIDArchitecture, Runner: "agy", Model: "gemini-4-carbon-high"},
			repoCtx: &RepoContextSummary{NetDiff: smallDiff, ArchPackedDiff: &diffpack.PackedDiff{InlineBody: smallDiff, Complete: true}},
		}
		prep := &round1Prep{
			repoRoot: t.TempDir(),
			repoCtx:  RepoContextSummary{NetDiff: smallDiff},
			tasks:    []waveTask{archTask, archTask},
		}
		if err := validateWaveCircuitBreakers(prep); err == nil {
			t.Fatalf("expected breaker 3 error for 2 carbon arch shards on 50 KiB diff")
		}
	})

	t.Run("3x80KiB files repack into <=2 arch shards without tripping breaker 3", func(t *testing.T) {
		var sb strings.Builder
		for i := range 3 {
			name := fmt.Sprintf("internal/p%d/svc.go", i)
			fmt.Fprintf(&sb, "diff --git a/%s b/%s\n--- a/%s\n+++ b/%s\n@@ -1,1 +1,1000 @@\n", name, name, name, name)
			for range 1000 {
				sb.WriteString("+// " + strings.Repeat("x", 76) + "\n")
			}
		}
		netDiff := sb.String()
		prep := &round1Prep{
			repoRoot: t.TempDir(),
			repoCtx: RepoContextSummary{
				NetDiff:        netDiff,
				ArchPackedDiff: &diffpack.PackedDiff{Complete: false},
			},
		}
		ctxs := buildArchShardContexts(prep)
		if len(ctxs) != 2 {
			t.Fatalf("expected 2 arch shards for 3x80KiB (~240KiB) diff, got %d", len(ctxs))
		}
		for i := range ctxs {
			prep.tasks = append(prep.tasks, waveTask{
				lens:    lens.ResolvedLens{ID: lensIDArchitecture, Runner: "agy", Model: "gemini-4-carbon-high"},
				repoCtx: &ctxs[i],
			})
		}
		if err := validateWaveCircuitBreakers(prep); err != nil {
			t.Fatalf("repacked 3x80KiB arch shards tripped breaker: %v", err)
		}
	})

	t.Run("breaker 3 rejects planned arch shard count above cap", func(t *testing.T) {
		smallDiff := "diff --git a/pkg/a/a.go b/pkg/a/a.go\n@@ -1 +1 @@\n+" + strings.Repeat("a", 50*1024) + "\n"
		archTask := waveTask{
			lens:    lens.ResolvedLens{ID: lensIDArchitecture, Runner: "agy", Model: "gemini-4-carbon-high"},
			repoCtx: &RepoContextSummary{NetDiff: smallDiff, ArchPackedDiff: &diffpack.PackedDiff{InlineBody: smallDiff, Complete: true}},
		}
		prep := &round1Prep{
			repoRoot:              t.TempDir(),
			repoCtx:               RepoContextSummary{NetDiff: smallDiff},
			archPlannedShardCount: 2,
			tasks:                 []waveTask{archTask, archTask},
		}
		if err := validateWaveCircuitBreakers(prep); err == nil || !strings.Contains(err.Error(), "planned shard count 2 exceeds cap 1") {
			t.Fatalf("expected breaker 3 planned count cap error, got %v", err)
		}
	})
}
