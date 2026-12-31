package cli

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/runner"
	"github.com/hryang/code-review/internal/telemetry"
	"github.com/hryang/code-review/internal/testutil"
)

func TestSpec21ArchitectureMaxTurnsAndRetryTelemetry(t *testing.T) {
	t.Run("1x complete direct review sends MaxTurns 2", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		f.WriteFile("pkg/a/a.go", []byte("package a\nfunc A() int { return 1 }\n"))
		f.CommitAll("base")
		f.WriteFile("pkg/a/a.go", []byte("package a\ntype A interface { Run() int }\n"))

		sr := newDefaultLeadPassRunnerWithoutArch()
		sr.OnRole("architecture", testutil.ScriptedResponse{Result: protocol.RunResult{Output: "OK\n"}})
		code, _, stderr := runSpec15CLI(t, f, sr, "start", "--json")
		if code != protocol.ExitApproved {
			t.Fatalf("start exit=%d stderr=%s", code, stderr)
		}
		reqs := sr.RequestsForRole("architecture")
		if len(reqs) != 1 {
			t.Fatalf("architecture calls=%d, want 1", len(reqs))
		}
		if reqs[0].MaxTurns != 1 || !reqs[0].DisableTools {
			t.Errorf("architecture complete MaxTurns=%d DisableTools=%t, want 1/true", reqs[0].MaxTurns, reqs[0].DisableTools)
		}
		if !strings.Contains(reqs[0].Prompt, "ZERO tool turns (MaxTurns=1)") {
			t.Errorf("complete architecture prompt must instruct zero tool turns:\n%s", reqs[0].Prompt)
		}
	})

	t.Run("multi-shard sends MaxTurns 2 and 1 parallel Read budget", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		seedLargeScaleWaveRepo(t, f)
		sr := newDefaultLeadPassRunnerWithoutArch()
		sr.OnRole("architecture", testutil.ScriptedResponse{Result: protocol.RunResult{Output: "OK\n"}})
		code, _, stderr := runSpec15CLI(t, f, sr, "start", "--json")
		if code != protocol.ExitApproved {
			t.Fatalf("start exit=%d stderr=%s", code, stderr)
		}
		reqs := sr.RequestsForRole("architecture")
		if len(reqs) < 2 {
			t.Fatalf("architecture shards=%d, want >=2", len(reqs))
		}
		for i := range reqs {
			if reqs[i].MaxTurns != 2 {
				t.Errorf("shard %d MaxTurns=%d, want 2", i, reqs[i].MaxTurns)
			}
			if !strings.Contains(reqs[i].Prompt, "at most 1 parallel Read turn (MaxTurns=2)") {
				t.Errorf("shard %d missing 1 parallel Read budget", i)
			}
		}
	})

	t.Run("max turns triggers zero-tool retry, lens_max_turns warning, and dual telemetry", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		f.WriteFile("pkg/a/a.go", []byte("package a\nfunc A() int { return 1 }\n"))
		f.CommitAll("base")
		f.WriteFile("pkg/a/a.go", []byte("package a\ntype A interface { Run() int }\n"))

		sr := newDefaultLeadPassRunnerWithoutArch()
		archCalls := 0
		sr.OnRoleFunc("architecture", func(_ context.Context, req protocol.RunRequest, _ int) (protocol.RunResult, error) {
			archCalls++
			if archCalls == 1 {
				if req.MaxTurns != 1 || !req.DisableTools {
					t.Errorf("first architecture MaxTurns=%d DisableTools=%t, want 1/true", req.MaxTurns, req.DisableTools)
				}
				return protocol.RunResult{Tokens: protocol.TokenUsage{InputTokens: 40, NumTurns: 2}}, runner.ErrMaxTurns
			}
			if req.MaxTurns != 1 || !req.DisableTools {
				t.Errorf("architecture retry MaxTurns=%d DisableTools=%t, want 1/true", req.MaxTurns, req.DisableTools)
			}
			if !strings.Contains(req.Prompt, "<cr_zero_tool_retry_override>") {
				t.Errorf("architecture retry missing zero-tool override")
			}
			return protocol.RunResult{Output: "No architectural issues found.\n"}, nil
		})
		code, stdout, stderr := runSpec15CLI(t, f, sr, "start", "--json")
		if code != protocol.ExitApproved || archCalls != 2 {
			t.Fatalf("recovery exit=%d archCalls=%d stderr=%s", code, archCalls, stderr)
		}
		var env protocol.SessionEnvelope
		if err := json.Unmarshal([]byte(stdout), &env); err != nil {
			t.Fatalf("unmarshal envelope: %v", err)
		}
		if !hasWarningCode(env.Warnings, protocol.WarningLensMaxTurns) {
			t.Fatalf("expected lens_max_turns warning, got %+v", env.Warnings)
		}
		events := readRunnerEvents(t, filepath.Join(f.RepoStateDir(), "stats", telemetry.EventsFileName), "architecture")
		if len(events) < 2 {
			t.Fatalf("expected dual architecture events, got %+v", events)
		}
		if events[0].Status != string(telemetry.RunnerStatusError) || events[0].SkipOrErrorCode != "max_turns_exceeded" || events[0].MaxTurns != 1 {
			t.Fatalf("first architecture event=%+v", events[0])
		}
		if events[1].Status != string(telemetry.RunnerStatusOK) || events[1].SkipOrErrorCode != "zero_tool_retry_ok" {
			t.Fatalf("retry architecture event=%+v", events[1])
		}
	})
}

type spec21LateBlockingFinalResult struct {
	fixture     *testutil.RepoFixture
	code        int
	env         protocol.SessionEnvelope
	finalChecks int
	stderr      string
}

func runSpec21LateBlockingFinalCheck(t *testing.T, late *protocol.LeadDeltaFinding) spec21LateBlockingFinalResult {
	t.Helper()
	f := testutil.NewRepoFixture(t)
	f.WriteFile("rewrite.go", []byte("a\nb\nc\nd\ne\n"))
	f.WriteFile("late.go", []byte("x\ny\nz\n"))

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
						DeltaNewFindings: []protocol.LeadDeltaFinding{*late},
					},
				}, nil
			}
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
	f.WriteFile("rewrite.go", []byte("A\nB\nC\nd\ne\n"))
	code, env, stderr := mustReplyJSON(t, f, orch, time.Now, []string{startEnv.SessionID}, &protocol.ReplyPayload{
		Responses: []protocol.FindingResponse{fixedFix("F-001")},
	}, true)
	return spec21LateBlockingFinalResult{fixture: f, code: code, env: env, finalChecks: finalChecks, stderr: stderr}
}

func TestSpec21FinalCheckDowngradesLateBlockingOnUnchangedFile(t *testing.T) {
	res := runSpec21LateBlockingFinalCheck(t, &protocol.LeadDeltaFinding{
		Lenses:    []string{"architecture"},
		Severity:  protocol.SeverityBlocking,
		File:      "late.go",
		StartLine: 2,
		EndLine:   2,
		Title:     "Late finding on unchanged Round 1 file",
		Summary:   "Routine late observation",
		Evidence:  "late.go:2",
	})
	if res.code != protocol.ExitApproved || res.finalChecks != 1 {
		t.Fatalf("expected exit 0 after late downgrade, got code=%d finalChecks=%d stderr=%s", res.code, res.finalChecks, res.stderr)
	}
	if len(res.env.Findings) != 2 {
		t.Fatalf("expected 2 findings, got %+v", res.env.Findings)
	}
	late := res.env.Findings[1]
	if late.Title != "Late finding on unchanged Round 1 file" {
		t.Fatalf("unexpected late finding: %+v", late)
	}
	if late.Severity != protocol.SeverityAdvisory {
		t.Fatalf("late blocking finding on unchanged Round 1 file must downgrade to advisory, got %s", late.Severity)
	}
	if !late.LateBlocking {
		t.Fatalf("downgraded late finding must record late_blocking=true: %+v", late)
	}
	outcomes := readTelemetryOutcomes(t, res.fixture)
	if len(outcomes) == 0 || outcomes[len(outcomes)-1].LateBlockingFindings == nil ||
		*outcomes[len(outcomes)-1].LateBlockingFindings != 1 {
		t.Fatalf("expected late_blocking_findings=1 in outcomes, got %+v", outcomes)
	}
}

func TestSpec21FinalCheckKeepsSecurityAndDataLossLateBlocking(t *testing.T) {
	for _, tc := range []struct {
		name   string
		lenses []string
		title  string
	}{
		{name: "security", lenses: []string{"security", "architecture"}, title: "Credential leak in handler"},
		{name: "data loss", lenses: []string{"architecture"}, title: "Data loss on partial write"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := runSpec21LateBlockingFinalCheck(t, &protocol.LeadDeltaFinding{
				Lenses:    tc.lenses,
				Severity:  protocol.SeverityBlocking,
				File:      "late.go",
				StartLine: 2,
				EndLine:   2,
				Title:     tc.title,
				Summary:   tc.title,
				Evidence:  "late.go:2",
			})
			if res.code != protocol.ExitChangesRequested {
				t.Fatalf("expected exit 10 for exempt late finding, got code=%d stderr=%s", res.code, res.stderr)
			}
			if len(res.env.Findings) != 2 || res.env.Findings[1].Severity != protocol.SeverityBlocking {
				t.Fatalf("security/data-loss late finding must stay blocking: %+v", res.env.Findings)
			}
		})
	}
}

func TestSpec21ArchitecturePromptRegistersTelemetryBlockBytes(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	seedSpec21TelemetryRepo(t, f)
	sr := newSpec21ScriptedRunner(t)
	if code, stdout, stderr := runSpec15CLI(t, f, sr, "start", "--spec", "docs/specs/21-demo/spec.md", "--no-exec-verify", "--json"); code != protocol.ExitChangesRequested {
		t.Fatalf("exit=%d stderr=%s stdout=%s", code, stderr, stdout)
	}
	events := readTelemetryEvents(t, f)
	var arch *telemetry.RunnerInvocationPayload
	for i := range events {
		if events[i].EventType == telemetry.EventTypeRunnerInvocation && events[i].RunnerInvocation != nil && events[i].RunnerInvocation.Role == "architecture" {
			arch = events[i].RunnerInvocation
			break
		}
	}
	if arch == nil {
		t.Fatal("missing architecture invocation event")
	}
	if arch.PromptGlobalHeaderBytes == nil || *arch.PromptGlobalHeaderBytes == 0 {
		t.Errorf("architecture prompt_global_header_bytes missing/zero: %+v", arch)
	}
	if arch.PromptAuthorityBytes == nil || *arch.PromptAuthorityBytes == 0 {
		t.Errorf("architecture prompt_authority_bytes missing/zero: %+v", arch)
	}
	if arch.PromptPayloadBytes == nil || *arch.PromptPayloadBytes == 0 {
		t.Errorf("architecture prompt_payload_bytes missing/zero: %+v", arch)
	}
	archReqs := sr.RequestsForRole("architecture")
	if len(archReqs) != 1 {
		t.Fatalf("architecture requests=%d, want 1", len(archReqs))
	}
	for tag, got := range map[string]*int{
		"cr_arch_global_skeleton": arch.PromptGlobalHeaderBytes,
		"cr_authority_docs":       arch.PromptAuthorityBytes,
		"cr_arch_shard_payload":   arch.PromptPayloadBytes,
	} {
		block := extractPromptBlock(t, archReqs[0].Prompt, tag)
		if got == nil || *got != len(block) {
			t.Errorf("%s telemetry=%v want %d", tag, got, len(block))
		}
	}
}
