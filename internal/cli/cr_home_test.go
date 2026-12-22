package cli

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/hryang/code-review/internal/memory"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/testutil"
)

func TestGlobalConfigFlagPrecedenceAndMissingError(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteConfig("session:\n  max_rounds: 15\nlenses:\n  correctness:\n    source: vendored\n")
	explicitPath := filepath.Join(t.TempDir(), "custom-cr.yaml")
	f.WriteFile("docs/cr.yaml", []byte("lenses:\n  correctness:\n    source: external\n"))
	repoConfigPath := filepath.Join(f.RepoDir, "docs", "cr.yaml")
	t.Setenv("CR_CONFIG", explicitPath)

	// Missing explicit --config returns exit 1.
	var stdout, stderr bytes.Buffer
	code := Execute(t.Context(), []string{"--config", filepath.Join(t.TempDir(), "nope.yaml"), "lens", "list", "--json"}, nil, &stdout, &stderr, Dependencies{
		WorkDir: f.RepoDir,
		HomeDir: f.HomeDir,
		CRHome:  f.CRHome,
	})
	if code != protocol.ExitRuntimeError {
		t.Fatalf("missing --config exit = %d, want %d (stderr=%s)", code, protocol.ExitRuntimeError, stderr.String())
	}

	// Missing --config=<empty> or dangling --config returns exit 1.
	for _, args := range [][]string{{"--config"}, {"--config="}} {
		stdout.Reset()
		stderr.Reset()
		if got := Execute(t.Context(), args, nil, &stdout, &stderr, Dependencies{
			WorkDir: f.RepoDir, HomeDir: f.HomeDir, CRHome: f.CRHome,
		}); got != protocol.ExitRuntimeError {
			t.Errorf("%v exit = %d, want %d", args, got, protocol.ExitRuntimeError)
		}
	}

	// Valid --config=<path> overrides missing CR_CONFIG and CR_HOME config.yaml.
	// Here repoConfigPath forces correctness source: external which is missing -> proves it loaded!
	stdout.Reset()
	stderr.Reset()
	code = Execute(t.Context(), []string{"--config=" + repoConfigPath, "lens", "list", "--json"}, nil, &stdout, &stderr, Dependencies{
		WorkDir: f.RepoDir,
		HomeDir: f.HomeDir,
		CRHome:  f.CRHome,
	})
	if code != protocol.ExitRuntimeError || !bytes.Contains(stderr.Bytes(), []byte("external")) {
		t.Fatalf("--config=%s did not take precedence: exit=%d stderr=%s", repoConfigPath, code, stderr.String())
	}
}

func TestMultiWorktreeSharedPrecedentsIsolatedSessions(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	wtDir := filepath.Join(t.TempDir(), "wt-two")
	f.RunGit("worktree", "add", "-b", "feat/wt-two", wtDir)

	// Write a shared precedent from main repo fixture.
	f.WritePrecedent(memory.Precedent{
		ID:        "shared-rule",
		Kind:      protocol.PrecedentKindRule,
		Scope:     []string{"**"},
		Source:    "manual",
		CreatedAt: "2026-12-22",
		Body:      "Shared across worktrees.",
	})

	f.WriteFile("main.go", []byte("package main\nfunc a() {}\n"))
	snapMain := f.SnapshotRealGitState()

	orch := &scriptedReplyOrchestrator{
		round1Res: protocol.Round1Result{
			Output: protocol.LeadRound1Output{
				NewFindings: []protocol.LeadNewFinding{
					{Severity: protocol.SeverityBlocking, File: "main.go", StartLine: 1, EndLine: 1, Title: "B1"},
				},
			},
		},
	}

	// Start session on main repo.
	var stdout, stderr bytes.Buffer
	code := Execute(t.Context(), []string{"start", "--json"}, nil, &stdout, &stderr, Dependencies{
		WorkDir:      f.RepoDir,
		HomeDir:      f.HomeDir,
		CRHome:       f.CRHome,
		Orchestrator: orch,
		Now:          time.Now,
	})
	if code != protocol.ExitChangesRequested {
		t.Fatalf("main start exit=%d stderr=%s", code, stderr.String())
	}
	var mainEnv protocol.SessionEnvelope
	if err := json.Unmarshal(stdout.Bytes(), &mainEnv); err != nil {
		t.Fatalf("decode main env: %v", err)
	}
	if !hasWarningCode(mainEnv.Warnings, protocol.WarningUnpromotedPrecedents) {
		t.Fatalf("expected unpromoted_precedents warning on main start, got %+v", mainEnv.Warnings)
	}

	// Worktree 2 sees the shared precedent via `precedent list --active --json`,
	// but has NO active session of its own (`status` returns exit 1).
	stdout.Reset()
	stderr.Reset()
	if code := Execute(t.Context(), []string{"precedent", "list", "--active", "--json"}, nil, &stdout, &stderr, Dependencies{
		WorkDir: wtDir,
		HomeDir: f.HomeDir,
		CRHome:  f.CRHome,
	}); code != protocol.ExitApproved {
		t.Fatalf("wt precedent list exit=%d stderr=%s", code, stderr.String())
	}
	var listEnv precedentListEnvelope
	if err := json.Unmarshal(stdout.Bytes(), &listEnv); err != nil {
		t.Fatalf("decode wt listEnv: %v", err)
	}
	if len(listEnv.Precedents) != 1 || listEnv.Precedents[0].ID != "shared-rule" {
		t.Fatalf("expected shared-rule visible from wt2, got %+v", listEnv.Precedents)
	}

	stdout.Reset()
	stderr.Reset()
	if code := Execute(t.Context(), []string{"status", "--json"}, nil, &stdout, &stderr, Dependencies{
		WorkDir: wtDir,
		HomeDir: f.HomeDir,
		CRHome:  f.CRHome,
	}); code != protocol.ExitRuntimeError {
		t.Fatalf("expected wt2 isolated session status exit=1, got %d stdout=%s", code, stdout.String())
	}

	f.AssertWorkspaceUntouched(snapMain)
}

func TestUnpromotedPrecedentsWarningLifecycle(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("app.go", []byte("package app\nfunc f() {}\n"))
	f.WritePrecedent(memory.Precedent{
		ID:        "temp-rule",
		Kind:      protocol.PrecedentKindRule,
		Scope:     []string{"app.go"},
		Source:    "manual",
		CreatedAt: "2026-12-22",
		Body:      "Temporary local rule pending promotion.",
	})
	snap := f.SnapshotRealGitState()

	orch := &scriptedReplyOrchestrator{
		round1Res: protocol.Round1Result{
			Output: protocol.LeadRound1Output{
				NewFindings: []protocol.LeadNewFinding{
					{Severity: protocol.SeverityBlocking, File: "app.go", StartLine: 1, EndLine: 1, Title: "Issue"},
				},
			},
		},
		replyFn: func(_ protocol.ReplyRoundRequest) (protocol.ReplyRoundResult, error) {
			return protocol.ReplyRoundResult{
				Output: protocol.LeadRound2Output{
					FindingUpdates: []protocol.LeadFindingUpdate{
						{FindingID: "F-001", NextStatus: protocol.FindingStatusFixed},
					},
				},
			}, nil
		},
	}

	// start emits unpromoted_precedents warning (non-blocking).
	code, startEnv := mustStartJSON(t, f, orch, time.Now)
	if code != protocol.ExitChangesRequested {
		t.Fatalf("start exit = %d, want 10", code)
	}
	if !hasWarningCode(startEnv.Warnings, protocol.WarningUnpromotedPrecedents) {
		t.Fatalf("start missing unpromoted_precedents warning: %+v", startEnv.Warnings)
	}

	// status emits unpromoted_precedents warning while precedent exists.
	var stdout, stderr bytes.Buffer
	if statusCode := Execute(t.Context(), []string{"status", startEnv.SessionID, "--json"}, nil, &stdout, &stderr, Dependencies{
		WorkDir: f.RepoDir,
		HomeDir: f.HomeDir,
		CRHome:  f.CRHome,
	}); statusCode != protocol.ExitApproved {
		t.Fatalf("status exit=%d stderr=%s", statusCode, stderr.String())
	}
	var statusEnv protocol.SessionEnvelope
	if err := json.Unmarshal(stdout.Bytes(), &statusEnv); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if !hasWarningCode(statusEnv.Warnings, protocol.WarningUnpromotedPrecedents) {
		t.Fatalf("status missing unpromoted_precedents warning: %+v", statusEnv.Warnings)
	}

	// reply emits unpromoted_precedents warning while precedent exists.
	replyCode, replyEnv, stderrText := mustReplyJSON(t, f, orch, time.Now, []string{startEnv.SessionID}, &protocol.ReplyPayload{
		Responses: []protocol.FindingResponse{fixedFix("F-001")},
	}, true)
	if replyCode != protocol.ExitApproved {
		t.Fatalf("reply exit=%d stderr=%s", replyCode, stderrText)
	}
	if !hasWarningCode(replyEnv.Warnings, protocol.WarningUnpromotedPrecedents) {
		t.Fatalf("reply missing unpromoted_precedents warning: %+v", replyEnv.Warnings)
	}

	// Remove the local precedent -> status warning disappears immediately!
	rr := f.OpenRepoRoot()
	if _, err := memory.RemovePrecedents(rr, f.RepoDir, memory.RemoveOptions{ID: "temp-rule"}); err != nil {
		t.Fatalf("RemovePrecedents: %v", err)
	}
	stdout.Reset()
	stderr.Reset()
	if statusCode := Execute(t.Context(), []string{"status", startEnv.SessionID, "--json"}, nil, &stdout, &stderr, Dependencies{
		WorkDir: f.RepoDir,
		HomeDir: f.HomeDir,
		CRHome:  f.CRHome,
	}); statusCode != protocol.ExitApproved {
		t.Fatalf("status after rm exit=%d stderr=%s", statusCode, stderr.String())
	}
	var afterEnv protocol.SessionEnvelope
	if err := json.Unmarshal(stdout.Bytes(), &afterEnv); err != nil {
		t.Fatalf("decode afterEnv: %v", err)
	}
	if hasWarningCode(afterEnv.Warnings, protocol.WarningUnpromotedPrecedents) {
		t.Fatalf("unpromoted_precedents warning persisted after removal: %+v", afterEnv.Warnings)
	}

	f.AssertWorkspaceUntouched(snap)
}
