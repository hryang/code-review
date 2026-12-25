package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hryang/code-review/internal/lens"
	"github.com/hryang/code-review/internal/protocol"
)

func TestLensListJSONAndText(t *testing.T) {
	ctx := t.Context()

	t.Run("vendored defaults", func(t *testing.T) {
		repoRoot := t.TempDir()
		homeDir := t.TempDir()
		deps := Dependencies{WorkDir: repoRoot, HomeDir: homeDir, CRHome: t.TempDir()}

		var stdout, stderr bytes.Buffer
		code := Execute(ctx, []string{"lens", "list", "--json"}, nil, &stdout, &stderr, deps)
		if code != protocol.ExitApproved {
			t.Fatalf("exit code = %d, want 0; stderr=%s", code, stderr.String())
		}
		if stderr.Len() != 0 {
			t.Fatalf("expected empty stderr, got %q", stderr.String())
		}

		var env protocol.LensListEnvelope
		if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
			t.Fatalf("invalid json: %v\nraw: %s", err, stdout.String())
		}
		if env.SchemaVersion != protocol.SchemaVersion {
			t.Errorf("schema_version = %d, want %d", env.SchemaVersion, protocol.SchemaVersion)
		}
		if len(env.Lenses) != 7 {
			t.Fatalf("len(lenses) = %d, want 7", len(env.Lenses))
		}
		for _, item := range env.Lenses {
			if item.ResolvedSource != protocol.LensResolvedVendored {
				t.Errorf("lens %q source = %q, want vendored", item.ID, item.ResolvedSource)
			}
			wantModel := "gemini-helium-high"
			if item.ID == "architecture" {
				wantModel = "gemini-4-carbon-high"
			}
			if item.Runner != "agy" || item.Model != wantModel {
				t.Errorf("lens %q runner/model = %q/%q, want agy/%q", item.ID, item.Runner, item.Model, wantModel)
			}
			if len(item.CompatibilityWarnings) != 0 {
				t.Errorf("lens %q unexpected warnings: %+v", item.ID, item.CompatibilityWarnings)
			}
		}
	})

	t.Run("external compatibility warnings in json and text", func(t *testing.T) {
		repoRoot := t.TempDir()
		homeDir := t.TempDir()

		skillPath := filepath.Join(homeDir, ".agents", "skills", "review", "SKILL.md")
		if err := os.MkdirAll(filepath.Dir(skillPath), 0o750); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		content := "---\nname: review\n---\nRun bin/gstack-diff-scope, AskUserQuestion, AUTO-FIX, and spawn parallel sub-agents.\n"
		if err := os.WriteFile(skillPath, []byte(content), 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}

		crHome := t.TempDir()
		cfgPath := filepath.Join(crHome, "config.yaml")
		if err := os.MkdirAll(filepath.Dir(cfgPath), 0o700); err != nil {
			t.Fatalf("mkdir config dir: %v", err)
		}
		if err := os.WriteFile(cfgPath, []byte("lenses:\n  correctness:\n    skill: review\n"), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}

		deps := Dependencies{WorkDir: repoRoot, HomeDir: homeDir, CRHome: crHome}

		var jsonOut, jsonErr bytes.Buffer
		code := Execute(ctx, []string{"lens", "list", "--json"}, nil, &jsonOut, &jsonErr, deps)
		if code != protocol.ExitApproved {
			t.Fatalf("exit code = %d, want 0; stderr=%s", code, jsonErr.String())
		}

		var env protocol.LensListEnvelope
		if err := json.Unmarshal(jsonOut.Bytes(), &env); err != nil {
			t.Fatalf("invalid json: %v\nraw: %s", err, jsonOut.String())
		}

		var corr *protocol.LensListItem
		for i := range env.Lenses {
			if env.Lenses[i].ID == "correctness" {
				corr = &env.Lenses[i]
				break
			}
		}
		if corr == nil {
			t.Fatalf("missing correctness lens in envelope")
		}
		if corr.ResolvedSource != protocol.LensResolvedExternal {
			t.Errorf("correctness source = %q, want external", corr.ResolvedSource)
		}

		gotCodes := make(map[string]bool, len(corr.CompatibilityWarnings))
		for _, w := range corr.CompatibilityWarnings {
			gotCodes[w.Code] = true
		}
		for _, wantCode := range []string{
			lens.CompatHardcodedScriptCall,
			lens.CompatInteractivePromptTool,
			lens.CompatInPlaceFileEdit,
			lens.CompatNestedSubagentSpawn,
		} {
			if !gotCodes[wantCode] {
				t.Errorf("missing compatibility warning %q in %+v", wantCode, corr.CompatibilityWarnings)
			}
		}

		// Text output shows table + warnings + vendored hint.
		var textOut, textErr bytes.Buffer
		code = Execute(ctx, []string{"lens", "list"}, nil, &textOut, &textErr, deps)
		if code != protocol.ExitApproved {
			t.Fatalf("text exit code = %d, want 0; stderr=%s", code, textErr.String())
		}
		text := textOut.String()
		for _, needle := range []string{"ID", "SOURCE", "correctness", "external", "Compatibility Warnings", "remove \"skill:\""} {
			if !strings.Contains(text, needle) {
				t.Errorf("text output missing %q:\n%s", needle, text)
			}
		}
	})

	t.Run("missing configured skill returns exit 1", func(t *testing.T) {
		repoRoot := t.TempDir()
		homeDir := t.TempDir()
		crHome := t.TempDir()
		cfgPath := filepath.Join(crHome, "config.yaml")
		if err := os.MkdirAll(filepath.Dir(cfgPath), 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(cfgPath, []byte("lenses:\n  correctness:\n    skill: missing-review\n"), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}

		deps := Dependencies{WorkDir: repoRoot, HomeDir: homeDir, CRHome: crHome}
		var stdout, stderr bytes.Buffer
		code := Execute(ctx, []string{"lens", "list", "--json"}, nil, &stdout, &stderr, deps)
		if code != protocol.ExitRuntimeError {
			t.Fatalf("exit code = %d, want %d; stdout=%s stderr=%s", code, protocol.ExitRuntimeError, stdout.String(), stderr.String())
		}
		if !strings.Contains(stderr.String(), "missing-review") {
			t.Errorf("expected missing skill error message, got %q", stderr.String())
		}
	})

	t.Run("help and error cases", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		if code := Execute(ctx, []string{"lens", "--help"}, nil, &stdout, &stderr, DefaultDependencies()); code != protocol.ExitApproved {
			t.Fatalf("lens --help exit code = %d, want 0", code)
		}
		if !strings.Contains(stdout.String(), "cr lens list") {
			t.Errorf("unexpected help output: %s", stdout.String())
		}

		stderr.Reset()
		if code := Execute(ctx, []string{"lens"}, nil, &stdout, &stderr, DefaultDependencies()); code != protocol.ExitRuntimeError {
			t.Fatalf("lens (no subcmd) exit code = %d, want 1", code)
		}
		stderr.Reset()
		if code := Execute(ctx, []string{"lens", "bogus"}, nil, &stdout, &stderr, DefaultDependencies()); code != protocol.ExitRuntimeError {
			t.Fatalf("lens bogus exit code = %d, want 1", code)
		}
	})
}
