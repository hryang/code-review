package reviewer

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/pricing"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/testutil"
)

type captureVerifyExecutor struct {
	requests []*VerificationRequest
	outcome  VerificationOutcome
	err      error
}

func (c *captureVerifyExecutor) RunVerification(_ context.Context, req *VerificationRequest) (VerificationOutcome, error) {
	copied := *req
	c.requests = append(c.requests, &copied)
	return c.outcome, c.err
}

func (*captureVerifyExecutor) RunReplyVerification(context.Context, *ReplyVerificationRequest) ReplyVerificationOutcome {
	return ReplyVerificationOutcome{Status: ReplyVerifySkipped}
}

func verificationRoutingConfig() *config.Config {
	cfg := baseTestConfig()
	cfg.Telemetry.Enabled = false
	cfg.LeadReviewer = config.LeadReviewerConfig{Runner: "claude", Model: "lead-model", RunnerExplicit: true, ModelExplicit: true}
	cfg.Models.Heavy = config.ModelTierConfig{
		Runner: "claude", Model: "heavy-model", RunnerExplicit: true, ModelExplicit: true,
		Pricing: &pricing.Rates{InputPer1M: 1000, OutputPer1M: 2000},
	}
	cfg.Models.Light = config.ModelTierConfig{
		Runner: "claude", Model: "light-model", RunnerExplicit: true, ModelExplicit: true,
		Pricing: &pricing.Rates{InputPer1M: 100, OutputPer1M: 200},
	}
	v := cfg.Lenses["verification"]
	v.Enabled = true
	v.Runner = ""
	v.Model = ""
	v.RunnerExplicit = false
	v.ModelExplicit = false
	v.Tier = ""
	v.TierExplicit = false
	v.SandboxMode = protocol.SandboxRepoReadOnly
	v.Timeout = config.Duration(7 * time.Second)
	cfg.Lenses["verification"] = v
	return cfg
}

func runRound1WithVerification(t *testing.T, cfg *config.Config, exec *captureVerifyExecutor) protocol.Round1Result {
	t.Helper()
	f := testutil.NewRepoFixture(t)
	f.WriteFile("pkg/calc/calc.go", []byte("package calc\n\nfunc Divide(a, b int) int {\n\treturn a / (b - 1)\n}\n"))
	sr := testutil.NewScriptedRunner()
	sr.OnRole(roleHunter, testutil.ScriptedResponse{Result: protocol.RunResult{JSON: []byte(`{"findings":[]}`)}})
	orch := NewOrchestrator(&OrchestratorOptions{
		HomeDir:            f.HomeDir,
		CRHome:             f.CRHome,
		Config:             cfg,
		RunnerFactory:      func(string) (protocol.Runner, error) { return sr, nil },
		VerificationRunner: exec,
		NoTelemetry:        true,
	})
	res, err := orch.StartRound1(t.Context(), protocol.Round1Request{
		RepoRoot:     f.RepoDir,
		SessionID:    "sess_verify_routing",
		BaseRef:      "HEAD",
		NetDiff:      sampleCalcDiff,
		ChangedFiles: []string{"pkg/calc/calc.go"},
	})
	if err != nil {
		t.Fatalf("StartRound1: %v", err)
	}
	return res
}

func TestStartRound1VerificationLensRoutingAndBilling(t *testing.T) {
	cfg := verificationRoutingConfig()
	exec := &captureVerifyExecutor{outcome: VerificationOutcome{
		Report:         "## Verification\nNo issues found.",
		Mode:           protocol.VerificationModeStaticReadOnlyFallback,
		SandboxMode:    protocol.SandboxRepoReadOnly,
		Duration:       1500 * time.Millisecond,
		RunnerName:     "actual-verify-runner",
		Model:          "actual-verify-model",
		PromptBytes:    2048,
		OutputBytes:    512,
		Tokens:         protocol.TokenUsage{InputTokens: 1000, OutputTokens: 100},
		EnvUnavailable: false,
	}}
	res := runRound1WithVerification(t, cfg, exec)
	if len(exec.requests) != 1 {
		t.Fatalf("verification requests=%d want 1", len(exec.requests))
	}
	req := exec.requests[0]
	if req.Lens.ID != lensIDVerification || req.Lens.Runner != "claude" || req.Lens.Model != "light-model" || req.Lens.Tier != pricing.TierLight {
		t.Fatalf("verification lens routing wrong: %+v", req.Lens)
	}
	if req.Lens.SandboxMode != protocol.SandboxRepoReadOnly || req.Lens.Timeout != 7*time.Second || req.Timeout != 7*time.Second {
		t.Fatalf("verification sandbox/timeout wrong: lens=%+v reqTimeout=%v", req.Lens, req.Timeout)
	}
	if req.LeadModel != "lead-model" {
		t.Fatalf("LeadModel=%q want lead-model fallback field", req.LeadModel)
	}
	wantCost := 1000*100.0/1e6 + 100*200.0/1e6
	if math.Abs(res.CostUSD-wantCost) > 1e-9 {
		t.Fatalf("Round1 CostUSD=%v want verification finalized cost %v", res.CostUSD, wantCost)
	}
	var inv *protocol.InvocationUsage
	for i := range res.Invocations {
		if res.Invocations[i].Role == lensIDVerification {
			inv = &res.Invocations[i]
			break
		}
	}
	if inv == nil {
		t.Fatalf("missing verification invocation usage: %+v", res.Invocations)
	}
	if inv.Runner != "actual-verify-runner" || inv.Model != "actual-verify-model" {
		t.Fatalf("verification invocation must record actual runner/model, got %+v", *inv)
	}
	if inv.InputTokens != 1000 || inv.OutputTokens != 100 || math.Abs(inv.CostUSD-wantCost) > 1e-9 || inv.CostAccuracy != protocol.CostAccuracyExact || !inv.CostKnown {
		t.Fatalf("verification invocation billing wrong: %+v", *inv)
	}

	// Disabled lens must skip RunVerification entirely.
	cfgDisabled := verificationRoutingConfig()
	v := cfgDisabled.Lenses["verification"]
	v.Enabled = false
	cfgDisabled.Lenses["verification"] = v
	execDisabled := &captureVerifyExecutor{outcome: exec.outcome}
	_ = runRound1WithVerification(t, cfgDisabled, execDisabled)
	if len(execDisabled.requests) != 0 {
		t.Fatalf("disabled verification lens must not invoke executor, got %d calls", len(execDisabled.requests))
	}
}

func TestStartRound1VerificationLensExplicitTierAndModelOverrides(t *testing.T) {
	cfg := verificationRoutingConfig()
	v := cfg.Lenses["verification"]
	v.Tier = pricing.TierHeavy
	v.TierExplicit = true
	cfg.Lenses["verification"] = v
	exec := &captureVerifyExecutor{outcome: VerificationOutcome{Report: "ok", Mode: protocol.VerificationModeStaticReadOnlyFallback}}
	_ = runRound1WithVerification(t, cfg, exec)
	if len(exec.requests) != 1 || exec.requests[0].Lens.Tier != pricing.TierHeavy || exec.requests[0].Lens.Model != "heavy-model" || exec.requests[0].Lens.Runner != "claude" {
		t.Fatalf("explicit tier=heavy routing wrong: %+v", exec.requests)
	}

	cfg2 := verificationRoutingConfig()
	v2 := cfg2.Lenses["verification"]
	v2.Model = "explicit-verify-model"
	v2.ModelExplicit = true
	cfg2.Lenses["verification"] = v2
	exec2 := &captureVerifyExecutor{outcome: VerificationOutcome{Report: "ok", Mode: protocol.VerificationModeStaticReadOnlyFallback}}
	_ = runRound1WithVerification(t, cfg2, exec2)
	if len(exec2.requests) != 1 || exec2.requests[0].Lens.Model != "explicit-verify-model" || exec2.requests[0].Lens.Tier != pricing.TierLight || exec2.requests[0].Lens.Runner != "claude" {
		t.Fatalf("explicit verification model routing wrong: %+v", exec2.requests)
	}
}
