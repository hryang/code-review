package session

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/snapshot"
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
			NoBatch:      true,
		})
		if err != nil || env.SessionStatus != protocol.SessionStatusApproved {
			t.Fatalf("Start: err=%v status=%v", err, env.SessionStatus)
		}
		if len(orch.cleaned) != 1 || !slices.Equal(orch.cleaned[0], []string{"tok-imm"}) {
			t.Fatalf("expected [tok-imm] cleaned, got %v", orch.cleaned)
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
			NoBatch:      true,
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
		if len(resolveCleaned) != 1 || !slices.Equal(resolveCleaned[0], []string{"tok-esc"}) {
			t.Fatalf("expected [tok-esc] cleaned on overrule APPROVED, got %v", resolveCleaned)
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
			NoBatch:      true,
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
		if !slices.Equal(st.RunnerConversations, []string{"tok-keep"}) || st.ResumeToken != "tok-keep" {
			t.Fatalf("expected retained tok-keep, got token=%q convs=%v", st.ResumeToken, st.RunnerConversations)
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

	t.Run("runBatchRound1 preserves previous token on StartRound1 error", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		f.WriteFile("a.go", []byte("package main\nfunc A() {}\n"))
		f.CommitAll("seed")
		rr := openTestStateRoot(t, f)
		const batch1ConvID = "conv-batch-1"
		st := &State{
			SessionID:           "sess_b1_err",
			BaseRef:             "HEAD~1",
			ResumeToken:         batch1ConvID,
			RunnerConversations: []string{batch1ConvID},
			NextFindingSeq:      1,
		}
		if err := Save(rr, st); err != nil {
			t.Fatalf("Save: %v", err)
		}
		orch := &fakeLifecycleOrch{
			startFn: func(protocol.Round1Request) (protocol.Round1Result, error) {
				return protocol.Round1Result{}, errors.New("runner boom")
			},
		}
		cov := EmptyBatchCoverage(time.Now())
		cleared, retired, err := runBatchRound1(t.Context(), &batchLoopParams{
			stateRoot: rr,
			repoRoot:  f.RepoDir,
			state:     st,
			cov:       &cov,
			cfg:       &config.SessionConfig{},
			orch:      orch,
			nowFn:     time.Now,
		}, &snapshot.Snapshot{TreeSHA: "deadbeef"}, nil, nil, &batchRound1Spec{
			phase: protocol.BatchPhasePackageBatch,
			label: "Batch 2/2",
		})
		_ = cleared
		if err == nil || len(retired) != 0 || len(orch.cleaned) != 0 || st.ResumeToken != "conv-batch-1" {
			t.Fatalf("expected error with preserved token and zero clean calls, got err=%v retired=%v cleaned=%v token=%q",
				err, retired, orch.cleaned, st.ResumeToken)
		}
		loaded, loadErr := Load(rr, st.SessionID)
		if loadErr != nil || loaded.ResumeToken != "conv-batch-1" {
			t.Fatalf("expected on-disk ResumeToken preserved, got loaded=%+v err=%v", loaded, loadErr)
		}
	})

	t.Run("finishPendingEmpty cleans retired and final tokens and emits completion heartbeat", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		f.WriteFile("a.go", []byte("package main\nfunc A() {}\n"))
		f.CommitAll("seed")
		baseSnap, err := snapshot.Capture(t.Context(), snapshot.CaptureOptions{RepoRoot: f.RepoDir})
		if err != nil {
			t.Fatalf("Capture: %v", err)
		}
		rr := openTestStateRoot(t, f)
		const oldTok, finalTok = "conv-old-batch", "conv-holistic-final"
		st := &State{
			SessionID:           "sess_hf_clean",
			BaseRef:             "HEAD~1",
			BaseTreeSHA:         baseSnap.TreeSHA,
			ResumeToken:         oldTok,
			RunnerConversations: []string{oldTok},
			NextFindingSeq:      1,
		}
		orch := &fakeLifecycleOrch{
			startFn: func(protocol.Round1Request) (protocol.Round1Result, error) {
				return protocol.Round1Result{ResumeToken: finalTok}, nil
			},
		}
		cov := EmptyBatchCoverage(time.Now())
		var stderr strings.Builder
		if fErr := finishPendingEmpty(t.Context(), &batchLoopParams{
			stateRoot: rr,
			repoRoot:  f.RepoDir,
			state:     st,
			cov:       &cov,
			cfg:       &config.SessionConfig{},
			orch:      orch,
			stderr:    &stderr,
			nowFn:     time.Now,
		}, &baseSnap, &ReconciledCoverage{TotalChangedFiles: 1}, nil, nil, nil); fErr != nil {
			t.Fatalf("finishPendingEmpty: %v", fErr)
		}
		if len(orch.cleaned) != 1 || !slices.Equal(orch.cleaned[0], []string{oldTok, finalTok}) {
			t.Fatalf("expected [%s %s] cleaned, got %v", oldTok, finalTok, orch.cleaned)
		}
		if !strings.Contains(stderr.String(), "[holistic_final approved; review complete]") {
			t.Fatalf("expected completion heartbeat on stderr, got %q", stderr.String())
		}
	})
}

func TestArchReviewedBlobMatchesRound1SnapshotOnly(t *testing.T) {
	cov := EmptyBatchCoverage(time.Now())
	baseBlobs := map[string]string{"a.go": "baseA", "b.go": "baseB", "spill.go": "baseS"}
	curBlobs := map[string]string{"a.go": "r2BlobA", "b.go": "r1BlobB", "spill.go": "spillBlob"}
	// Architecture only reviewed Round 1 snapshots: a.go at r1BlobA (later edited to r2BlobA), b.go at r1BlobB.
	archBlobs := map[string]string{"a.go": "r1BlobA", "b.go": "r1BlobB"}

	advanceFilesToCurBlobs(&cov, []string{"a.go", "b.go"}, baseBlobs, curBlobs, archBlobs)
	advanceFilesToCurBlobs(&cov, []string{"spill.go"}, baseBlobs, curBlobs, nil)

	if cov.Files["a.go"].ArchReviewedBlob != "" {
		t.Fatalf("edited Round 2+ blob must NOT be stamped ArchReviewedBlob, got %+v", cov.Files["a.go"])
	}
	if cov.Files["b.go"].ArchReviewedBlob != "r1BlobB" {
		t.Fatalf("untouched Round 1 blob must be stamped ArchReviewedBlob, got %+v", cov.Files["b.go"])
	}
	if cov.Files["spill.go"].ArchReviewedBlob != "" {
		t.Fatalf("spillover file must NOT be stamped ArchReviewedBlob, got %+v", cov.Files["spill.go"])
	}

	// markBatchComplete must NOT overwrite unreviewed post-edit or spillover entries.
	st := &State{
		SessionID:      "sess_mark",
		BatchArchBlobs: archBlobs,
		LensRuns:       []protocol.LensRunSummary{{Lens: "architecture", Status: "ok"}},
	}
	markBatchComplete(st, &cov, 3, time.Now())
	if cov.Files["a.go"].ArchReviewedBlob != "" || cov.Files["spill.go"].ArchReviewedBlob != "" {
		t.Fatalf("markBatchComplete stamped unreviewed blobs: a=%+v spill=%+v", cov.Files["a.go"], cov.Files["spill.go"])
	}
	if cov.Files["b.go"].ArchReviewedBlob != "r1BlobB" {
		t.Fatalf("markBatchComplete lost reviewed blob: b=%+v", cov.Files["b.go"])
	}
}

func TestDigestPruningOnRevertBaseDriftAndReEdit(t *testing.T) {
	cov := EmptyBatchCoverage(time.Now())
	cov.Files["mod.go"] = FileCoverageEntry{BaseBlob: "base1", ApprovedBlob: "cur1"}
	UpsertPriorDigestItem(&cov, &PriorDigestItem{SessionID: "s1", FindingID: "F-1", BaseBlob: "base1", Status: protocol.FindingStatusOpen, File: "mod.go", Title: "open"})
	UpsertPriorArchItem(&cov, &PriorArchItem{SessionID: "s1", FindingID: "F-1", BaseBlob: "base1", Status: protocol.FindingStatusOpen, File: "mod.go", Title: "arch open"})

	// Same-base revert must prune both digest slices.
	if !pruneRevertedCursor(&cov, "mod.go", "base1") {
		t.Fatal("expected pruneRevertedCursor true")
	}
	if len(cov.PriorDigestItems) != 0 || len(cov.PriorArchItems) != 0 {
		t.Fatalf("same-base revert leaked digest items: digest=%+v arch=%+v", cov.PriorDigestItems, cov.PriorArchItems)
	}

	// Empty BaseBlob (formerly added file) must be pruned once base_ref includes the file.
	UpsertPriorDigestItem(&cov, &PriorDigestItem{SessionID: "s1", FindingID: "F-2", BaseBlob: "", Status: protocol.FindingStatusOpen, File: "added.go", Title: "added"})
	UpsertPriorArchItem(&cov, &PriorArchItem{SessionID: "s1", FindingID: "F-2", BaseBlob: "", Status: protocol.FindingStatusOpen, File: "added.go", Title: "arch added"})
	pruneAllStaleBaseDigestItems(&cov, map[string]string{"added.go": "newBaseBlob"})
	if len(cov.PriorDigestItems) != 0 || len(cov.PriorArchItems) != 0 {
		t.Fatalf("empty BaseBlob items survived base drift: digest=%+v arch=%+v", cov.PriorDigestItems, cov.PriorArchItems)
	}

	// Re-editing a file in a later session drops prior-session non-ruling ArchItems while keeping rulings.
	UpsertPriorArchItem(&cov, &PriorArchItem{SessionID: "s1", FindingID: "F-3", BaseBlob: "b", Status: protocol.FindingStatusOpen, File: "x.go", Title: "stale"})
	UpsertPriorArchItem(&cov, &PriorArchItem{SessionID: "s1", FindingID: "F-4", BaseBlob: "b", Status: protocol.FindingStatusRebuttalAccepted, File: "x.go", Title: "kept ruling"})
	UpsertPriorArchItem(&cov, &PriorArchItem{SessionID: "s2", FindingID: "F-5", BaseBlob: "b", Status: protocol.FindingStatusOpen, File: "x.go", Title: "fresh"})
	if len(cov.PriorArchItems) != 2 || cov.PriorArchItems[0].FindingID != "F-4" || cov.PriorArchItems[1].FindingID != "F-5" {
		t.Fatalf("unexpected PriorArchItems after re-edit upsert: %+v", cov.PriorArchItems)
	}

	// prunePendingNonRulingArchItems clears stale non-ruling items for pending files while keeping rulings.
	prunePendingNonRulingArchItems(&cov, []PendingFile{{Path: "x.go"}})
	if len(cov.PriorArchItems) != 1 || cov.PriorArchItems[0].FindingID != "F-4" {
		t.Fatalf("expected only ruling F-4 retained after pending prune, got %+v", cov.PriorArchItems)
	}

	// Cumulative replay in recordDigestFromFindings/recordArchDigestFromFindings must not resurrect reverted or unreviewed findings.
	st := &State{SessionID: "s2", Findings: []protocol.Finding{
		{ID: "F-6", Lenses: []string{"architecture"}, Severity: protocol.SeverityAdvisory, Status: protocol.FindingStatusOpen, File: "rev.go", Title: "reverted"},
		{ID: "F-7", Lenses: []string{"architecture"}, Severity: protocol.SeverityAdvisory, Status: protocol.FindingStatusOpen, File: "sp.go", Title: "spillover"},
	}}
	cov.Files = map[string]FileCoverageEntry{"sp.go": {BaseBlob: "b", ApprovedBlob: "s2"}}
	cov.PriorDigestItems, cov.PriorArchItems = nil, nil
	recordDigestFromFindings(&cov, st, nil, map[string]string{"rev.go": "b", "sp.go": "b"})
	recordArchDigestFromFindings(&cov, st, map[string]string{"rev.go": "b", "sp.go": "b"})
	if len(cov.PriorArchItems) != 0 || len(cov.PriorDigestItems) != 1 || cov.PriorDigestItems[0].File != "sp.go" {
		t.Fatalf("resurrected stale items: digest=%+v arch=%+v", cov.PriorDigestItems, cov.PriorArchItems)
	}

	// Active batch replay after reverting a file to base must prune and not resurrect it even if cov.Files becomes empty.
	st.Batch = &protocol.BatchState{Active: true, Phase: protocol.BatchPhasePackageBatch, BatchFiles: []string{"rev.go"}}
	cov.Files = map[string]FileCoverageEntry{"rev.go": {BaseBlob: "b", ApprovedBlob: "s2"}}
	cov.PriorDigestItems, cov.PriorArchItems = nil, nil
	baseMap := map[string]string{"rev.go": "b"}
	advanceFilesToCurBlobs(&cov, []string{"rev.go"}, baseMap, baseMap, nil)
	recordDigestFromFindings(&cov, st, nil, baseMap)
	recordArchDigestFromFindings(&cov, st, baseMap)
	if len(cov.Files) != 0 || len(cov.PriorDigestItems) != 0 || len(cov.PriorArchItems) != 0 {
		t.Fatalf("reverted batch file resurrected: files=%+v digest=%+v arch=%+v", cov.Files, cov.PriorDigestItems, cov.PriorArchItems)
	}
}

func TestFormatPriorArchDigestExact1000BoundaryAndEmptySessionID(t *testing.T) {
	items := make([]PriorArchItem, 0, 1050)
	for i := range 1050 {
		items = append(items, PriorArchItem{
			SessionID: "sess_1",
			FindingID: fmt.Sprintf("F-%04d", i),
			Status:    protocol.FindingStatusOpen,
			File:      "internal/pkg/service.go",
			Title:     "architecture check item padding text",
		})
	}
	out := FormatPriorArchDigest(items)
	if len(out) > priorArchDigestMaxBytes {
		t.Fatalf("FormatPriorArchDigest exceeded %d bytes: len=%d\n%s", priorArchDigestMaxBytes, len(out), out)
	}
	if !strings.Contains(out, "older architecture entries omitted") {
		t.Fatalf("expected omission marker in large digest")
	}

	// Empty SessionID mixed with one named SessionID must NOT trigger multi-session prefix.
	mixed := []PriorArchItem{
		{SessionID: "", FindingID: "F-1", Status: protocol.FindingStatusOpen, File: "a.go", Title: "one"},
		{SessionID: "sess_1", FindingID: "F-2", Status: protocol.FindingStatusOpen, File: "b.go", Title: "two"},
	}
	mixedOut := FormatPriorArchDigest(mixed)
	if strings.Contains(mixedOut, "sess_1:F-2") {
		t.Fatalf("empty SessionID must not trigger multi-session prefix:\n%s", mixedOut)
	}
}
