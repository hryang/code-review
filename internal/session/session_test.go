package session

import (
	"errors"
	"os"
	"path/filepath"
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
