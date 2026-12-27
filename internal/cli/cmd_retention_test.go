package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/hryang/code-review/internal/memory"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/session"
	"github.com/hryang/code-review/internal/statefs"
	"github.com/hryang/code-review/internal/testutil"
)

func seedSessionForRetention(
	t *testing.T,
	rr *statefs.RepoRoot,
	id string,
	status protocol.SessionStatus,
	exitCode int,
	ts time.Time,
	extraPatchBytes int,
) {
	t.Helper()
	st := &session.State{
		SchemaVersion:         protocol.SchemaVersion,
		SessionID:             id,
		SessionStatus:         status,
		ExitCode:              exitCode,
		Round:                 1,
		BaseRef:               "HEAD",
		BaseTreeSHA:           "base",
		TreeSHA:               "tree",
		RoundTreeSHAs:         []string{"tree"},
		Findings:              []protocol.Finding{},
		SuppressedByPrecedent: []protocol.SuppressedFinding{},
		CandidatePrecedents:   []protocol.CandidatePrecedent{},
		LensRuns:              []protocol.LensRunSummary{},
		Warnings:              []protocol.Warning{},
		NextFindingSeq:        1,
		CreatedAt:             ts,
		UpdatedAt:             ts,
	}
	if status == protocol.SessionStatusEscalated {
		reason := "stalled"
		st.EscalationReason = &reason
		st.Findings = []protocol.Finding{
			{
				ID:       "F-001",
				Severity: protocol.SeverityBlocking,
				Status:   protocol.FindingStatusEscalated,
				File:     "app.go",
				Title:    "Needs human ruling",
			},
		}
		st.NextFindingSeq = 2
	}
	if err := session.Save(rr, st); err != nil {
		t.Fatalf("save seeded session %s: %v", id, err)
	}
	if extraPatchBytes > 0 {
		patch := strings.Repeat("x", extraPatchBytes)
		if _, _, err := session.WritePatch(rr, id, 1, patch, ""); err != nil {
			t.Fatalf("write seeded patch %s: %v", id, err)
		}
	}
}

func seedOrphanWorktreeState(
	t *testing.T,
	rr *statefs.RepoRoot,
	wtKey string,
	id string,
	status protocol.SessionStatus,
	ts time.Time,
) {
	t.Helper()
	wtRel := "worktrees/" + wtKey
	sessRel := wtRel + "/sessions/" + id
	st := &session.State{
		SchemaVersion: protocol.SchemaVersion,
		SessionID:     id,
		SessionStatus: status,
		ExitCode:      protocol.ExitApproved,
		Round:         1,
		CreatedAt:     ts,
		UpdatedAt:     ts,
	}
	if status == protocol.SessionStatusActive {
		st.ExitCode = protocol.ExitChangesRequested
	}
	if status == protocol.SessionStatusEscalated {
		st.ExitCode = protocol.ExitEscalated
	}
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		t.Fatalf("marshal orphan session: %v", err)
	}
	if err = rr.WriteFileAtomic(sessRel+"/session.json", append(data, '\n'), 0o600); err != nil {
		t.Fatalf("write orphan session %s: %v", wtKey, err)
	}
	lockFile, err := rr.OpenExistingLockFile(wtRel, "workspace.lock", 0o600)
	if err != nil {
		t.Fatalf("seed orphan lock %s: %v", wtKey, err)
	}
	_ = lockFile.Close()
}

func listSessionDirNames(t *testing.T, rr *statefs.RepoRoot) map[string]bool {
	t.Helper()
	entries, err := rr.ReadDir(rr.WorktreeRel("sessions"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]bool{}
		}
		t.Fatalf("ReadDir sessions: %v", err)
	}
	out := make(map[string]bool, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			out[entry.Name()] = true
		}
	}
	return out
}

func listWorktreeDirNames(t *testing.T, rr *statefs.RepoRoot) map[string]bool {
	t.Helper()
	entries, err := rr.ReadDir("worktrees")
	if err != nil {
		t.Fatalf("ReadDir worktrees: %v", err)
	}
	out := make(map[string]bool, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			out[entry.Name()] = true
		}
	}
	return out
}

func runStartWithStderr(
	t *testing.T,
	f *testutil.RepoFixture,
	workDir string,
	orch protocol.ReviewOrchestrator,
	now time.Time,
) (code int, env protocol.SessionEnvelope, stdoutText, stderrText string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code = Execute(t.Context(), []string{"start", "--json"}, nil, &stdout, &stderr, Dependencies{
		WorkDir:      workDir,
		HomeDir:      f.HomeDir,
		CRHome:       f.CRHome,
		Orchestrator: orch,
		Now:          func() time.Time { return now },
	})
	stdoutText = stdout.String()
	stderrText = stderr.String()
	if stdout.Len() > 0 {
		if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
			t.Fatalf("invalid start JSON: %v\nstdout=%s\nstderr=%s", err, stdoutText, stderrText)
		}
	}
	return code, env, stdoutText, stderrText
}

func approvedOrch() *scriptedReplyOrchestrator {
	return &scriptedReplyOrchestrator{
		round1Res: protocol.Round1Result{
			Output: protocol.LeadRound1Output{},
		},
	}
}

func activeOrch() *scriptedReplyOrchestrator {
	return &scriptedReplyOrchestrator{
		round1Res: protocol.Round1Result{
			Output: protocol.LeadRound1Output{
				NewFindings: []protocol.LeadNewFinding{
					{Severity: protocol.SeverityBlocking, File: "app.go", StartLine: 1, EndLine: 1, Title: "Open issue"},
				},
			},
		},
	}
}

func readGCState(t *testing.T, rr *statefs.RepoRoot) (lastAt time.Time, ok bool) {
	t.Helper()
	data, err := rr.ReadFile("gc_state.json")
	if err != nil {
		return time.Time{}, false
	}
	var st struct {
		SchemaVersion    int    `json:"schema_version"`
		LastWorktreeGCAt string `json:"last_worktree_gc_at"`
	}
	if err = json.Unmarshal(data, &st); err != nil {
		t.Fatalf("unmarshal gc_state.json: %v", err)
	}
	ts, err := time.Parse(time.RFC3339, st.LastWorktreeGCAt)
	if err != nil {
		t.Fatalf("parse last_worktree_gc_at %q: %v", st.LastWorktreeGCAt, err)
	}
	return ts.UTC(), true
}

func TestRetentionDualWatermarkFIFOAndSlot0Pin(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteConfig("session:\n  max_kept_sessions: 3\n  max_sessions_bytes: 0\n  orphan_worktree_grace: 0s\n")
	f.WriteFile("app.go", []byte("package app\nfunc main() {}\n"))
	rr := f.OpenRepoRoot()

	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	// Seed 4 historical sessions (mix of APPROVED and ABORTED) + 1 empty stateless dir.
	seedSessionForRetention(t, rr, "sess_20261210_01", protocol.SessionStatusApproved, protocol.ExitApproved, base.Add(-4*time.Hour), 512)
	seedSessionForRetention(t, rr, "sess_20261210_02", protocol.SessionStatusAborted, protocol.ExitRuntimeError, base.Add(-3*time.Hour), 512)
	seedSessionForRetention(t, rr, "sess_20261210_03", protocol.SessionStatusApproved, protocol.ExitApproved, base.Add(-2*time.Hour), 512)
	seedSessionForRetention(t, rr, "sess_20261210_04", protocol.SessionStatusApproved, protocol.ExitApproved, base.Add(-1*time.Hour), 512)
	// Multi-round patch on a session that stays inside the window.
	if _, _, err := session.WritePatch(rr, "sess_20261210_04", 2, "net2", "delta2"); err != nil {
		t.Fatalf("write round-2 patch: %v", err)
	}
	emptyID := "sess_20261209_99"
	if err := rr.MkdirAll(session.Rel(rr, emptyID), 0o700); err != nil {
		t.Fatalf("mkdir empty session: %v", err)
	}

	code, env, _, stderrText := runStartWithStderr(t, f, f.RepoDir, approvedOrch(), base)
	if code != protocol.ExitApproved || stderrText != "" {
		t.Fatalf("start exit=%d stderr=%q", code, stderrText)
	}

	kept := listSessionDirNames(t, rr)
	if len(kept) != 3 {
		t.Fatalf("expected 3 kept sessions, got %v", kept)
	}
	for _, want := range []string{env.SessionID, "sess_20261210_04", "sess_20261210_03"} {
		if !kept[want] {
			t.Errorf("expected session %s to be kept, got %v", want, kept)
		}
	}
	for _, gone := range []string{emptyID, "sess_20261210_01", "sess_20261210_02"} {
		if kept[gone] {
			t.Errorf("expected session %s to be pruned, got %v", gone, kept)
		}
	}
	// Multi-round patch inside kept window remains intact.
	if _, err := rr.Stat(session.Rel(rr, "sess_20261210_04") + "/round-2.delta.patch"); err != nil {
		t.Fatalf("expected round-2.delta.patch intact inside window: %v", err)
	}

	// Parameterless status reads latest session.
	var statusOut, statusErr bytes.Buffer
	if sCode := Execute(t.Context(), []string{"status", "--json"}, nil, &statusOut, &statusErr, Dependencies{
		WorkDir: f.RepoDir, HomeDir: f.HomeDir, CRHome: f.CRHome,
	}); sCode != protocol.ExitApproved {
		t.Fatalf("status exit=%d stderr=%s", sCode, statusErr.String())
	}
	var statusEnv protocol.SessionEnvelope
	if err := json.Unmarshal(statusOut.Bytes(), &statusEnv); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if statusEnv.SessionID != env.SessionID {
		t.Fatalf("status returned %s, want %s", statusEnv.SessionID, env.SessionID)
	}

	// Byte watermark + Slot 0 pinning even when current session exceeds max_sessions_bytes and clock rolls back.
	f.WriteConfig("session:\n  max_kept_sessions: 20\n  max_sessions_bytes: 200\n  orphan_worktree_grace: 0s\n")
	// Add a small older session and a newer large session; start with rolled-back clock.
	seedSessionForRetention(t, rr, "sess_20261210_01", protocol.SessionStatusApproved, protocol.ExitApproved, base.Add(-10*time.Hour), 50)
	rollbackNow := base.Add(-5 * time.Hour)
	code2, env2, _, stderr2 := runStartWithStderr(t, f, f.RepoDir, activeOrch(), rollbackNow)
	if code2 != protocol.ExitChangesRequested || stderr2 != "" {
		t.Fatalf("rollback start exit=%d stderr=%q", code2, stderr2)
	}
	keptAfterBytes := listSessionDirNames(t, rr)
	// Slot 0 (env2.SessionID) alone exceeds 200 bytes -> cutoff=0, all other eligible pruned (zero time holes).
	if len(keptAfterBytes) != 1 || !keptAfterBytes[env2.SessionID] {
		t.Fatalf("expected only Slot 0 %s kept under tight byte cap + clock rollback, got %v", env2.SessionID, keptAfterBytes)
	}
}

func TestRetentionProtectionCorruptResilienceMonotonicIDAndStats(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteConfig("session:\n  max_kept_sessions: 2\n  max_sessions_bytes: 100\n  orphan_worktree_grace: 0s\n")
	f.WriteFile("app.go", []byte("package app\nfunc run() {}\n"))
	rr := f.OpenRepoRoot()

	day := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	// Seed:
	// - stale ACTIVE (>= 24h) -> eligible & pruned
	// - fresh ACTIVE (< 24h, huge) -> protected
	// - ESCALATED -> protected
	// - corrupt session.json -> protected + diag
	// - older APPROVED same day -> pruned
	seedSessionForRetention(t, rr, "sess_20261213_01", protocol.SessionStatusActive, protocol.ExitChangesRequested, day.Add(-30*time.Hour), 2048)
	seedSessionForRetention(t, rr, "sess_20261215_01", protocol.SessionStatusActive, protocol.ExitChangesRequested, day.Add(-2*time.Hour), 4096)
	seedSessionForRetention(t, rr, "sess_20261212_01", protocol.SessionStatusEscalated, protocol.ExitEscalated, day.Add(-72*time.Hour), 1024)
	corruptID := "sess_20261215_99"
	if err := rr.WriteFileAtomic(session.Rel(rr, corruptID)+"/session.json", []byte("{invalid"), 0o600); err != nil {
		t.Fatalf("seed corrupt session: %v", err)
	}
	// Run a real approved start first so telemetry records it, then prune it with a second start.
	code1, env1, _, _ := runStartWithStderr(t, f, f.RepoDir, approvedOrch(), day)
	if code1 != protocol.ExitApproved {
		t.Fatalf("first start exit=%d", code1)
	}
	code2, env2, _, stderr2 := runStartWithStderr(t, f, f.RepoDir, approvedOrch(), day.Add(5*time.Minute))
	if code2 != protocol.ExitApproved {
		t.Fatalf("second start exit=%d", code2)
	}
	if strings.Count(stderr2, "\n") != 1 || !strings.Contains(stderr2, "corrupt") {
		t.Fatalf("expected 1 single-line corrupt diag on start stderr, got %q", stderr2)
	}

	// Verify monotonic same-day IDs (corrupt _99 exists so env1 must be _100 and env2 must be _101 even after pruning _100).
	if env1.SessionID != "sess_20261215_100" || env2.SessionID != "sess_20261215_101" {
		t.Fatalf("expected monotonic IDs _100 -> _101, got %s -> %s", env1.SessionID, env2.SessionID)
	}

	kept := listSessionDirNames(t, rr)
	for _, want := range []string{env2.SessionID, "sess_20261215_01", "sess_20261212_01", corruptID} {
		if !kept[want] {
			t.Errorf("expected protected/slot0 session %s kept, got %v", want, kept)
		}
	}
	for _, gone := range []string{"sess_20261213_01", env1.SessionID} {
		if kept[gone] {
			t.Errorf("expected session %s pruned, got %v", gone, kept)
		}
	}

	// Parameterless cr status --json skips corrupt dir and returns latest valid session with 1-line stderr.
	var out, errBuf bytes.Buffer
	if sCode := Execute(t.Context(), []string{"status", "--json"}, nil, &out, &errBuf, Dependencies{
		WorkDir: f.RepoDir, HomeDir: f.HomeDir, CRHome: f.CRHome,
	}); sCode != protocol.ExitApproved {
		t.Fatalf("status exit=%d stderr=%s", sCode, errBuf.String())
	}
	var stEnv protocol.SessionEnvelope
	if err := json.Unmarshal(out.Bytes(), &stEnv); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if stEnv.SessionID != env2.SessionID {
		t.Fatalf("status returned %s, want %s", stEnv.SessionID, env2.SessionID)
	}
	if strings.Count(errBuf.String(), "\n") != 1 {
		t.Fatalf("expected 1 stderr diag line from status, got %q", errBuf.String())
	}

	// Explicit cr status <corrupt-id> --json fails with exit 1.
	out.Reset()
	errBuf.Reset()
	if sCode := Execute(t.Context(), []string{"status", corruptID, "--json"}, nil, &out, &errBuf, Dependencies{
		WorkDir: f.RepoDir, HomeDir: f.HomeDir, CRHome: f.CRHome,
	}); sCode != protocol.ExitRuntimeError {
		t.Fatalf("explicit corrupt status exit=%d, want 1", sCode)
	}

	// Parameterless cr resolve skips corrupt dir when latest valid session is ESCALATED.
	seedSessionForRetention(t, rr, "sess_20261215_50", protocol.SessionStatusEscalated, protocol.ExitEscalated, day.Add(10*time.Minute), 0)
	out.Reset()
	errBuf.Reset()
	if rCode := Execute(t.Context(), []string{"resolve", "--action", "uphold", "--note", "keep", "--json"}, nil, &out, &errBuf, Dependencies{
		WorkDir: f.RepoDir, HomeDir: f.HomeDir, CRHome: f.CRHome, Now: func() time.Time { return day.Add(11 * time.Minute) },
	}); rCode != protocol.ExitChangesRequested {
		t.Fatalf("resolve exit=%d stderr=%s stdout=%s", rCode, errBuf.String(), out.String())
	}
	if strings.Count(errBuf.String(), "\n") != 1 {
		t.Fatalf("expected 1 stderr diag line from resolve, got %q", errBuf.String())
	}

	// cr stats --json still reflects both pruned env1 and kept env2 telemetry outcomes.
	out.Reset()
	errBuf.Reset()
	if stCode := Execute(t.Context(), []string{"stats", "--json"}, nil, &out, &errBuf, Dependencies{
		WorkDir: f.RepoDir, HomeDir: f.HomeDir, CRHome: f.CRHome, Now: func() time.Time { return day.Add(12 * time.Minute) },
	}); stCode != protocol.ExitApproved {
		t.Fatalf("stats exit=%d stderr=%s", stCode, errBuf.String())
	}
	var statsEnv protocol.StatsEnvelope
	if err := json.Unmarshal(out.Bytes(), &statsEnv); err != nil {
		t.Fatalf("decode stats: %v (raw=%s)", err, out.String())
	}
	if statsEnv.Sessions.Total < 2 || statsEnv.Sessions.Approved < 2 {
		t.Fatalf("expected stats to retain pruned session metrics (>=2 approved), got %+v", statsEnv.Sessions)
	}
}

func TestRetentionConfigZeroDisablingQuotaCapAndExemptPaths(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("app.go", []byte("package app\nfunc x() {}\n"))
	rr := f.OpenRepoRoot()

	// Negative config values rejected by config validation (exercised via cr doctor --json).
	for _, tc := range []struct {
		yamlCfg string
		wantErr string
	}{
		{"session:\n  max_kept_sessions: -1\n", "session.max_kept_sessions"},
		{"session:\n  max_sessions_bytes: -1\n", "session.max_sessions_bytes"},
		{"session:\n  orphan_worktree_grace: -1h\n", "session.orphan_worktree_grace"},
	} {
		f.WriteConfig(tc.yamlCfg)
		var out, errBuf bytes.Buffer
		docCode := Execute(t.Context(), []string{"doctor", "--json"}, nil, &out, &errBuf, Dependencies{
			WorkDir: f.RepoDir, HomeDir: f.HomeDir, CRHome: f.CRHome,
		})
		if docCode != protocol.ExitRuntimeError || !strings.Contains(out.String(), tc.wantErr) {
			t.Fatalf("expected doctor exit 1 with %q for %q, got code=%d stdout=%s stderr=%s", tc.wantErr, tc.yamlCfg, docCode, out.String(), errBuf.String())
		}
	}

	// Disable all three independently with 0 / 0s.
	f.WriteConfig("session:\n  max_kept_sessions: 0\n  max_sessions_bytes: 0\n  orphan_worktree_grace: 0s\n")
	base := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	for i := 1; i <= 26; i++ {
		seedSessionForRetention(t, rr, fmt.Sprintf("sess_20261201_%02d", i), protocol.SessionStatusApproved, protocol.ExitApproved, base.Add(time.Duration(i)*time.Minute), 128)
	}
	seedOrphanWorktreeState(t, rr, "oldorphan1", "sess_20261101_01", protocol.SessionStatusApproved, base.Add(-30*24*time.Hour))

	// With 0/0/0s nothing is pruned.
	code, _, _, stderr := runStartWithStderr(t, f, f.RepoDir, approvedOrch(), base.Add(time.Hour))
	if code != protocol.ExitApproved || stderr != "" {
		t.Fatalf("start with 0/0/0s exit=%d stderr=%q", code, stderr)
	}
	if got := len(listSessionDirNames(t, rr)); got != 27 {
		t.Fatalf("expected 27 sessions when disabled, got %d", got)
	}
	if !listWorktreeDirNames(t, rr)["oldorphan1"] {
		t.Fatal("expected orphan preserved when orphan_worktree_grace=0s")
	}

	// Enable count cap = 2 -> 26 expired + 1 previous = 27 candidates; Slot 0 kept + 1 newest candidate kept => 26 eligible to delete.
	// Single start must cap deletes at 20.
	f.WriteConfig("session:\n  max_kept_sessions: 2\n  max_sessions_bytes: 0\n  orphan_worktree_grace: 0s\n")
	// Exempt paths first: failed Round 1, read-only status/stats/doctor -> 0 deletes.
	failOrch := &scriptedReplyOrchestrator{round1Err: errors.New("boom")}
	if failCode, _, _, _ := runStartWithStderr(t, f, f.RepoDir, failOrch, base.Add(2*time.Hour)); failCode != protocol.ExitRuntimeError {
		t.Fatalf("expected failed round1 exit 1, got %d", failCode)
	}
	for _, args := range [][]string{{"status", "--json"}, {"stats", "--json"}, {"doctor", "--json"}} {
		var out, errBuf bytes.Buffer
		_ = Execute(t.Context(), args, nil, &out, &errBuf, Dependencies{
			WorkDir: f.RepoDir, HomeDir: f.HomeDir, CRHome: f.CRHome, Now: func() time.Time { return base.Add(2 * time.Hour) },
		})
	}
	if got := len(listSessionDirNames(t, rr)); got != 27 {
		t.Fatalf("expected 0 deletes on failed start/read-only commands, got %d sessions", got)
	}

	// First successful start deletes exactly 20 (leaving 27 + 1 new - 20 = 8).
	if c, _, _, _ := runStartWithStderr(t, f, f.RepoDir, approvedOrch(), base.Add(3*time.Hour)); c != protocol.ExitApproved {
		t.Fatalf("cap start 1 exit=%d", c)
	}
	if got := len(listSessionDirNames(t, rr)); got != 8 {
		t.Fatalf("expected 8 sessions after 20-delete cap (28 - 20), got %d", got)
	}
	// Second successful start finishes pruning down to 2.
	if c, _, _, _ := runStartWithStderr(t, f, f.RepoDir, approvedOrch(), base.Add(4*time.Hour)); c != protocol.ExitApproved {
		t.Fatalf("cap start 2 exit=%d", c)
	}
	if got := len(listSessionDirNames(t, rr)); got != 2 {
		t.Fatalf("expected 2 sessions after second start, got %d", got)
	}

	// Empty-diff start produces 0 deletes even when max_kept_sessions=1.
	f.WriteConfig("session:\n  max_kept_sessions: 1\n  max_sessions_bytes: 0\n  orphan_worktree_grace: 0s\n")
	f.RemoveFile("app.go")
	emptyCode, emptyEnv, _, _ := runStartWithStderr(t, f, f.RepoDir, approvedOrch(), base.Add(5*time.Hour))
	if emptyCode != protocol.ExitApproved || !emptyEnv.EmptyDiff {
		t.Fatalf("expected empty diff start, got code=%d env=%+v", emptyCode, emptyEnv)
	}
	if got := len(listSessionDirNames(t, rr)); got != 2 {
		t.Fatalf("expected 0 deletes on empty-diff start, got %d", got)
	}
}

func TestRetentionOrphanWorktreeGCThrottleGraceAndBacklog(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("app.go", []byte("package app\nfunc main() {}\n"))
	f.WritePrecedent(memory.Precedent{
		ID:        "keep-me",
		Kind:      protocol.PrecedentKindRule,
		Scope:     []string{"**"},
		Source:    "manual",
		CreatedAt: "2026-12-01",
		Body:      "Must survive orphan GC.",
	})
	rr := f.OpenRepoRoot()

	base := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	// Create real sibling worktrees via git worktree add.
	wtRoot := t.TempDir()
	wtRemovedPath := filepath.Join(wtRoot, "wt-removed")
	wtActivePath := filepath.Join(wtRoot, "wt-active")
	wtUnprunedPath := filepath.Join(wtRoot, "wt-unpruned")
	wtEmptyPath := filepath.Join(wtRoot, "wt-empty")
	wtEscPath := filepath.Join(wtRoot, "wt-esc")
	wtCorruptPath := filepath.Join(wtRoot, "wt-corrupt")
	wtLivePath := filepath.Join(wtRoot, "wt-live")

	for _, pair := range []struct{ branch, dir string }{
		{"b-removed", wtRemovedPath},
		{"b-active", wtActivePath},
		{"b-unpruned", wtUnprunedPath},
		{"b-empty", wtEmptyPath},
		{"b-esc", wtEscPath},
		{"b-corrupt", wtCorruptPath},
		{"b-live", wtLivePath},
	} {
		f.RunGit("worktree", "add", "-b", pair.branch, pair.dir)
	}

	keyFor := func(dir string) string {
		t.Helper()
		layout, err := statefs.ResolveLayout(t.Context(), f.CRHome, dir)
		if err != nil {
			t.Fatalf("ResolveLayout(%s): %v", dir, err)
		}
		return layout.WorktreeKey
	}

	kRemoved := keyFor(wtRemovedPath)
	kActive := keyFor(wtActivePath)
	kUnpruned := keyFor(wtUnprunedPath)
	kEmpty := keyFor(wtEmptyPath)
	kEsc := keyFor(wtEscPath)
	kCorrupt := keyFor(wtCorruptPath)
	kLive := keyFor(wtLivePath)

	seedOrphanWorktreeState(t, rr, kRemoved, "sess_20261201_01", protocol.SessionStatusApproved, base)
	seedOrphanWorktreeState(t, rr, kActive, "sess_20261201_01", protocol.SessionStatusActive, base)
	seedOrphanWorktreeState(t, rr, kUnpruned, "sess_20261201_01", protocol.SessionStatusApproved, base)
	seedOrphanWorktreeState(t, rr, kEsc, "sess_20261201_01", protocol.SessionStatusEscalated, base)
	seedOrphanWorktreeState(t, rr, kCorrupt, "sess_20261201_01", protocol.SessionStatusApproved, base)
	if err := rr.WriteFileAtomic("worktrees/"+kCorrupt+"/sessions/sess_20261201_02/session.json", []byte("{corrupt"), 0o600); err != nil {
		t.Fatalf("seed corrupt session: %v", err)
	}
	seedOrphanWorktreeState(t, rr, kLive, "sess_20261201_01", protocol.SessionStatusApproved, base)

	// Empty stateless worktree dir aligned with base via os.Chtimes.
	if err := rr.MkdirAll("worktrees/"+kEmpty, 0o700); err != nil {
		t.Fatalf("mkdir empty wt: %v", err)
	}
	emptyAbs := filepath.Join(rr.Layout().RepoStateDir, "worktrees", kEmpty)
	if err := os.Chtimes(emptyAbs, base, base); err != nil {
		t.Fatalf("chtimes empty wt: %v", err)
	}

	// Pre-existing leftover tombstone dir.
	trashName := ".trash-leftover-0123456789abcdef"
	if err := rr.WriteFileAtomic("worktrees/"+trashName+"/stale.txt", []byte("old"), 0o600); err != nil {
		t.Fatalf("seed leftover trash: %v", err)
	}

	// Destroy worktrees: clean git worktree remove for most, raw os.RemoveAll for unpruned.
	for _, dir := range []string{wtRemovedPath, wtActivePath, wtEmptyPath, wtEscPath, wtCorruptPath} {
		f.RunGit("worktree", "remove", "--force", dir)
	}
	if err := os.RemoveAll(wtUnprunedPath); err != nil {
		t.Fatalf("RemoveAll unpruned wt: %v", err)
	}

	// Step 1: initial start at base -> records gc_state.json, deletes .trash-* but NOT un-expired orphans.
	if c, _, _, _ := runStartWithStderr(t, f, f.RepoDir, approvedOrch(), base); c != protocol.ExitApproved {
		t.Fatalf("initial start exit=%d", c)
	}
	wts := listWorktreeDirNames(t, rr)
	if wts[trashName] {
		t.Fatal("expected leftover .trash-* removed immediately on initial sweep")
	}
	for _, k := range []string{kRemoved, kActive, kUnpruned, kEmpty, kEsc, kCorrupt, kLive} {
		if !wts[k] {
			t.Errorf("expected worktree %s kept within grace period", k)
		}
	}

	// Step 2: +2h (inside 24h throttle window) -> re-seed trash and verify throttled (zero worktree GC).
	if err := rr.WriteFileAtomic("worktrees/"+trashName+"/stale.txt", []byte("old"), 0o600); err != nil {
		t.Fatalf("re-seed leftover trash: %v", err)
	}
	if c, _, _, _ := runStartWithStderr(t, f, f.RepoDir, approvedOrch(), base.Add(2*time.Hour)); c != protocol.ExitApproved {
		t.Fatalf("+2h start exit=%d", c)
	}
	if !listWorktreeDirNames(t, rr)[trashName] {
		t.Fatal("expected GC throttled within 24h window")
	}

	// Step 3: +8d (past 24h throttle & 7d grace) -> sweeps expired orphans + trash, keeps protected + shared assets.
	t8d := base.Add(8 * 24 * time.Hour)
	if c, _, _, stderr8d := runStartWithStderr(t, f, f.RepoDir, approvedOrch(), t8d); c != protocol.ExitApproved {
		t.Fatalf("+8d start exit=%d stderr=%q", c, stderr8d)
	}
	wts = listWorktreeDirNames(t, rr)
	for _, gone := range []string{kRemoved, kActive, kUnpruned, kEmpty, trashName} {
		if wts[gone] {
			t.Errorf("expected orphan %s deleted at +8d, still present", gone)
		}
	}
	for _, kept := range []string{kEsc, kCorrupt, kLive, rr.Layout().WorktreeKey} {
		if !wts[kept] {
			t.Errorf("expected protected/live worktree %s kept at +8d", kept)
		}
	}
	if _, err := rr.Stat("precedents/keep-me.md"); err != nil {
		t.Fatalf("expected shared precedent intact: %v", err)
	}
	if _, err := rr.Stat("stats/events.jsonl"); err != nil {
		t.Fatalf("expected shared stats intact: %v", err)
	}

	// Step 4: Backlog > 20 orphans continues on next start without waiting 24h.
	tBacklog := t8d.Add(25 * time.Hour)
	for i := range 23 {
		seedOrphanWorktreeState(t, rr, fmt.Sprintf("backlog%02d", i), "sess_20261201_01", protocol.SessionStatusApproved, base)
	}
	beforeStamp, ok := readGCState(t, rr)
	if !ok {
		t.Fatal("expected gc_state.json present")
	}
	if c, _, _, _ := runStartWithStderr(t, f, f.RepoDir, approvedOrch(), tBacklog); c != protocol.ExitApproved {
		t.Fatalf("backlog start 1 exit=%d", c)
	}
	afterStamp1, _ := readGCState(t, rr)
	if !afterStamp1.Equal(beforeStamp) {
		t.Fatalf("expected gc_state timestamp unchanged when untried orphans remain: got %v want %v", afterStamp1, beforeStamp)
	}
	remaining := 0
	for k := range listWorktreeDirNames(t, rr) {
		if strings.HasPrefix(k, "backlog") {
			remaining++
		}
	}
	if remaining != 3 {
		t.Fatalf("expected 3 backlog orphans remaining after 20-cap, got %d", remaining)
	}
	// Run again only 1 minute later (no 24h wait) -> clears remaining 3 and advances gc_state.json.
	tBacklog2 := tBacklog.Add(time.Minute)
	if c, _, _, _ := runStartWithStderr(t, f, f.RepoDir, approvedOrch(), tBacklog2); c != protocol.ExitApproved {
		t.Fatalf("backlog start 2 exit=%d", c)
	}
	for k := range listWorktreeDirNames(t, rr) {
		if strings.HasPrefix(k, "backlog") {
			t.Fatalf("expected all backlog orphans cleared, found %s", k)
		}
	}
	afterStamp2, _ := readGCState(t, rr)
	if !afterStamp2.Equal(tBacklog2) {
		t.Fatalf("expected gc_state timestamp advanced to %v, got %v", tBacklog2, afterStamp2)
	}

	// Step 5: Partial delete failure still advances gc_state.json once all qualified orphans are tried.
	verifyPartialOrphanDeleteAdvancesGCState(t, f, rr, base, tBacklog2)
}

func verifyPartialOrphanDeleteAdvancesGCState(t *testing.T, f *testutil.RepoFixture, rr *statefs.RepoRoot, base, tBacklog2 time.Time) {
	t.Helper()
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		return
	}
	tFail := tBacklog2.Add(25 * time.Hour)
	failWT := "failorphan"
	seedOrphanWorktreeState(t, rr, failWT, "sess_20261201_01", protocol.SessionStatusApproved, base)
	// On POSIX rename moves the directory entry inside worktrees/, and RemoveAll fails on its 0o500 child.
	childAbs := filepath.Join(rr.Layout().RepoStateDir, "worktrees", failWT, "sessions", "sess_20261201_01")
	if err := os.Chmod(childAbs, 0o500); err != nil { //nolint:gosec // test chmod injects delete failure on temp dir
		t.Fatalf("chmod childAbs: %v", err)
	}
	t.Cleanup(func() {
		wtRootAbs := filepath.Join(rr.Layout().RepoStateDir, "worktrees")
		entries, _ := os.ReadDir(wtRootAbs)
		for _, entry := range entries {
			if entry.Name() == failWT || strings.HasPrefix(entry.Name(), ".trash-"+failWT+"-") {
				_ = os.Chmod(filepath.Join(wtRootAbs, entry.Name(), "sessions", "sess_20261201_01"), 0o700) //nolint:gosec // restore temp dir permissions in cleanup
			}
		}
	})

	if c, _, _, stderrFail := runStartWithStderr(t, f, f.RepoDir, approvedOrch(), tFail); c != protocol.ExitApproved {
		t.Fatalf("partial fail start exit=%d stderr=%q", c, stderrFail)
	} else if strings.Count(stderrFail, "\n") != 1 {
		t.Fatalf("expected 1-line stderr diag on partial orphan failure, got %q", stderrFail)
	}
	afterStamp3, _ := readGCState(t, rr)
	if !afterStamp3.Equal(tFail) {
		t.Fatalf("expected gc_state timestamp to advance to %v despite partial failure, got %v", tFail, afterStamp3)
	}
}

func TestRetentionLiveSiblingLockAndBestEffortErrorIsolation(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteConfig("session:\n  max_kept_sessions: 1\n  max_sessions_bytes: 0\n  orphan_worktree_grace: 168h\n")
	f.WriteFile("app.go", []byte("package app\nfunc main() {}\n"))
	// Create live sibling worktree and hold its workspace.lock exclusively.
	wtLive := filepath.Join(t.TempDir(), "wt-sibling")
	f.RunGit("worktree", "add", "-b", "sibling", wtLive)
	snap := f.SnapshotRealGitState()
	siblingLayout, err := statefs.ResolveLayout(t.Context(), f.CRHome, wtLive)
	if err != nil {
		t.Fatalf("ResolveLayout sibling: %v", err)
	}
	siblingRR, err := statefs.OpenRepoRoot(siblingLayout)
	if err != nil {
		t.Fatalf("OpenRepoRoot sibling: %v", err)
	}
	t.Cleanup(func() { _ = siblingRR.Close() })
	sibLock, err := session.AcquireLock(siblingRR)
	if err != nil {
		t.Fatalf("AcquireLock sibling: %v", err)
	}
	t.Cleanup(func() { _ = sibLock.Release() })

	// Seed an overdue expired session in main worktree whose non-empty subdir is read-only.
	mainRR := f.OpenRepoRoot()
	oldTime := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	seedSessionForRetention(t, mainRR, "sess_20261201_01", protocol.SessionStatusApproved, protocol.ExitApproved, oldTime, 128)
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		oldDirAbs := filepath.Join(mainRR.Layout().RepoStateDir, filepath.FromSlash(session.Rel(mainRR, "sess_20261201_01")))
		if err := os.Chmod(oldDirAbs, 0o500); err != nil { //nolint:gosec // test chmod injects delete failure on temp dir
			t.Fatalf("chmod oldDirAbs: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(oldDirAbs, 0o700) }) //nolint:gosec // restore temp dir permissions in cleanup
	}

	// Run main start with overdue clock while sibling holds workspace.lock.
	now := oldTime.Add(10 * 24 * time.Hour)
	code, env, stdoutText, stderrText := runStartWithStderr(t, f, f.RepoDir, activeOrch(), now)
	if code != protocol.ExitChangesRequested {
		t.Fatalf("expected exit 10 unchanged, got %d (stdout=%s stderr=%s)", code, stdoutText, stderrText)
	}
	// Stdout must be a single valid JSON envelope with zero retention warnings.
	dec := json.NewDecoder(strings.NewReader(stdoutText))
	var firstObj protocol.SessionEnvelope
	if err := dec.Decode(&firstObj); err != nil {
		t.Fatalf("decode first JSON object: %v (stdout=%s)", err, stdoutText)
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		t.Fatalf("expected single JSON object on stdout, got trailing=%v err=%v", trailing, err)
	}
	if len(env.Warnings) != 0 {
		t.Fatalf("expected clean warnings with no retention pollution, got %+v", env.Warnings)
	}
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		if strings.Count(stderrText, "\n") != 1 {
			t.Fatalf("expected single-line stderr diagnostic on chmod failure, got %q", stderrText)
		}
	}
	// Sibling worktree state dir untouched.
	if !listWorktreeDirNames(t, mainRR)[siblingLayout.WorktreeKey] {
		t.Fatal("live locked sibling worktree was disturbed")
	}
	// Reviewed repository workspace strictly untouched.
	f.AssertWorkspaceUntouched(snap)
}
