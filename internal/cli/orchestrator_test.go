package cli

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/testutil"
)

func TestStartAndReplyDefaultOrchestratorViaRunnerSeam(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteConfig("lenses:\n  spec:\n    model: gemini-helium-high\n  architecture:\n    model: gemini-4-carbon-high\n  security:\n    model: gemini-helium-high\n")
	f.WriteFile("rfcs/auth-flow.md", []byte("# Auth Flow Spec\nValidate tokens.\n"))
	f.WriteFile("auth/token.go", []byte("package auth\n\n// Valid reports whether t is a non-empty token.\nfunc Valid(t string) bool {\n\treturn true\n}\n"))
	realState := f.SnapshotRealGitState()

	sr := testutil.NewScriptedRunner()
	sr.OnRole("hunter", testutil.ScriptedResponse{
		Result: protocol.RunResult{
			JSON: []byte(`{"findings":[{"dimension":"correctness","priority":1,"confidence":0.95,"file":"auth/token.go","start_line":5,"end_line":5,"title":"stub token validation","summary":"validation always returns true Fix: validate non-empty token","failure_scenario":"empty token accepted as valid","evidence":"auth/token.go:5","rule_or_spec_ref":"","verification_level":"new_regression_test"}]}`),
		},
	})
	sr.OnRole("verification", testutil.ScriptedResponse{
		Result: protocol.RunResult{Output: "## Verification\nChecked.\n"},
	})
	sr.OnRoleCall("lead_reviewer", 0, testutil.ScriptedResponse{
		Result: protocol.RunResult{
			JSON:        []byte(`{"new_findings":[{"lenses":["spec","correctness"],"severity":"blocking","file":"auth/token.go","start_line":5,"end_line":5,"title":"Always returns true","summary":"Token check is stubbed Fix: validate non-empty token","failure_scenario":"empty token accepted as valid","verdict":"confirmed","impact":"correctness","source_cluster_ids":["C-001"],"evidence":"auth/token.go:5 return true","rule_or_spec_ref":"rfcs/auth-flow.md","requires_verification":true,"verification_level":"existing_checks"}],"refutations":[],"merges":[],"suppressed_by_precedent":[]}`),
			ResumeToken: "tok_cli_1",
		},
	})
	sr.OnRoleCall("lead_reviewer", 1, testutil.ScriptedResponse{
		Result: protocol.RunResult{
			JSON:        []byte(`{"finding_updates":[{"finding_id":"F-001","next_status":"fixed","reviewer_note":"verified"}],"delta_new_findings":[],"suppressed_by_precedent":[]}`),
			ResumeToken: "tok_cli_2",
		},
	})

	now := time.Date(2026, 12, 22, 15, 0, 0, 0, time.UTC)
	var stdout, stderr bytes.Buffer
	code := Execute(t.Context(), []string{"start", "--json"}, nil, &stdout, &stderr, Dependencies{
		WorkDir: f.RepoDir,
		HomeDir: f.HomeDir,
		CRHome:  f.CRHome,
		Runner:  sr,
		Now:     func() time.Time { return now },
	})
	if code != protocol.ExitChangesRequested {
		t.Fatalf("expected exit 10, got %d (stderr=%s)", code, stderr.String())
	}

	var startEnv protocol.SessionEnvelope
	if err := json.Unmarshal(stdout.Bytes(), &startEnv); err != nil {
		t.Fatalf("invalid start JSON: %v\nraw=%s", err, stdout.String())
	}
	if startEnv.ResolvedSpecPath != "rfcs/auth-flow.md" {
		t.Fatalf("expected resolved_spec_path rfcs/auth-flow.md, got %q", startEnv.ResolvedSpecPath)
	}
	if len(startEnv.Findings) != 1 || startEnv.Findings[0].ID != "F-001" {
		t.Fatalf("unexpected findings: %+v", startEnv.Findings)
	}
	if sr.CallCount("hunter") != 1 {
		t.Fatalf("expected hunter to run once, got hunter=%d", sr.CallCount("hunter"))
	}

	// Verify hunter received JSONSchema and <cr_hunter prompt through the real CLI wiring.
	for _, req := range sr.RequestsForRole("hunter") {
		if req.JSONSchema == "" || !strings.Contains(req.Prompt, "<cr_hunter") {
			t.Fatalf("hunter request missing JSONSchema or <cr_hunter tag via CLI seam")
		}
	}

	// Fix and reply using the default orchestrator (deps.Orchestrator == nil).
	f.WriteFile("auth/token.go", []byte("package auth\n\n// Valid reports whether t is a non-empty token.\nfunc Valid(t string) bool {\n\treturn t != \"\"\n}\n"))
	round2State := f.SnapshotRealGitState()
	payload, err := json.Marshal(protocol.ReplyPayload{
		Responses: []protocol.FindingResponse{
			{
				FindingID: "F-001",
				Action:    protocol.ReplyActionFix,
				Summary:   "Reject empty token",
				Verification: &protocol.VerificationEvidence{
					Command:       "go test ./auth/...",
					OutputSummary: "PASS",
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("marshal reply payload: %v", err)
	}

	stdout.Reset()
	stderr.Reset()
	replyCode := Execute(t.Context(), []string{"reply", startEnv.SessionID, "--input", "-", "--json"}, bytes.NewReader(payload), &stdout, &stderr, Dependencies{
		WorkDir: f.RepoDir,
		HomeDir: f.HomeDir,
		CRHome:  f.CRHome,
		Runner:  sr,
		Now:     func() time.Time { return now.Add(time.Minute) },
	})
	if replyCode != protocol.ExitApproved {
		t.Fatalf("expected exit 0 after reply fix, got %d (stderr=%s)", replyCode, stderr.String())
	}

	var replyEnv protocol.SessionEnvelope
	if err := json.Unmarshal(stdout.Bytes(), &replyEnv); err != nil {
		t.Fatalf("invalid reply JSON: %v\nraw=%s", err, stdout.String())
	}
	if replyEnv.SessionStatus != protocol.SessionStatusApproved {
		t.Fatalf("expected APPROVED, got %+v", replyEnv)
	}

	leadRound2 := sr.RequestsForRole("lead_reviewer")[1]
	if leadRound2.ResumeToken != "" || !leadRound2.Ephemeral {
		t.Fatalf("expected stateless round 2 lead reviewer (empty ResumeToken, Ephemeral=true), got token=%q ephemeral=%t", leadRound2.ResumeToken, leadRound2.Ephemeral)
	}
	if !strings.Contains(leadRound2.Prompt, "F-001") {
		t.Fatalf("expected F-001 in round 2 prompt")
	}

	f.AssertWorkspaceUntouched(round2State)
	f.AssertGitIndexAndHeadUntouched(realState)
}
