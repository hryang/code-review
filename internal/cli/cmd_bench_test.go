package cli

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/hryang/code-review/internal/bench"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/testutil"
)

type benchStubOrchestrator struct {
	gotReq protocol.Round1Request
	res    protocol.Round1Result
	err    error
}

func (s *benchStubOrchestrator) StartRound1(_ context.Context, req protocol.Round1Request) (protocol.Round1Result, error) { //nolint:gocritic // satisfies protocol.ReviewOrchestrator signature
	s.gotReq = req
	return s.res, s.err
}

func (*benchStubOrchestrator) ReplyRound(_ context.Context, _ protocol.ReplyRoundRequest) (protocol.ReplyRoundResult, error) { //nolint:gocritic // satisfies protocol.ReviewOrchestrator signature
	return protocol.ReplyRoundResult{}, nil
}

func TestCmdBenchEmitsStrictCommentsJSONAndExitsZero(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("service.go", []byte("package main\n\nfunc run() { panic(\"boom\") }\n"))
	metaRaw, err := json.Marshal(bench.TaskMetadata{BaseCommit: "HEAD", Title: "Test PR"})
	if err != nil {
		t.Fatalf("marshal meta: %v", err)
	}
	instPath := filepath.Join(t.TempDir(), "instruction.md")
	inst := "<!-- validation-bench-task " + base64.StdEncoding.EncodeToString(metaRaw) + " -->\nReview this PR.\n"
	if err := os.WriteFile(instPath, []byte(inst), 0o600); err != nil {
		t.Fatalf("write instruction: %v", err)
	}

	stub := &benchStubOrchestrator{
		res: protocol.Round1Result{
			Output: protocol.LeadRound1Output{
				NewFindings: []protocol.LeadNewFinding{
					{
						Lenses:            []string{"correctness"},
						Severity:          protocol.SeverityBlocking,
						File:              "service.go",
						StartLine:         3,
						EndLine:           3,
						Title:             "Unconditional panic on common path",
						Summary:           "run() panics unconditionally.",
						Evidence:          "service.go:3",
						VerificationLevel: protocol.VerificationLevelNewRegressionTest,
					},
					{
						Lenses:            []string{"standards"},
						Severity:          protocol.SeverityAdvisory,
						File:              "service.go",
						StartLine:         1,
						EndLine:           1,
						Title:             "Minor naming clarity",
						Summary:           "Consider clearer package doc.",
						Evidence:          "service.go:1",
						VerificationLevel: protocol.VerificationLevelNone,
					},
				},
			},
		},
	}

	var stdout, stderr bytes.Buffer
	code := Execute(t.Context(), []string{
		"bench",
		"--repo", f.RepoDir,
		"--tier", "plus",
		"--instruction", instPath,
		"--hermetic=false",
	}, nil, &stdout, &stderr, Dependencies{
		WorkDir:      f.RepoDir,
		HomeDir:      f.HomeDir,
		CRHome:       f.CRHome,
		Orchestrator: stub,
		NoTelemetry:  true,
	})
	if code != protocol.ExitApproved {
		t.Fatalf("exit code = %d, want 0 (stderr: %s)", code, stderr.String())
	}
	if stub.gotReq.BaseRef != "greptile-base" {
		t.Fatalf("BaseRef = %q, want greptile-base from blind snapshot", stub.gotReq.BaseRef)
	}
	if stub.gotReq.Tier != protocol.ReviewTierPlus {
		t.Fatalf("Tier = %q, want plus", stub.gotReq.Tier)
	}
	if !stub.gotReq.NoExecVerify {
		t.Fatal("expected NoExecVerify=true by default in bench mode")
	}

	var parsed bench.Output
	if err := json.Unmarshal(stdout.Bytes(), &parsed); err != nil {
		t.Fatalf("invalid stdout JSON %q: %v", stdout.String(), err)
	}
	if len(parsed.Comments) != 2 {
		t.Fatalf("comments len = %d, want 2: %+v", len(parsed.Comments), parsed.Comments)
	}
	if parsed.Comments[0].Severity != "P0" || parsed.Comments[0].FilePath != "service.go" {
		t.Fatalf("comment[0] = %+v, want P0 service.go", parsed.Comments[0])
	}
	if parsed.Comments[1].Severity != "P2" {
		t.Fatalf("comment[1] severity = %q, want P2", parsed.Comments[1].Severity)
	}
}

func TestCmdBenchRejectsInvalidTier(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := Execute(t.Context(), []string{"bench", "--tier", "invalid"}, nil, &stdout, &stderr, Dependencies{
		WorkDir: t.TempDir(),
		HomeDir: t.TempDir(),
		CRHome:  t.TempDir(),
	})
	if code != protocol.ExitRuntimeError {
		t.Fatalf("exit code = %d, want %d", code, protocol.ExitRuntimeError)
	}
}
