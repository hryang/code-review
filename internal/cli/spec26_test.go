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

	"github.com/hryang/code-review/internal/bench"
	"github.com/hryang/code-review/internal/eval"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/testutil"
)

func TestSpec26EvalCaseCommaTrimDedupAndUnknownBeforeRun(t *testing.T) {
	moduleRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("abs: %v", err)
	}
	goldenDir := filepath.Join(moduleRoot, "testdata", "eval")

	calls := 0
	factory := func(_ *eval.Case, _ string) protocol.Runner {
		calls++
		sr := testutil.NewScriptedRunner()
		sr.SetDefault(testutil.ScriptedResponse{Result: protocol.RunResult{JSON: []byte(`{"findings":[]}`)}})
		sr.OnRole("lead_reviewer", testutil.ScriptedResponse{Result: protocol.RunResult{JSON: []byte(`{"new_findings":[],"refutations":[],"merges":[],"suppressed_by_precedent":[]}`)}})
		return sr
	}
	var stdout, stderr bytes.Buffer
	code := Execute(t.Context(), []string{
		"eval", "--dir", goldenDir, "--case", "pos-01-concurrent-map-race,does-not-exist,also-unknown",
	}, nil, &stdout, &stderr, Dependencies{WorkDir: t.TempDir(), HomeDir: t.TempDir(), CRHome: t.TempDir(), EvalRunnerFactory: factory})
	if code != protocol.ExitRuntimeError {
		t.Fatalf("unknown --case exit=%d want 1 stderr=%s", code, stderr.String())
	}
	if calls != 0 {
		t.Fatalf("unknown --case must reject before Runner calls, got calls=%d", calls)
	}
	if !strings.Contains(stderr.String(), "does-not-exist") || !strings.Contains(stderr.String(), "also-unknown") {
		t.Fatalf("stderr must list unknown IDs: %s", stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	calls = 0
	code = Execute(t.Context(), []string{"eval", "--dir", goldenDir, "--case", " , "}, nil, &stdout, &stderr, Dependencies{
		WorkDir: t.TempDir(), HomeDir: t.TempDir(), CRHome: t.TempDir(), EvalRunnerFactory: factory,
	})
	if code != protocol.ExitRuntimeError || calls != 0 {
		t.Fatalf("comma-only --case must select no cases and exit 1: code=%d calls=%d stderr=%s", code, calls, stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	calls = 0
	code = Execute(t.Context(), []string{
		"eval", "--dir", goldenDir, "--subset", "negative",
		"--case", " neg-01-clean-go-refactor , neg-02-clean-frontend-native-dialog , neg-01-clean-go-refactor , ",
		"--json",
	}, nil, &stdout, &stderr, Dependencies{WorkDir: t.TempDir(), HomeDir: t.TempDir(), CRHome: t.TempDir(), EvalRunnerFactory: factory})
	if code != protocol.ExitApproved {
		t.Fatalf("comma eval exit=%d stderr=%s stdout=%s", code, stderr.String(), stdout.String())
	}
	var report eval.SuiteReport
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("unmarshal report: %v", err)
	}
	if report.TotalCases != 2 || !report.Passed {
		t.Fatalf("comma --case should trim/dedup to 2 cases and pass: total=%d passed=%v", report.TotalCases, report.Passed)
	}
	if calls != 2 {
		t.Fatalf("factory calls=%d want 2 selected cases", calls)
	}
}

type spec26OrchStub struct {
	findings []protocol.LeadNewFinding
	diag     *protocol.StageDiagnostics
	err      error
	cost     float64
}

//nolint:gocritic // satisfies protocol.ReviewOrchestrator interface signature
func (s *spec26OrchStub) StartRound1(_ context.Context, _ protocol.Round1Request) (protocol.Round1Result, error) {
	if s.err != nil {
		return protocol.Round1Result{}, s.err
	}
	return protocol.Round1Result{
		Output:           protocol.LeadRound1Output{NewFindings: s.findings, Refutations: []protocol.LeadRefutation{}, Merges: []protocol.LeadMerge{}, SuppressedByPrecedent: []protocol.SuppressedFinding{}},
		StageDiagnostics: s.diag,
		CostUSD:          s.cost, CostAccuracy: protocol.CostAccuracyExact, TotalInputTokens: 100, TotalOutputTokens: 20,
	}, nil
}

//nolint:gocritic // satisfies protocol.ReviewOrchestrator interface signature
func (*spec26OrchStub) ReplyRound(_ context.Context, _ protocol.ReplyRoundRequest) (protocol.ReplyRoundResult, error) {
	return protocol.ReplyRoundResult{}, nil
}

func TestSpec26BenchSuiteStageDiagnosticsArtifactAndPairScores(t *testing.T) {
	root := t.TempDir()
	_, base, head := makeTaskRepo(t, root, "org/repo")
	dataDir := filepath.Join(root, "data")
	issues := `[{"issueId":"vb-1","description":"panic on input","category":"bug","severity":"P1","locations":[{"filePath":"a.go","startLine":2,"endLine":2}],"commentBodies":["panic"]},{"issueId":"vb-2","description":"other bug","category":"bug","severity":"P2","locations":[{"filePath":"a.go","startLine":1,"endLine":1}],"commentBodies":["other"]}]`
	writeSyntheticDataset(t, dataDir, "task-1", "org/repo", base, head, 2, issues)
	crHome := filepath.Join(root, "cr-home")
	homeDir := filepath.Join(root, "home")
	_ = os.MkdirAll(crHome, 0o750)
	_ = os.MkdirAll(homeDir, 0o750)
	diag := &protocol.StageDiagnostics{
		SchemaVersion: 1, Stage1Candidates: 2, Stage2ADroppedCount: 1, Stage2ASurvivingCandidates: 1,
		Stage2AClusters: 1, Stage2BKeptClusters: 1, Stage2BKeptCandidates: 1,
		FinalKeptFindingsEmitted: 1, FinalFindings: 1,
		Stage2ADropped: []protocol.Stage2ADroppedEntry{{File: "unrelated.go", Line: 1, CandidateCount: 1, Reason: "off_diff"}},
	}
	orch := &spec26OrchStub{diag: diag, findings: []protocol.LeadNewFinding{{
		Lenses: []string{"correctness"}, Severity: protocol.SeverityBlocking, File: "a.go", StartLine: 2, EndLine: 2,
		Title: "panic on input", Summary: "f panics Fix: guard nil", FailureScenario: "input triggers panic", Evidence: "a.go:2", VerificationLevel: protocol.VerificationLevelNone,
	}}}
	sr := testutil.NewScriptedRunner()
	sr.OnRole("bench_grader", testutil.ScriptedResponse{Result: protocol.RunResult{
		JSON:   []byte(`{"pairs":[{"issue_index":0,"comment_index":0,"confidence":0.55},{"issue_index":1,"comment_index":0,"confidence":0.1}]}`),
		Tokens: protocol.TokenUsage{InputTokens: 1000, OutputTokens: 100, CostUSD: 0.01, CostAccuracy: protocol.CostAccuracyExact},
	}})
	outDir := filepath.Join(root, "out")
	var stdout, stderr bytes.Buffer
	code := Execute(t.Context(), []string{
		"bench", "suite", "--data-dir", dataDir, "--preset", "all", "--hermetic=false", "--blind=true",
		"--grader-runner", "claude", "--grader-model", "claude-sonnet-5-5", "--json", "--out", outDir,
	}, nil, &stdout, &stderr, Dependencies{
		WorkDir: root, HomeDir: homeDir, CRHome: crHome, Orchestrator: orch, Runner: sr, NoTelemetry: true,
		GitRemoteURLTemplate: "file://" + root + "/{repo}",
	})
	if code != protocol.ExitApproved {
		t.Fatalf("exit=%d stderr=%s stdout=%s", code, stderr.String(), stdout.String())
	}
	diagBytes, err := os.ReadFile(filepath.Join(outDir, "prs", "task-1", "stage_diagnostics.json"))
	if err != nil {
		t.Fatalf("read stage_diagnostics.json: %v", err)
	}
	if len(diagBytes) > 16*1024 {
		t.Fatalf("stage_diagnostics.json bytes=%d want <=16KiB", len(diagBytes))
	}
	var gotDiag protocol.StageDiagnostics
	if unmarshalErr := json.Unmarshal(diagBytes, &gotDiag); unmarshalErr != nil {
		t.Fatalf("parse stage_diagnostics.json: %v", unmarshalErr)
	}
	if gotDiag.Stage1Candidates != 2 || gotDiag.Stage2ADroppedCount != 1 || gotDiag.Stage2BKeptClusters != 1 || gotDiag.FinalFindings != 1 || !strings.Contains(string(diagBytes), `"off_diff"`) || gotDiag.Truncated {
		t.Fatalf("stage diagnostics artifact mismatch: %+v", gotDiag)
	}
	if gotDiag.Stage1Candidates != gotDiag.Stage2ADroppedCount+gotDiag.Stage2ASurvivingCandidates ||
		gotDiag.Stage2AClusters+gotDiag.Stage2SyntheticClusters != gotDiag.Stage2BRefutedClusters+gotDiag.Stage2BMergedClusters+gotDiag.Stage2BSuppressedClusters+gotDiag.Stage2BKeptClusters ||
		gotDiag.Stage2ASurvivingCandidates+gotDiag.Stage2SyntheticCandidates != gotDiag.Stage2BRefutedCandidates+gotDiag.Stage2BMergedCandidates+gotDiag.Stage2BSuppressedCandidates+gotDiag.Stage2BKeptCandidates ||
		gotDiag.FinalKeptFindingsEmitted != gotDiag.FinalFindings+gotDiag.AdvisoryTrimmedFindings {
		t.Fatalf("stage diagnostics closure equations broken: %+v", gotDiag)
	}

	gradingBytes, err := os.ReadFile(filepath.Join(outDir, "prs", "task-1", "grading.json"))
	if err != nil {
		t.Fatalf("read grading.json: %v", err)
	}
	var grading struct {
		UnmatchedComments []bench.UnmatchedComment `json:"unmatchedComments"` //nolint:tagliatelle // legacy grading.json field name
		IssueResults      []map[string]any         `json:"issueResults"`      //nolint:tagliatelle // legacy grading.json field name
		PairScoresSource  string                   `json:"pair_scores_source"`
		PairScores        []bench.PairScore        `json:"pair_scores"`
		IssueBestMatches  []bench.IssueBestMatch   `json:"issue_best_matches"`
	}
	if unmarshalErr := json.Unmarshal(gradingBytes, &grading); unmarshalErr != nil {
		t.Fatalf("parse grading.json: %v", unmarshalErr)
	}
	if grading.PairScoresSource != "builtin" || len(grading.PairScores) != 2 {
		t.Fatalf("grading pair_scores metadata wrong: source=%s pairs=%+v", grading.PairScoresSource, grading.PairScores)
	}
	if grading.PairScores[0].IssueIndex != 0 || grading.PairScores[0].CommentIndex != 0 || grading.PairScores[1].IssueIndex != 1 {
		t.Fatalf("pair_scores ordering wrong: %+v", grading.PairScores)
	}
	if len(grading.IssueBestMatches) != 2 || grading.IssueBestMatches[0].BestConfidence == nil || *grading.IssueBestMatches[0].BestConfidence != 0.55 || grading.IssueBestMatches[0].Matched || grading.IssueBestMatches[1].Matched {
		t.Fatalf("issue_best_matches wrong: %+v", grading.IssueBestMatches)
	}
	if !strings.Contains(string(gradingBytes), `"unmatchedComments"`) || !strings.Contains(string(gradingBytes), `"issueResults"`) {
		t.Fatalf("grading.json lost legacy fields: %s", gradingBytes)
	}

	// Failed PR without Round 1 diagnostics writes available:false + error.
	failDir := filepath.Join(root, "fail-out")
	failOrch := &spec26OrchStub{err: errors.New("boom before round1")}
	stdout.Reset()
	stderr.Reset()
	code = Execute(t.Context(), []string{
		"bench", "suite", "--data-dir", dataDir, "--preset", "all", "--hermetic=false", "--json", "--out", failDir,
	}, nil, &stdout, &stderr, Dependencies{
		WorkDir: root, HomeDir: homeDir, CRHome: crHome, Orchestrator: failOrch, Runner: sr, NoTelemetry: true,
		GitRemoteURLTemplate: "file://" + root + "/{repo}",
	})
	if code == protocol.ExitApproved {
		t.Fatalf("failed PR should return non-zero exit")
	}
	failDiagBytes, err := os.ReadFile(filepath.Join(failDir, "prs", "task-1", "stage_diagnostics.json"))
	if err != nil {
		t.Fatalf("failed PR missing stage_diagnostics.json: %v", err)
	}
	var failDiag map[string]any
	if err := json.Unmarshal(failDiagBytes, &failDiag); err != nil {
		t.Fatalf("parse failed stage diagnostics: %v", err)
	}
	if failDiag["available"] != false || failDiag["schema_version"] != float64(1) || failDiag["error"] == "" {
		t.Fatalf("failed PR stage diagnostics wrong: %v", failDiag)
	}
}

func TestSpec26BenchSuiteExternalGradingArtifact(t *testing.T) {
	root := t.TempDir()
	_, base, head := makeTaskRepo(t, root, "org/repo")
	dataDir := filepath.Join(root, "data")
	issues := `[{"issueId":"v1","description":"first","category":"bug","severity":"P1","locations":[{"filePath":"a.go","startLine":2,"endLine":2}],"commentBodies":[]}]`
	writeSyntheticDataset(t, dataDir, "task-1", "org/repo", base, head, 2, issues)
	homeDir := filepath.Join(root, "home")
	crHome := filepath.Join(root, "cr")
	_, _ = os.MkdirAll(homeDir, 0o750), os.MkdirAll(crHome, 0o750)
	grader := filepath.Join(root, "grader.sh")
	writeExecutable(t, grader, `#!/bin/sh
printf '%s' '{"found":1,"issues":1,"found_p0":0,"found_p1":1,"found_p2":0,"issues_p0":0,"issues_p1":1,"issues_p2":0,"comments":1,"matched_comments":1}' > "$3/reward.json"
printf '%s' '{"unmatchedComments":[],"issueResults":[{"issueId":"v1","found":true,"confidence":0.55}]}' > "$3/grading.json"
`)
	orch := &spec26OrchStub{findings: []protocol.LeadNewFinding{{
		Lenses: []string{"correctness"}, Severity: protocol.SeverityBlocking, File: "a.go", StartLine: 2, EndLine: 2,
		Title: "first", Summary: "first Fix: guard", FailureScenario: "panic on input", Evidence: "a.go:2", VerificationLevel: protocol.VerificationLevelNone,
	}}}
	outDir := filepath.Join(root, "out")
	var stdout, stderr bytes.Buffer
	code := Execute(t.Context(), []string{
		"bench", "suite", "--data-dir", dataDir, "--preset", "all", "--hermetic=false", "--json", "--grader-cmd", grader, "--out", outDir,
	}, nil, &stdout, &stderr, Dependencies{
		WorkDir: root, HomeDir: homeDir, CRHome: crHome, Orchestrator: orch, NoTelemetry: true,
		GitRemoteURLTemplate: "file://" + root + "/{repo}",
	})
	if code != protocol.ExitApproved {
		t.Fatalf("external exit=%d stderr=%s stdout=%s", code, stderr.String(), stdout.String())
	}
	raw, err := os.ReadFile(filepath.Join(outDir, "prs", "task-1", "grading.json"))
	if err != nil {
		t.Fatalf("read grading.json: %v", err)
	}
	var grading map[string]json.RawMessage
	if err := json.Unmarshal(raw, &grading); err != nil {
		t.Fatalf("parse grading.json: %v", err)
	}
	if string(grading["pair_scores_source"]) != `"external_best_only"` {
		t.Fatalf("pair_scores_source=%s want external_best_only", grading["pair_scores_source"])
	}
	if strings.TrimSpace(string(grading["pair_scores"])) != "null" {
		t.Fatalf("external pair_scores=%s want null", grading["pair_scores"])
	}
	var matches []bench.IssueBestMatch
	if err := json.Unmarshal(grading["issue_best_matches"], &matches); err != nil {
		t.Fatalf("parse issue_best_matches: %v", err)
	}
	if len(matches) != 1 || !matches[0].Matched || matches[0].BestConfidence == nil || *matches[0].BestConfidence != 0.55 || matches[0].BestCommentIndex != nil {
		t.Fatalf("external issue_best_matches wrong: %+v", matches)
	}
}

func TestSpec26BenchSuiteSkippedBudgetWritesNoStageDiagnostics(t *testing.T) {
	root := t.TempDir()
	_, base, head := makeTaskRepo(t, root, "org/repo")
	dataDir := filepath.Join(root, "data")
	if err := os.MkdirAll(dataDir, 0o750); err != nil {
		t.Fatal(err)
	}
	issues := `[{"issueId":"v1","description":"first","category":"bug","severity":"P1","locations":[{"filePath":"a.go","startLine":2,"endLine":2}],"commentBodies":[]}]`
	var lines, gts strings.Builder
	for _, id := range []string{"t1", "t2"} {
		lines.WriteString(`{"task":"` + id + `","repo":"org/repo","pr":7,"url":"u","base_sha":"` + base + `","head_sha":"` + head + `","merge_base_sha":"` + base + `","title":"t","description":"d","changed_files":2,"snapshot":"pr-commits","bugs":[]}` + "\n")
		gts.WriteString(`{"task":"` + id + `","issues":` + issues + `}` + "\n")
	}
	if err := os.WriteFile(filepath.Join(dataDir, "validation-bench-v0.1.jsonl"), []byte(lines.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "ground-truth-v0.1.jsonl"), []byte(gts.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	homeDir := filepath.Join(root, "home")
	crHome := filepath.Join(root, "cr")
	_, _ = os.MkdirAll(homeDir, 0o750), os.MkdirAll(crHome, 0o750)
	grader := filepath.Join(root, "grader.sh")
	writeExecutable(t, grader, `#!/bin/sh
printf '%s' '{"found":0,"issues":1,"found_p0":0,"found_p1":0,"found_p2":0,"issues_p0":0,"issues_p1":1,"issues_p2":0,"comments":0,"matched_comments":0}' > "$3/reward.json"
printf '%s' '{"unmatchedComments":[],"issueResults":[{"issueId":"v1","found":false}]}' > "$3/grading.json"
`)
	diag := &protocol.StageDiagnostics{
		SchemaVersion: 1, Stage1Candidates: 1, Stage2ASurvivingCandidates: 1, Stage2AClusters: 1,
		Stage2BKeptClusters: 1, Stage2BKeptCandidates: 1, FinalKeptFindingsEmitted: 1, FinalFindings: 1,
	}
	orch := &spec26OrchStub{diag: diag, findings: []protocol.LeadNewFinding{{
		Lenses: []string{"correctness"}, Severity: protocol.SeverityBlocking, File: "a.go", StartLine: 2, EndLine: 2,
		Title: "first", Summary: "first Fix: guard", FailureScenario: "panic on input", Evidence: "a.go:2", VerificationLevel: protocol.VerificationLevelNone,
	}}, cost: 0.4}
	outDir := filepath.Join(root, "skip-out")
	var stdout, stderr bytes.Buffer
	code := Execute(t.Context(), []string{
		"bench", "suite", "--data-dir", dataDir, "--preset", "all", "--hermetic=false", "--json",
		"--concurrency", "1", "--max-cost-usd", "0.5", "--reserve-per-pr-usd", "0.3", "--grader-cmd", grader, "--out", outDir,
	}, nil, &stdout, &stderr, Dependencies{
		WorkDir: root, HomeDir: homeDir, CRHome: crHome, Orchestrator: orch, NoTelemetry: true,
		GitRemoteURLTemplate: "file://" + root + "/{repo}",
	})
	if code != protocol.ExitApproved {
		t.Fatalf("exit=%d stderr=%s stdout=%s", code, stderr.String(), stdout.String())
	}
	var report bench.SuiteReport
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("json: %v", err)
	}
	if report.SkippedBudgetPRs != 1 || report.CompletedPRs != 1 {
		t.Fatalf("expected one completed and one skipped PR: %+v", report)
	}
	if _, err := os.Stat(filepath.Join(outDir, "prs", "t1", "stage_diagnostics.json")); err != nil {
		t.Fatalf("completed PR missing stage_diagnostics.json: %v", err)
	}
	if _, err := os.Stat(filepath.Join(outDir, "prs", "t2")); !os.IsNotExist(err) {
		t.Fatalf("skipped_budget PR must not write prs/t2 artifacts, err=%v", err)
	}
}
