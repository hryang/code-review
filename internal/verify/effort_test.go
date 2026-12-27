package verify

import (
	"context"
	"testing"

	"github.com/hryang/code-review/internal/lens"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/reviewer"
	"github.com/hryang/code-review/internal/snapshot"
	"github.com/hryang/code-review/internal/testutil"
)

func TestExecutorForwardsReasoningEffort(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("internal/foo/calc.go", []byte("package foo\nfunc Add(a, b int) int { return a + b }\n"))
	f.CommitAll("add calc")
	snap, err := snapshot.Capture(t.Context(), snapshot.CaptureOptions{RepoRoot: f.RepoDir})
	if err != nil {
		t.Fatalf("snapshot.Capture: %v", err)
	}

	var captured protocol.ReasoningEffort
	sr := testutil.NewScriptedRunner()
	sr.OnRoleFunc("verification", func(_ context.Context, req protocol.RunRequest, _ int) (protocol.RunResult, error) {
		captured = req.Effort
		return protocol.RunResult{Output: "## Verified\nok\n"}, nil
	})

	exec := NewExecutor()
	if _, err := exec.RunVerification(t.Context(), &reviewer.VerificationRequest{
		RepoRoot:     f.RepoDir,
		SessionID:    "sess_effort_probe",
		BaseRef:      "HEAD~1",
		TreeSHA:      snap.TreeSHA,
		ChangedFiles: []string{"internal/foo/calc.go"},
		Lens:         lens.ResolvedLens{ID: "verification", Runner: "claude", Model: "deepseek-chat"},
		Runner:       sr,
		Effort:       protocol.ReasoningEffortMedium,
	}); err != nil {
		t.Fatalf("RunVerification failed: %v", err)
	}
	if captured != protocol.ReasoningEffortMedium {
		t.Fatalf("verification runner Effort = %q, want %q", captured, protocol.ReasoningEffortMedium)
	}
}
