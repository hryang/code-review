package cli

import (
	"bytes"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/replay"
	"github.com/hryang/code-review/internal/telemetry"
	"github.com/hryang/code-review/internal/testutil"
)

const spec21FakeSecret = "sk-SPEC21FAKESECRET123456789" //nolint:gosec // G101: fake test credential

func seedSpec21TelemetryRepo(t *testing.T, f *testutil.RepoFixture) {
	t.Helper()
	f.WriteFile("GLOSSARY.md", []byte("# Glossary\n\nDomain terms for telemetry test.\n"))
	f.WriteFile("CODING_STANDARDS.md", []byte("# Standards\n\nKeep state writes atomic.\n"))
	f.WriteFile("docs/adr/0001-base.md", []byte("# ADR-0001 Base\n\nKeep the committed design trade-off.\n"))
	f.WriteFile("docs/specs/21-demo/spec.md", []byte("# Spec 21 Demo\n\n## Requirements\n\nBase requirement.\n"))
	f.WriteFile("pkg/a/a.go", []byte("package a\n\nfunc A() int { return 1 }\n"))
	f.CommitAll("seed spec21 repo")

	f.WriteFile("docs/specs/21-demo/spec.md", []byte("# Spec 21 Demo\n\n## Requirements\n\nUpdated requirement for architecture signal.\n"))
	f.WriteFile("pkg/a/a.go", []byte("package a\n\nfunc A() int { return 2 }\n"))
}

func newSpec21ScriptedRunner(t *testing.T) *testutil.ScriptedRunner {
	t.Helper()
	sr := testutil.NewScriptedRunner()
	for _, role := range []string{"spec", "standards", "correctness", "simplification", "security"} {
		sr.OnRole(role, testutil.ScriptedResponse{Result: protocol.RunResult{
			Output: "## " + role + "\nRAW_LENS_REPORT_MARKER unauth\ntoken=" + spec21FakeSecret + "\n",
		}})
	}
	sr.OnRole("architecture", testutil.ScriptedResponse{Result: protocol.RunResult{
		Output: "## architecture\nArchitecture report\napi_key: " + spec21FakeSecret + "\n",
	}})
	sr.OnRole("verification", testutil.ScriptedResponse{Result: protocol.RunResult{Output: "## verification\nNo issues.\n"}})
	sr.OnRoleCall("lead_reviewer", 0, testutil.ScriptedResponse{Result: protocol.RunResult{
		JSON: []byte(`{
			"new_findings": [
				{"lenses":["correctness"],"severity":"blocking","file":"pkg/a/a.go","start_line":10,"end_line":10,"title":"Near duplicate A","summary":"s1","evidence":"pkg/a/a.go:10","rule_or_spec_ref":"","requires_verification":false,"verification_level":"none"},
				{"lenses":["architecture"],"severity":"blocking","file":"pkg/a/a.go","start_line":12,"end_line":12,"title":"Cross boundary B","summary":"s2","evidence":"docs/adr/0001-base.md and pkg/a/a.go:12","rule_or_spec_ref":"","requires_verification":false,"verification_level":"none"},
				{"lenses":["architecture"],"severity":"blocking","file":"pkg/a/a.go","start_line":100,"end_line":100,"title":"Single file C","summary":"s3","evidence":"pkg/a/a.go:100","rule_or_spec_ref":"","requires_verification":false,"verification_level":"none"}
			],
			"suppressed_by_precedent": []
		}`),
	}})
	sr.OnRoleCall("lead_reviewer", 1, testutil.ScriptedResponse{Result: protocol.RunResult{
		JSON: []byte(`{
			"finding_updates": [
				{"finding_id":"F-001","next_status":"fixed","reviewer_note":"fixed 1"},
				{"finding_id":"F-002","next_status":"fixed","reviewer_note":"fixed 2"},
				{"finding_id":"F-003","next_status":"fixed","reviewer_note":"fixed 3"}
			],
			"delta_new_findings": [],
			"suppressed_by_precedent": []
		}`),
	}})
	return sr
}

func TestSpec21ProfilingTelemetryOutcomesReplayCaptureAndZeroWrite(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	seedSpec21TelemetryRepo(t, f)
	f.WriteConfig("lenses:\n  simplification:\n    enabled: true\n")
	t.Setenv(replay.EnvVar, "1")

	sr := newSpec21ScriptedRunner(t)
	workspace := f.SnapshotRealGitState()

	// Round 1: starts ACTIVE with 3 blocking findings.
	code, stdout, stderr := runSpec15CLI(t, f, sr, "start", "--spec", "docs/specs/21-demo/spec.md", "--no-exec-verify", "--json")
	if code != protocol.ExitChangesRequested {
		t.Fatalf("start exit=%d want 10 stderr=%s stdout=%s", code, stderr, stdout)
	}
	var startEnv protocol.SessionEnvelope
	if err := json.Unmarshal([]byte(stdout), &startEnv); err != nil {
		t.Fatalf("unmarshal start envelope: %v", err)
	}
	sessionID := startEnv.SessionID

	// Round 2: fix every finding through real orchestrator ReplyRound (no file edit needed;
	// keeping delta lines at 0 avoids the heavy-rewrite final-sweep call).
	payload := protocol.ReplyPayload{Responses: []protocol.FindingResponse{
		{FindingID: "F-001", Action: protocol.ReplyActionFix, Summary: "fixed 1"},
		{FindingID: "F-002", Action: protocol.ReplyActionFix, Summary: "fixed 2"},
		{FindingID: "F-003", Action: protocol.ReplyActionFix, Summary: "fixed 3"},
	}}
	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	var replyOut, replyErr bytes.Buffer
	replyCode := Execute(t.Context(), []string{"reply", sessionID, "--input", "-", "--json"}, bytes.NewReader(payloadBytes), &replyOut, &replyErr, Dependencies{
		WorkDir:       f.RepoDir,
		HomeDir:       f.HomeDir,
		CRHome:        f.CRHome,
		RunnerFactory: func(string) (protocol.Runner, error) { return sr, nil },
	})
	if replyCode != protocol.ExitApproved {
		t.Fatalf("reply exit=%d want 0 stderr=%s stdout=%s", replyCode, replyErr.String(), replyOut.String())
	}
	f.AssertWorkspaceUntouched(workspace)
	f.AssertGitIndexAndHeadUntouched(workspace)

	// Telemetry events: prompt section bytes, lead funnel/reason fields.
	events := readTelemetryEvents(t, f)
	var (
		archEv     *telemetry.RunnerInvocationPayload
		corrEv     *telemetry.RunnerInvocationPayload
		leadEvents []telemetry.RunnerInvocationPayload
	)
	for i := range events {
		ev := events[i]
		if ev.EventType != telemetry.EventTypeRunnerInvocation || ev.RunnerInvocation == nil {
			continue
		}
		switch ev.RunnerInvocation.Role {
		case "architecture":
			archEv = ev.RunnerInvocation
		case "correctness":
			corrEv = ev.RunnerInvocation
		case "lead_reviewer":
			leadEvents = append(leadEvents, *ev.RunnerInvocation)
		}
	}
	if archEv == nil || corrEv == nil || len(leadEvents) < 2 {
		t.Fatalf("missing expected invocation events (arch=%v corr=%v lead=%d)", archEv != nil, corrEv != nil, len(leadEvents))
	}
	if archEv.PromptAuthorityBytes == nil || *archEv.PromptAuthorityBytes == 0 {
		t.Errorf("architecture prompt_authority_bytes missing/zero: %+v", archEv)
	}
	if archEv.PromptPayloadBytes == nil || *archEv.PromptPayloadBytes == 0 {
		t.Errorf("architecture prompt_payload_bytes missing/zero: %+v", archEv)
	}
	if corrEv.PromptPayloadBytes == nil || *corrEv.PromptPayloadBytes == 0 {
		t.Errorf("correctness prompt_payload_bytes missing/zero: %+v", corrEv)
	}
	if corrEv.PromptGlobalHeaderBytes == nil || *corrEv.PromptGlobalHeaderBytes == 0 {
		t.Errorf("prompt_global_header_bytes missing/zero for sharded static lens: %+v", corrEv)
	}
	lead1, lead2 := leadEvents[0], leadEvents[1]
	if lead1.PromptPayloadBytes == nil || *lead1.PromptPayloadBytes == 0 {
		t.Errorf("lead round1 prompt_payload_bytes missing/zero: %+v", lead1)
	}
	if lead1.LeadRawCandidates == nil || *lead1.LeadRawCandidates == 0 {
		t.Errorf("lead_merged_findings raw candidates missing/zero: %+v", lead1)
	}
	if lead1.LeadValidCandidates == nil || lead1.LeadRawCandidates == nil || *lead1.LeadValidCandidates > *lead1.LeadRawCandidates {
		t.Errorf("lead_valid_candidates invalid: raw=%v valid=%v", lead1.LeadRawCandidates, lead1.LeadValidCandidates)
	}
	if lead1.LeadClusters == nil || *lead1.LeadClusters == 0 {
		t.Errorf("lead_clusters missing/zero: %+v", lead1)
	}
	if lead1.LeadMergedFindings == nil || *lead1.LeadMergedFindings != 3 {
		t.Errorf("lead_merged_findings = %v, want 3", lead1.LeadMergedFindings)
	}
	if lead1.LeadAdvisoryDropped == nil || *lead1.LeadAdvisoryDropped != 1 {
		t.Errorf("lead_advisory_dropped = %d, want 1 (pre-funnel duplicate fallback noise)", *lead1.LeadAdvisoryDropped)
	}
	if lead1.LeadTierReason != "heavy_source_candidate" {
		t.Errorf("lead round1 lead_tier_reason = %q, want heavy_source_candidate", lead1.LeadTierReason)
	}
	if lead2.PromptLedgerBytes == nil || *lead2.PromptLedgerBytes == 0 {
		t.Errorf("lead round2 prompt_ledger_bytes missing/zero: %+v", lead2)
	}
	if lead2.PromptPayloadBytes == nil || *lead2.PromptPayloadBytes == 0 {
		t.Errorf("lead round2 prompt_payload_bytes missing/zero: %+v", lead2)
	}
	if lead2.LeadTierReason == "" {
		t.Errorf("lead round2 lead_tier_reason missing: %+v", lead2)
	}

	// Outcomes: near duplicate, architecture cross-boundary, and late blocking metrics.
	outcomes := readTelemetryOutcomes(t, f)
	if len(outcomes) != 1 {
		t.Fatalf("outcomes count = %d, want 1", len(outcomes))
	}
	out := outcomes[0]
	if out.NearDuplicatePairs == nil || *out.NearDuplicatePairs != 1 {
		t.Errorf("near_duplicate_pairs = %v, want 1", out.NearDuplicatePairs)
	}
	if out.NearDuplicateRate == nil || math.Abs(*out.NearDuplicateRate-1.0/3.0) > 1e-9 {
		t.Errorf("near_duplicate_rate = %v, want 1/3", out.NearDuplicateRate)
	}
	if out.ArchCrossBoundaryRate == nil || math.Abs(*out.ArchCrossBoundaryRate-0.5) > 1e-9 {
		t.Errorf("arch_cross_boundary_rate = %v, want 0.5", out.ArchCrossBoundaryRate)
	}
	if out.LateBlockingFindings == nil || *out.LateBlockingFindings != 0 {
		t.Errorf("late_blocking_findings = %v, want 0", out.LateBlockingFindings)
	}

	// Replay capture: raw reports + lead input/output persisted atomically under replay/.
	replayDir := filepath.Join(f.Layout().WorktreeStateDir, "sessions", sessionID, replay.DirName)
	if _, statErr := os.Stat(replayDir); statErr != nil {
		t.Fatalf("expected replay dir %s: %v", replayDir, statErr)
	}
	bundle, err := replay.LoadBundle(f.OpenRepoRoot(), sessionID)
	if err != nil {
		t.Fatalf("LoadBundle: %v", err)
	}
	if len(bundle.Rounds) != 2 {
		t.Fatalf("captured rounds = %d, want 2", len(bundle.Rounds))
	}
	if len(bundle.Rounds[0].LensReports) == 0 {
		t.Fatal("round 1 raw lens reports not captured")
	}
	if len(bundle.Rounds[0].CandidateClusters) == 0 {
		t.Fatal("round 1 candidate cluster snapshot not captured")
	}
	if len(bundle.Rounds[0].LeadExchanges) == 0 || len(bundle.Rounds[1].LeadExchanges) == 0 {
		t.Fatalf("missing lead exchanges: r1=%d r2=%d", len(bundle.Rounds[0].LeadExchanges), len(bundle.Rounds[1].LeadExchanges))
	}
	raw, err := json.Marshal(bundle.Rounds)
	if err != nil {
		t.Fatalf("marshal replay rounds: %v", err)
	}
	if strings.Contains(string(raw), spec21FakeSecret) {
		t.Fatalf("replay bundle leaked fake secret: %s", string(raw))
	}
	if !strings.Contains(string(raw), "RAW_LENS_REPORT_MARKER") {
		t.Fatalf("replay bundle missing raw lens report marker")
	}
	// Verify no secret bytes exist anywhere under replay/.
	err = filepath.WalkDir(replayDir, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() {
			return walkErr
		}
		data, readErr := os.ReadFile(path) //nolint:gosec // G122: bounded walk over test-owned temp replay directory
		if readErr != nil {
			return readErr
		}
		if strings.Contains(string(data), spec21FakeSecret) {
			t.Errorf("replay artifact %s leaked secret", path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk replay dir: %v", err)
	}
}

func TestSpec21ReplayCaptureDisabledByDefaultAndNoTelemetry(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  string
		args []string
	}{
		{name: "default off", env: "", args: []string{"start", "--spec", "docs/specs/21-demo/spec.md", "--no-exec-verify", "--json"}},
		{name: "env on but no-telemetry", env: "1", args: []string{"--no-telemetry", "start", "--spec", "docs/specs/21-demo/spec.md", "--no-exec-verify", "--json"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := testutil.NewRepoFixture(t)
			seedSpec21TelemetryRepo(t, f)
			t.Setenv(replay.EnvVar, tc.env)
			sr := newSpec21ScriptedRunner(t)
			code, stdout, stderr := runSpec15CLI(t, f, sr, tc.args...)
			if code != protocol.ExitChangesRequested {
				t.Fatalf("start exit=%d stderr=%s stdout=%s", code, stderr, stdout)
			}
			var env protocol.SessionEnvelope
			if err := json.Unmarshal([]byte(stdout), &env); err != nil {
				t.Fatalf("unmarshal envelope: %v", err)
			}
			replayDir := filepath.Join(f.Layout().WorktreeStateDir, "sessions", env.SessionID, replay.DirName)
			if _, err := os.Stat(replayDir); !os.IsNotExist(err) {
				t.Fatalf("replay dir must not be created, stat err=%v", err)
			}
		})
	}
}

func TestSpec21ReplayCaptureFileLimitDiagnosticDoesNotAlterExitCode(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	seedSpec21TelemetryRepo(t, f)
	t.Setenv(replay.EnvVar, "1")

	sr := newSpec21ScriptedRunner(t)
	sr.OnRole("correctness", testutil.ScriptedResponse{Result: protocol.RunResult{
		Output: "## correctness\n" + strings.Repeat("oversized report line\n", 30000),
	}})
	sr.OnRole("lead_reviewer", testutil.ScriptedResponse{Result: protocol.RunResult{
		JSON: []byte(`{"new_findings":[],"suppressed_by_precedent":[]}`),
	}})
	code, stdout, stderr := runSpec15CLI(t, f, sr, "start", "--spec", "docs/specs/21-demo/spec.md", "--no-exec-verify", "--json")
	if code != protocol.ExitChangesRequested {
		t.Fatalf("start exit=%d stderr=%s stdout=%s", code, stderr, stdout)
	}
	if !strings.Contains(stderr, "replay capture:") {
		t.Fatalf("expected one-line replay capture diagnostic, stderr=%q", stderr)
	}
	lines := strings.Split(strings.TrimSpace(stderr), "\n")
	replayLines := 0
	for _, line := range lines {
		if strings.HasPrefix(line, "replay capture:") {
			replayLines++
		}
	}
	if replayLines != 1 {
		t.Fatalf("expected exactly 1 replay capture diagnostic line, got %d: %q", replayLines, stderr)
	}
	if strings.Contains(stderr, "oversized report line") {
		t.Fatalf("diagnostic must not leak report content: %q", stderr)
	}
}
