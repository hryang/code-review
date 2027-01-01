package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/testutil"
)

func TestQoderStartAndReplyEndToEnd(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("rfcs/auth.md", []byte("# Auth Spec\nValidate non-empty token.\n"))
	f.WriteFile("CODING_STANDARDS.md", []byte("# Standards\nKeep validation explicit.\n"))
	f.WriteFile("auth/token.go", []byte("package auth\n\n// Valid reports whether t is non-empty.\nfunc Valid(t string) bool {\n\treturn true\n}\n"))
	realState := f.SnapshotRealGitState()

	binDir := t.TempDir()
	logFile := filepath.Join(t.TempDir(), "qoder-args.log")
	countFile := filepath.Join(t.TempDir(), "lead-count.txt")
	fakeQoder := filepath.Join(binDir, "qodercli")
	script := fmt.Sprintf(`#!/bin/sh
set -eu
prompt="$(cat)"
printf '%%s\n' "$*" >> %q
case "$prompt" in
  *"<cr_hunter"*|*"<cr_spec_contract"*)
    case "$*" in
      *"--no-session-persistence"*) ;;
      *) echo "missing --no-session-persistence on hunter: $*" >&2; exit 5 ;;
    esac
    case "$*" in
      *"--strict-mcp-config"*) ;;
      *) echo "missing --strict-mcp-config on hunter: $*" >&2; exit 6 ;;
    esac
    case "$*" in
      *"--tools Read,Grep,Glob"*) ;;
      *) echo "missing read-only tools lock on hunter: $*" >&2; exit 7 ;;
    esac
    printf '%%s\n' '{"session_id":"qoder-hunter-ephemeral","is_error":false,"result":"{\"findings\":[{\"dimension\":\"correctness\",\"priority\":1,\"confidence\":0.9,\"file\":\"auth/token.go\",\"start_line\":5,\"end_line\":5,\"title\":\"stub validation\",\"summary\":\"token validation always returns true Fix: validate non-empty token\",\"failure_scenario\":\"empty token passes stub validation\",\"evidence\":\"auth/token.go:5\",\"rule_or_spec_ref\":\"\",\"verification_level\":\"none\"}]}","usage":{"input_tokens":5,"output_tokens":3}}'
    ;;
  *"<cr_falsifier"*|*"<cr_reply_verifier"*)
    count=0
    if [ -f %q ]; then
      count="$(cat %q)"
    fi
    count=$((count + 1))
    printf '%%s' "$count" > %q
    if [ "$count" -eq 1 ]; then
      printf '%%s\n' '{"session_id":"qoder-lead-1","is_error":false,"result":"not-json{","usage":{"input_tokens":10,"output_tokens":5}}'
      exit 0
    fi
    if [ "$count" -eq 2 ]; then
      case "$prompt" in
        *"[SCHEMA_VALIDATION_ERROR]"*) ;;
        *) echo "missing SCHEMA_VALIDATION_ERROR on retry" >&2; exit 2 ;;
      esac
      printf '%%s\n' '{"session_id":"qoder-lead-1","is_error":false,"result":"{\"new_findings\":[{\"lenses\":[\"spec\",\"correctness\"],\"severity\":\"blocking\",\"file\":\"auth/token.go\",\"start_line\":5,\"end_line\":5,\"title\":\"Always returns true\",\"summary\":\"Token validation is stubbed Fix: validate non-empty token\",\"failure_scenario\":\"empty token passes stub validation\",\"verdict\":\"confirmed\",\"impact\":\"correctness\",\"source_cluster_ids\":[\"C-001\"],\"evidence\":\"auth/token.go:5 return true\",\"rule_or_spec_ref\":\"rfcs/auth.md\",\"requires_verification\":false,\"verification_level\":\"none\"}],\"refutations\":[],\"merges\":[],\"suppressed_by_precedent\":[]}","usage":{"input_tokens":20,"output_tokens":10}}'
      exit 0
    fi
    case "$*" in
      *"--no-session-persistence"*) ;;
      *) echo "missing --no-session-persistence on stateless reply: $*" >&2; exit 4 ;;
    esac
    case "$*" in
      *"--resume"*) echo "unexpected --resume on stateless reply: $*" >&2; exit 3 ;;
    esac
    printf '%%s\n' '{"session_id":"qoder-lead-2","is_error":false,"result":"{\"finding_updates\":[{\"finding_id\":\"F-001\",\"next_status\":\"fixed\",\"reviewer_note\":\"verified fix\"}],\"delta_new_findings\":[],\"suppressed_by_precedent\":[]}","usage":{"input_tokens":15,"output_tokens":8}}'
    ;;
  *)
    printf '%%s\n' '{"session_id":"qoder-other","is_error":false,"result":"## Verification\nChecked.","usage":{"input_tokens":5,"output_tokens":3}}'
    ;;
esac
`, logFile, countFile, countFile, countFile)
	if err := os.WriteFile(fakeQoder, []byte(script), 0o700); err != nil { //nolint:gosec // fake qodercli executable for test
		t.Fatalf("write fake qodercli: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	if err := os.MkdirAll(f.CRHome, 0o750); err != nil {
		t.Fatalf("mkdir CRHome: %v", err)
	}
	cfgYAML := `
models:
  heavy:
    runner: qodercli
    model: qoder-standards-model
  light:
    runner: qoder
lead_reviewer:
  runner: qoder
`
	if err := os.WriteFile(filepath.Join(f.CRHome, "config.yaml"), []byte(cfgYAML), 0o600); err != nil {
		t.Fatalf("write config.yaml: %v", err)
	}

	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	var stdout, stderr bytes.Buffer
	startCode := Execute(t.Context(), []string{"start", "--no-exec-verify", "--json"}, nil, &stdout, &stderr, Dependencies{
		WorkDir: f.RepoDir,
		HomeDir: f.HomeDir,
		CRHome:  f.CRHome,
		Now:     func() time.Time { return now },
	})
	if startCode != protocol.ExitChangesRequested {
		t.Fatalf("start exit = %d, want %d (stderr=%s stdout=%s)", startCode, protocol.ExitChangesRequested, stderr.String(), stdout.String())
	}

	var startEnv protocol.SessionEnvelope
	if err := json.Unmarshal(stdout.Bytes(), &startEnv); err != nil {
		t.Fatalf("unmarshal start envelope: %v\nraw=%s", err, stdout.String())
	}
	if len(startEnv.Findings) != 1 || startEnv.Findings[0].ID != "F-001" {
		t.Fatalf("unexpected start findings: %+v", startEnv.Findings)
	}

	f.WriteFile("auth/token.go", []byte("package auth\n\n// Valid reports whether t is non-empty.\nfunc Valid(t string) bool {\n\treturn t != \"\"\n}\n"))
	round2State := f.SnapshotRealGitState()

	replyBody, err := json.Marshal(protocol.ReplyPayload{
		Responses: []protocol.FindingResponse{
			{
				FindingID: "F-001",
				Action:    protocol.ReplyActionFix,
				Summary:   "Reject empty token",
			},
		},
	})
	if err != nil {
		t.Fatalf("marshal reply payload: %v", err)
	}

	stdout.Reset()
	stderr.Reset()
	replyCode := Execute(t.Context(), []string{"reply", startEnv.SessionID, "--input", "-", "--json"}, bytes.NewReader(replyBody), &stdout, &stderr, Dependencies{
		WorkDir: f.RepoDir,
		HomeDir: f.HomeDir,
		CRHome:  f.CRHome,
		Now:     func() time.Time { return now.Add(time.Minute) },
	})
	if replyCode != protocol.ExitApproved {
		t.Fatalf("reply exit = %d, want %d (stderr=%s stdout=%s)", replyCode, protocol.ExitApproved, stderr.String(), stdout.String())
	}

	var replyEnv protocol.SessionEnvelope
	if err = json.Unmarshal(stdout.Bytes(), &replyEnv); err != nil {
		t.Fatalf("unmarshal reply envelope: %v\nraw=%s", err, stdout.String())
	}
	if replyEnv.SessionStatus != protocol.SessionStatusApproved {
		t.Fatalf("reply status = %s, want APPROVED", replyEnv.SessionStatus)
	}

	rawLog, err := os.ReadFile(filepath.Clean(logFile))
	if err != nil {
		t.Fatalf("read qoder args log: %v", err)
	}
	logText := string(rawLog)
	if strings.Contains(logText, "gemini-") {
		t.Fatalf("expected agy gemini-* default models cleared for qoder, log:\n%s", logText)
	}
	if !strings.Contains(logText, "-m qoder-standards-model") {
		t.Fatalf("expected explicit model forwarded for qodercli alias, log:\n%s", logText)
	}
	if strings.Contains(logText, "--delete-session") {
		t.Fatalf("must never invoke --delete-session, log:\n%s", logText)
	}

	f.AssertWorkspaceUntouched(round2State)
	f.AssertGitIndexAndHeadUntouched(realState)
}

func TestQoderStartWithScopedAgentsInstructions(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("pkg/svc.go", []byte("package pkg\n\nfunc Hello() string { return \"ok\" }\n"))
	const customMarker = "QODER_SCOPED_AGENTS_MARKER_42"
	f.WriteFile("pkg/AGENTS.md", []byte("# Scoped Rules\n\n"+customMarker+"\nCheck exported API behavior.\n"))
	realState := f.SnapshotRealGitState()

	binDir := t.TempDir()
	markerFile := filepath.Join(t.TempDir(), "saw-scoped-agents.txt")
	fakeQoder := filepath.Join(binDir, "qodercli")
	script := fmt.Sprintf(`#!/bin/sh
set -eu
prompt="$(cat)"
case "$prompt" in
  *%q*) printf 'seen' > %q ;;
esac
case "$prompt" in
  *"<cr_hunter"*|*"<cr_spec_contract"*)
    case "$*" in
      *"--no-session-persistence"*) ;;
      *) echo "missing --no-session-persistence" >&2; exit 2 ;;
    esac
    case "$*" in
      *"--strict-mcp-config"*) ;;
      *) echo "missing --strict-mcp-config" >&2; exit 3 ;;
    esac
    case "$*" in
      *"--tools Read,Grep,Glob"*) ;;
      *) echo "missing read-only tools lock" >&2; exit 4 ;;
    esac
    printf '%%s\n' '{"is_error":false,"result":"{\"findings\":[]}","usage":{"input_tokens":5,"output_tokens":3}}'
    ;;
  *"<cr_falsifier"*|*"<cr_reply_verifier"*)
    printf '%%s\n' '{"session_id":"qoder-custom-lead","is_error":false,"result":"{\"new_findings\":[],\"refutations\":[],\"merges\":[],\"suppressed_by_precedent\":[]}","usage":{"input_tokens":10,"output_tokens":5}}'
    ;;
  *)
    printf '%%s\n' '{"is_error":false,"result":"## Verification\nChecked.","usage":{"input_tokens":5,"output_tokens":3}}'
    ;;
esac
`, customMarker, markerFile)
	if err := os.WriteFile(fakeQoder, []byte(script), 0o700); err != nil { //nolint:gosec // G306: fake qodercli executable for test
		t.Fatalf("write fake qodercli: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	if err := os.MkdirAll(f.CRHome, 0o750); err != nil {
		t.Fatalf("mkdir CRHome: %v", err)
	}
	cfgYAML := `
models:
  heavy:
    runner: qoder
  light:
    runner: qoder
lead_reviewer:
  runner: qoder
`
	if err := os.WriteFile(filepath.Join(f.CRHome, "config.yaml"), []byte(cfgYAML), 0o600); err != nil {
		t.Fatalf("write config.yaml: %v", err)
	}

	var stdout, stderr bytes.Buffer
	code := Execute(t.Context(), []string{"start", "--no-exec-verify", "--json"}, nil, &stdout, &stderr, Dependencies{
		WorkDir: f.RepoDir,
		HomeDir: f.HomeDir,
		CRHome:  f.CRHome,
		Now:     func() time.Time { return time.Date(2026, 12, 25, 10, 5, 0, 0, time.UTC) },
	})
	if code != protocol.ExitApproved {
		t.Fatalf("start exit = %d, want 0 (stderr=%s stdout=%s)", code, stderr.String(), stdout.String())
	}

	if _, err := os.Stat(markerFile); err != nil {
		t.Fatalf("expected qodercli hunter to receive scoped rules from pkg/AGENTS.md: %v", err)
	}

	f.AssertWorkspaceUntouched(realState)
}
