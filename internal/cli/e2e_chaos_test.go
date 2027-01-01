package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/session"
	"github.com/hryang/code-review/internal/telemetry"
	"github.com/hryang/code-review/internal/testutil"
)

func TestE2EFullNineStepJourney(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteConfig("lenses:\n  spec:\n    model: gemini-helium-high\n  architecture:\n    model: gemini-4-carbon-high\n  security:\n    model: gemini-helium-high\n")

	// Prepare isolated HOME with .gemini/config and pre-existing third-party /code-review skill.
	geminiConfigDir := filepath.Join(f.HomeDir, ".gemini", "config")
	if err := os.MkdirAll(geminiConfigDir, 0o750); err != nil {
		t.Fatalf("create .gemini/config: %v", err)
	}
	thirdPartyDir := filepath.Join(f.HomeDir, ".agents", "skills", "code-review")
	if err := os.MkdirAll(thirdPartyDir, 0o750); err != nil {
		t.Fatalf("create third-party skill dir: %v", err)
	}
	thirdPartyFile := filepath.Join(thirdPartyDir, "SKILL.md")
	const thirdPartyContent = "# Third-Party Code Review Skill\n"
	if err := os.WriteFile(thirdPartyFile, []byte(thirdPartyContent), 0o600); err != nil {
		t.Fatalf("write third-party skill: %v", err)
	}

	// Setup repository with spec doc, ADR, Go package, and src/hot-path file.
	f.WriteFile("docs/specs/cache-feature.md", []byte("# Cache Feature Spec\nThread-safe cache.\n"))
	f.WriteFile("docs/adr/0001-helper-style.md", []byte("# ADR-0001: Keep helper minimal\nSimple helper allowed.\n"))
	f.WriteFile("pkg/store/cache.go", []byte("package store\n\nfunc Set(m map[string]string, k, v string) {\n\tm[k] = v\n}\n"))
	f.WriteFile("pkg/store/helper.go", []byte("package store\n\nfunc Id(s string) string { return s }\n"))
	f.WriteFile("src/hot-path/query.go", []byte("package hotpath\n\nfunc Query(col string) string {\n\treturn \"SELECT \" + col + \" FROM t\"\n}\n"))
	f.CommitAll("seed project")

	// Dirty workspace relative to HEAD (touch spec doc too so Tier-3 auto-discovery activates spec lens).
	f.WriteFile("docs/specs/cache-feature.md", []byte("# Cache Feature Spec\nThread-safe cache with race-free updates.\n"))
	f.WriteFile("pkg/store/cache.go", []byte("package store\n\nfunc Set(m map[string]string, k, v string) {\n\tm[k] = v\n}\n// updated\n"))
	f.WriteFile("pkg/store/helper.go", []byte("package store\n\nfunc Id(s string) string { return s }\n// helper\n"))
	f.WriteFile("src/hot-path/query.go", []byte("package hotpath\n\nfunc Query(col string) string {\n\treturn \"SELECT \" + col + \" FROM t WHERE id = $1\"\n}\n"))
	realState := f.SnapshotRealGitState()

	now := time.Date(2026, 12, 22, 16, 0, 0, 0, time.UTC)
	sr := testutil.NewScriptedRunner()
	var verifyDirs []string

	sr.OnRoleFunc("hunter", func(_ context.Context, req protocol.RunRequest, _ int) (protocol.RunResult, error) {
		if !strings.Contains(req.Prompt, "<cr_hunter") {
			t.Errorf("hunter missing <cr_hunter")
		}
		if req.SandboxMode != protocol.SandboxRepoReadOnly {
			t.Errorf("hunter sandbox=%q, want repo-readonly", req.SandboxMode)
		}
		if req.JSONSchema == "" {
			t.Errorf("hunter must receive JSONSchema")
		}
		return protocol.RunResult{
			JSON:   []byte(`{"findings":[{"dimension":"correctness","priority":1,"confidence":0.9,"file":"src/hot-path/query.go","start_line":3,"end_line":5,"title":"Raw SQL assembly","summary":"Review SQL query construction Fix: parameterize SQL query","failure_scenario":"column input concatenated into SQL string allowing injection","evidence":"src/hot-path/query.go:4","rule_or_spec_ref":"","verification_level":"none"}]}`),
			Tokens: protocol.TokenUsage{InputTokens: 120, OutputTokens: 40},
		}, nil
	})
	sr.OnRole("spec_contract", testutil.ScriptedResponse{
		Result: protocol.RunResult{JSON: []byte(`{"findings":[]}`)},
	})
	sr.OnRoleFunc("verification", func(_ context.Context, req protocol.RunRequest, _ int) (protocol.RunResult, error) {
		verifyDirs = append(verifyDirs, req.WorkDir)
		if req.SandboxMode != protocol.SandboxEphemeralWorktreeExec {
			t.Errorf("verification sandbox mode=%q, want ephemeral-worktree-exec", req.SandboxMode)
		}
		if !strings.HasPrefix(filepath.Base(req.WorkDir), "cr-verify-") {
			t.Errorf("verification workdir=%q does not have cr-verify- prefix", req.WorkDir)
		}
		if !strings.Contains(req.Prompt, "<cr_test_topology>") {
			t.Errorf("verification prompt missing <cr_test_topology>")
		}
		return protocol.RunResult{
			Output: "## verification\nTargeted check executed.\n",
			Tokens: protocol.TokenUsage{InputTokens: 90, OutputTokens: 30},
		}, nil
	})

	// Lead Reviewer scripts for Session 1 (Round 1 + 4 eligible replies + heavy-rewrite final sweep)
	// and Session 2 (Round 1 suppressed by newly accepted precedent).
	sr.OnRoleCall("lead_reviewer", 0, testutil.ScriptedResponse{
		Result: protocol.RunResult{
			JSON: []byte(`{
				"new_findings": [
					{"lenses":["correctness","verification"],"severity":"blocking","file":"pkg/store/cache.go","start_line":3,"end_line":5,"title":"Unsynchronized map write","summary":"Concurrent writes race Fix: serialize writes with a lock","failure_scenario":"two goroutines write the shared map concurrently and crash","verdict":"confirmed","impact":"crash","source_cluster_ids":["C-001"],"evidence":"pkg/store/cache.go:4","rule_or_spec_ref":"docs/specs/cache-feature.md","requires_verification":true,"verification_level":"existing_checks"},
					{"lenses":["standards"],"severity":"blocking","file":"src/hot-path/query.go","start_line":3,"end_line":5,"title":"Manual SQL concat in hot path","summary":"Concatenated SQL Fix: parameterize SQL query","failure_scenario":"column input concatenated into SQL string allowing injection","verdict":"confirmed","impact":"security","source_cluster_ids":["C-001"],"evidence":"src/hot-path/query.go:4","rule_or_spec_ref":"CODING_STANDARDS.md","requires_verification":false,"verification_level":"none"},
					{"lenses":["simplification"],"severity":"blocking","file":"pkg/store/helper.go","start_line":3,"end_line":3,"title":"Trivial wrapper helper","summary":"Consider inlining Fix: inline the trivial wrapper","failure_scenario":"extra indirection obscures helper behavior","verdict":"confirmed","impact":"maintainability","source_cluster_ids":["C-001"],"evidence":"pkg/store/helper.go:3","rule_or_spec_ref":"docs/adr/0001-helper-style.md","requires_verification":false,"verification_level":"none"}
				],
				"refutations": [],
				"merges": [],
				"suppressed_by_precedent": []
			}`),
			ResumeToken: fmt.Sprintf("e2e-resume-%d", 1),
			Tokens:      protocol.TokenUsage{InputTokens: 300, OutputTokens: 150},
		},
	})
	// Reply 1 (Round 2): F-001 blocked by missing verification; F-002 & F-003 stay open/partial.
	sr.OnRoleCall("lead_reviewer", 1, testutil.ScriptedResponse{
		Result: protocol.RunResult{
			JSON: []byte(`{
				"finding_updates": [
					{"finding_id":"F-002","next_status":"partial","reviewer_note":"still concatenated"},
					{"finding_id":"F-003","next_status":"open","reviewer_note":"needs justification"}
				],
				"delta_new_findings": [],
				"suppressed_by_precedent": []
			}`),
			ResumeToken: fmt.Sprintf("e2e-resume-%d", 2),
		},
	})
	// Reply 2 (Round 3): F-002 blocked by empty rebuttal; F-001 fixed; F-003 stays open.
	sr.OnRoleCall("lead_reviewer", 2, testutil.ScriptedResponse{
		Result: protocol.RunResult{
			JSON: []byte(`{
				"finding_updates": [
					{"finding_id":"F-001","next_status":"fixed","reviewer_note":"mutex verified"},
					{"finding_id":"F-003","next_status":"open","reviewer_note":"cite ADR"}
				],
				"delta_new_findings": [],
				"suppressed_by_precedent": []
			}`),
			ResumeToken: fmt.Sprintf("e2e-resume-%d", 3),
		},
	})
	// Reply 3 (Round 4): F-003 valid rebuttal accepted with nominate_precedent; untouched line nitpick filtered by Delta Scope Lock.
	sr.OnRoleCall("lead_reviewer", 3, testutil.ScriptedResponse{
		Result: protocol.RunResult{
			JSON: []byte(`{
				"finding_updates": [
					{"finding_id":"F-002","next_status":"open","reviewer_note":"still hot-path concat"},
					{"finding_id":"F-003","next_status":"rebuttal_accepted","reviewer_note":"ADR-0001 permits minimal helper","nominate_precedent":{"suggested_id":"helper-minimal-adr","kind":"exemption","suggested_scope":["pkg/store/**"],"rationale":"ADR-0001 permits minimal Id helper"}}
				],
				"delta_new_findings": [
					{"lenses":["standards"],"severity":"blocking","file":"README.md","start_line":1,"end_line":1,"title":"Untouched README nitpick","summary":"Should be filtered","evidence":"README.md:1","rule_or_spec_ref":"","requires_verification":false,"is_downstream_breakage":false}
				],
				"suppressed_by_precedent": []
			}`),
			ResumeToken: fmt.Sprintf("e2e-resume-%d", 4),
		},
	})
	// Reply 4 (Round 5): F-002 marked fixed -> triggers heavy-rewrite final sweep!
	sr.OnRoleCall("lead_reviewer", 4, testutil.ScriptedResponse{
		Result: protocol.RunResult{
			JSON: []byte(`{
				"finding_updates": [
					{"finding_id":"F-002","next_status":"fixed","reviewer_note":"rewritten"}
				],
				"delta_new_findings": [],
				"suppressed_by_precedent": []
			}`),
			ResumeToken: fmt.Sprintf("e2e-resume-%d", 5),
		},
	})
	// Heavy-rewrite final sweep (IsFinalCheck: true) -> introduces F-004 on src/hot-path/query.go.
	sr.OnRoleCall("lead_reviewer", 5, testutil.ScriptedResponse{
		Result: protocol.RunResult{
			JSON: []byte(`{
				"finding_updates": [],
				"delta_new_findings": [
					{"lenses":["standards"],"severity":"blocking","file":"src/hot-path/query.go","start_line":3,"end_line":10,"title":"Manual SQL concat persists in rewritten hot path","summary":"Still constructs SQL manually","evidence":"src/hot-path/query.go:4","rule_or_spec_ref":"CODING_STANDARDS.md","requires_verification":false,"is_downstream_breakage":false}
				],
				"suppressed_by_precedent": []
			}`),
			ResumeToken: fmt.Sprintf("e2e-resume-%d", 6),
		},
	})
	// Session 2 Round 1: newly accepted precedent suppresses the hot-path manual SQL finding!
	sr.OnRoleCall("lead_reviewer", 6, testutil.ScriptedResponse{
		Result: protocol.RunResult{
			JSON: []byte(`{
				"new_findings": [],
				"refutations": [],
				"merges": [],
				"suppressed_by_precedent": [
					{"cluster_id":"C-001","precedent_id":"esc-sess-20261222-01-f-004","lens":"standards","reason":"exempted by accepted hot-path precedent"}
				]
			}`),
			ResumeToken: fmt.Sprintf("e2e-resume-%d", 7),
			Tokens:      protocol.TokenUsage{InputTokens: 220, OutputTokens: 80},
		},
	})

	deps := func(offset time.Duration) *Dependencies {
		return &Dependencies{
			WorkDir: f.RepoDir,
			HomeDir: f.HomeDir,
			CRHome:  f.CRHome,
			Runner:  sr,
			Now:     func() time.Time { return now.Add(offset) },
		}
	}

	// Step 1: cr skill setup
	var out, errBuf bytes.Buffer
	if code := Execute(t.Context(), []string{"skill", "setup", "--json"}, nil, &out, &errBuf, *deps(0)); code != protocol.ExitApproved {
		t.Fatalf("step 1 skill setup exit=%d stderr=%s", code, errBuf.String())
	}
	if _, err := os.Stat(filepath.Join(f.HomeDir, ".agents", "skills", "cr", "SKILL.md")); err != nil {
		t.Fatalf("step 1 /cr stub missing: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(geminiConfigDir, "skills", "cr")); err != nil {
		t.Fatalf("step 1 .gemini/config symlink missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.HomeDir, ".claude")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("step 1 must not create .claude dir")
	}
	gotThirdParty, _ := os.ReadFile(thirdPartyFile)
	if string(gotThirdParty) != thirdPartyContent {
		t.Fatalf("step 1 modified pre-existing /code-review skill")
	}

	// Step 2: cr guide --json
	out.Reset()
	errBuf.Reset()
	if code := Execute(t.Context(), []string{"guide", "--json"}, nil, &out, &errBuf, *deps(time.Second)); code != protocol.ExitApproved {
		t.Fatalf("step 2 guide exit=%d stderr=%s", code, errBuf.String())
	}
	var guide guideEnvelope
	if err := json.Unmarshal(out.Bytes(), &guide); err != nil {
		t.Fatalf("step 2 invalid guide JSON: %v", err)
	}
	if len(guide.ExitCodes) != 4 || len(guide.WorkflowLoop) == 0 {
		t.Fatalf("step 2 guide missing exit codes or workflow loop: %+v", guide)
	}

	// Step 3: cr lens list --json
	out.Reset()
	errBuf.Reset()
	if code := Execute(t.Context(), []string{"lens", "list", "--json"}, nil, &out, &errBuf, *deps(2 * time.Second)); code != protocol.ExitApproved {
		t.Fatalf("step 3 lens list exit=%d stderr=%s", code, errBuf.String())
	}
	var lensEnv protocol.LensListEnvelope
	if err := json.Unmarshal(out.Bytes(), &lensEnv); err != nil {
		t.Fatalf("step 3 invalid lens list JSON: %v", err)
	}
	if len(lensEnv.Lenses) != 7 {
		t.Fatalf("step 3 expected 7 built-in lenses, got %d", len(lensEnv.Lenses))
	}
	for _, l := range lensEnv.Lenses {
		if len(l.CompatibilityWarnings) != 0 {
			t.Fatalf("step 3 lens %q has unexpected compat warnings: %+v", l.ID, l.CompatibilityWarnings)
		}
	}

	// Step 4: cr start --json (exit 10)
	out.Reset()
	errBuf.Reset()
	if code := Execute(t.Context(), []string{"start", "--json"}, nil, &out, &errBuf, *deps(5 * time.Second)); code != protocol.ExitChangesRequested {
		t.Fatalf("step 4 start exit=%d stderr=%s", code, errBuf.String())
	}
	var startEnv protocol.SessionEnvelope
	if err := json.Unmarshal(out.Bytes(), &startEnv); err != nil {
		t.Fatalf("step 4 invalid start JSON: %v", err)
	}
	if len(startEnv.Findings) != 3 || startEnv.ResolvedSpecPath != "docs/specs/cache-feature.md" {
		t.Fatalf("step 4 unexpected start envelope: %+v", startEnv)
	}
	if sr.CallCount("verification") != 1 || sr.CallCount("hunter") < 1 {
		t.Fatalf("step 4 expected verification and hunter to execute, got verify=%d hunter=%d", sr.CallCount("verification"), sr.CallCount("hunter"))
	}

	// Step 5: 6 rounds of cr reply --json (Rounds 2..7)
	// Round 2: missing verification gate on F-001.
	env := mustReply(t, startEnv.SessionID, protocol.ReplyPayload{
		Responses: []protocol.FindingResponse{
			{FindingID: "F-001", Action: protocol.ReplyActionFix, Summary: "added mutex"},
			{FindingID: "F-002", Action: protocol.ReplyActionFix, Summary: "tuned query"},
			{FindingID: "F-003", Action: protocol.ReplyActionFix, Summary: "reviewed helper"},
		},
	}, deps(10*time.Second), protocol.ExitChangesRequested)
	if env.Findings[0].Status != protocol.FindingStatusPartial || env.Findings[0].StalledFixCount != 1 {
		t.Fatalf("round 2 expected F-001 partial with stalled_fix_count=1, got %+v", env.Findings[0])
	}

	// Round 3: empty rebuttal gate on F-002.
	env = mustReply(t, startEnv.SessionID, protocol.ReplyPayload{
		Responses: []protocol.FindingResponse{
			{FindingID: "F-001", Action: protocol.ReplyActionFix, Summary: "mutex verified", Verification: &protocol.VerificationEvidence{Command: "go test -race ./pkg/store", OutputSummary: "PASS"}},
			{FindingID: "F-002", Action: protocol.ReplyActionRebut, Summary: "looks fine", EvidenceRefs: nil},
			{FindingID: "F-003", Action: protocol.ReplyActionFix, Summary: "kept helper"},
		},
	}, deps(15*time.Second), protocol.ExitChangesRequested)
	if env.Findings[1].RebuttalRejectCount != 1 {
		t.Fatalf("round 3 expected F-002 rebuttal_reject_count=1, got %+v", env.Findings[1])
	}

	// Round 4: Delta Scope Lock filters untouched README.md nitpick; valid ADR rebuttal drafts candidate.
	env = mustReply(t, startEnv.SessionID, protocol.ReplyPayload{
		Responses: []protocol.FindingResponse{
			{FindingID: "F-002", Action: protocol.ReplyActionFix, Summary: "partial change"},
			{FindingID: "F-003", Action: protocol.ReplyActionRebut, Summary: "mandated by ADR-0001", EvidenceRefs: []string{"docs/adr/0001-helper-style.md"}},
		},
	}, deps(20*time.Second), protocol.ExitChangesRequested)
	if len(env.Findings) != 3 {
		t.Fatalf("round 4 delta scope lock should filter untouched README.md nitpick, got %+v", env.Findings)
	}
	if env.Findings[2].Status != protocol.FindingStatusRebuttalAccepted {
		t.Fatalf("round 4 expected F-003 rebuttal_accepted, got %+v", env.Findings[2])
	}
	if len(env.CandidatePrecedents) != 1 || env.CandidatePrecedents[0].ID != "helper-minimal-adr" {
		t.Fatalf("round 4 expected nominated candidate precedent, got %+v", env.CandidatePrecedents)
	}

	// Round 5: heavy rewrite (> 40%) triggers final sweep introducing F-004.
	var bigRewrite strings.Builder
	bigRewrite.WriteString("package hotpath\n\nfunc Query(col string) string {\n")
	for i := range 20 {
		fmt.Fprintf(&bigRewrite, "\t_ = %d\n", i)
	}
	bigRewrite.WriteString("\treturn \"SELECT \" + col + \" FROM t WHERE id = $1\"\n}\n")
	f.WriteFile("src/hot-path/query.go", []byte(bigRewrite.String()))
	env = mustReply(t, startEnv.SessionID, protocol.ReplyPayload{
		Responses: []protocol.FindingResponse{
			{FindingID: "F-002", Action: protocol.ReplyActionFix, Summary: "rewrote hot-path query"},
		},
	}, deps(25*time.Second), protocol.ExitChangesRequested)
	if len(env.Findings) != 4 || env.Findings[3].ID != "F-004" {
		t.Fatalf("round 5 expected heavy-rewrite final sweep to emit F-004, got %+v", env.Findings)
	}

	// Round 6: first rejected rebuttal on F-004.
	env = mustReply(t, startEnv.SessionID, protocol.ReplyPayload{
		Responses: []protocol.FindingResponse{
			{FindingID: "F-004", Action: protocol.ReplyActionRebut, Summary: "fast path", EvidenceRefs: []string{}},
		},
	}, deps(30*time.Second), protocol.ExitChangesRequested)
	if env.Findings[3].RebuttalRejectCount != 1 {
		t.Fatalf("round 6 expected F-004 rebuttal_reject_count=1, got %+v", env.Findings[3])
	}

	// Round 7: second rejected rebuttal on F-004 triggers ESCALATED (exit 20).
	env = mustReply(t, startEnv.SessionID, protocol.ReplyPayload{
		Responses: []protocol.FindingResponse{
			{FindingID: "F-004", Action: protocol.ReplyActionRebut, Summary: "still fast path", EvidenceRefs: []string{}},
		},
	}, deps(35*time.Second), protocol.ExitEscalated)
	if env.SessionStatus != protocol.SessionStatusEscalated || env.Findings[3].Status != protocol.FindingStatusEscalated {
		t.Fatalf("round 7 expected ESCALATED, got %+v", env)
	}

	// Step 6: cr resolve --action exempt --json -> APPROVED + drafted candidate.
	out.Reset()
	errBuf.Reset()
	if code := Execute(t.Context(), []string{"resolve", startEnv.SessionID, "--action", "exempt", "--scope", "src/hot-path/**", "--note", "hot-path benchmarked", "--json"}, nil, &out, &errBuf, *deps(40 * time.Second)); code != protocol.ExitApproved {
		t.Fatalf("step 6 resolve exit=%d stderr=%s", code, errBuf.String())
	}
	var resolveEnv protocol.SessionEnvelope
	if err := json.Unmarshal(out.Bytes(), &resolveEnv); err != nil {
		t.Fatalf("step 6 invalid resolve JSON: %v", err)
	}
	if resolveEnv.SessionStatus != protocol.SessionStatusApproved || len(resolveEnv.CandidatePrecedents) < 2 {
		t.Fatalf("step 6 expected APPROVED with escalation candidate, got %+v", resolveEnv)
	}
	var exemptCandID string
	for _, c := range resolveEnv.CandidatePrecedents {
		if strings.HasPrefix(c.ID, "esc-") {
			exemptCandID = c.ID
		}
	}
	if exemptCandID == "" {
		t.Fatalf("step 6 missing escalation candidate in %+v", resolveEnv.CandidatePrecedents)
	}

	// Step 7: cr learn accept <id> --json -> promotes to CR_HOME precedents/<id>.md.
	out.Reset()
	errBuf.Reset()
	if code := Execute(t.Context(), []string{"learn", "accept", exemptCandID, "--json"}, nil, &out, &errBuf, *deps(45 * time.Second)); code != protocol.ExitApproved {
		t.Fatalf("step 7 learn accept exit=%d stderr=%s", code, errBuf.String())
	}
	promotedPath := filepath.Join(f.RepoStateDir(), "precedents", exemptCandID+".md")
	if _, err := os.Stat(promotedPath); err != nil {
		t.Fatalf("step 7 promoted precedent missing at %s: %v", promotedPath, err)
	}

	// Step 8: second cr start --json -> newly accepted precedent suppresses finding
	// and emits non-blocking unpromoted_precedents warning.
	out.Reset()
	errBuf.Reset()
	if code := Execute(t.Context(), []string{"start", "--json"}, nil, &out, &errBuf, *deps(50 * time.Second)); code != protocol.ExitApproved {
		t.Fatalf("step 8 start exit=%d stderr=%s", code, errBuf.String())
	}
	var start2Env protocol.SessionEnvelope
	if err := json.Unmarshal(out.Bytes(), &start2Env); err != nil {
		t.Fatalf("step 8 invalid start2 JSON: %v", err)
	}
	if len(start2Env.SuppressedByPrecedent) == 0 {
		t.Fatalf("step 8 expected suppressed_by_precedent populated, got %+v", start2Env)
	}
	foundUnpromoted := false
	for _, w := range start2Env.Warnings {
		if w.Code == protocol.WarningUnpromotedPrecedents {
			foundUnpromoted = true
		}
	}
	if !foundUnpromoted {
		t.Fatalf("step 8 expected unpromoted_precedents warning, got %+v", start2Env.Warnings)
	}
	leadSession2Req := sr.RequestsForRole("lead_reviewer")[6]
	if !strings.Contains(leadSession2Req.Prompt, exemptCandID) {
		t.Fatalf("step 8 expected newly accepted precedent %q injected into lead prompt", exemptCandID)
	}

	// Step 8b: cr doctor --json stays pure read-only and reports repo_state_dir without deleting precedents.
	out.Reset()
	errBuf.Reset()
	_ = Execute(t.Context(), []string{"doctor", "--json"}, nil, &out, &errBuf, *deps(52 * time.Second))
	if out.Len() == 0 || !strings.Contains(out.String(), `"repo_state_dir"`) {
		t.Fatalf("step 8b unexpected doctor output: stdout=%s stderr=%s", out.String(), errBuf.String())
	}
	if _, err := os.Stat(promotedPath); err != nil {
		t.Fatalf("step 8b doctor must not delete precedent %s: %v", promotedPath, err)
	}

	// Step 9: cr stats --json -> verify totals, latency, precision, and precedent hits.
	out.Reset()
	errBuf.Reset()
	if code := Execute(t.Context(), []string{"stats", "--json"}, nil, &out, &errBuf, *deps(55 * time.Second)); code != protocol.ExitApproved {
		t.Fatalf("step 9 stats exit=%d stderr=%s", code, errBuf.String())
	}
	var statsEnv statsJSONEnvelope
	if err := json.Unmarshal(out.Bytes(), &statsEnv); err != nil {
		t.Fatalf("step 9 invalid stats JSON: %v", err)
	}
	if statsEnv.Sessions.Total != 2 || statsEnv.Sessions.Approved != 2 {
		t.Fatalf("step 9 unexpected session totals: %+v", statsEnv.Sessions)
	}
	if len(statsEnv.Lenses) == 0 || len(statsEnv.Precedents) == 0 {
		t.Fatalf("step 9 expected populated lenses and precedents stats: %+v", statsEnv)
	}
	foundHit := false
	for _, p := range statsEnv.Precedents {
		if p.ID == exemptCandID && p.Hits >= 1 {
			foundHit = true
		}
	}
	if !foundHit {
		t.Fatalf("step 9 expected precedent %q hit >= 1, got %+v", exemptCandID, statsEnv.Precedents)
	}

	// Step 9b: cr learn rm <id> --json clears staged precedent cleanly.
	out.Reset()
	errBuf.Reset()
	if code := Execute(t.Context(), []string{"learn", "rm", exemptCandID, "--json"}, nil, &out, &errBuf, *deps(58 * time.Second)); code != protocol.ExitApproved {
		t.Fatalf("step 9b learn rm exit=%d stderr=%s", code, errBuf.String())
	}
	if _, err := os.Stat(promotedPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("step 9b expected %s removed after learn rm, err=%v", promotedPath, err)
	}

	// Verify invariants: real .git/index & HEAD untouched; zero cr-verify-* leftovers.
	f.AssertGitIndexAndHeadUntouched(realState)
	for _, dir := range verifyDirs {
		if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("ephemeral verification dir leaked: %s (err=%v)", dir, err)
		}
	}
}

func TestChaosFaultInjections(t *testing.T) {
	t.Run("1_concurrent_workspace_lock_contention", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		f.WriteFile("app.go", []byte("package main\nfunc f() {}\n"))
		sr := defaultCleanScriptedRunner()
		var out, errBuf bytes.Buffer
		if code := Execute(t.Context(), []string{"start", "--json"}, nil, &out, &errBuf, Dependencies{WorkDir: f.RepoDir, HomeDir: f.HomeDir, CRHome: f.CRHome, Runner: sr}); code != protocol.ExitApproved {
			t.Fatalf("seed start exit=%d stderr=%s", code, errBuf.String())
		}
		var env protocol.SessionEnvelope
		_ = json.Unmarshal(out.Bytes(), &env)

		lock, err := session.AcquireLock(f.OpenRepoRoot())
		if err != nil {
			t.Fatalf("acquire winner lock: %v", err)
		}
		defer func() { _ = lock.Release() }()

		out.Reset()
		errBuf.Reset()
		code := Execute(t.Context(), []string{"reply", env.SessionID, "--input", "-", "--json"}, bytes.NewReader([]byte(`{"responses":[]}`)), &out, &errBuf, Dependencies{WorkDir: f.RepoDir, HomeDir: f.HomeDir, CRHome: f.CRHome, Runner: sr})
		if code != protocol.ExitRuntimeError || !strings.Contains(errBuf.String(), "already running") {
			t.Fatalf("expected exit 1 lock contention, got exit=%d stderr=%s", code, errBuf.String())
		}
	})

	t.Run("2_atomic_session_crash_recovery", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		f.WriteFile("app.go", []byte("package main\nfunc f() int { return 1 }\n"))
		sr := testutil.NewScriptedRunner()
		sr.OnRole("hunter", testutil.ScriptedResponse{
			Result: protocol.RunResult{JSON: []byte(`{"findings":[{"dimension":"correctness","priority":1,"confidence":0.9,"file":"app.go","start_line":2,"end_line":2,"title":"bad","summary":"bad Fix: fix invariant","failure_scenario":"bad triggers failure","evidence":"app.go:2","rule_or_spec_ref":"","verification_level":"none"}]}`)},
		})
		sr.OnRoleCall("lead_reviewer", 0, testutil.ScriptedResponse{
			Result: protocol.RunResult{JSON: []byte(`{"new_findings":[{"lenses":["correctness"],"severity":"blocking","file":"app.go","start_line":2,"end_line":2,"title":"bad","summary":"bad Fix: fix invariant","failure_scenario":"bad triggers failure","verdict":"confirmed","impact":"correctness","source_cluster_ids":["C-001"],"evidence":"app.go:2","rule_or_spec_ref":"","requires_verification":false,"verification_level":"none"}],"refutations":[],"merges":[],"suppressed_by_precedent":[]}`)},
		})
		sr.OnRoleCall("lead_reviewer", 1, testutil.ScriptedResponse{
			Result: protocol.RunResult{JSON: []byte(`{"finding_updates":[{"finding_id":"F-001","next_status":"fixed","reviewer_note":"ok"}],"delta_new_findings":[],"suppressed_by_precedent":[]}`)},
		})

		var out, errBuf bytes.Buffer
		if code := Execute(t.Context(), []string{"start", "--json"}, nil, &out, &errBuf, Dependencies{WorkDir: f.RepoDir, HomeDir: f.HomeDir, CRHome: f.CRHome, Runner: sr}); code != protocol.ExitChangesRequested {
			t.Fatalf("start exit=%d stderr=%s", code, errBuf.String())
		}
		var startEnv protocol.SessionEnvelope
		_ = json.Unmarshal(out.Bytes(), &startEnv)

		// Drop a corrupt stray temp file mimicking a crash before rename.
		strayTmp := filepath.Join(session.Dir(f.OpenRepoRoot(), startEnv.SessionID), "session.json.tmp-crash")
		if err := os.WriteFile(strayTmp, []byte("{corrupt"), 0o600); err != nil {
			t.Fatalf("write stray tmp: %v", err)
		}

		// Next cr reply ignores the stray temp file and completes cleanly.
		reply := mustReply(t, startEnv.SessionID, protocol.ReplyPayload{
			Responses: []protocol.FindingResponse{{FindingID: "F-001", Action: protocol.ReplyActionFix, Summary: "fixed"}},
		}, &Dependencies{WorkDir: f.RepoDir, HomeDir: f.HomeDir, CRHome: f.CRHome, Runner: sr}, protocol.ExitApproved)
		if reply.SessionStatus != protocol.SessionStatusApproved {
			t.Fatalf("expected APPROVED after crash recovery, got %+v", reply)
		}
	})

	t.Run("3_context_cancel_cleans_sandbox_and_records_abort", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		f.WriteFile("pkg/a/a.go", []byte("package a\nfunc Run() {}\n"))
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		var verifyDir string
		sr := testutil.NewScriptedRunner()
		sr.OnRole("hunter", testutil.ScriptedResponse{
			Result: protocol.RunResult{JSON: []byte(`{"findings":[]}`)},
		})
		sr.OnRoleFunc("verification", func(callCtx context.Context, req protocol.RunRequest, _ int) (protocol.RunResult, error) {
			verifyDir = req.WorkDir
			cancel()
			<-callCtx.Done()
			return protocol.RunResult{}, callCtx.Err()
		})
		sr.OnRole("lead_reviewer", testutil.ScriptedResponse{Err: context.Canceled})

		var out, errBuf bytes.Buffer
		code := Execute(ctx, []string{"start", "--json"}, nil, &out, &errBuf, Dependencies{WorkDir: f.RepoDir, HomeDir: f.HomeDir, CRHome: f.CRHome, Runner: sr})
		if code != protocol.ExitRuntimeError {
			t.Fatalf("expected exit 1 on context cancel, got %d", code)
		}
		if verifyDir != "" {
			if _, err := os.Stat(verifyDir); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("expected verify temp dir destroyed after cancel, err=%v", err)
			}
		}
		eventsRaw, err := os.ReadFile(filepath.Join(f.RepoStateDir(), "stats", telemetry.EventsFileName))
		if err != nil {
			t.Fatalf("expected events.jsonl with session_aborted: %v", err)
		}
		if !strings.Contains(string(eventsRaw), string(telemetry.EventTypeSessionAborted)) {
			t.Fatalf("expected session_aborted in events.jsonl:\n%s", eventsRaw)
		}
	})

	t.Run("4_partial_lens_failure_vs_all_failed", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		f.WriteFile("CODING_STANDARDS.md", []byte("# Standards\nKeep packages cohesive.\n"))
		f.WriteFile("pkg/a/a.go", []byte("package a\nfunc Run() {}\n"))
		f.WriteConfig("models:\n  heavy:\n    runner: claude\n  light:\n    runner: claude\n  plus:\n    - runner: codex\n      model: gpt-6.2-sol\n")

		// --tier plus secondary hunter failure -> warning recorded, review still succeeds.
		srPrimary := testutil.NewScriptedRunner()
		srPrimary.OnRole("hunter", testutil.ScriptedResponse{Result: protocol.RunResult{JSON: []byte(`{"findings":[]}`)}})
		srPrimary.OnRole("verification", testutil.ScriptedResponse{Result: protocol.RunResult{Output: "OK\n"}})
		srPrimary.OnRole("lead_reviewer", testutil.ScriptedResponse{
			Result: protocol.RunResult{JSON: []byte(`{"new_findings":[],"refutations":[],"merges":[],"suppressed_by_precedent":[]}`)},
		})
		srSecondary := testutil.NewScriptedRunner()
		srSecondary.OnRole("hunter", testutil.ScriptedResponse{Err: context.DeadlineExceeded})

		var out, errBuf bytes.Buffer
		if code := Execute(t.Context(), []string{"start", "--tier", "plus", "--json"}, nil, &out, &errBuf, Dependencies{
			WorkDir: f.RepoDir, HomeDir: f.HomeDir, CRHome: f.CRHome,
			RunnerFactory: func(name string) (protocol.Runner, error) {
				if name == "codex" {
					return srSecondary, nil
				}
				return srPrimary, nil
			},
		}); code != protocol.ExitApproved {
			t.Fatalf("partial plus hunter failure should still succeed, got exit=%d stderr=%s", code, errBuf.String())
		}
		var env protocol.SessionEnvelope
		_ = json.Unmarshal(out.Bytes(), &env)
		if !hasWarningCode(env.Warnings, "plus_hunter_failed") {
			t.Fatalf("expected plus_hunter_failed warning, got %+v", env.Warnings)
		}

		// Primary hunter fails -> exit 1.
		srAll := testutil.NewScriptedRunner()
		srAll.OnRole("hunter", testutil.ScriptedResponse{Err: errors.New("boom")})
		srAll.OnRole("verification", testutil.ScriptedResponse{Err: errors.New("boom")})
		out.Reset()
		errBuf.Reset()
		if code := Execute(t.Context(), []string{"start", "--json"}, nil, &out, &errBuf, Dependencies{WorkDir: f.RepoDir, HomeDir: f.HomeDir, CRHome: f.CRHome, Runner: srAll}); code != protocol.ExitRuntimeError {
			t.Fatalf("primary hunter failed should return exit 1, got %d", code)
		}
	})

	t.Run("5_lead_reviewer_malformed_json_retry", func(t *testing.T) {
		// Retry succeeds -> exit 0, schema_retry_ok in events.jsonl.
		f1 := testutil.NewRepoFixture(t)
		f1.WriteFile("a.go", []byte("package main\nfunc a() {}\n"))
		srOK := testutil.NewScriptedRunner()
		registerOkLenses(srOK)
		srOK.OnRoleCall("lead_reviewer", 0, testutil.ScriptedResponse{Result: protocol.RunResult{JSON: []byte(`{not-json`)}})
		srOK.OnRoleCall("lead_reviewer", 1, testutil.ScriptedResponse{Result: protocol.RunResult{JSON: []byte(`{"new_findings":[],"refutations":[{"cluster_id":"C-001","file":"a.go","start_line":1,"end_line":1,"title":"probe","reason":"no concrete defect mechanism","basis":"no_mechanism","guard_ref":""}],"merges":[],"suppressed_by_precedent":[]}`)}})
		var out, errBuf bytes.Buffer
		if code := Execute(t.Context(), []string{"start", "--json"}, nil, &out, &errBuf, Dependencies{WorkDir: f1.RepoDir, HomeDir: f1.HomeDir, CRHome: f1.CRHome, Runner: srOK}); code != protocol.ExitApproved {
			t.Fatalf("expected retry success exit 0, got %d stderr=%s", code, errBuf.String())
		}
		raw1, _ := os.ReadFile(filepath.Join(f1.RepoStateDir(), "stats", telemetry.EventsFileName))
		if !strings.Contains(string(raw1), string(telemetry.RunnerStatusSchemaRetryOK)) {
			t.Fatalf("expected schema_retry_ok in events.jsonl:\n%s", raw1)
		}

		// Two malformed JSON responses -> exit 1, schema_retry_failed in events.jsonl.
		f2 := testutil.NewRepoFixture(t)
		f2.WriteFile("a.go", []byte("package main\nfunc a() {}\n"))
		srFail := testutil.NewScriptedRunner()
		registerOkLenses(srFail)
		srFail.OnRole("lead_reviewer", testutil.ScriptedResponse{Result: protocol.RunResult{JSON: []byte(`{still-bad`)}})
		out.Reset()
		errBuf.Reset()
		if code := Execute(t.Context(), []string{"start", "--json"}, nil, &out, &errBuf, Dependencies{WorkDir: f2.RepoDir, HomeDir: f2.HomeDir, CRHome: f2.CRHome, Runner: srFail}); code != protocol.ExitRuntimeError {
			t.Fatalf("expected exit 1 after 2x malformed JSON, got %d", code)
		}
		raw2, _ := os.ReadFile(filepath.Join(f2.RepoStateDir(), "stats", telemetry.EventsFileName))
		if !strings.Contains(string(raw2), string(telemetry.RunnerStatusSchemaRetryFailed)) {
			t.Fatalf("expected schema_retry_failed in events.jsonl:\n%s", raw2)
		}
	})

	t.Run("6_readonly_stats_dir_non_blocking_warning", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		f.WriteFile("a.go", []byte("package main\nfunc a() {}\n"))
		statsDir := filepath.Join(f.RepoStateDir(), "stats")
		if err := os.MkdirAll(statsDir, 0o750); err != nil {
			t.Fatalf("mkdir stats dir: %v", err)
		}
		if err := os.Chmod(statsDir, 0o500); err != nil { //nolint:gosec // intentionally read-only dir for chaos fault injection
			t.Fatalf("chmod readonly stats dir: %v", err)
		}
		t.Cleanup(func() {
			_ = os.Chmod(statsDir, 0o750) //nolint:gosec // restoring directory traverse permissions in test cleanup
		})

		sr := defaultCleanScriptedRunner()
		var out, errBuf bytes.Buffer
		code := Execute(t.Context(), []string{"start", "--json"}, nil, &out, &errBuf, Dependencies{WorkDir: f.RepoDir, HomeDir: f.HomeDir, CRHome: f.CRHome, Runner: sr})
		if code != protocol.ExitApproved {
			t.Fatalf("expected exit 0 preserved with readonly stats dir, got %d stderr=%s", code, errBuf.String())
		}
		if errBuf.Len() == 0 {
			t.Fatalf("expected non-empty stderr warning when stats dir is readonly")
		}
	})

	t.Run("7_untracked_large_and_binary_files_skipped", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		f.WriteFile("small.go", []byte("package main\nfunc ok() {}\n"))
		f.WriteFile("huge.bin", bytes.Repeat([]byte("A"), 1024*1024+16))
		f.WriteFile("zero.dat", []byte{'a', 'b', 0x00, 'c'})

		sr := defaultCleanScriptedRunner()
		var out, errBuf bytes.Buffer
		if code := Execute(t.Context(), []string{"start", "--json"}, nil, &out, &errBuf, Dependencies{WorkDir: f.RepoDir, HomeDir: f.HomeDir, CRHome: f.CRHome, Runner: sr}); code != protocol.ExitApproved {
			t.Fatalf("start exit=%d stderr=%s", code, errBuf.String())
		}
		var env protocol.SessionEnvelope
		_ = json.Unmarshal(out.Bytes(), &env)
		if !hasWarningCode(env.Warnings, protocol.WarningSkippedUntrackedFiles) {
			t.Fatalf("expected skipped_untracked_files warning, got %+v", env.Warnings)
		}
	})

	t.Run("8_empty_diff_fast_exit_zero_runners", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		sr := testutil.NewScriptedRunner()
		var out, errBuf bytes.Buffer
		if code := Execute(t.Context(), []string{"start", "--json"}, nil, &out, &errBuf, Dependencies{WorkDir: f.RepoDir, HomeDir: f.HomeDir, CRHome: f.CRHome, Runner: sr}); code != protocol.ExitApproved {
			t.Fatalf("empty diff expected exit 0, got %d stderr=%s", code, errBuf.String())
		}
		var env protocol.SessionEnvelope
		if err := json.Unmarshal(out.Bytes(), &env); err != nil {
			t.Fatalf("invalid JSON: %v", err)
		}
		if !env.EmptyDiff {
			t.Fatalf("expected empty_diff=true, got %+v", env)
		}
		if len(sr.Requests()) != 0 {
			t.Fatalf("expected 0 runner calls on empty diff, got %d", len(sr.Requests()))
		}
	})
}

func mustReply(t *testing.T, sessionID string, payload protocol.ReplyPayload, deps *Dependencies, wantExit int) protocol.SessionEnvelope {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal reply: %v", err)
	}
	var out, errBuf bytes.Buffer
	code := Execute(t.Context(), []string{"reply", sessionID, "--input", "-", "--json"}, bytes.NewReader(raw), &out, &errBuf, *deps)
	if code != wantExit {
		t.Fatalf("cr reply exit=%d, want %d (stderr=%s, stdout=%s)", code, wantExit, errBuf.String(), out.String())
	}
	var env protocol.SessionEnvelope
	if err := json.Unmarshal(out.Bytes(), &env); err != nil {
		t.Fatalf("invalid reply JSON: %v\nraw=%s", err, out.String())
	}
	return env
}

func registerOkLenses(sr *testutil.ScriptedRunner) {
	sr.OnRole("hunter", testutil.ScriptedResponse{
		Result: protocol.RunResult{JSON: []byte(`{"findings":[{"dimension":"correctness","priority":1,"confidence":0.9,"file":"a.go","start_line":1,"end_line":1,"title":"probe","summary":"probe Fix: verify invariant","failure_scenario":"probe triggers failure","evidence":"a.go:1","rule_or_spec_ref":"","verification_level":"none"}]}`)},
	})
	sr.OnRole("verification", testutil.ScriptedResponse{
		Result: protocol.RunResult{Output: "## Verification\nNo issues found.\n"},
	})
}

func defaultCleanScriptedRunner() *testutil.ScriptedRunner {
	sr := testutil.NewScriptedRunner()
	sr.OnRole("hunter", testutil.ScriptedResponse{
		Result: protocol.RunResult{JSON: []byte(`{"findings":[]}`)},
	})
	sr.OnRole("verification", testutil.ScriptedResponse{
		Result: protocol.RunResult{Output: "## Verification\nNo issues found.\n"},
	})
	sr.OnRole("lead_reviewer", testutil.ScriptedResponse{
		Result: protocol.RunResult{JSON: []byte(`{"new_findings":[],"refutations":[],"merges":[],"suppressed_by_precedent":[]}`)},
	})
	return sr
}

func hasWarningCode(warnings []protocol.Warning, code string) bool {
	for _, w := range warnings {
		if w.Code == code {
			return true
		}
	}
	return false
}
