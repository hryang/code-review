package verify

import (
	"strings"
	"testing"
	"time"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/lens"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/reviewer"
	"github.com/hryang/code-review/internal/testutil"
)

func TestRunVerificationReadOnlySkipsMaterializeFallbackModelTimeoutAndTurnCap(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("go.mod", []byte("module example.com/verifyro\n\ngo 1.24\n"))
	f.WriteFile("pkg/a.go", []byte("package pkg\nfunc A() int { return 1 }\n"))
	f.CommitAll("seed read-only verification")

	runner := &staticFallbackRunner{}
	out, err := NewExecutor().RunVerification(t.Context(), &reviewer.VerificationRequest{
		RepoRoot:     f.RepoDir,
		SessionID:    "sess_ro_skip_materialize",
		TreeSHA:      "invalid-tree-must-not-materialize",
		ChangedFiles: []string{"pkg/a.go"},
		Lens: lens.ResolvedLens{
			ID:          "verification",
			Runner:      "qoder",
			SandboxMode: protocol.SandboxRepoReadOnly,
			Timeout:     7 * time.Second,
		},
		Runner:    runner,
		LeadModel: "lead-fallback-model",
		Config:    config.VerificationConfig{Timeout: config.Duration(300 * time.Second)},
	})
	if err != nil {
		t.Fatalf("RunVerification read-only fallback: %v", err)
	}
	if out.Mode != protocol.VerificationModeStaticReadOnlyFallback || out.EnvUnavailable {
		t.Fatalf("unexpected outcome mode/availability: %+v", out)
	}
	if out.Model != "lead-fallback-model" || out.RunnerName != "qoder" || out.SandboxMode != protocol.SandboxRepoReadOnly {
		t.Fatalf("outcome model/runner/sandbox wrong: %+v", out)
	}
	if out.PromptBytes == 0 || out.OutputBytes == 0 {
		t.Fatalf("outcome prompt/output bytes must be populated: %+v", out)
	}
	if len(runner.requests) != 1 {
		t.Fatalf("runner requests=%d want 1", len(runner.requests))
	}
	got := runner.requests[0]
	if got.Model != "lead-fallback-model" {
		t.Fatalf("verification request Model=%q want LeadModel fallback", got.Model)
	}
	if got.SandboxMode != protocol.SandboxRepoReadOnly || got.WorkDir != f.RepoDir {
		t.Fatalf("verification request sandbox/workdir wrong: %+v", got)
	}
	if got.Timeout != 7*time.Second {
		t.Fatalf("verification request Timeout=%v want lens timeout 7s", got.Timeout)
	}
	if got.MaxTurns != protocol.VerificationMaxTurns || got.MaxTurns <= 0 {
		t.Fatalf("verification request MaxTurns=%d want %d", got.MaxTurns, protocol.VerificationMaxTurns)
	}
	if !strings.Contains(got.Prompt, "HARD TURN BUDGET") || !strings.Contains(got.Prompt, "MaxTurns=6") {
		t.Fatalf("static fallback prompt missing hard turn budget:\n%s", got.Prompt)
	}
	if strings.Contains(got.Prompt, "</cr_baseline_test_run>") {
		t.Fatalf("static fallback must skip baseline test block:\n%s", got.Prompt)
	}
	if !strings.HasPrefix(out.Report, reviewer.StaticReadOnlyFallbackPrefix) {
		t.Fatalf("static fallback report missing non-empirical framing: %s", out.Report)
	}
}

func TestRunVerificationExplicitLensModelWinsOverLeadFallback(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("pkg/a.go", []byte("package pkg\nfunc A() int { return 1 }\n"))
	f.CommitAll("seed explicit verification model")
	runner := &staticFallbackRunner{}
	out, err := NewExecutor().RunVerification(t.Context(), &reviewer.VerificationRequest{
		RepoRoot:     f.RepoDir,
		SessionID:    "sess_explicit_model",
		TreeSHA:      "invalid-tree-must-not-materialize",
		ChangedFiles: []string{"pkg/a.go"},
		Lens: lens.ResolvedLens{
			ID:          "verification",
			Runner:      "qoder",
			Model:       "explicit-verification-model",
			SandboxMode: protocol.SandboxRepoReadOnly,
		},
		Runner:    runner,
		LeadModel: "lead-fallback-model",
	})
	if err != nil {
		t.Fatalf("RunVerification: %v", err)
	}
	if len(runner.requests) != 1 || runner.requests[0].Model != "explicit-verification-model" || out.Model != "explicit-verification-model" {
		t.Fatalf("explicit lens model not preserved: request=%+v outcome=%+v", runner.requests, out)
	}
}
