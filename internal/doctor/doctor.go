// Package doctor implements pure read-only environment diagnostics for cr doctor.
package doctor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/lens"
	"github.com/hryang/code-review/internal/memory"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/runner"
	"github.com/hryang/code-review/internal/statefs"
	"github.com/hryang/code-review/internal/verify"
)

const (
	// StatusOK indicates a diagnostic check passed.
	StatusOK = "ok"
	// StatusWarn indicates a non-fatal advisory warning.
	StatusWarn = "warn"
	// StatusError indicates a fatal environment or configuration error.
	StatusError = "error"

	// CategoryGit groups Git binary and workspace checks.
	CategoryGit = "git"
	// CategoryConfig groups configuration loading and validation checks.
	CategoryConfig = "config"
	// CategoryRunners groups Runner binary availability and optional live probes.
	CategoryRunners = "runners"
	// CategoryLenses groups Review Lens resolution and compatibility checks.
	CategoryLenses = "lenses"
	// CategoryPrecedents groups read-only local Precedent health checks.
	CategoryPrecedents = "precedents"
	// CategoryStateAndSandbox groups temp/CR_HOME/cache directory writability probes.
	CategoryStateAndSandbox = "state_and_sandbox"

	defaultProbeTimeout = 30 * time.Second
	probeTempPattern    = "cr-doctor-probe-*"
)

// Options configures a single read-only diagnostic Run.
type Options struct {
	RepoRoot      string
	HomeDir       string
	CRHome        string
	ConfigPath    string
	ProbeRunners  bool
	ProbeTimeout  time.Duration
	LookPath      func(file string) (string, error)
	RunnerFactory func(name string) (protocol.Runner, error)
	// SandboxProbe optionally overrides nested kernel sandbox detection in tests.
	SandboxProbe any
}

// Report is the strict snake_case JSON payload emitted by cr doctor --json.
type Report struct {
	SchemaVersion int     `json:"schema_version"`
	CRHome        string  `json:"cr_home"`
	RepoStateDir  string  `json:"repo_state_dir"`
	Checks        []Check `json:"checks"`
	Summary       Summary `json:"summary"`
}

// Check captures the outcome of one diagnostic item.
type Check struct {
	Category string `json:"category"`
	Name     string `json:"name"`
	Status   string `json:"status"`
	Message  string `json:"message"`
	Hint     string `json:"hint"`
}

// Summary aggregates Check counts by status.
type Summary struct {
	OK       int `json:"ok"`
	Warnings int `json:"warnings"`
	Errors   int `json:"errors"`
}

func (r *Report) add(category, name, status, message, hint string) {
	r.Checks = append(r.Checks, Check{
		Category: category,
		Name:     name,
		Status:   status,
		Message:  message,
		Hint:     hint,
	})
	switch status {
	case StatusOK:
		r.Summary.OK++
	case StatusWarn:
		r.Summary.Warnings++
	case StatusError:
		r.Summary.Errors++
	}
}

// Run executes all six diagnostic categories in fixed order without modifying
// repository files, precedent files, or configuration files.
func Run(ctx context.Context, opts *Options) Report {
	var o Options
	if opts != nil {
		o = *opts
	}
	if o.ProbeTimeout <= 0 {
		o.ProbeTimeout = defaultProbeTimeout
	}

	report := Report{
		SchemaVersion: protocol.SchemaVersion,
		CRHome:        o.CRHome,
		Checks:        make([]Check, 0),
	}

	layout, hasLayout := checkGit(ctx, &report, &o)
	if hasLayout {
		report.RepoStateDir = layout.RepoStateDir
	}

	cfg, cfgLoaded := checkConfig(&report, &o)
	if cfgLoaded {
		checkRunners(ctx, &report, &cfg, &o)
		checkLenses(&report, &cfg, &o)
	}
	checkPrecedents(&report, &layout, hasLayout)
	checkStateAndSandbox(&report, o.CRHome, o.RepoRoot, o.SandboxProbe)

	return report
}

func checkGit(ctx context.Context, report *Report, opts *Options) (statefs.Layout, bool) {
	lookPath := opts.LookPath
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	gitPath, err := lookPath("git")
	if err != nil {
		report.add(
			CategoryGit,
			"git_binary",
			StatusError,
			"git binary not found on PATH: "+runner.SanitizeErrorDetail(err.Error()),
			"install git and ensure it is available on PATH",
		)
		return statefs.Layout{}, false
	}
	report.add(CategoryGit, "git_binary", StatusOK, "git binary found at "+gitPath, "")

	if strings.TrimSpace(opts.CRHome) == "" {
		report.add(
			CategoryGit,
			"git_workspace",
			StatusError,
			"CR_HOME could not be resolved",
			"set CR_HOME or ensure HOME is set",
		)
		return statefs.Layout{}, false
	}

	layout, layoutErr := statefs.ResolveLayout(ctx, opts.CRHome, opts.RepoRoot)
	if layoutErr != nil {
		report.add(
			CategoryGit,
			"git_workspace",
			StatusError,
			runner.SanitizeErrorDetail(layoutErr.Error()),
			"run cr doctor inside a valid Git repository or worktree",
		)
		return statefs.Layout{}, false
	}

	report.add(CategoryGit, "git_workspace", StatusOK, "valid git workspace: "+layout.RepoRoot, "")
	report.add(CategoryGit, "git_common_dir", StatusOK, "git common dir resolved: "+layout.GitCommonDir, "")
	return layout, true
}

func checkConfig(report *Report, opts *Options) (config.Config, bool) {
	cfg, err := config.Load(config.LoadOptions{
		CRHome:     opts.CRHome,
		ConfigPath: opts.ConfigPath,
	})
	if err != nil {
		report.add(
			CategoryConfig,
			"config_load",
			StatusError,
			runner.SanitizeErrorDetail(err.Error()),
			"check --config path, CR_CONFIG, or <CR_HOME>/config.yaml syntax",
		)
		return config.Config{}, false
	}

	report.add(CategoryConfig, "config_load", StatusOK, "configuration loaded successfully", "")

	if errs := cfg.Validate(); len(errs) > 0 {
		report.add(
			CategoryConfig,
			"config_validate",
			StatusError,
			runner.SanitizeErrorDetail(strings.Join(errs, "; ")),
			"fix invalid configuration fields in <CR_HOME>/config.yaml or --config file",
		)
		return cfg, false
	}

	report.add(CategoryConfig, "config_validate", StatusOK, "all configuration fields are valid", "")
	checkClaudeEnvSecrets(report, &cfg)
	return cfg, true
}

var secretEnvKeyPattern = regexp.MustCompile(`(?i)(key|token|secret|password)`)

func checkClaudeEnvSecrets(report *Report, cfg *config.Config) {
	if cfg == nil {
		return
	}
	keys := make([]string, 0, len(cfg.Runners.Claude.Env))
	for key := range cfg.Runners.Claude.Env {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		if !secretEnvKeyPattern.MatchString(key) {
			continue
		}
		report.add(
			CategoryConfig,
			"runners_claude_env_secret:"+key,
			StatusWarn,
			fmt.Sprintf("runners.claude.env key %q looks like a literal secret; reference a host environment variable via runners.claude.api_key_env instead", key),
			"remove the literal secret from config.yaml and set runners.claude.api_key_env to the host environment variable name",
		)
	}
}

type runnerSet struct {
	names           []string
	isLead          map[string]bool
	isEnabledLens   map[string]bool
	enabledLensList []string
	models          map[string][]string
}

func collectRunners(cfg *config.Config, opts *Options) runnerSet {
	rs := runnerSet{
		isLead:        make(map[string]bool),
		isEnabledLens: make(map[string]bool),
		models:        make(map[string][]string),
	}
	seen := make(map[string]bool)
	addRunnerModel := func(name, model string) {
		name = config.CanonicalRunnerName(name)
		if name == "" {
			return
		}
		if !seen[name] {
			seen[name] = true
			rs.names = append(rs.names, name)
		}
		trimmedModel := strings.TrimSpace(model)
		if !slices.Contains(rs.models[name], trimmedModel) {
			rs.models[name] = append(rs.models[name], trimmedModel)
		}
	}

	lead := config.CanonicalRunnerName(cfg.LeadReviewer.Runner)
	if lead != "" {
		rs.isLead[lead] = true
		addRunnerModel(lead, cfg.LeadReviewer.Model)
	}

	collectEnabledLensRunners(&rs, cfg, opts, addRunnerModel)
	return rs
}

func collectEnabledLensRunners(rs *runnerSet, cfg *config.Config, opts *Options, add func(name, model string)) {
	recordLens := func(name, model string) {
		name = config.CanonicalRunnerName(name)
		if name == "" {
			return
		}
		if !rs.isEnabledLens[name] {
			rs.isEnabledLens[name] = true
			rs.enabledLensList = append(rs.enabledLensList, name)
		}
		add(name, model)
	}

	if opts != nil && strings.TrimSpace(opts.RepoRoot) != "" {
		if resolvedLenses, err := lens.ResolveAll(opts.RepoRoot, opts.HomeDir, opts.CRHome, cfg); err == nil {
			for i := range resolvedLenses {
				l := &resolvedLenses[i]
				if !l.Enabled || l.ResolvedSource == protocol.LensResolvedNativeCmd || len(l.Command) > 0 {
					continue
				}
				recordLens(strings.TrimSpace(l.Runner), l.Model)
			}
			return
		}
	}

	lensIDs := make([]string, 0, len(cfg.Lenses))
	for id := range cfg.Lenses {
		lensIDs = append(lensIDs, id)
	}
	slices.Sort(lensIDs)

	for _, id := range lensIDs {
		l := cfg.Lenses[id]
		if !l.Enabled || len(l.Command) > 0 {
			continue
		}
		recordLens(strings.TrimSpace(l.Runner), l.Model)
	}
}

func checkRunners(ctx context.Context, report *Report, cfg *config.Config, opts *Options) {
	rs := collectRunners(cfg, opts)
	if len(rs.names) == 0 {
		report.add(
			CategoryRunners,
			"runners",
			StatusError,
			"no runners configured for lead_reviewer or enabled lenses",
			"configure lead_reviewer.runner in <CR_HOME>/config.yaml",
		)
		return
	}

	resolved := make(map[string]string, len(rs.names))
	lookErrs := make(map[string]error)
	enabledLensFound := 0
	for _, name := range rs.names {
		path, err := resolveRunnerBinary(name, opts.LookPath)
		if err != nil {
			lookErrs[name] = err
			continue
		}
		resolved[name] = path
		if rs.isEnabledLens[name] {
			enabledLensFound++
		}
	}

	allEnabledMissing := len(rs.enabledLensList) > 0 && enabledLensFound == 0
	for _, name := range rs.names {
		checkName := "runner:" + name
		if path, ok := resolved[name]; ok {
			report.add(CategoryRunners, checkName, StatusOK, fmt.Sprintf("runner binary %q found at %s", name, path), "")
			continue
		}
		errMsg := "executable not found"
		if err := lookErrs[name]; err != nil {
			errMsg = runner.SanitizeErrorDetail(err.Error())
		}
		if rs.isLead[name] || allEnabledMissing {
			role := "enabled lens"
			if rs.isLead[name] {
				role = "lead_reviewer"
			}
			report.add(
				CategoryRunners,
				checkName,
				StatusError,
				fmt.Sprintf("%s runner binary %q not found on PATH: %s", role, name, errMsg),
				fmt.Sprintf("install %q or update runner configuration in <CR_HOME>/config.yaml", name),
			)
			continue
		}
		report.add(
			CategoryRunners,
			checkName,
			StatusWarn,
			fmt.Sprintf("optional lens runner binary %q not found on PATH: %s", name, errMsg),
			fmt.Sprintf("install %q or switch/disable lenses referencing it", name),
		)
	}

	if opts.ProbeRunners {
		probeRunners(ctx, report, &rs, resolved, opts, cfg)
	}
}

func resolveRunnerBinary(name string, lookPath func(string) (string, error)) (string, error) {
	if lookPath == nil {
		return runner.ResolveBinary(name)
	}
	if runner.CanonicalName(name) == runner.RunnerNameQoder {
		for _, candidate := range []string{runner.DefaultQoderCLIBinary, runner.FallbackQoderBinary} {
			if path, err := lookPath(candidate); err == nil {
				return path, nil
			}
		}
		return "", fmt.Errorf("%w: neither %q nor %q found in PATH", runner.ErrRunnerUnavailable, runner.DefaultQoderCLIBinary, runner.FallbackQoderBinary)
	}
	return lookPath(name)
}

func probeRunners(ctx context.Context, report *Report, rs *runnerSet, resolved map[string]string, opts *Options, cfg *config.Config) {
	factory := opts.RunnerFactory
	if factory == nil {
		if cfg != nil {
			factory = runner.NewFactory(cfg.Runners.Claude.ClaudeOptions())
		} else {
			factory = runner.NewByName
		}
	}

	probeDir, err := statefs.NewTempDir(probeTempPattern)
	if err != nil {
		report.add(
			CategoryRunners,
			"runner_probe",
			StatusError,
			"failed to create temp directory for runner probe: "+runner.SanitizeErrorDetail(err.Error()),
			"check TMPDIR / os.TempDir() permissions",
		)
		return
	}
	defer func() { _ = statefs.RemoveTempDir(probeDir) }()

	for _, name := range rs.names {
		if _, ok := resolved[name]; !ok {
			continue
		}
		probeOneRunner(ctx, report, name, rs.models[name], probeDir, factory, opts.ProbeTimeout)
	}
}

func probeOneRunner(
	ctx context.Context,
	report *Report,
	name string,
	models []string,
	probeDir string,
	factory func(string) (protocol.Runner, error),
	timeout time.Duration,
) {
	checkName := "runner_probe:" + name
	r, err := factory(name)
	if err != nil {
		report.add(
			CategoryRunners,
			checkName,
			StatusError,
			fmt.Sprintf("runner %q unavailable for probe: %s", name, runner.SanitizeErrorDetail(err.Error())),
			fmt.Sprintf("verify runner %q is supported and configured properly", name),
		)
		return
	}

	if len(models) == 0 {
		models = []string{""}
	}

	var nonEmptyModels []string
	for _, model := range models {
		if model != "" {
			nonEmptyModels = append(nonEmptyModels, model)
		}
		probeCtx, cancel := context.WithTimeout(ctx, timeout)
		_, runErr := r.Run(probeCtx, protocol.RunRequest{
			Role:        "doctor_probe",
			WorkDir:     probeDir,
			SandboxMode: protocol.SandboxRepoReadOnly,
			Prompt:      "Health check probe. Respond with OK.",
			Model:       model,
			Timeout:     timeout,
			Ephemeral:   true,
		})
		cancel()
		if runErr != nil {
			msg := fmt.Sprintf("runner %q probe failed: %s", name, runner.SanitizeErrorDetail(runErr.Error()))
			if model != "" {
				msg = fmt.Sprintf("runner %q (model %q) probe failed: %s", name, model, runner.SanitizeErrorDetail(runErr.Error()))
			}
			report.add(
				CategoryRunners,
				checkName,
				StatusError,
				msg,
				fmt.Sprintf("check %s authentication, API key, and network connectivity", name),
			)
			return
		}
	}

	msg := fmt.Sprintf("runner %q probe succeeded", name)
	if len(nonEmptyModels) > 0 {
		msg = fmt.Sprintf("runner %q probe succeeded (models: %s)", name, strings.Join(nonEmptyModels, ", "))
	}
	report.add(CategoryRunners, checkName, StatusOK, msg, "")
}

func checkLenses(report *Report, cfg *config.Config, opts *Options) {
	if strings.TrimSpace(opts.RepoRoot) == "" {
		report.add(CategoryLenses, "lenses_resolve", StatusOK, "skipped (empty repo root)", "")
		return
	}

	resolved, err := lens.ResolveAll(opts.RepoRoot, opts.HomeDir, opts.CRHome, cfg)
	if err != nil {
		report.add(
			CategoryLenses,
			"lenses_resolve",
			StatusError,
			runner.SanitizeErrorDetail(err.Error()),
			"check configured \"skill:\" / \"command:\" paths in <CR_HOME>/config.yaml or remove \"skill:\" to use the built-in vendored baseline",
		)
		return
	}

	for i := range resolved {
		l := &resolved[i]
		msg := fmt.Sprintf("source=%s enabled=%t", l.ResolvedSource, l.Enabled)
		if l.OriginPath != "" {
			msg += " origin=" + l.OriginPath
		}
		report.add(CategoryLenses, "lens:"+l.ID, StatusOK, msg, "")

		for _, w := range l.CompatibilityWarnings {
			report.add(
				CategoryLenses,
				"lens:"+l.ID+":"+w.Code,
				StatusWarn,
				runner.SanitizeErrorDetail(w.Message),
				"runtime <cr_execution_override> mitigates this; remove \"skill:\" in <CR_HOME>/config.yaml (or <CR_HOME>/lenses/<id>.md) to use the built-in vendored baseline",
			)
		}
	}
}

func checkPrecedents(report *Report, layout *statefs.Layout, hasLayout bool) {
	if !hasLayout || layout == nil {
		report.add(CategoryPrecedents, "precedents", StatusOK, "skipped (no git workspace resolved)", "")
		return
	}

	stateRoot, err := statefs.OpenRepoRootReadOnly(*layout)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			report.add(CategoryPrecedents, "precedents", StatusOK, "no local precedent store yet (0 active precedents)", "")
			return
		}
		report.add(
			CategoryPrecedents,
			"precedents",
			StatusError,
			runner.SanitizeErrorDetail(err.Error()),
			"check permissions on "+layout.RepoStateDir,
		)
		return
	}
	defer func() { _ = stateRoot.Close() }()

	precedents, warnings, loadErr := memory.LoadPrecedents(stateRoot, layout.RepoRoot)
	if loadErr != nil {
		report.add(
			CategoryPrecedents,
			"precedents_load",
			StatusError,
			runner.SanitizeErrorDetail(loadErr.Error()),
			"inspect malformed files under "+filepath.Join(layout.RepoStateDir, "precedents"),
		)
		return
	}

	for _, w := range warnings {
		hint := ""
		if w.Code == protocol.WarningOrphanPrecedentScope {
			hint = "run cr learn rm --orphans"
		}
		report.add(CategoryPrecedents, w.Code, StatusWarn, runner.SanitizeErrorDetail(w.Message), hint)
	}

	if uw := memory.UnpromotedWarning(precedents); uw != nil {
		report.add(
			CategoryPrecedents,
			protocol.WarningUnpromotedPrecedents,
			StatusWarn,
			runner.SanitizeErrorDetail(uw.Message),
			"promote into linter/canonical docs, then run cr learn rm <id>",
		)
	}

	if len(warnings) == 0 && len(precedents) == 0 {
		report.add(CategoryPrecedents, "precedents", StatusOK, "0 active precedents, no orphan scopes", "")
	}
}

func checkStateAndSandbox(report *Report, crHome, repoRoot string, sandboxProbe any) {
	targets := []struct {
		name string
		dir  string
	}{
		{name: "temp_dir", dir: os.TempDir()},
		{name: "cr_home", dir: crHome},
		{name: "lens_cache_dir", dir: filepath.Join(crHome, "cache", "lenses")},
	}

	for _, target := range targets {
		if strings.TrimSpace(target.dir) == "" || (strings.TrimSpace(crHome) == "" && target.name != "temp_dir") {
			report.add(
				CategoryStateAndSandbox,
				target.name,
				StatusError,
				"directory path could not be resolved",
				"set CR_HOME or ensure HOME is configured",
			)
			continue
		}
		msg, err := probeDirWritable(target.dir, crHome, repoRoot)
		if err != nil {
			report.add(
				CategoryStateAndSandbox,
				target.name,
				StatusError,
				runner.SanitizeErrorDetail(err.Error()),
				fmt.Sprintf("ensure %s (or its nearest existing parent) is a writable directory outside the reviewed repository", target.dir),
			)
			continue
		}
		report.add(CategoryStateAndSandbox, target.name, StatusOK, msg, "")
	}

	checkNestedKernelSandbox(report, sandboxProbe)
}

func checkNestedKernelSandbox(report *Report, sandboxProbe any) {
	result := verify.RunSandboxProbe(sandboxProbe)
	if result.Available {
		mechanism := strings.TrimSpace(result.Mechanism)
		if mechanism == "" {
			mechanism = "kernel sandbox"
		}
		report.add(
			CategoryStateAndSandbox,
			"kernel_sandbox",
			StatusOK,
			"nested kernel sandbox available ("+mechanism+")",
			"",
		)
		return
	}
	reason := strings.TrimSpace(result.Reason)
	if reason == "" {
		reason = "nested Seatbelt/bwrap probe failed"
	}
	report.add(
		CategoryStateAndSandbox,
		"kernel_sandbox",
		StatusWarn,
		"nested kernel sandbox (Seatbelt/bwrap) unavailable: "+runner.SanitizeErrorDetail(reason)+"; run from a native terminal",
		"run cr commands from a native terminal outside a restricted sandbox/container so macOS Seatbelt or Linux bwrap is available; ephemeral-worktree-exec verification remains fail-closed",
	)
}

func probeDirWritable(dir, crHome, repoRoot string) (string, error) {
	return statefs.ProbeStateDirWritable(dir, crHome, repoRoot)
}
