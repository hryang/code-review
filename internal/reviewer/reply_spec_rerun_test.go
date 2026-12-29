package reviewer

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/runner"
	"github.com/hryang/code-review/internal/testutil"
)

type concurrentReplyVerifyExecutor struct {
	started sync.Once
	startCh chan struct{}
	release chan struct{}
}

func (*concurrentReplyVerifyExecutor) RunVerification(context.Context, *VerificationRequest) (VerificationOutcome, error) {
	return VerificationOutcome{}, nil
}

func (c *concurrentReplyVerifyExecutor) RunReplyVerification(ctx context.Context, _ *ReplyVerificationRequest) ReplyVerificationOutcome {
	c.started.Do(func() { close(c.startCh) })
	select {
	case <-c.release:
	case <-ctx.Done():
	}
	return ReplyVerificationOutcome{Status: ReplyVerifyPassed, Report: "## verification\npassed\n"}
}

func TestReplySpecDeltaRerunRunsConcurrentlyWithSandboxVerification(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("docs/spec.md", []byte("# Spec\n\n## Clause\nOld clause.\n"))
	f.WriteFile("foo.go", []byte("package foo\n\nfunc Answer() int {\n\treturn 1\n}\n"))
	f.CommitAll("add spec and foo")
	treeSHA := strings.TrimSpace(f.RunGit("rev-parse", "HEAD^{tree}"))

	cfg := config.Default()
	verifyExec := &concurrentReplyVerifyExecutor{
		startCh: make(chan struct{}),
		release: make(chan struct{}),
	}
	specStarted := make(chan struct{})
	releaseSpec := make(chan struct{})
	var specOnce sync.Once

	sr := testutil.NewScriptedRunner()
	sr.OnRoleFunc("spec", func(ctx context.Context, _ protocol.RunRequest, _ int) (protocol.RunResult, error) {
		specOnce.Do(func() { close(specStarted) })
		select {
		case <-releaseSpec:
		case <-ctx.Done():
			return protocol.RunResult{}, ctx.Err()
		}
		return protocol.RunResult{Output: "SPEC_RERUN_REPORT_CONCURRENCY\nfoo.go:4 violates docs/spec.md:4\n"}, nil
	})
	sr.OnRole("lead_reviewer", testutil.ScriptedResponse{Result: protocol.RunResult{JSON: []byte(`{
		"finding_updates":[{"finding_id":"F-001","next_status":"fixed","reviewer_note":"verified"}],
		"delta_new_findings":[],
		"suppressed_by_precedent":[]
	}`)}})

	orch := NewOrchestrator(&OrchestratorOptions{
		HomeDir:            f.HomeDir,
		CRHome:             f.CRHome,
		Config:             &cfg,
		RunnerFactory:      func(string) (protocol.Runner, error) { return sr, nil },
		VerificationRunner: verifyExec,
		CacheRoot:          filepath.Join(t.TempDir(), "cache"),
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	delta := "diff --git a/docs/spec.md b/docs/spec.md\n--- a/docs/spec.md\n+++ b/docs/spec.md\n@@ -1,4 +1,4 @@\n # Spec\n \n ## Clause\n-Old clause.\n+New clause requires return 3.\n"
	req := protocol.ReplyRoundRequest{
		RepoRoot:          f.RepoDir,
		SessionID:         "sess_concurrent_spec_rerun",
		Round:             2,
		BaseRef:           "HEAD",
		TreeSHA:           treeSHA,
		NetDiff:           delta,
		DeltaDiff:         delta,
		ResolvedSpecPath:  "docs/spec.md",
		ResolvedSpecPaths: []string{"docs/spec.md"},
		SpecRerunPaths:    []string{"docs/spec.md"},
		SpecDeltaDiff:     delta,
		Findings: []protocol.Finding{{
			ID:                   "F-001",
			Severity:             protocol.SeverityBlocking,
			Status:               protocol.FindingStatusOpen,
			File:                 "foo.go",
			StartLine:            4,
			EndLine:              4,
			Title:                "Round1 finding",
			RequiresVerification: true,
			VerificationLevel:    protocol.VerificationLevelExistingChecks,
		}},
		Responses: []protocol.FindingResponse{{
			FindingID: "F-001",
			Action:    protocol.ReplyActionFix,
			Summary:   "fix applied",
			Verification: &protocol.VerificationEvidence{
				Command:       "go test ./...",
				OutputSummary: "PASS",
			},
		}},
	}

	type replyResult struct {
		res protocol.ReplyRoundResult
		err error
	}
	done := make(chan replyResult, 1)
	go func() {
		res, err := orch.ReplyRound(ctx, req)
		done <- replyResult{res: res, err: err}
	}()

	select {
	case <-verifyExec.startCh:
	case <-ctx.Done():
		t.Fatal("sandbox verification did not start before spec rerun completed")
	}
	select {
	case <-specStarted:
	case <-ctx.Done():
		t.Fatal("spec delta rerun did not start concurrently with sandbox verification")
	}
	close(verifyExec.release)
	close(releaseSpec)

	got := <-done
	if got.err != nil {
		t.Fatalf("ReplyRound error: %v", got.err)
	}
	if len(got.res.LensRuns) != 1 || got.res.LensRuns[0].Lens != lensIDSpec || got.res.LensRuns[0].Status != "ok" {
		t.Fatalf("spec rerun lens_runs = %+v", got.res.LensRuns)
	}
	if got.res.SpecRerunReport != "SPEC_RERUN_REPORT_CONCURRENCY\nfoo.go:4 violates docs/spec.md:4\n" {
		t.Fatalf("SpecRerunReport = %q", got.res.SpecRerunReport)
	}
	specReqs := sr.RequestsForRole(lensIDSpec)
	if len(specReqs) != 1 {
		t.Fatalf("spec rerun requests = %d, want 1", len(specReqs))
	}
	if specReqs[0].Model != config.DefaultLensModel {
		t.Fatalf("spec rerun model = %q, want %q", specReqs[0].Model, config.DefaultLensModel)
	}
	for _, want := range []string{"<cr_spec_docs", "## Clause", "<spec_delta_diff>", "<cr_diff>", "spec_path:start-end"} {
		if !strings.Contains(specReqs[0].Prompt, want) {
			t.Errorf("spec rerun prompt missing %q:\n%s", want, specReqs[0].Prompt)
		}
	}
	leadReqs := sr.RequestsForRole(leadRoleName)
	if len(leadReqs) != 1 || !strings.Contains(leadReqs[0].Prompt, "<spec_rerun_report>") || !strings.Contains(leadReqs[0].Prompt, "SPEC_RERUN_REPORT_CONCURRENCY") {
		t.Fatalf("lead prompt missing injected spec rerun report (%d requests)", len(leadReqs))
	}
}

func TestReplyRoundSpecRerunTokensIncludedInBudget(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("docs/spec.md", []byte("# Spec\n\n## Clause\nOld clause.\n"))
	f.WriteFile("foo.go", []byte("package foo\n\nfunc Answer() int {\n\treturn 1\n}\n"))
	f.CommitAll("add spec and foo")
	treeSHA := strings.TrimSpace(f.RunGit("rev-parse", "HEAD^{tree}"))

	cfg := config.Default()
	sr := testutil.NewScriptedRunner()
	sr.OnRole(lensIDSpec, testutil.ScriptedResponse{Result: protocol.RunResult{
		Output: "## spec\nReport.\n",
		Tokens: protocol.TokenUsage{InputTokens: 700, OutputTokens: 10},
	}})
	sr.OnRole(leadRoleName, testutil.ScriptedResponse{Result: protocol.RunResult{
		JSON:   []byte(`{"finding_updates":[],"delta_new_findings":[],"suppressed_by_precedent":[]}`),
		Tokens: protocol.TokenUsage{InputTokens: 400, OutputTokens: 20},
	}})
	orch := NewOrchestrator(&OrchestratorOptions{
		HomeDir:       f.HomeDir,
		CRHome:        f.CRHome,
		Config:        &cfg,
		RunnerFactory: func(string) (protocol.Runner, error) { return sr, nil },
		CacheRoot:     filepath.Join(t.TempDir(), "cache"),
	})
	delta := "diff --git a/docs/spec.md b/docs/spec.md\n--- a/docs/spec.md\n+++ b/docs/spec.md\n@@ -1,4 +1,4 @@\n # Spec\n \n ## Clause\n-Old clause.\n+New clause.\n"
	res, err := orch.ReplyRound(t.Context(), protocol.ReplyRoundRequest{
		RepoRoot:          f.RepoDir,
		SessionID:         "sess_spec_rerun_budget",
		Round:             2,
		BaseRef:           "HEAD",
		TreeSHA:           treeSHA,
		NetDiff:           delta,
		DeltaDiff:         delta,
		ResolvedSpecPath:  "docs/spec.md",
		ResolvedSpecPaths: []string{"docs/spec.md"},
		SpecRerunPaths:    []string{"docs/spec.md"},
		SpecDeltaDiff:     delta,
		NoExecVerify:      true,
		PriorInputTokens:  100,
		MaxInputTokens:    1150,
	})
	if err != nil {
		t.Fatalf("ReplyRound error: %v", err)
	}
	if res.TotalInputTokens != 1100 {
		t.Fatalf("TotalInputTokens = %d, want 1100 (spec rerun + lead)", res.TotalInputTokens)
	}
	if !res.BudgetExceeded {
		t.Fatalf("BudgetExceeded = false, want true (prior 100 + spec 700 + lead 400 > 1150)")
	}
}

func TestReplyRoundSpecRerunFailsClosedOnSnapshotOpenError(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("docs/spec.md", []byte("# Spec\n\n## Clause\nOld clause.\n"))
	f.WriteFile("foo.go", []byte("package foo\n\nfunc Answer() int {\n\treturn 1\n}\n"))
	f.CommitAll("add spec and foo")

	badTreeSHA := strings.Repeat("deadbeef", 5)
	cfg := config.Default()
	sr := testutil.NewScriptedRunner()
	sr.OnRole(lensIDSpec, testutil.ScriptedResponse{Result: protocol.RunResult{Output: "unexpected spec run\n"}})
	sr.OnRole(leadRoleName, testutil.ScriptedResponse{Result: protocol.RunResult{
		JSON: []byte(`{"finding_updates":[],"delta_new_findings":[],"suppressed_by_precedent":[]}`),
	}})
	orch := NewOrchestrator(&OrchestratorOptions{
		HomeDir:       f.HomeDir,
		CRHome:        f.CRHome,
		Config:        &cfg,
		RunnerFactory: func(string) (protocol.Runner, error) { return sr, nil },
		CacheRoot:     filepath.Join(t.TempDir(), "cache"),
	})
	delta := "diff --git a/docs/spec.md b/docs/spec.md\n--- a/docs/spec.md\n+++ b/docs/spec.md\n@@ -1,4 +1,4 @@\n # Spec\n \n ## Clause\n-Old clause.\n+New clause.\n"
	res, err := orch.ReplyRound(t.Context(), protocol.ReplyRoundRequest{
		RepoRoot:          f.RepoDir,
		SessionID:         "sess_spec_rerun_snapshot_fail",
		Round:             2,
		BaseRef:           "HEAD",
		TreeSHA:           badTreeSHA,
		NetDiff:           delta,
		DeltaDiff:         delta,
		ResolvedSpecPath:  "docs/spec.md",
		ResolvedSpecPaths: []string{"docs/spec.md"},
		SpecRerunPaths:    []string{"docs/spec.md"},
		SpecDeltaDiff:     delta,
		NoExecVerify:      true,
	})
	if err != nil {
		t.Fatalf("ReplyRound error: %v", err)
	}
	if got := sr.CallCount(lensIDSpec); got != 0 {
		t.Fatalf("spec runner calls = %d, want 0 after snapshot open failure", got)
	}
	if len(res.LensRuns) != 1 || res.LensRuns[0].Lens != lensIDSpec || res.LensRuns[0].Status != "failed" {
		t.Fatalf("spec lens_runs = %+v, want one failed spec run", res.LensRuns)
	}
	if res.SpecRerunReport != "" {
		t.Fatalf("SpecRerunReport = %q, want empty on snapshot open failure", res.SpecRerunReport)
	}
	found := false
	for _, w := range res.Warnings {
		if w.Lens == lensIDSpec && w.Code == protocol.WarningLensFailed && strings.Contains(w.Message, "open snapshot TreeFS") && strings.Contains(w.Message, badTreeSHA) {
			found = true
		}
	}
	if !found {
		t.Fatalf("warnings missing wrapped snapshot open failure: %+v", res.Warnings)
	}
}

func TestReplyRoundSpecRerunTimeoutUsesUnifiedZeroToolRetry(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("docs/spec.md", []byte("# Spec\n\n## Clause\nOld clause.\n"))
	f.WriteFile("foo.go", []byte("package foo\n\nfunc Answer() int {\n\treturn 1\n}\n"))
	f.CommitAll("add spec and foo")
	treeSHA := strings.TrimSpace(f.RunGit("rev-parse", "HEAD^{tree}"))

	cfg := config.Default()
	sr := testutil.NewScriptedRunner()
	specCalls := 0
	sr.OnRoleFunc(lensIDSpec, func(_ context.Context, req protocol.RunRequest, _ int) (protocol.RunResult, error) {
		specCalls++
		if specCalls == 1 {
			return protocol.RunResult{Tokens: protocol.TokenUsage{InputTokens: 60, OutputTokens: 5}}, runner.ErrTimeout
		}
		if req.DisableTools != true || req.Effort != protocol.ReasoningEffortMedium || req.MaxTurns != 1 {
			t.Errorf("spec rerun timeout retry DisableTools=%t Effort=%q MaxTurns=%d, want true/medium/1", req.DisableTools, req.Effort, req.MaxTurns)
		}
		if !strings.Contains(req.Prompt, "<cr_zero_tool_retry_override>") {
			t.Errorf("spec rerun timeout retry missing zero-tool override")
		}
		return protocol.RunResult{Output: "## spec\nRecovered report.\n", Tokens: protocol.TokenUsage{InputTokens: 30, OutputTokens: 4}}, nil
	})
	sr.OnRole(leadRoleName, testutil.ScriptedResponse{Result: protocol.RunResult{
		JSON: []byte(`{"finding_updates":[],"delta_new_findings":[],"suppressed_by_precedent":[]}`),
	}})
	orch := NewOrchestrator(&OrchestratorOptions{
		HomeDir:       f.HomeDir,
		CRHome:        f.CRHome,
		Config:        &cfg,
		RunnerFactory: func(string) (protocol.Runner, error) { return sr, nil },
		CacheRoot:     filepath.Join(t.TempDir(), "cache"),
	})
	delta := "diff --git a/docs/spec.md b/docs/spec.md\n--- a/docs/spec.md\n+++ b/docs/spec.md\n@@ -1,4 +1,4 @@\n # Spec\n \n ## Clause\n-Old clause.\n+New clause.\n"
	res, err := orch.ReplyRound(t.Context(), protocol.ReplyRoundRequest{
		RepoRoot:          f.RepoDir,
		SessionID:         "sess_spec_rerun_timeout_retry",
		Round:             2,
		BaseRef:           "HEAD",
		TreeSHA:           treeSHA,
		NetDiff:           delta,
		DeltaDiff:         delta,
		ResolvedSpecPath:  "docs/spec.md",
		ResolvedSpecPaths: []string{"docs/spec.md"},
		SpecRerunPaths:    []string{"docs/spec.md"},
		SpecDeltaDiff:     delta,
		NoExecVerify:      true,
	})
	if err != nil {
		t.Fatalf("ReplyRound error: %v", err)
	}
	if specCalls != 2 {
		t.Fatalf("spec rerun calls=%d, want 2 (one unified timeout retry)", specCalls)
	}
	if !strings.Contains(res.SpecRerunReport, "Recovered report.") {
		t.Fatalf("SpecRerunReport = %q, want recovered retry report", res.SpecRerunReport)
	}
	foundTimeout := false
	for _, w := range res.Warnings {
		if w.Lens == lensIDSpec && w.Code == protocol.WarningLensTimeout {
			foundTimeout = true
		}
	}
	if !foundTimeout {
		t.Fatalf("warnings missing lens_timeout after timeout retry: %+v", res.Warnings)
	}
	if res.TotalInputTokens != 90 || res.TotalOutputTokens != 9 {
		t.Fatalf("tokens = (%d,%d), want first attempt + retry + lead totals (90,9)", res.TotalInputTokens, res.TotalOutputTokens)
	}
}
