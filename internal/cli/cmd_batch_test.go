package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/session"
	"github.com/hryang/code-review/internal/testutil"
)

func TestBatchCLIFlagsAndResolveBranches(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("pkg/a/a.go", []byte("package a\nvar A = 1\n"))
	f.CommitAll("base")

	// Mutual exclusion: --batch --no-batch exits 1.
	var stdout, stderr bytes.Buffer
	code := Execute(t.Context(), []string{"start", "--batch", "--no-batch", "--json"}, nil, &stdout, &stderr, Dependencies{
		WorkDir:      f.RepoDir,
		HomeDir:      f.HomeDir,
		CRHome:       f.CRHome,
		Orchestrator: &fakeOrchestrator{},
	})
	if code != protocol.ExitRuntimeError || !strings.Contains(stderr.String(), "mutually exclusive") {
		t.Fatalf("expected exit 1 mutual exclusion, got code=%d stderr=%s", code, stderr.String())
	}

	// Corrupt batch_coverage.json must NOT leak into --no-batch warnings (F-047).
	rr := f.OpenRepoRoot()
	defer func() { _ = rr.Close() }()
	if err := rr.WriteFileAtomic(rr.WorktreeRel(session.CoverageFileName), []byte("{corrupt"), 0o600); err != nil {
		t.Fatalf("write corrupt coverage: %v", err)
	}
	f.WriteFile("pkg/a/a.go", []byte("package a\nvar A = 2\n"))

	stdout.Reset()
	stderr.Reset()
	code = Execute(t.Context(), []string{"start", "--no-batch", "--json"}, nil, &stdout, &stderr, Dependencies{
		WorkDir:      f.RepoDir,
		HomeDir:      f.HomeDir,
		CRHome:       f.CRHome,
		Orchestrator: &fakeOrchestrator{},
	})
	if code != protocol.ExitApproved {
		t.Fatalf("--no-batch start failed: code=%d stderr=%s", code, stderr.String())
	}
	var env protocol.SessionEnvelope
	if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
		t.Fatalf("decode envelope: %v", err)
	}
	for _, w := range env.Warnings {
		if w.Code == protocol.WarningCorruptBatchCoverage {
			t.Fatalf("--no-batch must not emit corrupt_batch_coverage warning: %+v", env.Warnings)
		}
	}
	if env.Batch != nil {
		t.Fatalf("--no-batch must not enable batch envelope: %+v", env.Batch)
	}

	// --batch-reset on empty diff still resets stale batch_coverage.json (F-048).
	f.WriteFile("pkg/a/a.go", []byte("package a\nvar A = 1\n"))
	stale := session.EmptyBatchCoverage(time.Now())
	stale.HolisticFinalDone = true
	if err := session.SaveBatchCoverage(rr, &stale, time.Now()); err != nil {
		t.Fatalf("save stale coverage: %v", err)
	}
	stdout.Reset()
	stderr.Reset()
	code = Execute(t.Context(), []string{"start", "--batch-reset", "--json"}, nil, &stdout, &stderr, Dependencies{
		WorkDir:      f.RepoDir,
		HomeDir:      f.HomeDir,
		CRHome:       f.CRHome,
		Orchestrator: &fakeOrchestrator{},
	})
	if code != protocol.ExitApproved {
		t.Fatalf("--batch-reset empty diff exit=%d stderr=%s", code, stderr.String())
	}
	reloaded, warns := session.LoadBatchCoverage(rr, time.Now())
	if len(warns) != 0 || reloaded.HolisticFinalDone {
		t.Fatalf("expected reset coverage on empty diff, got done=%v warns=%+v", reloaded.HolisticFinalDone, warns)
	}

	// --batch enables batch mode even for 1-file diff.
	f.WriteFile("pkg/a/a.go", []byte("package a\nvar A = 3\n"))
	stdout.Reset()
	stderr.Reset()
	code = Execute(t.Context(), []string{"start", "--batch", "--json"}, nil, &stdout, &stderr, Dependencies{
		WorkDir:      f.RepoDir,
		HomeDir:      f.HomeDir,
		CRHome:       f.CRHome,
		Orchestrator: &fakeOrchestrator{},
	})
	if code != protocol.ExitApproved {
		t.Fatalf("--batch start failed: code=%d stderr=%s", code, stderr.String())
	}
	env = protocol.SessionEnvelope{}
	if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
		t.Fatalf("decode batch envelope: %v", err)
	}
	if env.Batch == nil || !env.Batch.HolisticFinalDone || env.Batch.Phase != protocol.BatchPhaseComplete {
		t.Fatalf("expected complete batch envelope for --batch, got %+v", env.Batch)
	}

	// Intermediate package_batch cr resolve advances batch_files and returns ACTIVE / exit 10 / pending_advance: true.
	fRes := testutil.NewRepoFixture(t)
	fRes.WriteConfig("session:\n  batch_max_files: 1\n  batch_max_lines: 500\n  stalled_fix_limit: 1\n")
	fRes.WriteFile("pkg/a/a.go", []byte("package a\nvar A = 1\n"))
	fRes.WriteFile("pkg/b/b.go", []byte("package b\nvar B = 1\n"))
	fRes.CommitAll("base")
	fRes.WriteFile("pkg/a/a.go", []byte("package a\nvar A = 2 // edit\n"))
	fRes.WriteFile("pkg/b/b.go", []byte("package b\nvar B = 2 // edit\n"))

	blockOnce := &resolveBatchOrch{}
	stdout.Reset()
	stderr.Reset()
	code = Execute(t.Context(), []string{"start", "--json"}, nil, &stdout, &stderr, Dependencies{
		WorkDir: fRes.RepoDir, HomeDir: fRes.HomeDir, CRHome: fRes.CRHome, Orchestrator: blockOnce,
	})
	if code != protocol.ExitChangesRequested {
		t.Fatalf("expected exit 10 from batch 1, got %d stderr=%s", code, stderr.String())
	}
	var bEnv protocol.SessionEnvelope
	if err := json.Unmarshal(stdout.Bytes(), &bEnv); err != nil {
		t.Fatalf("decode bEnv: %v", err)
	}
	replyIn := `{"responses":[{"finding_id":"F-001","action":"fix","summary":"try"}]}`
	stdout.Reset()
	stderr.Reset()
	code = Execute(t.Context(), []string{"reply", bEnv.SessionID, "--input", "-", "--json"}, strings.NewReader(replyIn), &stdout, &stderr, Dependencies{
		WorkDir: fRes.RepoDir, HomeDir: fRes.HomeDir, CRHome: fRes.CRHome, Orchestrator: blockOnce,
	})
	if code != protocol.ExitEscalated {
		t.Fatalf("expected exit 20 escalated, got %d stderr=%s", code, stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	code = Execute(t.Context(), []string{"resolve", bEnv.SessionID, "--finding", "F-001", "--action", "exempt", "--note", "ok", "--json"}, nil, &stdout, &stderr, Dependencies{
		WorkDir: fRes.RepoDir, HomeDir: fRes.HomeDir, CRHome: fRes.CRHome,
	})
	if code != protocol.ExitChangesRequested {
		t.Fatalf("intermediate package_batch resolve expected exit 10, got %d stderr=%s", code, stderr.String())
	}
	var resEnv protocol.SessionEnvelope
	if err := json.Unmarshal(stdout.Bytes(), &resEnv); err != nil {
		t.Fatalf("decode resEnv: %v", err)
	}
	if resEnv.Batch == nil || !resEnv.Batch.PendingAdvance || resEnv.SessionStatus != protocol.SessionStatusActive {
		t.Fatalf("expected ACTIVE pending_advance=true, got %+v", resEnv)
	}
	stdout.Reset()
	stderr.Reset()
	code = Execute(t.Context(), []string{"reply", bEnv.SessionID, "--input", "-", "--json"}, strings.NewReader(`{"responses":[]}`), &stdout, &stderr, Dependencies{
		WorkDir: fRes.RepoDir, HomeDir: fRes.HomeDir, CRHome: fRes.CRHome, Orchestrator: &fakeOrchestrator{},
	})
	if code != protocol.ExitApproved {
		t.Fatalf("expected final exit 0, got %d stderr=%s", code, stderr.String())
	}
	// Verify --batch-reset on non-empty diff below batch threshold still persists reset (F-059).
	fSmall := testutil.NewRepoFixture(t)
	fSmall.WriteFile("pkg/s/s.go", []byte("package s\nvar S = 1\n"))
	fSmall.CommitAll("base")
	fSmall.WriteFile("pkg/s/s.go", []byte("package s\nvar S = 2 // small\n"))
	sRR := fSmall.OpenRepoRoot()
	defer func() { _ = sRR.Close() }()
	sStale := session.EmptyBatchCoverage(time.Now())
	sStale.HolisticFinalDone = true
	if err := session.SaveBatchCoverage(sRR, &sStale, time.Now()); err != nil {
		t.Fatalf("save small stale coverage: %v", err)
	}
	stdout.Reset()
	stderr.Reset()
	code = Execute(t.Context(), []string{"start", "--batch-reset", "--json"}, nil, &stdout, &stderr, Dependencies{
		WorkDir: fSmall.RepoDir, HomeDir: fSmall.HomeDir, CRHome: fSmall.CRHome, Orchestrator: &fakeOrchestrator{},
	})
	if code != protocol.ExitApproved {
		t.Fatalf("small --batch-reset start failed: code=%d stderr=%s", code, stderr.String())
	}
	sAfter, sWarns := session.LoadBatchCoverage(sRR, time.Now())
	if len(sWarns) != 0 || sAfter.HolisticFinalDone {
		t.Fatalf("expected --batch-reset persisted on small non-empty diff, got done=%v warns=%+v", sAfter.HolisticFinalDone, sWarns)
	}
}

type resolveBatchOrch struct {
	round1 int
}

func (o *resolveBatchOrch) StartRound1(_ context.Context, _ protocol.Round1Request) (protocol.Round1Result, error) { //nolint:gocritic // matches interface
	o.round1++
	if o.round1 == 1 {
		return protocol.Round1Result{
			Output: protocol.LeadRound1Output{
				NewFindings: []protocol.LeadNewFinding{{
					Lenses: []string{"correctness"}, Severity: protocol.SeverityBlocking, File: "pkg/a/a.go", Title: "b1 issue",
				}},
			},
		}, nil
	}
	return protocol.Round1Result{}, nil
}

func (*resolveBatchOrch) ReplyRound(_ context.Context, _ protocol.ReplyRoundRequest) (protocol.ReplyRoundResult, error) { //nolint:gocritic // matches interface
	return protocol.ReplyRoundResult{
		Output: protocol.LeadRound2Output{
			FindingUpdates: []protocol.LeadFindingUpdate{{FindingID: "F-001", NextStatus: protocol.FindingStatusOpen}},
		},
	}, nil
}
