package runner

import (
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/hryang/code-review/internal/protocol"
)

func TestClaudeRunnerMaxTurnsAndDisableToolsArgs(t *testing.T) {
	t.Run("max turns appends flag and zero omits it", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			maxTurns  int
			wantValue string
		}{
			{name: "positive", maxTurns: 4, wantValue: "4"},
			{name: "zero", maxTurns: 0, wantValue: ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				fake := newFakeCLI(t)
				capturePath := filepath.Join(t.TempDir(), "capture.json")
				t.Setenv("GO_WANT_HELPER_PROCESS", "1")
				t.Setenv("CR_HELPER_CAPTURE", capturePath)
				t.Setenv("CR_HELPER_STDOUT", `{"type":"result","is_error":false,"result":"ok"}`)

				r := NewClaudeRunner(fake)
				if _, err := r.Run(t.Context(), protocol.RunRequest{
					WorkDir:     t.TempDir(),
					SandboxMode: protocol.SandboxRepoReadOnly,
					Prompt:      "check",
					MaxTurns:    tc.maxTurns,
					Timeout:     10 * time.Second,
				}); err != nil {
					t.Fatalf("ClaudeRunner.Run: %v", err)
				}
				args := readCapture(t, capturePath).Args
				if tc.wantValue == "" {
					if slices.Contains(args, "--max-turns") {
						t.Fatalf("max_turns=0 must omit --max-turns: %v", args)
					}
					return
				}
				if !hasArgPair(args, "--max-turns", tc.wantValue) {
					t.Fatalf("missing --max-turns %s in args: %v", tc.wantValue, args)
				}
			})
		}
	})

	t.Run("disable tools sets empty tool list", func(t *testing.T) {
		fake := newFakeCLI(t)
		capturePath := filepath.Join(t.TempDir(), "capture.json")
		t.Setenv("GO_WANT_HELPER_PROCESS", "1")
		t.Setenv("CR_HELPER_CAPTURE", capturePath)
		t.Setenv("CR_HELPER_STDOUT", `{"type":"result","is_error":false,"result":"ok"}`)

		r := NewClaudeRunner(fake)
		if _, err := r.Run(t.Context(), protocol.RunRequest{
			WorkDir:      t.TempDir(),
			SandboxMode:  protocol.SandboxRepoReadOnly,
			Prompt:       "check",
			MaxTurns:     1,
			DisableTools: true,
			Timeout:      10 * time.Second,
		}); err != nil {
			t.Fatalf("ClaudeRunner.Run: %v", err)
		}
		args := readCapture(t, capturePath).Args
		if !hasArgPair(args, "--tools", "") {
			t.Fatalf("disable tools must pass --tools \"\": %v", args)
		}
		if slices.Contains(args, "--allowed-tools") || !slices.Contains(args, "--disallowed-tools") {
			t.Fatalf("disable tools must keep explicit disallowed-tools and omit allowed-tools: %v", args)
		}
	})
}

func TestClaudeRunnerClassifiesErrorMaxTurns(t *testing.T) {
	fake := newFakeCLI(t)
	t.Setenv("GO_WANT_HELPER_PROCESS", "1")
	t.Setenv("CR_HELPER_STDOUT", `{"type":"result","is_error":true,"subtype":"error_max_turns","result":"","num_turns":4,"usage":{"input_tokens":120,"output_tokens":15}}`)
	t.Setenv("CR_HELPER_EXIT", "1")

	r := NewClaudeRunner(fake)
	res, err := r.Run(t.Context(), protocol.RunRequest{
		WorkDir:     t.TempDir(),
		SandboxMode: protocol.SandboxRepoReadOnly,
		Prompt:      "check",
		MaxTurns:    4,
		Timeout:     10 * time.Second,
	})
	if err == nil {
		t.Fatal("expected error_max_turns to return an error")
	}
	if !errors.Is(err, ErrMaxTurns) {
		t.Fatalf("error = %v, want errors.Is ErrMaxTurns", err)
	}
	if errors.Is(err, ErrTimeout) {
		t.Fatalf("error = %v, must not be classified as timeout", err)
	}
	if errors.Is(err, ErrNonZeroExit) {
		t.Fatalf("error = %v, must not be classified as a generic non-zero exit", err)
	}
	if res.Tokens.InputTokens != 120 || res.Tokens.NumTurns != 4 {
		t.Fatalf("tokens=%+v, want input=120 turns=4 preserved on max_turns error", res.Tokens)
	}
}
