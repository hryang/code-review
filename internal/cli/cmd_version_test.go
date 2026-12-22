package cli

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/hryang/code-review/internal/protocol"
)

func TestRunVersionTextAndJSON(t *testing.T) {
	origVersion, origCommit, origBuildDate := Version, Commit, BuildDate
	t.Cleanup(func() {
		Version = origVersion
		Commit = origCommit
		BuildDate = origBuildDate
	})

	Version = "1.2.3"
	Commit = "abc1234"
	BuildDate = "2026-12-22T00:00:00Z"

	ctx := t.Context()

	t.Run("text output", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := runVersion(ctx, nil, nil, &stdout, &stderr, nil)
		if code != protocol.ExitApproved {
			t.Fatalf("exit code = %d, want %d; stderr=%s", code, protocol.ExitApproved, stderr.String())
		}
		if stderr.Len() != 0 {
			t.Fatalf("expected empty stderr, got %q", stderr.String())
		}
		want := "cr 1.2.3 (schema v1)\n"
		if stdout.String() != want {
			t.Fatalf("stdout = %q, want %q", stdout.String(), want)
		}
	})

	t.Run("json output schema and ldflags values", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := runVersion(ctx, []string{"--json"}, nil, &stdout, &stderr, nil)
		if code != protocol.ExitApproved {
			t.Fatalf("exit code = %d, want %d; stderr=%s", code, protocol.ExitApproved, stderr.String())
		}
		if stderr.Len() != 0 {
			t.Fatalf("expected empty stderr, got %q", stderr.String())
		}

		var raw map[string]any
		if err := json.Unmarshal(stdout.Bytes(), &raw); err != nil {
			t.Fatalf("invalid json: %v\nraw=%s", err, stdout.String())
		}
		wantKeys := []string{"schema_version", "version", "commit", "build_date"}
		if len(raw) != len(wantKeys) {
			t.Fatalf("json keys = %v, want exactly %v", raw, wantKeys)
		}
		for _, k := range wantKeys {
			if _, ok := raw[k]; !ok {
				t.Errorf("missing key %q in %s", k, stdout.String())
			}
		}

		var env versionEnvelope
		if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
			t.Fatalf("unmarshal versionEnvelope: %v", err)
		}
		if env.SchemaVersion != protocol.SchemaVersion {
			t.Errorf("schema_version = %d, want %d", env.SchemaVersion, protocol.SchemaVersion)
		}
		if env.Version != "1.2.3" {
			t.Errorf("version = %q, want %q", env.Version, "1.2.3")
		}
		if env.Commit != "abc1234" {
			t.Errorf("commit = %q, want %q", env.Commit, "abc1234")
		}
		if env.BuildDate != "2026-12-22T00:00:00Z" {
			t.Errorf("build_date = %q, want %q", env.BuildDate, "2026-12-22T00:00:00Z")
		}
	})

	t.Run("help flags", func(t *testing.T) {
		for _, flagArg := range []string{"-h", "--help"} {
			var stdout, stderr bytes.Buffer
			code := runVersion(ctx, []string{flagArg}, nil, &stdout, &stderr, nil)
			if code != protocol.ExitApproved {
				t.Fatalf("runVersion(%s) exit code = %d, want 0; stderr=%s", flagArg, code, stderr.String())
			}
			if !strings.Contains(stdout.String(), "cr version") {
				t.Errorf("runVersion(%s) help = %q, missing usage", flagArg, stdout.String())
			}
			if stderr.Len() != 0 {
				t.Errorf("runVersion(%s) unexpected stderr = %q", flagArg, stderr.String())
			}
		}
	})

	t.Run("invalid flag and unexpected arg", func(t *testing.T) {
		cases := [][]string{
			{"--bogus"},
			{"extra"},
		}
		for _, args := range cases {
			var stdout, stderr bytes.Buffer
			code := runVersion(ctx, args, nil, &stdout, &stderr, nil)
			if code != protocol.ExitRuntimeError {
				t.Fatalf("runVersion(%v) exit code = %d, want %d", args, code, protocol.ExitRuntimeError)
			}
			if stdout.Len() != 0 {
				t.Errorf("runVersion(%v) expected empty stdout, got %q", args, stdout.String())
			}
			if stderr.Len() == 0 {
				t.Errorf("runVersion(%v) expected error on stderr", args)
			}
		}
	})
}
