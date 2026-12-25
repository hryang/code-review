// Package config loads layered cr configuration from --config, CR_CONFIG, or CR_HOME.
package config

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/hryang/code-review/internal/protocol"
)

const (
	// DefaultMaxRounds is the default high-watermark round cap before Escalation.
	DefaultMaxRounds = 12
	// DefaultHeavyRewriteRatio triggers a final full-diff verification pass when exceeded.
	DefaultHeavyRewriteRatio = 0.40
	// DefaultMaxUntrackedFileBytes skips untracked files larger than 1 MiB during snapshotting.
	DefaultMaxUntrackedFileBytes = 1048576
	// DefaultBatchMaxFiles enables tracked batch review when unreviewed files exceed this count.
	DefaultBatchMaxFiles = 20
	// DefaultBatchMaxLines enables tracked batch review when unreviewed lines exceed this count.
	DefaultBatchMaxLines = 1200
	// DefaultBatchSpilloverInlineMaxLines allows inline cross-batch verification up to this aggregate line delta.
	DefaultBatchSpilloverInlineMaxLines = 200
	// DefaultRebuttalRejectLimit escalates a Finding after this many rejected Rebuttals.
	DefaultRebuttalRejectLimit = 2
	// DefaultStalledFixLimit escalates a Finding after this many stalled fix attempts.
	DefaultStalledFixLimit = 3
	// DefaultConcurrency limits concurrent Review Lens executions (matches the 7 built-in Review Lenses).
	DefaultConcurrency = 7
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
	// DefaultLeadModel is the default model for Lead Reviewer when using DefaultRunner ("agy").
	DefaultLeadModel = "gemini-4-carbon-high"
	// DefaultLensModel is the default model for skill Review Lenses when using DefaultRunner ("agy").
	DefaultLensModel = "gemini-helium-high"
	// DefaultArchitectureModel is the default model for the architecture Review Lens when using DefaultRunner ("agy").
	DefaultArchitectureModel = "gemini-4-carbon-high"
	// DefaultTelemetryMaxFileBytes rotates telemetry JSONL files at 20 MiB.
	DefaultTelemetryMaxFileBytes = 20971520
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
	LeadReviewer LeadReviewerConfig    `yaml:"lead_reviewer"`
	Lenses       map[string]LensConfig `yaml:"lenses"`
	Verification VerificationConfig    `yaml:"verification"`
	Telemetry    TelemetryConfig       `yaml:"telemetry"`
}

// SessionConfig configures Review Session guardrails and snapshot thresholds.
type SessionConfig struct {
	MaxRounds                    int     `yaml:"max_rounds"`
	HeavyRewriteRatio            float64 `yaml:"heavy_rewrite_ratio"`
	MaxUntrackedFileBytes        int64   `yaml:"max_untracked_file_bytes"`
	RebuttalRejectLimit          int     `yaml:"rebuttal_reject_limit"`
	StalledFixLimit              int     `yaml:"stalled_fix_limit"`
	BatchMaxFiles                int     `yaml:"batch_max_files"`
	BatchMaxLines                int     `yaml:"batch_max_lines"`
	BatchSpilloverInlineMaxLines int     `yaml:"batch_spillover_inline_max_lines"`
	KeepRunnerSessions           bool    `yaml:"keep_runner_sessions"`
}

// LeadReviewerConfig configures the Lead Reviewer Runner, model, and timeout.
type LeadReviewerConfig struct {
	Runner  string   `yaml:"runner"`
	Model   string   `yaml:"model"`
	Timeout Duration `yaml:"timeout"`
}

// LensConfig configures a single Review Lens or custom command executor.
type LensConfig struct {
	Enabled     bool                 `yaml:"enabled"`
	Always      bool                 `yaml:"always"`
	Paths       []string             `yaml:"paths"`
	Skill       string               `yaml:"skill"`
	AxisFocus   string               `yaml:"axis_focus"`
	SandboxMode protocol.SandboxMode `yaml:"sandbox_mode"`
	Runner      string               `yaml:"runner"`
	Model       string               `json:"model"        yaml:"model"`
	Timeout     Duration             `yaml:"timeout"`
	Command     []string             `yaml:"command"`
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
	LeadReviewer *leadReviewerConfigPatch    `yaml:"lead_reviewer"`
	Lenses       map[string]*lensConfigPatch `yaml:"lenses"`
	Verification *verificationConfigPatch    `yaml:"verification"`
	Telemetry    *telemetryConfigPatch       `yaml:"telemetry"`
}

type sessionConfigPatch struct {
	MaxRounds                    *int     `yaml:"max_rounds"`
	HeavyRewriteRatio            *float64 `yaml:"heavy_rewrite_ratio"`
	MaxUntrackedFileBytes        *int64   `yaml:"max_untracked_file_bytes"`
	RebuttalRejectLimit          *int     `yaml:"rebuttal_reject_limit"`
	StalledFixLimit              *int     `yaml:"stalled_fix_limit"`
	BatchMaxFiles                *int     `yaml:"batch_max_files"`
	BatchMaxLines                *int     `yaml:"batch_max_lines"`
	BatchSpilloverInlineMaxLines *int     `yaml:"batch_spillover_inline_max_lines"`
	KeepRunnerSessions           *bool    `yaml:"keep_runner_sessions"`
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
			MaxRounds:                    DefaultMaxRounds,
			HeavyRewriteRatio:            DefaultHeavyRewriteRatio,
			MaxUntrackedFileBytes:        DefaultMaxUntrackedFileBytes,
			RebuttalRejectLimit:          DefaultRebuttalRejectLimit,
			StalledFixLimit:              DefaultStalledFixLimit,
			BatchMaxFiles:                DefaultBatchMaxFiles,
			BatchMaxLines:                DefaultBatchMaxLines,
			BatchSpilloverInlineMaxLines: DefaultBatchSpilloverInlineMaxLines,
		},
		SpecPaths:   []string{},
		Concurrency: DefaultConcurrency,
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
			"architecture": {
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
				Enabled:     true,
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
		return cfg, nil
	}

	if envPath := strings.TrimSpace(os.Getenv("CR_CONFIG")); envPath != "" {
		if err := applyFile(&cfg, envPath, true); err != nil {
			return Config{}, err
		}
		return cfg, nil
	}

	if crHome := strings.TrimSpace(opts.CRHome); crHome != "" {
		if err := applyFile(&cfg, filepath.Join(filepath.Clean(crHome), configFileName), false); err != nil {
			return Config{}, err
		}
	}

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

	lensIDs := make([]string, 0, len(c.Lenses))
	for id := range c.Lenses {
		lensIDs = append(lensIDs, id)
	}
	slices.Sort(lensIDs)

	for _, id := range lensIDs {
		l := c.Lenses[id]
		errs = append(errs, validateLensConfig(id, &l)...)
	}

	return errs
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
	if s.BatchMaxFiles < 1 {
		errs = append(errs, fmt.Sprintf("session.batch_max_files must be >= 1, got %d", s.BatchMaxFiles))
	}
	if s.BatchMaxLines < 1 {
		errs = append(errs, fmt.Sprintf("session.batch_max_lines must be >= 1, got %d", s.BatchMaxLines))
	}
	if s.BatchSpilloverInlineMaxLines < 0 {
		errs = append(errs, fmt.Sprintf("session.batch_spillover_inline_max_lines must be >= 0, got %d", s.BatchSpilloverInlineMaxLines))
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
	if err := yaml.Unmarshal(data, &patch); err != nil {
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
	mergeLeadReviewer(&cfg.LeadReviewer, patch.LeadReviewer)
	mergeLenses(cfg.Lenses, patch.Lenses)
	mergeVerification(&cfg.Verification, patch.Verification)
	mergeTelemetry(&cfg.Telemetry, patch.Telemetry)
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
	if src.BatchMaxFiles != nil {
		dst.BatchMaxFiles = *src.BatchMaxFiles
	}
	if src.BatchMaxLines != nil {
		dst.BatchMaxLines = *src.BatchMaxLines
	}
	if src.BatchSpilloverInlineMaxLines != nil {
		dst.BatchSpilloverInlineMaxLines = *src.BatchSpilloverInlineMaxLines
	}
	if src.KeepRunnerSessions != nil {
		dst.KeepRunnerSessions = *src.KeepRunnerSessions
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

// DefaultLensModelForID returns the built-in DefaultRunner ("agy") model for lens id.
func DefaultLensModelForID(id string) string {
	if id == "architecture" {
		return DefaultArchitectureModel
	}
	return DefaultLensModel
}

// DefaultModelForRunner returns fallbackModel when runnerName equals DefaultRunner
// and hasCommand is false, or "" otherwise.
func DefaultModelForRunner(runnerName, fallbackModel string, hasCommand bool) string {
	if !hasCommand && strings.TrimSpace(runnerName) == DefaultRunner {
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
	nextRunner := strings.TrimSpace(*in.NewRunner)
	if nextRunner == strings.TrimSpace(in.PrevRunner) {
		return in.PrevModel
	}
	return DefaultModelForRunner(nextRunner, in.DefaultFor, false)
}

func mergeLeadReviewer(dst *LeadReviewerConfig, src *leadReviewerConfigPatch) {
	if src == nil {
		return
	}
	dst.Model = ReconcileRunnerModel(ModelPatchInput{
		PrevRunner: dst.Runner,
		PrevModel:  dst.Model,
		NewRunner:  src.Runner,
		NewModel:   src.Model,
		DefaultFor: DefaultLeadModel,
	})
	if src.Runner != nil {
		dst.Runner = *src.Runner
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
	dst.Model = ReconcileRunnerModel(ModelPatchInput{
		PrevRunner: dst.Runner,
		PrevModel:  dst.Model,
		NewRunner:  src.Runner,
		NewModel:   src.Model,
		DefaultFor: DefaultLensModelForID(id),
		HadCommand: hadCmd,
		HasCommand: hasCmd,
	})
	if src.Runner != nil {
		dst.Runner = *src.Runner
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
