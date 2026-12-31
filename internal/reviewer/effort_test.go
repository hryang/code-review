package reviewer

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/ctxpack"
	"github.com/hryang/code-review/internal/lens"
	"github.com/hryang/code-review/internal/memory"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/testutil"
)

func TestReasoningEffortScheduledForRound1LensesLeadAndVerification(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("internal/auth/token.go", []byte("package auth\n\nfunc Valid(t string) bool { return t != \"\" }\n"))
	f.WriteFile("rfcs/auth.md", []byte("# Auth Spec\nValidate tokens.\n"))
	f.CommitAll("add auth token")
	f.WriteFile("internal/auth/token.go", []byte("package auth\n\nfunc Valid(t string, strict bool) bool { return t != \"\" }\n"))

	f.WriteFile("CODING_STANDARDS.md", []byte("# Standards\nUse clear names.\n"))
	f.CommitAll("add standards")

	cfg := config.Default()
	arch := cfg.Lenses[config.LensIDArchitecture]
	arch.Always = true
	cfg.Lenses[config.LensIDArchitecture] = arch
	simp := cfg.Lenses[lensIDSimplification]
	simp.Enabled = true
	cfg.Lenses[lensIDSimplification] = simp

	sr := testutil.NewScriptedRunner()
	sr.SetDefault(testutil.ScriptedResponse{Result: protocol.RunResult{Output: "OK\n"}})
	sr.OnRole("correctness", testutil.ScriptedResponse{Result: protocol.RunResult{Output: "- [blocking] internal/auth/token.go:3-3 | bug | Evidence: token validation always returns true | Rule: - | Boundary: -\n"}})
	sr.OnRole("lead_reviewer", testutil.ScriptedResponse{
		Result: protocol.RunResult{JSON: []byte(`{"new_findings":[],"suppressed_by_precedent":[]}`)},
	})
	verifyExec := &fakeVerificationExecutor{outcome: VerificationOutcome{Report: "## verification\nok\n"}}

	orch := NewOrchestrator(&OrchestratorOptions{
		HomeDir:            f.HomeDir,
		CRHome:             f.CRHome,
		Config:             &cfg,
		RunnerFactory:      func(string) (protocol.Runner, error) { return sr, nil },
		VerificationRunner: verifyExec,
		CacheRoot:          filepath.Join(t.TempDir(), "cache"),
	})
	netDiff := "diff --git a/internal/auth/token.go b/internal/auth/token.go\n--- a/internal/auth/token.go\n+++ b/internal/auth/token.go\n@@ -1,3 +1,3 @@\n package auth\n \n-func Valid(t string) bool { return t != \"\" }\n+func Valid(t string, strict bool) bool { return t != \"\" }\n"
	if _, err := orch.StartRound1(t.Context(), protocol.Round1Request{
		RepoRoot:     f.RepoDir,
		SessionID:    "sess_effort_r1",
		BaseRef:      "HEAD~1",
		TreeSHA:      "tree-effort",
		NetDiff:      netDiff,
		SpecPath:     "rfcs/auth.md",
		ChangedFiles: []string{"internal/auth/token.go"},
	}); err != nil {
		t.Fatalf("StartRound1 failed: %v", err)
	}

	// ProductionHeavyHost absorbs active spec/security/architecture into the
	// merged correctness task; simplification and standards remain independent.
	want := map[string]protocol.ReasoningEffort{
		"standards":      protocol.ReasoningEffortMedium,
		"simplification": protocol.ReasoningEffortNone,
		"correctness":    protocol.ReasoningEffortHigh,
		"lead_reviewer":  protocol.ReasoningEffortMedium,
	}
	for role, wantEffort := range want {
		reqs := sr.RequestsForRole(role)
		if len(reqs) == 0 {
			t.Errorf("role %q was not invoked", role)
			continue
		}
		for i := range reqs {
			if reqs[i].Effort != wantEffort {
				t.Errorf("role %q request %d Effort = %q, want %q", role, i, reqs[i].Effort, wantEffort)
			}
		}
	}
	simpReqs := sr.RequestsForRole("simplification")
	if len(simpReqs) == 0 || !simpReqs[0].DisableTools {
		t.Fatalf("vendored simplification must lock DisableTools=true, got %+v", simpReqs)
	}
	if verifyExec.called == 0 {
		t.Fatal("verification executor was not invoked")
	}
	if verifyExec.lastReq.Effort != protocol.ReasoningEffortHigh {
		t.Errorf("verification Effort = %q, want %q", verifyExec.lastReq.Effort, protocol.ReasoningEffortHigh)
	}
}

func TestReplyRoundEffortHighForRebutAndFinalCheck(t *testing.T) {
	tests := []struct {
		name       string
		responses  []protocol.FindingResponse
		finalCheck bool
		want       protocol.ReasoningEffort
	}{
		{
			name:      "normal fix round stays medium",
			responses: []protocol.FindingResponse{{FindingID: "F-001", Action: protocol.ReplyActionFix, Summary: "fixed"}},
			want:      protocol.ReasoningEffortMedium,
		},
		{
			name:      "rebuttal escalates to high",
			responses: []protocol.FindingResponse{{FindingID: "F-001", Action: protocol.ReplyActionRebut, Summary: "spec is wrong"}},
			want:      protocol.ReasoningEffortHigh,
		},
		{
			name:       "final check escalates to high",
			finalCheck: true,
			want:       protocol.ReasoningEffortHigh,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := testutil.NewRepoFixture(t)
			f.WriteFile("pkg/a.go", []byte("package pkg\n"))
			f.CommitAll("add a.go")

			cfg := config.Default()
			sr := testutil.NewScriptedRunner()
			sr.SetDefault(testutil.ScriptedResponse{Result: protocol.RunResult{Output: "OK\n"}})
			sr.OnRoleCall("lead_reviewer", 0, testutil.ScriptedResponse{
				Result: protocol.RunResult{JSON: []byte(`{"new_findings":[],"suppressed_by_precedent":[]}`)},
			})
			sr.OnRoleCall("lead_reviewer", 1, testutil.ScriptedResponse{
				Result: protocol.RunResult{JSON: []byte(`{"finding_updates":[],"delta_new_findings":[],"suppressed_by_precedent":[]}`)},
			})

			orch := NewOrchestrator(&OrchestratorOptions{
				HomeDir:       f.HomeDir,
				CRHome:        f.CRHome,
				Config:        &cfg,
				RunnerFactory: func(string) (protocol.Runner, error) { return sr, nil },
				CacheRoot:     filepath.Join(t.TempDir(), "cache"),
			})
			if _, err := orch.StartRound1(t.Context(), protocol.Round1Request{
				RepoRoot:     f.RepoDir,
				SessionID:    "sess_effort_r2",
				BaseRef:      "HEAD~1",
				TreeSHA:      "tree-r1",
				NetDiff:      "diff --git a/pkg/a.go b/pkg/a.go\n",
				ChangedFiles: []string{"pkg/a.go"},
			}); err != nil {
				t.Fatalf("StartRound1 failed: %v", err)
			}
			if _, err := orch.ReplyRound(t.Context(), protocol.ReplyRoundRequest{
				RepoRoot:  f.RepoDir,
				SessionID: "sess_effort_r2",
				Round:     2,
				BaseRef:   "HEAD~1",
				TreeSHA:   "tree-r2",
				NetDiff:   "diff --git a/pkg/a.go b/pkg/a.go\n",
				DeltaDiff: "diff --git a/pkg/a.go b/pkg/a.go\n",
				Findings: []protocol.Finding{
					{ID: "F-001", Severity: protocol.SeverityBlocking, Status: protocol.FindingStatusOpen, File: "pkg/a.go", Title: "Bug"},
				},
				Responses:    tc.responses,
				IsFinalCheck: tc.finalCheck,
			}); err != nil {
				t.Fatalf("ReplyRound failed: %v", err)
			}
			leadReqs := sr.RequestsForRole("lead_reviewer")
			if len(leadReqs) < 2 {
				t.Fatalf("expected round1 + round2 lead requests, got %d", len(leadReqs))
			}
			last := leadReqs[len(leadReqs)-1]
			if last.Effort != tc.want {
				t.Fatalf("round2 lead Effort = %q, want %q", last.Effort, tc.want)
			}
		})
	}
}

func TestBuildLeadRound2PromptIncludesResolvedSpecPath(t *testing.T) {
	prompt := BuildLeadRound2Prompt(&protocol.ReplyRoundRequest{
		SessionID:        "sess_spec",
		BaseRef:          "main",
		TreeSHA:          "tree",
		ResolvedSpecPath: "docs/specs/main.md",
	}, nil, nil)
	if !strings.Contains(prompt, "resolved_spec_path: docs/specs/main.md") {
		t.Fatalf("round 2 prompt missing resolved_spec_path:\n%s", prompt)
	}
}

func TestShouldDisableSkillLensToolsMatrix(t *testing.T) {
	completePack := &ctxpack.Pack{Complete: true, Body: "<cr_shard_context complete=\"true\">\nok\n</cr_shard_context>\n"}
	incompletePack := &ctxpack.Pack{Complete: false, Body: "<cr_shard_context complete=\"false\">\n</cr_shard_context>\n"}
	zeroDocCtx := &RepoContextSummary{ShardPack: completePack}
	withDocCtx := &RepoContextSummary{
		ShardPack:                  completePack,
		CanonicalDocs:              memory.CanonicalDocs{Agents: "AGENTS.md"},
		StandardsAuthorityPrepared: true,
	}
	withDocOmittedCtx := &RepoContextSummary{
		ShardPack:                     completePack,
		CanonicalDocs:                 memory.CanonicalDocs{Agents: "AGENTS.md"},
		StandardsAuthorityPrepared:    true,
		StandardsOmittedAuthorityDocs: []string{"docs/adr/0001.md"},
	}
	withDocIncompleteShardCtx := &RepoContextSummary{
		ShardPack:                  incompletePack,
		CanonicalDocs:              memory.CanonicalDocs{Agents: "AGENTS.md"},
		StandardsAuthorityPrepared: true,
	}
	specCompleteCtx := &RepoContextSummary{SpecDocsComplete: true, SpecDiffComplete: true}
	specIncompleteCtx := &RepoContextSummary{SpecDocsComplete: false, SpecDiffComplete: true}

	tests := []struct {
		name string
		lens *lens.ResolvedLens
		ctx  *RepoContextSummary
		want bool
	}{
		{
			name: "vendored simplification always disabled",
			lens: &lens.ResolvedLens{ID: lensIDSimplification, ResolvedSource: protocol.LensResolvedVendored},
			ctx:  &RepoContextSummary{ShardPack: incompletePack},
			want: true,
		},
		{
			name: "external simplification keeps tools",
			lens: &lens.ResolvedLens{ID: lensIDSimplification, ResolvedSource: protocol.LensResolvedExternal},
			ctx:  zeroDocCtx,
			want: false,
		},
		{
			name: "vendored spec complete disables tools",
			lens: &lens.ResolvedLens{ID: lensIDSpec, ResolvedSource: protocol.LensResolvedVendored},
			ctx:  specCompleteCtx,
			want: true,
		},
		{
			name: "vendored spec incomplete keeps tools",
			lens: &lens.ResolvedLens{ID: lensIDSpec, ResolvedSource: protocol.LensResolvedVendored},
			ctx:  specIncompleteCtx,
			want: false,
		},
		{
			name: "vendored zero-doc complete standards disables tools",
			lens: &lens.ResolvedLens{ID: lensIDStandards, ResolvedSource: protocol.LensResolvedVendored},
			ctx:  zeroDocCtx,
			want: true,
		},
		{
			name: "vendored standards with prepared complete canonical docs disables tools",
			lens: &lens.ResolvedLens{ID: lensIDStandards, ResolvedSource: protocol.LensResolvedVendored},
			ctx:  withDocCtx,
			want: true,
		},
		{
			name: "vendored standards with omitted canonical docs keeps tools",
			lens: &lens.ResolvedLens{ID: lensIDStandards, ResolvedSource: protocol.LensResolvedVendored},
			ctx:  withDocOmittedCtx,
			want: false,
		},
		{
			name: "vendored standards with incomplete shard keeps tools",
			lens: &lens.ResolvedLens{ID: lensIDStandards, ResolvedSource: protocol.LensResolvedVendored},
			ctx:  withDocIncompleteShardCtx,
			want: false,
		},
		{
			name: "vendored correctness complete disables tools",
			lens: &lens.ResolvedLens{ID: lensIDCorrectness, ResolvedSource: protocol.LensResolvedVendored},
			ctx:  zeroDocCtx,
			want: true,
		},
		{
			name: "vendored correctness incomplete keeps tools",
			lens: &lens.ResolvedLens{ID: lensIDCorrectness, ResolvedSource: protocol.LensResolvedVendored},
			ctx:  &RepoContextSummary{ShardPack: incompletePack},
			want: false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := shouldDisableSkillLensTools(tc.lens, tc.ctx); got != tc.want {
				t.Fatalf("shouldDisableSkillLensTools(%s) = %t, want %t", tc.name, got, tc.want)
			}
		})
	}
}

func TestMicroCorrectnessShardKeepsExportedAddedSymbolHigh(t *testing.T) {
	smallPack := &ctxpack.Pack{Complete: true, Body: "<cr_shard_context complete=\"true\">\nsmall\n</cr_shard_context>\n"}
	correctness := &lens.ResolvedLens{ID: lensIDCorrectness, ResolvedSource: protocol.LensResolvedVendored}

	unexportedHelper := &RepoContextSummary{
		ShardFiles: []string{"pkg/a/helper.go"},
		ShardPack:  smallPack,
	}
	if got := lensReasoningEffort(correctness, unexportedHelper, true); got != protocol.ReasoningEffortMedium {
		t.Fatalf("unexported helper micro shard effort = %q, want %q", got, protocol.ReasoningEffortMedium)
	}

	exportedAdded := &RepoContextSummary{
		ShardFiles: []string{"pkg/a/helper.go"},
		ShardPack:  smallPack,
		WaveChangedSymbols: []ctxpack.ChangedSymbol{
			{Path: "pkg/a/helper.go", Symbol: "SaveAll", Change: ctxpack.SymbolChangeAdded, Risk: ctxpack.SymbolRiskOther},
		},
	}
	if got := lensReasoningEffort(correctness, exportedAdded, true); got != protocol.ReasoningEffortHigh {
		t.Fatalf("exported added micro shard effort = %q, want %q", got, protocol.ReasoningEffortHigh)
	}
}

func TestCorrectnessPromptSkipsChecklistReadWhenComplete(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("pkg/a/a.go", []byte("package a\nfunc A() int { return 1 }\n"))
	f.CommitAll("base")
	f.WriteFile("pkg/a/a.go", []byte("package a\nfunc A() int { return 2 }\n"))

	cfg := config.Default()
	sr := testutil.NewScriptedRunner()
	sr.SetDefault(testutil.ScriptedResponse{Result: protocol.RunResult{Output: "OK\n"}})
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
	if _, err := orch.StartRound1(t.Context(), protocol.Round1Request{
		RepoRoot:     f.RepoDir,
		SessionID:    "sess_corr_inline",
		BaseRef:      "HEAD~1",
		TreeSHA:      "tree-corr-inline",
		NetDiff:      "diff --git a/pkg/a/a.go b/pkg/a/a.go\n--- a/pkg/a/a.go\n+++ b/pkg/a/a.go\n@@ -1,2 +1,2 @@\n package a\n-func A() int { return 1 }\n+func A() int { return 2 }\n",
		ChangedFiles: []string{"pkg/a/a.go"},
	}); err != nil {
		t.Fatalf("StartRound1 failed: %v", err)
	}
	corrReqs := sr.RequestsForRole("correctness")
	if len(corrReqs) != 1 {
		t.Fatalf("expected 1 correctness request, got %d", len(corrReqs))
	}
	prompt := corrReqs[0].Prompt
	if strings.Contains(prompt, `<companion_skill name="checklist">`) {
		t.Errorf("correctness prompt must NOT inline checklist.md")
	}
	if !strings.Contains(prompt, "without calling Read on checklist.md") ||
		!strings.Contains(prompt, "bound any tool inspection on incomplete packs strictly to shard_files") {
		t.Errorf("correctness prompt missing zero-Read checklist & bounded inspection note")
	}
}

func TestTrustBoundaryAndPrecedentGuidanceRules(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("cmd/tool/main.go", []byte("package main\nfunc read(p string) {}\n"))
	emptyDocs := memory.CanonicalDocs{}
	if got := BuildProjectTrustBoundary(f.RepoDir, &emptyDocs); strings.Contains(got, "Local CLI tool") {
		t.Fatalf("empty canonical docs repo with cmd/ must not claim Local CLI tool, got: %s", got)
	}

	f.WriteFile("README.md", []byte("# tool\nA local CLI tool with subcommands.\n"))
	withDocs := memory.CanonicalDocs{Readme: "README.md"}
	if got := BuildProjectTrustBoundary(f.RepoDir, &withDocs); !strings.Contains(got, "Local CLI tool") {
		t.Fatalf("repo with CLI README must claim Local CLI tool, got: %s", got)
	}

	ex := memory.Precedent{ID: "exempt-cli", Kind: protocol.PrecedentKindExemption, Scope: []string{"cmd/**"}, Body: "Allow local os.ReadFile."}
	ru := memory.Precedent{ID: "batch-cap", Kind: protocol.PrecedentKindRule, Scope: []string{"pkg/**"}, Body: "Bound batch size."}
	ctx := &RepoContextSummary{MatchedPrecedents: []memory.Precedent{ex, ru}}

	secPrompt := BuildLensPrompt(&LensPromptInput{
		Lens:    &lens.ResolvedLens{ID: "security", ResolvedSource: protocol.LensResolvedVendored},
		Context: ctx,
	})
	if !strings.Contains(secPrompt, "Exemption auditability:") {
		t.Errorf("security prompt with exemption precedent missing auditability rule")
	}
	stdPrompt := BuildLensPrompt(&LensPromptInput{
		Lens:    &lens.ResolvedLens{ID: lensIDStandards, ResolvedSource: protocol.LensResolvedVendored},
		Context: ctx,
	})
	if !strings.Contains(stdPrompt, "Exemption auditability:") || !strings.Contains(stdPrompt, "Rule precedent operational scope:") {
		t.Errorf("standards prompt missing exemption auditability or rule operational scope guidance")
	}
}
