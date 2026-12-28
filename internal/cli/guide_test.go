package cli

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/hryang/code-review/internal/protocol"
)

func TestGuideJSONAndText(t *testing.T) {
	ctx := t.Context()

	t.Run("guide json", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := Execute(ctx, []string{"guide", "--json"}, nil, &stdout, &stderr, DefaultDependencies())
		if code != protocol.ExitApproved {
			t.Fatalf("exit code = %d, want %d; stderr=%s", code, protocol.ExitApproved, stderr.String())
		}
		if stderr.Len() != 0 {
			t.Fatalf("expected empty stderr, got %q", stderr.String())
		}

		var env guideEnvelope
		if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
			t.Fatalf("guide --json emitted invalid JSON: %v\nraw: %s", err, stdout.String())
		}
		if env.SchemaVersion != protocol.SchemaVersion {
			t.Errorf("schema_version = %d, want %d", env.SchemaVersion, protocol.SchemaVersion)
		}
		if env.Version != Version {
			t.Errorf("version = %q, want %q", env.Version, Version)
		}
		if len(env.ExitCodes) != 4 {
			t.Errorf("expected 4 exit codes, got %d", len(env.ExitCodes))
		}
		if len(env.Commands) < 9 {
			t.Errorf("expected >= 9 commands, got %d", len(env.Commands))
		}
		if len(env.WorkflowLoop) == 0 {
			t.Errorf("expected non-empty workflow_loop")
		}
		if len(env.ReplySchemaExample.Responses) != 1 {
			t.Errorf("expected reply_schema_example with 1 response")
		}
	})

	t.Run("guide text", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := Execute(ctx, []string{"guide"}, nil, &stdout, &stderr, DefaultDependencies())
		if code != protocol.ExitApproved {
			t.Fatalf("exit code = %d, want 0", code)
		}
		out := stdout.String()
		for _, needle := range []string{"Exit Codes:", "CHANGES_REQUESTED", "ESCALATED", "cr reply", "cr learn", "unpromoted_precedents"} {
			if !strings.Contains(out, needle) {
				t.Errorf("guide text missing %q:\n%s", needle, out)
			}
		}
	})

	t.Run("guide rejects extra args", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := Execute(ctx, []string{"guide", "unexpected"}, nil, &stdout, &stderr, DefaultDependencies())
		if code != protocol.ExitRuntimeError {
			t.Fatalf("exit code = %d, want %d", code, protocol.ExitRuntimeError)
		}
	})
}

func TestHelpVersionUnknownAndGlobalNoTelemetry(t *testing.T) {
	ctx := t.Context()

	t.Run("help flag", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := Execute(ctx, []string{"--help"}, nil, &stdout, &stderr, DefaultDependencies())
		if code != protocol.ExitApproved {
			t.Fatalf("exit code = %d, want 0", code)
		}
		if !strings.Contains(stdout.String(), "Usage:") {
			t.Fatalf("help output missing Usage: %s", stdout.String())
		}
	})

	t.Run("version command", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := Execute(ctx, []string{"version"}, nil, &stdout, &stderr, DefaultDependencies())
		if code != protocol.ExitApproved {
			t.Fatalf("exit code = %d, want 0", code)
		}
		if !strings.Contains(stdout.String(), Version) {
			t.Fatalf("version output %q missing %q", stdout.String(), Version)
		}
	})

	t.Run("unknown command", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := Execute(ctx, []string{"bogus"}, nil, &stdout, &stderr, DefaultDependencies())
		if code != protocol.ExitRuntimeError {
			t.Fatalf("exit code = %d, want %d", code, protocol.ExitRuntimeError)
		}
		if !strings.Contains(stderr.String(), "unknown command") {
			t.Fatalf("expected unknown command message, got %q", stderr.String())
		}
	})

	t.Run("global no-telemetry flag before and after subcommand", func(t *testing.T) {
		for _, args := range [][]string{
			{"--no-telemetry", "guide", "--json"},
			{"guide", "--no-telemetry", "--json"},
		} {
			var stdout, stderr bytes.Buffer
			code := Execute(ctx, args, nil, &stdout, &stderr, DefaultDependencies())
			if code != protocol.ExitApproved {
				t.Fatalf("args %v exit code = %d, want 0; stderr=%s", args, code, stderr.String())
			}
			var env guideEnvelope
			if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
				t.Fatalf("args %v invalid json: %v", args, err)
			}
		}
	})
}

func TestRepoRootFromDeps(t *testing.T) {
	want := t.TempDir()
	got, err := repoRootFromDeps(&Dependencies{WorkDir: want})
	if err != nil || got != want {
		t.Fatalf("repoRootFromDeps(WorkDir) = (%q, %v), want (%q, nil)", got, err, want)
	}

	cwd, err := repoRootFromDeps(&Dependencies{})
	if err != nil || cwd == "" {
		t.Fatalf("repoRootFromDeps(empty) = (%q, %v), want non-empty cwd", cwd, err)
	}
}

func TestGuideRebuttalAndEscalationGuidance(t *testing.T) {
	ctx := t.Context()
	var stdout, stderr bytes.Buffer
	if code := Execute(ctx, []string{"guide", "--json"}, nil, &stdout, &stderr, DefaultDependencies()); code != protocol.ExitApproved {
		t.Fatalf("guide --json exit = %d stderr=%s", code, stderr.String())
	}
	var env guideEnvelope
	if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
		t.Fatalf("invalid guide JSON: %v", err)
	}
	joined := strings.ToLower(strings.Join(env.WorkflowLoop, "\n"))
	stdout.Reset()
	stderr.Reset()
	if code := Execute(ctx, []string{"guide"}, nil, &stdout, &stderr, DefaultDependencies()); code != protocol.ExitApproved {
		t.Fatalf("guide text exit = %d stderr=%s", code, stderr.String())
	}
	text := stdout.String()
	for name, content := range map[string]string{"json": joined, "text": strings.ToLower(text)} {
		for _, needle := range []string{"rebut", "unchanged adr", "authoritative", "spec", "escalate", "trade-off"} {
			if !strings.Contains(content, needle) {
				t.Errorf("guide %s missing explicit Author Agent rebuttal guidance keyword %q:\n%s", name, needle, content)
			}
		}
	}
	// Ensure the JSON output still exposes workflow_loop (where guidance lives).
	if len(env.WorkflowLoop) == 0 {
		t.Fatal("workflow_loop empty")
	}
}
