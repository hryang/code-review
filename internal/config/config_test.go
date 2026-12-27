package config

import (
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
	if cfg.Session.ShardMaxDiffBytes != 65536 || cfg.Session.ShardMaxFiles != 45 || cfg.Session.MaxInputTokens != 0 {
		t.Fatalf("unexpected shard defaults: bytes=%d files=%d max_tokens=%d",
			cfg.Session.ShardMaxDiffBytes, cfg.Session.ShardMaxFiles, cfg.Session.MaxInputTokens)
	}
	if cfg.Concurrency != DefaultConcurrency || DefaultConcurrency != 10 {
		t.Fatalf("Concurrency = %d, want DefaultConcurrency (10)", cfg.Concurrency)
	}
	if cfg.LeadReviewer.Runner != "agy" || cfg.LeadReviewer.Model != DefaultLeadModel || cfg.LeadReviewer.Timeout.Std() != 600*time.Second {
		t.Fatalf("unexpected LeadReviewer defaults: %+v", cfg.LeadReviewer)
	}
	if !cfg.Telemetry.Enabled || cfg.Telemetry.MaxFileBytes != 20971520 {
		t.Fatalf("unexpected Telemetry defaults: %+v", cfg.Telemetry)
	}

	wantLenses := []string{"spec", "standards", "architecture", "correctness", "simplification", "verification", "security"}
	if len(cfg.Lenses) != len(wantLenses) {
		t.Fatalf("got %d default lenses, want %d", len(cfg.Lenses), len(wantLenses))
	}
	for _, id := range wantLenses {
		l, ok := cfg.Lenses[id]
		if !ok {
			t.Errorf("missing default lens %q", id)
			continue
		}
		wantModel := DefaultLensModelForID(id)
		wantTimeout := 300 * time.Second
		if id == "architecture" {
			wantModel = "gemini-4-carbon-high"
			wantTimeout = 600 * time.Second
		}
		if l.Runner != "agy" || l.Model != wantModel {
			t.Errorf("default lens %q runner/model = %q/%q, want agy/%q", id, l.Runner, l.Model, wantModel)
		}
		if l.Timeout.Std() != wantTimeout {
			t.Errorf("default lens %q timeout = %s, want %s", id, l.Timeout.Std(), wantTimeout)
		}
		if l.Skill != "" {
			t.Errorf("default lens %q Skill = %q, want empty (vendored default)", id, l.Skill)
		}
	}
	if cfg.Lenses["spec"].AxisFocus != "spec" || cfg.Lenses["standards"].AxisFocus != "standards" {
		t.Errorf("expected spec/standards axis_focus preserved, got spec=%q standards=%q",
			cfg.Lenses["spec"].AxisFocus, cfg.Lenses["standards"].AxisFocus)
	}
	if cfg.Lenses["security"].Always {
		t.Errorf("security lens should default to always=false")
	}
	if cfg.Lenses["architecture"].Always {
		t.Errorf("architecture lens should default to always=false")
	}
	if cfg.Lenses["verification"].SandboxMode != protocol.SandboxEphemeralWorktreeExec {
		t.Errorf("verification lens sandbox_mode = %q, want %q",
			cfg.Lenses["verification"].SandboxMode, protocol.SandboxEphemeralWorktreeExec)
	}
}

func TestLoadPrecedence(t *testing.T) {
	crHome := t.TempDir()
	envCfg := filepath.Join(t.TempDir(), "env-cr.yaml")
	explicitCfg := filepath.Join(t.TempDir(), "explicit-cr.yaml")

	writeTestFile(t, filepath.Join(crHome, "config.yaml"), `
session:
  max_rounds: 16
  stalled_fix_limit: 4
lead_reviewer:
  runner: codex
  model: o3
  timeout: 3m
lenses:
  spec:
    timeout: 60s
telemetry:
  enabled: false
`)

	writeTestFile(t, envCfg, `
session:
  max_rounds: 18
concurrency: 3
`)

	writeTestFile(t, explicitCfg, `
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

	t.Setenv("CR_CONFIG", "")
	cfg, err := Load(LoadOptions{CRHome: crHome})
	if err != nil {
		t.Fatalf("Load from CR_HOME failed: %v", err)
	}
	if cfg.Session.MaxRounds != 16 || cfg.Session.StalledFixLimit != 4 || cfg.Concurrency != DefaultConcurrency {
		t.Fatalf("CR_HOME config mismatch: %+v", cfg)
	}
	if cfg.LeadReviewer.Runner != "codex" || cfg.LeadReviewer.Model != "o3" || cfg.LeadReviewer.Timeout.Std() != 3*time.Minute {
		t.Errorf("LeadReviewer mismatch: %+v", cfg.LeadReviewer)
	}
	if cfg.Telemetry.Enabled {
		t.Errorf("Telemetry.Enabled = true, want false from CR_HOME config")
	}

	t.Setenv("CR_CONFIG", envCfg)
	cfg, err = Load(LoadOptions{CRHome: crHome})
	if err != nil {
		t.Fatalf("Load from CR_CONFIG failed: %v", err)
	}
	if cfg.Session.MaxRounds != 18 || cfg.Concurrency != 3 {
		t.Fatalf("CR_CONFIG mismatch: max_rounds=%d concurrency=%d", cfg.Session.MaxRounds, cfg.Concurrency)
	}

	// Explicit ConfigPath overrides CR_CONFIG and CR_HOME.
	cfg, err = Load(LoadOptions{CRHome: crHome, ConfigPath: explicitCfg})
	if err != nil {
		t.Fatalf("Load from explicit ConfigPath failed: %v", err)
	}
	if cfg.Session.MaxRounds != 20 || cfg.Concurrency != 2 {
		t.Errorf("explicit ConfigPath mismatch: max_rounds=%d concurrency=%d", cfg.Session.MaxRounds, cfg.Concurrency)
	}
	if cfg.Session.RebuttalRejectLimit != 2 {
		t.Errorf("default RebuttalRejectLimit lost: %d", cfg.Session.RebuttalRejectLimit)
	}
	spec := cfg.Lenses["spec"]
	if spec.Enabled || spec.Skill != "" || spec.AxisFocus != "spec" {
		t.Errorf("spec partial merge mismatch: %+v", spec)
	}
	native := cfg.Lenses["native_codex"]
	if !native.Enabled || len(native.Command) != 2 || native.Command[0] != "codex" {
		t.Errorf("native_codex lens mismatch: %+v", native)
	}
	if cfg.Verification.TestCmd != "go test -race ./..." || cfg.Verification.Env["GOFLAGS"] != "-count=1" || cfg.Verification.Timeout.Std() != 45*time.Second {
		t.Errorf("Verification mismatch: %+v", cfg.Verification)
	}
}

func TestLoadInvalidYAMLDurationAndMissingExplicit(t *testing.T) {
	t.Run("invalid yaml", func(t *testing.T) {
		crHome := t.TempDir()
		writeTestFile(t, filepath.Join(crHome, "config.yaml"), "session: [unclosed")
		if _, err := Load(LoadOptions{CRHome: crHome}); err == nil {
			t.Fatalf("expected error for invalid YAML")
		}
	})

	t.Run("invalid duration", func(t *testing.T) {
		crHome := t.TempDir()
		writeTestFile(t, filepath.Join(crHome, "config.yaml"), "lead_reviewer:\n  timeout: not-a-duration\n")
		if _, err := Load(LoadOptions{CRHome: crHome}); err == nil {
			t.Fatalf("expected error for invalid duration")
		}
	})

	t.Run("missing CR_HOME config returns defaults", func(t *testing.T) {
		t.Setenv("CR_CONFIG", "")
		cfg, err := Load(LoadOptions{CRHome: t.TempDir()})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.Session.MaxRounds != DefaultMaxRounds {
			t.Fatalf("MaxRounds = %d, want %d", cfg.Session.MaxRounds, DefaultMaxRounds)
		}
	})

	t.Run("missing explicit ConfigPath returns error", func(t *testing.T) {
		if _, err := Load(LoadOptions{CRHome: t.TempDir(), ConfigPath: filepath.Join(t.TempDir(), "missing.yaml")}); err == nil {
			t.Fatalf("expected error for missing explicit ConfigPath")
		}
	})

	t.Run("missing CR_CONFIG returns error", func(t *testing.T) {
		t.Setenv("CR_CONFIG", filepath.Join(t.TempDir(), "missing-env.yaml"))
		if _, err := Load(LoadOptions{CRHome: t.TempDir()}); err == nil {
			t.Fatalf("expected error for missing CR_CONFIG")
		}
	})
}

func TestConfigValidate(t *testing.T) {
	t.Run("default config is valid", func(t *testing.T) {
		cfg := Default()
		if errs := cfg.Validate(); len(errs) != 0 {
			t.Fatalf("expected 0 errors for Default(), got %v", errs)
		}
	})

	t.Run("nil receiver returns error", func(t *testing.T) {
		var cfg *Config
		errs := cfg.Validate()
		if len(errs) != 1 || errs[0] != "config must not be nil" {
			t.Fatalf("expected nil config error, got %v", errs)
		}
	})

	t.Run("reports invalid top-level session and lens fields", func(t *testing.T) {
		cfg := Default()
		cfg.Version = 999
		cfg.Concurrency = 0
		cfg.Session.MaxRounds = 0
		cfg.Session.HeavyRewriteRatio = 1.5
		cfg.Session.MaxUntrackedFileBytes = 0
		cfg.Session.RebuttalRejectLimit = 0
		cfg.Session.StalledFixLimit = 0
		cfg.Session.ShardMaxDiffBytes = 0
		cfg.Session.ShardMaxFiles = -1
		cfg.Session.MaxInputTokens = -1
		cfg.LeadReviewer.Runner = "  "
		cfg.LeadReviewer.Timeout = 0
		cfg.Verification.Timeout = 0
		cfg.Telemetry.MaxFileBytes = 0
		cfg.Lenses = map[string]LensConfig{
			"broken": {
				Enabled:     true,
				Command:     []string{""},
				SandboxMode: protocol.SandboxMode("invalid"),
				Timeout:     0,
			},
			"no-runner": {
				Enabled:     true,
				SandboxMode: protocol.SandboxRepoReadOnly,
				Timeout:     Duration(DefaultLensTimeout),
			},
		}

		errs := cfg.Validate()
		wantSubs := []string{
			"version must be",
			"session.max_rounds must be > 0",
			"session.heavy_rewrite_ratio must be in (0, 1]",
			"session.max_untracked_file_bytes must be > 0",
			"session.rebuttal_reject_limit must be > 0",
			"session.stalled_fix_limit must be > 0",
			"session.shard_max_diff_bytes must be > 0",
			"session.shard_max_files must be > 0",
			"session.max_input_tokens must be >= 0",
			"concurrency must be > 0",
			"lead_reviewer.runner must not be empty",
			"lead_reviewer.timeout must be > 0",
			"verification.timeout must be > 0",
			"telemetry.max_file_bytes must be > 0",
			"lenses.broken.command[0] must not be empty",
			"lenses.broken.sandbox_mode invalid",
			"lenses.broken.timeout must be > 0",
			"lenses.no-runner.runner must not be empty",
		}
		if len(errs) != len(wantSubs) {
			t.Fatalf("got %d errors %v, want %d", len(errs), errs, len(wantSubs))
		}
		for i, want := range wantSubs {
			if !strings.Contains(errs[i], want) {
				t.Errorf("errs[%d] = %q, want substring %q", i, errs[i], want)
			}
		}
	})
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

func TestKeepRunnerSessionsDefaultAndOverride(t *testing.T) {
	def := Default()
	if def.Session.KeepRunnerSessions {
		t.Fatal("expected Session.KeepRunnerSessions default false")
	}
	crHome := t.TempDir()
	writeTestFile(t, filepath.Join(crHome, "config.yaml"), "session:\n  keep_runner_sessions: true\n")
	loaded, err := Load(LoadOptions{CRHome: crHome})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !loaded.Session.KeepRunnerSessions {
		t.Fatal("expected Session.KeepRunnerSessions true when overridden in config.yaml")
	}
}

func TestSessionRetentionConfigDefaultsOverridesAndValidation(t *testing.T) {
	t.Setenv("CR_CONFIG", "")

	def := Default()
	if def.Session.MaxKeptSessions != 20 {
		t.Fatalf("MaxKeptSessions = %d, want 20", def.Session.MaxKeptSessions)
	}
	if def.Session.MaxSessionsBytes != 64*1024*1024 {
		t.Fatalf("MaxSessionsBytes = %d, want %d", def.Session.MaxSessionsBytes, int64(64*1024*1024))
	}
	if def.Session.OrphanWorktreeGrace.Std() != 168*time.Hour {
		t.Fatalf("OrphanWorktreeGrace = %s, want 168h0m0s", def.Session.OrphanWorktreeGrace.Std())
	}

	crHome := t.TempDir()
	writeTestFile(t, filepath.Join(crHome, "config.yaml"), `
session:
  max_kept_sessions: 0
  max_sessions_bytes: 0
  orphan_worktree_grace: 0s
`)
	loaded, err := Load(LoadOptions{CRHome: crHome})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if loaded.Session.MaxKeptSessions != 0 {
		t.Errorf("MaxKeptSessions = %d, want 0", loaded.Session.MaxKeptSessions)
	}
	if loaded.Session.MaxSessionsBytes != 0 {
		t.Errorf("MaxSessionsBytes = %d, want 0", loaded.Session.MaxSessionsBytes)
	}
	if loaded.Session.OrphanWorktreeGrace.Std() != 0 {
		t.Errorf("OrphanWorktreeGrace = %s, want 0s", loaded.Session.OrphanWorktreeGrace.Std())
	}
	if loaded.Session.KeepRunnerSessions {
		t.Errorf("KeepRunnerSessions changed unexpectedly to true")
	}
	if errs := loaded.Validate(); len(errs) != 0 {
		t.Fatalf("expected 0 validation errors for explicit zero overrides, got %v", errs)
	}

	keepTrueHome := t.TempDir()
	writeTestFile(t, filepath.Join(keepTrueHome, "config.yaml"), `
session:
  keep_runner_sessions: true
  max_kept_sessions: 0
  max_sessions_bytes: 0
  orphan_worktree_grace: 0s
`)
	loadedKeep, err := Load(LoadOptions{CRHome: keepTrueHome})
	if err != nil {
		t.Fatalf("Load keepTrueHome: %v", err)
	}
	if !loadedKeep.Session.KeepRunnerSessions {
		t.Errorf("KeepRunnerSessions = false, want true preserved")
	}
	if loadedKeep.Session.MaxKeptSessions != 0 || loadedKeep.Session.MaxSessionsBytes != 0 || loadedKeep.Session.OrphanWorktreeGrace.Std() != 0 {
		t.Errorf("expected zero retention overrides with keep_runner_sessions=true, got %+v", loadedKeep.Session)
	}

	bad := Default()
	bad.Session.MaxKeptSessions = -1
	bad.Session.MaxSessionsBytes = -10
	bad.Session.OrphanWorktreeGrace = Duration(-time.Minute)
	errs := bad.Validate()
	wantSubs := []string{
		"session.max_kept_sessions must be >= 0, got -1",
		"session.max_sessions_bytes must be >= 0, got -10",
		"session.orphan_worktree_grace must be >= 0s, got -1m0s",
	}
	if len(errs) != len(wantSubs) {
		t.Fatalf("got %d validation errors %v, want %d", len(errs), errs, len(wantSubs))
	}
	for i, want := range wantSubs {
		if !strings.Contains(errs[i], want) {
			t.Errorf("errs[%d] = %q, want substring %q", i, errs[i], want)
		}
	}
}

func TestRunnerAwareModelDefaultsAndOverrides(t *testing.T) {
	t.Setenv("CR_CONFIG", "")

	tests := []struct {
		name      string
		yaml      string
		checkFunc func(t *testing.T, cfg Config)
	}{
		{
			name: "lead switched to codex without model clears agy default",
			yaml: "lead_reviewer:\n  runner: codex\n",
			checkFunc: func(t *testing.T, cfg Config) {
				t.Helper()
				if cfg.LeadReviewer.Runner != "codex" || cfg.LeadReviewer.Model != "" {
					t.Fatalf("LeadReviewer = %+v, want codex with empty model", cfg.LeadReviewer)
				}
			},
		},
		{
			name: "lead explicit empty model on agy is respected",
			yaml: "lead_reviewer:\n  model: \"\"\n",
			checkFunc: func(t *testing.T, cfg Config) {
				t.Helper()
				if cfg.LeadReviewer.Runner != "agy" || cfg.LeadReviewer.Model != "" {
					t.Fatalf("LeadReviewer = %+v, want agy with empty model", cfg.LeadReviewer)
				}
			},
		},
		{
			name: "lens switched to codex without model clears agy default",
			yaml: "lenses:\n  spec:\n    runner: codex\n",
			checkFunc: func(t *testing.T, cfg Config) {
				t.Helper()
				spec := cfg.Lenses["spec"]
				if spec.Runner != "codex" || spec.Model != "" {
					t.Fatalf("spec = %+v, want codex with empty model", spec)
				}
			},
		},
		{
			name: "architecture lens switched to codex without model clears carbon default",
			yaml: "lenses:\n  architecture:\n    runner: codex\n",
			checkFunc: func(t *testing.T, cfg Config) {
				t.Helper()
				arch := cfg.Lenses["architecture"]
				if arch.Runner != "codex" || arch.Model != "" {
					t.Fatalf("architecture = %+v, want codex with empty model", arch)
				}
			},
		},
		{
			name: "lens switched to native command without model clears agy default",
			yaml: "lenses:\n  spec:\n    command: [\"codex\", \"review\"]\n",
			checkFunc: func(t *testing.T, cfg Config) {
				t.Helper()
				spec := cfg.Lenses["spec"]
				if spec.Model != "" {
					t.Fatalf("spec.Model = %q, want empty for native command", spec.Model)
				}
			},
		},
		{
			name: "lens explicit empty model on agy is respected",
			yaml: "lenses:\n  spec:\n    model: \"\"\n",
			checkFunc: func(t *testing.T, cfg Config) {
				t.Helper()
				spec := cfg.Lenses["spec"]
				if spec.Runner != "agy" || spec.Model != "" {
					t.Fatalf("spec = %+v, want agy with empty model", spec)
				}
			},
		},
		{
			name: "custom agy and codex lenses get runner-aware defaults",
			yaml: "lenses:\n  custom_agy:\n    runner: agy\n    skill: custom\n  custom_codex:\n    runner: codex\n    skill: custom\n",
			checkFunc: func(t *testing.T, cfg Config) {
				t.Helper()
				if got := cfg.Lenses["custom_agy"].Model; got != DefaultLensModel {
					t.Fatalf("custom_agy.Model = %q, want %q", got, DefaultLensModel)
				}
				if got := cfg.Lenses["custom_codex"].Model; got != "" {
					t.Fatalf("custom_codex.Model = %q, want empty", got)
				}
			},
		},
		{
			name: "command plus runner agy without model keeps model empty",
			yaml: "lenses:\n  custom_cmd:\n    runner: agy\n    command: [\"custom-cli\", \"-p\"]\n",
			checkFunc: func(t *testing.T, cfg Config) {
				t.Helper()
				if got := cfg.Lenses["custom_cmd"].Model; got != "" {
					t.Fatalf("custom_cmd.Model = %q, want empty", got)
				}
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			crHome := t.TempDir()
			writeTestFile(t, filepath.Join(crHome, "config.yaml"), tc.yaml)
			cfg, err := Load(LoadOptions{CRHome: crHome})
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			tc.checkFunc(t, cfg)
		})
	}

	t.Run("same-runner patch without model preserves custom agy model", func(t *testing.T) {
		sameRunner := DefaultRunner
		got := ReconcileRunnerModel(ModelPatchInput{
			PrevRunner: DefaultRunner,
			PrevModel:  "gemini-helium-xhigh",
			NewRunner:  &sameRunner,
			DefaultFor: DefaultLensModel,
		})
		if got != "gemini-helium-xhigh" {
			t.Fatalf("ReconcileRunnerModel() = %q, want gemini-helium-xhigh", got)
		}
	})
}

func TestCanonicalRunnerNameAndQoderModelReconciliation(t *testing.T) {
	t.Setenv("CR_CONFIG", "")

	canonCases := []struct {
		in   string
		want string
	}{
		{in: "qoder", want: RunnerQoder},
		{in: "  QODER  ", want: RunnerQoder},
		{in: "qodercli", want: RunnerQoder},
		{in: " QoderCLI ", want: RunnerQoder},
		{in: " AGY ", want: "agy"},
		{in: "Codex", want: "codex"},
	}
	for _, tc := range canonCases {
		if got := CanonicalRunnerName(tc.in); got != tc.want {
			t.Errorf("CanonicalRunnerName(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	if got := DefaultModelForRunner("qoder", DefaultLeadModel, false); got != "" {
		t.Errorf("DefaultModelForRunner(qoder) = %q, want empty", got)
	}
	if got := DefaultModelForRunner("qodercli", DefaultLensModel, false); got != "" {
		t.Errorf("DefaultModelForRunner(qodercli) = %q, want empty", got)
	}
	if got := DefaultModelForRunner("  AGY ", DefaultLeadModel, false); got != DefaultLeadModel {
		t.Errorf("DefaultModelForRunner(AGY) = %q, want %q", got, DefaultLeadModel)
	}

	aliasCLI := RunnerQoderCLI
	if got := ReconcileRunnerModel(ModelPatchInput{
		PrevRunner: RunnerQoder,
		PrevModel:  "qoder-pro",
		NewRunner:  &aliasCLI,
		DefaultFor: DefaultLeadModel,
	}); got != "qoder-pro" {
		t.Errorf("qoder -> qodercli dropped explicit model: got %q", got)
	}

	aliasCanonical := RunnerQoder
	if got := ReconcileRunnerModel(ModelPatchInput{
		PrevRunner: RunnerQoderCLI,
		PrevModel:  "qoder-fast",
		NewRunner:  &aliasCanonical,
		DefaultFor: DefaultLensModel,
	}); got != "qoder-fast" {
		t.Errorf("qodercli -> qoder dropped explicit model: got %q", got)
	}

	crHome := t.TempDir()
	writeTestFile(t, filepath.Join(crHome, "config.yaml"), `
lead_reviewer:
  runner: qoder
lenses:
  spec:
    runner: qodercli
  architecture:
    runner: qoder
  security:
    runner: qoder
    model: qoder-security-v1
`)
	cfg, err := Load(LoadOptions{CRHome: crHome})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.LeadReviewer.Runner != RunnerQoder || cfg.LeadReviewer.Model != "" {
		t.Errorf("LeadReviewer = %+v, want qoder with cleared model", cfg.LeadReviewer)
	}
	if got := cfg.Lenses["spec"].Model; got != "" {
		t.Errorf("spec.Model = %q, want empty", got)
	}
	if got := cfg.Lenses["architecture"].Model; got != "" {
		t.Errorf("architecture.Model = %q, want empty", got)
	}
	if got := cfg.Lenses["security"].Model; got != "qoder-security-v1" {
		t.Errorf("security.Model = %q, want qoder-security-v1", got)
	}
}
