package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/testutil"
)

func TestStartCLIVerificationSandboxProbeAndEnvUnavailable(t *testing.T) {
	t.Run("sandbox probe destroyed and real repo untouched", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		f.WriteFile("internal/foo/service.go", []byte("package foo\nfunc Run() int { return 1 }\n"))
		realState := f.SnapshotRealGitState()

		var verifyWorkDir string
		sr := testutil.NewScriptedRunner()
		for _, role := range []string{"spec", "standards", "architecture", "correctness", "simplification", "security"} {
			sr.OnRole(role, testutil.ScriptedResponse{
				Result: protocol.RunResult{Output: "OK\n"},
			})
		}
		sr.OnRoleFunc("verification", func(_ context.Context, req protocol.RunRequest, _ int) (protocol.RunResult, error) {
			verifyWorkDir = req.WorkDir
			if req.SandboxMode != protocol.SandboxEphemeralWorktreeExec {
				t.Errorf("expected SandboxEphemeralWorktreeExec, got %q", req.SandboxMode)
			}
			if !strings.HasPrefix(filepath.Base(req.WorkDir), "cr-verify-") {
				t.Errorf("expected cr-verify-* temp workdir, got %q", req.WorkDir)
			}
			if !strings.Contains(req.Prompt, "go test ./internal/foo") {
				t.Errorf("expected narrow Go target in prompt:\n%s", req.Prompt)
			}
			if strings.Contains(req.Prompt, "impacted_targets:\n  - go test ./...") {
				t.Errorf("unexpected repo-wide target in prompt:\n%s", req.Prompt)
			}
			if wErr := os.WriteFile(filepath.Join(req.WorkDir, "probe_tmp.txt"), []byte("probe"), 0o600); wErr != nil {
				return protocol.RunResult{}, wErr
			}
			return protocol.RunResult{Output: "## Verification\nPassed.\n"}, nil
		})
		sr.OnRole("lead_reviewer", testutil.ScriptedResponse{
			Result: protocol.RunResult{JSON: []byte(`{"new_findings":[],"suppressed_by_precedent":[]}`)},
		})

		var stdout, stderr bytes.Buffer
		code := Execute(t.Context(), []string{"start", "--json"}, nil, &stdout, &stderr, Dependencies{
			WorkDir: f.RepoDir,
			HomeDir: f.HomeDir,
			CRHome:  f.CRHome,
			Runner:  sr,
		})
		if code != protocol.ExitApproved {
			t.Fatalf("expected exit 0, got %d (stderr=%s)", code, stderr.String())
		}
		if verifyWorkDir == "" {
			t.Fatal("verification lens was not invoked")
		}
		if _, err := os.Stat(verifyWorkDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected ephemeral workdir destroyed, stat err=%v", err)
		}
		if _, err := os.Stat(filepath.Join(f.RepoDir, "probe_tmp.txt")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("probe file leaked into real repo: %v", err)
		}
		f.AssertWorkspaceUntouched(realState)
	})

	t.Run("env_unavailable emits warning with zero bogus blocking findings", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		f.WriteFile("internal/foo/service.go", []byte("package foo\nfunc Run() int { return 1 }\n"))

		sr := testutil.NewScriptedRunner()
		for _, role := range []string{"spec", "standards", "architecture", "correctness", "simplification", "security"} {
			sr.OnRole(role, testutil.ScriptedResponse{
				Result: protocol.RunResult{Output: "OK\n"},
			})
		}
		sr.OnRole("verification", testutil.ScriptedResponse{
			Result: protocol.RunResult{
				Output: "VERIFICATION_STATUS: env_unavailable (no docker daemon)\n",
			},
		})
		sr.OnRole("lead_reviewer", testutil.ScriptedResponse{
			Result: protocol.RunResult{JSON: []byte(`{"new_findings":[],"suppressed_by_precedent":[]}`)},
		})

		var stdout, stderr bytes.Buffer
		code := Execute(t.Context(), []string{"start", "--json"}, nil, &stdout, &stderr, Dependencies{
			WorkDir: f.RepoDir,
			HomeDir: f.HomeDir,
			CRHome:  f.CRHome,
			Runner:  sr,
		})
		if code != protocol.ExitApproved {
			t.Fatalf("expected exit 0, got %d (stderr=%s)", code, stderr.String())
		}

		var env protocol.SessionEnvelope
		if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
			t.Fatalf("invalid JSON: %v\nraw=%s", err, stdout.String())
		}
		if env.Counts.BlockingOpen != 0 {
			t.Fatalf("expected 0 blocking findings, got %+v", env.Findings)
		}
		foundWarn := false
		for _, w := range env.Warnings {
			if w.Code == protocol.WarningVerificationEnvUnavailable && strings.Contains(w.Message, "no docker daemon") {
				foundWarn = true
			}
		}
		if !foundWarn {
			t.Fatalf("expected verification_env_unavailable warning, got %+v", env.Warnings)
		}
	})

	t.Run("no-exec-verify skips verification cleanly", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		f.WriteFile("internal/foo/service.go", []byte("package foo\nfunc Run() int { return 1 }\n"))

		sr := testutil.NewScriptedRunner()
		for _, role := range []string{"spec", "standards", "architecture", "correctness", "simplification", "security"} {
			sr.OnRole(role, testutil.ScriptedResponse{
				Result: protocol.RunResult{Output: "OK\n"},
			})
		}
		sr.OnRole("lead_reviewer", testutil.ScriptedResponse{
			Result: protocol.RunResult{JSON: []byte(`{"new_findings":[],"suppressed_by_precedent":[]}`)},
		})

		var stdout, stderr bytes.Buffer
		code := Execute(t.Context(), []string{"start", "--no-exec-verify", "--json"}, nil, &stdout, &stderr, Dependencies{
			WorkDir: f.RepoDir,
			HomeDir: f.HomeDir,
			CRHome:  f.CRHome,
			Runner:  sr,
		})
		if code != protocol.ExitApproved {
			t.Fatalf("expected exit 0, got %d (stderr=%s)", code, stderr.String())
		}
		if sr.CallCount("verification") != 0 {
			t.Fatalf("expected verification skipped, got %d calls", sr.CallCount("verification"))
		}

		var env protocol.SessionEnvelope
		if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
			t.Fatalf("invalid JSON: %v", err)
		}
		if env.Counts.BlockingOpen != 0 {
			t.Fatalf("expected 0 blocking findings, got %+v", env.Findings)
		}
	})
}
