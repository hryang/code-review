package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/session"
	"github.com/hryang/code-review/internal/statefs"
	"github.com/hryang/code-review/internal/telemetry"
	"github.com/hryang/code-review/internal/testutil"
)

type scriptedReplyOrchestrator struct {
	round1Res   protocol.Round1Result
	round1Err   error
	replyFn     func(req protocol.ReplyRoundRequest) (protocol.ReplyRoundResult, error)
	replyCalls  int
	replyReqs   []protocol.ReplyRoundRequest
	round1Calls int
}

func (s *scriptedReplyOrchestrator) StartRound1(_ context.Context, _ protocol.Round1Request) (protocol.Round1Result, error) { //nolint:gocritic // matches protocol.ReviewOrchestrator interface signature
	s.round1Calls++
	return s.round1Res, s.round1Err
}

func (s *scriptedReplyOrchestrator) ReplyRound(_ context.Context, req protocol.ReplyRoundRequest) (protocol.ReplyRoundResult, error) { //nolint:gocritic // matches protocol.ReviewOrchestrator interface signature
	s.replyCalls++
	s.replyReqs = append(s.replyReqs, req)
	if s.replyFn != nil {
		return s.replyFn(req)
	}
	return protocol.ReplyRoundResult{}, nil
}

func readTelemetryEvents(t *testing.T, f *testutil.RepoFixture) []telemetry.Event {
	t.Helper()
	path := filepath.Join(f.RepoStateDir(), "stats", telemetry.EventsFileName)
	file, err := os.Open(path)
	if err != nil {
		t.Fatalf("open events.jsonl: %v", err)
	}
	defer func() { _ = file.Close() }()

	var events []telemetry.Event
	sc := bufio.NewScanner(file)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var evt telemetry.Event
		if err := json.Unmarshal([]byte(line), &evt); err != nil {
			t.Fatalf("parse event line %q: %v", line, err)
		}
		events = append(events, evt)
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("scan events.jsonl: %v", err)
	}
	return events
}

func readTelemetryOutcomes(t *testing.T, f *testutil.RepoFixture) []telemetry.Outcome {
	t.Helper()
	path := filepath.Join(f.RepoStateDir(), "stats", telemetry.OutcomesFileName)
	file, err := os.Open(path)
	if err != nil {
		t.Fatalf("open outcomes.jsonl: %v", err)
	}
	defer func() { _ = file.Close() }()

	var outcomes []telemetry.Outcome
	sc := bufio.NewScanner(file)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var out telemetry.Outcome
		if err := json.Unmarshal([]byte(line), &out); err != nil {
			t.Fatalf("parse outcome line %q: %v", line, err)
		}
		outcomes = append(outcomes, out)
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("scan outcomes.jsonl: %v", err)
	}
	return outcomes
}

func countGuardrails(events []telemetry.Event, want telemetry.GuardrailType) int {
	n := 0
	for i := range events {
		if events[i].EventType == telemetry.EventTypeGuardrailTriggered &&
			events[i].Guardrail != nil &&
			events[i].Guardrail.Guardrail == want {
			n += events[i].Guardrail.Count
		}
	}
	return n
}

func mustReplyJSON(t *testing.T, f *testutil.RepoFixture, orch protocol.ReviewOrchestrator, now func() time.Time, args []string, payload *protocol.ReplyPayload, useStdin bool) (code int, env protocol.SessionEnvelope, stderrText string) {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}

	var stdin *bytes.Reader
	fullArgs := append([]string{"reply"}, args...)
	if useStdin {
		stdin = bytes.NewReader(raw)
		fullArgs = append(fullArgs, "--input", "-")
	} else {
		p := filepath.Join(t.TempDir(), "reply.json")
		if err := os.WriteFile(p, raw, 0o600); err != nil {
			t.Fatalf("write reply payload file: %v", err)
		}
		fullArgs = append(fullArgs, "--input", p)
	}
	fullArgs = append(fullArgs, "--json")

	var stdout, stderr bytes.Buffer
	code = Execute(t.Context(), fullArgs, stdin, &stdout, &stderr, Dependencies{
		WorkDir:      f.RepoDir,
		HomeDir:      f.HomeDir,
		CRHome:       f.CRHome,
		Orchestrator: orch,
		Now:          now,
	})
	stderrText = stderr.String()
	if stdout.Len() > 0 {
		if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
			t.Fatalf("invalid reply JSON: %v\nraw=%s\nstderr=%s", err, stdout.String(), stderrText)
		}
	}
	return code, env, stderrText
}

func mustStartJSON(t *testing.T, f *testutil.RepoFixture, orch protocol.ReviewOrchestrator, now func() time.Time) (int, protocol.SessionEnvelope) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := Execute(t.Context(), []string{"start", "--json"}, nil, &stdout, &stderr, Dependencies{
		WorkDir:      f.RepoDir,
		HomeDir:      f.HomeDir,
		CRHome:       f.CRHome,
		Orchestrator: orch,
		Now:          now,
	})
	var env protocol.SessionEnvelope
	if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
		t.Fatalf("invalid start JSON: %v\nraw=%s\nstderr=%s", err, stdout.String(), stderr.String())
	}
	return code, env
}

func fixedFix(id string) protocol.FindingResponse {
	return protocol.FindingResponse{
		FindingID: id,
		Action:    protocol.ReplyActionFix,
		Summary:   "Fixed " + id,
		Verification: &protocol.VerificationEvidence{
			Command:       "go test ./...",
			OutputSummary: "PASS",
		},
	}
}

func TestReplySixRoundGradualConvergence(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	// Seed a multi-line file so small incremental fixes stay well below the 40% rewrite sweep threshold.
	var base strings.Builder
	for i := 1; i <= 40; i++ {
		_, _ = fmt.Fprintf(&base, "line %02d\n", i)
	}
	f.WriteFile("app.txt", []byte(base.String()))
	realState := f.SnapshotRealGitState()

	tick := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	now := func() time.Time {
		tick = tick.Add(time.Second)
		return tick
	}

	orch := &scriptedReplyOrchestrator{
		round1Res: protocol.Round1Result{
			ResolvedSpecPath: "docs/spec.md",
			Output: protocol.LeadRound1Output{
				NewFindings: []protocol.LeadNewFinding{
					{Severity: protocol.SeverityBlocking, Lenses: []string{"correctness"}, File: "app.txt", StartLine: 1, EndLine: 1, Title: "B1", RequiresVerification: true},
					{Severity: protocol.SeverityBlocking, Lenses: []string{"correctness"}, File: "app.txt", StartLine: 2, EndLine: 2, Title: "B2", RequiresVerification: true},
					{Severity: protocol.SeverityBlocking, Lenses: []string{"standards"}, File: "app.txt", StartLine: 3, EndLine: 3, Title: "B3"},
					{Severity: protocol.SeverityBlocking, Lenses: []string{"security"}, File: "app.txt", StartLine: 4, EndLine: 4, Title: "B4", RequiresVerification: true},
					{Severity: protocol.SeverityBlocking, Lenses: []string{"spec"}, File: "app.txt", StartLine: 5, EndLine: 5, Title: "B5"},
					{Severity: protocol.SeverityAdvisory, Lenses: []string{"simplification"}, File: "app.txt", StartLine: 6, EndLine: 6, Title: "Keep advisory"},
				},
			},
		},
		replyFn: func(req protocol.ReplyRoundRequest) (protocol.ReplyRoundResult, error) {
			switch req.Round {
			case 2:
				return protocol.ReplyRoundResult{
					Output: protocol.LeadRound2Output{
						FindingUpdates: []protocol.LeadFindingUpdate{
							{FindingID: "F-001", NextStatus: protocol.FindingStatusFixed, ReviewerNote: "verified F-001"},
							{FindingID: "F-002", NextStatus: protocol.FindingStatusPartial, ReviewerNote: "needs edge case"},
							{FindingID: "F-003", NextStatus: protocol.FindingStatusOpen, ReviewerNote: "queued"},
							{FindingID: "F-004", NextStatus: protocol.FindingStatusOpen, ReviewerNote: "queued"},
							{FindingID: "F-005", NextStatus: protocol.FindingStatusOpen, ReviewerNote: "queued"},
						},
					},
				}, nil
			case 3:
				return protocol.ReplyRoundResult{
					Output: protocol.LeadRound2Output{
						FindingUpdates: []protocol.LeadFindingUpdate{
							{FindingID: "F-002", NextStatus: protocol.FindingStatusFixed, ReviewerNote: "F-002 fixed"},
							{FindingID: "F-003", NextStatus: protocol.FindingStatusFixed, ReviewerNote: "F-003 fixed"},
							{FindingID: "F-004", NextStatus: protocol.FindingStatusPartial, ReviewerNote: "almost done"},
							{FindingID: "F-005", NextStatus: protocol.FindingStatusPartial, ReviewerNote: "almost done"},
						},
					},
				}, nil
			case 4:
				return protocol.ReplyRoundResult{
					Output: protocol.LeadRound2Output{
						FindingUpdates: []protocol.LeadFindingUpdate{
							{FindingID: "F-004", NextStatus: protocol.FindingStatusFixed, ReviewerNote: "F-004 fixed"},
							{FindingID: "F-005", NextStatus: protocol.FindingStatusFixed, ReviewerNote: "F-005 fixed"},
						},
						DeltaNewFindings: []protocol.LeadDeltaFinding{
							{
								Severity:             protocol.SeverityBlocking,
								Lenses:               []string{"correctness"},
								File:                 "app.txt",
								StartLine:            1,
								EndLine:              1,
								Title:                "Delta follow-up regression",
								RequiresVerification: true,
							},
						},
					},
				}, nil
			case 5:
				return protocol.ReplyRoundResult{
					Output: protocol.LeadRound2Output{
						FindingUpdates: []protocol.LeadFindingUpdate{
							{FindingID: "F-007", NextStatus: protocol.FindingStatusPartial, ReviewerNote: "needs one more test"},
						},
					},
				}, nil
			case 6:
				return protocol.ReplyRoundResult{
					Output: protocol.LeadRound2Output{
						FindingUpdates: []protocol.LeadFindingUpdate{
							{FindingID: "F-007", NextStatus: protocol.FindingStatusFixed, ReviewerNote: "all resolved"},
						},
					},
				}, nil
			default:
				return protocol.ReplyRoundResult{}, nil
			}
		},
	}

	code, startEnv := mustStartJSON(t, f, orch, now)
	if code != protocol.ExitChangesRequested {
		t.Fatalf("round 1 expected exit 10, got %d", code)
	}
	sid := startEnv.SessionID

	rounds := []struct {
		round    int
		ids      []string
		useStdin bool
	}{
		{2, []string{"F-001", "F-002", "F-003", "F-004", "F-005"}, false},
		{3, []string{"F-002", "F-003", "F-004", "F-005"}, true},
		{4, []string{"F-004", "F-005"}, false},
		{5, []string{"F-007"}, true},
		{6, []string{"F-007"}, false},
	}

	for _, r := range rounds {
		// Modify 1 line per round so delta patches are real but total rewrite stays under 40%.
		content := strings.Replace(base.String(), "line 01\n", fmt.Sprintf("line 01 round %d\n", r.round), 1)
		f.WriteFile("app.txt", []byte(content))
		roundState := f.SnapshotRealGitState()

		resps := make([]protocol.FindingResponse, 0, len(r.ids))
		for _, id := range r.ids {
			resps = append(resps, fixedFix(id))
		}
		gotCode, env, stderr := mustReplyJSON(t, f, orch, now, []string{sid}, &protocol.ReplyPayload{Responses: resps}, r.useStdin)
		f.AssertWorkspaceUntouched(roundState)
		wantCode := protocol.ExitChangesRequested
		if r.round == 6 {
			wantCode = protocol.ExitApproved
		}
		if gotCode != wantCode {
			t.Fatalf("round %d expected exit %d, got %d (stderr=%s)", r.round, wantCode, gotCode, stderr)
		}
		if env.Round != r.round {
			t.Fatalf("round %d envelope has round=%d", r.round, env.Round)
		}
		if r.round == 6 {
			if env.SessionStatus != protocol.SessionStatusApproved || env.Counts.BlockingOpen != 0 || env.Counts.AdvisoryTotal != 1 {
				t.Fatalf("unexpected final envelope: %+v", env)
			}
		}
	}

	// Verify advisory item stayed open and untouched.
	finalState, err := session.Load(f.OpenRepoRoot(), sid)
	if err != nil {
		t.Fatalf("load final state: %v", err)
	}
	if finalState.Findings[5].Severity != protocol.SeverityAdvisory || finalState.Findings[5].Status != protocol.FindingStatusOpen {
		t.Fatalf("expected advisory F-006 to remain open, got %+v", finalState.Findings[5])
	}

	// Verify telemetry lifecycle events (1 start + 5 replies) and 1 outcome.
	events := readTelemetryEvents(t, f)
	lifecycleCount := 0
	for i := range events {
		if events[i].EventType == telemetry.EventTypeRoundLifecycle {
			lifecycleCount++
		}
	}
	if lifecycleCount != 6 {
		t.Fatalf("expected 6 round_lifecycle events, got %d", lifecycleCount)
	}
	outcomes := readTelemetryOutcomes(t, f)
	if len(outcomes) != 1 || outcomes[0].FinalStatus != protocol.SessionStatusApproved || outcomes[0].TotalRounds != 6 {
		t.Fatalf("unexpected outcomes: %+v", outcomes)
	}
	if outcomes[0].TotalDurationMs <= 0 {
		t.Fatalf("expected positive TotalDurationMs, got %d", outcomes[0].TotalDurationMs)
	}

	// Verify reply against an already APPROVED session returns exit 1.
	badCode, _, stderr := mustReplyJSON(t, f, orch, now, []string{sid}, &protocol.ReplyPayload{}, true)
	if badCode != protocol.ExitRuntimeError || !strings.Contains(stderr, "APPROVED") {
		t.Fatalf("expected exit 1 on APPROVED session reply, got %d stderr=%q", badCode, stderr)
	}

	f.AssertGitIndexAndHeadUntouched(realState)
}

func TestReplyPreflightCompletenessRejections(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("a.go", []byte("package a\n"))
	orch := &scriptedReplyOrchestrator{
		round1Res: protocol.Round1Result{
			Output: protocol.LeadRound1Output{
				NewFindings: []protocol.LeadNewFinding{
					{Severity: protocol.SeverityBlocking, File: "a.go", StartLine: 1, EndLine: 1, Title: "B1"},
					{Severity: protocol.SeverityBlocking, File: "a.go", StartLine: 1, EndLine: 1, Title: "B2"},
					{Severity: protocol.SeverityAdvisory, File: "a.go", StartLine: 1, EndLine: 1, Title: "A1"},
				},
			},
		},
	}

	_, startEnv := mustStartJSON(t, f, orch, time.Now)
	sid := startEnv.SessionID

	cases := []struct {
		name      string
		responses []protocol.FindingResponse
		wantErr   string
	}{
		{
			name:      "missing blocking finding",
			responses: []protocol.FindingResponse{fixedFix("F-001")},
			wantErr:   "F-002",
		},
		{
			name:      "duplicate finding id",
			responses: []protocol.FindingResponse{fixedFix("F-001"), fixedFix("F-001"), fixedFix("F-002")},
			wantErr:   "duplicate",
		},
		{
			name:      "unknown finding id",
			responses: []protocol.FindingResponse{fixedFix("F-001"), fixedFix("F-002"), fixedFix("F-999")},
			wantErr:   "unknown",
		},
		{
			name:      "advisory finding id rejected",
			responses: []protocol.FindingResponse{fixedFix("F-001"), fixedFix("F-002"), fixedFix("F-003")},
			wantErr:   "advisory",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, _, stderr := mustReplyJSON(t, f, orch, time.Now, []string{sid}, &protocol.ReplyPayload{Responses: tc.responses}, true)
			if code != protocol.ExitRuntimeError {
				t.Fatalf("expected exit 1, got %d (stderr=%s)", code, stderr)
			}
			if !strings.Contains(stderr, tc.wantErr) {
				t.Fatalf("expected stderr containing %q, got %q", tc.wantErr, stderr)
			}
		})
	}

	if orch.replyCalls != 0 {
		t.Fatalf("expected 0 orchestrator reply calls on pre-flight rejections, got %d", orch.replyCalls)
	}
}

func TestReplyPreflightVerificationAndEmptyRebuttalGates(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("svc.go", []byte("package svc\n"))
	orch := &scriptedReplyOrchestrator{
		round1Res: protocol.Round1Result{
			Output: protocol.LeadRound1Output{
				NewFindings: []protocol.LeadNewFinding{
					{Severity: protocol.SeverityBlocking, File: "svc.go", StartLine: 1, EndLine: 1, Title: "Needs verification", RequiresVerification: true},
					{Severity: protocol.SeverityBlocking, File: "svc.go", StartLine: 1, EndLine: 1, Title: "Debatable"},
				},
			},
		},
	}

	_, startEnv := mustStartJSON(t, f, orch, time.Now)
	sid := startEnv.SessionID

	// Round 2: unverified fix on F-001 + empty rebuttal on F-002 -> both blocked pre-flight.
	code, env, stderr := mustReplyJSON(t, f, orch, time.Now, []string{sid}, &protocol.ReplyPayload{
		Responses: []protocol.FindingResponse{
			{FindingID: "F-001", Action: protocol.ReplyActionFix, Summary: "trust me"},
			{FindingID: "F-002", Action: protocol.ReplyActionRebut, Summary: "seems fine", EvidenceRefs: []string{"  "}},
		},
	}, true)
	if code != protocol.ExitChangesRequested {
		t.Fatalf("expected exit 10, got %d (stderr=%s)", code, stderr)
	}
	if orch.replyCalls != 0 {
		t.Fatalf("expected 0 orchestrator calls when both responses fail pre-flight gates, got %d", orch.replyCalls)
	}
	f1, f2 := env.Findings[0], env.Findings[1]
	if f1.Status != protocol.FindingStatusPartial || f1.StalledFixCount != 1 || f1.LastReviewerNote == nil || *f1.LastReviewerNote != "missing verification evidence" {
		t.Fatalf("unexpected F-001 after verification gate: %+v", f1)
	}
	if f2.Status != protocol.FindingStatusOpen || f2.RebuttalRejectCount != 1 || f2.LastReviewerNote == nil || !strings.Contains(*f2.LastReviewerNote, "evidence_refs required") {
		t.Fatalf("unexpected F-002 after empty rebuttal gate: %+v", f2)
	}

	events := readTelemetryEvents(t, f)
	if countGuardrails(events, telemetry.GuardrailMissingVerificationEvidence) != 1 {
		t.Fatalf("expected missing_verification_evidence guardrail event")
	}
	if countGuardrails(events, telemetry.GuardrailEmptyRebuttalRejected) != 1 {
		t.Fatalf("expected empty_rebuttal_rejected guardrail event")
	}

	// Round 3: unverified_reason is accepted for F-001; evidence-backed rebuttal accepted for F-002.
	orch.replyFn = func(_ protocol.ReplyRoundRequest) (protocol.ReplyRoundResult, error) {
		return protocol.ReplyRoundResult{
			Output: protocol.LeadRound2Output{
				FindingUpdates: []protocol.LeadFindingUpdate{
					{FindingID: "F-001", NextStatus: protocol.FindingStatusFixed},
					{
						FindingID:  "F-002",
						NextStatus: protocol.FindingStatusRebuttalAccepted,
						NominatePrecedent: &protocol.LeadPrecedentNomination{
							SuggestedID:    "allow-svc-pattern",
							Kind:           protocol.PrecedentKindExemption,
							SuggestedScope: []string{"svc.go"},
							Rationale:      "documented trade-off",
						},
					},
				},
			},
		}, nil
	}
	finalEnv, err := session.Reply(t.Context(), &session.ReplyOptions{
		RepoRoot:     f.RepoDir,
		HomeDir:      f.HomeDir,
		CRHome:       f.CRHome,
		SessionID:    sid,
		Orchestrator: orch,
		Payload: protocol.ReplyPayload{
			Responses: []protocol.FindingResponse{
				{
					FindingID: "F-001",
					Action:    protocol.ReplyActionFix,
					Verification: &protocol.VerificationEvidence{
						UnverifiedReason: "requires hardware device unavailable in sandbox",
					},
				},
				{
					FindingID:    "F-002",
					Action:       protocol.ReplyActionRebut,
					EvidenceRefs: []string{"docs/adr/0001.md"},
				},
			},
		},
		DraftCandidateFn: func(_ *statefs.RepoRoot, nom protocol.LeadPrecedentNomination, findingID, sessionID string) (protocol.CandidatePrecedent, error) {
			return protocol.CandidatePrecedent{
				ID:     nom.SuggestedID,
				Kind:   nom.Kind,
				Scope:  nom.SuggestedScope,
				Source: sessionID + ":" + findingID,
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("round 3 reply failed: %v", err)
	}
	if finalEnv.ExitCode != protocol.ExitApproved || len(finalEnv.CandidatePrecedents) != 1 || finalEnv.CandidatePrecedents[0].ID != "allow-svc-pattern" {
		t.Fatalf("unexpected round 3 envelope: %+v", finalEnv)
	}
}

func TestReplyDeltaScopeLockFiltering(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	var b strings.Builder
	for i := 1; i <= 20; i++ {
		_, _ = fmt.Fprintf(&b, "line %02d\n", i)
	}
	f.WriteFile("code.go", []byte(b.String()))

	orch := &scriptedReplyOrchestrator{
		round1Res: protocol.Round1Result{
			Output: protocol.LeadRound1Output{
				NewFindings: []protocol.LeadNewFinding{
					{Severity: protocol.SeverityBlocking, File: "code.go", StartLine: 2, EndLine: 2, Title: "Initial bug"},
				},
			},
		},
		replyFn: func(_ protocol.ReplyRoundRequest) (protocol.ReplyRoundResult, error) {
			return protocol.ReplyRoundResult{
				Output: protocol.LeadRound2Output{
					FindingUpdates: []protocol.LeadFindingUpdate{
						{FindingID: "F-001", NextStatus: protocol.FindingStatusFixed},
					},
					DeltaNewFindings: []protocol.LeadDeltaFinding{
						{
							Severity:  protocol.SeverityBlocking,
							File:      "code.go",
							StartLine: 18,
							EndLine:   19,
							Title:     "Untouched line blocking nitpick (must be filtered)",
						},
						{
							Severity:  protocol.SeverityAdvisory,
							File:      "code.go",
							StartLine: 15,
							EndLine:   16,
							Title:     "Untouched line advisory nitpick (must be filtered)",
						},
						{
							Severity:  protocol.SeverityBlocking,
							File:      "code.go",
							StartLine: 2,
							EndLine:   2,
							Title:     "Regression on delta line (must be kept)",
						},
						{
							Severity:  protocol.SeverityAdvisory,
							File:      "code.go",
							StartLine: 2,
							EndLine:   2,
							Title:     "High-value advisory on delta line (must be kept)",
						},
						{
							Severity:             protocol.SeverityBlocking,
							File:                 "other.go",
							StartLine:            50,
							EndLine:              52,
							Title:                "Downstream caller breakage (must be kept)",
							IsDownstreamBreakage: true,
						},
					},
				},
			}, nil
		},
	}

	_, startEnv := mustStartJSON(t, f, orch, time.Now)
	// Edit only line 2 (1 added + 1 deleted = 2 lines out of 20 = 10%, below 40% sweep).
	f.WriteFile("code.go", []byte(strings.Replace(b.String(), "line 02\n", "line 02 fixed\n", 1)))

	code, env, stderr := mustReplyJSON(t, f, orch, time.Now, []string{startEnv.SessionID}, &protocol.ReplyPayload{
		Responses: []protocol.FindingResponse{fixedFix("F-001")},
	}, true)
	if code != protocol.ExitChangesRequested {
		t.Fatalf("expected exit 10, got %d (stderr=%s)", code, stderr)
	}
	if len(env.Findings) != 4 {
		t.Fatalf("expected 4 findings (original + 3 kept delta findings), got %+v", env.Findings)
	}
	gotTitles := make([]string, len(env.Findings))
	for i := range env.Findings {
		gotTitles[i] = env.Findings[i].Title
	}
	for _, want := range []string{
		"Initial bug",
		"Regression on delta line (must be kept)",
		"High-value advisory on delta line (must be kept)",
		"Downstream caller breakage (must be kept)",
	} {
		if !slices.Contains(gotTitles, want) {
			t.Errorf("expected surviving finding %q, got %v", want, gotTitles)
		}
	}
	for _, forbidden := range []string{
		"Untouched line blocking nitpick (must be filtered)",
		"Untouched line advisory nitpick (must be filtered)",
	} {
		if slices.Contains(gotTitles, forbidden) {
			t.Errorf("expected out-of-scope finding %q to be filtered, got %v", forbidden, gotTitles)
		}
	}
	if env.Counts.BlockingOpen != 2 {
		t.Fatalf("expected 2 open blocking findings, got %+v", env.Counts)
	}
	if env.Counts.AdvisoryTotal != 1 {
		t.Fatalf("expected 1 kept delta advisory finding, got %+v", env.Counts)
	}
	events := readTelemetryEvents(t, f)
	if countGuardrails(events, telemetry.GuardrailDeltaScopeLockFiltered) != 2 {
		t.Fatalf("expected 2 delta_scope_lock_filtered guardrail events, got %d", countGuardrails(events, telemetry.GuardrailDeltaScopeLockFiltered))
	}
}

func TestReplyHeavyRewriteFinalSweepRunsOnce(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("rewrite.go", []byte("a\nb\nc\nd\ne\n"))

	var finalChecks int
	orch := &scriptedReplyOrchestrator{
		round1Res: protocol.Round1Result{
			Output: protocol.LeadRound1Output{
				NewFindings: []protocol.LeadNewFinding{
					{Severity: protocol.SeverityBlocking, File: "rewrite.go", StartLine: 1, EndLine: 1, Title: "B1"},
				},
			},
		},
		replyFn: func(req protocol.ReplyRoundRequest) (protocol.ReplyRoundResult, error) {
			if req.IsFinalCheck {
				finalChecks++
				return protocol.ReplyRoundResult{
					Output: protocol.LeadRound2Output{
						DeltaNewFindings: []protocol.LeadDeltaFinding{
							{Severity: protocol.SeverityBlocking, File: "rewrite.go", StartLine: 5, EndLine: 5, Title: "Final sweep catch"},
						},
					},
				}, nil
			}
			if req.Round == 2 {
				return protocol.ReplyRoundResult{
					Output: protocol.LeadRound2Output{
						FindingUpdates: []protocol.LeadFindingUpdate{
							{FindingID: "F-001", NextStatus: protocol.FindingStatusFixed},
						},
					},
				}, nil
			}
			return protocol.ReplyRoundResult{
				Output: protocol.LeadRound2Output{
					FindingUpdates: []protocol.LeadFindingUpdate{
						{FindingID: "F-002", NextStatus: protocol.FindingStatusFixed},
					},
				},
			}, nil
		},
	}

	_, startEnv := mustStartJSON(t, f, orch, time.Now)
	// Rewrite 3 lines (>40% of 5 net lines).
	f.WriteFile("rewrite.go", []byte("A\nB\nC\nd\ne\n"))

	code, env, stderr := mustReplyJSON(t, f, orch, time.Now, []string{startEnv.SessionID}, &protocol.ReplyPayload{
		Responses: []protocol.FindingResponse{fixedFix("F-001")},
	}, true)
	if code != protocol.ExitChangesRequested || finalChecks != 1 {
		t.Fatalf("expected exit 10 and 1 final check, got code=%d finalChecks=%d stderr=%s", code, finalChecks, stderr)
	}
	if len(env.Findings) != 2 || env.Findings[1].Title != "Final sweep catch" {
		t.Fatalf("expected final sweep finding F-002, got %+v", env.Findings)
	}

	// Round 3 fixes F-002: final sweep must NOT run a second time.
	code, env, stderr = mustReplyJSON(t, f, orch, time.Now, []string{startEnv.SessionID}, &protocol.ReplyPayload{
		Responses: []protocol.FindingResponse{fixedFix("F-002")},
	}, true)
	if code != protocol.ExitApproved || finalChecks != 1 || env.SessionStatus != protocol.SessionStatusApproved {
		t.Fatalf("expected exit 0 with single final check, got code=%d finalChecks=%d env=%+v stderr=%s", code, finalChecks, env, stderr)
	}

	events := readTelemetryEvents(t, f)
	if countGuardrails(events, telemetry.GuardrailHeavyRewriteFinalSweep) != 1 {
		t.Fatalf("expected 1 heavy_rewrite_final_sweep event")
	}
}

func TestReplyStallBreakersAndMaxRounds(t *testing.T) {
	t.Run("2x rejected rebuttal escalates", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		f.WriteFile("a.go", []byte("package a\n"))
		orch := &scriptedReplyOrchestrator{
			round1Res: protocol.Round1Result{
				Output: protocol.LeadRound1Output{
					NewFindings: []protocol.LeadNewFinding{
						{Severity: protocol.SeverityBlocking, File: "a.go", StartLine: 1, EndLine: 1, Title: "B1"},
					},
				},
			},
			replyFn: func(_ protocol.ReplyRoundRequest) (protocol.ReplyRoundResult, error) {
				return protocol.ReplyRoundResult{
					Output: protocol.LeadRound2Output{
						FindingUpdates: []protocol.LeadFindingUpdate{
							{FindingID: "F-001", NextStatus: protocol.FindingStatusOpen, ReviewerNote: "insufficient evidence"},
						},
					},
				}, nil
			},
		}
		_, startEnv := mustStartJSON(t, f, orch, time.Now)
		rebut := protocol.ReplyPayload{
			Responses: []protocol.FindingResponse{
				{FindingID: "F-001", Action: protocol.ReplyActionRebut, EvidenceRefs: []string{"doc.md"}},
			},
		}
		code, _, _ := mustReplyJSON(t, f, orch, time.Now, []string{startEnv.SessionID}, &rebut, true)
		if code != protocol.ExitChangesRequested {
			t.Fatalf("expected exit 10 after 1st reject, got %d", code)
		}
		code, env, _ := mustReplyJSON(t, f, orch, time.Now, []string{startEnv.SessionID}, &rebut, true)
		if code != protocol.ExitEscalated || env.SessionStatus != protocol.SessionStatusEscalated {
			t.Fatalf("expected exit 20 after 2nd reject, got %d env=%+v", code, env)
		}
		if countGuardrails(readTelemetryEvents(t, f), telemetry.GuardrailStallRebuttalEscalated) != 1 {
			t.Fatalf("expected stall_rebuttal_escalated event")
		}
	})

	t.Run("3x stalled fix escalates", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		f.WriteFile("a.go", []byte("package a\n"))
		orch := &scriptedReplyOrchestrator{
			round1Res: protocol.Round1Result{
				Output: protocol.LeadRound1Output{
					NewFindings: []protocol.LeadNewFinding{
						{Severity: protocol.SeverityBlocking, File: "a.go", StartLine: 1, EndLine: 1, Title: "B1"},
					},
				},
			},
			replyFn: func(_ protocol.ReplyRoundRequest) (protocol.ReplyRoundResult, error) {
				return protocol.ReplyRoundResult{
					Output: protocol.LeadRound2Output{
						FindingUpdates: []protocol.LeadFindingUpdate{
							{FindingID: "F-001", NextStatus: protocol.FindingStatusPartial, ReviewerNote: "still broken"},
						},
					},
				}, nil
			},
		}
		_, startEnv := mustStartJSON(t, f, orch, time.Now)
		fix := protocol.ReplyPayload{Responses: []protocol.FindingResponse{fixedFix("F-001")}}
		for i := range 2 {
			code, _, _ := mustReplyJSON(t, f, orch, time.Now, []string{startEnv.SessionID}, &fix, true)
			if code != protocol.ExitChangesRequested {
				t.Fatalf("attempt %d expected exit 10, got %d", i+1, code)
			}
		}
		code, env, _ := mustReplyJSON(t, f, orch, time.Now, []string{startEnv.SessionID}, &fix, true)
		if code != protocol.ExitEscalated || env.SessionStatus != protocol.SessionStatusEscalated {
			t.Fatalf("expected exit 20 on 3rd stalled fix, got %d env=%+v", code, env)
		}
		if countGuardrails(readTelemetryEvents(t, f), telemetry.GuardrailStallFixEscalated) != 1 {
			t.Fatalf("expected stall_fix_escalated event")
		}
	})

	t.Run("explicit escalate returns exit 20", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		f.WriteFile("a.go", []byte("package a\n"))
		orch := &scriptedReplyOrchestrator{
			round1Res: protocol.Round1Result{
				Output: protocol.LeadRound1Output{
					NewFindings: []protocol.LeadNewFinding{
						{Severity: protocol.SeverityBlocking, File: "a.go", StartLine: 1, EndLine: 1, Title: "Product trade-off"},
					},
				},
			},
		}
		_, startEnv := mustStartJSON(t, f, orch, time.Now)
		code, env, stderr := mustReplyJSON(t, f, orch, time.Now, []string{startEnv.SessionID}, &protocol.ReplyPayload{
			Responses: []protocol.FindingResponse{
				{FindingID: "F-001", Action: protocol.ReplyActionEscalate, Summary: "needs human decision"},
			},
		}, true)
		if code != protocol.ExitEscalated || env.SessionStatus != protocol.SessionStatusEscalated || env.Findings[0].Status != protocol.FindingStatusEscalated {
			t.Fatalf("expected exit 20 escalated, got code=%d env=%+v stderr=%s", code, env, stderr)
		}
		if orch.replyCalls != 0 {
			t.Fatalf("expected 0 orchestrator calls when only escalating, got %d", orch.replyCalls)
		}
	})

	t.Run("12-round max cap escalates", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		f.WriteFile("a.go", []byte("package a\n"))
		orch := &scriptedReplyOrchestrator{
			round1Res: protocol.Round1Result{
				Output: protocol.LeadRound1Output{
					NewFindings: []protocol.LeadNewFinding{
						{Severity: protocol.SeverityBlocking, File: "a.go", StartLine: 1, EndLine: 1, Title: "Initial"},
					},
				},
			},
			replyFn: func(req protocol.ReplyRoundRequest) (protocol.ReplyRoundResult, error) {
				prevID := session.FormatFindingID(req.Round - 1)
				return protocol.ReplyRoundResult{
					Output: protocol.LeadRound2Output{
						FindingUpdates: []protocol.LeadFindingUpdate{
							{FindingID: prevID, NextStatus: protocol.FindingStatusFixed},
						},
						DeltaNewFindings: []protocol.LeadDeltaFinding{
							{Severity: protocol.SeverityBlocking, File: "a.go", StartLine: 1, EndLine: 1, Title: fmt.Sprintf("New in round %d", req.Round), IsDownstreamBreakage: true},
						},
					},
				}, nil
			},
		}
		_, startEnv := mustStartJSON(t, f, orch, time.Now)
		for round := 2; round <= 12; round++ {
			id := session.FormatFindingID(round - 1)
			code, env, stderr := mustReplyJSON(t, f, orch, time.Now, []string{startEnv.SessionID}, &protocol.ReplyPayload{
				Responses: []protocol.FindingResponse{fixedFix(id)},
			}, true)
			if round < 12 && code != protocol.ExitChangesRequested {
				t.Fatalf("round %d expected exit 10, got %d stderr=%s", round, code, stderr)
			}
			if round == 12 && (code != protocol.ExitEscalated || env.SessionStatus != protocol.SessionStatusEscalated) {
				t.Fatalf("round 12 expected exit 20, got %d env=%+v stderr=%s", code, env, stderr)
			}
		}
		if countGuardrails(readTelemetryEvents(t, f), telemetry.GuardrailMaxRoundsEscalated) != 1 {
			t.Fatalf("expected max_rounds_escalated event")
		}
	})
}

func TestStartTelemetryHooksAndAbort(t *testing.T) {
	t.Run("approved round 1 writes lifecycle, spec guardrail, and outcome", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		f.WriteFile("ok.go", []byte("package ok\n"))
		orch := &scriptedReplyOrchestrator{
			round1Res: protocol.Round1Result{
				Warnings: []protocol.Warning{
					{Code: protocol.WarningSpecSourceNotFound, Lens: "spec", Message: "no spec"},
				},
				Output: protocol.LeadRound1Output{NewFindings: []protocol.LeadNewFinding{}},
			},
		}
		code, env := mustStartJSON(t, f, orch, time.Now)
		if code != protocol.ExitApproved || env.SessionStatus != protocol.SessionStatusApproved {
			t.Fatalf("expected exit 0 approved, got %d env=%+v", code, env)
		}
		events := readTelemetryEvents(t, f)
		if countGuardrails(events, telemetry.GuardrailSpecSourceNotFound) != 1 {
			t.Fatalf("expected spec_source_not_found guardrail event")
		}
		outcomes := readTelemetryOutcomes(t, f)
		if len(outcomes) != 1 || outcomes[0].SessionID != env.SessionID || outcomes[0].FinalStatus != protocol.SessionStatusApproved {
			t.Fatalf("unexpected outcomes: %+v", outcomes)
		}
	})

	t.Run("round 1 orchestrator error writes session_aborted", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		f.WriteFile("boom.go", []byte("package boom\n"))
		orch := &scriptedReplyOrchestrator{round1Err: errors.New("orchestrator exploded")}
		var stdout, stderr bytes.Buffer
		code := Execute(t.Context(), []string{"start", "--json"}, nil, &stdout, &stderr, Dependencies{
			WorkDir:      f.RepoDir,
			HomeDir:      f.HomeDir,
			CRHome:       f.CRHome,
			Orchestrator: orch,
		})
		if code != protocol.ExitRuntimeError {
			t.Fatalf("expected exit 1, got %d", code)
		}
		events := readTelemetryEvents(t, f)
		aborted := false
		for i := range events {
			if events[i].EventType == telemetry.EventTypeSessionAborted && events[i].SessionAborted != nil {
				aborted = true
			}
		}
		if !aborted {
			t.Fatalf("expected session_aborted event on round 1 failure, got %+v", events)
		}
	})

	t.Run("no-telemetry flag suppresses stats writes", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		f.WriteFile("quiet.go", []byte("package quiet\n"))
		orch := &scriptedReplyOrchestrator{
			round1Res: protocol.Round1Result{Output: protocol.LeadRound1Output{}},
		}
		var stdout, stderr bytes.Buffer
		code := Execute(t.Context(), []string{"--no-telemetry", "start", "--json"}, nil, &stdout, &stderr, Dependencies{
			WorkDir:      f.RepoDir,
			HomeDir:      f.HomeDir,
			CRHome:       f.CRHome,
			Orchestrator: orch,
		})
		if code != protocol.ExitApproved {
			t.Fatalf("expected exit 0, got %d (stderr=%s)", code, stderr.String())
		}
		if _, err := os.Stat(filepath.Join(f.RepoStateDir(), "stats")); !os.IsNotExist(err) {
			t.Fatalf("expected no stats directory when --no-telemetry is set, err=%v", err)
		}
	})
}

func TestReplyArgsBeforeAndAfterSessionIDAndHelp(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("a.go", []byte("package a\n"))
	orch := &scriptedReplyOrchestrator{
		round1Res: protocol.Round1Result{
			Output: protocol.LeadRound1Output{
				NewFindings: []protocol.LeadNewFinding{
					{Severity: protocol.SeverityBlocking, File: "a.go", StartLine: 1, EndLine: 1, Title: "B1"},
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

	_, startEnv := mustStartJSON(t, f, orch, time.Now)

	// Help flag returns exit 0.
	var stdout, stderr bytes.Buffer
	if code := Execute(t.Context(), []string{"reply", "--help"}, nil, &stdout, &stderr, Dependencies{WorkDir: f.RepoDir, HomeDir: f.HomeDir, CRHome: f.CRHome}); code != protocol.ExitApproved {
		t.Fatalf("reply --help expected exit 0, got %d", code)
	}

	// Flags before positional session-id with file input and readable text output.
	raw, _ := json.Marshal(protocol.ReplyPayload{Responses: []protocol.FindingResponse{fixedFix("F-001")}})
	payloadPath := filepath.Join(t.TempDir(), "p.json")
	if err := os.WriteFile(payloadPath, raw, 0o600); err != nil {
		t.Fatalf("write payload: %v", err)
	}

	stdout.Reset()
	stderr.Reset()
	code := Execute(t.Context(), []string{"reply", "--input", payloadPath, startEnv.SessionID}, nil, &stdout, &stderr, Dependencies{
		WorkDir:      f.RepoDir,
		HomeDir:      f.HomeDir,
		CRHome:       f.CRHome,
		Orchestrator: orch,
	})
	if code != protocol.ExitApproved {
		t.Fatalf("expected exit 0, got %d (stderr=%s)", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "APPROVED") {
		t.Fatalf("expected readable summary with APPROVED, got %q", stdout.String())
	}
}

func TestReplyVerificationLevelGatesAndEmpiricalSandbox(t *testing.T) {
	if os.Getenv("CR_VERIFY_SANDBOX") == "1" {
		t.Skip("requires real OS sandbox execution; cannot run nested inside cr verification sandbox")
	}
	f := testutil.NewRepoFixture(t)
	f.WriteFile("go.mod", []byte("module example.com/vgate\n\ngo 1.24\n"))
	f.WriteFile("calc/calc.go", []byte("package calc\n\nfunc Double(x int) int { return x }\n"))
	f.WriteFile("calc/calc_test.go", []byte("package calc\n\nimport \"testing\"\n\nfunc TestZero(t *testing.T) {\n\tif Double(0) != 0 {\n\t\tt.Fatal(\"zero\")\n\t}\n}\n"))
	f.CommitAll("base")
	f.WriteFile("calc/calc.go", []byte("package calc\n\nfunc Double(x int) int { return x + 1 }\n"))

	sr := testutil.NewScriptedRunner()
	sr.OnRole("hunter", testutil.ScriptedResponse{
		Result: protocol.RunResult{JSON: []byte(`{"findings":[{"dimension":"correctness","priority":1,"confidence":0.95,"file":"calc/calc.go","start_line":3,"end_line":3,"title":"Double adds 1","summary":"wrong math Fix: return x * 2","failure_scenario":"Double(2) returns 3 instead of 4","evidence":"calc/calc.go:3","rule_or_spec_ref":"","verification_level":"new_regression_test"}]}`)},
	})
	sr.OnRole("verification", testutil.ScriptedResponse{
		Result: protocol.RunResult{Output: "OK\n"},
	})
	sr.OnRoleCall("lead_reviewer", 0, testutil.ScriptedResponse{
		Result: protocol.RunResult{
			JSON: []byte(`{"new_findings":[{"lenses":["correctness"],"severity":"blocking","file":"calc/calc.go","start_line":3,"end_line":3,"title":"Double adds 1 instead of multiplying","summary":"wrong math Fix: return x * 2","failure_scenario":"Double(2) returns 3 instead of 4","verdict":"confirmed","impact":"correctness","source_cluster_ids":["C-001"],"evidence":"calc/calc.go:3","rule_or_spec_ref":"","requires_verification":true,"verification_level":"new_regression_test"}],"refutations":[],"merges":[],"suppressed_by_precedent":[]}`),
		},
	})
	// Round 2: LLM tries to mark F-001 fixed AND emits a delta advisory; no test touched -> clamped to partial while delta survives!
	sr.OnRoleCall("lead_reviewer", 1, testutil.ScriptedResponse{
		Result: protocol.RunResult{
			JSON: []byte(`{"finding_updates":[{"finding_id":"F-001","next_status":"fixed","reviewer_note":"looks ok"}],"delta_new_findings":[{"lenses":["standards"],"severity":"advisory","file":"calc/calc.go","start_line":3,"end_line":3,"title":"delta adv","summary":"note","evidence":"calc/calc.go:3","rule_or_spec_ref":"","requires_verification":false,"verification_level":"none","is_downstream_breakage":false}],"suppressed_by_precedent":[]}`),
		},
	})
	// Round 3: test added but FAILS (calc still returns x+1) with fake PASS claim -> clamped to partial by empirical sandbox!
	sr.OnRoleCall("lead_reviewer", 2, testutil.ScriptedResponse{
		Result: protocol.RunResult{
			JSON: []byte(`{"finding_updates":[{"finding_id":"F-001","next_status":"fixed","reviewer_note":"trusting author"}],"delta_new_findings":[],"suppressed_by_precedent":[]}`),
		},
	})
	// Round 4: prod code fixed ONLY (no test edit in Round 4) -> OpenedRound span retains Round 3 test, runs it in /tmp, approves!
	sr.OnRoleCall("lead_reviewer", 3, testutil.ScriptedResponse{
		Result: protocol.RunResult{
			JSON: []byte(`{"finding_updates":[{"finding_id":"F-001","next_status":"fixed","reviewer_note":"empirical pass"}],"delta_new_findings":[],"suppressed_by_precedent":[]}`),
		},
	})
	// Heavy-rewrite final sweep (tiny 1-line Round 1 diff exceeded 40% once TestDouble was added).
	sr.OnRoleCall("lead_reviewer", 4, testutil.ScriptedResponse{
		Result: protocol.RunResult{
			JSON: []byte(`{"finding_updates":[],"delta_new_findings":[],"suppressed_by_precedent":[]}`),
		},
	})

	var stdout, stderr bytes.Buffer
	code := Execute(t.Context(), []string{"start", "--json"}, nil, &stdout, &stderr, Dependencies{
		WorkDir: f.RepoDir, HomeDir: f.HomeDir, CRHome: f.CRHome, Runner: sr,
	})
	if code != protocol.ExitChangesRequested {
		t.Fatalf("start expected exit 10, got %d stderr=%s", code, stderr.String())
	}
	var env protocol.SessionEnvelope
	if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
		t.Fatalf("decode start: %v", err)
	}
	if env.Findings[0].VerificationLevel != protocol.VerificationLevelNewRegressionTest || env.Findings[0].OpenedRound != 1 {
		t.Fatalf("unexpected finding verification metadata: %+v", env.Findings[0])
	}

	fixPayload, _ := json.Marshal(protocol.ReplyPayload{
		Responses: []protocol.FindingResponse{{
			FindingID: "F-001", Action: protocol.ReplyActionFix, Summary: "fixed",
			Verification: &protocol.VerificationEvidence{Command: "go test ./calc", OutputSummary: "PASS"},
		}},
	})

	// Round 2: no test added -> clamped to partial AND delta advisory still admitted.
	f.WriteFile("calc/calc.go", []byte("package calc\n\nfunc Double(x int) int { return x + 1 /* tweak */ }\n"))
	stdout.Reset()
	stderr.Reset()
	code = Execute(t.Context(), []string{"reply", env.SessionID, "--input", "-", "--json"}, bytes.NewReader(fixPayload), &stdout, &stderr, Dependencies{
		WorkDir: f.RepoDir, HomeDir: f.HomeDir, CRHome: f.CRHome, Runner: sr,
	})
	if code != protocol.ExitChangesRequested {
		t.Fatalf("round 2 missing regression test must clamp to exit 10, got %d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
		t.Fatalf("decode r2: %v", err)
	}
	if env.Findings[0].Status != protocol.FindingStatusPartial || !strings.Contains(*env.Findings[0].LastReviewerNote, "missing regression test") {
		t.Fatalf("expected F-001 clamped partial for missing regression test: %+v", env.Findings[0])
	}
	if len(env.Findings) != 2 || env.Findings[1].Title != "delta adv" {
		t.Fatalf("expected Lead Reviewer delta_new_findings still admitted: %+v", env.Findings)
	}

	// Round 3: adds real failing test while claiming PASS -> empirical sandbox catches it and clamps to partial.
	f.WriteFile("calc/calc_test.go", []byte("package calc\n\nimport \"testing\"\n\nfunc TestZero(t *testing.T) {\n\tif Double(0) != 0 { t.Fatal(\"zero\") }\n}\n\nfunc TestDouble(t *testing.T) {\n\tif got := Double(3); got != 6 { t.Fatalf(\"got %d want 6\", got) }\n}\n"))
	stdout.Reset()
	stderr.Reset()
	code = Execute(t.Context(), []string{"reply", env.SessionID, "--input", "-", "--json"}, bytes.NewReader(fixPayload), &stdout, &stderr, Dependencies{
		WorkDir: f.RepoDir, HomeDir: f.HomeDir, CRHome: f.CRHome, Runner: sr,
	})
	if code != protocol.ExitChangesRequested {
		t.Fatalf("round 3 failing empirical test must clamp to exit 10, got %d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
		t.Fatalf("decode r3: %v", err)
	}
	if !strings.Contains(*env.Findings[0].LastReviewerNote, "empirical sandbox test run failed") {
		t.Fatalf("expected empirical test failure note: %+v", env.Findings[0])
	}

	// Round 4: fixes prod code ONLY (test unchanged since Round 3) -> OpenedRound span keeps Round 3 test & approves!
	f.WriteFile("calc/calc.go", []byte("package calc\n\nfunc Double(x int) int { return x * 2 }\n"))
	stdout.Reset()
	stderr.Reset()
	code = Execute(t.Context(), []string{"reply", env.SessionID, "--input", "-", "--json"}, bytes.NewReader(fixPayload), &stdout, &stderr, Dependencies{
		WorkDir: f.RepoDir, HomeDir: f.HomeDir, CRHome: f.CRHome, Runner: sr,
	})
	if code != protocol.ExitApproved {
		t.Fatalf("round 4 should converge to exit 0 APPROVED, got %d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	events := readTelemetryEvents(t, f)
	if countGuardrails(events, telemetry.GuardrailMissingRegressionTest) != 1 || countGuardrails(events, telemetry.GuardrailEmpiricalTestFailed) != 1 {
		t.Fatalf("expected 1 missing_regression_test and 1 empirical_test_failed guardrail event, got events=%+v", events)
	}
}

func TestReplyRevertToOpenedRoundClampsMissingRegressionTest(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("go.mod", []byte("module example.com/revertcheck\n\ngo 1.24\n"))
	f.WriteFile("calc/calc.go", []byte("package calc\n\nfunc Double(x int) int { return x + 1 }\n"))
	f.WriteFile("calc/calc_test.go", []byte("package calc\n\nimport \"testing\"\n\nfunc TestZero(t *testing.T) {\n\tif Double(0) != 0 { t.Fatal(\"zero\") }\n}\n"))
	f.CommitAll("seed")
	f.WriteFile("calc/calc.go", []byte("package calc\n\nfunc Double(x int) int { return x + 1 /* r1 */ }\n"))

	sr := testutil.NewScriptedRunner()
	sr.OnRole("hunter", testutil.ScriptedResponse{
		Result: protocol.RunResult{JSON: []byte(`{"findings":[{"dimension":"correctness","priority":1,"confidence":0.95,"file":"calc/calc.go","start_line":3,"end_line":3,"title":"wrong math","summary":"bug Fix: return x * 2","failure_scenario":"Double(2) returns 3 instead of 4","evidence":"calc/calc.go:3","rule_or_spec_ref":"","verification_level":"new_regression_test"}]}`)},
	})
	sr.OnRole("lead_reviewer", testutil.ScriptedResponse{
		Result: protocol.RunResult{
			JSON:        []byte(`{"finding_updates":[{"finding_id":"F-001","next_status":"fixed","reviewer_note":"looks fixed"}],"delta_new_findings":[],"suppressed_by_precedent":[]}`),
			ResumeToken: "tok-rev",
		},
	})
	sr.OnRoleCall("lead_reviewer", 0, testutil.ScriptedResponse{
		Result: protocol.RunResult{
			JSON:        []byte(`{"new_findings":[{"lenses":["correctness"],"severity":"blocking","file":"calc/calc.go","start_line":3,"end_line":3,"title":"wrong math","summary":"bug Fix: return x * 2","failure_scenario":"Double(2) returns 3 instead of 4","verdict":"confirmed","impact":"correctness","source_cluster_ids":["C-001"],"evidence":"calc/calc.go:3","rule_or_spec_ref":"","requires_verification":true,"verification_level":"new_regression_test"}],"refutations":[],"merges":[],"suppressed_by_precedent":[]}`),
			ResumeToken: "tok-rev-1",
		},
	})

	var stdout, stderr bytes.Buffer
	code := Execute(t.Context(), []string{"start", "--no-exec-verify", "--json"}, nil, &stdout, &stderr, Dependencies{
		WorkDir: f.RepoDir, HomeDir: f.HomeDir, CRHome: f.CRHome, Runner: sr,
	})
	if code != protocol.ExitChangesRequested {
		t.Fatalf("start expected exit 10, got %d stderr=%s", code, stderr.String())
	}
	var env protocol.SessionEnvelope
	if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
		t.Fatalf("decode start: %v", err)
	}
	fixPayload, _ := json.Marshal(protocol.ReplyPayload{
		Responses: []protocol.FindingResponse{{
			FindingID: "F-001", Action: protocol.ReplyActionFix, Summary: "fix",
			Verification: &protocol.VerificationEvidence{Command: "go test ./calc", OutputSummary: "PASS"},
		}},
	})

	// Round 2: modify test file (still missing fix -> partial).
	sr.OnRoleCall("lead_reviewer", 1, testutil.ScriptedResponse{
		Result: protocol.RunResult{
			JSON:        []byte(`{"finding_updates":[{"finding_id":"F-001","next_status":"partial","reviewer_note":"incomplete"}],"delta_new_findings":[],"suppressed_by_precedent":[]}`),
			ResumeToken: "tok-rev-2",
		},
	})
	f.WriteFile("calc/calc_test.go", []byte("package calc\n\nimport \"testing\"\n\nfunc TestZero(t *testing.T) {\n\tif Double(0) != 0 { t.Fatal(\"zero\") }\n}\n\nfunc TestTmp(t *testing.T) {}\n"))
	stdout.Reset()
	stderr.Reset()
	code = Execute(t.Context(), []string{"reply", env.SessionID, "--input", "-", "--json"}, bytes.NewReader(fixPayload), &stdout, &stderr, Dependencies{
		WorkDir: f.RepoDir, HomeDir: f.HomeDir, CRHome: f.CRHome, Runner: sr,
	})
	if code != protocol.ExitChangesRequested {
		t.Fatalf("round 2 expected exit 10, got %d", code)
	}

	// Round 3: revert workspace back to Round 1 tree (removing TestTmp).
	// Single-round delta touches calc_test.go, but cumulative diff since opened_round=1 is empty -> MUST clamp partial (F-012).
	f.WriteFile("calc/calc_test.go", []byte("package calc\n\nimport \"testing\"\n\nfunc TestZero(t *testing.T) {\n\tif Double(0) != 0 { t.Fatal(\"zero\") }\n}\n"))
	stdout.Reset()
	stderr.Reset()
	code = Execute(t.Context(), []string{"reply", env.SessionID, "--input", "-", "--json"}, bytes.NewReader(fixPayload), &stdout, &stderr, Dependencies{
		WorkDir: f.RepoDir, HomeDir: f.HomeDir, CRHome: f.CRHome, Runner: sr,
	})
	if code != protocol.ExitChangesRequested {
		t.Fatalf("round 3 revert to opened_round must clamp to exit 10, got %d stdout=%s", code, stdout.String())
	}
	if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
		t.Fatalf("decode r3: %v", err)
	}
	if env.Findings[0].Status != protocol.FindingStatusPartial || !strings.Contains(*env.Findings[0].LastReviewerNote, "missing regression test") {
		t.Fatalf("expected F-001 clamped partial after revert to openTree: %+v", env.Findings[0])
	}
}
