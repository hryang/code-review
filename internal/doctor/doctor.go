// Package doctor implements pure read-only environment diagnostics for cr doctor.
package doctor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/lens"
	"github.com/hryang/code-review/internal/memory"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/runner"
	"github.com/hryang/code-review/internal/statefs"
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
	maxDetailBytes      = 512
	probeDirPattern     = ".cr-doctor-probe-*"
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
	if o.LookPath == nil {
		o.LookPath = exec.LookPath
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
	checkStateAndSandbox(&report, o.CRHome)

	return report
}

func checkGit(ctx context.Context, report *Report, opts *Options) (statefs.Layout, bool) {
	gitPath, err := opts.LookPath("git")
	if err != nil {
		report.add(
			CategoryGit,
			"git_binary",
			StatusError,
			"git binary not found on PATH: "+sanitizeDetail(err.Error()),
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
			sanitizeDetail(layoutErr.Error()),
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
			sanitizeDetail(err.Error()),
			"check --config path, CR_CONFIG, or <CR_HOME>/config.yaml syntax",
		)
		return config.Config{}, false
	}

	report.add(CategoryConfig, "config_load", StatusOK, "configuration loaded successfully", "")

	if errs := validateConfig(&cfg); len(errs) > 0 {
		report.add(
			CategoryConfig,
			"config_validate",
			StatusError,
			sanitizeDetail(strings.Join(errs, "; ")),
			"fix invalid configuration fields in <CR_HOME>/config.yaml or --config file",
		)
		return cfg, false
	}

	report.add(CategoryConfig, "config_validate", StatusOK, "all configuration fields are valid", "")
	return cfg, true
}

func validateConfig(cfg *config.Config) []string {
	var errs []string

	if cfg.Version != protocol.SchemaVersion {
		errs = append(errs, fmt.Sprintf("version must be %d, got %d", protocol.SchemaVersion, cfg.Version))
	}
	errs = append(errs, validateSessionConfig(&cfg.Session)...)
	if cfg.Concurrency <= 0 {
		errs = append(errs, fmt.Sprintf("concurrency must be > 0, got %d", cfg.Concurrency))
	}
	if strings.TrimSpace(cfg.LeadReviewer.Runner) == "" {
		errs = append(errs, "lead_reviewer.runner must not be empty")
	}
	if cfg.LeadReviewer.Timeout.Std() <= 0 {
		errs = append(errs, fmt.Sprintf("lead_reviewer.timeout must be > 0, got %s", cfg.LeadReviewer.Timeout.Std()))
	}
	if cfg.Verification.Timeout.Std() <= 0 {
		errs = append(errs, fmt.Sprintf("verification.timeout must be > 0, got %s", cfg.Verification.Timeout.Std()))
	}
	if cfg.Telemetry.MaxFileBytes <= 0 {
		errs = append(errs, fmt.Sprintf("telemetry.max_file_bytes must be > 0, got %d", cfg.Telemetry.MaxFileBytes))
	}

	lensIDs := make([]string, 0, len(cfg.Lenses))
	for id := range cfg.Lenses {
		lensIDs = append(lensIDs, id)
	}
	slices.Sort(lensIDs)

	for _, id := range lensIDs {
		l := cfg.Lenses[id]
		errs = append(errs, validateLensConfig(id, &l)...)
	}

	return errs
}

func validateSessionConfig(s *config.SessionConfig) []string {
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
	return errs
}

func validateLensConfig(id string, l *config.LensConfig) []string {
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

type runnerSet struct {
	names           []string
	isLead          map[string]bool
	isEnabledLens   map[string]bool
	enabledLensList []string
}

func collectRunners(cfg *config.Config) runnerSet {
	rs := runnerSet{
		isLead:        make(map[string]bool),
		isEnabledLens: make(map[string]bool),
	}
	seen := make(map[string]bool)
	addRunner := func(name string) {
		if name == "" || seen[name] {
			return
		}
		seen[name] = true
		rs.names = append(rs.names, name)
	}

	lead := strings.TrimSpace(cfg.LeadReviewer.Runner)
	if lead != "" {
		rs.isLead[lead] = true
		addRunner(lead)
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
		name := strings.TrimSpace(l.Runner)
		if name == "" {
			continue
		}
		if !rs.isEnabledLens[name] {
			rs.isEnabledLens[name] = true
			rs.enabledLensList = append(rs.enabledLensList, name)
		}
		addRunner(name)
	}
	return rs
}

func checkRunners(ctx context.Context, report *Report, cfg *config.Config, opts *Options) {
	rs := collectRunners(cfg)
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
		path, err := opts.LookPath(name)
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
			errMsg = sanitizeDetail(err.Error())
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
		probeRunners(ctx, report, rs.names, resolved, opts)
	}
}

func probeRunners(ctx context.Context, report *Report, names []string, resolved map[string]string, opts *Options) {
	factory := opts.RunnerFactory
	if factory == nil {
		factory = runner.NewByName
	}

	probeDir, err := statefs.NewTempDir(probeTempPattern)
	if err != nil {
		report.add(
			CategoryRunners,
			"runner_probe",
			StatusError,
			"failed to create temp directory for runner probe: "+sanitizeDetail(err.Error()),
			"check TMPDIR / os.TempDir() permissions",
		)
		return
	}
	defer func() { _ = statefs.RemoveTempDir(probeDir) }()

	for _, name := range names {
		if _, ok := resolved[name]; !ok {
			continue
		}
		probeOneRunner(ctx, report, name, probeDir, factory, opts.ProbeTimeout)
	}
}

func probeOneRunner(
	ctx context.Context,
	report *Report,
	name, probeDir string,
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
			fmt.Sprintf("runner %q unavailable for probe: %s", name, sanitizeDetail(err.Error())),
			fmt.Sprintf("verify runner %q is supported and configured properly", name),
		)
		return
	}

	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	_, runErr := r.Run(probeCtx, protocol.RunRequest{
		Role:        "doctor_probe",
		WorkDir:     probeDir,
		SandboxMode: protocol.SandboxRepoReadOnly,
		Prompt:      "Health check probe. Respond with OK.",
		Timeout:     timeout,
	})
	if runErr != nil {
		report.add(
			CategoryRunners,
			checkName,
			StatusError,
			fmt.Sprintf("runner %q probe failed: %s", name, sanitizeDetail(runErr.Error())),
			fmt.Sprintf("check %s authentication, API key, and network connectivity", name),
		)
		return
	}

	report.add(CategoryRunners, checkName, StatusOK, fmt.Sprintf("runner %q probe succeeded", name), "")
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
			sanitizeDetail(err.Error()),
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
				sanitizeDetail(w.Message),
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
			sanitizeDetail(err.Error()),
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
			sanitizeDetail(loadErr.Error()),
			"inspect malformed files under "+filepath.Join(layout.RepoStateDir, "precedents"),
		)
		return
	}

	for _, w := range warnings {
		hint := ""
		if w.Code == protocol.WarningOrphanPrecedentScope {
			hint = "run cr learn rm --orphans"
		}
		report.add(CategoryPrecedents, w.Code, StatusWarn, sanitizeDetail(w.Message), hint)
	}

	if uw := memory.UnpromotedWarning(precedents); uw != nil {
		report.add(
			CategoryPrecedents,
			protocol.WarningUnpromotedPrecedents,
			StatusWarn,
			sanitizeDetail(uw.Message),
			"promote into linter/canonical docs, then run cr learn rm <id>",
		)
	}

	if len(warnings) == 0 && len(precedents) == 0 {
		report.add(CategoryPrecedents, "precedents", StatusOK, "0 active precedents, no orphan scopes", "")
	}
}

func checkStateAndSandbox(report *Report, crHome string) {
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
		msg, err := probeDirWritable(target.dir)
		if err != nil {
			report.add(
				CategoryStateAndSandbox,
				target.name,
				StatusError,
				sanitizeDetail(err.Error()),
				fmt.Sprintf("ensure %s (or its nearest existing parent) is a writable directory", target.dir),
			)
			continue
		}
		report.add(CategoryStateAndSandbox, target.name, StatusOK, msg, "")
	}
}

func probeDirWritable(dir string) (string, error) {
	clean := filepath.Clean(dir)
	info, err := os.Stat(clean)
	if err == nil {
		if !info.IsDir() {
			return "", fmt.Errorf("%s exists but is not a directory", clean)
		}
		if probeErr := touchTempDir(clean); probeErr != nil {
			return "", fmt.Errorf("%s is not writable: %w", clean, probeErr)
		}
		return clean + " is writable", nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("stat %s: %w", clean, err)
	}

	ancestor, ancErr := findExistingAncestor(clean)
	if ancErr != nil {
		return "", fmt.Errorf("%s does not exist and no accessible parent found: %w", clean, ancErr)
	}
	if probeErr := touchTempDir(ancestor); probeErr != nil {
		return "", fmt.Errorf("%s does not exist and parent %s is not writable: %w", clean, ancestor, probeErr)
	}
	return fmt.Sprintf("%s does not exist yet; parent %s is writable", clean, ancestor), nil
}

func findExistingAncestor(dir string) (string, error) {
	cur := dir
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", fmt.Errorf("reached filesystem root without finding existing directory for %s", dir)
		}
		cur = parent
		info, err := os.Stat(cur)
		if err == nil {
			if !info.IsDir() {
				return "", fmt.Errorf("parent %s is not a directory", cur)
			}
			return cur, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
	}
}

func touchTempDir(dir string) error {
	tmp, err := os.MkdirTemp(dir, probeDirPattern)
	if err != nil {
		return err
	}
	return os.RemoveAll(tmp)
}

func sanitizeDetail(raw string) string {
	collapsed := strings.Join(strings.Fields(raw), " ")
	if len(collapsed) <= maxDetailBytes {
		return collapsed
	}
	const ellipsis = "..."
	cut := maxDetailBytes - len(ellipsis)
	for cut > 0 && !utf8.RuneStart(collapsed[cut]) {
		cut--
	}
	return strings.TrimRight(collapsed[:cut], " ") + ellipsis
}
