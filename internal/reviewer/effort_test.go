package reviewer

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/testutil"
)

func TestReasoningEffortScheduledForRound1LensesLeadAndVerification(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("internal/auth/token.go", []byte("package auth\n\nfunc Valid(t string) bool { return t != \"\" }\n"))
	f.WriteFile("rfcs/auth.md", []byte("# Auth Spec\nValidate tokens.\n"))
	f.CommitAll("add auth token")
	f.WriteFile("internal/auth/token.go", []byte("package auth\n\nfunc Valid(t string, strict bool) bool { return t != \"\" }\n"))

	cfg := config.Default()
	arch := cfg.Lenses[config.LensIDArchitecture]
	arch.Always = true
	cfg.Lenses[config.LensIDArchitecture] = arch

	sr := testutil.NewScriptedRunner()
	sr.SetDefault(testutil.ScriptedResponse{Result: protocol.RunResult{Output: "OK\n"}})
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

	want := map[string]protocol.ReasoningEffort{
		"spec":           protocol.ReasoningEffortMedium,
		"standards":      protocol.ReasoningEffortMedium,
		"simplification": protocol.ReasoningEffortNone,
		"correctness":    protocol.ReasoningEffortHigh,
		"security":       protocol.ReasoningEffortHigh,
		"architecture":   protocol.ReasoningEffortHigh,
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
