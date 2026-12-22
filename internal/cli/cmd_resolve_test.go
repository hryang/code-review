package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/hryang/code-review/internal/memory"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/session"
	"github.com/hryang/code-review/internal/telemetry"
	"github.com/hryang/code-review/internal/testutil"
)

func seedEscalatedSession(
	t *testing.T,
	repoDir, sessionID string,
	status protocol.SessionStatus,
	findings []protocol.Finding,
	suppressed []protocol.SuppressedFinding,
) {
	t.Helper()
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	reason := "stall breaker triggered"
	var escReason *string
	exitCode := protocol.ExitChangesRequested
	switch status {
	case protocol.SessionStatusEscalated:
		escReason = &reason
		exitCode = protocol.ExitEscalated
	case protocol.SessionStatusApproved:
		exitCode = protocol.ExitApproved
	case protocol.SessionStatusActive, protocol.SessionStatusAborted:
	}

	state := &session.State{
		SchemaVersion:         protocol.SchemaVersion,
		SessionID:             sessionID,
		SessionStatus:         status,
		ExitCode:              exitCode,
		Round:                 2,
		BaseRef:               "HEAD",
		BaseTreeSHA:           strings.Repeat("a", 40),
		TreeSHA:               strings.Repeat("b", 40),
		RoundTreeSHAs:         []string{strings.Repeat("a", 40), strings.Repeat("b", 40)},
		ResolvedSpecPath:      "docs/spec.md",
		EscalationReason:      escReason,
		Findings:              findings,
		SuppressedByPrecedent: suppressed,
		NextFindingSeq:        len(findings) + 1,
		CreatedAt:             now.Add(-2 * time.Minute),
		UpdatedAt:             now,
	}
	if err := session.Save(repoDir, state); err != nil {
		t.Fatalf("save session %s: %v", sessionID, err)
	}
}

func TestResolveRejectsNonEscalatedSession(t *testing.T) {
	ctx := t.Context()
	f := testutil.NewRepoFixture(t)
	deps := Dependencies{WorkDir: f.RepoDir, HomeDir: f.HomeDir}

	seedEscalatedSession(t, f.RepoDir, "sess_20261222_01", protocol.SessionStatusActive, []protocol.Finding{
		{
			ID:       "F-001",
			Severity: protocol.SeverityBlocking,
			Status:   protocol.FindingStatusOpen,
			Lenses:   []string{"correctness"},
			File:     "pkg/app.go",
			Title:    "Open issue",
		},
	}, nil)

	var stdout, stderr bytes.Buffer
	code := Execute(ctx, []string{"resolve", "sess_20261222_01", "--action", "uphold"}, nil, &stdout, &stderr, deps)
	if code != protocol.ExitRuntimeError {
		t.Fatalf("exit = %d, want %d (stdout=%s stderr=%s)", code, protocol.ExitRuntimeError, stdout.String(), stderr.String())
	}
	if !strings.Contains(stderr.String(), "ACTIVE") {
		t.Errorf("stderr = %q, want mention of current status ACTIVE", stderr.String())
	}

	seedEscalatedSession(t, f.RepoDir, "sess_20261222_02", protocol.SessionStatusApproved, nil, nil)
	stdout.Reset()
	stderr.Reset()
	code = Execute(ctx, []string{"resolve", "sess_20261222_02", "--action", "exempt"}, nil, &stdout, &stderr, deps)
	if code != protocol.ExitRuntimeError {
		t.Fatalf("approved resolve exit = %d, want %d", code, protocol.ExitRuntimeError)
	}
	if !strings.Contains(stderr.String(), "APPROVED") {
		t.Errorf("stderr = %q, want mention of current status APPROVED", stderr.String())
	}
}

func TestResolveUpholdResetsStallAndReplyConverges(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("app.txt", []byte("line 1\nline 2\nline 3\n"))
	realState := f.SnapshotRealGitState()

	tick := time.Date(2026, 12, 22, 13, 0, 0, 0, time.UTC)
	now := func() time.Time {
		tick = tick.Add(time.Second)
		return tick
	}

	orch := &scriptedReplyOrchestrator{
		round1Res: protocol.Round1Result{
			ResolvedSpecPath: "docs/spec.md",
			Output: protocol.LeadRound1Output{
				NewFindings: []protocol.LeadNewFinding{
					{
						Severity:             protocol.SeverityBlocking,
						Lenses:               []string{"correctness"},
						File:                 "app.txt",
						StartLine:            1,
						EndLine:              1,
						Title:                "Guard shared map",
						RequiresVerification: true,
					},
				},
			},
		},
		replyFn: func(req protocol.ReplyRoundRequest) (protocol.ReplyRoundResult, error) {
			if req.Round == 2 {
				return protocol.ReplyRoundResult{
					Output: protocol.LeadRound2Output{
						FindingUpdates: []protocol.LeadFindingUpdate{
							{FindingID: "F-001", NextStatus: protocol.FindingStatusOpen, ReviewerNote: "rebuttal lacks proof"},
						},
					},
				}, nil
			}
			return protocol.ReplyRoundResult{
				Output: protocol.LeadRound2Output{
					FindingUpdates: []protocol.LeadFindingUpdate{
						{FindingID: "F-001", NextStatus: protocol.FindingStatusFixed, ReviewerNote: "mutex added and verified"},
					},
				},
			}, nil
		},
	}

	code, startEnv := mustStartJSON(t, f, orch, now)
	if code != protocol.ExitChangesRequested {
		t.Fatalf("start exit = %d, want %d", code, protocol.ExitChangesRequested)
	}

	// Drive session into ESCALATED via repeated rejected rebuttal (rebuttal_reject_limit=2).
	rebutPayload := &protocol.ReplyPayload{
		Responses: []protocol.FindingResponse{
			{FindingID: "F-001", Action: protocol.ReplyActionRebut, Summary: "Not needed", EvidenceRefs: []string{"app.txt:1"}},
		},
	}
	code, _, stderrText := mustReplyJSON(t, f, orch, now, []string{startEnv.SessionID}, rebutPayload, true)
	if code != protocol.ExitChangesRequested {
		t.Fatalf("reply1 exit = %d, want %d (stderr=%s)", code, protocol.ExitChangesRequested, stderrText)
	}
	// Mark escalated via second rejected rebuttal or escalate action.
	f.WriteFile("app.txt", []byte("line 1\nline 2 updated\nline 3\n"))
	code, escEnv, stderrText := mustReplyJSON(t, f, orch, now, []string{startEnv.SessionID}, &protocol.ReplyPayload{
		Responses: []protocol.FindingResponse{
			{FindingID: "F-001", Action: protocol.ReplyActionEscalate, Summary: "Need human ruling"},
		},
	}, true)
	if code != protocol.ExitEscalated || escEnv.SessionStatus != protocol.SessionStatusEscalated {
		t.Fatalf("escalate exit=%d status=%s stderr=%s", code, escEnv.SessionStatus, stderrText)
	}

	// Bump stalled_fix_count directly to verify uphold resets both counters.
	st, err := session.Load(f.RepoDir, startEnv.SessionID)
	if err != nil {
		t.Fatalf("load session: %v", err)
	}
	st.Findings[0].StalledFixCount = 3
	st.Findings[0].RebuttalRejectCount = 2
	if err := session.Save(f.RepoDir, st); err != nil {
		t.Fatalf("save session: %v", err)
	}

	// Run cr resolve with --action uphold (flags before session-id to test ordering).
	var stdout, stderr bytes.Buffer
	code = Execute(t.Context(), []string{
		"resolve",
		"--action", "uphold",
		"--note", "Add sync.RWMutex around map writes",
		"--json",
		startEnv.SessionID,
	}, nil, &stdout, &stderr, Dependencies{WorkDir: f.RepoDir, HomeDir: f.HomeDir, Now: now})
	if code != protocol.ExitChangesRequested {
		t.Fatalf("resolve uphold exit = %d, want %d (stderr=%s)", code, protocol.ExitChangesRequested, stderr.String())
	}

	var resEnv resolveJSONEnvelope
	if err := json.Unmarshal(stdout.Bytes(), &resEnv); err != nil {
		t.Fatalf("unmarshal resolve JSON: %v\nraw=%s", err, stdout.String())
	}
	if resEnv.SessionStatus != protocol.SessionStatusActive {
		t.Errorf("session_status = %s, want ACTIVE", resEnv.SessionStatus)
	}
	if resEnv.EscalationReason != nil {
		t.Errorf("escalation_reason = %v, want nil", *resEnv.EscalationReason)
	}
	gotF := resEnv.Findings[0]
	if gotF.Status != protocol.FindingStatusOpen {
		t.Errorf("finding status = %s, want open", gotF.Status)
	}
	if gotF.RebuttalRejectCount != 0 || gotF.StalledFixCount != 0 {
		t.Errorf("stall counters = (rebut=%d, stalled=%d), want (0, 0)", gotF.RebuttalRejectCount, gotF.StalledFixCount)
	}
	if gotF.HumanGuidance == nil || *gotF.HumanGuidance != "Add sync.RWMutex around map writes" {
		t.Errorf("human_guidance = %v, want ruling note", gotF.HumanGuidance)
	}

	// Subsequent cr reply converges cleanly to APPROVED.
	f.WriteFile("app.txt", []byte("line 1 fixed\nline 2 updated\nline 3\n"))
	fixPayload := &protocol.ReplyPayload{
		Responses: []protocol.FindingResponse{fixedFix("F-001")},
	}
	code, finalEnv, stderrText := mustReplyJSON(t, f, orch, now, []string{startEnv.SessionID}, fixPayload, true)
	if code != protocol.ExitApproved || finalEnv.SessionStatus != protocol.SessionStatusApproved {
		t.Fatalf("final reply exit=%d status=%s stderr=%s", code, finalEnv.SessionStatus, stderrText)
	}

	outcomes := readTelemetryOutcomes(t, f.RepoDir)
	if len(outcomes) != 1 || outcomes[0].FinalStatus != protocol.SessionStatusApproved {
		t.Fatalf("unexpected outcomes: %+v", outcomes)
	}
	if len(outcomes[0].Findings) != 1 || outcomes[0].Findings[0].Resolution != telemetry.ResolutionUpheldThenFixed {
		t.Errorf("finding resolution = %+v, want upheld_then_fixed", outcomes[0].Findings)
	}

	f.AssertWorkspaceUntouched(realState)
}

func TestResolveOverruleWithOptionalDraft(t *testing.T) {
	ctx := t.Context()
	f := testutil.NewRepoFixture(t)
	f.WriteFile("src/api/handler.go", []byte("package api\n"))
	f.CommitAll("add handler")
	deps := Dependencies{WorkDir: f.RepoDir, HomeDir: f.HomeDir}

	// Overrule without --draft-precedent should NOT draft any candidate.
	seedEscalatedSession(t, f.RepoDir, "sess_20261222_01", protocol.SessionStatusEscalated, []protocol.Finding{
		{
			ID:       "F-001",
			Severity: protocol.SeverityBlocking,
			Status:   protocol.FindingStatusEscalated,
			Lenses:   []string{"standards"},
			File:     "src/api/handler.go",
			Title:    "One-off false positive",
		},
	}, nil)

	var stdout, stderr bytes.Buffer
	code := Execute(ctx, []string{"resolve", "sess_20261222_01", "--action", "overrule", "--note", "False positive", "--json"}, nil, &stdout, &stderr, deps)
	if code != protocol.ExitApproved {
		t.Fatalf("overrule exit = %d, stderr=%s", code, stderr.String())
	}
	cands, err := memory.LoadCandidates(f.RepoDir)
	if err != nil {
		t.Fatalf("LoadCandidates: %v", err)
	}
	if len(cands) != 0 {
		t.Fatalf("expected 0 candidates without --draft-precedent, got %+v", cands)
	}

	// Overrule WITH --draft-precedent drafts a candidate.
	seedEscalatedSession(t, f.RepoDir, "sess_20261222_02", protocol.SessionStatusEscalated, []protocol.Finding{
		{
			ID:       "F-002",
			Severity: protocol.SeverityBlocking,
			Status:   protocol.FindingStatusEscalated,
			Lenses:   []string{"standards"},
			File:     "src/api/handler.go",
			Title:    "Recurring style false positive",
		},
	}, nil)

	stdout.Reset()
	stderr.Reset()
	code = Execute(ctx, []string{
		"resolve", "sess_20261222_02",
		"--action", "overrule",
		"--draft-precedent",
		"--note", "Intentional handler style",
		"--json",
	}, nil, &stdout, &stderr, deps)
	if code != protocol.ExitApproved {
		t.Fatalf("overrule --draft-precedent exit = %d, stderr=%s", code, stderr.String())
	}
	var env resolveJSONEnvelope
	if err = json.Unmarshal(stdout.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal resolve JSON: %v", err)
	}
	if len(env.CandidatePrecedents) != 1 {
		t.Fatalf("expected 1 candidate precedent, got %+v", env.CandidatePrecedents)
	}
	cands, err = memory.LoadCandidates(f.RepoDir)
	if err != nil {
		t.Fatalf("LoadCandidates: %v", err)
	}
	if len(cands) != 1 || cands[0].Kind != protocol.PrecedentKindExemption || !reflect.DeepEqual(cands[0].Scope, []string{"src/api/**"}) {
		t.Fatalf("unexpected drafted candidate: %+v", cands)
	}
}

func TestResolveExemptAutoDraftsAcceptsAndKeepsGitClean(t *testing.T) {
	ctx := t.Context()
	f := testutil.NewRepoFixture(t)
	f.WriteFile("src/hot-path/batch.go", []byte("package hotpath\n"))
	f.CommitAll("add hot path package")
	now := func() time.Time { return time.Date(2026, 12, 22, 14, 0, 0, 0, time.UTC) }
	deps := Dependencies{WorkDir: f.RepoDir, HomeDir: f.HomeDir, Now: now}

	seedEscalatedSession(t, f.RepoDir, "sess_20261222_01", protocol.SessionStatusEscalated, []protocol.Finding{
		{
			ID:            "F-001",
			Severity:      protocol.SeverityBlocking,
			Status:        protocol.FindingStatusEscalated,
			Lenses:        []string{"standards"},
			File:          "src/hot-path/batch.go",
			StartLine:     1,
			EndLine:       1,
			Title:         "Raw parameterized SQL",
			Summary:       "Hot path uses manual SQL for batch throughput.",
			RuleOrSpecRef: "CODING_STANDARDS.md#sql",
		},
	}, []protocol.SuppressedFinding{
		{PrecedentID: "existing-rule", Lens: "standards", Reason: "matched"},
	})

	// Omit <session-id> to verify LoadLatest works.
	var stdout, stderr bytes.Buffer
	code := Execute(ctx, []string{
		"resolve",
		"--action", "exempt",
		"--note", "Hot path allows parameterized native SQL",
		"--json",
	}, nil, &stdout, &stderr, deps)
	if code != protocol.ExitApproved {
		t.Fatalf("resolve exempt exit = %d, want %d (stderr=%s)", code, protocol.ExitApproved, stderr.String())
	}

	var env resolveJSONEnvelope
	if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal resolve JSON: %v", err)
	}
	if env.SessionStatus != protocol.SessionStatusApproved {
		t.Errorf("session_status = %s, want APPROVED", env.SessionStatus)
	}
	if env.Findings[0].Status != protocol.FindingStatusExempted {
		t.Errorf("finding status = %s, want exempted", env.Findings[0].Status)
	}
	if len(env.CandidatePrecedents) != 1 {
		t.Fatalf("expected 1 candidate precedent, got %+v", env.CandidatePrecedents)
	}
	cand := env.CandidatePrecedents[0]
	wantID := "esc-sess-20261222-01-f-001"
	if cand.ID != wantID {
		t.Errorf("candidate id = %q, want %q", cand.ID, wantID)
	}
	if cand.Kind != protocol.PrecedentKindExemption {
		t.Errorf("candidate kind = %q, want exemption", cand.Kind)
	}
	if !reflect.DeepEqual(cand.Scope, []string{"src/hot-path/**"}) {
		t.Errorf("candidate scope = %v, want [src/hot-path/**]", cand.Scope)
	}
	if cand.Source != "escalation:sess_20261222_01" {
		t.Errorf("candidate source = %q, want escalation:sess_20261222_01", cand.Source)
	}

	// Verify round_lifecycle (phase: resolve) and outcomes.jsonl were recorded.
	events := readTelemetryEvents(t, f.RepoDir)
	foundResolvePhase := false
	for i := range events {
		if events[i].EventType == telemetry.EventTypeRoundLifecycle &&
			events[i].RoundLifecycle != nil &&
			events[i].RoundLifecycle.Phase == telemetry.PhaseResolve {
			foundResolvePhase = true
		}
	}
	if !foundResolvePhase {
		t.Errorf("expected round_lifecycle event with phase=resolve, got %+v", events)
	}

	outcomes := readTelemetryOutcomes(t, f.RepoDir)
	if len(outcomes) != 1 || outcomes[0].Findings[0].Resolution != telemetry.ResolutionExempted {
		t.Fatalf("unexpected outcomes: %+v", outcomes)
	}
	if outcomes[0].PrecedentHits["existing-rule"] != 1 {
		t.Errorf("precedent_hits = %+v, want existing-rule:1", outcomes[0].PrecedentHits)
	}

	// Promote the drafted candidate via cr precedent accept.
	stdout.Reset()
	stderr.Reset()
	code = Execute(ctx, []string{"precedent", "accept", wantID}, nil, &stdout, &stderr, deps)
	if code != protocol.ExitApproved {
		t.Fatalf("precedent accept exit = %d, stderr=%s", code, stderr.String())
	}

	// Verify git hygiene: only the accepted precedent (and .review/.gitignore) is untracked;
	// sessions, candidates, and stats are ignored.
	untracked := f.RunGit("ls-files", "--others", "--exclude-standard")
	for _, forbidden := range []string{"sessions", "candidates", "stats", "outcomes.jsonl", "events.jsonl"} {
		if strings.Contains(untracked, forbidden) {
			t.Errorf("git untracked leaked %q:\n%s", forbidden, untracked)
		}
	}
	if !strings.Contains(untracked, ".review/precedents/"+wantID+".md") {
		t.Errorf("expected accepted precedent in git untracked:\n%s", untracked)
	}
	gitStatus := f.RunGit("status", "--porcelain")
	for _, forbidden := range []string{"sessions", "candidates", "stats"} {
		if strings.Contains(gitStatus, forbidden) {
			t.Errorf("git status leaked %q:\n%s", forbidden, gitStatus)
		}
	}
}

func TestResolveRepoWideScopeEmitsPromotionHint(t *testing.T) {
	ctx := t.Context()
	f := testutil.NewRepoFixture(t)
	deps := Dependencies{WorkDir: f.RepoDir, HomeDir: f.HomeDir}

	seedEscalatedSession(t, f.RepoDir, "sess_20261222_01", protocol.SessionStatusEscalated, []protocol.Finding{
		{
			ID:       "F-001",
			Severity: protocol.SeverityBlocking,
			Status:   protocol.FindingStatusEscalated,
			Lenses:   []string{"standards"},
			File:     "README.md",
			Title:    "Global doc rule",
		},
	}, nil)

	var stdout, stderr bytes.Buffer
	code := Execute(ctx, []string{
		"resolve", "sess_20261222_01",
		"--action", "exempt",
		"--scope", "**",
		"--note", "Applies repo-wide",
	}, nil, &stdout, &stderr, deps)
	if code != protocol.ExitApproved {
		t.Fatalf("resolve repo-wide text exit = %d, stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "CODING_STANDARDS.md") || !strings.Contains(stdout.String(), "GLOSSARY.md") {
		t.Errorf("expected promotion hint in text output:\n%s", stdout.String())
	}

	// JSON mode also includes promotion_hints.
	seedEscalatedSession(t, f.RepoDir, "sess_20261222_02", protocol.SessionStatusEscalated, []protocol.Finding{
		{
			ID:       "F-001",
			Severity: protocol.SeverityBlocking,
			Status:   protocol.FindingStatusEscalated,
			Lenses:   []string{"standards"},
			File:     "README.md",
			Title:    "Global doc rule",
		},
	}, nil)
	stdout.Reset()
	stderr.Reset()
	code = Execute(ctx, []string{
		"resolve", "sess_20261222_02",
		"--action", "exempt",
		"--scope", "**",
		"--json",
	}, nil, &stdout, &stderr, deps)
	if code != protocol.ExitApproved {
		t.Fatalf("resolve repo-wide json exit = %d, stderr=%s", code, stderr.String())
	}
	var env resolveJSONEnvelope
	if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal resolve JSON: %v", err)
	}
	if len(env.PromotionHints) != 1 {
		t.Errorf("expected 1 promotion hint in JSON, got %+v", env.PromotionHints)
	}
}

func TestResolvePartialMultiEscalatedStaysEscalated(t *testing.T) {
	ctx := t.Context()
	f := testutil.NewRepoFixture(t)
	deps := Dependencies{WorkDir: f.RepoDir, HomeDir: f.HomeDir}

	seedEscalatedSession(t, f.RepoDir, "sess_20261222_01", protocol.SessionStatusEscalated, []protocol.Finding{
		{
			ID:       "F-001",
			Severity: protocol.SeverityBlocking,
			Status:   protocol.FindingStatusEscalated,
			Lenses:   []string{"correctness"},
			File:     "pkg/a.go",
			Title:    "First escalated",
		},
		{
			ID:       "F-002",
			Severity: protocol.SeverityBlocking,
			Status:   protocol.FindingStatusEscalated,
			Lenses:   []string{"security"},
			File:     "pkg/b.go",
			Title:    "Second escalated",
		},
	}, nil)

	// Omitting --finding with >1 escalated findings must fail in non-interactive mode.
	var stdout, stderr bytes.Buffer
	code := Execute(ctx, []string{"resolve", "sess_20261222_01", "--action", "overrule"}, nil, &stdout, &stderr, deps)
	if code != protocol.ExitRuntimeError {
		t.Fatalf("expected exit 1 without --finding, got %d", code)
	}
	if !strings.Contains(stderr.String(), "--finding") {
		t.Errorf("stderr = %q, want --finding hint", stderr.String())
	}

	// Resolving F-001 only must keep session ESCALATED (exit 20).
	stdout.Reset()
	stderr.Reset()
	code = Execute(ctx, []string{"resolve", "sess_20261222_01", "--finding", "F-001", "--action", "overrule", "--json"}, nil, &stdout, &stderr, deps)
	if code != protocol.ExitEscalated {
		t.Fatalf("partial resolve exit = %d, want %d (stderr=%s)", code, protocol.ExitEscalated, stderr.String())
	}
	var partialEnv resolveJSONEnvelope
	if err := json.Unmarshal(stdout.Bytes(), &partialEnv); err != nil {
		t.Fatalf("unmarshal partial JSON: %v", err)
	}
	if partialEnv.SessionStatus != protocol.SessionStatusEscalated || partialEnv.Counts.BlockingEscalated != 1 {
		t.Fatalf("unexpected partial state: %+v", partialEnv)
	}

	// Resolving F-002 approves session (exit 0).
	stdout.Reset()
	stderr.Reset()
	code = Execute(ctx, []string{"resolve", "sess_20261222_01", "--finding", "F-002", "--action", "exempt", "--json"}, nil, &stdout, &stderr, deps)
	if code != protocol.ExitApproved {
		t.Fatalf("final resolve exit = %d, want %d (stderr=%s)", code, protocol.ExitApproved, stderr.String())
	}
	var doneEnv resolveJSONEnvelope
	if err := json.Unmarshal(stdout.Bytes(), &doneEnv); err != nil {
		t.Fatalf("unmarshal done JSON: %v", err)
	}
	if doneEnv.SessionStatus != protocol.SessionStatusApproved || doneEnv.Counts.BlockingEscalated != 0 {
		t.Fatalf("unexpected done state: %+v", doneEnv)
	}
}

func TestResolveInteractiveStdin(t *testing.T) {
	ctx := t.Context()
	f := testutil.NewRepoFixture(t)
	deps := Dependencies{WorkDir: f.RepoDir, HomeDir: f.HomeDir}

	seedEscalatedSession(t, f.RepoDir, "sess_20261222_01", protocol.SessionStatusEscalated, []protocol.Finding{
		{
			ID:                  "F-001",
			Severity:            protocol.SeverityBlocking,
			Status:              protocol.FindingStatusEscalated,
			Lenses:              []string{"correctness"},
			File:                "pkg/store/cache.go",
			StartLine:           10,
			EndLine:             20,
			Title:               "Race condition",
			Summary:             "Shared map access without lock.",
			Evidence:            "cache.go:12",
			RebuttalRejectCount: 2,
			StalledFixCount:     1,
		},
	}, nil)

	// Interactive uphold.
	stdin := strings.NewReader("uphold\nProtect map with RWMutex\n")
	var stdout, stderr bytes.Buffer
	code := Execute(ctx, []string{"resolve", "sess_20261222_01"}, stdin, &stdout, &stderr, deps)
	if code != protocol.ExitChangesRequested {
		t.Fatalf("interactive uphold exit = %d, want %d (stderr=%s)", code, protocol.ExitChangesRequested, stderr.String())
	}
	if !strings.Contains(stdout.String(), "Race condition") || !strings.Contains(stdout.String(), "ACTIVE") {
		t.Errorf("unexpected interactive stdout:\n%s", stdout.String())
	}

	// Interactive exempt with custom scope and --json purity (prompts go to stderr).
	seedEscalatedSession(t, f.RepoDir, "sess_20261222_02", protocol.SessionStatusEscalated, []protocol.Finding{
		{
			ID:       "F-001",
			Severity: protocol.SeverityBlocking,
			Status:   protocol.FindingStatusEscalated,
			Lenses:   []string{"standards"},
			File:     "src/legacy/foo.go",
			Title:    "Legacy pattern",
		},
	}, nil)
	stdin = strings.NewReader("exempt\nLegacy code frozen\nsrc/legacy/**,src/old/**\n")
	stdout.Reset()
	stderr.Reset()
	code = Execute(ctx, []string{"resolve", "sess_20261222_02", "--json"}, stdin, &stdout, &stderr, deps)
	if code != protocol.ExitApproved {
		t.Fatalf("interactive exempt json exit = %d, want %d (stderr=%s)", code, protocol.ExitApproved, stderr.String())
	}
	var env resolveJSONEnvelope
	if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
		t.Fatalf("interactive --json stdout must be pure JSON: %v\nraw=%s", err, stdout.String())
	}
	if !strings.Contains(stderr.String(), "Action [uphold|overrule|exempt]:") {
		t.Errorf("expected prompts on stderr in --json mode, got %q", stderr.String())
	}
	if len(env.CandidatePrecedents) != 1 || !reflect.DeepEqual(env.CandidatePrecedents[0].Scope, []string{"src/legacy/**", "src/old/**"}) {
		t.Errorf("unexpected interactive exempt candidate: %+v", env.CandidatePrecedents)
	}
}

func TestDraftCandidateFromNomination(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	cand, err := session.DraftCandidateFromNomination(f.RepoDir, protocol.LeadPrecedentNomination{
		SuggestedID:    "Hot_Path SQL!",
		Kind:           protocol.PrecedentKindExemption,
		SuggestedScope: []string{"src/hot-path/**"},
		Rationale:      "Manual SQL is required for batch latency.",
	}, "F-003", "sess_20261222_05")
	if err != nil {
		t.Fatalf("DraftCandidateFromNomination: %v", err)
	}
	if cand.ID != "hot_path-sql" {
		t.Errorf("id = %q, want hot_path-sql", cand.ID)
	}
	if cand.Source != "rebuttal:sess_20261222_05/F-003" {
		t.Errorf("source = %q, want rebuttal:sess_20261222_05/F-003", cand.Source)
	}
	candPath := filepath.Join(f.RepoDir, ".review", "candidates", cand.ID+".md")
	if _, err = os.Stat(candPath); err != nil {
		t.Fatalf("expected candidate draft file %s: %v", candPath, err)
	}

	// Empty suggested ID falls back to safe session/finding-derived ID.
	cand2, err := session.DraftCandidateFromNomination(f.RepoDir, protocol.LeadPrecedentNomination{
		SuggestedScope: []string{"pkg/auth/**"},
		Rationale:      "Keep auth error opaque.",
	}, "F-004", "sess_20261222_05")
	if err != nil {
		t.Fatalf("DraftCandidateFromNomination fallback: %v", err)
	}
	if cand2.ID != "nom-sess-20261222-05-f-004" || cand2.Kind != protocol.PrecedentKindExemption {
		t.Errorf("unexpected fallback candidate: %+v", cand2)
	}
}

func TestResolveHelpAndErrorCases(t *testing.T) {
	ctx := t.Context()
	f := testutil.NewRepoFixture(t)
	deps := Dependencies{WorkDir: f.RepoDir, HomeDir: f.HomeDir}

	seedEscalatedSession(t, f.RepoDir, "sess_20261222_01", protocol.SessionStatusEscalated, []protocol.Finding{
		{ID: "F-001", Severity: protocol.SeverityBlocking, Status: protocol.FindingStatusOpen, File: "a.go", Title: "Open"},
		{ID: "F-002", Severity: protocol.SeverityBlocking, Status: protocol.FindingStatusEscalated, File: "a.go", Title: "Escalated"},
	}, nil)

	for _, helpArgs := range [][]string{{"resolve", "--help"}, {"resolve", "-h"}, {"resolve", "help"}} {
		var stdout, stderr bytes.Buffer
		if code := Execute(ctx, helpArgs, nil, &stdout, &stderr, deps); code != protocol.ExitApproved {
			t.Errorf("%v exit = %d, want %d", helpArgs, code, protocol.ExitApproved)
		}
	}

	errCases := [][]string{
		{"resolve", "s1", "s2"},
		{"resolve", "sess_20261222_01", "--action", "bogus"},
		{"resolve", "sess_20261222_01", "--finding", "F-999", "--action", "uphold"},
		{"resolve", "sess_20261222_01", "--finding", "F-001", "--action", "uphold"},
		{"resolve", "sess_missing", "--action", "uphold"},
	}
	for _, args := range errCases {
		var stdout, stderr bytes.Buffer
		if code := Execute(ctx, args, nil, &stdout, &stderr, deps); code != protocol.ExitRuntimeError {
			t.Errorf("%v exit = %d, want %d (stderr=%q)", args, code, protocol.ExitRuntimeError, stderr.String())
		}
	}

	// Interactive mode with nil stdin returns exit 1.
	var stdout, stderr bytes.Buffer
	if code := Execute(ctx, []string{"resolve", "sess_20261222_01"}, nil, &stdout, &stderr, deps); code != protocol.ExitRuntimeError {
		t.Errorf("nil stdin exit = %d, want %d", code, protocol.ExitRuntimeError)
	}
}
