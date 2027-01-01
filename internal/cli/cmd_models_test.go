package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/doctor"
	"github.com/hryang/code-review/internal/learn"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/testutil"
)

const smallHeavyModelsConfig = `models:
  heavy:
    runner: claude
    model: gpt-3.5-turbo
`

func TestRunDoctorRejectsHeavyModelUnder64k(t *testing.T) {
	fx := testutil.NewRepoFixture(t)
	fx.WriteConfig(smallHeavyModelsConfig)
	deps := Dependencies{WorkDir: fx.RepoDir, HomeDir: fx.HomeDir, CRHome: fx.CRHome}

	var stdout, stderr bytes.Buffer
	code := runDoctor(t.Context(), []string{"--json"}, nil, &stdout, &stderr, &deps)
	if code != protocol.ExitRuntimeError {
		t.Fatalf("exit code = %d, want 1; stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}

	var report doctor.Report
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("unmarshal report: %v\nraw=%s", err, stdout.String())
	}
	found := false
	for _, check := range report.Checks {
		if check.Name != "config_validate" {
			continue
		}
		found = true
		if check.Status != doctor.StatusError {
			t.Errorf("config_validate status = %q, want %q", check.Status, doctor.StatusError)
		}
		for _, needle := range []string{"models.heavy", "gpt-3.5-turbo", "< 64k", "16384"} {
			if !strings.Contains(check.Message, needle) {
				t.Errorf("config_validate message missing %q: %s", needle, check.Message)
			}
		}
	}
	if !found {
		t.Fatalf("doctor report missing config_validate check: %+v", report.Checks)
	}
}

func TestDoctorProbeRunnersUsesConfiguredClaudeOptions(t *testing.T) {
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("git required for test: %v", err)
	}
	fx := testutil.NewRepoFixture(t)
	settingsPath := filepath.Join(fx.HomeDir, "claude-settings.json")
	if writeErr := os.WriteFile(settingsPath, []byte(`{"model":"claude-sonnet-4-5"}`), 0o600); writeErr != nil {
		t.Fatalf("write settings fixture: %v", writeErr)
	}
	fx.WriteConfig(`
models:
  heavy:
    runner: claude
    model: deepseek-reasoner
  light:
    runner: claude
    model: deepseek-chat
runners:
  claude:
    settings: '` + settingsPath + `'
    api_key_env: PROBE_CLAUDE_KEY
    env:
      ANTHROPIC_BASE_URL: https://api.deepseek.com/anthropic
    bare: true
    max_concurrency: 3
`)

	binDir := t.TempDir()
	capturePrefix := filepath.Join(t.TempDir(), "claude-probe")
	fakeClaude := `#!/bin/sh
set -eu
/bin/cat >/dev/null
printf '%s\n' "$*" >> "$CR_TEST_CAPTURE.args"
printf '%s\n' "${ANTHROPIC_AUTH_TOKEN:-}" >> "$CR_TEST_CAPTURE.token"
printf '%s\n' "${ANTHROPIC_BASE_URL:-}" >> "$CR_TEST_CAPTURE.baseurl"
printf '%s\n' '{"type":"result","is_error":false,"result":"OK"}'
`
	if writeErr := os.WriteFile(filepath.Join(binDir, "claude"), []byte(fakeClaude), 0o700); writeErr != nil { //nolint:gosec // fake claude executable for test
		t.Fatalf("write fake claude: %v", writeErr)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+filepath.Dir(gitPath))
	t.Setenv("CR_TEST_CAPTURE", capturePrefix)
	t.Setenv("PROBE_CLAUDE_KEY", "probe-secret-value")
	t.Setenv("CR_CONFIG", "")

	var stdout, stderr bytes.Buffer
	code := Execute(t.Context(), []string{"doctor", "--probe-runners", "--json"}, nil, &stdout, &stderr, Dependencies{
		WorkDir: fx.RepoDir,
		HomeDir: fx.HomeDir,
		CRHome:  fx.CRHome,
	})
	if code != protocol.ExitApproved {
		t.Fatalf("exit code = %d, want 0; stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}

	var report doctor.Report
	if unmarshalErr := json.Unmarshal(stdout.Bytes(), &report); unmarshalErr != nil {
		t.Fatalf("unmarshal report: %v\nraw=%s", unmarshalErr, stdout.String())
	}
	foundRunner, foundProbe := false, false
	for _, check := range report.Checks {
		if check.Name == "runner:claude" && check.Status == doctor.StatusOK {
			foundRunner = true
		}
		if check.Name == "runner_probe:claude" && check.Status == doctor.StatusOK {
			foundProbe = true
		}
	}
	if !foundRunner || !foundProbe {
		t.Fatalf("missing runner:claude/runner_probe:claude OK checks: %+v", report.Checks)
	}

	argsData, readErr := os.ReadFile(capturePrefix + ".args")
	if readErr != nil {
		t.Fatalf("read probe args capture: %v", readErr)
	}
	tokenData, readErr := os.ReadFile(capturePrefix + ".token")
	if readErr != nil {
		t.Fatalf("read probe token capture: %v", readErr)
	}
	baseURLData, readErr := os.ReadFile(capturePrefix + ".baseurl")
	if readErr != nil {
		t.Fatalf("read probe baseurl capture: %v", readErr)
	}
	argLines := strings.Split(strings.TrimSpace(string(argsData)), "\n")
	if len(argLines) == 0 || argLines[0] == "" {
		t.Fatalf("expected at least one claude probe invocation, got %q", string(argsData))
	}
	for _, line := range argLines {
		if !strings.Contains(line, "--bare") {
			t.Errorf("probe args missing --bare: %s", line)
		}
		if !strings.Contains(line, "--settings "+settingsPath) {
			t.Errorf("probe args missing --settings %s: %s", settingsPath, line)
		}
		if strings.Contains(line, "probe-secret-value") {
			t.Errorf("probe args leaked API key: %s", line)
		}
	}
	for line := range strings.SplitSeq(strings.TrimSpace(string(tokenData)), "\n") {
		if line != "probe-secret-value" {
			t.Errorf("ANTHROPIC_AUTH_TOKEN = %q, want probe-secret-value", line)
		}
	}
	for line := range strings.SplitSeq(strings.TrimSpace(string(baseURLData)), "\n") {
		if line != "https://api.deepseek.com/anthropic" {
			t.Errorf("ANTHROPIC_BASE_URL = %q, want configured override", line)
		}
	}
}

func TestDoctorWarnsOnClaudeEnvSecretKeyNames(t *testing.T) {
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("git required for test: %v", err)
	}
	fx := testutil.NewRepoFixture(t)
	fx.WriteConfig(`
runners:
  claude:
    env:
      DEEPSEEK_API_KEY: literal-secret-value
      ANTHROPIC_BASE_URL: https://api.deepseek.com/anthropic
`)
	fakeBin := installFakeBinaries(t, "agy")
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+filepath.Dir(gitPath))
	t.Setenv("CR_CONFIG", "")

	var stdout, stderr bytes.Buffer
	code := Execute(t.Context(), []string{"doctor", "--json"}, nil, &stdout, &stderr, Dependencies{
		WorkDir: fx.RepoDir,
		HomeDir: fx.HomeDir,
		CRHome:  fx.CRHome,
	})
	if code != protocol.ExitApproved {
		t.Fatalf("exit code = %d, want 0 (warning only); stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	if strings.Contains(stdout.String(), "literal-secret-value") {
		t.Fatalf("doctor output leaked literal secret value:\n%s", stdout.String())
	}
	var report doctor.Report
	if unmarshalErr := json.Unmarshal(stdout.Bytes(), &report); unmarshalErr != nil {
		t.Fatalf("unmarshal report: %v", unmarshalErr)
	}
	foundWarn := false
	for _, check := range report.Checks {
		if strings.Contains(check.Name, "DEEPSEEK_API_KEY") {
			foundWarn = true
			if check.Status != doctor.StatusWarn {
				t.Errorf("secret env check status = %q, want warn", check.Status)
			}
			if !strings.Contains(check.Message, "api_key_env") {
				t.Errorf("secret env warning must suggest api_key_env: %s", check.Message)
			}
		}
		if strings.Contains(check.Name, "ANTHROPIC_BASE_URL") && check.Status == doctor.StatusWarn {
			t.Errorf("non-secret ANTHROPIC_BASE_URL must not trigger secret warning: %+v", check)
		}
	}
	if !foundWarn {
		t.Fatalf("expected runners.claude.env secret key warning; checks=%+v", report.Checks)
	}
}

func writeFakeClaudeForSubcommands(t *testing.T) (logPath string) {
	t.Helper()
	binDir := t.TempDir()
	logPath = filepath.Join(t.TempDir(), "claude-eval.log")
	script := `#!/bin/sh
set -eu
prompt="$(cat)"
printf '%s\n' "$*" >> ` + logPath + `
case "$prompt" in
  *"<cr_hunter"*|*"<cr_spec_contract"*)
    printf '%s\n' '{"type":"result","is_error":false,"result":"{\"findings\":[]}","session_id":"cl-sub-h","usage":{"input_tokens":5,"output_tokens":3}}'
    ;;
  *"<cr_falsifier"*|*"<cr_reply_verifier"*)
    printf '%s\n' '{"type":"result","is_error":false,"result":"{\"new_findings\":[],\"refutations\":[],\"merges\":[],\"suppressed_by_precedent\":[]}","session_id":"cl-sub-1","usage":{"input_tokens":10,"output_tokens":5}}'
    ;;
  *"[JSON_SCHEMA_CONTRACT]"*)
    printf '%s\n' '{"type":"result","is_error":false,"result":"{\"candidates\":[]}","session_id":"cl-sub-l","usage":{"input_tokens":10,"output_tokens":5}}'
    ;;
  *)
    case "$*" in
      *"--json-schema"*)
        printf '%s\n' '{"type":"result","is_error":false,"result":"{\"candidates\":[]}","session_id":"cl-sub-l","usage":{"input_tokens":10,"output_tokens":5}}'
        ;;
      *)
        printf '%s\n' '{"type":"result","is_error":false,"result":"## Verification\nNo issues found.","session_id":"cl-sub-2","usage":{"input_tokens":5,"output_tokens":3}}'
        ;;
    esac
    ;;
esac
`
	if err := os.WriteFile(filepath.Join(binDir, "claude"), []byte(script), 0o700); err != nil { //nolint:gosec // fake claude executable for test
		t.Fatalf("write fake claude: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CR_CONFIG", "")
	return logPath
}

func TestLearnRunnerClaudeEndToEnd(t *testing.T) {
	fx := testutil.NewRepoFixture(t)
	fx.WriteFile("pkg/api/handler.go", []byte("package api\n"))
	fx.CommitAll("add api handler")
	fx.WriteConfig("runners:\n  claude:\n    bare: true\n")

	prs := []learn.PRRecord{{
		Number:       101,
		Title:        "Validate request timeouts",
		Body:         "Add explicit timeout validation on public HTTP handlers.",
		MergedAt:     "2026-12-19T12:00:00Z",
		ChangedFiles: []string{"pkg/api/handler.go"},
		Reviews: []learn.PRReview{
			{Author: "alice", State: "CHANGES_REQUESTED", Body: "Always reject zero or negative timeouts at the HTTP handler boundary before calling services."},
		},
	}}
	rawPRs, err := json.Marshal(prs)
	if err != nil {
		t.Fatalf("marshal prs: %v", err)
	}
	inputPath := filepath.Join(t.TempDir(), "prs.json")
	if writeErr := os.WriteFile(inputPath, rawPRs, 0o600); writeErr != nil {
		t.Fatalf("write prs.json: %v", writeErr)
	}

	logPath := writeFakeClaudeForSubcommands(t)
	var stdout, stderr bytes.Buffer
	code := Execute(t.Context(), []string{"learn", "--input", inputPath, "--runner", "claude", "--dry-run", "--json"}, nil, &stdout, &stderr, Dependencies{
		WorkDir: fx.RepoDir,
		HomeDir: fx.HomeDir,
		CRHome:  fx.CRHome,
	})
	if code != protocol.ExitApproved {
		t.Fatalf("learn --runner claude exit=%d stderr=%s stdout=%s", code, stderr.String(), stdout.String())
	}
	logData, readErr := os.ReadFile(filepath.Clean(logPath))
	if readErr != nil {
		t.Fatalf("read fake claude log: %v", readErr)
	}
	logText := string(logData)
	if logText == "" {
		t.Fatal("expected fake claude to be invoked by learn --runner claude")
	}
	for _, needle := range []string{"--bare", "--strict-mcp-config", "--permission-mode dontAsk"} {
		if !strings.Contains(logText, needle) {
			t.Errorf("learn claude args missing %q: %s", needle, logText)
		}
	}
}

func TestEvalRunnerClaudeEndToEnd(t *testing.T) {
	moduleRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("abs module root: %v", err)
	}
	goldenDir := filepath.Join(moduleRoot, "testdata", "eval")
	fx := testutil.NewRepoFixture(t)
	fx.WriteConfig("runners:\n  claude:\n    bare: true\n")

	logPath := writeFakeClaudeForSubcommands(t)
	var stdout, stderr bytes.Buffer
	code := Execute(t.Context(), []string{
		"eval",
		"--dir", goldenDir,
		"--subset", "negative",
		"--case", "neg-01-clean-go-refactor",
		"--runner", "claude",
		"--json",
	}, nil, &stdout, &stderr, Dependencies{
		WorkDir: fx.RepoDir,
		HomeDir: fx.HomeDir,
		CRHome:  fx.CRHome,
	})
	if code != protocol.ExitApproved {
		t.Fatalf("eval --runner claude exit=%d stderr=%s stdout=%s", code, stderr.String(), stdout.String())
	}
	logData, readErr := os.ReadFile(filepath.Clean(logPath))
	if readErr != nil {
		t.Fatalf("read fake claude log: %v", readErr)
	}
	logText := string(logData)
	if logText == "" {
		t.Fatal("expected fake claude to be invoked by eval --runner claude")
	}
	for _, needle := range []string{"--bare", "--strict-mcp-config", "--permission-mode dontAsk"} {
		if !strings.Contains(logText, needle) {
			t.Errorf("eval claude args missing %q: %s", needle, logText)
		}
	}
}

func TestStartRejectsHeavyModelUnder64kBeforeSpawningRunner(t *testing.T) {
	fx := testutil.NewRepoFixture(t)
	fx.WriteConfig(smallHeavyModelsConfig)

	factoryCalls := 0
	var stdout, stderr bytes.Buffer
	code := Execute(t.Context(), []string{"start", "--json"}, nil, &stdout, &stderr, Dependencies{
		WorkDir: fx.RepoDir,
		HomeDir: fx.HomeDir,
		CRHome:  fx.CRHome,
		RunnerFactory: func(string) (protocol.Runner, error) {
			factoryCalls++
			return nil, errors.New("runner factory must not be called for invalid heavy config")
		},
	})
	if code != protocol.ExitRuntimeError {
		t.Fatalf("exit code = %d, want 1; stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	if factoryCalls != 0 {
		t.Fatalf("runner factory called %d times, want 0", factoryCalls)
	}
	for _, needle := range []string{"models.heavy", "gpt-3.5-turbo", "< 64k"} {
		if !strings.Contains(stderr.String(), needle) {
			t.Errorf("stderr missing %q: %s", needle, stderr.String())
		}
	}
}

func TestEvalDefaultModelClearerClearsAllAgyDefaultModels(t *testing.T) {
	sr := testutil.NewScriptedRunner()
	sr.SetDefault(testutil.ScriptedResponse{Result: protocol.RunResult{Output: "ok"}})
	clearer := &evalDefaultModelClearer{inner: sr}
	models := []string{
		config.DefaultLeadModel,
		config.DefaultLensModel,
		config.DefaultArchitectureModel,
		config.LeadModelCarbonHigh,
		"custom-model",
	}
	for _, model := range models {
		if _, err := clearer.Run(t.Context(), protocol.RunRequest{Role: "lens", Model: model}); err != nil {
			t.Fatalf("clearer.Run(%q): %v", model, err)
		}
	}
	reqs := sr.Requests()
	for i, model := range models {
		want := model
		if model != "custom-model" {
			want = ""
		}
		if reqs[i].Model != want {
			t.Errorf("model %q forwarded as %q, want %q", model, reqs[i].Model, want)
		}
	}
}
