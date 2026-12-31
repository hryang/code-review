package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/runner"
	"github.com/hryang/code-review/internal/testutil"
)

func runWaveSweepCLI(t *testing.T, f *testutil.RepoFixture, sr *testutil.ScriptedRunner, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	snap := f.SnapshotRealGitState()
	var outBuf, errBuf bytes.Buffer
	code = Execute(t.Context(), args, nil, &outBuf, &errBuf, Dependencies{
		WorkDir:       f.RepoDir,
		HomeDir:       f.HomeDir,
		CRHome:        f.CRHome,
		RunnerFactory: func(string) (protocol.Runner, error) { return sr, nil },
		Now:           time.Now,
	})
	f.AssertWorkspaceUntouched(snap)
	f.AssertGitIndexAndHeadUntouched(snap)
	return code, outBuf.String(), errBuf.String()
}

func newWaveSweepCleanRunner(leadJSON string) *testutil.ScriptedRunner {
	sr := testutil.NewScriptedRunner()
	for _, role := range []string{"spec", "standards", "architecture", "correctness", "simplification", "security", "verification"} {
		sr.OnRole(role, testutil.ScriptedResponse{
			Result: protocol.RunResult{
				Output: cliTestLensOutput(role),
				Tokens: protocol.TokenUsage{InputTokens: 1200, OutputTokens: 150},
			},
		})
	}
	sr.OnRole("lead_reviewer", testutil.ScriptedResponse{
		Result: protocol.RunResult{ //nolint:gosec // G101: fake session ID in unit test
			JSON:        []byte(leadJSON),
			ResumeToken: "conv-must-not-be-used",
			Tokens:      protocol.TokenUsage{InputTokens: 2000, OutputTokens: 300},
		},
	})
	return sr
}

func seedWaveSweepBaseRepo(t *testing.T, f *testutil.RepoFixture) {
	t.Helper()
	f.WriteFile("go.mod", []byte("module example.com/wavesweep\n\ngo 1.24\n"))
	f.WriteFile("GLOSSARY.md", []byte("# Glossary\n\nWave Sweep domain vocabulary.\n"))
	f.WriteFile("CODING_STANDARDS.md", []byte("# Standards\n\nKeep modules cohesive.\n"))
	f.WriteFile("docs/adr/0001-base.md", []byte("# ADR-0001 Base\n\nKeep state writes atomic.\n"))
	f.WriteFile("docs/specs/18-demo/spec.md", []byte("# Spec 18 Demo\n\nBase spec.\n"))
	f.WriteFile("docs/test-plan.md", []byte("# Test Plan\n\nBase plan.\n"))
	f.WriteFile("README.md", []byte("# Demo\n\nBase readme.\n"))
	f.CommitAll("base")

	// Tier 0 design docs (pure doc shard).
	f.WriteFile("docs/specs/18-demo/spec.md", []byte("# Spec 18 Demo\n\n## Problem Statement\n\nSENTINEL_TIER0_SPEC\n"))
	f.WriteFile("docs/test-plan.md", []byte("# Test Plan\n\n## Invariant\n\nSENTINEL_TIER0_PLAN\n"))

	// Tier 1 Go files (5 files: alpha + alpha_test paired, plus beta, gamma, delta).
	// With shard_max_files: 3, cohesive units pack into 2 Tier 1 shards: {alpha, alpha_test, beta} and {gamma, delta}.
	f.WriteFile("pkg/alpha/alpha.go", []byte("package alpha\n\nimport \"os/exec\"\n\nfunc Value() int {\n\t_ = exec.Command\n\treturn 1\n}\n"))
	f.WriteFile("pkg/alpha/alpha_test.go", []byte("package alpha\n\nimport \"testing\"\n\nfunc TestValue(t *testing.T) {\n\tif Value() != 1 {\n\t\tt.Fatal(\"bad value\")\n\t}\n}\n"))
	f.WriteFile("pkg/beta/beta.go", []byte("package beta\n\nfunc Sum(a, b int) int { return a + b }\n"))
	f.WriteFile("pkg/gamma/gamma.go", []byte("package gamma\n\nfunc Diff(a, b int) int { return a - b }\n"))
	f.WriteFile("pkg/delta/delta.go", []byte("package delta\n\nfunc Prod(a, b int) int { return a * b }\n"))

	// Tier 3 non-design doc (must be excluded from architecture inline diff and skipped by standards when non-Tier-3 changes exist).
	f.WriteFile("README.md", []byte("# Demo\n\nSENTINEL_README_NOISE\n"))
}

func TestWaveSweepSingleRoundShardsPureDocSkipAndBaselineVerify(t *testing.T) {
	t.Run("legacy --batch flag and session.batch_max_files exit 1", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		seedWaveSweepBaseRepo(t, f)
		sr := newWaveSweepCleanRunner(`{"new_findings":[],"suppressed_by_precedent":[]}`)

		code, _, stderr := runWaveSweepCLI(t, f, sr, "start", "--batch", "--json")
		if code != protocol.ExitRuntimeError {
			t.Fatalf("--batch exit = %d, want %d (stderr=%s)", code, protocol.ExitRuntimeError, stderr)
		}

		f2 := testutil.NewRepoFixture(t)
		seedWaveSweepBaseRepo(t, f2)
		f2.WriteConfig("session:\n  batch_max_files: 20\n")
		code2, _, stderr2 := runWaveSweepCLI(t, f2, sr, "start", "--json")
		if code2 != protocol.ExitRuntimeError {
			t.Fatalf("batch_max_files exit = %d, want %d (stderr=%s)", code2, protocol.ExitRuntimeError, stderr2)
		}
	})

	t.Run("runs single-round shards with pure-doc skips, 1x global lenses, baseline verify, and stateless heavy-tier lead", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		seedWaveSweepBaseRepo(t, f)
		f.WriteConfig("session:\n  shard_max_files: 3\nlenses:\n  architecture:\n    model: gemini-4-carbon-high\n  simplification:\n    enabled: true\n")

		leadJSON := `{
			"new_findings": [{
				"lenses": ["correctness"],
				"severity": "blocking",
				"file": "pkg/gamma/gamma.go",
				"start_line": 3,
				"end_line": 3,
				"title": "Single round finding",
				"summary": "Returned in one wave sweep",
				"evidence": "pkg/gamma/gamma.go:3",
				"rule_or_spec_ref": "docs/specs/18-demo/spec.md",
				"requires_verification": true,
				"verification_level": "existing_checks"
			}],
			"suppressed_by_precedent": []
		}`
		sr := newWaveSweepCleanRunner(leadJSON)

		code, stdout, stderr := runWaveSweepCLI(t, f, sr, "start", "--json")
		if code != protocol.ExitChangesRequested {
			t.Fatalf("start exit = %d, want %d (stderr=%s stdout=%s)", code, protocol.ExitChangesRequested, stderr, stdout)
		}

		// No legacy "batch" key in wire JSON.
		var raw map[string]any
		if err := json.Unmarshal([]byte(stdout), &raw); err != nil {
			t.Fatalf("unmarshal raw envelope: %v", err)
		}
		if _, hasBatch := raw["batch"]; hasBatch {
			t.Fatalf("unexpected legacy 'batch' key in SessionEnvelope JSON: %s", stdout)
		}

		// No legacy batch_coverage.json on disk.
		covPath := filepath.Join(f.Layout().WorktreeStateDir, "batch_coverage.json")
		if _, err := os.Stat(covPath); !os.IsNotExist(err) {
			t.Fatalf("legacy batch_coverage.json must not be created (stat err=%v)", err)
		}

		var env protocol.SessionEnvelope
		if err := json.Unmarshal([]byte(stdout), &env); err != nil {
			t.Fatalf("unmarshal envelope: %v", err)
		}
		if env.Round != 1 || len(env.Findings) != 1 {
			t.Fatalf("unexpected round=%d findings=%d", env.Round, len(env.Findings))
		}

		// Shard lens call counts:
		// standards runs on Tier 0 doc shard + 2 Tier 1 code shards = 3 (skips Tier 3 README.md).
		// correctness & simplification run on 2 Tier 1 code shards = 2 (skip pure-doc Tier 0 & Tier 3).
		if got := sr.CallCount("standards"); got != 3 {
			t.Errorf("standards calls = %d, want 3", got)
		}
		if got := sr.CallCount("correctness"); got != 2 {
			t.Errorf("correctness calls = %d, want 2", got)
		}
		if got := sr.CallCount("simplification"); got != 2 {
			t.Errorf("simplification calls = %d, want 2", got)
		}

		// Global 1x lenses: spec, verification, architecture.
		if got := sr.CallCount("spec"); got != 1 {
			t.Errorf("spec calls = %d, want 1", got)
		}
		verifyReqs := sr.RequestsForRole("verification")
		if len(verifyReqs) != 1 {
			t.Fatalf("verification calls = %d, want 1", len(verifyReqs))
		}
		if !strings.Contains(verifyReqs[0].Prompt, "<cr_baseline_test_run") {
			t.Errorf("verification prompt missing <cr_baseline_test_run>")
		}
		if !strings.Contains(verifyReqs[0].Prompt, "5 tool-call turns") || !strings.Contains(verifyReqs[0].Prompt, "turn 6") {
			t.Errorf("verification prompt missing 5 tool-call turns / turn 6 budget")
		}

		archReqs := sr.RequestsForRole("architecture")
		if len(archReqs) != 1 {
			t.Fatalf("architecture calls = %d, want 1", len(archReqs))
		}
		if archReqs[0].Model != "gemini-4-carbon-high" {
			t.Errorf("architecture model = %q, want gemini-4-carbon-high", archReqs[0].Model)
		}
		_, inlinePart, ok := strings.Cut(archReqs[0].Prompt, "\n<cr_inline_production_diff ")
		if !ok {
			t.Fatalf("architecture prompt missing <cr_inline_production_diff>")
		}
		inlineBlock, _, _ := strings.Cut(inlinePart, "\n</cr_inline_production_diff>")
		if strings.Contains(inlineBlock, "SENTINEL_README_NOISE") {
			t.Errorf("architecture inline diff leaked Tier 3 README.md content")
		}
		if !strings.Contains(archReqs[0].Prompt, `excluded_non_design_docs="1"`) {
			t.Errorf("expected excluded_non_design_docs=\"1\" in architecture prompt")
		}

		// Lead reviewer runs 1x on models.heavy (default agy gemini-4-carbon-high), Ephemeral=true, ResumeToken="".
		leadReqs := sr.RequestsForRole("lead_reviewer")
		if len(leadReqs) != 1 {
			t.Fatalf("lead_reviewer calls = %d, want 1", len(leadReqs))
		}
		if leadReqs[0].Model != "gemini-4-carbon-high" {
			t.Errorf("lead_reviewer model = %q, want gemini-4-carbon-high", leadReqs[0].Model)
		}
		if !leadReqs[0].Ephemeral {
			t.Errorf("lead_reviewer Ephemeral = false, want true")
		}
		if leadReqs[0].ResumeToken != "" {
			t.Errorf("lead_reviewer ResumeToken = %q, want empty", leadReqs[0].ResumeToken)
		}

		// Pure-doc skip reason recorded in LensRuns.
		sawNoCodeSkip := false
		for _, lr := range env.LensRuns {
			if (lr.Lens == "correctness" || lr.Lens == "simplification") && lr.SkipReason == "no_code_changes" {
				sawNoCodeSkip = true
			}
		}
		if !sawNoCodeSkip {
			t.Errorf("expected no_code_changes skip_reason for pure-doc shard in lens_runs: %+v", env.LensRuns)
		}
	})
}

func startTwoFindingSession(t *testing.T, f *testutil.RepoFixture, sr *testutil.ScriptedRunner) protocol.SessionEnvelope {
	t.Helper()
	code, stdout, stderr := runWaveSweepCLI(t, f, sr, "start", "--json")
	if code != protocol.ExitChangesRequested {
		t.Fatalf("start exit = %d, want %d (stderr=%s stdout=%s)", code, protocol.ExitChangesRequested, stderr, stdout)
	}
	var env protocol.SessionEnvelope
	if err := json.Unmarshal([]byte(stdout), &env); err != nil {
		t.Fatalf("unmarshal start env: %v", err)
	}
	return env
}

func replyWithPayload(t *testing.T, f *testutil.RepoFixture, sr *testutil.ScriptedRunner, sessionID string, payload protocol.ReplyPayload) (code int, env protocol.SessionEnvelope) {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal reply: %v", err)
	}
	replyPath := filepath.Join(t.TempDir(), "reply.json")
	if err := os.WriteFile(replyPath, raw, 0o600); err != nil {
		t.Fatalf("write reply: %v", err)
	}
	var stderr string
	var stdout string
	code, stdout, stderr = runWaveSweepCLI(t, f, sr, "reply", sessionID, "--input", replyPath, "--json")
	if code != protocol.ExitApproved && code != protocol.ExitChangesRequested && code != protocol.ExitEscalated {
		t.Fatalf("reply exit = %d stderr=%s stdout=%s", code, stderr, stdout)
	}
	if err := json.Unmarshal([]byte(stdout), &env); err != nil {
		t.Fatalf("unmarshal reply env: %v", err)
	}
	return code, env
}

func TestStatelessLeadReviewerFoldingHistoryAndRiskRouting(t *testing.T) {
	t.Run("folds fixed findings, retains history, omits net_diff, and routes arch/rebut", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		seedWaveSweepBaseRepo(t, f)
		leadJSON := `{
			"new_findings": [
				{
					"lenses": ["correctness"],
					"severity": "blocking",
					"file": "pkg/alpha/alpha.go",
					"start_line": 5,
					"end_line": 7,
					"title": "Alpha bug",
					"summary": "Alpha issue",
					"evidence": "pkg/alpha/alpha.go:5",
					"rule_or_spec_ref": "",
					"requires_verification": true,
					"verification_level": "existing_checks"
				},
				{
					"lenses": ["architecture"],
					"severity": "blocking",
					"file": "pkg/beta/beta.go",
					"start_line": 3,
					"end_line": 3,
					"title": "Beta arch issue",
					"summary": "Beta boundary flaw",
					"evidence": "pkg/beta/beta.go:3",
					"rule_or_spec_ref": "docs/adr/0001-base.md",
					"requires_verification": false,
					"verification_level": "none"
				}
			],
			"suppressed_by_precedent": []
		}`
		sr := newWaveSweepCleanRunner(leadJSON)
		sr.OnRoleCall("lead_reviewer", 1, testutil.ScriptedResponse{
			Result: protocol.RunResult{
				JSON: []byte(`{
					"finding_updates": [
						{"finding_id": "F-001", "next_status": "fixed", "reviewer_note": "alpha fixed"},
						{"finding_id": "F-002", "next_status": "partial", "reviewer_note": "SENTINEL_R2_ARCH_NOTE"}
					],
					"delta_new_findings": [],
					"suppressed_by_precedent": []
				}`),
			},
		})
		sr.OnRoleCall("lead_reviewer", 2, testutil.ScriptedResponse{
			Result: protocol.RunResult{
				JSON: []byte(`{
					"finding_updates": [
						{"finding_id": "F-002", "next_status": "rebuttal_accepted", "reviewer_note": "accepted"}
					],
					"delta_new_findings": [],
					"suppressed_by_precedent": []
				}`),
			},
		})

		startEnv := startTwoFindingSession(t, f, sr)

		// Round 2: fix both; F-002 is architecture -> models.heavy (default carbon-high), omits <net_diff>.
		f.WriteFile("pkg/alpha/alpha.go", []byte("package alpha\n\nimport \"os/exec\"\n\nfunc Value() int {\n\t_ = exec.Command\n\t// fixed\n\treturn 1\n}\n"))
		code2, r2Env := replyWithPayload(t, f, sr, startEnv.SessionID, protocol.ReplyPayload{
			Responses: []protocol.FindingResponse{
				{
					FindingID:    "F-001",
					Action:       protocol.ReplyActionFix,
					Summary:      "Fixed alpha",
					Verification: &protocol.VerificationEvidence{Command: "go test ./pkg/alpha", OutputSummary: "PASS"},
				},
				{
					FindingID: "F-002",
					Action:    protocol.ReplyActionFix,
					Summary:   "Attempted beta fix",
				},
			},
		})
		if code2 != protocol.ExitChangesRequested {
			t.Fatalf("round 2 exit = %d, want 10", code2)
		}
		if len(r2Env.Findings[1].History) != 1 || r2Env.Findings[1].History[0].ReviewerNote != "SENTINEL_R2_ARCH_NOTE" {
			t.Fatalf("expected Round 2 history on F-002, got %+v", r2Env.Findings[1].History)
		}
		r2Req := sr.RequestsForRole("lead_reviewer")[1]
		if r2Req.Model != "gemini-4-carbon-high" || !r2Req.Ephemeral || r2Req.ResumeToken != "" {
			t.Fatalf("round 2 lead req mismatch: model=%q ephemeral=%t token=%q", r2Req.Model, r2Req.Ephemeral, r2Req.ResumeToken)
		}
		if strings.Contains(r2Req.Prompt, "<net_diff>") {
			t.Fatalf("non-final round 2 prompt must omit <net_diff>")
		}

		// Round 3: rebut F-002 -> carbon-high; closed F-001 folded into <closed_findings_anchors>.
		code3, _ := replyWithPayload(t, f, sr, startEnv.SessionID, protocol.ReplyPayload{
			Responses: []protocol.FindingResponse{
				{
					FindingID:    "F-002",
					Action:       protocol.ReplyActionRebut,
					Summary:      "Matches ADR-0001",
					EvidenceRefs: []string{"docs/adr/0001-base.md:1"},
				},
			},
		})
		if code3 != protocol.ExitApproved {
			t.Fatalf("round 3 exit = %d, want 0", code3)
		}
		r3Req := sr.RequestsForRole("lead_reviewer")[2]
		if r3Req.Model != "gemini-4-carbon-high" {
			t.Fatalf("rebuttal round 3 model = %q, want gemini-4-carbon-high", r3Req.Model)
		}
		if !strings.Contains(r3Req.Prompt, "<closed_findings_anchors>") || !strings.Contains(r3Req.Prompt, "F-001 [fixed] pkg/alpha/alpha.go") {
			t.Fatalf("round 3 prompt missing folded F-001 anchor:\n%s", r3Req.Prompt)
		}
		_, ledgerPart, ok := strings.Cut(r3Req.Prompt, "<findings_ledger>")
		if !ok {
			t.Fatalf("round 3 prompt missing <findings_ledger>")
		}
		ledger, _, _ := strings.Cut(ledgerPart, "</findings_ledger>")
		if strings.Contains(ledger, `"F-001"`) {
			t.Fatalf("closed F-001 must not be duplicated in <findings_ledger>:\n%s", ledger)
		}
		if !strings.Contains(ledger, "SENTINEL_R2_ARCH_NOTE") {
			t.Fatalf("open F-002 history missing from <findings_ledger>:\n%s", ledger)
		}
		if strings.Contains(r3Req.Prompt, "<net_diff>") {
			t.Fatalf("non-final round 3 prompt must omit <net_diff>")
		}
	})

	t.Run("routing matrix for pure fix, tier0 touch, new arch signal, test delete, empirical fail, final_check, and explicit lock", func(t *testing.T) {
		oneNonArchFinding := `{
			"new_findings": [{
				"lenses": ["correctness"],
				"severity": "blocking",
				"file": "pkg/beta/beta.go",
				"start_line": 3,
				"end_line": 3,
				"title": "Beta math bug",
				"summary": "Check overflow",
				"evidence": "pkg/beta/beta.go:3",
				"rule_or_spec_ref": "",
				"requires_verification": true,
				"verification_level": "existing_checks"
			}],
			"suppressed_by_precedent": []
		}`
		cases := []struct {
			name      string
			cfg       string
			mutate    func(f *testutil.RepoFixture)
			wantModel string
			wantNet   bool
		}{
			{
				name: "pure non-arch fix green tests routes to helium-high",
				mutate: func(f *testutil.RepoFixture) {
					f.WriteFile("pkg/beta/beta.go", []byte("package beta\n\nfunc Sum(a, b int) int { return a + b + 0 }\n"))
				},
				wantModel: "gemini-4-carbon-high",
			},
			{
				name: "tier0 doc touch routes to models.heavy",
				mutate: func(f *testutil.RepoFixture) {
					f.WriteFile("docs/specs/18-demo/spec.md", []byte("# Spec 18 Demo\n\n## Problem Statement\n\nUPDATED_TIER0\n"))
				},
				wantModel: "gemini-4-carbon-high",
			},
			{
				name: "new arch signal routes to models.heavy",
				mutate: func(f *testutil.RepoFixture) {
					f.WriteFile("pkg/beta/beta.go", []byte("package beta\n\ntype Runner interface { Run() int }\n\nfunc Sum(a, b int) int { return a + b }\n"))
				},
				wantModel: "gemini-4-carbon-high",
			},
			{
				name:      "deleting test func routes to models.heavy",
				mutate:    func(f *testutil.RepoFixture) { f.WriteFile("pkg/alpha/alpha_test.go", []byte("package alpha\n")) },
				wantModel: "gemini-4-carbon-high",
			},
			{
				name: "empirical test hard failure routes to models.heavy",
				mutate: func(f *testutil.RepoFixture) {
					f.WriteFile("pkg/beta/beta_test.go", []byte("package beta\n\nimport \"testing\"\n\nfunc TestSum(t *testing.T) { t.Fatal(\"boom\") }\n"))
				},
				wantModel: "gemini-4-carbon-high",
			},
			{
				name: "heavy rewrite final_check routes to carbon-high and includes net_diff",
				cfg:  "session:\n  heavy_rewrite_ratio: 0.01\n",
				mutate: func(f *testutil.RepoFixture) {
					f.WriteFile("pkg/beta/beta.go", []byte("package beta\n\nfunc Sum(a, b int) int {\n\t// line 1\n\t// line 2\n\t// line 3\n\treturn a + b\n}\n"))
				},
				wantModel: "gemini-4-carbon-high",
				wantNet:   true,
			},
			{
				name: "explicit lead_reviewer.model locks round 2",
				cfg:  "lead_reviewer:\n  model: custom-locked-model\n",
				mutate: func(f *testutil.RepoFixture) {
					f.WriteFile("pkg/beta/beta.go", []byte("package beta\n\nfunc Sum(a, b int) int { return a + b + 0 }\n"))
				},
				wantModel: "custom-locked-model",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				f := testutil.NewRepoFixture(t)
				seedWaveSweepBaseRepo(t, f)
				if tc.cfg != "" {
					f.WriteConfig(tc.cfg)
				}
				sr := newWaveSweepCleanRunner(oneNonArchFinding)
				sr.OnRoleCall("lead_reviewer", 1, testutil.ScriptedResponse{
					Result: protocol.RunResult{JSON: []byte(`{"finding_updates":[{"finding_id":"F-001","next_status":"fixed","reviewer_note":"ok"}],"delta_new_findings":[],"suppressed_by_precedent":[]}`)},
				})
				sr.OnRoleCall("lead_reviewer", 2, testutil.ScriptedResponse{
					Result: protocol.RunResult{JSON: []byte(`{"finding_updates":[],"delta_new_findings":[],"suppressed_by_precedent":[]}`)},
				})
				startEnv := startTwoFindingSession(t, f, sr)
				tc.mutate(f)
				replyWithPayload(t, f, sr, startEnv.SessionID, protocol.ReplyPayload{
					Responses: []protocol.FindingResponse{{
						FindingID:    "F-001",
						Action:       protocol.ReplyActionFix,
						Summary:      "Fixed beta",
						Verification: &protocol.VerificationEvidence{Command: "go test ./pkg/beta", OutputSummary: "PASS"},
					}},
				})
				reqs := sr.RequestsForRole("lead_reviewer")
				last := reqs[len(reqs)-1]
				if last.Model != tc.wantModel {
					t.Fatalf("model = %q, want %q", last.Model, tc.wantModel)
				}
				if tc.wantNet && !strings.Contains(last.Prompt, "<net_diff>") {
					t.Fatalf("expected <net_diff> on final_check prompt")
				}
				if !tc.wantNet && strings.Contains(last.Prompt, "<net_diff>") {
					t.Fatalf("expected no <net_diff> on non-final prompt")
				}
			})
		}
	})
}

func seedLargeScaleWaveRepo(t *testing.T, f *testutil.RepoFixture) {
	t.Helper()
	f.WriteFile("go.mod", []byte("module example.com/bigscale\n\ngo 1.24\n"))
	f.WriteFile("CODING_STANDARDS.md", []byte("# Standards\n\nKeep state atomic.\n"))
	f.WriteFile("docs/specs/18-big/spec.md", []byte("# Big Spec\n\nBase.\n"))
	f.WriteFile("README.md", []byte("# Big Scale\n\nBase readme.\n"))
	f.WriteFile("docs/user-guide-zh.md", []byte("# Guide\n\nBase guide.\n"))
	f.CommitAll("base")

	f.WriteFile("docs/specs/18-big/spec.md", []byte("# Big Spec\n\n## Problem Statement\n\nSENTINEL_BIG_SPEC\n"))
	f.WriteFile("README.md", []byte("# Big Scale\n\nSENTINEL_README_SCALE_NOISE\n"))
	f.WriteFile("docs/user-guide-zh.md", []byte("# Guide\n\nSENTINEL_GUIDE_SCALE_NOISE\n"))
	// 6 Go packages * ~38 KiB each = ~228 KiB effective (> 160 KiB, ceil(228/140) = 2 arch shards).
	for i := range 6 {
		dir := "internal/p0" + string(rune('0'+i))
		var sb strings.Builder
		sb.WriteString("package p0" + string(rune('0'+i)) + "\n\ntype Service interface { Run() int }\n\nfunc Run() int {\n")
		for j := range 520 {
			_, _ = sb.WriteString("\t// " + strings.Repeat("x", 60) + " line " + string(rune('0'+(j%10))) + "\n")
		}
		sb.WriteString("\treturn 1\n}\n")
		f.WriteFile(dir+"/service.go", []byte(sb.String()))
	}
}

func TestLargeScaleConcurrentArchShardsAndLeadChunkedArbitration(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	seedLargeScaleWaveRepo(t, f)
	f.WriteConfig("lenses:\n  architecture:\n    model: gemini-4-carbon-high\n  spec:\n    model: gemini-helium-high\n  simplification:\n    enabled: true\n")

	sr := testutil.NewScriptedRunner()
	verboseLines := strings.Repeat("Detailed evidence line for scaling test.\n", 850) // ~34 KiB each
	verboseReport := "## Findings\n" + verboseLines
	p00Line := "- [blocking] internal/p00/service.go:10-14 | Missing mutex guard | Evidence: shared mutex evidence | Rule: CODING_STANDARDS.md | Boundary: concurrency\n"
	p05Line := "- [blocking] internal/p05/service.go:20-24 | Shared cache invalidation | Evidence: shared cache evidence | Rule: CODING_STANDARDS.md | Boundary: cache\n"
	reports := map[string]string{
		"architecture":   "## Findings\n" + p00Line + "\n" + verboseLines,
		"correctness":    "## Findings\n" + p00Line + p05Line + "\n" + verboseLines,
		"standards":      "## Findings\n" + p00Line + "\n" + verboseLines,
		"simplification": "## Findings\n" + p05Line + "\n" + verboseLines,
		"security":       verboseReport,
		"spec":           verboseReport,
		"verification":   verboseReport,
	}
	for _, role := range []string{"spec", "standards", "architecture", "correctness", "simplification", "security", "verification"} {
		sr.OnRole(role, testutil.ScriptedResponse{
			Result: protocol.RunResult{
				Output: reports[role],
				Tokens: protocol.TokenUsage{InputTokens: 1500, OutputTokens: 200},
			},
		})
	}
	// Overlapping candidates from three lenses (p00) and two lenses (p05) must merge
	// into one cluster each, while the large unstructured reports still force >= 2
	// <= 64 KiB eff batches so overlapping clusters are never split across batches.
	p00MergedFinding := map[string]any{
		"lenses":                []string{"architecture", "correctness", "standards"},
		"severity":              "blocking",
		"file":                  "internal/p00/service.go",
		"start_line":            10,
		"end_line":              14,
		"title":                 "Missing mutex guard",
		"summary":               "Merged across three lens candidates",
		"evidence":              "shared mutex evidence",
		"rule_or_spec_ref":      "CODING_STANDARDS.md",
		"requires_verification": true,
		"verification_level":    "new_regression_test",
	}
	p05MergedFinding := map[string]any{
		"lenses":                []string{"correctness", "simplification"},
		"severity":              "blocking",
		"file":                  "internal/p05/service.go",
		"start_line":            20,
		"end_line":              24,
		"title":                 "Shared cache invalidation",
		"summary":               "Merged across two lens candidates",
		"evidence":              "shared cache evidence",
		"rule_or_spec_ref":      "CODING_STANDARDS.md",
		"requires_verification": true,
		"verification_level":    "existing_checks",
	}
	sr.OnRoleFunc("lead_reviewer", func(_ context.Context, req protocol.RunRequest, _ int) (protocol.RunResult, error) {
		findings := make([]map[string]any, 0, 2)
		if strings.Contains(req.Prompt, `anchor="internal/p00/service.go:10-14"`) {
			findings = append(findings, p00MergedFinding)
		}
		if strings.Contains(req.Prompt, `anchor="internal/p05/service.go:20-24"`) {
			findings = append(findings, p05MergedFinding)
		}
		raw, marshalErr := json.Marshal(map[string]any{
			"new_findings":            findings,
			"suppressed_by_precedent": []any{},
		})
		if marshalErr != nil {
			return protocol.RunResult{}, marshalErr
		}
		return protocol.RunResult{
			JSON:   raw,
			Tokens: protocol.TokenUsage{InputTokens: 1500, OutputTokens: 200},
		}, nil
	})

	code, stdout, stderr := runWaveSweepCLI(t, f, sr, "start", "--json")
	if code != protocol.ExitChangesRequested {
		t.Fatalf("start exit = %d, want 10 (stderr=%s stdout=%s)", code, stderr, stdout)
	}

	// Shard context packs replace the old inline-diff block while preserving turn budgets.
	stdReqs := sr.RequestsForRole("standards")
	if len(stdReqs) == 0 {
		t.Fatal("expected standards lens requests")
	}
	for i := range stdReqs {
		prompt := stdReqs[i].Prompt
		if !strings.Contains(prompt, "<cr_shard_context") ||
			!strings.Contains(prompt, "HARD TURN BUDGET") ||
			strings.Contains(prompt, "MANDATORY TOOL RULES") {
			t.Fatalf("standards request %d missing shard context pack turn budget", i)
		}
	}

	// Architecture sharded into 2 concurrent calls covering all T0+T1 files <= 140 KiB eff each.
	archReqs := sr.RequestsForRole("architecture")
	if len(archReqs) != 2 {
		t.Fatalf("architecture calls = %d, want 2", len(archReqs))
	}
	var allInline strings.Builder
	for i, req := range archReqs {
		if strings.Contains(req.Prompt, "<cr_omitted_production_files>") {
			t.Errorf("arch shard %d unexpectedly omitted files", i)
		}
		if !strings.Contains(req.Prompt, `<cr_inline_production_diff complete="true"`) {
			t.Errorf("arch shard %d missing complete=\"true\"", i)
		}
		_, part, ok := strings.Cut(req.Prompt, "\n<cr_inline_production_diff ")
		if !ok {
			t.Fatalf("arch shard %d missing inline block", i)
		}
		body, _, _ := strings.Cut(part, "\n</cr_inline_production_diff>")
		if len(body) > 210*1024 {
			t.Errorf("arch shard %d raw body = %d bytes > 210 KiB", i, len(body))
		}
		allInline.WriteString(body)
	}
	for _, wantFile := range []string{"docs/specs/18-big/spec.md", "internal/p00/service.go", "internal/p05/service.go"} {
		if !strings.Contains(allInline.String(), wantFile) {
			t.Errorf("combined arch shards missing %s", wantFile)
		}
	}
	for _, noise := range []string{"SENTINEL_README_SCALE_NOISE", "SENTINEL_GUIDE_SCALE_NOISE"} {
		if strings.Contains(allInline.String(), noise) {
			t.Errorf("combined arch shards leaked Tier 3 noise %s", noise)
		}
	}

	// Lead reviewer clusters normalized candidates into >= 2 batches each <= 64 KiB eff.
	leadReqs := sr.RequestsForRole("lead_reviewer")
	if len(leadReqs) < 2 {
		t.Fatalf("lead_reviewer calls = %d, want >= 2", len(leadReqs))
	}
	clustersByAnchor := map[string][]string{
		`anchor="internal/p00/service.go:10-14"`: nil,
		`anchor="internal/p05/service.go:20-24"`: nil,
	}
	for i, req := range leadReqs {
		if req.Model != "gemini-4-carbon-high" {
			t.Errorf("lead map call %d model = %q, want gemini-4-carbon-high", i, req.Model)
		}
		_, clustersPart, ok := strings.Cut(req.Prompt, "<candidate_clusters ")
		if !ok {
			t.Fatalf("lead map call %d missing <candidate_clusters>", i)
		}
		block := "<candidate_clusters " + clustersPart
		block, _, _ = strings.Cut(block, "</candidate_clusters>")
		if len(block) > 64*1024 {
			t.Errorf("lead map call %d <candidate_clusters> block = %d bytes > 64 KiB", i, len(block))
		}
		for _, cluster := range strings.Split(block, "<candidate_cluster ")[1:] {
			for anchor := range clustersByAnchor {
				if strings.Contains(cluster, anchor) {
					clustersByAnchor[anchor] = append(clustersByAnchor[anchor], cluster)
				}
			}
		}
	}
	for anchor, want := range map[string]struct {
		lenses []string
		count  int
	}{
		`anchor="internal/p00/service.go:10-14"`: {lenses: []string{"architecture", "correctness", "standards"}, count: 3},
		`anchor="internal/p05/service.go:20-24"`: {lenses: []string{"correctness", "simplification"}, count: 2},
	} {
		found := clustersByAnchor[anchor]
		if len(found) != 1 {
			t.Fatalf("overlapping candidates %s formed %d clusters across batches, want exactly 1 merged cluster", anchor, len(found))
		}
		cluster := found[0]
		if got := strings.Count(cluster, anchor); got < want.count {
			t.Fatalf("merged cluster %s contains %d candidate anchors, want at least %d:\n%s", anchor, got, want.count, cluster)
		}
		for _, lens := range want.lenses {
			if !strings.Contains(cluster, `lens="`+lens+`"`) {
				t.Errorf("merged cluster %s missing lens %q:\n%s", anchor, lens, cluster)
			}
		}
	}

	var env protocol.SessionEnvelope
	if err := json.Unmarshal([]byte(stdout), &env); err != nil {
		t.Fatalf("unmarshal envelope: %v", err)
	}
	if len(env.Findings) != 2 {
		t.Fatalf("expected 2 merged findings, got %d: %+v", len(env.Findings), env.Findings)
	}
	byTitle := make(map[string]protocol.Finding, len(env.Findings))
	for i := range env.Findings {
		byTitle[env.Findings[i].Title] = env.Findings[i]
	}
	for _, tc := range []struct {
		title      string
		wantLenses string
		wantLevel  protocol.VerificationLevel
	}{
		{title: "Missing mutex guard", wantLenses: `["architecture","correctness","standards"]`, wantLevel: protocol.VerificationLevelNewRegressionTest},
		{title: "Shared cache invalidation", wantLenses: `["correctness","simplification"]`, wantLevel: protocol.VerificationLevelExistingChecks},
	} {
		finding, ok := byTitle[tc.title]
		if !ok {
			t.Fatalf("missing merged finding %q in %+v", tc.title, env.Findings)
		}
		if finding.ID == "" || finding.Severity != protocol.SeverityBlocking || finding.VerificationLevel != tc.wantLevel || !finding.RequiresVerification {
			t.Fatalf("unexpected merged finding %q: %+v", tc.title, finding)
		}
		gotLenses, _ := json.Marshal(finding.Lenses)
		if string(gotLenses) != tc.wantLenses {
			t.Fatalf("merged lenses for %q = %s, want %s", tc.title, string(gotLenses), tc.wantLenses)
		}
	}
}

func TestWaveCheckpointSameSnapshotResumeInvalidationAndNoCache(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	seedWaveSweepBaseRepo(t, f)
	f.WriteConfig("concurrency: 1\nsession:\n  shard_max_files: 3\nlenses:\n  architecture:\n    model: gemini-4-carbon-high\n  spec:\n    model: gemini-helium-high\n  simplification:\n    enabled: true\n")

	// Run 1: correctness shard 1 fails through its unified timeout retry and
	// lead_reviewer fails -> exit 1, leaving successful shard/lens entries in
	// wave_checkpoint/.
	sr1 := newWaveSweepCleanRunner(`{"new_findings":[],"suppressed_by_precedent":[]}`)
	sr1.OnRoleCall("correctness", 0, testutil.ScriptedResponse{Err: runner.ErrTimeout})
	sr1.OnRoleCall("correctness", 1, testutil.ScriptedResponse{Err: runner.ErrTimeout})
	sr1.OnRole("lead_reviewer", testutil.ScriptedResponse{Err: errors.New("transient lead failure")})
	if code1, _, _ := runWaveSweepCLI(t, f, sr1, "start", "--json"); code1 != protocol.ExitRuntimeError {
		t.Fatalf("run 1 exit = %d, want 1", code1)
	}
	ckptDir := filepath.Join(f.Layout().WorktreeStateDir, "wave_checkpoint")
	if _, err := os.Stat(filepath.Join(ckptDir, "manifest.json")); err != nil {
		t.Fatalf("expected wave_checkpoint/manifest.json after run 1, err=%v", err)
	}

	// Run 2: identical snapshot -> reuse all cached ok tasks; re-run only failed correctness shard + lead.
	sr2 := newWaveSweepCleanRunner(`{"new_findings":[],"suppressed_by_precedent":[]}`)
	code2, stdout2, stderr2 := runWaveSweepCLI(t, f, sr2, "start", "--json")
	if code2 != protocol.ExitApproved {
		t.Fatalf("run 2 exit = %d, want 0 (stderr=%s stdout=%s)", code2, stderr2, stdout2)
	}
	for _, role := range []string{"spec", "standards", "architecture", "simplification", "verification"} {
		if got := sr2.CallCount(role); got != 0 {
			t.Errorf("run 2 expected 0 calls for cached %q, got %d", role, got)
		}
	}
	if got := sr2.CallCount("correctness"); got != 1 {
		t.Errorf("run 2 expected exactly 1 retry call for failed correctness shard, got %d", got)
	}
	if got := sr2.CallCount("lead_reviewer"); got != 1 {
		t.Errorf("run 2 expected 1 lead_reviewer call, got %d", got)
	}

	// Run 3: --no-cache clears checkpoint and re-runs all lenses.
	sr3 := newWaveSweepCleanRunner(`{"new_findings":[],"suppressed_by_precedent":[]}`)
	if code3, _, stderr3 := runWaveSweepCLI(t, f, sr3, "start", "--no-cache", "--json"); code3 != protocol.ExitApproved {
		t.Fatalf("run 3 --no-cache exit = %d (stderr=%s)", code3, stderr3)
	}
	if sr3.CallCount("standards") != 3 || sr3.CallCount("correctness") != 2 || sr3.CallCount("architecture") != 1 {
		t.Fatalf("run 3 --no-cache did not re-run all lenses: std=%d corr=%d arch=%d",
			sr3.CallCount("standards"), sr3.CallCount("correctness"), sr3.CallCount("architecture"))
	}

	// Run 4: 1-byte workspace change invalidates manifest and re-runs all lenses.
	f.WriteFile("pkg/gamma/gamma.go", []byte("package gamma\n\nfunc Diff(a, b int) int { return a - b } // x\n"))
	sr4 := newWaveSweepCleanRunner(`{"new_findings":[],"suppressed_by_precedent":[]}`)
	if code4, _, stderr4 := runWaveSweepCLI(t, f, sr4, "start", "--json"); code4 != protocol.ExitApproved {
		t.Fatalf("run 4 changed tree exit = %d (stderr=%s)", code4, stderr4)
	}
	if sr4.CallCount("standards") != 3 || sr4.CallCount("correctness") != 2 || sr4.CallCount("architecture") != 1 {
		t.Fatalf("run 4 changed tree did not invalidate checkpoint: std=%d corr=%d arch=%d",
			sr4.CallCount("standards"), sr4.CallCount("correctness"), sr4.CallCount("architecture"))
	}

	// Run 5: config.yaml change invalidates manifest and re-runs all lenses.
	f.WriteConfig("session:\n  shard_max_files: 3\n  rebuttal_reject_limit: 4\n")
	sr5 := newWaveSweepCleanRunner(`{"new_findings":[],"suppressed_by_precedent":[]}`)
	if code5, _, stderr5 := runWaveSweepCLI(t, f, sr5, "start", "--json"); code5 != protocol.ExitApproved {
		t.Fatalf("run 5 changed config exit = %d (stderr=%s)", code5, stderr5)
	}
	if sr5.CallCount("standards") != 3 || sr5.CallCount("correctness") != 2 || sr5.CallCount("architecture") != 1 {
		t.Fatalf("run 5 changed config did not invalidate checkpoint: std=%d corr=%d arch=%d",
			sr5.CallCount("standards"), sr5.CallCount("correctness"), sr5.CallCount("architecture"))
	}
}

func TestPreExecCircuitBreakersAmplificationWarningAndTokenBudgetEscalation(t *testing.T) {
	t.Run("breaker 1 blocks unpinned routine lens using carbon before spawning runner", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		seedWaveSweepBaseRepo(t, f)
		lensesDir := filepath.Join(f.CRHome, "lenses")
		if err := os.MkdirAll(lensesDir, 0o700); err != nil {
			t.Fatalf("mkdir lenses: %v", err)
		}
		if err := os.WriteFile(filepath.Join(lensesDir, "standards.md"), []byte("---\nmodel: gemini-4-carbon-high\n---\nCheck standards.\n"), 0o600); err != nil {
			t.Fatalf("write global standards lens: %v", err)
		}
		sr := newWaveSweepCleanRunner(`{"new_findings":[],"suppressed_by_precedent":[]}`)
		code, _, stderr := runWaveSweepCLI(t, f, sr, "start", "--json")
		if code != protocol.ExitRuntimeError {
			t.Fatalf("exit = %d, want 1 (stderr=%s)", code, stderr)
		}
		if !strings.Contains(strings.ToLower(stderr), "carbon") {
			t.Fatalf("expected carbon circuit-breaker message in stderr, got %s", stderr)
		}
		if len(sr.Requests()) != 0 {
			t.Fatalf("expected 0 runner calls when breaker 1 trips, got %d", len(sr.Requests()))
		}

		// Explicit config.yaml override allows carbon on routine lens.
		f.WriteConfig("lenses:\n  standards:\n    model: gemini-4-carbon-high\n")
		code2, _, stderr2 := runWaveSweepCLI(t, f, sr, "start", "--json")
		if code2 != protocol.ExitApproved {
			t.Fatalf("explicit config override exit = %d, want 0 (stderr=%s)", code2, stderr2)
		}
	})

	t.Run("soft warning high_token_amplification fires on non-verification lens only", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		seedWaveSweepBaseRepo(t, f)
		sr := newWaveSweepCleanRunner(`{"new_findings":[],"suppressed_by_precedent":[]}`)
		sr.OnRole("correctness", testutil.ScriptedResponse{
			Result: protocol.RunResult{
				Output: "## correctness\nNo issues.\n",
				Tokens: protocol.TokenUsage{InputTokens: 160000, OutputTokens: 300},
			},
		})
		sr.OnRole("verification", testutil.ScriptedResponse{
			Result: protocol.RunResult{
				Output: "## verification\nNo issues.\n",
				Tokens: protocol.TokenUsage{InputTokens: 160000, OutputTokens: 300},
			},
		})
		code, stdout, stderr := runWaveSweepCLI(t, f, sr, "start", "--json")
		if code != protocol.ExitApproved {
			t.Fatalf("exit = %d, want 0 (stderr=%s stdout=%s)", code, stderr, stdout)
		}
		var env protocol.SessionEnvelope
		if err := json.Unmarshal([]byte(stdout), &env); err != nil {
			t.Fatalf("unmarshal envelope: %v", err)
		}
		sawCorr := false
		sawVerify := false
		for _, w := range env.Warnings {
			if w.Code != protocol.WarningHighTokenAmplification {
				continue
			}
			if w.Lens == "correctness" {
				sawCorr = true
			}
			if w.Lens == "verification" {
				sawVerify = true
			}
		}
		if !sawCorr || sawVerify {
			t.Fatalf("expected high_token_amplification on correctness only (sawCorr=%t sawVerify=%t), warnings=%+v", sawCorr, sawVerify, env.Warnings)
		}
	})

	t.Run("session.max_input_tokens aborts queued tasks in start with exit 20", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		seedWaveSweepBaseRepo(t, f)
		f.WriteConfig("concurrency: 1\nsession:\n  max_input_tokens: 5000\n")
		sr := testutil.NewScriptedRunner()
		for _, role := range []string{"spec", "standards", "architecture", "correctness", "simplification", "security", "verification"} {
			sr.OnRole(role, testutil.ScriptedResponse{
				Result: protocol.RunResult{
					Output: cliTestLensOutput(role),
					Tokens: protocol.TokenUsage{InputTokens: 3000, OutputTokens: 100},
				},
			})
		}
		sr.OnRole("lead_reviewer", testutil.ScriptedResponse{
			Result: protocol.RunResult{JSON: []byte(`{"new_findings":[],"suppressed_by_precedent":[]}`)},
		})
		code, stdout, stderr := runWaveSweepCLI(t, f, sr, "start", "--json")
		if code != protocol.ExitEscalated {
			t.Fatalf("exit = %d, want 20 (stderr=%s stdout=%s)", code, stderr, stdout)
		}
		var env protocol.SessionEnvelope
		if err := json.Unmarshal([]byte(stdout), &env); err != nil {
			t.Fatalf("unmarshal envelope: %v", err)
		}
		if env.SessionStatus != protocol.SessionStatusEscalated || env.EscalationReason == nil || *env.EscalationReason != protocol.EscalationReasonTokenBudgetExceeded {
			t.Fatalf("unexpected escalation envelope: status=%s reason=%v", env.SessionStatus, env.EscalationReason)
		}
		if sr.CallCount("lead_reviewer") != 0 {
			t.Fatalf("expected 0 lead_reviewer calls after start budget abort, got %d", sr.CallCount("lead_reviewer"))
		}
		if len(sr.Requests()) > 3 {
			t.Fatalf("expected queued tasks aborted after exceeding 5000 tokens, got %d calls", len(sr.Requests()))
		}
		resolveCode, resolveOut, resolveErr := runWaveSweepCLI(t, f, sr, "resolve", env.SessionID, "--action", "uphold", "--note", "budget raised", "--json")
		if resolveCode != protocol.ExitApproved {
			t.Fatalf("resolve token-budget escalation exit=%d want 0 stderr=%s stdout=%s", resolveCode, resolveErr, resolveOut)
		}
		var resolved protocol.SessionEnvelope
		if err := json.Unmarshal([]byte(resolveOut), &resolved); err != nil {
			t.Fatalf("unmarshal resolve envelope: %v", err)
		}
		if resolved.SessionStatus != protocol.SessionStatusApproved {
			t.Fatalf("resolved session status = %s, want APPROVED", resolved.SessionStatus)
		}
	})

	t.Run("session.max_input_tokens preserves APPROVED outcome across cr reply", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		seedWaveSweepBaseRepo(t, f)
		f.WriteConfig("session:\n  max_input_tokens: 15000\n")
		leadJSON := `{
			"new_findings": [{
				"lenses": ["correctness"],
				"severity": "blocking",
				"file": "pkg/beta/beta.go",
				"start_line": 3,
				"end_line": 3,
				"title": "Beta bug",
				"summary": "Fix beta",
				"evidence": "pkg/beta/beta.go:3",
				"rule_or_spec_ref": "",
				"requires_verification": true,
				"verification_level": "existing_checks"
			}],
			"suppressed_by_precedent": []
		}`
		sr := newWaveSweepCleanRunner(leadJSON)
		sr.OnRoleCall("lead_reviewer", 1, testutil.ScriptedResponse{
			Result: protocol.RunResult{
				JSON:   []byte(`{"finding_updates":[{"finding_id":"F-001","next_status":"fixed","reviewer_note":"ok"}],"delta_new_findings":[],"suppressed_by_precedent":[]}`),
				Tokens: protocol.TokenUsage{InputTokens: 6000, OutputTokens: 200},
			},
		})
		startEnv := startTwoFindingSession(t, f, sr)
		f.WriteFile("pkg/beta/beta.go", []byte("package beta\n\nfunc Sum(a, b int) int { return a + b + 0 }\n"))
		code2, r2Env := replyWithPayload(t, f, sr, startEnv.SessionID, protocol.ReplyPayload{
			Responses: []protocol.FindingResponse{{
				FindingID:    "F-001",
				Action:       protocol.ReplyActionFix,
				Summary:      "Fixed beta",
				Verification: &protocol.VerificationEvidence{Command: "go test ./pkg/beta", OutputSummary: "PASS"},
			}},
		})
		if code2 != protocol.ExitApproved {
			t.Fatalf("reply exit = %d, want 0 (completed APPROVED must not be overwritten by token budget)", code2)
		}
		if r2Env.SessionStatus != protocol.SessionStatusApproved || r2Env.EscalationReason != nil {
			t.Fatalf("unexpected reply outcome: status=%s reason=%v", r2Env.SessionStatus, r2Env.EscalationReason)
		}
	})
}
