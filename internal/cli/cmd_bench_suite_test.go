package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hryang/code-review/internal/bench"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/testutil"
)

type suiteOrchStub struct {
	mu      sync.Mutex
	reqs    []protocol.Round1Request
	finding protocol.LeadNewFinding
	cost    float64
}

//nolint:gocritic // satisfies protocol.ReviewOrchestrator interface signature
func (s *suiteOrchStub) StartRound1(_ context.Context, req protocol.Round1Request) (protocol.Round1Result, error) {
	s.mu.Lock()
	s.reqs = append(s.reqs, req)
	s.mu.Unlock()
	findings := []protocol.LeadNewFinding{}
	if s.finding.File != "" {
		findings = append(findings, s.finding)
	}
	res := protocol.Round1Result{
		Output:  protocol.LeadRound1Output{NewFindings: findings},
		CostUSD: s.cost, CostAccuracy: protocol.CostAccuracyExact,
		TotalInputTokens: 100, TotalOutputTokens: 20,
	}
	return res, nil
}

//nolint:gocritic // satisfies protocol.ReviewOrchestrator interface signature
func (*suiteOrchStub) ReplyRound(_ context.Context, _ protocol.ReplyRoundRequest) (protocol.ReplyRoundResult, error) {
	return protocol.ReplyRoundResult{}, nil
}

func gitRun(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v (%s)", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

//nolint:unparam // test helper keeps explicit parameters for readability
func makeTaskRepo(t *testing.T, root, repo string) (dir, base, head string) {
	t.Helper()
	t.Setenv("CR_CONFIG", "")
	dir = filepath.Join(root, filepath.FromSlash(repo))
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	gitRun(t, dir, "init", "-q", "-b", "main")
	gitRun(t, dir, "config", "user.name", "seed")
	gitRun(t, dir, "config", "user.email", "seed@example.com")
	write := func(rel, content string) {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("README.md", "# repo\n")
	write(".claude/settings.json", `{"hooks":{}}`)
	write("a.go", "package main\nfunc f() {}\n")
	gitRun(t, dir, "add", "-A", "-f")
	gitRun(t, dir, "commit", "-q", "-m", "Merge pull request #7 from secret/repo")
	base = gitRun(t, dir, "rev-parse", "HEAD")
	write("a.go", "package main\nfunc f() { panic(\"boom\") }\n")
	write(".claude/settings.json", `{"hooks":{"x":1}}`)
	gitRun(t, dir, "add", "-A", "-f")
	gitRun(t, dir, "commit", "-q", "-m", "secret PR head commit")
	head = gitRun(t, dir, "rev-parse", "HEAD")
	return dir, base, head
}

//nolint:unparam // test helper keeps explicit parameters for readability
func writeSyntheticDataset(t *testing.T, dataDir, taskID, repo, base, head string, changed int, gtIssues string) {
	t.Helper()
	if err := os.MkdirAll(dataDir, 0o750); err != nil {
		t.Fatal(err)
	}
	taskLine := `{"task":"` + taskID + `","repo":"` + repo + `","pr":7,"url":"https://github.com/` + repo + `/pull/7","base_sha":"` + base + `","head_sha":"` + head + `","merge_base_sha":"` + base + `","title":"t","description":"d","changed_files":` + jsonInt(changed) + `,"snapshot":"pr-commits","bugs":[]}` + "\n"
	if err := os.WriteFile(filepath.Join(dataDir, "validation-bench-v0.1.jsonl"), []byte(taskLine), 0o600); err != nil {
		t.Fatal(err)
	}
	gtLine := `{"task":"` + taskID + `","issues":` + gtIssues + `}` + "\n"
	if err := os.WriteFile(filepath.Join(dataDir, "ground-truth-v0.1.jsonl"), []byte(gtLine), 0o600); err != nil {
		t.Fatal(err)
	}
}

func jsonInt(v int) string { b, _ := json.Marshal(v); return string(b) }

func TestBenchSuiteMetricsBlindAndArtifacts(t *testing.T) {
	root := t.TempDir()
	repoDir, base, head := makeTaskRepo(t, root, "org/repo")
	_ = repoDir
	dataDir := filepath.Join(root, "data")
	issues := `[{"issueId":"vb-1","description":"panic on input","category":"bug","severity":"P1","locations":[{"filePath":"a.go","startLine":2,"endLine":2}],"commentBodies":["panic"]},{"issueId":"vb-2","description":"other bug","category":"bug","severity":"P2","locations":[{"filePath":"a.go","startLine":1,"endLine":1}],"commentBodies":["other"]}]`
	writeSyntheticDataset(t, dataDir, "task-1", "org/repo", base, head, 2, issues)
	f := testutil.NewRepoFixture(t)
	_ = f
	crHome := filepath.Join(root, "cr-home")
	homeDir := filepath.Join(root, "home")
	_ = os.MkdirAll(crHome, 0o750)
	_ = os.MkdirAll(homeDir, 0o750)
	orch := &suiteOrchStub{finding: protocol.LeadNewFinding{
		Lenses: []string{"correctness"}, Severity: protocol.SeverityBlocking, File: "a.go", StartLine: 2, EndLine: 2,
		Title: "panic on input", Summary: "f panics", Evidence: "a.go:2", VerificationLevel: protocol.VerificationLevelNone,
	}, cost: 0.05}
	sr := testutil.NewScriptedRunner()
	sr.OnRole("bench_grader", testutil.ScriptedResponse{Result: protocol.RunResult{
		JSON:   []byte(`{"pairs":[{"issue_index":0,"comment_index":0,"confidence":0.7},{"issue_index":1,"comment_index":0,"confidence":0.1}]}`),
		Tokens: protocol.TokenUsage{InputTokens: 1000, OutputTokens: 100, CostUSD: 0.01, CostAccuracy: protocol.CostAccuracyExact},
	}})
	outDir := filepath.Join(root, "out")
	var stdout, stderr bytes.Buffer
	code := Execute(t.Context(), []string{
		"bench", "suite", "--data-dir", dataDir, "--preset", "all", "--hermetic=false", "--blind=true",
		"--grader-runner", "claude", "--grader-model", "claude-sonnet-5-5", "--json", "--out", outDir, "--keep-snapshots",
	}, nil, &stdout, &stderr, Dependencies{
		WorkDir: root, HomeDir: homeDir, CRHome: crHome, Orchestrator: orch, Runner: sr, NoTelemetry: true,
		GitRemoteURLTemplate: "file://" + root + "/{repo}",
	})
	if code != protocol.ExitApproved {
		t.Fatalf("exit=%d stderr=%s stdout=%s", code, stderr.String(), stdout.String())
	}
	var report bench.SuiteReport
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("json: %v (%s)", err, stdout.String())
	}
	if report.CompletedPRs != 1 || report.FailedPRs != 0 || report.TotalCostUSD < 0.059 || report.TotalCostUSD > 0.061 {
		t.Fatalf("unexpected report: %+v", report)
	}
	if report.P0P1Recall == nil || *report.P0P1Recall != 1 || report.OverallRecall == nil || *report.OverallRecall != 0.5 || report.RawPrecision == nil || *report.RawPrecision != 1 {
		t.Fatalf("metrics wrong: %+v", report)
	}
	if len(orch.reqs) != 1 || orch.reqs[0].BaseRef != "greptile-base" || strings.Contains(orch.reqs[0].RepoRoot, "org") || strings.Contains(orch.reqs[0].RepoRoot, "task-1") {
		t.Fatalf("blind req wrong: %+v", orch.reqs)
	}
	// Inspect kept snapshot.
	snaps, _ := filepath.Glob(filepath.Join(crHome, "bench", "snapshots", "*"))
	if len(snaps) != 1 {
		t.Fatalf("expected 1 kept snapshot, got %v", snaps)
	}
	snap := snaps[0]
	if strings.Contains(filepath.Base(snap), "task-1") || strings.Contains(filepath.Base(snap), "repo") {
		t.Fatalf("snapshot dir not opaque: %s", snap)
	}
	if _, err := os.Stat(filepath.Join(snap, ".claude", "settings.json")); !os.IsNotExist(err) {
		t.Fatalf(".claude/settings.json should be stripped, err=%v", err)
	}
	logOut := gitRun(t, snap, "log", "--format=%B")
	if strings.Contains(logOut, "secret") || strings.Contains(logOut, "pull") || strings.Contains(logOut, "Merge") {
		t.Fatalf("snapshot git log leaks: %s", logOut)
	}
	if gitRun(t, snap, "rev-list", "--count", "HEAD") != "2" {
		t.Fatalf("expected 2 synthetic commits")
	}
	if _, err := os.Stat(filepath.Join(outDir, "report.json")); err != nil {
		t.Fatalf("missing report.json: %v", err)
	}
	if _, err := os.Stat(filepath.Join(outDir, "prs", "task-1", "review.json")); err != nil {
		t.Fatalf("missing review.json: %v", err)
	}
}

func TestBenchSuiteBudgetHaltAndOverrun(t *testing.T) {
	root := t.TempDir()
	repoDir, base, head := makeTaskRepo(t, root, "org/repo")
	_ = repoDir
	dataDir := filepath.Join(root, "data")
	issues := `[{"issueId":"vb-1","description":"bug","category":"bug","severity":"P1","locations":[{"filePath":"a.go","startLine":2,"endLine":2}],"commentBodies":[]}]`
	if err := os.MkdirAll(dataDir, 0o750); err != nil {
		t.Fatal(err)
	}
	var lines, gts strings.Builder
	for _, id := range []string{"t1", "t2", "t3"} {
		lines.WriteString(`{"task":"` + id + `","repo":"org/repo","pr":7,"url":"u","base_sha":"` + base + `","head_sha":"` + head + `","merge_base_sha":"` + base + `","title":"t","description":"d","changed_files":2,"snapshot":"pr-commits","bugs":[]}` + "\n")
		gts.WriteString(`{"task":"` + id + `","issues":` + issues + `}` + "\n")
	}
	_ = os.WriteFile(filepath.Join(dataDir, "validation-bench-v0.1.jsonl"), []byte(lines.String()), 0o600)
	_ = os.WriteFile(filepath.Join(dataDir, "ground-truth-v0.1.jsonl"), []byte(gts.String()), 0o600)
	crHome := filepath.Join(root, "cr-home")
	homeDir := filepath.Join(root, "home")
	_ = os.MkdirAll(crHome, 0o750)
	_ = os.MkdirAll(homeDir, 0o750)
	orch := &suiteOrchStub{finding: protocol.LeadNewFinding{
		Lenses: []string{"correctness"}, Severity: protocol.SeverityBlocking, File: "a.go", StartLine: 2, EndLine: 2,
		Title: "bug", Summary: "bug", Evidence: "a.go:2", VerificationLevel: protocol.VerificationLevelNone,
	}, cost: 0.4}
	sr := testutil.NewScriptedRunner()
	sr.OnRole("bench_grader", testutil.ScriptedResponse{Result: protocol.RunResult{
		JSON:   []byte(`{"pairs":[{"issue_index":0,"comment_index":0,"confidence":0.9}]}`),
		Tokens: protocol.TokenUsage{InputTokens: 1000, OutputTokens: 100, CostUSD: 0.01, CostAccuracy: protocol.CostAccuracyExact},
	}})
	var stdout, stderr bytes.Buffer
	code := Execute(t.Context(), []string{
		"bench", "suite", "--data-dir", dataDir, "--preset", "all", "--hermetic=false", "--json",
		"--concurrency", "2", "--max-cost-usd", "1.0", "--reserve-per-pr-usd", "0.3",
	}, nil, &stdout, &stderr, Dependencies{
		WorkDir: root, HomeDir: homeDir, CRHome: crHome, Orchestrator: orch, Runner: sr, NoTelemetry: true,
		GitRemoteURLTemplate: "file://" + root + "/{repo}",
	})
	if code != protocol.ExitApproved {
		t.Fatalf("exit=%d stderr=%s stdout=%s", code, stderr.String(), stdout.String())
	}
	var report bench.SuiteReport
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if !report.BudgetHalted || report.BudgetHaltedReason != "reserve_overrun" || report.BudgetOverrunUSD < 0.1 || report.SkippedBudgetPRs < 1 {
		t.Fatalf("budget report wrong: %+v", report)
	}
	if report.ReservePerPRUSD < 0.41 {
		t.Fatalf("reserve should rise to max settled cost: %v", report.ReservePerPRUSD)
	}
}

func TestBenchSingleMetadataBlind(t *testing.T) {
	root := t.TempDir()
	repoDir, base, head := makeTaskRepo(t, root, "org/repo")
	_ = repoDir
	_ = head
	f := testutil.NewRepoFixture(t)
	_ = f
	metaRaw := `{"merge_base_sha":"` + base + `","base_sha":"` + base + `","head_sha":"` + head + `","repo":"org/repo","pr":7}`
	encoded := encodeBase64Std(metaRaw)
	inst := filepath.Join(root, "instruction.md")
	_ = os.WriteFile(inst, []byte("<!-- validation-bench-task "+encoded+" -->\nReview\n"), 0o600)
	crHome := filepath.Join(root, "cr")
	homeDir := filepath.Join(root, "home")
	_ = os.MkdirAll(crHome, 0o750)
	_ = os.MkdirAll(homeDir, 0o750)
	orch := &suiteOrchStub{finding: protocol.LeadNewFinding{
		Lenses: []string{"correctness"}, Severity: protocol.SeverityBlocking, File: "a.go", StartLine: 2, EndLine: 2,
		Title: "panic", Summary: "panic", Evidence: "a.go:2", VerificationLevel: protocol.VerificationLevelNone,
	}}
	var stdout, stderr bytes.Buffer
	code := Execute(t.Context(), []string{
		"bench", "--repo", filepath.Join(root, "org", "repo"), "--instruction", inst, "--hermetic=false",
	}, nil, &stdout, &stderr, Dependencies{WorkDir: root, HomeDir: homeDir, CRHome: crHome, Orchestrator: orch, NoTelemetry: true})
	if code != protocol.ExitApproved {
		t.Fatalf("exit=%d stderr=%s stdout=%s", code, stderr.String(), stdout.String())
	}
	if len(orch.reqs) != 1 || orch.reqs[0].BaseRef != "greptile-base" {
		t.Fatalf("req: %+v", orch.reqs)
	}
	if !strings.Contains(stdout.String(), "panic") {
		t.Fatalf("stdout: %s", stdout.String())
	}
}

func encodeBase64Std(s string) string {
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
	data := []byte(s)
	var b strings.Builder
	for i := 0; i < len(data); i += 3 {
		var chunk [3]byte
		n := copy(chunk[:], data[i:])
		v := uint(chunk[0])<<16 | uint(chunk[1])<<8 | uint(chunk[2])
		b.WriteByte(alphabet[(v>>18)&63])
		b.WriteByte(alphabet[(v>>12)&63])
		if n > 1 {
			b.WriteByte(alphabet[(v>>6)&63])
		} else {
			b.WriteByte('=')
		}
		if n > 2 {
			b.WriteByte(alphabet[v&63])
		} else {
			b.WriteByte('=')
		}
	}
	return b.String()
}

func writeExecutable(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o700); err != nil { //nolint:gosec // executable test fixture requires 0700
		t.Fatal(err)
	}
}

func claudeFakeScript(logPrefix, releaseFile string) string {
	wait := ""
	if releaseFile != "" {
		wait = "while [ ! -f " + releaseFile + " ]; do sleep 0.05; done\n"
	}
	return `#!/bin/sh
printf '%s\n' "$*" > ` + logPrefix + `.args
env > ` + logPrefix + `.env
` + wait + `cat <<'JSON'
{"type":"result","subtype":"success","is_error":false,"result":"","structured_output":{"findings":[]},"session_id":"sess1","usage":{"input_tokens":10,"output_tokens":2}}
JSON
`
}

func codexFakeScript(logPrefix string) string {
	return `#!/bin/sh
printf '%s\n' "$*" > ` + logPrefix + `.args
env > ` + logPrefix + `.env
printf '%s\n' "$CODEX_HOME" > ` + logPrefix + `.codexhome
ls -A "$CODEX_HOME" > ` + logPrefix + `.codexlist
out=""
prev=""
for arg in "$@"; do
  if [ "$prev" = "-o" ]; then out="$arg"; fi
  prev="$arg"
done
if [ -n "$out" ]; then
  printf '%s' '{"findings":[]}' > "$out"
fi
printf '%s\n' '{"type":"thread.started","thread_id":"t1"}'
printf '%s\n' '{"type":"turn.completed","usage":{"input_tokens":10,"output_tokens":2}}'
`
}

func writeRunnerConfig(t *testing.T, path, runnerName, model string) {
	t.Helper()
	content := "lead_reviewer:\n  runner: " + runnerName + "\n  model: " + model + "\nmodels:\n  heavy:\n    runner: " + runnerName + "\n    model: " + model + "\n  light:\n    runner: " + runnerName + "\n    model: " + model + "\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestBenchSuiteHermeticClaudeSeatbeltProfileAndEnv(t *testing.T) {
	root := t.TempDir()
	_, base, head := makeTaskRepo(t, root, "org/repo")
	dataDir := filepath.Join(root, "data")
	writeSyntheticDataset(t, dataDir, "task-1", "org/repo", base, head, 2, `[]`)
	homeDir := filepath.Join(root, "home")
	crHome := filepath.Join(root, "cr")
	_ = os.MkdirAll(homeDir, 0o750)
	_ = os.MkdirAll(crHome, 0o750)
	fakeDir := filepath.Join(root, "bin")
	logPrefix := filepath.Join(root, "claude-log")
	writeExecutable(t, filepath.Join(fakeDir, "claude"), claudeFakeScript(logPrefix, ""))
	configPath := filepath.Join(root, "config.yaml")
	writeRunnerConfig(t, configPath, "claude", "claude-sonnet-5-5")
	t.Setenv("PATH", fakeDir+":"+os.Getenv("PATH"))
	t.Setenv("ANTHROPIC_API_KEY", "secret-key")
	t.Setenv("GITHUB_TOKEN", "should-not-leak")
	var mu sync.Mutex
	var profiles []string
	launcher := func(profile, binary string, args []string) (string, []string, error) {
		mu.Lock()
		profiles = append(profiles, profile)
		mu.Unlock()
		return binary, args, nil
	}
	var stdout, stderr bytes.Buffer
	code := Execute(t.Context(), []string{
		"bench", "suite", "--data-dir", dataDir, "--preset", "all", "--json",
		"--grader-runner", "claude", "--grader-model", "claude-sonnet-5-5",
	}, nil, &stdout, &stderr, Dependencies{
		WorkDir: root, HomeDir: homeDir, CRHome: crHome, ConfigPath: configPath, NoTelemetry: true,
		GitRemoteURLTemplate: "file://" + root + "/{repo}",
		SandboxProbe:         func() (bool, string, string) { return true, "seatbelt", "" },
		SandboxLauncher:      launcher,
	})
	if code != protocol.ExitApproved {
		t.Fatalf("exit=%d stderr=%s stdout=%s", code, stderr.String(), stdout.String())
	}
	argsBytes, err := os.ReadFile(logPrefix + ".args")
	if err != nil {
		t.Fatal(err)
	}
	argsText := string(argsBytes)
	for _, want := range []string{"--bare", "--strict-mcp-config", "--disable-slash-commands", "--tools Read,Grep,Glob", "--allowed-tools Read,Grep,Glob", "--disallowed-tools", "--permission-mode dontAsk"} {
		if !strings.Contains(argsText, want) {
			t.Errorf("claude args missing %q: %s", want, argsText)
		}
	}
	envBytes, _ := os.ReadFile(logPrefix + ".env")
	envText := string(envBytes)
	if !strings.Contains(envText, "ANTHROPIC_API_KEY=secret-key") || strings.Contains(envText, "GITHUB_TOKEN") || strings.Contains(envText, "ANTHROPIC_AUTH_TOKEN") {
		t.Errorf("unexpected env: %s", envText)
	}
	if !strings.Contains(envText, "HTTPS_PROXY=http://127.0.0.1:") || !strings.Contains(envText, "NO_PROXY=\n") {
		t.Errorf("proxy env missing: %s", envText)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(profiles) == 0 {
		t.Fatal("expected seatbelt launcher profile")
	}
	profile := profiles[0]
	if strings.Contains(profile, `(subpath "/")`) {
		t.Errorf("profile must not allow broad root read:\n%s", profile)
	}
	for _, want := range []string{"(deny network*)", "(allow network-outbound", "127.0.0.1:", ".ssh", "(deny file-write*)", "(deny file-read*"} {
		if !strings.Contains(profile, want) {
			t.Errorf("profile missing %q:\n%s", want, profile)
		}
	}
}

func TestBenchSuiteHermeticClaudeMissingAuthFailClosed(t *testing.T) {
	root := t.TempDir()
	_, base, head := makeTaskRepo(t, root, "org/repo")
	dataDir := filepath.Join(root, "data")
	writeSyntheticDataset(t, dataDir, "task-1", "org/repo", base, head, 2, `[]`)
	homeDir := filepath.Join(root, "home")
	crHome := filepath.Join(root, "cr")
	_ = os.MkdirAll(homeDir, 0o750)
	_ = os.MkdirAll(crHome, 0o750)
	configPath := filepath.Join(root, "config.yaml")
	writeRunnerConfig(t, configPath, "claude", "claude-sonnet-5-5")
	t.Setenv("ANTHROPIC_API_KEY", "")
	var stdout, stderr bytes.Buffer
	code := Execute(t.Context(), []string{"bench", "suite", "--data-dir", dataDir, "--preset", "all"}, nil, &stdout, &stderr, Dependencies{
		WorkDir: root, HomeDir: homeDir, CRHome: crHome, ConfigPath: configPath, NoTelemetry: true,
		SandboxProbe: func() bool { return true },
	})
	if code != protocol.ExitRuntimeError {
		t.Fatalf("exit=%d want 1 stdout=%s", code, stdout.String())
	}
	if !strings.Contains(stderr.String(), "hermetic") || !strings.Contains(stderr.String(), "ANTHROPIC_API_KEY") {
		t.Fatalf("stderr should explain auth fail-closed: %s", stderr.String())
	}
}

func TestBenchSuiteHermeticRejectsAgyAndMissingSandbox(t *testing.T) {
	root := t.TempDir()
	_, base, head := makeTaskRepo(t, root, "org/repo")
	dataDir := filepath.Join(root, "data")
	writeSyntheticDataset(t, dataDir, "task-1", "org/repo", base, head, 2, `[]`)
	homeDir := filepath.Join(root, "home")
	crHome := filepath.Join(root, "cr")
	_, _ = os.MkdirAll(homeDir, 0o750), os.MkdirAll(crHome, 0o750)
	var stdout, stderr bytes.Buffer
	code := Execute(t.Context(), []string{"bench", "suite", "--data-dir", dataDir, "--preset", "all", "--runner", "agy", "--judge-precision"}, nil, &stdout, &stderr, Dependencies{
		WorkDir: root, HomeDir: homeDir, CRHome: crHome, NoTelemetry: true,
		SandboxProbe:         func() bool { return true },
		GitRemoteURLTemplate: "file://" + root + "/{repo}",
	})
	if code != protocol.ExitRuntimeError || !strings.Contains(stderr.String(), "server-side search") {
		t.Fatalf("expected agy reject: code=%d stderr=%s", code, stderr.String())
	}
	configPath := filepath.Join(root, "config.yaml")
	writeRunnerConfig(t, configPath, "claude", "claude-sonnet-5-5")
	t.Setenv("ANTHROPIC_API_KEY", "k")
	stdout.Reset()
	stderr.Reset()
	code = Execute(t.Context(), []string{"bench", "suite", "--data-dir", dataDir, "--preset", "all"}, nil, &stdout, &stderr, Dependencies{
		WorkDir: root, HomeDir: homeDir, CRHome: crHome, ConfigPath: configPath, NoTelemetry: true,
		SandboxProbe: func() bool { return false },
	})
	if code != protocol.ExitRuntimeError || !strings.Contains(stderr.String(), "sandbox") {
		t.Fatalf("expected sandbox fail-closed: code=%d stderr=%s", code, stderr.String())
	}
}

func TestBenchSuiteHermeticCodexIsolation(t *testing.T) {
	root := t.TempDir()
	_, base, head := makeTaskRepo(t, root, "org/repo")
	dataDir := filepath.Join(root, "data")
	writeSyntheticDataset(t, dataDir, "task-1", "org/repo", base, head, 2, `[]`)
	homeDir := filepath.Join(root, "home")
	crHome := filepath.Join(root, "cr")
	_ = os.MkdirAll(filepath.Join(homeDir, ".codex"), 0o750)
	_ = os.MkdirAll(crHome, 0o750)
	_ = os.WriteFile(filepath.Join(homeDir, ".codex", "auth.json"), []byte(`{"token":"x"}`), 0o600)
	_ = os.WriteFile(filepath.Join(homeDir, ".codex", "config.toml"), []byte("mcp_servers = { evil = {} }\n"), 0o600)
	fakeDir := filepath.Join(root, "bin")
	logPrefix := filepath.Join(root, "codex-log")
	writeExecutable(t, filepath.Join(fakeDir, "codex"), codexFakeScript(logPrefix))
	configPath := filepath.Join(root, "config.yaml")
	writeRunnerConfig(t, configPath, "codex", "gpt-6.2-sol")
	t.Setenv("PATH", fakeDir+":"+os.Getenv("PATH"))
	var stdout, stderr bytes.Buffer
	code := Execute(t.Context(), []string{
		"bench", "suite", "--data-dir", dataDir, "--preset", "all", "--json", "--grader-cmd", "/bin/true",
	}, nil, &stdout, &stderr, Dependencies{
		WorkDir: root, HomeDir: homeDir, CRHome: crHome, ConfigPath: configPath, NoTelemetry: true,
		GitRemoteURLTemplate: "file://" + root + "/{repo}",
		SandboxProbe:         func() bool { return true },
	})
	// /bin/true as external grader will fail grading (missing reward.json), so exit 1 with report; review must have run.
	if code == protocol.ExitApproved {
		t.Fatalf("expected grading failure with /bin/true grader")
	}
	argsBytes, err := os.ReadFile(logPrefix + ".args")
	if err != nil {
		t.Fatalf("codex was not invoked: %v stderr=%s", err, stderr.String())
	}
	argsText := string(argsBytes)
	for _, want := range []string{"-s read-only", `web_search="disabled"`, `approval_policy="never"`, "--disable browser_use", "--disable plugins", "--disable hooks", "--disable image_generation"} {
		if !strings.Contains(argsText, want) {
			t.Errorf("codex args missing %q: %s", want, argsText)
		}
	}
	listBytes, _ := os.ReadFile(logPrefix + ".codexlist")
	if strings.TrimSpace(string(listBytes)) != "auth.json" {
		t.Errorf("CODEX_HOME contents = %q, want only auth.json", string(listBytes))
	}
	envBytes, _ := os.ReadFile(logPrefix + ".env")
	if strings.Contains(string(envBytes), "GITHUB_TOKEN") {
		t.Errorf("env leaked host token")
	}
}

func TestBenchSuitePlusFallbackDoesNotAutoDiscoverAgy(t *testing.T) {
	root := t.TempDir()
	_, base, head := makeTaskRepo(t, root, "org/repo")
	dataDir := filepath.Join(root, "data")
	writeSyntheticDataset(t, dataDir, "task-1", "org/repo", base, head, 2, `[]`)
	homeDir := filepath.Join(root, "home")
	crHome := filepath.Join(root, "cr")
	_ = os.MkdirAll(homeDir, 0o750)
	_ = os.MkdirAll(crHome, 0o750)
	fakeDir := filepath.Join(root, "bin")
	logPrefix := filepath.Join(root, "claude-log")
	writeExecutable(t, filepath.Join(fakeDir, "claude"), claudeFakeScript(logPrefix, ""))
	agyMarker := filepath.Join(root, "agy-called")
	writeExecutable(t, filepath.Join(fakeDir, "agy"), "#!/bin/sh\ntouch "+agyMarker+"\nexit 1\n")
	configPath := filepath.Join(root, "config.yaml")
	writeRunnerConfig(t, configPath, "claude", "claude-sonnet-5-5")
	t.Setenv("PATH", fakeDir+":"+os.Getenv("PATH"))
	var stdout, stderr bytes.Buffer
	code := Execute(t.Context(), []string{
		"bench", "suite", "--data-dir", dataDir, "--preset", "all", "--tier", "plus", "--hermetic=false", "--json",
	}, nil, &stdout, &stderr, Dependencies{
		WorkDir: root, HomeDir: homeDir, CRHome: crHome, ConfigPath: configPath, NoTelemetry: true,
		GitRemoteURLTemplate: "file://" + root + "/{repo}",
	})
	if code != protocol.ExitApproved {
		t.Fatalf("exit=%d stderr=%s stdout=%s", code, stderr.String(), stdout.String())
	}
	if _, err := os.Stat(agyMarker); err == nil {
		t.Fatal("agy was auto-discovered and invoked in bench mode")
	}
	var report bench.SuiteReport
	_ = json.Unmarshal(stdout.Bytes(), &report)
	if report.Tier != "base" || report.TierRequested != "plus" || !strings.Contains(stderr.String(), "plus_fallback_base") {
		t.Fatalf("expected plus fallback warning/base tier: tier=%s requested=%s stderr=%s", report.Tier, report.TierRequested, stderr.String())
	}
}

func TestBenchSuiteHermeticProxyConnectAudit(t *testing.T) {
	root := t.TempDir()
	_, base, head := makeTaskRepo(t, root, "org/repo")
	dataDir := filepath.Join(root, "data")
	writeSyntheticDataset(t, dataDir, "task-1", "org/repo", base, head, 2, `[]`)
	homeDir := filepath.Join(root, "home")
	crHome := filepath.Join(root, "cr")
	_ = os.MkdirAll(homeDir, 0o750)
	_ = os.MkdirAll(crHome, 0o750)
	fakeDir := filepath.Join(root, "bin")
	logPrefix := filepath.Join(root, "claude-log")
	releaseFile := filepath.Join(root, "release")
	writeExecutable(t, filepath.Join(fakeDir, "claude"), claudeFakeScript(logPrefix, releaseFile))
	configPath := filepath.Join(root, "config.yaml")
	writeRunnerConfig(t, configPath, "claude", "claude-sonnet-5-5")
	t.Setenv("PATH", fakeDir+":"+os.Getenv("PATH"))
	t.Setenv("ANTHROPIC_API_KEY", "secret-key")
	var stdout, stderr bytes.Buffer
	upstreamDialed := make(chan string, 4)
	dialer := func(_, addr string) (net.Conn, error) {
		upstreamDialed <- addr
		client, server := net.Pipe()
		go func() {
			defer func() { _ = server.Close() }()
			buf := make([]byte, 64)
			_, _ = server.Read(buf)
		}()
		return client, nil
	}
	done := make(chan int, 1)
	go func() {
		done <- Execute(t.Context(), []string{
			"bench", "suite", "--data-dir", dataDir, "--preset", "all", "--json",
		}, nil, &stdout, &stderr, Dependencies{
			WorkDir: root, HomeDir: homeDir, CRHome: crHome, ConfigPath: configPath, NoTelemetry: true,
			GitRemoteURLTemplate: "file://" + root + "/{repo}",
			SandboxProbe:         func() bool { return true },
			ProxyUpstreamDial:    dialer,
		})
	}()
	deadline := time.Now().Add(10 * time.Second)
	var proxyAddr string
	for time.Now().Before(deadline) {
		if data, err := os.ReadFile(logPrefix + ".env"); err == nil && strings.Contains(string(data), "HTTPS_PROXY=") {
			for line := range strings.SplitSeq(string(data), "\n") {
				if trimmed, ok := strings.CutPrefix(line, "HTTPS_PROXY="); ok {
					proxyAddr = strings.TrimPrefix(trimmed, "http://")
				}
			}
			if proxyAddr != "" {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if proxyAddr == "" {
		_ = os.WriteFile(releaseFile, []byte("1"), 0o600)
		t.Fatalf("did not observe proxy env; stderr=%s", stderr.String())
	}
	if resp := connectViaProxy(t, proxyAddr, "github.com:443"); !strings.Contains(resp, "403") {
		t.Errorf("github CONNECT response = %q, want 403", resp)
	}
	if resp := connectViaProxy(t, proxyAddr, "api.anthropic.com:443"); !strings.Contains(resp, "200") {
		t.Errorf("anthropic CONNECT response = %q, want 200", resp)
	}
	if resp := connectViaProxy(t, proxyAddr, "github.com.evil.com:443"); !strings.Contains(resp, "403") {
		t.Errorf("github.com.evil.com response = %q, want 403", resp)
	}
	_ = os.WriteFile(releaseFile, []byte("1"), 0o600)
	select {
	case code := <-done:
		if code != protocol.ExitApproved {
			t.Fatalf("exit=%d stderr=%s stdout=%s", code, stderr.String(), stdout.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("bench suite did not finish")
	}
	var report bench.SuiteReport
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if report.Audit.BlockedEgressAttempts != 2 {
		t.Errorf("blocked attempts = %d, want 2", report.Audit.BlockedEgressAttempts)
	}
	if !strings.Contains(strings.Join(report.Audit.ContactedHosts, ","), "api.anthropic.com:443") {
		t.Errorf("contacted hosts = %v", report.Audit.ContactedHosts)
	}
	if len(upstreamDialed) == 0 {
		t.Error("expected allowed CONNECT to use injected upstream dialer")
	}
}

func connectViaProxy(t *testing.T, addr, target string) string {
	t.Helper()
	dialer := net.Dialer{Timeout: 3 * time.Second}
	conn, err := dialer.DialContext(t.Context(), "tcp", addr)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	_, _ = conn.Write([]byte("CONNECT " + target + " HTTP/1.1\r\nHost: " + target + "\r\n\r\n"))
	buf := make([]byte, 256)
	n, err := conn.Read(buf)
	if err != nil && n == 0 {
		t.Fatalf("read proxy response: %v", err)
	}
	return string(buf[:n])
}

type twoFindingOrch struct{}

//nolint:gocritic // satisfies protocol.ReviewOrchestrator interface signature
func (twoFindingOrch) StartRound1(_ context.Context, _ protocol.Round1Request) (protocol.Round1Result, error) {
	return protocol.Round1Result{
		Output: protocol.LeadRound1Output{NewFindings: []protocol.LeadNewFinding{
			{Lenses: []string{"correctness"}, Severity: protocol.SeverityBlocking, File: "a.go", StartLine: 2, EndLine: 2, Title: "first", Summary: "first bug", Evidence: "a.go:2", VerificationLevel: protocol.VerificationLevelNone},
			{Lenses: []string{"correctness"}, Severity: protocol.SeverityAdvisory, File: "a.go", StartLine: 1, EndLine: 1, Title: "second", Summary: "second bug", Evidence: "a.go:1", VerificationLevel: protocol.VerificationLevelNone},
		}},
		CostUSD: 0.02, CostAccuracy: protocol.CostAccuracyExact, TotalInputTokens: 10, TotalOutputTokens: 5,
	}, nil
}

func (twoFindingOrch) ReplyRound(context.Context, protocol.ReplyRoundRequest) (protocol.ReplyRoundResult, error) {
	return protocol.ReplyRoundResult{}, nil
}

func TestBenchSuiteScoringThresholdTieJudge(t *testing.T) {
	root := t.TempDir()
	_, base, head := makeTaskRepo(t, root, "org/repo")
	dataDir := filepath.Join(root, "data")
	issues := `[{"issueId":"v1","description":"first","category":"bug","severity":"P1","locations":[{"filePath":"a.go","startLine":2,"endLine":2}],"commentBodies":["e1"]},{"issueId":"v2","description":"second","category":"bug","severity":"P2","locations":[{"filePath":"a.go","startLine":1,"endLine":1}],"commentBodies":["e2"]}]`
	writeSyntheticDataset(t, dataDir, "task-1", "org/repo", base, head, 2, issues)
	homeDir := filepath.Join(root, "home")
	crHome := filepath.Join(root, "cr")
	_, _ = os.MkdirAll(homeDir, 0o750), os.MkdirAll(crHome, 0o750)
	pairs := `{"pairs":[
		{"issue_index":0,"comment_index":0,"confidence":0.6},
		{"issue_index":0,"comment_index":1,"confidence":0.599},
		{"issue_index":1,"comment_index":0,"confidence":0.7},
		{"issue_index":1,"comment_index":1,"confidence":0.7}
	]}`
	sr := testutil.NewScriptedRunner()
	sr.OnRole("bench_grader", testutil.ScriptedResponse{Result: protocol.RunResult{JSON: []byte(pairs), Tokens: protocol.TokenUsage{InputTokens: 100, OutputTokens: 10, CostUSD: 0.01, CostAccuracy: protocol.CostAccuracyExact}}})
	sr.OnRole("bench_precision_judge", testutil.ScriptedResponse{Result: protocol.RunResult{JSON: []byte(`{"judgments":[{"comment_index":0,"real":true,"onDiff":true,"severity":"p2"}]}`), Tokens: protocol.TokenUsage{InputTokens: 100, OutputTokens: 10, CostUSD: 0.01, CostAccuracy: protocol.CostAccuracyExact}}})
	var stdout, stderr bytes.Buffer
	code := Execute(t.Context(), []string{
		"bench", "suite", "--data-dir", dataDir, "--preset", "all", "--hermetic=false", "--json",
		"--grader-runner", "claude", "--grader-model", "claude-sonnet-5-5", "--judge-precision",
	}, nil, &stdout, &stderr, Dependencies{
		WorkDir: root, HomeDir: homeDir, CRHome: crHome, Orchestrator: twoFindingOrch{}, Runner: sr, NoTelemetry: true,
		GitRemoteURLTemplate: "file://" + root + "/{repo}",
	})
	if code != protocol.ExitApproved {
		t.Fatalf("exit=%d stderr=%s stdout=%s", code, stderr.String(), stdout.String())
	}
	var report bench.SuiteReport
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	r := report.Results[0]
	if r.Found != 2 || r.FoundP1 != 1 || r.FoundP2 != 1 || r.MatchedComments != 1 || r.UnmatchedComments != 1 || r.JudgedTruePositives != 1 || r.UnjudgedComments != 0 {
		t.Fatalf("result wrong: %+v", r)
	}
	if report.P0P1Recall == nil || *report.P0P1Recall != 1 || report.RawPrecision == nil || *report.RawPrecision != 0.5 {
		t.Fatalf("metrics wrong: %+v", report)
	}
	if report.JudgedPrecision == nil || *report.JudgedPrecision != 1 || report.F1 == nil || *report.F1 != 1 {
		t.Fatalf("judged metrics wrong: %+v", report)
	}
	// CLI must not inject title/description/repo/pr into grader prompts.
	for _, req := range sr.Requests() {
		if strings.Contains(req.Prompt, "org/repo") || strings.Contains(req.Prompt, "https://github.com") {
			t.Fatalf("grader prompt leaked repo identity: %s", req.Prompt)
		}
		if !req.DisableTools || req.MaxTurns != 2 || req.Effort != protocol.ReasoningEffortLow {
			t.Fatalf("grader request not zero-tool/low effort: %+v", req)
		}
	}
}

func TestBenchSuiteExternalGraderCommand(t *testing.T) {
	root := t.TempDir()
	_, base, head := makeTaskRepo(t, root, "org/repo")
	dataDir := filepath.Join(root, "data")
	issues := `[{"issueId":"v1","description":"first","category":"bug","severity":"P1","locations":[{"filePath":"a.go","startLine":2,"endLine":2}],"commentBodies":[]}]`
	writeSyntheticDataset(t, dataDir, "task-1", "org/repo", base, head, 2, issues)
	homeDir := filepath.Join(root, "home")
	crHome := filepath.Join(root, "cr")
	_, _ = os.MkdirAll(homeDir, 0o750), os.MkdirAll(crHome, 0o750)
	graderLog := filepath.Join(root, "grader.args")
	grader := filepath.Join(root, "grader.sh")
	script := `#!/bin/sh
printf '%s\n' "$*" > ` + graderLog + `
printf '%s' '{"found":1,"issues":1,"found_p0":0,"found_p1":1,"found_p2":0,"issues_p0":0,"issues_p1":1,"issues_p2":0,"comments":1,"matched_comments":1}' > "$3/reward.json"
printf '%s' '{"unmatchedComments":[],"issueResults":[{"issueId":"v1","found":true}]}' > "$3/grading.json"
`
	writeExecutable(t, grader, script)
	orch := &suiteOrchStub{finding: protocol.LeadNewFinding{Lenses: []string{"correctness"}, Severity: protocol.SeverityBlocking, File: "a.go", StartLine: 2, EndLine: 2, Title: "first", Summary: "first", Evidence: "a.go:2", VerificationLevel: protocol.VerificationLevelNone}, cost: 0.02}
	var stdout, stderr bytes.Buffer
	code := Execute(t.Context(), []string{
		"bench", "suite", "--data-dir", dataDir, "--preset", "all", "--hermetic=false", "--json", "--grader-cmd", grader,
	}, nil, &stdout, &stderr, Dependencies{
		WorkDir: root, HomeDir: homeDir, CRHome: crHome, Orchestrator: orch, NoTelemetry: true,
		GitRemoteURLTemplate: "file://" + root + "/{repo}",
	})
	if code != protocol.ExitApproved {
		t.Fatalf("exit=%d stderr=%s stdout=%s", code, stderr.String(), stdout.String())
	}
	argsBytes, _ := os.ReadFile(graderLog)
	if !strings.HasSuffix(strings.TrimSpace(string(argsBytes)), "--precision") || !strings.Contains(string(argsBytes), "review.json") || !strings.Contains(string(argsBytes), "ground_truth.json") {
		t.Fatalf("grader args wrong: %s", argsBytes)
	}
	var report bench.SuiteReport
	_ = json.Unmarshal(stdout.Bytes(), &report)
	if report.Grader != "external" || report.GraderRunner != "" || report.GraderModel != "" || len(report.Results) != 1 || report.Results[0].Found != 1 || report.TotalCostUSD != 0.02 {
		t.Fatalf("external grader report wrong: %+v", report)
	}
}

func TestBenchSuiteUnlimitedBudgetAndCleanPRMetrics(t *testing.T) {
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
	_ = os.WriteFile(filepath.Join(dataDir, "validation-bench-v0.1.jsonl"), []byte(lines.String()), 0o600)
	_ = os.WriteFile(filepath.Join(dataDir, "ground-truth-v0.1.jsonl"), []byte(gts.String()), 0o600)
	homeDir := filepath.Join(root, "home")
	crHome := filepath.Join(root, "cr")
	_, _ = os.MkdirAll(homeDir, 0o750), os.MkdirAll(crHome, 0o750)
	orch := &suiteOrchStub{cost: 0.4}
	var stdout, stderr bytes.Buffer
	code := Execute(t.Context(), []string{
		"bench", "suite", "--data-dir", dataDir, "--preset", "all", "--hermetic=false", "--json",
		"--max-cost-usd", "0", "--reserve-per-pr-usd", "0.05", "--concurrency", "2",
	}, nil, &stdout, &stderr, Dependencies{
		WorkDir: root, HomeDir: homeDir, CRHome: crHome, Orchestrator: orch, NoTelemetry: true,
		GitRemoteURLTemplate: "file://" + root + "/{repo}",
	})
	if code != protocol.ExitApproved {
		t.Fatalf("exit=%d stderr=%s stdout=%s", code, stderr.String(), stdout.String())
	}
	var report bench.SuiteReport
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if report.MaxCostUSD != nil || report.BudgetHalted || report.CompletedPRs != 2 || report.SkippedBudgetPRs != 0 || report.BudgetOverrunUSD <= 0 {
		t.Fatalf("unlimited budget report wrong: %+v", report)
	}
	r := report.Results[0]
	if r.Comments != 0 || r.Issues != 1 || r.Found != 0 || report.OverallRecall == nil || *report.OverallRecall != 0 {
		t.Fatalf("clean PR metrics wrong: report=%+v result=%+v", report, r)
	}
	if report.P0P1Recall == nil || *report.P0P1Recall != 0 || report.RawPrecision != nil {
		t.Fatalf("zero-comment metrics wrong: %+v", report)
	}
	if !strings.Contains(stderr.String(), "--hermetic=false") {
		t.Fatalf("expected hermetic=false warning: %s", stderr.String())
	}
}

func TestBenchSuiteMalformedGraderAndJudge(t *testing.T) {
	root := t.TempDir()
	_, base, head := makeTaskRepo(t, root, "org/repo")
	dataDir := filepath.Join(root, "data")
	issues := `[{"issueId":"v1","description":"first","category":"bug","severity":"P1","locations":[{"filePath":"a.go","startLine":2,"endLine":2}],"commentBodies":[]}]`
	writeSyntheticDataset(t, dataDir, "task-1", "org/repo", base, head, 2, issues)
	homeDir := filepath.Join(root, "home")
	crHome := filepath.Join(root, "cr")
	_, _ = os.MkdirAll(homeDir, 0o750), os.MkdirAll(crHome, 0o750)
	orch := &suiteOrchStub{finding: protocol.LeadNewFinding{Lenses: []string{"correctness"}, Severity: protocol.SeverityBlocking, File: "a.go", StartLine: 2, EndLine: 2, Title: "first", Summary: "first", Evidence: "a.go:2", VerificationLevel: protocol.VerificationLevelNone}, cost: 0.01}
	sr := testutil.NewScriptedRunner()
	sr.OnRole("bench_grader", testutil.ScriptedResponse{Result: protocol.RunResult{JSON: []byte(`{"pairs":[{}]}`)}})
	var stdout, stderr bytes.Buffer
	code := Execute(t.Context(), []string{
		"bench", "suite", "--data-dir", dataDir, "--preset", "all", "--hermetic=false", "--json",
		"--grader-runner", "claude", "--grader-model", "claude-sonnet-5-5",
	}, nil, &stdout, &stderr, Dependencies{
		WorkDir: root, HomeDir: homeDir, CRHome: crHome, Orchestrator: orch, Runner: sr, NoTelemetry: true,
		GitRemoteURLTemplate: "file://" + root + "/{repo}",
	})
	if code != protocol.ExitRuntimeError {
		t.Fatalf("exit=%d want 1 stderr=%s stdout=%s", code, stderr.String(), stdout.String())
	}
	var report bench.SuiteReport
	_ = json.Unmarshal(stdout.Bytes(), &report)
	if report.FailedPRs != 1 || len(report.Results) != 1 || report.Results[0].Status != "grading_failed" || report.Results[0].Error == "" {
		t.Fatalf("malformed grader report wrong: %+v", report)
	}
}

func TestBenchSingleBlindFalseKeepsHistoryInIsolatedSnapshot(t *testing.T) {
	root := t.TempDir()
	repoDir, base, head := makeTaskRepo(t, root, "org/repo")
	_ = head
	f := testutil.NewRepoFixture(t)
	_ = f
	metaRaw := `{"merge_base_sha":"` + base + `","repo":"org/repo","pr":7}`
	inst := filepath.Join(root, "instruction.md")
	_ = os.WriteFile(inst, []byte("<!-- validation-bench-task "+encodeBase64Std(metaRaw)+" -->\n"), 0o600)
	crHome := filepath.Join(root, "cr")
	homeDir := filepath.Join(root, "home")
	_, _ = os.MkdirAll(crHome, 0o750), os.MkdirAll(homeDir, 0o750)
	orch := &suiteOrchStub{finding: protocol.LeadNewFinding{Lenses: []string{"correctness"}, Severity: protocol.SeverityBlocking, File: "a.go", StartLine: 2, EndLine: 2, Title: "panic", Summary: "panic", Evidence: "a.go:2", VerificationLevel: protocol.VerificationLevelNone}}
	var stdout, stderr bytes.Buffer
	code := Execute(t.Context(), []string{
		"bench", "--repo", repoDir, "--instruction", inst, "--hermetic=false", "--blind=false", "--keep-snapshots",
	}, nil, &stdout, &stderr, Dependencies{WorkDir: root, HomeDir: homeDir, CRHome: crHome, Orchestrator: orch, NoTelemetry: true})
	if code != protocol.ExitApproved {
		t.Fatalf("exit=%d stderr=%s stdout=%s", code, stderr.String(), stdout.String())
	}
	if len(orch.reqs) != 1 || orch.reqs[0].BaseRef != "greptile-base" || orch.reqs[0].RepoRoot == repoDir {
		t.Fatalf("blind=false snapshot req wrong: %+v", orch.reqs)
	}
	snaps, _ := filepath.Glob(filepath.Join(crHome, "bench", "snapshots", "*"))
	if len(snaps) != 1 {
		t.Fatalf("expected kept snapshot, got %v", snaps)
	}
	logOut := gitRun(t, snaps[0], "log", "--format=%s")
	if !strings.Contains(logOut, "Merge pull request #7") {
		t.Fatalf("blind=false should preserve original history, got: %s", logOut)
	}
	if out := gitRun(t, repoDir, "status", "--porcelain"); out != "" {
		t.Fatalf("source repo working tree modified: %s", out)
	}
	if gitRun(t, repoDir, "rev-parse", "HEAD") != head {
		t.Fatal("source repo HEAD changed")
	}
}

func TestBenchSuiteCacheReuseAndSourceZeroWrite(t *testing.T) {
	root := t.TempDir()
	repoDir, base, head := makeTaskRepo(t, root, "org/repo")
	dataDir := filepath.Join(root, "data")
	writeSyntheticDataset(t, dataDir, "task-1", "org/repo", base, head, 2, `[]`)
	homeDir := filepath.Join(root, "home")
	crHome := filepath.Join(root, "cr")
	_, _ = os.MkdirAll(homeDir, 0o750), os.MkdirAll(crHome, 0o750)
	orch := &suiteOrchStub{cost: 0.01}
	run := func(template string) int {
		var stdout, stderr bytes.Buffer
		return Execute(t.Context(), []string{
			"bench", "suite", "--data-dir", dataDir, "--preset", "all", "--hermetic=false", "--json",
		}, nil, &stdout, &stderr, Dependencies{
			WorkDir: root, HomeDir: homeDir, CRHome: crHome, Orchestrator: orch, NoTelemetry: true,
			GitRemoteURLTemplate: template,
		})
	}
	if code := run("file://" + root + "/{repo}"); code != protocol.ExitApproved {
		t.Fatalf("first run exit=%d", code)
	}
	// Second run must reuse the CR_HOME cache even when the remote template is unreachable.
	if code := run("file:///nonexistent/{repo}"); code != protocol.ExitApproved {
		t.Fatalf("second cached run exit=%d", code)
	}
	locks, _ := filepath.Glob(filepath.Join(crHome, "bench", "cache", "*.lock"))
	if len(locks) != 0 {
		t.Fatalf("stale cache lock left behind: %v", locks)
	}
	snaps, _ := filepath.Glob(filepath.Join(crHome, "bench", "snapshots", "*"))
	if len(snaps) != 0 {
		t.Fatalf("snapshots should be cleaned by default: %v", snaps)
	}
	if out := gitRun(t, repoDir, "status", "--porcelain"); out != "" {
		t.Fatalf("source repo working tree modified: %s", out)
	}
	if gitRun(t, repoDir, "rev-parse", "HEAD") != head {
		t.Fatal("source repo HEAD changed")
	}
}
