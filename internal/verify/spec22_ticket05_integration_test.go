package verify

import (
	"os"
	"slices"
	"testing"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/reviewer"
	"github.com/hryang/code-review/internal/snapshot"
	"github.com/hryang/code-review/internal/testutil"
)

func TestSpec22Ticket05ReplyVerificationStructuredScopesIntegration(t *testing.T) {
	if os.Getenv("CR_VERIFY_SANDBOX") == "1" {
		t.Skip("requires real OS sandbox execution; cannot run nested inside cr verification sandbox")
	}
	f := testutil.NewRepoFixture(t)
	f.WriteFile("go.mod", []byte("module example.com/t05verify\n\ngo 1.24\n"))
	f.WriteFile("pkg/a/a.go", []byte("package a\n\nfunc A() int { return 1 }\n"))
	f.WriteFile("pkg/a/a_test.go", []byte("package a\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) {\n\tif A() <= 0 {\n\t\tt.Fatal(\"bad\")\n\t}\n}\n"))
	f.WriteFile("pkg/b/b.go", []byte("package b\n\nfunc B() int { return 1 }\n"))
	f.WriteFile("pkg/b/b_test.go", []byte("package b\n\nimport \"testing\"\n\nfunc TestB(t *testing.T) { t.Fatal(\"boom\") }\n"))
	f.CommitAll("seed")
	f.WriteFile("pkg/a/a.go", []byte("package a\n\nfunc A() int { return 2 }\n"))
	f.WriteFile("pkg/b/b.go", []byte("package b\n\nfunc B() int { return 2 }\n"))

	snap, err := snapshot.Capture(t.Context(), snapshot.CaptureOptions{RepoRoot: f.RepoDir})
	if err != nil {
		t.Fatalf("capture snapshot: %v", err)
	}
	exec := NewExecutor()
	out := exec.RunReplyVerification(t.Context(), &reviewer.ReplyVerificationRequest{
		RepoRoot:     f.RepoDir,
		SessionID:    "sess_t05_verify",
		Round:        2,
		TreeSHA:      snap.TreeSHA,
		ChangedFiles: []string{"pkg/a/a.go", "pkg/b/b.go"},
	})
	if out.Status != reviewer.ReplyVerifyFailed || !out.HardFailure {
		t.Fatalf("expected failed hard outcome, got %+v", out)
	}
	if !slices.Contains(out.PassedScopes, "pkg/a") {
		t.Fatalf("PassedScopes = %v, want pkg/a", out.PassedScopes)
	}
	if !slices.Contains(out.FailedScopes, "pkg/b") {
		t.Fatalf("FailedScopes = %v, want pkg/b", out.FailedScopes)
	}
	if out.UnattributedFailure {
		t.Fatal("attributed package failure must not set UnattributedFailure")
	}

	f.WriteFile("pkg/b/b.go", []byte("package b\n\nfunc B() int { return missingSymbol }\n"))
	compileSnap, err := snapshot.Capture(t.Context(), snapshot.CaptureOptions{RepoRoot: f.RepoDir})
	if err != nil {
		t.Fatalf("capture compile snapshot: %v", err)
	}
	compileOut := exec.RunReplyVerification(t.Context(), &reviewer.ReplyVerificationRequest{
		RepoRoot:     f.RepoDir,
		SessionID:    "sess_t05_verify_compile",
		Round:        2,
		TreeSHA:      compileSnap.TreeSHA,
		ChangedFiles: []string{"pkg/b/b.go"},
	})
	if !compileOut.HardFailure || !compileOut.UnattributedFailure {
		t.Fatalf("compile/build failure must fail closed with UnattributedFailure, got %+v", compileOut)
	}

	explicitOut := exec.RunReplyVerification(t.Context(), &reviewer.ReplyVerificationRequest{
		RepoRoot:     f.RepoDir,
		SessionID:    "sess_t05_verify_explicit",
		Round:        2,
		TreeSHA:      compileSnap.TreeSHA,
		ChangedFiles: []string{"pkg/a/a.go"},
		Config:       config.VerificationConfig{TestCmd: "echo explicit failure; exit 1"},
	})
	if !explicitOut.HardFailure || !explicitOut.UnattributedFailure {
		t.Fatalf("explicit_test_cmd failure must fail closed with UnattributedFailure, got %+v", explicitOut)
	}
}
