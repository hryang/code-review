package doctor

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hryang/code-review/internal/memory"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/runner"
	"github.com/hryang/code-review/internal/testutil"
)

func fakeLookPath(available map[string]string) func(string) (string, error) {
	return func(name string) (string, error) {
		if path, ok := available[name]; ok {
			return path, nil
		}
		return "", exec.ErrNotFound
	}
}

func TestRunHealthyRepo(t *testing.T) {
	fx := testutil.NewRepoFixture(t)
	snap := fx.SnapshotRealGitState()

	report := Run(t.Context(), &Options{
		RepoRoot: fx.RepoDir,
		HomeDir:  fx.HomeDir,
		CRHome:   fx.CRHome,
		LookPath: fakeLookPath(map[string]string{
			"git": "/usr/bin/git",
			"agy": "/usr/local/bin/agy",
		}),
	})

	if report.SchemaVersion != protocol.SchemaVersion {
		t.Errorf("schema_version = %d, want %d", report.SchemaVersion, protocol.SchemaVersion)
	}
	if report.CRHome != fx.CRHome {
		t.Errorf("cr_home = %q, want %q", report.CRHome, fx.CRHome)
	}
	if report.RepoStateDir != fx.RepoStateDir() {
		t.Errorf("repo_state_dir = %q, want %q", report.RepoStateDir, fx.RepoStateDir())
	}
	if report.Summary.Errors != 0 {
		t.Fatalf("expected 0 errors, got %d; checks=%+v", report.Summary.Errors, report.Checks)
	}
	if report.Summary.Warnings != 0 {
		t.Fatalf("expected 0 warnings, got %d; checks=%+v", report.Summary.Warnings, report.Checks)
	}

	seenCats := make(map[string]bool)
	for _, c := range report.Checks {
		seenCats[c.Category] = true
	}
	for _, want := range []string{
		CategoryGit,
		CategoryConfig,
		CategoryRunners,
		CategoryLenses,
		CategoryPrecedents,
		CategoryStateAndSandbox,
	} {
		if !seenCats[want] {
			t.Errorf("missing category %q in report", want)
		}
	}

	fx.AssertWorkspaceUntouched(snap)
}

func TestRunNonGitDir(t *testing.T) {
	dir := t.TempDir()
	crHome := t.TempDir()
	homeDir := t.TempDir()

	report := Run(t.Context(), &Options{
		RepoRoot: dir,
		HomeDir:  homeDir,
		CRHome:   crHome,
		LookPath: fakeLookPath(map[string]string{
			"git": "/usr/bin/git",
			"agy": "/usr/local/bin/agy",
		}),
	})

	if report.RepoStateDir != "" {
		t.Errorf("expected empty repo_state_dir outside git repo, got %q", report.RepoStateDir)
	}
	if report.Summary.Errors == 0 {
		t.Fatalf("expected git error outside repo, got checks=%+v", report.Checks)
	}
	if !hasCheck(report.Checks, CategoryGit, "git_workspace", StatusError) {
		t.Errorf("missing git_workspace error check: %+v", report.Checks)
	}
	if !hasCheck(report.Checks, CategoryConfig, "config_load", StatusOK) {
		t.Errorf("expected config check to still succeed: %+v", report.Checks)
	}
	if !hasCheck(report.Checks, CategoryStateAndSandbox, "cr_home", StatusOK) {
		t.Errorf("expected state_and_sandbox check to still succeed: %+v", report.Checks)
	}
}

func TestRunRunnerAvailability(t *testing.T) {
	t.Run("missing lead_reviewer is error", func(t *testing.T) {
		fx := testutil.NewRepoFixture(t)
		report := Run(t.Context(), &Options{
			RepoRoot: fx.RepoDir,
			HomeDir:  fx.HomeDir,
			CRHome:   fx.CRHome,
			LookPath: fakeLookPath(map[string]string{"git": "/usr/bin/git"}),
		})
		if report.Summary.Errors == 0 {
			t.Fatalf("expected error for missing lead_reviewer binary")
		}
		if !hasCheck(report.Checks, CategoryRunners, "runner:agy", StatusError) {
			t.Errorf("expected runner:agy error, got %+v", report.Checks)
		}
	})

	t.Run("all enabled lens runners missing is error", func(t *testing.T) {
		fx := testutil.NewRepoFixture(t)
		fx.WriteConfig(`
lead_reviewer:
  runner: agy
lenses:
  spec:
    runner: codex
  standards:
    runner: codex
  architecture:
    runner: codex
  correctness:
    runner: codex
  simplification:
    runner: codex
  verification:
    runner: codex
  security:
    runner: codex
`)
		report := Run(t.Context(), &Options{
			RepoRoot: fx.RepoDir,
			HomeDir:  fx.HomeDir,
			CRHome:   fx.CRHome,
			LookPath: fakeLookPath(map[string]string{
				"git": "/usr/bin/git",
				"agy": "/usr/local/bin/agy",
			}),
		})
		if report.Summary.Errors == 0 {
			t.Fatalf("expected error when all enabled lens runners are missing")
		}
		if !hasCheck(report.Checks, CategoryRunners, "runner:codex", StatusError) {
			t.Errorf("expected runner:codex error, got %+v", report.Checks)
		}
	})

	t.Run("only optional lens runner missing is warn", func(t *testing.T) {
		fx := testutil.NewRepoFixture(t)
		fx.WriteConfig(`
lenses:
  security:
    runner: codex
`)
		report := Run(t.Context(), &Options{
			RepoRoot: fx.RepoDir,
			HomeDir:  fx.HomeDir,
			CRHome:   fx.CRHome,
			LookPath: fakeLookPath(map[string]string{
				"git": "/usr/bin/git",
				"agy": "/usr/local/bin/agy",
			}),
		})
		if report.Summary.Errors != 0 {
			t.Fatalf("expected 0 errors, got %d; checks=%+v", report.Summary.Errors, report.Checks)
		}
		if !hasCheck(report.Checks, CategoryRunners, "runner:codex", StatusWarn) {
			t.Errorf("expected runner:codex warn, got %+v", report.Checks)
		}
	})

	t.Run("qoder and qodercli deduplicate and resolve qodercli first", func(t *testing.T) {
		fx := testutil.NewRepoFixture(t)
		fx.WriteConfig(`
lead_reviewer:
  runner: qoder
lenses:
  spec:
    runner: qoder
  standards:
    runner: qodercli
    model: qoder-std
  correctness:
    runner: QODERCLI
    model: qoder-std
`)
		report := Run(t.Context(), &Options{
			RepoRoot: fx.RepoDir,
			HomeDir:  fx.HomeDir,
			CRHome:   fx.CRHome,
			LookPath: fakeLookPath(map[string]string{
				"git":      "/usr/bin/git",
				"agy":      "/usr/local/bin/agy",
				"qodercli": "/opt/bin/qodercli",
				"qoder":    "/opt/bin/qoder",
			}),
		})
		if report.Summary.Errors != 0 {
			t.Fatalf("expected 0 errors, got %d; checks=%+v", report.Summary.Errors, report.Checks)
		}
		qoderChecks := 0
		for _, c := range report.Checks {
			if c.Category == CategoryRunners && (c.Name == "runner:qoder" || c.Name == "runner:qodercli") {
				qoderChecks++
			}
		}
		if qoderChecks != 1 {
			t.Fatalf("expected exactly 1 canonical runner:qoder check, got %d; checks=%+v", qoderChecks, report.Checks)
		}
		qCheck := findCheck(report.Checks, CategoryRunners, "runner:qoder")
		if qCheck == nil || qCheck.Status != StatusOK || !strings.Contains(qCheck.Message, "/opt/bin/qodercli") {
			t.Fatalf("expected runner:qoder OK pointing to qodercli, got %+v", qCheck)
		}
	})

	t.Run("qoder resolves fallback qoder binary and reports both missing", func(t *testing.T) {
		fx := testutil.NewRepoFixture(t)
		fx.WriteConfig("lead_reviewer:\n  runner: qodercli\n")

		fallbackReport := Run(t.Context(), &Options{
			RepoRoot: fx.RepoDir,
			HomeDir:  fx.HomeDir,
			CRHome:   fx.CRHome,
			LookPath: fakeLookPath(map[string]string{
				"git":   "/usr/bin/git",
				"agy":   "/usr/local/bin/agy",
				"qoder": "/usr/local/bin/qoder",
			}),
		})
		qCheck := findCheck(fallbackReport.Checks, CategoryRunners, "runner:qoder")
		if qCheck == nil || qCheck.Status != StatusOK || !strings.Contains(qCheck.Message, "/usr/local/bin/qoder") {
			t.Fatalf("expected fallback runner:qoder OK, got %+v", qCheck)
		}

		missingReport := Run(t.Context(), &Options{
			RepoRoot: fx.RepoDir,
			HomeDir:  fx.HomeDir,
			CRHome:   fx.CRHome,
			LookPath: fakeLookPath(map[string]string{
				"git": "/usr/bin/git",
				"agy": "/usr/local/bin/agy",
			}),
		})
		mCheck := findCheck(missingReport.Checks, CategoryRunners, "runner:qoder")
		if mCheck == nil || mCheck.Status != StatusError || !strings.Contains(mCheck.Message, "qodercli") || !strings.Contains(mCheck.Message, "qoder") {
			t.Fatalf("expected missing runner:qoder error mentioning both binaries, got %+v", mCheck)
		}
	})
}

func TestRunProbeRunners(t *testing.T) {
	t.Run("probe failure sanitizes error", func(t *testing.T) {
		fx := testutil.NewRepoFixture(t)
		runnerStub := testutil.NewScriptedRunner()
		runnerStub.SetDefault(testutil.ScriptedResponse{
			Err: errors.New("401 InvalidApiKey\n  detail line  "),
		})

		report := Run(t.Context(), &Options{
			RepoRoot:     fx.RepoDir,
			HomeDir:      fx.HomeDir,
			CRHome:       fx.CRHome,
			ProbeRunners: true,
			LookPath: fakeLookPath(map[string]string{
				"git": "/usr/bin/git",
				"agy": "/usr/local/bin/agy",
			}),
			RunnerFactory: func(_ string) (protocol.Runner, error) {
				return runnerStub, nil
			},
		})
		if report.Summary.Errors == 0 {
			t.Fatalf("expected probe error, got checks=%+v", report.Checks)
		}
		c := findCheck(report.Checks, CategoryRunners, "runner_probe:agy")
		if c == nil || c.Status != StatusError {
			t.Fatalf("expected runner_probe:agy error, got %+v", c)
		}
		if !strings.Contains(c.Message, "401 InvalidApiKey detail line") {
			t.Errorf("expected sanitized message, got %q", c.Message)
		}
		if strings.Contains(c.Message, "\n") {
			t.Errorf("expected single-line message, got %q", c.Message)
		}
		reqs := runnerStub.Requests()
		if len(reqs) != 1 {
			t.Fatalf("expected 1 probe call (short-circuit on first failure), got %d", len(reqs))
		}
		if reqs[0].SandboxMode != protocol.SandboxRepoReadOnly {
			t.Errorf("probe sandbox_mode = %q, want %q", reqs[0].SandboxMode, protocol.SandboxRepoReadOnly)
		}
		if reqs[0].Model != "gemini-4-carbon-medium" || !reqs[0].Ephemeral {
			t.Errorf("probe model/ephemeral = %q/%t, want gemini-4-carbon-medium/true", reqs[0].Model, reqs[0].Ephemeral)
		}
	})

	t.Run("probe success deduplicates configured models", func(t *testing.T) {
		fx := testutil.NewRepoFixture(t)
		runnerStub := testutil.NewScriptedRunner()
		runnerStub.SetDefault(testutil.ScriptedResponse{
			Result: protocol.RunResult{Output: "OK"},
		})

		report := Run(t.Context(), &Options{
			RepoRoot:     fx.RepoDir,
			HomeDir:      fx.HomeDir,
			CRHome:       fx.CRHome,
			ProbeRunners: true,
			LookPath: fakeLookPath(map[string]string{
				"git": "/usr/bin/git",
				"agy": "/usr/local/bin/agy",
			}),
			RunnerFactory: func(_ string) (protocol.Runner, error) {
				return runnerStub, nil
			},
		})
		if report.Summary.Errors != 0 {
			t.Fatalf("expected 0 errors, got %d; checks=%+v", report.Summary.Errors, report.Checks)
		}
		if !hasCheck(report.Checks, CategoryRunners, "runner_probe:agy", StatusOK) {
			t.Errorf("expected runner_probe:agy ok, got %+v", report.Checks)
		}
		reqs := runnerStub.Requests()
		if len(reqs) != 3 {
			t.Fatalf("expected 3 deduplicated model probes, got %d", len(reqs))
		}
		if reqs[0].Model != "gemini-4-carbon-medium" || reqs[1].Model != "gemini-helium-high" || reqs[2].Model != "gemini-4-carbon-high" {
			t.Errorf("probe models = [%q, %q, %q], want [gemini-4-carbon-medium, gemini-helium-high, gemini-4-carbon-high]", reqs[0].Model, reqs[1].Model, reqs[2].Model)
		}
		if !reqs[0].Ephemeral || !reqs[1].Ephemeral || !reqs[2].Ephemeral {
			t.Errorf("expected Ephemeral=true on all probes, got [%t, %t, %t]", reqs[0].Ephemeral, reqs[1].Ephemeral, reqs[2].Ephemeral)
		}
	})

	t.Run("probe fails when secondary lens model fails", func(t *testing.T) {
		fx := testutil.NewRepoFixture(t)
		runnerStub := testutil.NewScriptedRunner()
		runnerStub.OnRoleFunc("doctor_probe", func(_ context.Context, req protocol.RunRequest, _ int) (protocol.RunResult, error) {
			if req.Model == "gemini-helium-high" {
				return protocol.RunResult{}, errors.New("model unavailable")
			}
			return protocol.RunResult{Output: "OK"}, nil
		})

		report := Run(t.Context(), &Options{
			RepoRoot:     fx.RepoDir,
			HomeDir:      fx.HomeDir,
			CRHome:       fx.CRHome,
			ProbeRunners: true,
			LookPath: fakeLookPath(map[string]string{
				"git": "/usr/bin/git",
				"agy": "/usr/local/bin/agy",
			}),
			RunnerFactory: func(_ string) (protocol.Runner, error) {
				return runnerStub, nil
			},
		})
		c := findCheck(report.Checks, CategoryRunners, "runner_probe:agy")
		if c == nil || c.Status != StatusError {
			t.Fatalf("expected runner_probe:agy error, got %+v", c)
		}
		if !strings.Contains(c.Message, "gemini-helium-high") || !strings.Contains(c.Message, "model unavailable") {
			t.Errorf("expected failing model slug and detail in message, got %q", c.Message)
		}
	})

	t.Run("probe deduplicates qoder and qodercli into one runner_probe:qoder", func(t *testing.T) {
		fx := testutil.NewRepoFixture(t)
		fx.WriteConfig(`
lead_reviewer:
  runner: qoder
lenses:
  spec:
    runner: qoder
    model: qoder-spec
  standards:
    runner: qodercli
    model: qoder-std
  correctness:
    runner: qodercli
    model: qoder-std
`)
		runnerStub := testutil.NewScriptedRunner()
		runnerStub.SetDefault(testutil.ScriptedResponse{Result: protocol.RunResult{Output: "OK"}})

		var factoryNames []string
		report := Run(t.Context(), &Options{
			RepoRoot:     fx.RepoDir,
			HomeDir:      fx.HomeDir,
			CRHome:       fx.CRHome,
			ProbeRunners: true,
			LookPath: fakeLookPath(map[string]string{
				"git":      "/usr/bin/git",
				"agy":      "/usr/local/bin/agy",
				"qodercli": "/opt/bin/qodercli",
			}),
			RunnerFactory: func(name string) (protocol.Runner, error) {
				factoryNames = append(factoryNames, name)
				return runnerStub, nil
			},
		})
		if report.Summary.Errors != 0 {
			t.Fatalf("expected 0 errors, got %d; checks=%+v", report.Summary.Errors, report.Checks)
		}
		if len(factoryNames) != 2 {
			t.Fatalf("expected 2 factory calls (qoder, agy), got %v", factoryNames)
		}
		probeCount := 0
		for _, c := range report.Checks {
			if c.Category == CategoryRunners && strings.HasPrefix(c.Name, "runner_probe:qoder") {
				probeCount++
			}
		}
		if probeCount != 1 {
			t.Fatalf("expected 1 runner_probe:qoder check, got %d; checks=%+v", probeCount, report.Checks)
		}
		pCheck := findCheck(report.Checks, CategoryRunners, "runner_probe:qoder")
		if pCheck == nil || pCheck.Status != StatusOK || !strings.Contains(pCheck.Message, "qoder-spec") || !strings.Contains(pCheck.Message, "qoder-std") {
			t.Fatalf("unexpected runner_probe:qoder check: %+v", pCheck)
		}
	})
}

func TestRunConfigAndPrecedentsAndStateChecks(t *testing.T) {
	t.Run("invalid config yaml", func(t *testing.T) {
		fx := testutil.NewRepoFixture(t)
		fx.WriteConfig("session: [broken\n")

		report := Run(t.Context(), &Options{
			RepoRoot: fx.RepoDir,
			HomeDir:  fx.HomeDir,
			CRHome:   fx.CRHome,
			LookPath: fakeLookPath(map[string]string{"git": "/usr/bin/git"}),
		})
		if !hasCheck(report.Checks, CategoryConfig, "config_load", StatusError) {
			t.Errorf("expected config_load error, got %+v", report.Checks)
		}
	})

	t.Run("missing explicit config", func(t *testing.T) {
		fx := testutil.NewRepoFixture(t)
		report := Run(t.Context(), &Options{
			RepoRoot:   fx.RepoDir,
			HomeDir:    fx.HomeDir,
			CRHome:     fx.CRHome,
			ConfigPath: filepath.Join(fx.CRHome, "does-not-exist.yaml"),
			LookPath:   fakeLookPath(map[string]string{"git": "/usr/bin/git"}),
		})
		if !hasCheck(report.Checks, CategoryConfig, "config_load", StatusError) {
			t.Errorf("expected config_load error, got %+v", report.Checks)
		}
	})

	t.Run("invalid config fields", func(t *testing.T) {
		fx := testutil.NewRepoFixture(t)
		fx.WriteConfig("session:\n  max_rounds: 0\n  heavy_rewrite_ratio: 1.5\nlenses:\n  spec:\n    sandbox_mode: invalid-mode\n")
		report := Run(t.Context(), &Options{
			RepoRoot: fx.RepoDir,
			HomeDir:  fx.HomeDir,
			CRHome:   fx.CRHome,
			LookPath: fakeLookPath(map[string]string{"git": "/usr/bin/git"}),
		})
		if !hasCheck(report.Checks, CategoryConfig, "config_validate", StatusError) {
			t.Errorf("expected config_validate error, got %+v", report.Checks)
		}
	})

	t.Run("precedent warnings stay read-only", func(t *testing.T) {
		fx := testutil.NewRepoFixture(t)
		snap := fx.SnapshotRealGitState()
		pPath := fx.WritePrecedent(memory.Precedent{
			ID:        "orphan-rule",
			Kind:      protocol.PrecedentKindRule,
			Scope:     []string{"nonexistent/dir/**"},
			Source:    "test",
			CreatedAt: "2026-12-20T00:00:00Z",
			Body:      "Must keep this file untouched.",
		})
		before, err := os.ReadFile(pPath)
		if err != nil {
			t.Fatalf("read precedent: %v", err)
		}

		report := Run(t.Context(), &Options{
			RepoRoot: fx.RepoDir,
			HomeDir:  fx.HomeDir,
			CRHome:   fx.CRHome,
			LookPath: fakeLookPath(map[string]string{
				"git": "/usr/bin/git",
				"agy": "/usr/local/bin/agy",
			}),
		})
		if report.Summary.Errors != 0 {
			t.Fatalf("expected 0 errors, got %d; checks=%+v", report.Summary.Errors, report.Checks)
		}
		orphan := findCheck(report.Checks, CategoryPrecedents, protocol.WarningOrphanPrecedentScope)
		if orphan == nil || orphan.Status != StatusWarn || !strings.Contains(orphan.Hint, "cr learn rm --orphans") {
			t.Fatalf("unexpected orphan check: %+v", orphan)
		}
		unpromoted := findCheck(report.Checks, CategoryPrecedents, protocol.WarningUnpromotedPrecedents)
		if unpromoted == nil || unpromoted.Status != StatusWarn || !strings.Contains(unpromoted.Hint, "cr learn rm <id>") {
			t.Fatalf("unexpected unpromoted check: %+v", unpromoted)
		}

		after, err := os.ReadFile(pPath)
		if err != nil {
			t.Fatalf("re-read precedent: %v", err)
		}
		if !bytes.Equal(after, before) {
			t.Fatalf("precedent file modified by doctor")
		}
		fx.AssertWorkspaceUntouched(snap)
	})

	t.Run("non-dir cr_home is error and missing cr_home checks parent", func(t *testing.T) {
		crHome := t.TempDir()
		filePath := filepath.Join(crHome, "not-a-dir")
		if err := os.WriteFile(filePath, []byte("x"), 0o600); err != nil {
			t.Fatalf("write file: %v", err)
		}
		if _, err := probeDirWritable(filePath, crHome, ""); err == nil {
			t.Fatalf("expected error for non-directory path")
		}

		missing := filepath.Join(t.TempDir(), "future", "cache", "lenses")
		msg, err := probeDirWritable(missing, filepath.Dir(filepath.Dir(missing)), "")
		if err != nil {
			t.Fatalf("expected writable parent probe to succeed, got %v", err)
		}
		if !strings.Contains(msg, "does not exist yet") {
			t.Errorf("unexpected message: %q", msg)
		}
		if _, statErr := os.Stat(missing); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("probeDirWritable must not create missing directory %s", missing)
		}
	})

	t.Run("cr_home inside repo root reports errors without touching repo", func(t *testing.T) {
		fx := testutil.NewRepoFixture(t)
		snap := fx.SnapshotRealGitState()
		insideCRHome := filepath.Join(fx.RepoDir, ".cr-inside")

		report := Run(t.Context(), &Options{
			RepoRoot: fx.RepoDir,
			HomeDir:  fx.HomeDir,
			CRHome:   insideCRHome,
			LookPath: fakeLookPath(map[string]string{
				"git": "/usr/bin/git",
				"agy": "/usr/local/bin/agy",
			}),
		})
		if report.Summary.Errors == 0 {
			t.Fatalf("expected errors when CR_HOME is inside repo root, got checks=%+v", report.Checks)
		}
		if !hasCheck(report.Checks, CategoryGit, "git_workspace", StatusError) {
			t.Errorf("expected git_workspace error, got %+v", report.Checks)
		}
		if !hasCheck(report.Checks, CategoryStateAndSandbox, "cr_home", StatusError) {
			t.Errorf("expected cr_home error, got %+v", report.Checks)
		}
		if _, statErr := os.Stat(insideCRHome); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("doctor must not create directory inside repo root: %s", insideCRHome)
		}
		fx.AssertWorkspaceUntouched(snap)
	})

	t.Run("external lens compatibility warnings reported as warn", func(t *testing.T) {
		fx := testutil.NewRepoFixture(t)
		skillPath := filepath.Join(fx.HomeDir, ".agents", "skills", "review", "SKILL.md")
		if err := os.MkdirAll(filepath.Dir(skillPath), 0o750); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(skillPath, []byte("Run AskUserQuestion and AUTO-FIX.\n"), 0o600); err != nil {
			t.Fatalf("write skill: %v", err)
		}

		// Default config uses vendored baseline -> 0 compatibility warnings despite external skill on disk.
		defaultReport := Run(t.Context(), &Options{
			RepoRoot: fx.RepoDir,
			HomeDir:  fx.HomeDir,
			CRHome:   fx.CRHome,
			LookPath: fakeLookPath(map[string]string{
				"git": "/usr/bin/git",
				"agy": "/usr/local/bin/agy",
			}),
		})
		if defaultReport.Summary.Errors != 0 || defaultReport.Summary.Warnings != 0 {
			t.Fatalf("expected 0 errors and 0 warnings with default vendored lenses, got %+v checks=%+v", defaultReport.Summary, defaultReport.Checks)
		}

		// Explicitly opting into skill: review emits compatibility warning.
		fx.WriteConfig("lenses:\n  correctness:\n    skill: review\n")
		report := Run(t.Context(), &Options{
			RepoRoot: fx.RepoDir,
			HomeDir:  fx.HomeDir,
			CRHome:   fx.CRHome,
			LookPath: fakeLookPath(map[string]string{
				"git": "/usr/bin/git",
				"agy": "/usr/local/bin/agy",
			}),
		})
		if report.Summary.Errors != 0 {
			t.Fatalf("expected 0 errors, got %d; checks=%+v", report.Summary.Errors, report.Checks)
		}
		foundWarn := false
		for _, c := range report.Checks {
			if c.Category == CategoryLenses && c.Status == StatusWarn && strings.HasPrefix(c.Name, "lens:correctness:") {
				foundWarn = true
				break
			}
		}
		if !foundWarn {
			t.Errorf("expected compatibility warning for correctness lens, got %+v", report.Checks)
		}
	})
}

func TestSanitizeDetailTruncatesUTF8(t *testing.T) {
	input := strings.Repeat("\u00e9", 300) // 600 bytes of multi-byte UTF-8
	got := runner.SanitizeErrorDetail(input)
	if len(got) > runner.MaxErrorDetailBytes {
		t.Fatalf("len(got) = %d, want <= %d", len(got), runner.MaxErrorDetailBytes)
	}
	if !strings.HasSuffix(got, "...") {
		t.Fatalf("expected ellipsis suffix, got %q", got)
	}
}

func findCheck(checks []Check, category, name string) *Check {
	for i := range checks {
		if checks[i].Category == category && checks[i].Name == name {
			return &checks[i]
		}
	}
	return nil
}

func hasCheck(checks []Check, category, name, status string) bool {
	c := findCheck(checks, category, name)
	return c != nil && c.Status == status
}
