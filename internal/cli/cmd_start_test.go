package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/session"
	"github.com/hryang/code-review/internal/snapshot"
	"github.com/hryang/code-review/internal/testutil"
)

type fakeOrchestrator struct {
	round1Calls int
	lastReq     protocol.Round1Request
	result      protocol.Round1Result
	err         error
}

func (f *fakeOrchestrator) StartRound1(_ context.Context, req protocol.Round1Request) (protocol.Round1Result, error) { //nolint:gocritic // matches protocol.ReviewOrchestrator interface signature
	f.round1Calls++
	f.lastReq = req
	return f.result, f.err
}

func (*fakeOrchestrator) ReplyRound(_ context.Context, _ protocol.ReplyRoundRequest) (protocol.ReplyRoundResult, error) { //nolint:gocritic // matches protocol.ReviewOrchestrator interface signature
	return protocol.ReplyRoundResult{}, nil
}

func TestStartEmptyDiffShortcut(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	realState := f.SnapshotRealGitState()
	orch := &fakeOrchestrator{}

	var stdout, stderr bytes.Buffer
	code := Execute(t.Context(), []string{"start", "--json"}, nil, &stdout, &stderr, Dependencies{
		WorkDir:      f.RepoDir,
		HomeDir:      f.HomeDir,
		CRHome:       f.CRHome,
		Orchestrator: orch,
	})
	if code != protocol.ExitApproved {
		t.Fatalf("expected exit 0, got %d (stderr=%s)", code, stderr.String())
	}
	if orch.round1Calls != 0 {
		t.Fatalf("expected 0 orchestrator calls on empty diff, got %d", orch.round1Calls)
	}

	var env protocol.SessionEnvelope
	if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
		t.Fatalf("invalid JSON: %v\nraw=%s", err, stdout.String())
	}
	if !env.EmptyDiff || env.SessionStatus != protocol.SessionStatusApproved || env.ExitCode != protocol.ExitApproved {
		t.Fatalf("unexpected empty diff envelope: %+v", env)
	}
	f.AssertWorkspaceUntouched(realState)
}

func TestStartZeroBlockingWithAdvisoriesApproves(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("helper.go", []byte("package helper\n"))
	realState := f.SnapshotRealGitState()

	orch := &fakeOrchestrator{
		result: protocol.Round1Result{
			Output: protocol.LeadRound1Output{
				NewFindings: []protocol.LeadNewFinding{
					{
						Lenses:    []string{"simplification"},
						Severity:  protocol.SeverityAdvisory,
						File:      "helper.go",
						StartLine: 1,
						EndLine:   1,
						Title:     "Consider doc comment",
					},
				},
			},
		},
	}

	var stdout, stderr bytes.Buffer
	code := Execute(t.Context(), []string{"start", "--json"}, nil, &stdout, &stderr, Dependencies{
		WorkDir:      f.RepoDir,
		HomeDir:      f.HomeDir,
		CRHome:       f.CRHome,
		Orchestrator: orch,
	})
	if code != protocol.ExitApproved {
		t.Fatalf("expected exit 0, got %d (stderr=%s)", code, stderr.String())
	}
	if orch.round1Calls != 1 {
		t.Fatalf("expected 1 orchestrator call, got %d", orch.round1Calls)
	}

	var env protocol.SessionEnvelope
	if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if env.SessionStatus != protocol.SessionStatusApproved || env.Counts.BlockingOpen != 0 || env.Counts.AdvisoryTotal != 1 {
		t.Fatalf("unexpected envelope: %+v", env)
	}
	if len(env.Findings) != 1 || env.Findings[0].ID != "F-001" {
		t.Fatalf("expected stable F-001 ID, got %+v", env.Findings)
	}
	f.AssertWorkspaceUntouched(realState)
}

func TestStartBlockingFindingsAndStatus(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("cache.go", []byte("package cache\nvar m = map[string]int{}\n"))
	// Also add oversized and binary untracked files to verify warnings and exclusion.
	f.WriteFile("big.bin", bytes.Repeat([]byte("x"), int(snapshot.DefaultMaxUntrackedFileBytes)+10))
	f.WriteFile("img.dat", []byte{0x89, 0x50, 0x00, 0x47})
	realState := f.SnapshotRealGitState()

	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	orch := &fakeOrchestrator{
		result: protocol.Round1Result{
			ResolvedSpecPath: "docs/spec.md",
			Output: protocol.LeadRound1Output{
				NewFindings: []protocol.LeadNewFinding{
					{
						Lenses:               []string{"correctness"},
						Severity:             protocol.SeverityBlocking,
						File:                 "cache.go",
						StartLine:            2,
						EndLine:              2,
						Title:                "Unsynchronized map write",
						RequiresVerification: true,
					},
					{
						Lenses:    []string{"standards"},
						Severity:  protocol.SeverityAdvisory,
						File:      "cache.go",
						StartLine: 1,
						EndLine:   1,
						Title:     "Add package comment",
					},
				},
			},
		},
	}

	var stdout, stderr bytes.Buffer
	code := Execute(t.Context(), []string{"start", "--spec", "docs/spec.md", "--no-exec-verify", "--json"}, nil, &stdout, &stderr, Dependencies{
		WorkDir:      f.RepoDir,
		HomeDir:      f.HomeDir,
		CRHome:       f.CRHome,
		Orchestrator: orch,
		Now:          func() time.Time { return now },
	})
	if code != protocol.ExitChangesRequested {
		t.Fatalf("expected exit 10, got %d (stderr=%s)", code, stderr.String())
	}
	if !orch.lastReq.NoExecVerify || orch.lastReq.SpecPath != "docs/spec.md" {
		t.Fatalf("expected flags forwarded, got %+v", orch.lastReq)
	}
	if strings.Contains(orch.lastReq.NetDiff, "big.bin") || strings.Contains(orch.lastReq.NetDiff, "img.dat") {
		t.Fatalf("skipped untracked files leaked into NetDiff:\n%s", orch.lastReq.NetDiff)
	}

	var startEnv protocol.SessionEnvelope
	if err := json.Unmarshal(stdout.Bytes(), &startEnv); err != nil {
		t.Fatalf("invalid start JSON: %v", err)
	}
	if startEnv.SessionStatus != protocol.SessionStatusActive || startEnv.Counts.BlockingOpen != 1 || startEnv.Counts.AdvisoryTotal != 1 {
		t.Fatalf("unexpected start envelope: %+v", startEnv)
	}
	if len(startEnv.Warnings) != 1 || startEnv.Warnings[0].Code != protocol.WarningSkippedUntrackedFiles {
		t.Fatalf("expected skipped_untracked_files warning, got %+v", startEnv.Warnings)
	}

	patchPath := filepath.Join(session.Dir(f.OpenRepoRoot(), startEnv.SessionID), "round-1.patch")
	if _, err := os.Stat(patchPath); err != nil {
		t.Fatalf("expected round-1.patch: %v", err)
	}

	// cr status latest (--json)
	stdout.Reset()
	stderr.Reset()
	if code := Execute(t.Context(), []string{"status", "--json"}, nil, &stdout, &stderr, Dependencies{
		WorkDir: f.RepoDir,
		HomeDir: f.HomeDir,
		CRHome:  f.CRHome,
	}); code != protocol.ExitApproved {
		t.Fatalf("status latest exit code = %d, stderr=%s", code, stderr.String())
	}
	var statusEnv protocol.SessionEnvelope
	if err := json.Unmarshal(stdout.Bytes(), &statusEnv); err != nil {
		t.Fatalf("invalid status JSON: %v", err)
	}
	if statusEnv.SessionID != startEnv.SessionID || statusEnv.ExitCode != protocol.ExitChangesRequested {
		t.Fatalf("unexpected status envelope: %+v", statusEnv)
	}

	// cr status <explicit-id> --json (flag after positional arg)
	stdout.Reset()
	stderr.Reset()
	if code := Execute(t.Context(), []string{"status", startEnv.SessionID, "--json"}, nil, &stdout, &stderr, Dependencies{
		WorkDir: f.RepoDir,
		HomeDir: f.HomeDir,
		CRHome:  f.CRHome,
	}); code != protocol.ExitApproved {
		t.Fatalf("status explicit --json exit code = %d, stderr=%s", code, stderr.String())
	}

	// cr status <explicit-id> (readable text output)
	stdout.Reset()
	stderr.Reset()
	if code := Execute(t.Context(), []string{"status", startEnv.SessionID}, nil, &stdout, &stderr, Dependencies{
		WorkDir: f.RepoDir,
		HomeDir: f.HomeDir,
		CRHome:  f.CRHome,
	}); code != protocol.ExitApproved {
		t.Fatalf("status text exit code = %d, stderr=%s", code, stderr.String())
	}
	text := stdout.String()
	for _, want := range []string{startEnv.SessionID, "ACTIVE", "F-001", "Unsynchronized map write", "stalled=0", "rebut_rej=0", "skipped_untracked_files"} {
		if !strings.Contains(text, want) {
			t.Fatalf("status text missing %q:\n%s", want, text)
		}
	}

	// cr status missing session -> exit 1
	stdout.Reset()
	stderr.Reset()
	if code := Execute(t.Context(), []string{"status", "sess_missing"}, nil, &stdout, &stderr, Dependencies{
		WorkDir: f.RepoDir,
		HomeDir: f.HomeDir,
		CRHome:  f.CRHome,
	}); code != protocol.ExitRuntimeError {
		t.Fatalf("expected exit 1 for missing session, got %d", code)
	}

	f.AssertWorkspaceUntouched(realState)
}

func TestStartLockConflictReturnsExit1(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("a.go", []byte("package main\n"))

	lock, err := session.AcquireLock(f.OpenRepoRoot())
	if err != nil {
		t.Fatalf("AcquireLock: %v", err)
	}
	defer func() {
		_ = lock.Release()
	}()

	var stdout, stderr bytes.Buffer
	code := Execute(t.Context(), []string{"start", "--json"}, nil, &stdout, &stderr, Dependencies{
		WorkDir:      f.RepoDir,
		HomeDir:      f.HomeDir,
		CRHome:       f.CRHome,
		Orchestrator: &fakeOrchestrator{},
	})
	if code != protocol.ExitRuntimeError {
		t.Fatalf("expected exit 1 on lock conflict, got %d", code)
	}
	if !strings.Contains(stderr.String(), "already running") {
		t.Fatalf("expected lock conflict message on stderr, got %q", stderr.String())
	}
}
