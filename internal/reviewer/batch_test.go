package reviewer

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/telemetry"
	"github.com/hryang/code-review/internal/testutil"
)

func TestBatchPhaseLensGatingFailClosedAndRoundTelemetry(t *testing.T) {
	t.Run("package_batch defers spec and propagates monotonic round to telemetry", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		f.WriteFile("pkg/a/a.go", []byte("package a\nvar A = 1\n"))
		f.CommitAll("seed")

		cfg := config.Default()
		sr := testutil.NewScriptedRunner()
		for _, role := range []string{"spec", "standards", "architecture", "correctness", "simplification", "security"} {
			sr.OnRole(role, testutil.ScriptedResponse{Result: protocol.RunResult{Output: "OK\n"}})
		}
		sr.OnRole("lead_reviewer", testutil.ScriptedResponse{
			Result: protocol.RunResult{JSON: []byte(`{"new_findings":[],"suppressed_by_precedent":[]}`)},
		})
		vExec := &fakeVerificationExecutor{outcome: VerificationOutcome{Report: "ok"}}

		orch := NewOrchestrator(&OrchestratorOptions{
			HomeDir:            f.HomeDir,
			CRHome:             f.CRHome,
			Config:             &cfg,
			RunnerFactory:      func(string) (protocol.Runner, error) { return sr, nil },
			VerificationRunner: vExec,
			CacheRoot:          filepath.Join(t.TempDir(), "cache"),
		})
		res, err := orch.StartRound1(t.Context(), protocol.Round1Request{
			RepoRoot:             f.RepoDir,
			SessionID:            "sess_batch_r3",
			Round:                3,
			BaseRef:              "HEAD~1",
			NetDiff:              "diff --git a/pkg/a/a.go b/pkg/a/a.go\n@@ -1,2 +1,2 @@\n-var A = 1\n+var A = 2\n",
			PatchPath:            "/tmp/round-3.batch.patch",
			ChangedFiles:         []string{"pkg/a/a.go"},
			BatchPhase:           protocol.BatchPhasePackageBatch,
			BatchIndex:           2,
			TotalBatches:         4,
			BatchFiles:           []string{"pkg/a/a.go"},
			GlobalChangeOverview: "<cr_global_change_overview>\n- [current_batch] pkg/a (1 files)\n</cr_global_change_overview>\n",
			PriorBatchesDigest:   "<cr_prior_batches_digest>\n- [overruled] F-001\n</cr_prior_batches_digest>\n",
		})
		if err != nil {
			t.Fatalf("StartRound1 failed: %v", err)
		}
		for _, w := range res.Warnings {
			if w.Code == protocol.WarningSpecSourceNotFound {
				t.Fatalf("package_batch must not emit spec_source_not_found warning, got %+v", res.Warnings)
			}
		}
		if vExec.lastReq.BatchPhase != protocol.BatchPhasePackageBatch || vExec.lastReq.PatchPath != "/tmp/round-3.batch.patch" || vExec.lastReq.GlobalChangeOverview == "" {
			t.Fatalf("verification request missing batch context: %+v", vExec.lastReq)
		}
		if sr.CallCount("spec") != 0 {
			t.Fatalf("spec must be deferred in package_batch")
		}
		if sr.CallCount("architecture") != 0 {
			t.Fatalf("architecture must stay skipped when no structural signal in package_batch")
		}
		foundDeferred := false
		for _, lr := range res.LensRuns {
			if lr.Lens == "spec" && lr.Status == "skipped" && lr.SkipReason == "deferred_to_holistic_final" {
				foundDeferred = true
			}
		}
		if !foundDeferred {
			t.Fatalf("expected spec deferred_to_holistic_final in %+v", res.LensRuns)
		}
		leadPrompt := sr.RequestsForRole("lead_reviewer")[0].Prompt
		for _, want := range []string{"snapshot_patch_path: /tmp/round-3.batch.patch", "<cr_global_change_overview>", "<cr_prior_batches_digest>"} {
			if !strings.Contains(leadPrompt, want) {
				t.Errorf("lead prompt missing %q", want)
			}
		}
		evData, err := os.ReadFile(filepath.Join(f.RepoStateDir(), "stats", telemetry.EventsFileName))
		if err != nil {
			t.Fatalf("read events.jsonl: %v", err)
		}
		if !strings.Contains(string(evData), `"round":3`) {
			t.Fatalf("expected telemetry round=3, got:\n%s", string(evData))
		}
	})

	t.Run("holistic_final fails closed when mandatory architecture or spec lens times out", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		f.WriteFile("docs/specs/s.md", []byte("# Spec\n"))
		f.WriteFile("pkg/a/a.go", []byte("package a\nvar A = 1\n"))
		f.CommitAll("seed")

		cfg := config.Default()
		sr := testutil.NewScriptedRunner()
		sr.OnRole("spec", testutil.ScriptedResponse{Result: protocol.RunResult{Output: "OK\n"}})
		sr.OnRole("architecture", testutil.ScriptedResponse{Err: context.DeadlineExceeded})
		sr.OnRole("lead_reviewer", testutil.ScriptedResponse{
			Result: protocol.RunResult{JSON: []byte(`{"new_findings":[],"suppressed_by_precedent":[]}`)},
		})

		orch := NewOrchestrator(&OrchestratorOptions{
			HomeDir:       f.HomeDir,
			CRHome:        f.CRHome,
			Config:        &cfg,
			RunnerFactory: func(string) (protocol.Runner, error) { return sr, nil },
			CacheRoot:     filepath.Join(t.TempDir(), "cache"),
		})
		_, err := orch.StartRound1(t.Context(), protocol.Round1Request{
			RepoRoot:     f.RepoDir,
			SessionID:    "sess_holistic_fail",
			Round:        4,
			BaseRef:      "HEAD~1",
			NetDiff:      "diff --git a/pkg/a/a.go b/pkg/a/a.go\n@@ -1 +1 @@\n+type A interface { Run() int }\n",
			SpecPath:     "docs/specs/s.md",
			ChangedFiles: []string{"pkg/a/a.go"},
			BatchPhase:   protocol.BatchPhaseHolisticFinal,
		})
		if err == nil || !strings.Contains(err.Error(), "holistic_final mandatory lens failed") {
			t.Fatalf("expected fail-closed holistic_final error, got %v", err)
		}
	})

	t.Run("prompts bound oversized package_batch, holistic_final, and spillover diffs", func(t *testing.T) {
		giant := strings.Repeat("+line of diff content for truncation check\n", 2000)
		p1 := BuildLeadRound1Prompt(&LeadRound1PromptInput{
			BaseRef:           "main",
			NetDiff:           giant,
			SnapshotPatchPath: "/tmp/round-5.patch",
			BatchPhase:        protocol.BatchPhaseHolisticFinal,
		})
		if !strings.Contains(p1, "snapshot_patch_path=/tmp/round-5.patch") {
			t.Fatalf("expected holistic_final on-demand patch reference:\n%s", p1)
		}
		p1Batch := BuildLeadRound1Prompt(&LeadRound1PromptInput{
			BaseRef:           "main",
			NetDiff:           giant,
			SnapshotPatchPath: "/tmp/round-2.batch.patch",
			BatchPhase:        protocol.BatchPhasePackageBatch,
		})
		if !strings.Contains(p1Batch, "snapshot_patch_path=/tmp/round-2.batch.patch") {
			t.Fatalf("expected package_batch on-demand patch reference:\n%s", p1Batch)
		}

		p2 := BuildLeadRound2Prompt(&protocol.ReplyRoundRequest{
			SessionID:          "sess_r2",
			Round:              2,
			BaseRef:            "main",
			PatchPath:          "/tmp/round-2.patch",
			SpilloverPatchPath: "/tmp/round-2.spillover.patch",
			SpilloverDiff:      giant,
			DeltaDiff:          "diff --git a/pkg/b/b.go b/pkg/b/b.go\n+delta\n",
			NetDiff:            giant,
			BatchPhase:         protocol.BatchPhaseHolisticFinal,
		}, nil, nil)
		for _, want := range []string{"snapshot_patch_path: /tmp/round-2.patch", "spillover_patch_path: /tmp/round-2.spillover.patch", "spillover_patch_path=/tmp/round-2.spillover.patch", "snapshot_patch_path=/tmp/round-2.patch"} {
			if !strings.Contains(p2, want) {
				t.Errorf("Round 2 prompt missing %q", want)
			}
		}
	})
}
