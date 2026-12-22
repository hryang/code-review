package config

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hryang/code-review/internal/protocol"
)

func TestDefaultConfig(t *testing.T) {
	cfg := Default()

	if cfg.Version != 1 {
		t.Fatalf("Version = %d, want 1", cfg.Version)
	}
	if cfg.Session.MaxRounds != 12 {
		t.Fatalf("MaxRounds = %d, want 12", cfg.Session.MaxRounds)
	}
	if cfg.Session.HeavyRewriteRatio != 0.40 {
		t.Fatalf("HeavyRewriteRatio = %v, want 0.40", cfg.Session.HeavyRewriteRatio)
	}
	if cfg.Session.MaxUntrackedFileBytes != 1048576 {
		t.Fatalf("MaxUntrackedFileBytes = %d, want 1048576", cfg.Session.MaxUntrackedFileBytes)
	}
	if cfg.Session.RebuttalRejectLimit != 2 {
		t.Fatalf("RebuttalRejectLimit = %d, want 2", cfg.Session.RebuttalRejectLimit)
	}
	if cfg.Session.StalledFixLimit != 3 {
		t.Fatalf("StalledFixLimit = %d, want 3", cfg.Session.StalledFixLimit)
	}
	if cfg.Concurrency != 4 {
		t.Fatalf("Concurrency = %d, want 4", cfg.Concurrency)
	}
	if cfg.LeadReviewer.Runner != "agy" || cfg.LeadReviewer.Timeout.Std() != 120*time.Second {
		t.Fatalf("unexpected LeadReviewer defaults: %+v", cfg.LeadReviewer)
	}
	if !cfg.Telemetry.Enabled || cfg.Telemetry.MaxFileBytes != 20971520 {
		t.Fatalf("unexpected Telemetry defaults: %+v", cfg.Telemetry)
	}

	wantLenses := []string{"spec", "standards", "correctness", "simplification", "verification", "security"}
	if len(cfg.Lenses) != len(wantLenses) {
		t.Fatalf("got %d default lenses, want %d", len(cfg.Lenses), len(wantLenses))
	}
	for _, id := range wantLenses {
		if _, ok := cfg.Lenses[id]; !ok {
			t.Errorf("missing default lens %q", id)
		}
	}
	if cfg.Lenses["security"].Always {
		t.Errorf("security lens should default to always=false")
	}
	if cfg.Lenses["verification"].SandboxMode != protocol.SandboxEphemeralWorktreeExec {
		t.Errorf("verification lens sandbox_mode = %q, want %q",
			cfg.Lenses["verification"].SandboxMode, protocol.SandboxEphemeralWorktreeExec)
	}
}

func TestLoadLayering(t *testing.T) {
	homeDir := t.TempDir()
	repoRoot := t.TempDir()

	writeTestFile(t, filepath.Join(homeDir, ".config", "cr", "config.yaml"), `
session:
  max_rounds: 16
  stalled_fix_limit: 4
lead_reviewer:
  runner: codex
  model: o3
  timeout: 3m
lenses:
  spec:
    source: vendored
    timeout: 60s
telemetry:
  enabled: false
`)

	writeTestFile(t, filepath.Join(repoRoot, ".review", "config.yaml"), `
session:
  max_rounds: 20
concurrency: 2
spec_paths:
  - docs/rfcs/feature.md
lenses:
  spec:
    enabled: false
  native_codex:
    enabled: true
    command: ["codex", "review"]
verification:
  test_cmd: go test -race ./...
  env:
    GOFLAGS: -count=1
  timeout: 45s
`)

	cfg, err := Load(repoRoot, homeDir)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}

	if cfg.Session.MaxRounds != 20 {
		t.Errorf("MaxRounds = %d, want 20 (repo override)", cfg.Session.MaxRounds)
	}
	if cfg.Session.StalledFixLimit != 4 {
		t.Errorf("StalledFixLimit = %d, want 4 (user override)", cfg.Session.StalledFixLimit)
	}
	if cfg.Session.RebuttalRejectLimit != 2 {
		t.Errorf("RebuttalRejectLimit = %d, want 2 (default preserved)", cfg.Session.RebuttalRejectLimit)
	}
	if cfg.Concurrency != 2 {
		t.Errorf("Concurrency = %d, want 2", cfg.Concurrency)
	}
	if cfg.LeadReviewer.Runner != "codex" || cfg.LeadReviewer.Model != "o3" || cfg.LeadReviewer.Timeout.Std() != 3*time.Minute {
		t.Errorf("LeadReviewer mismatch: %+v", cfg.LeadReviewer)
	}
	if cfg.Telemetry.Enabled {
		t.Errorf("Telemetry.Enabled = true, want false from user config")
	}

	// Partial lens patch must preserve unrelated defaults and earlier layer overrides.
	spec := cfg.Lenses["spec"]
	if spec.Enabled {
		t.Errorf("spec.Enabled = true, want false")
	}
	if spec.Source != protocol.LensSourceVendored {
		t.Errorf("spec.Source = %q, want vendored", spec.Source)
	}
	if spec.Timeout.Std() != 60*time.Second {
		t.Errorf("spec.Timeout = %v, want 60s", spec.Timeout.Std())
	}
	if spec.Skill != "code-review" || spec.AxisFocus != "spec" {
		t.Errorf("spec defaults lost during partial merge: %+v", spec)
	}

	native := cfg.Lenses["native_codex"]
	if !native.Enabled || len(native.Command) != 2 || native.Command[0] != "codex" {
		t.Errorf("native_codex lens mismatch: %+v", native)
	}
	if cfg.Verification.TestCmd != "go test -race ./..." || cfg.Verification.Env["GOFLAGS"] != "-count=1" || cfg.Verification.Timeout.Std() != 45*time.Second {
		t.Errorf("Verification mismatch: %+v", cfg.Verification)
	}
}

func TestLoadInvalidYAMLAndDuration(t *testing.T) {
	t.Run("invalid yaml", func(t *testing.T) {
		repoRoot := t.TempDir()
		writeTestFile(t, filepath.Join(repoRoot, ".review", "config.yaml"), "session: [unclosed")
		if _, err := Load(repoRoot, t.TempDir()); err == nil {
			t.Fatalf("expected error for invalid YAML")
		}
	})

	t.Run("invalid duration", func(t *testing.T) {
		repoRoot := t.TempDir()
		writeTestFile(t, filepath.Join(repoRoot, ".review", "config.yaml"), "lead_reviewer:\n  timeout: not-a-duration\n")
		if _, err := Load(repoRoot, t.TempDir()); err == nil {
			t.Fatalf("expected error for invalid duration")
		}
	})

	t.Run("missing files return defaults", func(t *testing.T) {
		cfg, err := Load(t.TempDir(), t.TempDir())
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.Session.MaxRounds != DefaultMaxRounds {
			t.Fatalf("MaxRounds = %d, want %d", cfg.Session.MaxRounds, DefaultMaxRounds)
		}
	})
}

func TestEnsureLocalGitignoreIdempotent(t *testing.T) {
	repoRoot := t.TempDir()

	if err := EnsureLocalGitignore(repoRoot); err != nil {
		t.Fatalf("first EnsureLocalGitignore failed: %v", err)
	}

	path := filepath.Join(repoRoot, ".review", ".gitignore")
	first, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read .review/.gitignore: %v", err)
	}
	for _, entry := range []string{"sessions/", "candidates/", "stats/", "*.lock"} {
		if !strings.Contains(string(first), entry) {
			t.Errorf(".review/.gitignore missing entry %q:\n%s", entry, string(first))
		}
	}

	// Preserve custom user lines without duplicating existing entries.
	custom := "# custom comment\nsessions/\nlocal.tmp"
	writeTestFile(t, path, custom)

	if err = EnsureLocalGitignore(repoRoot); err != nil {
		t.Fatalf("second EnsureLocalGitignore failed: %v", err)
	}
	second, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read updated .review/.gitignore: %v", err)
	}
	if strings.Count(string(second), "sessions/") != 1 {
		t.Errorf("sessions/ duplicated:\n%s", string(second))
	}
	if !strings.Contains(string(second), "# custom comment") || !strings.Contains(string(second), "local.tmp") {
		t.Errorf("custom lines lost:\n%s", string(second))
	}

	if err = EnsureLocalGitignore(repoRoot); err != nil {
		t.Fatalf("third EnsureLocalGitignore failed: %v", err)
	}
	third, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read third .review/.gitignore: %v", err)
	}
	if !bytes.Equal(third, second) {
		t.Errorf("EnsureLocalGitignore is not idempotent:\nfirst:  %q\nsecond: %q", string(second), string(third))
	}
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}
