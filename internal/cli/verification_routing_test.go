package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/testutil"
)

func installFakeQoderForVerification(t *testing.T) string {
	t.Helper()
	binDir := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "qoder-calls.log")
	script := `#!/bin/sh
set -eu
prompt="$(cat)"
log="__LOG__"
case "$prompt" in
  *"<cr_hunter"*|*"<cr_spec_contract"*)
    kind=hunter
    out='{"session_id":"h","is_error":false,"result":"{\"findings\":[]}","usage":{"input_tokens":5,"output_tokens":3}}'
    ;;
  *"lens_id: verification"*)
    kind=verification
    out='{"session_id":"v","is_error":false,"result":"## Verification\nNo issues found.","usage":{"input_tokens":1000,"output_tokens":100}}'
    ;;
  *)
    kind=other
    out='{"session_id":"o","is_error":false,"result":"## Other","usage":{"input_tokens":1,"output_tokens":1}}'
    ;;
esac
printf '%s|%s\n' "$kind" "$*" >> "$log"
printf '%s\n' "$out"
`
	script = strings.ReplaceAll(script, "__LOG__", logPath)
	bin := filepath.Join(binDir, "qodercli")
	writeExecutable(t, bin, script)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return logPath
}

func runVerificationStartCase(t *testing.T, verificationYAML, wantModel, wantTier string, wantCalled bool) {
	t.Helper()
	f := testutil.NewRepoFixture(t)
	f.WriteFile("pkg/a.go", []byte("package pkg\nfunc A() int { return 1 }\n"))
	logPath := installFakeQoderForVerification(t)
	cfgYAML := `models:
  heavy:
    runner: qodercli
    model: "qoder-heavy-model"
  light:
    runner: qodercli
    model: "Deepseek-V4.1-Flash-1214"
lead_reviewer:
  runner: qodercli
  model: "qoder-heavy-model"
lenses:
  verification:
` + verificationYAML
	f.WriteConfig(cfgYAML)

	var stdout, stderr bytes.Buffer
	code := Execute(t.Context(), []string{"start", "--no-cache", "--json"}, nil, &stdout, &stderr, Dependencies{
		WorkDir: f.RepoDir, HomeDir: f.HomeDir, CRHome: f.CRHome,
	})
	if code != protocol.ExitApproved {
		t.Fatalf("start exit=%d stderr=%s stdout=%s", code, stderr.String(), stdout.String())
	}
	rawLog, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read qoder log: %v", err)
	}
	var verificationArgs string
	for line := range strings.SplitSeq(string(rawLog), "\n") {
		if rest, ok := strings.CutPrefix(line, "verification|"); ok {
			verificationArgs = rest
		}
	}
	if !wantCalled {
		if verificationArgs != "" {
			t.Fatalf("disabled verification lens must not call qodercli, got args: %s", verificationArgs)
		}
		return
	}
	if verificationArgs == "" {
		t.Fatalf("verification lens did not invoke qodercli; log:\n%s", rawLog)
	}
	if !strings.Contains(verificationArgs, "-m "+wantModel) {
		t.Fatalf("verification qodercli args missing -m %q: %s", wantModel, verificationArgs)
	}

	eventsRaw, err := os.ReadFile(filepath.Join(f.RepoStateDir(), "stats", "events.jsonl"))
	if err != nil {
		t.Fatalf("read events.jsonl: %v", err)
	}
	var found bool
	for line := range strings.SplitSeq(strings.TrimSpace(string(eventsRaw)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var ev map[string]any
		if unmarshalErr := json.Unmarshal([]byte(line), &ev); unmarshalErr != nil {
			t.Fatalf("parse event: %v line=%s", unmarshalErr, line)
		}
		if ev["event_type"] != "runner_invocation" || ev["role"] != "verification" {
			continue
		}
		found = true
		if ev["model"] != wantModel || ev["runner"] != "qodercli" {
			t.Fatalf("verification telemetry model/runner wrong: %v", ev)
		}
		if ev["sandbox_mode"] != string(protocol.SandboxRepoReadOnly) {
			t.Fatalf("verification telemetry sandbox_mode wrong: %v", ev)
		}
		if ev["lens_tier"] != wantTier {
			t.Fatalf("verification telemetry lens_tier=%v want %q", ev["lens_tier"], wantTier)
		}
		if ev["input_tokens"] != float64(1000) || ev["output_tokens"] != float64(100) {
			t.Fatalf("verification telemetry tokens wrong: %v", ev)
		}
		if ev["uncached_input_tokens"] != float64(1000) {
			t.Fatalf("verification telemetry uncached bucket wrong: %v", ev)
		}
		cost, ok := ev["cost_usd"].(float64)
		if !ok || cost <= 0 {
			t.Fatalf("verification telemetry cost_usd missing/zero: %v", ev)
		}
		if acc, _ := ev["cost_accuracy"].(string); acc == "" {
			t.Fatalf("verification telemetry cost_accuracy missing: %v", ev)
		}
	}
	if !found {
		t.Fatalf("verification runner_invocation missing from events.jsonl:\n%s", eventsRaw)
	}
}

func TestStartRound1VerificationRoutingQoderEndToEnd(t *testing.T) {
	t.Run("default light routing", func(t *testing.T) {
		runVerificationStartCase(t, "    enabled: true\n    sandbox_mode: repo-read-only\n", "Deepseek-V4.1-Flash-1214", "light", true)
	})
	t.Run("disabled skips verification", func(t *testing.T) {
		runVerificationStartCase(t, "    enabled: false\n    sandbox_mode: repo-read-only\n", "", "", false)
	})
	t.Run("explicit tier heavy", func(t *testing.T) {
		runVerificationStartCase(t, "    enabled: true\n    tier: heavy\n    sandbox_mode: repo-read-only\n", "qoder-heavy-model", "heavy", true)
	})
	t.Run("explicit model override", func(t *testing.T) {
		runVerificationStartCase(t, "    enabled: true\n    model: explicit-verify-model\n    sandbox_mode: repo-read-only\n", "explicit-verify-model", "light", true)
	})
}
