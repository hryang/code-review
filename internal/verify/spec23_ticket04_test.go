package verify

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hryang/code-review/internal/lens"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/reviewer"
	"github.com/hryang/code-review/internal/snapshot"
	"github.com/hryang/code-review/internal/testutil"
)

type staticFallbackRunner struct {
	requests []protocol.RunRequest
}

func (r *staticFallbackRunner) Run(_ context.Context, req protocol.RunRequest) (protocol.RunResult, error) { //nolint:gocritic // satisfies protocol.Runner
	r.requests = append(r.requests, req)
	return protocol.RunResult{Output: "## verification\nVERIFICATION_STATUS: pass\n- [blocking] pkg/a.go:2 nil deref\n"}, nil
}

func (*staticFallbackRunner) SupportsEphemeralWorktreeExec() bool { return false }

func TestRunVerificationStaticReadOnlyFallbackModeAndFraming(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("go.mod", []byte("module example.com/staticfallback\n\ngo 1.24\n"))
	f.WriteFile("pkg/a.go", []byte("package pkg\nfunc A() int { return 1 }\n"))
	f.WriteFile("pkg/a_test.go", []byte("package pkg\n"))
	f.CommitAll("seed static fallback")
	snap, err := snapshot.Capture(t.Context(), snapshot.CaptureOptions{RepoRoot: f.RepoDir})
	if err != nil {
		t.Fatalf("Capture: %v", err)
	}

	runner := &staticFallbackRunner{}
	out, err := NewExecutor().RunVerification(t.Context(), &reviewer.VerificationRequest{
		RepoRoot:     f.RepoDir,
		SessionID:    "sess_static_fallback",
		TreeSHA:      snap.TreeSHA,
		ChangedFiles: []string{"pkg/a.go"},
		Lens:         lens.ResolvedLens{ID: "verification", Runner: "qoder", SandboxMode: protocol.SandboxRepoReadOnly},
		Runner:       runner,
	})
	if err != nil {
		t.Fatalf("RunVerification: %v", err)
	}
	if out.Mode != protocol.VerificationModeStaticReadOnlyFallback {
		t.Fatalf("Mode = %q, want static_readonly_fallback", out.Mode)
	}
	if out.EnvUnavailable {
		t.Fatalf("static fallback must not be env_unavailable: %+v", out)
	}
	if len(runner.requests) != 1 {
		t.Fatalf("runner calls = %d, want 1", len(runner.requests))
	}
	req := runner.requests[0]
	if req.SandboxMode != protocol.SandboxRepoReadOnly {
		t.Fatalf("SandboxMode = %q, want repo-read-only", req.SandboxMode)
	}
	if !strings.Contains(req.Prompt, "STATIC READ-ONLY FALSIFICATION") || !strings.Contains(req.Prompt, "<cr_test_topology>") {
		t.Fatalf("static fallback prompt missing static fallback/topology instructions:\n%s", req.Prompt)
	}
	if !strings.HasPrefix(out.Report, reviewer.StaticReadOnlyFallbackPrefix) {
		t.Fatalf("report missing non-empirical prefix:\n%s", out.Report)
	}
	if strings.Contains(strings.ToLower(out.Report), "verification_status: pass") {
		t.Fatalf("static report retained runtime pass authority:\n%s", out.Report)
	}
	if _, err := os.Stat(req.WorkDir); err != nil {
		t.Fatalf("read-only fallback should read the real repo root: %v", err)
	}
}

func TestRunReplyVerificationKernelUnavailableNeverFillsPassedScopes(t *testing.T) {
	orig := canApplySeatbelt
	canApplySeatbelt = func() bool { return false }
	t.Cleanup(func() { canApplySeatbelt = orig })

	f := testutil.NewRepoFixture(t)
	f.WriteFile("go.mod", []byte("module example.com/replyunavail\n\ngo 1.24\n"))
	f.WriteFile("pkg/a.go", []byte("package pkg\nfunc A() int { return 1 }\n"))
	f.WriteFile("pkg/a_test.go", []byte("package pkg\n"))
	f.CommitAll("seed reply unavailable")
	snap, err := snapshot.Capture(t.Context(), snapshot.CaptureOptions{RepoRoot: f.RepoDir})
	if err != nil {
		t.Fatalf("Capture: %v", err)
	}
	out := NewExecutor().RunReplyVerification(t.Context(), &reviewer.ReplyVerificationRequest{
		RepoRoot:     f.RepoDir,
		SessionID:    "sess_reply_unavail",
		Round:        2,
		TreeSHA:      snap.TreeSHA,
		ChangedFiles: []string{"pkg/a_test.go"},
	})
	if out.Status != reviewer.ReplyVerifyEnvUnavailable {
		t.Fatalf("Status = %q, want env_unavailable", out.Status)
	}
	if len(out.PassedScopes) != 0 {
		t.Fatalf("PassedScopes = %v, want nil/empty fail-closed", out.PassedScopes)
	}
}

func TestStaticFallbackTempDirCleanup(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("go.mod", []byte("module example.com/cleanup\n\ngo 1.24\n"))
	f.WriteFile("pkg/a.go", []byte("package pkg\nfunc A() int { return 1 }\n"))
	f.WriteFile("pkg/a_test.go", []byte("package pkg\n"))
	f.CommitAll("seed cleanup")
	snap, err := snapshot.Capture(t.Context(), snapshot.CaptureOptions{RepoRoot: f.RepoDir})
	if err != nil {
		t.Fatalf("Capture: %v", err)
	}
	runner := &staticFallbackRunner{}
	if _, err := NewExecutor().RunVerification(t.Context(), &reviewer.VerificationRequest{
		RepoRoot:     f.RepoDir,
		SessionID:    "sess_cleanup_23",
		TreeSHA:      snap.TreeSHA,
		ChangedFiles: []string{"pkg/a.go"},
		Lens:         lens.ResolvedLens{ID: "verification", Runner: "qoder"},
		Runner:       runner,
	}); err != nil {
		t.Fatalf("RunVerification: %v", err)
	}
	matches, globErr := filepath.Glob(filepath.Join(os.TempDir(), "cr-verify-sess_cleanup_23-*")) //nolint:usetesting // asserts real OS temp dir cleanup
	if globErr != nil {
		t.Fatal(globErr)
	}
	if len(matches) != 0 {
		t.Fatalf("verification temp dirs leaked: %v", matches)
	}
}
