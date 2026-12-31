// Package config loads layered cr configuration from --config, CR_CONFIG, or CR_HOME.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/hryang/code-review/internal/pricing"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/runner"
)

const (
	// DefaultMaxRounds is the default high-watermark round cap before Escalation.
	DefaultMaxRounds = 12
	// DefaultHeavyRewriteRatio triggers a final full-diff verification pass when exceeded.
	DefaultHeavyRewriteRatio = 0.40
	// DefaultMaxUntrackedFileBytes skips untracked files larger than 1 MiB during snapshotting.
	DefaultMaxUntrackedFileBytes = 1048576
	// DefaultShardMaxDiffBytes caps each Round 1 Review Shard at 64 KiB effective bytes.
	DefaultShardMaxDiffBytes = 65536
	// DefaultShardMaxFiles caps each Round 1 Review Shard at 45 files.
	DefaultShardMaxFiles = 45
	// DefaultMaxInputTokens disables hard input-token escalation when set to 0.
	DefaultMaxInputTokens int64 = 0
	// DefaultRebuttalRejectLimit escalates a Finding after this many rejected Rebuttals.
	DefaultRebuttalRejectLimit = 2
	// DefaultStalledFixLimit escalates a Finding after this many stalled fix attempts.
	DefaultStalledFixLimit = 3
	// DefaultConcurrency limits concurrent Review Lens shard executions across a Wave Sweep.
	DefaultConcurrency = 10
	// DefaultLeadTimeout is the default timeout for Lead Reviewer invocations.
	DefaultLeadTimeout = 600 * time.Second
	// DefaultLensTimeout is the default timeout for Review Lens invocations.
	DefaultLensTimeout = 300 * time.Second
	// DefaultArchitectureTimeout is the default timeout for the architecture Review Lens.
	DefaultArchitectureTimeout = 600 * time.Second
	// DefaultVerificationTimeout is the default timeout for verification commands.
	DefaultVerificationTimeout = 300 * time.Second
	// DefaultRunner is the default external Agent CLI runner.
	DefaultRunner = "agy"
	// RunnerQoder is the canonical configured runner name for Qoder CLI.
	RunnerQoder = "qoder"
	// RunnerQoderCLI is the official Qoder CLI executable alias normalized to RunnerQoder.
	RunnerQoderCLI = "qodercli"
	// LensIDArchitecture is the built-in architecture Review Lens identifier.
	LensIDArchitecture = "architecture"
	// DefaultLeadModel is the default model for Lead Reviewer Round 1 when using DefaultRunner ("agy").
	DefaultLeadModel = "gemini-4-carbon-medium"
	// LeadModelCarbonHigh is the escalated Lead Reviewer model for rebuttals and final checks on DefaultRunner ("agy").
	LeadModelCarbonHigh = "gemini-4-carbon-high"
	// DefaultLensModel is the default model for skill Review Lenses when using DefaultRunner ("agy").
	DefaultLensModel = "gemini-helium-high"
	// DefaultArchitectureModel is the default model for the architecture Review Lens when using DefaultRunner ("agy").
	DefaultArchitectureModel = "gemini-4-carbon-high"
	// DefaultTelemetryMaxFileBytes rotates telemetry JSONL files at 20 MiB.
	DefaultTelemetryMaxFileBytes = 20971520
	// DefaultMaxKeptSessions caps retained review sessions per worktree (0 disables count pruning).
	DefaultMaxKeptSessions = 20
	// DefaultMaxSessionsBytes caps total retained review session bytes per worktree (0 disables size pruning).
	DefaultMaxSessionsBytes int64 = 64 * 1024 * 1024
	// DefaultOrphanWorktreeGrace retains orphaned worktree state dirs for 7 days before GC (0s disables grace).
	DefaultOrphanWorktreeGrace = 168 * time.Hour
)

const configFileName = "config.yaml"

// Duration wraps time.Duration with strict YAML duration string parsing (e.g. "90s", "2m").
type Duration time.Duration

// UnmarshalYAML parses a YAML scalar duration string via time.ParseDuration.
func (d *Duration) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind != yaml.ScalarNode {
		return fmt.Errorf("duration must be a string, got kind %d", value.Kind)
	}
	parsed, err := time.ParseDuration(value.Value)
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", value.Value, err)
	}
	*d = Duration(parsed)
	return nil
}

// MarshalYAML encodes a Duration using time.Duration.String().
func (d Duration) MarshalYAML() (any, error) {
	return time.Duration(d).String(), nil
}

// Std returns the underlying time.Duration value.
func (d Duration) Std() time.Duration {
	return time.Duration(d)
}

// Config defines the full layered configuration tree matching docs/protocol-and-config-schema.md.
type Config struct {
	Version      int                   `yaml:"version"`
	Session      SessionConfig         `yaml:"session"`
	SpecPaths    []string              `yaml:"spec_paths"`
	Concurrency  int                   `yaml:"concurrency"`
	Models       ModelsConfig          `yaml:"models"`
	Runners      RunnersConfig         `yaml:"runners"`
	LeadReviewer LeadReviewerConfig    `yaml:"lead_reviewer"`
	Lenses       map[string]LensConfig `yaml:"lenses"`
	Verification VerificationConfig    `yaml:"verification"`
	Telemetry    TelemetryConfig       `yaml:"telemetry"`
}

// RunnersConfig groups runner-specific endpoint and concurrency settings.
type RunnersConfig struct {
	Claude ClaudeRunnerConfig `yaml:"claude"`
}

// ClaudeRunnerConfig configures endpoint isolation and concurrency for the claude runner.
type ClaudeRunnerConfig struct {
	Settings       string            `yaml:"settings"`
	APIKeyEnv      string            `yaml:"api_key_env"`
	Env            map[string]string `yaml:"env"`
	Bare           bool              `yaml:"bare"`
	MaxConcurrency int               `yaml:"max_concurrency"`
}

// ClaudeOptions converts c into runner-level ClaudeOptions.
func (c ClaudeRunnerConfig) ClaudeOptions() runner.ClaudeOptions {
	return runner.ClaudeOptions{
		Settings:       c.Settings,
		APIKeyEnv:      c.APIKeyEnv,
		Env:            maps.Clone(c.Env),
		Bare:           c.Bare,
		MaxConcurrency: c.MaxConcurrency,
	}
}

// ModelsConfig groups the heavy, light, and optional cross-family plus model
// tiers that provide default runner/model routing.
type ModelsConfig struct {
	Heavy ModelTierConfig   `yaml:"heavy"`
	Light ModelTierConfig   `yaml:"light"`
	Plus  []ModelTierConfig `yaml:"plus"`
}

// ModelTierConfig configures the runner, model, and optional price override for a model tier.
type ModelTierConfig struct {
	Runner         string         `yaml:"runner"`
	Model          string         `yaml:"model"`
	Pricing        *pricing.Rates `yaml:"pricing"`
	RunnerExplicit bool           `json:"-" yaml:"-"`
	ModelExplicit  bool           `json:"-" yaml:"-"`
}

// SessionConfig configures Review Session guardrails and snapshot thresholds.
type SessionConfig struct {
	MaxRounds                 int      `yaml:"max_rounds"`
	HeavyRewriteRatio         float64  `yaml:"heavy_rewrite_ratio"`
	MaxUntrackedFileBytes     int64    `yaml:"max_untracked_file_bytes"`
	RebuttalRejectLimit       int      `yaml:"rebuttal_reject_limit"`
	StalledFixLimit           int      `yaml:"stalled_fix_limit"`
	ShardMaxDiffBytes         int      `yaml:"shard_max_diff_bytes"`
	ShardMaxDiffBytesExplicit bool     `json:"-" yaml:"-"`
	ShardMaxFiles             int      `yaml:"shard_max_files"`
	MaxInputTokens            int64    `yaml:"max_input_tokens"`
	KeepRunnerSessions        bool     `yaml:"keep_runner_sessions"`
	MaxKeptSessions           int      `yaml:"max_kept_sessions"`
	MaxSessionsBytes          int64    `yaml:"max_sessions_bytes"`
	OrphanWorktreeGrace       Duration `yaml:"orphan_worktree_grace"`
	DefaultTier               string   `yaml:"default_tier"`
}

// LeadReviewerConfig configures the Lead Reviewer Runner, model, and timeout.
type LeadReviewerConfig struct {
	Runner         string   `yaml:"runner"`
	Model          string   `yaml:"model"`
	RunnerExplicit bool     `json:"-" yaml:"-"`
	ModelExplicit  bool     `json:"-" yaml:"-"`
	Timeout        Duration `yaml:"timeout"`
}

// LensConfig configures a single Review Lens or custom command executor.
type LensConfig struct {
	Enabled             bool                 `yaml:"enabled"`
	Always              bool                 `yaml:"always"`
	Paths               []string             `yaml:"paths"`
	Tier                string               `yaml:"tier"`
	Skill               string               `yaml:"skill"`
	AxisFocus           string               `yaml:"axis_focus"`
	SandboxMode         protocol.SandboxMode `yaml:"sandbox_mode"`
	Runner              string               `yaml:"runner"`
	RunnerExplicit      bool                 `json:"-" yaml:"-"`
	TierExplicit        bool                 `json:"-" yaml:"-"`
	Model               string               `json:"model"        yaml:"model"`
	ModelExplicit       bool                 `json:"-"            yaml:"-"`
	ConfigModelExplicit bool                 `json:"-"            yaml:"-"`
	Timeout             Duration             `yaml:"timeout"`
	Command             []string             `yaml:"command"`
}

// VerificationConfig configures optional test command overrides for verification.
type VerificationConfig struct {
	TestCmd string            `yaml:"test_cmd"`
	Env     map[string]string `yaml:"env"`
	Timeout Duration          `yaml:"timeout"`
}

// TelemetryConfig configures local telemetry JSONL recording and rotation limits.
type TelemetryConfig struct {
	Enabled      bool  `yaml:"enabled"`
	MaxFileBytes int64 `yaml:"max_file_bytes"`
}

type configPatch struct {
	Version      *int                        `yaml:"version"`
	Session      *sessionConfigPatch         `yaml:"session"`
	SpecPaths    *[]string                   `yaml:"spec_paths"`
	Concurrency  *int                        `yaml:"concurrency"`
	Models       *modelsConfigPatch          `yaml:"models"`
	Runners      *runnersConfigPatch         `yaml:"runners"`
	LeadReviewer *leadReviewerConfigPatch    `yaml:"lead_reviewer"`
	Lenses       map[string]*lensConfigPatch `yaml:"lenses"`
	Verification *verificationConfigPatch    `yaml:"verification"`
	Telemetry    *telemetryConfigPatch       `yaml:"telemetry"`
}

type modelsConfigPatch struct {
	Heavy *modelTierPatch   `yaml:"heavy"`
	Light *modelTierPatch   `yaml:"light"`
	Plus  *[]modelTierPatch `yaml:"plus"`
}

type modelTierPatch struct {
	Runner  *string        `yaml:"runner"`
	Model   *string        `yaml:"model"`
	Pricing *pricing.Rates `yaml:"pricing"`
}

type runnersConfigPatch struct {
	Claude *claudeRunnerConfigPatch `yaml:"claude"`
}

type claudeRunnerConfigPatch struct {
	Settings       *string           `yaml:"settings"`
	APIKeyEnv      *string           `yaml:"api_key_env"`
	Env            map[string]string `yaml:"env"`
	Bare           *bool             `yaml:"bare"`
	MaxConcurrency *int              `yaml:"max_concurrency"`
}

type sessionConfigPatch struct {
	MaxRounds             *int      `yaml:"max_rounds"`
	HeavyRewriteRatio     *float64  `yaml:"heavy_rewrite_ratio"`
	MaxUntrackedFileBytes *int64    `yaml:"max_untracked_file_bytes"`
	RebuttalRejectLimit   *int      `yaml:"rebuttal_reject_limit"`
	StalledFixLimit       *int      `yaml:"stalled_fix_limit"`
	ShardMaxDiffBytes     *int      `yaml:"shard_max_diff_bytes"`
	ShardMaxFiles         *int      `yaml:"shard_max_files"`
	MaxInputTokens        *int64    `yaml:"max_input_tokens"`
	KeepRunnerSessions    *bool     `yaml:"keep_runner_sessions"`
	MaxKeptSessions       *int      `yaml:"max_kept_sessions"`
	MaxSessionsBytes      *int64    `yaml:"max_sessions_bytes"`
	OrphanWorktreeGrace   *Duration `yaml:"orphan_worktree_grace"`
	DefaultTier           *string   `yaml:"default_tier"`
}

type leadReviewerConfigPatch struct {
	Runner  *string   `yaml:"runner"`
	Model   *string   `yaml:"model"`
	Timeout *Duration `yaml:"timeout"`
}

type lensConfigPatch struct {
	Enabled     *bool                 `yaml:"enabled"`
	Always      *bool                 `yaml:"always"`
	Paths       *[]string             `yaml:"paths"`
	Tier        *string               `yaml:"tier"`
	Skill       *string               `yaml:"skill"`
	AxisFocus   *string               `yaml:"axis_focus"`
	SandboxMode *protocol.SandboxMode `yaml:"sandbox_mode"`
	Runner      *string               `yaml:"runner"`
	Model       *string               `yaml:"model"`
	Timeout     *Duration             `yaml:"timeout"`
	Command     *[]string             `yaml:"command"`
}

type verificationConfigPatch struct {
	TestCmd *string           `yaml:"test_cmd"`
	Env     map[string]string `yaml:"env"`
	Timeout *Duration         `yaml:"timeout"`
}

type telemetryConfigPatch struct {
	Enabled      *bool  `yaml:"enabled"`
	MaxFileBytes *int64 `yaml:"max_file_bytes"`
}

// Default returns a Config populated with built-in defaults and the 7 core Review Lenses.
func Default() Config {
	return Config{
		Version: protocol.SchemaVersion,
		Session: SessionConfig{
			MaxRounds:             DefaultMaxRounds,
			HeavyRewriteRatio:     DefaultHeavyRewriteRatio,
			MaxUntrackedFileBytes: DefaultMaxUntrackedFileBytes,
			RebuttalRejectLimit:   DefaultRebuttalRejectLimit,
			StalledFixLimit:       DefaultStalledFixLimit,
			ShardMaxDiffBytes:     DefaultShardMaxDiffBytes,
			ShardMaxFiles:         DefaultShardMaxFiles,
			MaxInputTokens:        DefaultMaxInputTokens,
			MaxKeptSessions:       DefaultMaxKeptSessions,
			MaxSessionsBytes:      DefaultMaxSessionsBytes,
			OrphanWorktreeGrace:   Duration(DefaultOrphanWorktreeGrace),
			DefaultTier:           string(protocol.ReviewTierBase),
		},
		SpecPaths:   []string{},
		Concurrency: DefaultConcurrency,
		Models: ModelsConfig{
			Heavy: ModelTierConfig{
				Runner: DefaultRunner,
				Model:  DefaultArchitectureModel,
			},
			Light: ModelTierConfig{
				Runner: DefaultRunner,
				Model:  DefaultLensModel,
			},
		},
		Runners: RunnersConfig{
			Claude: ClaudeRunnerConfig{
				Env:            map[string]string{},
				MaxConcurrency: runner.DefaultClaudeMaxConcurrency,
			},
		},
		LeadReviewer: LeadReviewerConfig{
			Runner:  DefaultRunner,
			Model:   DefaultLeadModel,
			Timeout: Duration(DefaultLeadTimeout),
		},
		Lenses: map[string]LensConfig{
			"spec": {
				Enabled:     true,
				Always:      true,
				AxisFocus:   "spec",
				SandboxMode: protocol.SandboxRepoReadOnly,
				Runner:      DefaultRunner,
				Model:       DefaultLensModel,
				Timeout:     Duration(DefaultLensTimeout),
			},
			"standards": {
				Enabled:     true,
				Always:      true,
				AxisFocus:   "standards",
				SandboxMode: protocol.SandboxRepoReadOnly,
				Runner:      DefaultRunner,
				Model:       DefaultLensModel,
				Timeout:     Duration(DefaultLensTimeout),
			},
			LensIDArchitecture: {
				Enabled:     true,
				Always:      false,
				SandboxMode: protocol.SandboxRepoReadOnly,
				Runner:      DefaultRunner,
				Model:       DefaultArchitectureModel,
				Timeout:     Duration(DefaultArchitectureTimeout),
			},
			"correctness": {
				Enabled:     true,
				Always:      true,
				SandboxMode: protocol.SandboxRepoReadOnly,
				Runner:      DefaultRunner,
				Model:       DefaultLensModel,
				Timeout:     Duration(DefaultLensTimeout),
			},
			"simplification": {
				Enabled:     false,
				Always:      true,
				SandboxMode: protocol.SandboxRepoReadOnly,
				Runner:      DefaultRunner,
				Model:       DefaultLensModel,
				Timeout:     Duration(DefaultLensTimeout),
			},
			"verification": {
				Enabled:     true,
				Always:      true,
				SandboxMode: protocol.SandboxEphemeralWorktreeExec,
				Runner:      DefaultRunner,
				Model:       DefaultLensModel,
				Timeout:     Duration(DefaultLensTimeout),
			},
			"security": {
				Enabled: true,
				Always:  false,
				Paths: []string{
					"**/auth/**",
					"**/sql/**",
					"**/api/**",
					"go.mod",
					"package.json",
					"Cargo.toml",
				},
				SandboxMode: protocol.SandboxRepoReadOnly,
				Runner:      DefaultRunner,
				Model:       DefaultLensModel,
				Timeout:     Duration(DefaultLensTimeout),
			},
		},
		Verification: VerificationConfig{
			TestCmd: "",
			Env:     map[string]string{},
			Timeout: Duration(DefaultVerificationTimeout),
		},
		Telemetry: TelemetryConfig{
			Enabled:      true,
			MaxFileBytes: DefaultTelemetryMaxFileBytes,
		},
	}
}

// LoadOptions controls configuration file selection on top of built-in defaults.
type LoadOptions struct {
	CRHome     string
	ConfigPath string
}

// Load merges built-in defaults with the first selected configuration source:
// ConfigPath (--config) -> CR_CONFIG env var -> <CRHome>/config.yaml.
// An explicitly specified ConfigPath or CR_CONFIG that does not exist returns an error;
// a missing <CRHome>/config.yaml is ignored.
func Load(opts LoadOptions) (Config, error) {
	cfg := Default()

	if explicit := strings.TrimSpace(opts.ConfigPath); explicit != "" {
		if err := applyFile(&cfg, explicit, true); err != nil {
			return Config{}, err
		}
		applyModelRouting(&cfg)
		return cfg, nil
	}

	if envPath := strings.TrimSpace(os.Getenv("CR_CONFIG")); envPath != "" {
		if err := applyFile(&cfg, envPath, true); err != nil {
			return Config{}, err
		}
		applyModelRouting(&cfg)
		return cfg, nil
	}

	if crHome := strings.TrimSpace(opts.CRHome); crHome != "" {
		if err := applyFile(&cfg, filepath.Join(filepath.Clean(crHome), configFileName), false); err != nil {
			return Config{}, err
		}
	}

	applyModelRouting(&cfg)
	return cfg, nil
}

// Validate checks schema invariants on c and returns all violation messages.
func (c *Config) Validate() []string {
	if c == nil {
		return []string{"config must not be nil"}
	}
	var errs []string

	if c.Version != protocol.SchemaVersion {
		errs = append(errs, fmt.Sprintf("version must be %d, got %d", protocol.SchemaVersion, c.Version))
	}
	errs = append(errs, validateSessionConfig(&c.Session)...)
	if c.Concurrency <= 0 {
		errs = append(errs, fmt.Sprintf("concurrency must be > 0, got %d", c.Concurrency))
	}
	if strings.TrimSpace(c.LeadReviewer.Runner) == "" {
		errs = append(errs, "lead_reviewer.runner must not be empty")
	}
	if c.LeadReviewer.Timeout.Std() <= 0 {
		errs = append(errs, fmt.Sprintf("lead_reviewer.timeout must be > 0, got %s", c.LeadReviewer.Timeout.Std()))
	}
	if c.Verification.Timeout.Std() <= 0 {
		errs = append(errs, fmt.Sprintf("verification.timeout must be > 0, got %s", c.Verification.Timeout.Std()))
	}
	if c.Telemetry.MaxFileBytes <= 0 {
		errs = append(errs, fmt.Sprintf("telemetry.max_file_bytes must be > 0, got %d", c.Telemetry.MaxFileBytes))
	}
	if c.Runners.Claude.MaxConcurrency < 0 {
		errs = append(errs, fmt.Sprintf("runners.claude.max_concurrency must be >= 0, got %d", c.Runners.Claude.MaxConcurrency))
	}

	lensIDs := make([]string, 0, len(c.Lenses))
	for id := range c.Lenses {
		lensIDs = append(lensIDs, id)
	}
	slices.Sort(lensIDs)

	for _, id := range lensIDs {
		l := c.Lenses[id]
		errs = append(errs, validateLensConfig(id, &l)...)
	}
	errs = append(errs, validateHeavyModelContextWindows(c, lensIDs)...)

	return errs
}

func validateHeavyModelContextWindows(c *Config, lensIDs []string) []string {
	var errs []string
	if err := heavyModelWindowError("models.heavy", c.Models.Heavy.Runner, c.Models.Heavy.Model); err != nil {
		errs = append(errs, err.Error())
	}
	errs = append(errs, validatePlusModels(c.Models.Plus)...)
	if err := heavyModelWindowError("lead_reviewer", c.LeadReviewer.Runner, c.LeadReviewer.Model); err != nil {
		errs = append(errs, err.Error())
	}
	for _, id := range lensIDs {
		l := c.Lenses[id]
		if !l.Enabled || len(l.Command) > 0 {
			continue
		}
		if id != LensIDArchitecture && !strings.EqualFold(strings.TrimSpace(l.Tier), pricing.TierHeavy) {
			continue
		}
		if err := heavyModelWindowError("lenses."+id, l.Runner, l.Model); err != nil {
			errs = append(errs, err.Error())
		}
	}
	return errs
}

func heavyModelWindowError(role, runnerName, model string) error {
	window := runner.ResolveModelContextWindow(runnerName, model)
	if window >= runner.ContextWindow64K {
		return nil
	}
	return fmt.Errorf("%s resolves to model %q with context window %d tokens (< 64k); heavy roles require at least %d tokens", role, model, window, runner.ContextWindow64K)
}

func validateSessionConfig(s *SessionConfig) []string {
	var errs []string
	if s.MaxRounds <= 0 {
		errs = append(errs, fmt.Sprintf("session.max_rounds must be > 0, got %d", s.MaxRounds))
	}
	if s.HeavyRewriteRatio <= 0 || s.HeavyRewriteRatio > 1 {
		errs = append(errs, fmt.Sprintf("session.heavy_rewrite_ratio must be in (0, 1], got %g", s.HeavyRewriteRatio))
	}
	if s.MaxUntrackedFileBytes <= 0 {
		errs = append(errs, fmt.Sprintf("session.max_untracked_file_bytes must be > 0, got %d", s.MaxUntrackedFileBytes))
	}
	if s.RebuttalRejectLimit <= 0 {
		errs = append(errs, fmt.Sprintf("session.rebuttal_reject_limit must be > 0, got %d", s.RebuttalRejectLimit))
	}
	if s.StalledFixLimit <= 0 {
		errs = append(errs, fmt.Sprintf("session.stalled_fix_limit must be > 0, got %d", s.StalledFixLimit))
	}
	if s.ShardMaxDiffBytes <= 0 {
		errs = append(errs, fmt.Sprintf("session.shard_max_diff_bytes must be > 0, got %d", s.ShardMaxDiffBytes))
	}
	if s.ShardMaxFiles <= 0 {
		errs = append(errs, fmt.Sprintf("session.shard_max_files must be > 0, got %d", s.ShardMaxFiles))
	}
	if s.MaxInputTokens < 0 {
		errs = append(errs, fmt.Sprintf("session.max_input_tokens must be >= 0, got %d", s.MaxInputTokens))
	}
	if s.MaxKeptSessions < 0 {
		errs = append(errs, fmt.Sprintf("session.max_kept_sessions must be >= 0, got %d", s.MaxKeptSessions))
	}
	if s.MaxSessionsBytes < 0 {
		errs = append(errs, fmt.Sprintf("session.max_sessions_bytes must be >= 0, got %d", s.MaxSessionsBytes))
	}
	if s.OrphanWorktreeGrace.Std() < 0 {
		errs = append(errs, fmt.Sprintf("session.orphan_worktree_grace must be >= 0s, got %s", s.OrphanWorktreeGrace.Std()))
	}
	if tier := strings.ToLower(strings.TrimSpace(s.DefaultTier)); tier != "" && !protocol.ReviewTier(tier).Valid() {
		errs = append(errs, fmt.Sprintf("session.default_tier invalid: %q (expected %q or %q)", s.DefaultTier, protocol.ReviewTierBase, protocol.ReviewTierPlus))
	}
	return errs
}

func validatePlusModels(plus []ModelTierConfig) []string {
	var errs []string
	for i := range plus {
		p := &plus[i]
		name := fmt.Sprintf("models.plus[%d]", i)
		canonical := CanonicalRunnerName(p.Runner)
		switch canonical {
		case "agy", "codex", "claude", RunnerQoder:
		default:
			errs = append(errs, fmt.Sprintf("%s.runner invalid: %q", name, p.Runner))
		}
		if strings.TrimSpace(p.Model) == "" {
			errs = append(errs, name+".model must not be empty")
			continue
		}
		if err := heavyModelWindowError(name, p.Runner, p.Model); err != nil {
			errs = append(errs, err.Error())
		}
	}
	return errs
}

func validateLensConfig(id string, l *LensConfig) []string {
	var errs []string
	if len(l.Command) > 0 && strings.TrimSpace(l.Command[0]) == "" {
		errs = append(errs, fmt.Sprintf("lenses.%s.command[0] must not be empty", id))
	}
	if !l.SandboxMode.Valid() {
		errs = append(errs, fmt.Sprintf("lenses.%s.sandbox_mode invalid: %q", id, l.SandboxMode))
	}
	if tier := strings.ToLower(strings.TrimSpace(l.Tier)); tier != "" && tier != pricing.TierHeavy && tier != pricing.TierLight {
		errs = append(errs, fmt.Sprintf("lenses.%s.tier invalid: %q (expected %q or %q)", id, l.Tier, pricing.TierHeavy, pricing.TierLight))
	}
	if l.Timeout.Std() <= 0 {
		errs = append(errs, fmt.Sprintf("lenses.%s.timeout must be > 0, got %s", id, l.Timeout.Std()))
	}
	if l.Enabled && len(l.Command) == 0 && strings.TrimSpace(l.Runner) == "" {
		errs = append(errs, fmt.Sprintf("lenses.%s.runner must not be empty when command is unset", id))
	}
	return errs
}

func applyFile(cfg *Config, filePath string, required bool) error {
	cleanPath := filepath.Clean(filePath)
	data, err := os.ReadFile(cleanPath) //nolint:gosec // G703: config path comes from explicit --config, CR_CONFIG, or CR_HOME
	if err != nil {
		if errors.Is(err, os.ErrNotExist) && !required {
			return nil
		}
		return fmt.Errorf("read config %s: %w", cleanPath, err)
	}

	if strings.TrimSpace(string(data)) == "" {
		return nil
	}

	var patch configPatch
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&patch); err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("parse config %s: %w", cleanPath, err)
	}

	mergePatch(cfg, &patch)
	return nil
}

func mergePatch(cfg *Config, patch *configPatch) {
	if patch.Version != nil {
		cfg.Version = *patch.Version
	}
	if patch.SpecPaths != nil {
		cfg.SpecPaths = append([]string{}, (*patch.SpecPaths)...)
	}
	if patch.Concurrency != nil {
		cfg.Concurrency = *patch.Concurrency
	}
	mergeSession(&cfg.Session, patch.Session)
	mergeModels(&cfg.Models, patch.Models)
	mergeRunners(&cfg.Runners, patch.Runners)
	mergeLeadReviewer(&cfg.LeadReviewer, patch.LeadReviewer)
	mergeLenses(cfg.Lenses, patch.Lenses)
	mergeVerification(&cfg.Verification, patch.Verification)
	mergeTelemetry(&cfg.Telemetry, patch.Telemetry)
}

func mergeModels(dst *ModelsConfig, src *modelsConfigPatch) {
	if src == nil {
		return
	}
	mergeModelTier(&dst.Heavy, src.Heavy, DefaultArchitectureModel)
	mergeModelTier(&dst.Light, src.Light, DefaultLensModel)
	if src.Plus != nil {
		merged := make([]ModelTierConfig, 0, len(*src.Plus))
		for i := range *src.Plus {
			patch := &(*src.Plus)[i]
			var entry ModelTierConfig
			if patch.Runner != nil {
				entry.Runner = *patch.Runner
				entry.RunnerExplicit = true
			}
			if patch.Model != nil {
				entry.Model = *patch.Model
				entry.ModelExplicit = true
			}
			if patch.Pricing != nil {
				pricingCopy := *patch.Pricing
				entry.Pricing = &pricingCopy
			}
			merged = append(merged, entry)
		}
		dst.Plus = merged
	}
}

func mergeModelTier(dst *ModelTierConfig, src *modelTierPatch, defaultModel string) {
	if src == nil {
		return
	}
	prevRunner := dst.Runner
	dst.Model = ReconcileRunnerModel(ModelPatchInput{
		PrevRunner: prevRunner,
		PrevModel:  dst.Model,
		NewRunner:  src.Runner,
		NewModel:   src.Model,
		DefaultFor: defaultModel,
	})
	if src.Model != nil {
		dst.ModelExplicit = true
	} else if src.Runner != nil && CanonicalRunnerName(*src.Runner) != CanonicalRunnerName(prevRunner) {
		dst.ModelExplicit = false
	}
	if src.Runner != nil {
		dst.Runner = *src.Runner
		dst.RunnerExplicit = true
	}
	if src.Pricing != nil {
		pricingCopy := *src.Pricing
		dst.Pricing = &pricingCopy
	}
}

func mergeRunners(dst *RunnersConfig, src *runnersConfigPatch) {
	if src == nil || src.Claude == nil {
		return
	}
	c := src.Claude
	if c.Settings != nil {
		dst.Claude.Settings = *c.Settings
	}
	if c.APIKeyEnv != nil {
		dst.Claude.APIKeyEnv = *c.APIKeyEnv
	}
	if c.Env != nil {
		if dst.Claude.Env == nil {
			dst.Claude.Env = make(map[string]string, len(c.Env))
		}
		maps.Copy(dst.Claude.Env, c.Env)
	}
	if c.Bare != nil {
		dst.Claude.Bare = *c.Bare
	}
	if c.MaxConcurrency != nil {
		dst.Claude.MaxConcurrency = *c.MaxConcurrency
	}
}

// ApplyModelRouting re-applies heavy/light tier runner and model routing to
// Lead Reviewer and lenses after modifying c.Models.
func (c *Config) ApplyModelRouting() {
	applyModelRouting(c)
}

func applyModelRouting(cfg *Config) {
	if cfg == nil {
		return
	}

	applyLeadModelRouting(cfg)
	for id := range cfg.Lenses {
		l := cfg.Lenses[id]
		routeLensModel(id, &l, &cfg.Models)
		cfg.Lenses[id] = l
	}
}

func applyLeadModelRouting(cfg *Config) {
	if cfg.LeadReviewer.RunnerExplicit {
		return
	}
	if cfg.LeadReviewer.ModelExplicit {
		cfg.LeadReviewer.Runner = cfg.Models.Heavy.Runner
		return
	}
	if !cfg.Models.Heavy.RunnerExplicit && !cfg.Models.Heavy.ModelExplicit {
		return
	}
	cfg.LeadReviewer.Runner = cfg.Models.Heavy.Runner
	cfg.LeadReviewer.Model = cfg.Models.Heavy.Model
}

func routeLensModel(id string, l *LensConfig, models *ModelsConfig) {
	if len(l.Command) > 0 && !l.RunnerExplicit && !l.ModelExplicit {
		// Native command lenses execute their own command and keep no runner model.
		return
	}
	tierName := LensTier(id, l.Tier)
	tierCfg := models.Light
	if tierName == pricing.TierHeavy {
		tierCfg = models.Heavy
	}
	explicitTierHeavy := strings.EqualFold(strings.TrimSpace(l.Tier), pricing.TierHeavy)
	if l.RunnerExplicit {
		if len(l.Command) == 0 && !l.ModelExplicit && CanonicalRunnerName(l.Runner) == CanonicalRunnerName(tierCfg.Runner) {
			l.Model = tierCfg.Model
			l.ConfigModelExplicit = l.ConfigModelExplicit || tierCfg.ModelExplicit
		}
		if explicitTierHeavy {
			l.ConfigModelExplicit = true
		}
		return
	}
	l.Runner = tierCfg.Runner
	if !l.ModelExplicit {
		l.Model = tierCfg.Model
	}
	l.ConfigModelExplicit = l.ModelExplicit || tierCfg.ModelExplicit || explicitTierHeavy
}

// LensTier returns the effective model tier for lens id, honoring an explicit
// tier override and defaulting architecture to heavy and all others to light.
func LensTier(id, tier string) string {
	if normalized := strings.ToLower(strings.TrimSpace(tier)); normalized != "" {
		return normalized
	}
	if id == LensIDArchitecture {
		return pricing.TierHeavy
	}
	return pricing.TierLight
}

func mergeSession(dst *SessionConfig, src *sessionConfigPatch) {
	if src == nil {
		return
	}
	if src.MaxRounds != nil {
		dst.MaxRounds = *src.MaxRounds
	}
	if src.HeavyRewriteRatio != nil {
		dst.HeavyRewriteRatio = *src.HeavyRewriteRatio
	}
	if src.MaxUntrackedFileBytes != nil {
		dst.MaxUntrackedFileBytes = *src.MaxUntrackedFileBytes
	}
	if src.RebuttalRejectLimit != nil {
		dst.RebuttalRejectLimit = *src.RebuttalRejectLimit
	}
	if src.StalledFixLimit != nil {
		dst.StalledFixLimit = *src.StalledFixLimit
	}
	if src.ShardMaxDiffBytes != nil {
		dst.ShardMaxDiffBytes = *src.ShardMaxDiffBytes
		dst.ShardMaxDiffBytesExplicit = true
	}
	if src.ShardMaxFiles != nil {
		dst.ShardMaxFiles = *src.ShardMaxFiles
	}
	if src.MaxInputTokens != nil {
		dst.MaxInputTokens = *src.MaxInputTokens
	}
	if src.KeepRunnerSessions != nil {
		dst.KeepRunnerSessions = *src.KeepRunnerSessions
	}
	if src.MaxKeptSessions != nil {
		dst.MaxKeptSessions = *src.MaxKeptSessions
	}
	if src.MaxSessionsBytes != nil {
		dst.MaxSessionsBytes = *src.MaxSessionsBytes
	}
	if src.OrphanWorktreeGrace != nil {
		dst.OrphanWorktreeGrace = *src.OrphanWorktreeGrace
	}
	if src.DefaultTier != nil {
		dst.DefaultTier = strings.ToLower(strings.TrimSpace(*src.DefaultTier))
	}
}

// ModelPatchInput describes runner, model, and command state before and after a patch.
type ModelPatchInput struct {
	PrevRunner string
	PrevModel  string
	NewRunner  *string
	NewModel   *string
	DefaultFor string
	HadCommand bool
	HasCommand bool
}

// CanonicalRunnerName trims and lowercases name and normalizes RunnerQoderCLI
// ("qodercli") to RunnerQoder ("qoder").
func CanonicalRunnerName(name string) string {
	return runner.CanonicalName(name)
}

// DefaultLensModelForID returns the built-in DefaultRunner ("agy") model for lens id.
func DefaultLensModelForID(id string) string {
	if id == LensIDArchitecture {
		return DefaultArchitectureModel
	}
	return DefaultLensModel
}

// DefaultModelForRunner returns fallbackModel when runnerName matches DefaultRunner
// after canonicalization and hasCommand is false, or "" otherwise.
func DefaultModelForRunner(runnerName, fallbackModel string, hasCommand bool) string {
	if !hasCommand && CanonicalRunnerName(runnerName) == CanonicalRunnerName(DefaultRunner) {
		return fallbackModel
	}
	return ""
}

// ReconcileRunnerModel resolves the effective model after applying an optional runner,
// model, or native-command patch on top of a previous runner/model pair.
func ReconcileRunnerModel(in ModelPatchInput) string {
	if in.NewModel != nil {
		return *in.NewModel
	}
	if !in.HadCommand && in.HasCommand {
		return ""
	}
	if in.NewRunner == nil {
		return in.PrevModel
	}
	if in.HasCommand {
		return ""
	}
	nextRunner := CanonicalRunnerName(*in.NewRunner)
	if nextRunner == CanonicalRunnerName(in.PrevRunner) {
		return in.PrevModel
	}
	return DefaultModelForRunner(nextRunner, in.DefaultFor, false)
}

func mergeLeadReviewer(dst *LeadReviewerConfig, src *leadReviewerConfigPatch) {
	if src == nil {
		return
	}
	prevRunner := dst.Runner
	dst.Model = ReconcileRunnerModel(ModelPatchInput{
		PrevRunner: prevRunner,
		PrevModel:  dst.Model,
		NewRunner:  src.Runner,
		NewModel:   src.Model,
		DefaultFor: DefaultLeadModel,
	})
	if src.Model != nil {
		dst.ModelExplicit = true
	} else if src.Runner != nil && CanonicalRunnerName(*src.Runner) != CanonicalRunnerName(prevRunner) {
		dst.ModelExplicit = false
	}
	if src.Runner != nil {
		dst.Runner = *src.Runner
		dst.RunnerExplicit = true
	}
	if src.Timeout != nil {
		dst.Timeout = *src.Timeout
	}
}

func mergeLenses(dst map[string]LensConfig, src map[string]*lensConfigPatch) {
	for id, patch := range src {
		if patch == nil {
			continue
		}
		base, exists := dst[id]
		if !exists {
			base = LensConfig{
				Enabled:     true,
				Always:      patch.Paths == nil || len(*patch.Paths) == 0,
				SandboxMode: protocol.SandboxRepoReadOnly,
				Timeout:     Duration(DefaultLensTimeout),
			}
		}
		applyLensPatch(id, &base, patch)
		dst[id] = base
	}
}

func applyLensPatch(id string, dst *LensConfig, src *lensConfigPatch) {
	if src.Enabled != nil {
		dst.Enabled = *src.Enabled
	}
	if src.Always != nil {
		dst.Always = *src.Always
	}
	if src.Paths != nil {
		dst.Paths = append([]string{}, (*src.Paths)...)
	}
	if src.Tier != nil {
		dst.Tier = *src.Tier
		dst.TierExplicit = true
	}
	if src.Skill != nil {
		dst.Skill = *src.Skill
	}
	if src.AxisFocus != nil {
		dst.AxisFocus = *src.AxisFocus
	}
	if src.SandboxMode != nil {
		dst.SandboxMode = *src.SandboxMode
	}
	applyLensExecutionPatch(id, dst, src)
	if src.Timeout != nil {
		dst.Timeout = *src.Timeout
	}
}

func applyLensExecutionPatch(id string, dst *LensConfig, src *lensConfigPatch) {
	hadCmd := len(dst.Command) > 0
	if src.Command != nil {
		dst.Command = append([]string{}, (*src.Command)...)
	}
	hasCmd := len(dst.Command) > 0
	prevRunner := dst.Runner
	dst.Model = ReconcileRunnerModel(ModelPatchInput{
		PrevRunner: prevRunner,
		PrevModel:  dst.Model,
		NewRunner:  src.Runner,
		NewModel:   src.Model,
		DefaultFor: DefaultLensModelForID(id),
		HadCommand: hadCmd,
		HasCommand: hasCmd,
	})
	if src.Model != nil {
		dst.ModelExplicit = true
	} else if (src.Runner != nil && CanonicalRunnerName(*src.Runner) != CanonicalRunnerName(prevRunner)) || (!hadCmd && hasCmd) {
		dst.ModelExplicit = false
	}
	if src.Runner != nil {
		dst.Runner = *src.Runner
		dst.RunnerExplicit = true
	}
}

func mergeVerification(dst *VerificationConfig, src *verificationConfigPatch) {
	if src == nil {
		return
	}
	if src.TestCmd != nil {
		dst.TestCmd = *src.TestCmd
	}
	if src.Env != nil {
		if dst.Env == nil {
			dst.Env = make(map[string]string, len(src.Env))
		}
		maps.Copy(dst.Env, src.Env)
	}
	if src.Timeout != nil {
		dst.Timeout = *src.Timeout
	}
}

func mergeTelemetry(dst *TelemetryConfig, src *telemetryConfigPatch) {
	if src == nil {
		return
	}
	if src.Enabled != nil {
		dst.Enabled = *src.Enabled
	}
	if src.MaxFileBytes != nil {
		dst.MaxFileBytes = *src.MaxFileBytes
	}
}
