package reviewer

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/memory"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/runner"
	"github.com/hryang/code-review/internal/testutil"
)

func baseTestConfig() *config.Config {
	cfg := config.Default()
	cfg.Telemetry.Enabled = false
	cfg.Models.Heavy = config.ModelTierConfig{Runner: "claude", Model: "claude-opus-5"}
	cfg.Models.Light = config.ModelTierConfig{Runner: "claude", Model: "claude-sonnet-5"}
	cfg.LeadReviewer = config.LeadReviewerConfig{Runner: "claude", Model: "claude-opus-5"}
	return &cfg
}

const sampleCalcDiff = `diff --git a/pkg/calc/calc.go b/pkg/calc/calc.go
index 1111111..2222222 100644
--- a/pkg/calc/calc.go
+++ b/pkg/calc/calc.go
@@ -1,4 +1,4 @@
 package calc
 
 func Divide(a, b int) int {
-	return a / b
+	return a / (b - 1)
 }
`

func TestV2ZeroCandidateShortCircuitSkipsFalsifier(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("pkg/calc/calc.go", []byte("package calc\n\nfunc Divide(a, b int) int {\n\treturn a / (b - 1)\n}\n"))

	sr := testutil.NewScriptedRunner()
	sr.OnRole(roleHunter, testutil.ScriptedResponse{
		Result: protocol.RunResult{JSON: []byte(`{"findings":[]}`)},
	})

	orch := NewOrchestrator(&OrchestratorOptions{
		HomeDir:       f.HomeDir,
		CRHome:        f.CRHome,
		Config:        baseTestConfig(),
		RunnerFactory: func(string) (protocol.Runner, error) { return sr, nil },
		NoTelemetry:   true,
	})

	res, err := orch.StartRound1(t.Context(), protocol.Round1Request{
		RepoRoot:     f.RepoDir,
		SessionID:    "sess_zero_short",
		BaseRef:      "HEAD",
		NetDiff:      sampleCalcDiff,
		ChangedFiles: []string{"pkg/calc/calc.go"},
		NoExecVerify: true,
	})
	if err != nil {
		t.Fatalf("StartRound1: %v", err)
	}
	if len(res.Output.NewFindings) != 0 {
		t.Fatalf("expected 0 findings, got %+v", res.Output.NewFindings)
	}
	if got := len(sr.RequestsForRole(leadRoleName)); got != 0 {
		t.Fatalf("expected 0 lead_reviewer calls on zero-candidate short-circuit, got %d", got)
	}
}

func TestV2PlusTierDualHunterAndGracefulDegradation(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("pkg/calc/calc.go", []byte("package calc\n\nfunc Divide(a, b int) int {\n\treturn a / (b - 1)\n}\n"))

	cfg := baseTestConfig()
	cfg.Models.Plus = []config.ModelTierConfig{{Runner: "codex", Model: "gpt-6.2-sol"}}

	primary := testutil.NewScriptedRunner()
	primary.OnRole(roleHunter, testutil.ScriptedResponse{
		Result: protocol.RunResult{JSON: []byte(`{"findings":[{"dimension":"correctness","priority":0,"confidence":0.95,"file":"pkg/calc/calc.go","start_line":4,"end_line":4,"title":"Division by zero when b == 1","summary":"b-1 is zero when b equals 1 Fix: guard b == 1 before dividing","failure_scenario":"b==1 makes denominator zero and panics","evidence":"pkg/calc/calc.go:4","rule_or_spec_ref":"","verification_level":"new_regression_test"}]}`)},
	})
	primary.OnRole(leadRoleName, testutil.ScriptedResponse{
		Result: protocol.RunResult{JSON: []byte(`{"new_findings":[{"lenses":["correctness"],"severity":"blocking","file":"pkg/calc/calc.go","start_line":4,"end_line":4,"title":"Division by zero when b == 1","summary":"b-1 is zero when b equals 1 Fix: guard b == 1 before dividing","failure_scenario":"b==1 makes denominator zero and panics","verdict":"confirmed","impact":"crash","source_cluster_ids":["C-001"],"evidence":"pkg/calc/calc.go:4","rule_or_spec_ref":"","requires_verification":true,"verification_level":"new_regression_test"}],"refutations":[],"merges":[],"suppressed_by_precedent":[]}`)},
	})

	secondary := testutil.NewScriptedRunner()
	secondary.OnRole(roleHunter, testutil.ScriptedResponse{
		Err: errors.New("codex temporarily unavailable"),
	})

	orch := NewOrchestrator(&OrchestratorOptions{
		HomeDir: f.HomeDir,
		CRHome:  f.CRHome,
		Config:  cfg,
		RunnerFactory: func(name string) (protocol.Runner, error) {
			if name == "codex" {
				return secondary, nil
			}
			return primary, nil
		},
		NoTelemetry: true,
	})

	res, err := orch.StartRound1(t.Context(), protocol.Round1Request{
		RepoRoot:     f.RepoDir,
		SessionID:    "sess_plus_degrade",
		BaseRef:      "HEAD",
		NetDiff:      sampleCalcDiff,
		ChangedFiles: []string{"pkg/calc/calc.go"},
		Tier:         protocol.ReviewTierPlus,
		NoExecVerify: true,
	})
	if err != nil {
		t.Fatalf("StartRound1 should degrade secondary failure gracefully, got err: %v", err)
	}
	if len(res.Output.NewFindings) != 1 {
		t.Fatalf("expected 1 finding from primary hunter, got %+v", res.Output.NewFindings)
	}
	var sawWarn bool
	for _, w := range res.Warnings {
		if w.Code == "plus_hunter_failed" {
			sawWarn = true
		}
	}
	if !sawWarn {
		t.Fatalf("expected plus_hunter_failed warning, got %+v", res.Warnings)
	}
}

func TestV2DeterministicGateOffDiffCausalityAndExemption(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("pkg/calc/calc.go", []byte("package calc\n\nfunc Divide(a, b int) int {\n\treturn a / (b - 1)\n}\n"))
	f.WriteFile("pkg/caller/caller.go", []byte("package caller\n\nimport \"example/pkg/calc\"\n\nfunc Run() int { return calc.Divide(10, 1) }\n"))
	f.WriteFile("pkg/unrelated/other.go", []byte(strings.Repeat("// untouched line\n", 40)+"func Unrelated() {}\n"))

	plan := &ChangePlan{
		RepoRoot:     f.RepoDir,
		NetDiff:      sampleCalcDiff,
		ChangedFiles: []string{"pkg/calc/calc.go"},
		Precedents: []memory.Precedent{
			{
				ID:    "allow-manual-div",
				Kind:  protocol.PrecedentKindExemption,
				Scope: []string{"pkg/calc/**"},
				Body:  "Allow intentional manual division formula inside calc package.",
			},
		},
	}

	raw := []hunterCandidate{
		{
			File: "pkg/unrelated/other.go", Dimension: "correctness", Priority: 2,
			StartLine: 41, EndLine: 41, Title: "Untouched nit", Summary: "Rename helper", Evidence: "other.go:41",
			HunterID: "primary-heavy", RunnerName: "claude",
		},
		{
			File: "pkg/caller/caller.go", Dimension: "correctness", Priority: 1,
			StartLine: 5, EndLine: 5, Title: "Caller passes b=1 to Divide", Summary: "Divide now panics for caller", Evidence: "calc.Divide(10, 1)",
			HunterID: "primary-heavy", RunnerName: "claude",
		},
		{
			File: "pkg/calc/calc.go", Dimension: "standards", Priority: 2,
			StartLine: 4, EndLine: 4, Title: "Manual division formula", Summary: "Uses manual division formula", Evidence: "pkg/calc/calc.go:4", RuleOrSpecRef: "allow-manual-div",
			HunterID: "primary-heavy", RunnerName: "claude",
		},
	}

	gate := runDeterministicGate(plan, raw)
	if gate.DroppedOffDiff != 1 {
		t.Fatalf("DroppedOffDiff = %d, want 1", gate.DroppedOffDiff)
	}
	if len(gate.Suppressed) != 1 || gate.Suppressed[0].PrecedentID != "allow-manual-div" {
		t.Fatalf("Suppressed = %+v, want [allow-manual-div]", gate.Suppressed)
	}
	if len(gate.Clusters) != 1 || gate.Clusters[0].File != "pkg/caller/caller.go" {
		t.Fatalf("Clusters = %+v, want single cross-file caller cluster", gate.Clusters)
	}
}

func TestV2HunterMaxTurnsZeroToolRescue(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("pkg/calc/calc.go", []byte("package calc\n\nfunc Divide(a, b int) int {\n\treturn a / (b - 1)\n}\n"))

	sr := testutil.NewScriptedRunner()
	sr.OnRoleFunc(roleHunter, func(_ context.Context, req protocol.RunRequest, call int) (protocol.RunResult, error) {
		if call == 0 {
			if req.DisableTools {
				t.Errorf("first hunter call should allow tools")
			}
			return protocol.RunResult{Tokens: protocol.TokenUsage{InputTokens: 100}}, runner.ErrMaxTurns
		}
		if !req.DisableTools || !strings.Contains(req.Prompt, "[FINALIZE_NOW]") {
			t.Errorf("rescue call must disable tools and include [FINALIZE_NOW]")
		}
		return protocol.RunResult{
			JSON:   []byte(`{"findings":[]}`),
			Tokens: protocol.TokenUsage{InputTokens: 40},
		}, nil
	})

	orch := NewOrchestrator(&OrchestratorOptions{
		HomeDir:       f.HomeDir,
		CRHome:        f.CRHome,
		Config:        baseTestConfig(),
		RunnerFactory: func(string) (protocol.Runner, error) { return sr, nil },
		NoTelemetry:   true,
	})

	res, err := orch.StartRound1(t.Context(), protocol.Round1Request{
		RepoRoot:     f.RepoDir,
		SessionID:    "sess_rescue",
		BaseRef:      "HEAD",
		NetDiff:      sampleCalcDiff,
		ChangedFiles: []string{"pkg/calc/calc.go"},
		NoExecVerify: true,
	})
	if err != nil {
		t.Fatalf("StartRound1 failed after zero-tool rescue: %v", err)
	}
	if res.TotalInputTokens != 140 {
		t.Fatalf("TotalInputTokens = %d, want 140 (100+40)", res.TotalInputTokens)
	}
}

type stubVerifyExecutor struct {
	replyOut ReplyVerificationOutcome
}

func (*stubVerifyExecutor) RunVerification(context.Context, *VerificationRequest) (VerificationOutcome, error) {
	return VerificationOutcome{Mode: protocol.VerificationModeStaticReadOnlyFallback}, nil
}

func (s *stubVerifyExecutor) RunReplyVerification(context.Context, *ReplyVerificationRequest) ReplyVerificationOutcome {
	return s.replyOut
}

func TestV2ReplyClampsHollowRebuttalAndFailedEmpiricalScope(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	leadJSON, err := json.Marshal(protocol.LeadRound2Output{
		FindingUpdates: []protocol.LeadFindingUpdate{
			{FindingID: "F-001", NextStatus: protocol.FindingStatusFixed, ReviewerNote: "looks fixed"},
			{FindingID: "F-002", NextStatus: protocol.FindingStatusRebuttalAccepted, ReviewerNote: "accepted"},
		},
		DeltaNewFindings:      []protocol.LeadDeltaFinding{},
		SuppressedByPrecedent: []protocol.SuppressedFinding{},
	})
	if err != nil {
		t.Fatalf("marshal lead JSON: %v", err)
	}

	sr := testutil.NewScriptedRunner()
	sr.OnRole(leadRoleName, testutil.ScriptedResponse{
		Result: protocol.RunResult{JSON: leadJSON},
	})

	orch := NewOrchestrator(&OrchestratorOptions{
		HomeDir:       f.HomeDir,
		CRHome:        f.CRHome,
		Config:        baseTestConfig(),
		RunnerFactory: func(string) (protocol.Runner, error) { return sr, nil },
		VerificationRunner: &stubVerifyExecutor{replyOut: ReplyVerificationOutcome{
			Status:       ReplyVerifyFailed,
			HardFailure:  true,
			FailedScopes: []string{"pkg/calc"},
		}},
		NoTelemetry: true,
	})

	res, err := orch.ReplyRound(t.Context(), protocol.ReplyRoundRequest{
		RepoRoot:  f.RepoDir,
		SessionID: "sess_reply_clamp",
		Round:     2,
		DeltaDiff: sampleCalcDiff,
		Findings: []protocol.Finding{
			{
				ID: "F-001", Severity: protocol.SeverityBlocking, Status: protocol.FindingStatusOpen,
				File: "pkg/calc/calc.go", StartLine: 4, EndLine: 4,
				RequiresVerification: true, VerificationLevel: protocol.VerificationLevelNewRegressionTest,
			},
			{
				ID: "F-002", Severity: protocol.SeverityBlocking, Status: protocol.FindingStatusOpen,
				File: "pkg/calc/calc.go", StartLine: 4, EndLine: 4,
			},
		},
		Responses: []protocol.FindingResponse{
			{FindingID: "F-001", Action: protocol.ReplyActionFix, Summary: "Fixed formula"},
			{FindingID: "F-002", Action: protocol.ReplyActionRebut, Summary: "I disagree", EvidenceRefs: nil},
		},
	})
	if err != nil {
		t.Fatalf("ReplyRound: %v", err)
	}
	if len(res.Output.FindingUpdates) != 2 {
		t.Fatalf("updates len = %d, want 2", len(res.Output.FindingUpdates))
	}
	if res.Output.FindingUpdates[0].NextStatus != protocol.FindingStatusPartial {
		t.Fatalf("F-001 should clamp to partial on failed scope, got %s", res.Output.FindingUpdates[0].NextStatus)
	}
	if res.Output.FindingUpdates[1].NextStatus != protocol.FindingStatusOpen {
		t.Fatalf("F-002 should clamp to open on hollow rebuttal, got %s", res.Output.FindingUpdates[1].NextStatus)
	}
}

func TestV2ReplyEnvUnavailableNeverSynthesizesPassedScopes(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	orch := NewOrchestrator(&OrchestratorOptions{
		HomeDir: f.HomeDir,
		CRHome:  f.CRHome,
		Config:  baseTestConfig(),
		VerificationRunner: &stubVerifyExecutor{replyOut: ReplyVerificationOutcome{
			Status:         ReplyVerifyEnvUnavailable,
			EnvUnavailable: true,
			PassedScopes:   []string{"pkg/calc"},
		}},
		NoTelemetry: true,
	})
	res, err := orch.ReplyRound(t.Context(), protocol.ReplyRoundRequest{
		RepoRoot:         f.RepoDir,
		SessionID:        "sess_env_unavail",
		Round:            2,
		VerificationOnly: true,
		Findings: []protocol.Finding{
			{
				ID: "F-001", Severity: protocol.SeverityBlocking, Status: protocol.FindingStatusOpen,
				File: "pkg/calc/calc.go", StartLine: 4, EndLine: 4,
				RequiresVerification: true, VerificationLevel: protocol.VerificationLevelExistingChecks,
			},
		},
	})
	if err != nil {
		t.Fatalf("ReplyRound: %v", err)
	}
	if len(res.PassedScopes) != 0 {
		t.Fatalf("env_unavailable must never populate PassedScopes, got %v", res.PassedScopes)
	}
	if len(res.Output.FindingUpdates) != 1 || res.Output.FindingUpdates[0].NextStatus != protocol.FindingStatusPartial {
		t.Fatalf("env_unavailable finding update = %+v, want partial", res.Output.FindingUpdates)
	}
}
