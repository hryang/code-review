package reviewer

import (
	"encoding/json"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/ctxpack"
	"github.com/hryang/code-review/internal/lens"
	"github.com/hryang/code-review/internal/memory"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/telemetry"
	"github.com/hryang/code-review/internal/testutil"
)

func TestSpec22ReasoningEffortDispatchMatrix(t *testing.T) {
	codeShardCtx := &RepoContextSummary{
		CanonicalDocs:  memory.CanonicalDocs{CodingStandards: "CODING_STANDARDS.md"},
		ShardTier:      1,
		ShardTierKnown: true,
		ShardFiles:     []string{"pkg/a/a.go"},
		ShardEffBytes:  8 * 1024,
		ShardPack:      &ctxpack.Pack{Complete: true},
	}
	t0Ctx := &RepoContextSummary{
		CanonicalDocs:  memory.CanonicalDocs{CodingStandards: "CODING_STANDARDS.md"},
		ShardTier:      0,
		ShardTierKnown: true,
		ShardFiles:     []string{"docs/specs/x.md"},
		ShardEffBytes:  2 * 1024,
		ShardPack:      &ctxpack.Pack{Complete: true},
	}
	configCtx := &RepoContextSummary{
		CanonicalDocs:  memory.CanonicalDocs{CodingStandards: "CODING_STANDARDS.md"},
		ShardTier:      2,
		ShardTierKnown: true,
		ShardFiles:     []string{"go.mod"},
		ShardEffBytes:  256,
		ShardPack:      &ctxpack.Pack{Complete: true},
	}
	docCtx := &RepoContextSummary{
		CanonicalDocs:  memory.CanonicalDocs{Readme: "README.md"},
		ShardTier:      3,
		ShardTierKnown: true,
		ShardFiles:     []string{"README.md"},
		ShardEffBytes:  256,
		ShardPack:      &ctxpack.Pack{Complete: true},
	}
	zeroDocsFallbackCtx := &RepoContextSummary{
		ShardTier:      1,
		ShardTierKnown: true,
		ShardFiles:     []string{"pkg/a/a.go"},
		ShardEffBytes:  8 * 1024,
		ShardPack:      &ctxpack.Pack{Complete: true},
	}
	microCtx := &RepoContextSummary{
		CanonicalDocs:  memory.CanonicalDocs{Readme: "README.md"},
		ShardTier:      1,
		ShardTierKnown: true,
		ShardFiles:     []string{"pkg/a/a.go"},
		ShardEffBytes:  1024,
		ShardPack:      &ctxpack.Pack{Complete: true},
	}
	contractMicroCtx := *microCtx
	contractMicroCtx.Architecture = ArchitectureAnalysis{ContractFiles: []string{"pkg/a/a.go"}}

	codeLens := func(id string, source protocol.LensResolvedSource) *lens.ResolvedLens {
		return &lens.ResolvedLens{ID: id, Enabled: true, ResolvedSource: source}
	}

	cases := []struct {
		name         string
		lens         *lens.ResolvedLens
		ctx          *RepoContextSummary
		simplEnabled bool
		want         protocol.ReasoningEffort
	}{
		{name: "vendored simplification none", lens: codeLens(lensIDSimplification, protocol.LensResolvedVendored), ctx: codeShardCtx, simplEnabled: true, want: protocol.ReasoningEffortNone},
		{name: "repo simplification none", lens: codeLens(lensIDSimplification, protocol.LensResolvedRepo), ctx: codeShardCtx, simplEnabled: true, want: protocol.ReasoningEffortNone},
		{name: "external simplification none", lens: codeLens(lensIDSimplification, protocol.LensResolvedExternal), ctx: codeShardCtx, simplEnabled: true, want: protocol.ReasoningEffortNone},
		{name: "native cmd not applicable", lens: codeLens(lensIDSimplification, protocol.LensResolvedNativeCmd), ctx: codeShardCtx, simplEnabled: true, want: ""},
		{name: "standards T0 medium", lens: codeLens(lensIDStandards, protocol.LensResolvedVendored), ctx: t0Ctx, simplEnabled: true, want: protocol.ReasoningEffortMedium},
		{name: "standards code medium", lens: codeLens(lensIDStandards, protocol.LensResolvedVendored), ctx: codeShardCtx, simplEnabled: true, want: protocol.ReasoningEffortMedium},
		{name: "standards config none", lens: codeLens(lensIDStandards, protocol.LensResolvedVendored), ctx: configCtx, simplEnabled: true, want: protocol.ReasoningEffortNone},
		{name: "standards ordinary doc none", lens: codeLens(lensIDStandards, protocol.LensResolvedVendored), ctx: docCtx, simplEnabled: true, want: protocol.ReasoningEffortNone},
		{name: "standards zero docs fallback none", lens: codeLens(lensIDStandards, protocol.LensResolvedVendored), ctx: zeroDocsFallbackCtx, simplEnabled: false, want: protocol.ReasoningEffortNone},
		{name: "spec medium", lens: codeLens(lensIDSpec, protocol.LensResolvedVendored), ctx: codeShardCtx, want: protocol.ReasoningEffortMedium},
		{name: "architecture high", lens: codeLens(lensIDArchitecture, protocol.LensResolvedVendored), ctx: codeShardCtx, want: protocol.ReasoningEffortHigh},
		{name: "security high", lens: codeLens(lensIDSecurity, protocol.LensResolvedVendored), ctx: codeShardCtx, want: protocol.ReasoningEffortHigh},
		{name: "verification high", lens: codeLens(lensIDVerification, protocol.LensResolvedVendored), ctx: codeShardCtx, want: protocol.ReasoningEffortHigh},
		{name: "correctness micro medium", lens: codeLens(lensIDCorrectness, protocol.LensResolvedVendored), ctx: microCtx, want: protocol.ReasoningEffortMedium},
		{name: "correctness contract change high", lens: codeLens(lensIDCorrectness, protocol.LensResolvedVendored), ctx: &contractMicroCtx, want: protocol.ReasoningEffortHigh},
		{name: "correctness regular high", lens: codeLens(lensIDCorrectness, protocol.LensResolvedVendored), ctx: codeShardCtx, want: protocol.ReasoningEffortHigh},
		{name: "custom medium", lens: codeLens("custom", protocol.LensResolvedExternal), ctx: codeShardCtx, want: protocol.ReasoningEffortMedium},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := lensReasoningEffort(tc.lens, tc.ctx, tc.simplEnabled); got != tc.want {
				t.Fatalf("lensReasoningEffort(%s) = %q, want %q", tc.name, got, tc.want)
			}
		})
	}
}

func TestSpec22SimplificationSourceRoutingOverrideRetentionAndTools(t *testing.T) {
	const unmodifiedUpstreamSkill = "# Upstream Ponytail Review\nBEFORE_WRITE_SENTINEL\nRead the companion ponytail/SKILL.md.\nRespect `Spec` and `Out of Scope`.\n"
	const unmodifiedCompanion = "# Upstream Ponytail Companion\nCOMPANION_SENTINEL\nBefore you write, grep every caller.\n"
	cases := []struct {
		name       string
		install    func(f *testutil.RepoFixture)
		wantSource protocol.LensResolvedSource
	}{
		{
			name: "repo mounted skill keeps read-only tools",
			install: func(f *testutil.RepoFixture) {
				f.WriteFile(".agents/skills/ponytail-review/SKILL.md", []byte(unmodifiedUpstreamSkill))
				f.WriteFile(".agents/skills/ponytail/SKILL.md", []byte(unmodifiedCompanion))
			},
			wantSource: protocol.LensResolvedRepo,
		},
		{
			name: "external isolated HOME skill keeps read-only tools",
			install: func(f *testutil.RepoFixture) {
				writeReviewerFile(t, filepath.Join(f.HomeDir, ".agents", "skills", "ponytail-review", "SKILL.md"), unmodifiedUpstreamSkill)
				writeReviewerFile(t, filepath.Join(f.HomeDir, ".agents", "skills", "ponytail", "SKILL.md"), unmodifiedCompanion)
			},
			wantSource: protocol.LensResolvedExternal,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := testutil.NewRepoFixture(t)
			f.WriteFile("web/app.ts", []byte("export function run(): number {\n\treturn 1\n}\n"))
			f.CommitAll("base ts")
			f.WriteFile("web/app.ts", []byte("export function run(): number {\n\treturn 2\n}\n"))
			f.WriteConfig("lenses:\n  simplification:\n    skill: ponytail-review\n")
			tc.install(f)

			sr := testutil.NewScriptedRunner()
			for _, role := range []string{"spec", "standards", "architecture", "correctness", "simplification", "security", "verification"} {
				sr.OnRole(role, testutil.ScriptedResponse{Result: protocol.RunResult{Output: "## " + role + "\nNo issues found.\n"}})
			}
			sr.OnRole("lead_reviewer", testutil.ScriptedResponse{Result: protocol.RunResult{JSON: []byte(`{"new_findings":[],"suppressed_by_precedent":[]}`)}})

			orch := NewOrchestrator(&OrchestratorOptions{
				HomeDir:       f.HomeDir,
				CRHome:        f.CRHome,
				RunnerFactory: func(string) (protocol.Runner, error) { return sr, nil },
				CacheRoot:     filepath.Join(t.TempDir(), "cache"),
			})
			res, err := orch.StartRound1(t.Context(), protocol.Round1Request{
				RepoRoot:     f.RepoDir,
				SessionID:    "sess_t03_src",
				BaseRef:      "HEAD~1",
				TreeSHA:      "tree-t03-src",
				NetDiff:      "diff --git a/web/app.ts b/web/app.ts\n--- a/web/app.ts\n+++ b/web/app.ts\n@@ -1,3 +1,3 @@\n export function run(): number {\n-\treturn 1\n+\treturn 2\n }\n",
				ChangedFiles: []string{"web/app.ts"},
			})
			if err != nil {
				t.Fatalf("StartRound1 failed: %v", err)
			}
			reqs := sr.RequestsForRole("simplification")
			if len(reqs) != 1 {
				t.Fatalf("simplification requests = %d, want 1", len(reqs))
			}
			req := reqs[0]
			if req.Effort != protocol.ReasoningEffortNone {
				t.Errorf("simplification Effort = %q, want none", req.Effort)
			}
			if req.DisableTools {
				t.Errorf("mounted simplification skill must NOT lock DisableTools=true")
			}
			if req.MaxTurns != 8 {
				t.Errorf("mounted simplification non-AST shard MaxTurns = %d, want 8", req.MaxTurns)
			}
			overrideOpen := strings.Index(req.Prompt, "<cr_execution_override>")
			lensClose := strings.Index(req.Prompt, "</cr_lens_instructions>")
			if overrideOpen < 0 || lensClose < 0 || overrideOpen <= lensClose {
				t.Fatalf("expected <cr_execution_override> strictly after </cr_lens_instructions>: open=%d close=%d\n%s", overrideOpen, lensClose, req.Prompt)
			}
			override := req.Prompt[overrideOpen:]
			for _, want := range []string{
				"SIMPLIFICATION RESPONSIBILITY BOUNDARY",
				"do NOT call tools to read any `Spec` document",
				"Out of Scope",
			} {
				if !strings.Contains(override, want) {
					t.Errorf("simplification override missing %q:\n%s", want, override)
				}
			}
			for _, want := range []string{"BEFORE_WRITE_SENTINEL", "COMPANION_SENTINEL"} {
				if !strings.Contains(req.Prompt, want) {
					t.Errorf("simplification prompt missing mounted skill/companion marker %q:\n%s", want, req.Prompt)
				}
			}
			foundSource := false
			for i := range res.LensRuns {
				run := &res.LensRuns[i]
				if run.Lens == lensIDSimplification && run.Status == "ok" {
					foundSource = true
					if run.ResolvedSource != tc.wantSource {
						t.Errorf("simplification resolved_source = %q, want %q", run.ResolvedSource, tc.wantSource)
					}
				}
			}
			if !foundSource {
				t.Fatalf("missing ok simplification lens_run: %+v", res.LensRuns)
			}
		})
	}
}

func TestSpec22VendoredSimplificationLocksToolsAndNativeCmdBypassesLLM(t *testing.T) {
	t.Run("vendored simplification locks DisableTools and zero-tool prompt", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		f.WriteFile("web/app.ts", []byte("export function run(): number {\n\treturn 1\n}\n"))
		f.CommitAll("base ts")
		f.WriteFile("web/app.ts", []byte("export function run(): number {\n\treturn 2\n}\n"))

		sr := testutil.NewScriptedRunner()
		for _, role := range []string{"spec", "standards", "architecture", "correctness", "simplification", "security", "verification"} {
			sr.OnRole(role, testutil.ScriptedResponse{Result: protocol.RunResult{Output: "## " + role + "\nNo issues found.\n"}})
		}
		sr.OnRole("lead_reviewer", testutil.ScriptedResponse{Result: protocol.RunResult{JSON: []byte(`{"new_findings":[],"suppressed_by_precedent":[]}`)}})
		orch := NewOrchestrator(&OrchestratorOptions{
			HomeDir:       f.HomeDir,
			CRHome:        f.CRHome,
			RunnerFactory: func(string) (protocol.Runner, error) { return sr, nil },
			CacheRoot:     filepath.Join(t.TempDir(), "cache"),
		})
		if _, err := orch.StartRound1(t.Context(), protocol.Round1Request{
			RepoRoot:     f.RepoDir,
			SessionID:    "sess_t03_vendored",
			BaseRef:      "HEAD~1",
			TreeSHA:      "tree-t03-vendored",
			NetDiff:      "diff --git a/web/app.ts b/web/app.ts\n--- a/web/app.ts\n+++ b/web/app.ts\n@@ -1,3 +1,3 @@\n export function run(): number {\n-\treturn 1\n+\treturn 2\n }\n",
			ChangedFiles: []string{"web/app.ts"},
		}); err != nil {
			t.Fatalf("StartRound1 failed: %v", err)
		}
		reqs := sr.RequestsForRole("simplification")
		if len(reqs) != 1 || !reqs[0].DisableTools || reqs[0].Effort != protocol.ReasoningEffortNone {
			t.Fatalf("vendored simplification request = %+v, want DisableTools=true Effort=none", reqs)
		}
		if !strings.Contains(reqs[0].Prompt, promptContextZeroToolLocked) {
			t.Errorf("vendored incomplete simplification prompt missing zero-tool lock:\n%s", reqs[0].Prompt)
		}
		if strings.Contains(reqs[0].Prompt, "Out of Scope") && strings.Contains(extractPromptTagForTest(t, reqs[0].Prompt, "cr_lens_instructions"), "Out of Scope") {
			t.Errorf("vendored simplification lens instructions must not retain Spec Out of Scope clauses:\n%s", reqs[0].Prompt)
		}
	})

	t.Run("native command simplification uses native executor not LLM runner", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		f.WriteFile("pkg/a/a.go", []byte("package a\nfunc A() int { return 1 }\n"))
		f.CommitAll("base")
		f.WriteFile("pkg/a/a.go", []byte("package a\nfunc A() int { return 2 }\n"))
		f.WriteConfig("lenses:\n  simplification:\n    command: [\"/bin/echo\", \"NATIVE_SIMPLIFICATION_OK\"]\n")

		sr := testutil.NewScriptedRunner()
		for _, role := range []string{"spec", "standards", "architecture", "correctness", "simplification", "security", "verification"} {
			sr.OnRole(role, testutil.ScriptedResponse{Result: protocol.RunResult{Output: "## " + role + "\nNo issues found.\n"}})
		}
		sr.OnRole("lead_reviewer", testutil.ScriptedResponse{Result: protocol.RunResult{JSON: []byte(`{"new_findings":[],"suppressed_by_precedent":[]}`)}})
		orch := NewOrchestrator(&OrchestratorOptions{
			HomeDir:       f.HomeDir,
			CRHome:        f.CRHome,
			RunnerFactory: func(string) (protocol.Runner, error) { return sr, nil },
			CacheRoot:     filepath.Join(t.TempDir(), "cache"),
		})
		res, err := orch.StartRound1(t.Context(), protocol.Round1Request{
			RepoRoot:     f.RepoDir,
			SessionID:    "sess_t03_native",
			BaseRef:      "HEAD~1",
			TreeSHA:      "tree-t03-native",
			NetDiff:      "diff --git a/pkg/a/a.go b/pkg/a/a.go\n--- a/pkg/a/a.go\n+++ b/pkg/a/a.go\n@@ -1,2 +1,2 @@\n package a\n-func A() int { return 1 }\n+func A() int { return 2 }\n",
			ChangedFiles: []string{"pkg/a/a.go"},
		})
		if err != nil {
			t.Fatalf("StartRound1 native cmd failed: %v", err)
		}
		if got := sr.CallCount("simplification"); got != 0 {
			t.Fatalf("native command simplification must not invoke LLM runner, got %d calls", got)
		}
		found := false
		for i := range res.LensRuns {
			run := &res.LensRuns[i]
			if run.Lens == lensIDSimplification && run.Status == "ok" && run.ResolvedSource == protocol.LensResolvedNativeCmd {
				found = true
			}
		}
		if !found {
			t.Fatalf("missing ok native_cmd simplification lens_run: %+v", res.LensRuns)
		}
	})
}

func TestSpec22StandardsSkipMatrixAndOverrideBoundary(t *testing.T) {
	newRunner := func() *testutil.ScriptedRunner {
		sr := testutil.NewScriptedRunner()
		for _, role := range []string{"spec", "standards", "architecture", "correctness", "simplification", "security", "verification"} {
			sr.OnRole(role, testutil.ScriptedResponse{Result: protocol.RunResult{Output: "## " + role + "\nNo issues found.\n"}})
		}
		sr.OnRole("lead_reviewer", testutil.ScriptedResponse{Result: protocol.RunResult{JSON: []byte(`{"new_findings":[],"suppressed_by_precedent":[]}`)}})
		return sr
	}
	seedBare := func(t *testing.T) *testutil.RepoFixture {
		t.Helper()
		f := testutil.NewRepoFixture(t)
		f.RemoveFile("README.md")
		f.WriteFile("pkg/a/a.go", []byte("package a\nfunc A() int { return 1 }\n"))
		f.CommitAll("bare base without canonical docs")
		f.WriteFile("pkg/a/a.go", []byte("package a\nfunc A() int { return 2 }\n"))
		return f
	}
	codeReq := protocol.Round1Request{
		BaseRef:      "HEAD~1",
		TreeSHA:      "tree-t03-std",
		NetDiff:      "diff --git a/pkg/a/a.go b/pkg/a/a.go\n--- a/pkg/a/a.go\n+++ b/pkg/a/a.go\n@@ -1,2 +1,2 @@\n package a\n-func A() int { return 1 }\n+func A() int { return 2 }\n",
		ChangedFiles: []string{"pkg/a/a.go"},
	}

	t.Run("bare repo with simplification enabled skips standards with no_documented_standards", func(t *testing.T) {
		f := seedBare(t)
		sr := newRunner()
		orch := NewOrchestrator(&OrchestratorOptions{
			HomeDir:       f.HomeDir,
			CRHome:        f.CRHome,
			RunnerFactory: func(string) (protocol.Runner, error) { return sr, nil },
			CacheRoot:     filepath.Join(t.TempDir(), "cache"),
		})
		req := codeReq
		req.RepoRoot = f.RepoDir
		req.SessionID = "sess_t03_std_skip"
		res, err := orch.StartRound1(t.Context(), req)
		if err != nil {
			t.Fatalf("StartRound1 failed: %v", err)
		}
		if got := sr.CallCount("standards"); got != 0 {
			t.Fatalf("standards call count = %d, want 0 (zero Runner calls)", got)
		}
		foundSummary := false
		for i := range res.LensRuns {
			run := &res.LensRuns[i]
			if run.Lens == lensIDStandards {
				foundSummary = true
				if run.Status != "skipped" || run.SkipReason != protocol.SkipReasonNoDocumentedStandards {
					t.Errorf("standards summary = %+v, want skipped/no_documented_standards", run)
				}
			}
		}
		if !foundSummary {
			t.Fatalf("missing standards lens_run summary: %+v", res.LensRuns)
		}
		events := readReviewerEvents(t, filepath.Join(f.RepoStateDir(), "stats", telemetry.EventsFileName))
		foundEvent := false
		for i := range events {
			ev := &events[i]
			if ev.EventType == telemetry.EventTypeRunnerInvocation && ev.RunnerInvocation != nil &&
				ev.RunnerInvocation.Role == lensIDStandards &&
				ev.RunnerInvocation.Status == telemetry.RunnerStatusSkipped &&
				ev.RunnerInvocation.SkipOrErrorCode == protocol.SkipReasonNoDocumentedStandards {
				foundEvent = true
			}
		}
		if !foundEvent {
			t.Fatalf("missing telemetry skipped event with no_documented_standards")
		}
	})

	t.Run("bare repo with matched rule precedent runs standards", func(t *testing.T) {
		f := seedBare(t)
		f.WritePrecedent(memory.Precedent{
			ID:        "pkg-rule",
			Kind:      protocol.PrecedentKindRule,
			Scope:     []string{"pkg/**"},
			Source:    "human",
			CreatedAt: "2026-12-22",
			Body:      "Keep package helpers pure.",
		})
		sr := newRunner()
		orch := NewOrchestrator(&OrchestratorOptions{
			HomeDir:       f.HomeDir,
			CRHome:        f.CRHome,
			RunnerFactory: func(string) (protocol.Runner, error) { return sr, nil },
			CacheRoot:     filepath.Join(t.TempDir(), "cache"),
		})
		req := codeReq
		req.RepoRoot = f.RepoDir
		req.SessionID = "sess_t03_std_precedent"
		if _, err := orch.StartRound1(t.Context(), req); err != nil {
			t.Fatalf("StartRound1 failed: %v", err)
		}
		reqs := sr.RequestsForRole("standards")
		if len(reqs) != 1 {
			t.Fatalf("standards requests = %d, want 1 with matched rule precedent", len(reqs))
		}
		if reqs[0].Effort != protocol.ReasoningEffortMedium {
			t.Errorf("standards code shard Effort = %q, want medium", reqs[0].Effort)
		}
	})

	t.Run("bare repo with simplification disabled falls back to EffortNone", func(t *testing.T) {
		f := seedBare(t)
		cfg := config.Default()
		simp := cfg.Lenses[lensIDSimplification]
		simp.Enabled = false
		cfg.Lenses[lensIDSimplification] = simp
		sr := newRunner()
		orch := NewOrchestrator(&OrchestratorOptions{
			HomeDir:       f.HomeDir,
			CRHome:        f.CRHome,
			Config:        &cfg,
			RunnerFactory: func(string) (protocol.Runner, error) { return sr, nil },
			CacheRoot:     filepath.Join(t.TempDir(), "cache"),
		})
		req := codeReq
		req.RepoRoot = f.RepoDir
		req.SessionID = "sess_t03_std_fallback"
		if _, err := orch.StartRound1(t.Context(), req); err != nil {
			t.Fatalf("StartRound1 failed: %v", err)
		}
		reqs := sr.RequestsForRole("standards")
		if len(reqs) != 1 {
			t.Fatalf("standards requests = %d, want 1 fallback run", len(reqs))
		}
		if reqs[0].Effort != protocol.ReasoningEffortNone {
			t.Errorf("fallback standards Effort = %q, want none", reqs[0].Effort)
		}
	})

	t.Run("canonical docs present never skips even T0 and config shards; override declares boundaries", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		f.WriteFile("CODING_STANDARDS.md", []byte("# Standards\n\nKeep state atomic.\n"))
		f.WriteFile("docs/specs/t0.md", []byte("# Design Spec\n\n## Invariant\nOld invariant.\n"))
		f.WriteFile("go.mod", []byte("module example.com/t03\n\ngo 1.24\n"))
		f.CommitAll("base canonical")
		f.WriteFile("docs/specs/t0.md", []byte("# Design Spec\n\n## Invariant\nNew invariant.\n"))
		f.WriteFile("go.mod", []byte("module example.com/t03\n\ngo 1.25\n"))

		sr := newRunner()
		orch := NewOrchestrator(&OrchestratorOptions{
			HomeDir:       f.HomeDir,
			CRHome:        f.CRHome,
			RunnerFactory: func(string) (protocol.Runner, error) { return sr, nil },
			CacheRoot:     filepath.Join(t.TempDir(), "cache"),
		})
		res, err := orch.StartRound1(t.Context(), protocol.Round1Request{
			RepoRoot:     f.RepoDir,
			SessionID:    "sess_t03_std_docs",
			BaseRef:      "HEAD~1",
			TreeSHA:      "tree-t03-std-docs",
			NetDiff:      "diff --git a/docs/specs/t0.md b/docs/specs/t0.md\n--- a/docs/specs/t0.md\n+++ b/docs/specs/t0.md\n@@ -1,4 +1,4 @@\n # Design Spec\n \n ## Invariant\n-Old invariant.\n+New invariant.\n" + "diff --git a/go.mod b/go.mod\n--- a/go.mod\n+++ b/go.mod\n@@ -1,3 +1,3 @@\n module example.com/t03\n \n-go 1.24\n+go 1.25\n",
			ChangedFiles: []string{"docs/specs/t0.md", "go.mod"},
		})
		if err != nil {
			t.Fatalf("StartRound1 failed: %v", err)
		}
		for i := range res.LensRuns {
			if res.LensRuns[i].Lens == lensIDStandards && res.LensRuns[i].SkipReason == protocol.SkipReasonNoDocumentedStandards {
				t.Fatalf("standards must never skip when canonical docs exist: %+v", res.LensRuns)
			}
		}
		reqs := sr.RequestsForRole("standards")
		if len(reqs) < 2 {
			t.Fatalf("standards requests = %d, want >=2 (T0 + config shards)", len(reqs))
		}
		efforts := make(map[protocol.ReasoningEffort]bool)
		for i := range reqs {
			req := &reqs[i]
			efforts[req.Effort] = true
			override := extractPromptTagForTest(t, req.Prompt, "cr_execution_override")
			for _, want := range []string{
				"Generic code smells and code simplification are exclusively owned by the `simplification` Review Lens",
				"archived or superseded historical `Spec`",
			} {
				if !strings.Contains(override, want) {
					t.Errorf("standards override missing %q:\n%s", want, override)
				}
			}
		}
		if !efforts[protocol.ReasoningEffortMedium] || !efforts[protocol.ReasoningEffortNone] {
			t.Errorf("standards efforts = %v, want T0/design Medium and config shard None", efforts)
		}
	})
}

func TestSpec22ArchitectureStageDPromptAndPromptSchemaVersion(t *testing.T) {
	prompt := BuildLensPrompt(&LensPromptInput{
		Lens: &lens.ResolvedLens{ID: lensIDArchitecture, Model: "gemini-4-carbon-high"},
	})
	for _, want := range []string{
		"STAGE D CROSS-BOUNDARY",
		"dependency topology across >= 2 packages",
		"T0 design/spec <-> T1 implementation contract mismatches",
		"cross-round persistent state lifecycle evolution",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("architecture prompt missing Stage D marker %q:\n%s", want, prompt)
		}
	}
	for _, removed := range []string{
		"Until Stage D",
		"retain cross-2+hop",
		"suggested_owner: correctness",
	} {
		if strings.Contains(prompt, removed) {
			t.Errorf("architecture prompt must remove legacy fallback %q:\n%s", removed, prompt)
		}
	}
	if promptSchemaVersion != 3 {
		t.Fatalf("promptSchemaVersion = %d, want 3", promptSchemaVersion)
	}
}

func TestSpec22CompletetrueNegativeStopContractAndMicroCorrectness(t *testing.T) {
	pack := &ctxpack.Pack{Complete: true}
	prompt := BuildLensPrompt(&LensPromptInput{
		Lens: &lens.ResolvedLens{ID: lensIDCorrectness, Model: "gemini-helium-high", SkillContent: "# c"},
		Context: &RepoContextSummary{
			ShardFiles:    []string{"pkg/a/a.go"},
			ShardEffBytes: 1024,
			ShardPack:     pack,
		},
	})
	override := extractPromptTagForTest(t, prompt, "cr_execution_override")
	for _, want := range []string{
		"SINGLE-PASS FORWARD NEGATIVE-STOP CONTRACT",
		`"No issues found."`,
		"unchanged code",
		"one forward pass",
	} {
		if !strings.Contains(override, want) {
			t.Errorf("complete zero-tool override missing %q:\n%s", want, override)
		}
	}

	incomplete := &ctxpack.Pack{Complete: false, Body: `<cr_shard_context complete="false"></cr_shard_context>`}
	incompletePrompt := BuildLensPrompt(&LensPromptInput{
		Lens: &lens.ResolvedLens{ID: lensIDCorrectness, Model: "gemini-helium-high", SkillContent: "# c"},
		Context: &RepoContextSummary{
			ShardFiles:    []string{"pkg/a/a.go"},
			ShardEffBytes: 1024,
			ShardPack:     incomplete,
		},
	})
	if strings.Contains(incompletePrompt, "SINGLE-PASS FORWARD NEGATIVE-STOP CONTRACT") {
		t.Errorf("incomplete shard prompt must not inject negative-stop contract:\n%s", incompletePrompt)
	}

	t.Run("integration micro correctness shard downgrades to Medium", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		f.WriteFile("pkg/a/a.go", []byte("package a\nfunc A() int { return 1 }\n"))
		f.CommitAll("base")
		f.WriteFile("pkg/a/a.go", []byte("package a\nfunc A() int { return 2 }\n"))
		sr := testutil.NewScriptedRunner()
		for _, role := range []string{"spec", "standards", "architecture", "correctness", "simplification", "security", "verification"} {
			sr.OnRole(role, testutil.ScriptedResponse{Result: protocol.RunResult{Output: "## " + role + "\nNo issues found.\n"}})
		}
		sr.OnRole("lead_reviewer", testutil.ScriptedResponse{Result: protocol.RunResult{JSON: []byte(`{"new_findings":[],"suppressed_by_precedent":[]}`)}})
		orch := NewOrchestrator(&OrchestratorOptions{
			HomeDir:       f.HomeDir,
			CRHome:        f.CRHome,
			RunnerFactory: func(string) (protocol.Runner, error) { return sr, nil },
			CacheRoot:     filepath.Join(t.TempDir(), "cache"),
		})
		if _, err := orch.StartRound1(t.Context(), protocol.Round1Request{
			RepoRoot:     f.RepoDir,
			SessionID:    "sess_t03_micro",
			BaseRef:      "HEAD~1",
			TreeSHA:      "tree-t03-micro",
			NetDiff:      "diff --git a/pkg/a/a.go b/pkg/a/a.go\n--- a/pkg/a/a.go\n+++ b/pkg/a/a.go\n@@ -1,2 +1,2 @@\n package a\n-func A() int { return 1 }\n+func A() int { return 2 }\n",
			ChangedFiles: []string{"pkg/a/a.go"},
		}); err != nil {
			t.Fatalf("StartRound1 failed: %v", err)
		}
		reqs := sr.RequestsForRole("correctness")
		if len(reqs) != 1 {
			t.Fatalf("correctness requests = %d, want 1", len(reqs))
		}
		if reqs[0].Effort != protocol.ReasoningEffortMedium {
			t.Errorf("micro correctness Effort = %q, want medium", reqs[0].Effort)
		}
		if reqs[0].DisableTools {
			t.Errorf("micro correctness must keep normal tool settings")
		}
	})
}

func TestSpec22WaveCheckpointPromptSchemaVersionV2Invalidates(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	stateRoot := f.OpenRepoRoot()
	cfg := config.Default()
	ckpt := openWaveCheckpoint(stateRoot, "tree-v3", "base-v3", nil, &cfg, false)
	if ckpt == nil || ckpt.manifest.PromptSchemaVersion != 3 {
		t.Fatalf("initial checkpoint manifest = %+v, want prompt_schema_version=3", ckpt)
	}
	manifestRel := path.Join(ckpt.dirRel, waveCheckpointManifestF)
	raw, err := stateRoot.ReadFile(manifestRel)
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	var manifest map[string]any
	if unmarshalErr := json.Unmarshal(raw, &manifest); unmarshalErr != nil {
		t.Fatalf("unmarshal manifest: %v", unmarshalErr)
	}
	manifest["prompt_schema_version"] = float64(2)
	stale, marshalErr := json.MarshalIndent(manifest, "", "  ")
	if marshalErr != nil {
		t.Fatalf("marshal stale manifest: %v", marshalErr)
	}
	if writeErr := stateRoot.WriteFileAtomic(manifestRel, append(stale, '\n'), 0o600); writeErr != nil {
		t.Fatalf("write stale v2 manifest: %v", writeErr)
	}
	staleEntryRel := path.Join(ckpt.dirRel, "stale.json")
	if writeErr := stateRoot.WriteFileAtomic(staleEntryRel, []byte(`{"stale":true}`), 0o600); writeErr != nil {
		t.Fatalf("write stale cache entry: %v", writeErr)
	}
	rebuilt := openWaveCheckpoint(stateRoot, "tree-v3", "base-v3", nil, &cfg, false)
	if rebuilt == nil || rebuilt.manifest.PromptSchemaVersion != 3 {
		t.Fatalf("rebuilt checkpoint = %+v, want prompt_schema_version=3", rebuilt)
	}
	if _, readErr := stateRoot.ReadFile(staleEntryRel); readErr == nil {
		t.Fatalf("v2 checkpoint cache entry was not cleared on rebuild")
	}
	afterRaw, readErr := stateRoot.ReadFile(manifestRel)
	if readErr != nil {
		t.Fatalf("reread manifest: %v", readErr)
	}
	var after map[string]any
	if unmarshalErr := json.Unmarshal(afterRaw, &after); unmarshalErr != nil {
		t.Fatalf("unmarshal rebuilt manifest: %v", unmarshalErr)
	}
	if after["prompt_schema_version"] != float64(3) {
		t.Fatalf("rebuilt manifest prompt_schema_version = %v, want 3", after["prompt_schema_version"])
	}
}

func writeReviewerFile(t *testing.T, filePath, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(filePath), 0o750); err != nil {
		t.Fatalf("mkdir %s: %v", filePath, err)
	}
	if err := os.WriteFile(filePath, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", filePath, err)
	}
}

func readReviewerEvents(t *testing.T, eventsPath string) []telemetry.Event {
	t.Helper()
	data, err := os.ReadFile(eventsPath)
	if err != nil {
		t.Fatalf("read events: %v", err)
	}
	var events []telemetry.Event
	for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var ev telemetry.Event
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("unmarshal event %q: %v", line, err)
		}
		events = append(events, ev)
	}
	return events
}
