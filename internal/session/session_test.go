package session

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/statefs"
	"github.com/hryang/code-review/internal/testutil"
)

func openTestStateRoot(t *testing.T, f *testutil.RepoFixture) *statefs.RepoRoot {
	t.Helper()
	layout, err := statefs.ResolveLayout(t.Context(), f.CRHome, f.RepoDir)
	if err != nil {
		t.Fatalf("ResolveLayout: %v", err)
	}
	rr, err := statefs.OpenRepoRoot(layout)
	if err != nil {
		t.Fatalf("OpenRepoRoot: %v", err)
	}
	t.Cleanup(func() { _ = rr.Close() })
	return rr
}

func TestAcquireLockExclusionAndRelease(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	rr := openTestStateRoot(t, f)

	lock1, err := AcquireLock(rr)
	if err != nil {
		t.Fatalf("first AcquireLock failed: %v", err)
	}

	if _, lockErr := AcquireLock(rr); !errors.Is(lockErr, ErrLocked) {
		t.Fatalf("expected ErrLocked on second acquire, got %v", lockErr)
	}

	if err = lock1.Release(); err != nil {
		t.Fatalf("Release failed: %v", err)
	}
	if err = lock1.Release(); err != nil {
		t.Fatalf("second Release should be idempotent, got %v", err)
	}

	lock2, err := AcquireLock(rr)
	if err != nil {
		t.Fatalf("re-acquire after Release failed: %v", err)
	}
	if err := lock2.Release(); err != nil {
		t.Fatalf("final Release failed: %v", err)
	}
}

func TestStoreSaveLoadLatestAndPatches(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	rr := openTestStateRoot(t, f)
	t0 := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)

	id1, err := NewSessionID(rr, t0)
	if err != nil {
		t.Fatalf("NewSessionID 1: %v", err)
	}
	if id1 != "sess_20261222_01" {
		t.Fatalf("expected sess_20261222_01, got %s", id1)
	}

	s1 := &State{
		SchemaVersion: protocol.SchemaVersion,
		SessionID:     id1,
		SessionStatus: protocol.SessionStatusActive,
		ExitCode:      protocol.ExitChangesRequested,
		Round:         1,
		CreatedAt:     t0,
		UpdatedAt:     t0,
	}
	if err = Save(rr, s1); err != nil {
		t.Fatalf("Save s1: %v", err)
	}

	id2, err := NewSessionID(rr, t0)
	if err != nil {
		t.Fatalf("NewSessionID 2: %v", err)
	}
	if id2 != "sess_20261222_02" {
		t.Fatalf("expected sess_20261222_02, got %s", id2)
	}

	s2 := &State{
		SchemaVersion: protocol.SchemaVersion,
		SessionID:     id2,
		SessionStatus: protocol.SessionStatusApproved,
		ExitCode:      protocol.ExitApproved,
		Round:         2,
		CreatedAt:     t0.Add(time.Minute),
		UpdatedAt:     t0.Add(time.Minute),
	}
	if err = Save(rr, s2); err != nil {
		t.Fatalf("Save s2: %v", err)
	}

	latest, err := LoadLatest(rr)
	if err != nil {
		t.Fatalf("LoadLatest: %v", err)
	}
	if latest.SessionID != id2 {
		t.Fatalf("expected latest %s, got %s", id2, latest.SessionID)
	}

	net1, delta1, err := WritePatch(rr, id1, 1, "net round 1", "")
	if err != nil {
		t.Fatalf("WritePatch round 1: %v", err)
	}
	if delta1 != "" {
		t.Fatalf("expected no delta patch on round 1, got %s", delta1)
	}
	if filepath.Base(net1) != "round-1.patch" {
		t.Fatalf("unexpected net patch path: %s", net1)
	}

	net2, delta2, err := WritePatch(rr, id1, 2, "net round 2", "delta round 2")
	if err != nil {
		t.Fatalf("WritePatch round 2: %v", err)
	}
	if filepath.Base(net2) != "round-2.patch" || filepath.Base(delta2) != "round-2.delta.patch" {
		t.Fatalf("unexpected round 2 paths: %s, %s", net2, delta2)
	}
	gotDelta, err := os.ReadFile(delta2)
	if err != nil || string(gotDelta) != "delta round 2" {
		t.Fatalf("unexpected delta content: %q err=%v", string(gotDelta), err)
	}
}

func TestComputeCountsAndFormatFindingID(t *testing.T) {
	if got := FormatFindingID(7); got != "F-007" {
		t.Fatalf("expected F-007, got %s", got)
	}

	counts := ComputeCounts([]protocol.Finding{
		{ID: "F-001", Severity: protocol.SeverityBlocking, Status: protocol.FindingStatusOpen},
		{ID: "F-002", Severity: protocol.SeverityBlocking, Status: protocol.FindingStatusPartial},
		{ID: "F-003", Severity: protocol.SeverityBlocking, Status: protocol.FindingStatusFixed},
		{ID: "F-004", Severity: protocol.SeverityBlocking, Status: protocol.FindingStatusRebuttalAccepted},
		{ID: "F-005", Severity: protocol.SeverityBlocking, Status: protocol.FindingStatusEscalated},
		{ID: "F-006", Severity: protocol.SeverityAdvisory, Status: protocol.FindingStatusOpen},
	})
	if counts.BlockingOpen != 2 || counts.BlockingFixed != 2 || counts.BlockingEscalated != 1 || counts.AdvisoryTotal != 1 {
		t.Fatalf("unexpected counts: %+v", counts)
	}
}

func TestStartWithoutOrchestratorReturnsErrorAndCleansDir(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("change.go", []byte("package main\n"))

	_, err := Start(t.Context(), &StartOptions{
		RepoRoot: f.RepoDir,
		HomeDir:  f.HomeDir,
		CRHome:   f.CRHome,
	})
	if err == nil {
		t.Fatalf("expected error when orchestrator is nil")
	}

	rr := openTestStateRoot(t, f)
	entries, readErr := rr.ReadDir(rr.WorktreeRel(sessionsDirName))
	if readErr != nil {
		if errors.Is(readErr, os.ErrNotExist) {
			return
		}
		t.Fatalf("read sessions dir: %v", readErr)
	}
	for _, e := range entries {
		if e.IsDir() {
			t.Fatalf("expected no leftover session dir on failure, found %s", e.Name())
		}
	}
}

type fakeLifecycleOrch struct {
	startFn func(protocol.Round1Request) (protocol.Round1Result, error)
	replyFn func(protocol.ReplyRoundRequest) (protocol.ReplyRoundResult, error)
	cleaned [][]string
}

func (f *fakeLifecycleOrch) StartRound1(_ context.Context, req protocol.Round1Request) (protocol.Round1Result, error) { //nolint:gocritic // satisfies protocol.ReviewOrchestrator interface signature
	return f.startFn(req)
}

func (f *fakeLifecycleOrch) ReplyRound(_ context.Context, req protocol.ReplyRoundRequest) (protocol.ReplyRoundResult, error) { //nolint:gocritic // satisfies protocol.ReviewOrchestrator interface signature
	return f.replyFn(req)
}

func (f *fakeLifecycleOrch) CleanSessionConversations(_ context.Context, ids []string) {
	f.cleaned = append(f.cleaned, slices.Clone(ids))
}

func TestSessionRunnerConversationLifecycle(t *testing.T) {
	t.Run("immediate approve drains and cleans token", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		f.WriteFile("a.go", []byte("package main\nfunc A() {}\n"))
		orch := &fakeLifecycleOrch{
			startFn: func(protocol.Round1Request) (protocol.Round1Result, error) {
				return protocol.Round1Result{ResumeToken: "tok-imm"}, nil
			},
		}
		env, err := Start(t.Context(), &StartOptions{
			RepoRoot:     f.RepoDir,
			HomeDir:      f.HomeDir,
			CRHome:       f.CRHome,
			Orchestrator: orch,
		})
		if err != nil || env.SessionStatus != protocol.SessionStatusApproved {
			t.Fatalf("Start: err=%v status=%v", err, env.SessionStatus)
		}
		if len(orch.cleaned) != 0 {
			t.Fatalf("stateless Lead Reviewer must not store or clean resume tokens, got %v", orch.cleaned)
		}
		st, err := Load(openTestStateRoot(t, f), env.SessionID)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if st.ResumeToken != "" || len(st.RunnerConversations) != 0 {
			t.Fatalf("expected drained state tokens, got token=%q convs=%v", st.ResumeToken, st.RunnerConversations)
		}
	})

	t.Run("escalated keeps token across uphold and cleans on overrule approve", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		f.WriteFile("a.go", []byte("package main\nfunc A() {}\n"))
		orch := &fakeLifecycleOrch{
			startFn: func(protocol.Round1Request) (protocol.Round1Result, error) {
				return protocol.Round1Result{
					ResumeToken: "tok-esc",
					Output: protocol.LeadRound1Output{
						NewFindings: []protocol.LeadNewFinding{{
							Severity: protocol.SeverityBlocking,
							File:     "a.go",
							Title:    "bug",
						}},
					},
				}, nil
			},
			replyFn: func(protocol.ReplyRoundRequest) (protocol.ReplyRoundResult, error) {
				return protocol.ReplyRoundResult{ResumeToken: "tok-esc"}, nil
			},
		}
		env, err := Start(t.Context(), &StartOptions{
			RepoRoot:     f.RepoDir,
			HomeDir:      f.HomeDir,
			CRHome:       f.CRHome,
			Orchestrator: orch,
		})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		repEnv, err := Reply(t.Context(), &ReplyOptions{
			RepoRoot:     f.RepoDir,
			HomeDir:      f.HomeDir,
			CRHome:       f.CRHome,
			SessionID:    env.SessionID,
			Orchestrator: orch,
			Payload: protocol.ReplyPayload{
				Responses: []protocol.FindingResponse{{
					FindingID: "F-001",
					Action:    protocol.ReplyActionEscalate,
					Summary:   "need human",
				}},
			},
		})
		if err != nil || repEnv.SessionStatus != protocol.SessionStatusEscalated {
			t.Fatalf("Reply escalate: err=%v status=%v", err, repEnv.SessionStatus)
		}
		if len(orch.cleaned) != 0 {
			t.Fatalf("ESCALATED must not clean token, got %v", orch.cleaned)
		}

		// Uphold returns to ACTIVE and keeps tok-esc alive.
		var resolveCleaned [][]string
		upholdRes, err := Resolve(t.Context(), &ResolveOptions{
			RepoRoot:  f.RepoDir,
			HomeDir:   f.HomeDir,
			CRHome:    f.CRHome,
			SessionID: env.SessionID,
			FindingID: "F-001",
			Action:    protocol.ResolveActionUphold,
			CleanConversationsFn: func(_ context.Context, ids []string) {
				resolveCleaned = append(resolveCleaned, slices.Clone(ids))
			},
		})
		if err != nil || upholdRes.Envelope.SessionStatus != protocol.SessionStatusActive || len(resolveCleaned) != 0 {
			t.Fatalf("Resolve uphold: err=%v status=%v cleaned=%v", err, upholdRes.Envelope.SessionStatus, resolveCleaned)
		}

		// Re-escalate then overrule to APPROVED -> cleans tok-esc.
		if _, reEscErr := Reply(t.Context(), &ReplyOptions{
			RepoRoot:     f.RepoDir,
			HomeDir:      f.HomeDir,
			CRHome:       f.CRHome,
			SessionID:    env.SessionID,
			Orchestrator: orch,
			Payload: protocol.ReplyPayload{
				Responses: []protocol.FindingResponse{{
					FindingID: "F-001",
					Action:    protocol.ReplyActionEscalate,
					Summary:   "need ruling",
				}},
			},
		}); reEscErr != nil {
			t.Fatalf("Reply re-escalate: %v", reEscErr)
		}
		overruleRes, err := Resolve(t.Context(), &ResolveOptions{
			RepoRoot:  f.RepoDir,
			HomeDir:   f.HomeDir,
			CRHome:    f.CRHome,
			SessionID: env.SessionID,
			FindingID: "F-001",
			Action:    protocol.ResolveActionOverrule,
			CleanConversationsFn: func(_ context.Context, ids []string) {
				resolveCleaned = append(resolveCleaned, slices.Clone(ids))
			},
		})
		if err != nil || overruleRes.Envelope.SessionStatus != protocol.SessionStatusApproved {
			t.Fatalf("Resolve overrule: err=%v status=%v", err, overruleRes.Envelope.SessionStatus)
		}
		if len(resolveCleaned) != 0 {
			t.Fatalf("stateless Lead Reviewer must not retain or clean tok-esc on overrule APPROVED, got %v", resolveCleaned)
		}
	})

	t.Run("keep_runner_sessions retains token and emits zero clean calls", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		f.WriteFile("a.go", []byte("package main\nfunc A() {}\n"))
		if err := os.MkdirAll(f.CRHome, 0o750); err != nil {
			t.Fatalf("mkdir CRHome: %v", err)
		}
		if err := os.WriteFile(filepath.Join(f.CRHome, "config.yaml"), []byte("session:\n  keep_runner_sessions: true\n"), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}
		orch := &fakeLifecycleOrch{
			startFn: func(protocol.Round1Request) (protocol.Round1Result, error) {
				return protocol.Round1Result{ResumeToken: "tok-keep"}, nil
			},
		}
		env, err := Start(t.Context(), &StartOptions{
			RepoRoot:     f.RepoDir,
			HomeDir:      f.HomeDir,
			CRHome:       f.CRHome,
			Orchestrator: orch,
		})
		if err != nil || env.SessionStatus != protocol.SessionStatusApproved {
			t.Fatalf("Start: err=%v status=%v", err, env.SessionStatus)
		}
		if len(orch.cleaned) != 0 {
			t.Fatalf("expected zero clean calls, got %v", orch.cleaned)
		}
		st, err := Load(openTestStateRoot(t, f), env.SessionID)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if st.ResumeToken != "" || len(st.RunnerConversations) != 0 {
			t.Fatalf("stateless Lead Reviewer must not persist tok-keep, got token=%q convs=%v", st.ResumeToken, st.RunnerConversations)
		}
	})

	t.Run("batch token rotation helpers", func(t *testing.T) {
		var st State
		st.RecordResumeToken("batch-1")
		st.RecordResumeToken("batch-1")
		if !slices.Equal(st.RunnerConversations, []string{"batch-1"}) {
			t.Fatalf("unexpected dedupe: %v", st.RunnerConversations)
		}
		retired := st.RetireResumeToken(false)
		if !slices.Equal(retired, []string{"batch-1"}) || st.ResumeToken != "" || len(st.RunnerConversations) != 0 {
			t.Fatalf("unexpected retire: retired=%v token=%q convs=%v", retired, st.ResumeToken, st.RunnerConversations)
		}
		st.RecordResumeToken("batch-2")
		st.RecordResumeToken("batch-3")
		if kept := st.RetireResumeToken(true); len(kept) != 0 || !slices.Equal(st.RunnerConversations, []string{"batch-2", "batch-3"}) {
			t.Fatalf("unexpected keep retire: kept=%v convs=%v", kept, st.RunnerConversations)
		}
		drained := st.DrainRunnerConversations(false)
		if !slices.Equal(drained, []string{"batch-2", "batch-3"}) || len(st.RunnerConversations) != 0 {
			t.Fatalf("unexpected drain: drained=%v convs=%v", drained, st.RunnerConversations)
		}
	})
}

func TestResolvedSpecAndCumulativeTokensPersistence(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	rr := openTestStateRoot(t, f)
	defer func() { _ = rr.Close() }()

	now := time.Now().UTC()
	st := &State{
		SchemaVersion:         protocol.SchemaVersion,
		SessionID:             "sess_20261225_01",
		SessionStatus:         protocol.SessionStatusActive,
		ExitCode:              protocol.ExitChangesRequested,
		Round:                 1,
		ResolvedSpecPath:      "docs/specs/main.md",
		CumulativeInputTokens: 4321,
		CreatedAt:             now,
		UpdatedAt:             now,
	}
	if err := Save(rr, st); err != nil {
		t.Fatalf("Save: %v", err)
	}
	raw, err := rr.ReadFile(Rel(rr, st.SessionID) + "/" + stateFileName)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if strings.Contains(string(raw), "spec_pinned") {
		t.Fatalf("dead spec_pinned must not be serialized: %s", string(raw))
	}
	if !strings.Contains(string(raw), `"cumulative_input_tokens": 4321`) {
		t.Fatalf("expected cumulative_input_tokens in JSON, got %s", string(raw))
	}
	loaded, err := Load(rr, st.SessionID)
	if err != nil || loaded.ResolvedSpecPath != "docs/specs/main.md" || loaded.CumulativeInputTokens != 4321 {
		t.Fatalf("Load mismatch: err=%v state=%+v", err, loaded)
	}
}

func TestRemoveLockedOrphanWorktreeFallbackAndTombstone(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	rr := openTestStateRoot(t, f)

	// Path 1: Tombstone rename removes entire directory cleanly.
	wtTomb := "deadbeef"
	wtTombRel := "worktrees/" + wtTomb
	if err := rr.WriteFileAtomic(wtTombRel+"/sessions/sess_20261201_01/session.json", []byte("{}\n"), 0o600); err != nil {
		t.Fatalf("seed tombstone wt: %v", err)
	}
	lockTomb, err := rr.OpenExistingLockFile(wtTombRel, lockFileName, 0o600)
	if err != nil {
		t.Fatalf("open tomb lock: %v", err)
	}
	if err = lockExclusiveNB(lockTomb); err != nil {
		t.Fatalf("lock tomb: %v", err)
	}
	if err = removeLockedOrphanWorktree(rr, wtTomb, lockTomb, false); err != nil {
		t.Fatalf("removeLockedOrphanWorktree(tombstone): %v", err)
	}
	if _, statErr := rr.Stat(wtTombRel); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected tombstone wt removed, stat err=%v", statErr)
	}
	entries, err := rr.ReadDir("worktrees")
	if err != nil {
		t.Fatalf("ReadDir worktrees: %v", err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), trashDirPrefix) {
			t.Fatalf("unexpected leftover trash dir %s", entry.Name())
		}
	}

	// Path 2: Forced fallback wipes non-lock children under lock, unlocks, then removes empty shell non-recursively.
	wtFallback := "cafebabe"
	wtFallbackRel := "worktrees/" + wtFallback
	if err = rr.WriteFileAtomic(wtFallbackRel+"/sessions/sess_20261201_01/session.json", []byte("{}\n"), 0o600); err != nil {
		t.Fatalf("seed fallback wt: %v", err)
	}
	if err = rr.WriteFileAtomic(wtFallbackRel+"/wave_checkpoint/manifest.json", []byte("{}\n"), 0o600); err != nil {
		t.Fatalf("seed fallback checkpoint: %v", err)
	}
	lockFallback, err := rr.OpenExistingLockFile(wtFallbackRel, lockFileName, 0o600)
	if err != nil {
		t.Fatalf("open fallback lock: %v", err)
	}
	if err = lockExclusiveNB(lockFallback); err != nil {
		t.Fatalf("lock fallback: %v", err)
	}
	if err = removeLockedOrphanWorktree(rr, wtFallback, lockFallback, true); err != nil {
		t.Fatalf("removeLockedOrphanWorktree(fallback): %v", err)
	}
	if _, statErr := rr.Stat(wtFallbackRel); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected fallback wt removed, stat err=%v", statErr)
	}

	// Path 3: Forced fallback refuses to wipe when a child cannot be removed (non-empty shell preserved).
	if os.Geteuid() == 0 {
		t.Skip("chmod read-only test requires non-root user")
	}
	wtProtected := "feedface"
	wtProtectedRel := "worktrees/" + wtProtected
	subRel := wtProtectedRel + "/sessions/locked_sub"
	if err = rr.WriteFileAtomic(subRel+"/session.json", []byte("{}\n"), 0o600); err != nil {
		t.Fatalf("seed protected wt: %v", err)
	}
	subAbs := filepath.Join(rr.Layout().RepoStateDir, filepath.FromSlash(subRel))
	if err = os.Chmod(subAbs, 0o500); err != nil { //nolint:gosec // test chmod injects delete failure on temp dir
		t.Fatalf("chmod subAbs: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(subAbs, 0o700) }) //nolint:gosec // restore temp dir permissions in cleanup

	lockProtected, err := rr.OpenExistingLockFile(wtProtectedRel, lockFileName, 0o600)
	if err != nil {
		t.Fatalf("open protected lock: %v", err)
	}
	if err = lockExclusiveNB(lockProtected); err != nil {
		t.Fatalf("lock protected: %v", err)
	}
	if rmErr := removeLockedOrphanWorktree(rr, wtProtected, lockProtected, true); rmErr == nil {
		t.Fatal("expected error when non-lock child cannot be removed in fallback path")
	}
	// Directory and its unremovable child must still exist.
	if _, statErr := rr.Stat(subRel + "/session.json"); statErr != nil {
		t.Fatalf("expected protected child intact after failed fallback, got %v", statErr)
	}
	// Lock must have been released cleanly.
	reLock, err := rr.OpenExistingLockFile(wtProtectedRel, lockFileName, 0o600)
	if err != nil {
		t.Fatalf("reopen protected lock: %v", err)
	}
	defer func() { _ = reLock.Close() }()
	if err := lockExclusiveNB(reLock); err != nil {
		t.Fatalf("expected lock released after failed fallback, got %v", err)
	}
	_ = unlockFile(reLock)
}

func TestLoadLatestWithDiagSkipsCorruptAndExplicitLoadFailFast(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	rr := openTestStateRoot(t, f)
	base := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)

	valid := &State{
		SchemaVersion: protocol.SchemaVersion,
		SessionID:     "sess_20261220_01",
		SessionStatus: protocol.SessionStatusApproved,
		ExitCode:      protocol.ExitApproved,
		Round:         1,
		CreatedAt:     base,
		UpdatedAt:     base,
	}
	if err := Save(rr, valid); err != nil {
		t.Fatalf("Save valid: %v", err)
	}
	// Newer corrupt session dir.
	if err := rr.WriteFileAtomic(Rel(rr, "sess_20261221_01")+"/"+stateFileName, []byte("{broken json"), 0o600); err != nil {
		t.Fatalf("write corrupt session: %v", err)
	}
	// Newer empty stateless dir (no session.json).
	if err := rr.MkdirAll(Rel(rr, "sess_20261222_01"), 0o700); err != nil {
		t.Fatalf("mkdir empty session: %v", err)
	}

	var stderr strings.Builder
	got, err := LoadLatestWithDiag(rr, &stderr)
	if err != nil {
		t.Fatalf("LoadLatestWithDiag: %v", err)
	}
	if got.SessionID != valid.SessionID {
		t.Fatalf("LoadLatestWithDiag returned %s, want %s", got.SessionID, valid.SessionID)
	}
	diagText := stderr.String()
	if strings.Count(diagText, "\n") != 1 || !strings.Contains(diagText, "corrupt") {
		t.Fatalf("expected exactly 1 single-line corrupt diag, got %q", diagText)
	}

	// Explicit Load on corrupt session ID must remain Fail-Fast.
	if _, err := Load(rr, "sess_20261221_01"); err == nil {
		t.Fatal("expected explicit Load on corrupt session ID to fail")
	}

	// Remove valid session -> LoadLatestWithDiag returns ErrSessionNotFound with 1 diag line.
	if err := rr.RemoveAll(Rel(rr, valid.SessionID)); err != nil {
		t.Fatalf("remove valid session: %v", err)
	}
	stderr.Reset()
	if _, err := LoadLatestWithDiag(rr, &stderr); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("expected ErrSessionNotFound when only corrupt exists, got %v", err)
	}
	if strings.Count(stderr.String(), "\n") != 1 {
		t.Fatalf("expected 1 diag line when returning ErrSessionNotFound, got %q", stderr.String())
	}
}

func TestInspectOrphanWorktreeCountsFreshWaveCheckpointAsActive(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	rr := openTestStateRoot(t, f)
	defer func() { _ = rr.Close() }()
	old := time.Now().UTC().Add(-8 * 24 * time.Hour)
	st := &State{
		SchemaVersion: protocol.SchemaVersion,
		SessionID:     "sess_old",
		SessionStatus: protocol.SessionStatusActive,
		Round:         1,
		CreatedAt:     old,
		UpdatedAt:     old,
	}
	data, err := json.Marshal(st)
	if err != nil {
		t.Fatalf("marshal state: %v", err)
	}
	wtRel := "worktrees/wavefresh"
	if err = rr.WriteFileAtomic(wtRel+"/sessions/sess_old/session.json", data, 0o600); err != nil {
		t.Fatalf("write old session: %v", err)
	}
	if err = rr.WriteFileAtomic(wtRel+"/wave_checkpoint/manifest.json", []byte("{}\n"), 0o600); err != nil {
		t.Fatalf("write fresh wave checkpoint: %v", err)
	}
	insp := inspectOrphanWorktree(rr, "wavefresh")
	lastActive := resolveOrphanLastActive(rr, "wavefresh", &insp)
	if time.Since(lastActive) > time.Minute {
		t.Fatalf("lastActive = %s, want fresh wave_checkpoint activity", lastActive)
	}
	if isPastGrace(lastActive, time.Now().UTC(), 168*time.Hour) {
		t.Fatalf("fresh wave_checkpoint must protect orphan worktree from 7d GC")
	}
}

func TestNewSessionIDSharedSequenceAcrossWorktrees(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	rr := openTestStateRoot(t, f)
	t0 := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)

	siblingDir := "worktrees/otherwt/sessions/sess_20261222_07"
	if err := rr.MkdirAll(siblingDir, 0o700); err != nil {
		t.Fatalf("mkdir sibling session dir: %v", err)
	}
	if err := rr.WriteFileAtomic(siblingDir+"/session.json", []byte("{}\n"), 0o600); err != nil {
		t.Fatalf("write sibling session: %v", err)
	}
	id, err := NewSessionID(rr, t0)
	if err != nil {
		t.Fatalf("NewSessionID across worktrees: %v", err)
	}
	if id != "sess_20261222_08" {
		t.Fatalf("NewSessionID across worktrees = %q, want sess_20261222_08", id)
	}
}
