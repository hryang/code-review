// Package config loads layered cr configuration and maintains local .review/.gitignore rules.
package config

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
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
	// DefaultRebuttalRejectLimit escalates a Finding after this many rejected Rebuttals.
	DefaultRebuttalRejectLimit = 2
	// DefaultStalledFixLimit escalates a Finding after this many stalled fix attempts.
	DefaultStalledFixLimit = 3
	// DefaultConcurrency limits concurrent Review Lens executions.
	DefaultConcurrency = 4
	// DefaultLeadTimeout is the default timeout for Lead Reviewer invocations.
	DefaultLeadTimeout = 120 * time.Second
	// DefaultLensTimeout is the default timeout for Review Lens invocations.
	DefaultLensTimeout = 90 * time.Second
	// DefaultVerificationTimeout is the default timeout for verification commands.
	DefaultVerificationTimeout = 90 * time.Second
	// DefaultRunner is the default external Agent CLI runner.
	DefaultRunner = "agy"
	// DefaultTelemetryMaxFileBytes rotates telemetry JSONL files at 20 MiB.
	DefaultTelemetryMaxFileBytes = 20971520
)

const (
	reviewDirName    = ".review"
	configFileName   = "config.yaml"
	gitignoreName    = ".gitignore"
	userConfigSubdir = ".config/cr"
)

var defaultGitignoreEntries = []string{
	"sessions/",
	"candidates/",
	"stats/",
	"*.lock",
}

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
	MaxRounds             int     `yaml:"max_rounds"`
	HeavyRewriteRatio     float64 `yaml:"heavy_rewrite_ratio"`
	MaxUntrackedFileBytes int64   `yaml:"max_untracked_file_bytes"`
	RebuttalRejectLimit   int     `yaml:"rebuttal_reject_limit"`
	StalledFixLimit       int     `yaml:"stalled_fix_limit"`
}

// LeadReviewerConfig configures the Lead Reviewer Runner, model, and timeout.
type LeadReviewerConfig struct {
	Runner  string   `yaml:"runner"`
	Model   string   `yaml:"model"`
	Timeout Duration `yaml:"timeout"`
}

// LensConfig configures a single Review Lens or native review command.
type LensConfig struct {
	Enabled     bool                      `yaml:"enabled"`
	Always      bool                      `yaml:"always"`
	Paths       []string                  `yaml:"paths"`
	Source      protocol.LensSourceConfig `yaml:"source"`
	Skill       string                    `yaml:"skill"`
	AxisFocus   string                    `yaml:"axis_focus"`
	SandboxMode protocol.SandboxMode      `yaml:"sandbox_mode"`
	Runner      string                    `yaml:"runner"`
	Model       string                    `json:"model"        yaml:"model"`
	Timeout     Duration                  `yaml:"timeout"`
	Command     []string                  `yaml:"command"`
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
	MaxRounds             *int     `yaml:"max_rounds"`
	HeavyRewriteRatio     *float64 `yaml:"heavy_rewrite_ratio"`
	MaxUntrackedFileBytes *int64   `yaml:"max_untracked_file_bytes"`
	RebuttalRejectLimit   *int     `yaml:"rebuttal_reject_limit"`
	StalledFixLimit       *int     `yaml:"stalled_fix_limit"`
}

type leadReviewerConfigPatch struct {
	Runner  *string   `yaml:"runner"`
	Model   *string   `yaml:"model"`
	Timeout *Duration `yaml:"timeout"`
}

type lensConfigPatch struct {
	Enabled     *bool                      `yaml:"enabled"`
	Always      *bool                      `yaml:"always"`
	Paths       *[]string                  `yaml:"paths"`
	Source      *protocol.LensSourceConfig `yaml:"source"`
	Skill       *string                    `yaml:"skill"`
	AxisFocus   *string                    `yaml:"axis_focus"`
	SandboxMode *protocol.SandboxMode      `yaml:"sandbox_mode"`
	Runner      *string                    `yaml:"runner"`
	Model       *string                    `yaml:"model"`
	Timeout     *Duration                  `yaml:"timeout"`
	Command     *[]string                  `yaml:"command"`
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

// Default returns a Config populated with built-in defaults and the 6 core Review Lenses.
func Default() Config {
	return Config{
		Version: protocol.SchemaVersion,
		Session: SessionConfig{
			MaxRounds:             DefaultMaxRounds,
			HeavyRewriteRatio:     DefaultHeavyRewriteRatio,
			MaxUntrackedFileBytes: DefaultMaxUntrackedFileBytes,
			RebuttalRejectLimit:   DefaultRebuttalRejectLimit,
			StalledFixLimit:       DefaultStalledFixLimit,
		},
		SpecPaths:   []string{},
		Concurrency: DefaultConcurrency,
		LeadReviewer: LeadReviewerConfig{
			Runner:  DefaultRunner,
			Model:   "",
			Timeout: Duration(DefaultLeadTimeout),
		},
		Lenses: map[string]LensConfig{
			"spec": {
				Enabled:     true,
				Always:      true,
				Source:      protocol.LensSourceAuto,
				Skill:       "code-review",
				AxisFocus:   "spec",
				SandboxMode: protocol.SandboxRepoReadOnly,
				Runner:      DefaultRunner,
				Timeout:     Duration(DefaultLensTimeout),
			},
			"standards": {
				Enabled:     true,
				Always:      true,
				Source:      protocol.LensSourceAuto,
				Skill:       "code-review",
				AxisFocus:   "standards",
				SandboxMode: protocol.SandboxRepoReadOnly,
				Runner:      DefaultRunner,
				Timeout:     Duration(DefaultLensTimeout),
			},
			"correctness": {
				Enabled:     true,
				Always:      true,
				Source:      protocol.LensSourceAuto,
				SandboxMode: protocol.SandboxRepoReadOnly,
				Runner:      DefaultRunner,
				Timeout:     Duration(DefaultLensTimeout),
			},
			"simplification": {
				Enabled:     true,
				Always:      true,
				Source:      protocol.LensSourceAuto,
				SandboxMode: protocol.SandboxRepoReadOnly,
				Runner:      DefaultRunner,
				Timeout:     Duration(DefaultLensTimeout),
			},
			"verification": {
				Enabled:     true,
				Always:      true,
				Source:      protocol.LensSourceAuto,
				SandboxMode: protocol.SandboxEphemeralWorktreeExec,
				Runner:      DefaultRunner,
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
				Source:      protocol.LensSourceAuto,
				SandboxMode: protocol.SandboxRepoReadOnly,
				Runner:      DefaultRunner,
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

// Load merges built-in defaults, ~/.config/cr/config.yaml, and <repoRoot>/.review/config.yaml.
// Missing config files are ignored; malformed YAML returns an error.
func Load(repoRoot, homeDir string) (Config, error) {
	cfg := Default()

	var paths []string
	if homeDir != "" {
		paths = append(paths, filepath.Join(homeDir, userConfigSubdir, configFileName))
	}
	if repoRoot != "" {
		paths = append(paths, filepath.Join(repoRoot, reviewDirName, configFileName))
	}

	for _, p := range paths {
		if err := applyFile(&cfg, p); err != nil {
			return Config{}, err
		}
	}

	return cfg, nil
}

func applyFile(cfg *Config, filePath string) error {
	cleanPath := filepath.Clean(filePath)
	data, err := os.ReadFile(cleanPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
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
}

func mergeLeadReviewer(dst *LeadReviewerConfig, src *leadReviewerConfigPatch) {
	if src == nil {
		return
	}
	if src.Runner != nil {
		dst.Runner = *src.Runner
	}
	if src.Model != nil {
		dst.Model = *src.Model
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
				Source:      protocol.LensSourceAuto,
				SandboxMode: protocol.SandboxRepoReadOnly,
				Timeout:     Duration(DefaultLensTimeout),
			}
		}
		applyLensPatch(&base, patch)
		dst[id] = base
	}
}

func applyLensPatch(dst *LensConfig, src *lensConfigPatch) {
	if src.Enabled != nil {
		dst.Enabled = *src.Enabled
	}
	if src.Always != nil {
		dst.Always = *src.Always
	}
	if src.Paths != nil {
		dst.Paths = append([]string{}, (*src.Paths)...)
	}
	if src.Source != nil {
		dst.Source = *src.Source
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
	if src.Runner != nil {
		dst.Runner = *src.Runner
	}
	if src.Model != nil {
		dst.Model = *src.Model
	}
	if src.Timeout != nil {
		dst.Timeout = *src.Timeout
	}
	if src.Command != nil {
		dst.Command = append([]string{}, (*src.Command)...)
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

// EnsureLocalGitignore idempotently ensures <repoRoot>/.review/.gitignore contains
// entries ignoring local runtime state (sessions/, candidates/, stats/, *.lock).
func EnsureLocalGitignore(repoRoot string) error {
	reviewDir := filepath.Clean(filepath.Join(repoRoot, reviewDirName))
	if err := os.MkdirAll(reviewDir, 0o750); err != nil {
		return fmt.Errorf("create %s: %w", reviewDir, err)
	}

	gitignorePath := filepath.Join(reviewDir, gitignoreName)
	existingBytes, err := os.ReadFile(gitignorePath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read %s: %w", gitignorePath, err)
	}

	existingContent := string(existingBytes)
	present := make(map[string]bool)
	for line := range strings.SplitSeq(existingContent, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" {
			present[trimmed] = true
		}
	}

	var missing []string
	for _, entry := range defaultGitignoreEntries {
		if !present[entry] {
			missing = append(missing, entry)
		}
	}

	if len(missing) == 0 && err == nil {
		return nil
	}

	var b strings.Builder
	b.WriteString(existingContent)
	if existingContent != "" && !strings.HasSuffix(existingContent, "\n") {
		b.WriteByte('\n')
	}
	for _, entry := range missing {
		b.WriteString(entry)
		b.WriteByte('\n')
	}

	return writeFileAtomic(gitignorePath, []byte(b.String()))
}

func writeFileAtomic(destPath string, data []byte) error {
	dir := filepath.Dir(destPath)
	tmp, err := os.CreateTemp(dir, ".gitignore.tmp-*")
	if err != nil {
		return fmt.Errorf("create temp file in %s: %w", dir, err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp file %s: %w", tmpName, err)
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp file %s: %w", tmpName, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp file %s: %w", tmpName, err)
	}
	if err := os.Rename(tmpName, destPath); err != nil {
		return fmt.Errorf("rename %s to %s: %w", tmpName, destPath, err)
	}
	cleanup = false
	return nil
}
