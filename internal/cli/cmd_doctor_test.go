package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hryang/code-review/internal/doctor"
	"github.com/hryang/code-review/internal/memory"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/testutil"
)

func installFakeBinaries(t *testing.T, names ...string) string {
	t.Helper()
	binDir := t.TempDir()
	for _, name := range names {
		p := filepath.Join(binDir, name)
		if err := os.WriteFile(p, []byte("#!/bin/sh\nexit 0\n"), 0o600); err != nil {
			t.Fatalf("write fake binary %s: %v", name, err)
		}
		if err := os.Chmod(p, 0o700); err != nil { //nolint:gosec // G302: fake test executable requires +x
			t.Fatalf("chmod fake binary %s: %v", name, err)
		}
	}
	return binDir
}

func TestRunDoctorHealthyJSONAndText(t *testing.T) {
	fx := testutil.NewRepoFixture(t)
	snap := fx.SnapshotRealGitState()

	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("git required for test: %v", err)
	}
	fakeBin := installFakeBinaries(t, "agy")
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+filepath.Dir(gitPath))

	deps := Dependencies{
		WorkDir: fx.RepoDir,
		HomeDir: fx.HomeDir,
		CRHome:  fx.CRHome,
	}

	var jsonOut, jsonErr bytes.Buffer
	code := runDoctor(t.Context(), []string{"--json"}, nil, &jsonOut, &jsonErr, &deps)
	if code != protocol.ExitApproved {
		t.Fatalf("exit code = %d, want 0; stdout=%s stderr=%s", code, jsonOut.String(), jsonErr.String())
	}
	if jsonErr.Len() != 0 {
		t.Fatalf("expected empty stderr, got %q", jsonErr.String())
	}

	var raw map[string]any
	if unmarshalErr := json.Unmarshal(jsonOut.Bytes(), &raw); unmarshalErr != nil {
		t.Fatalf("invalid json: %v\nraw: %s", unmarshalErr, jsonOut.String())
	}
	for _, key := range []string{"schema_version", "cr_home", "repo_state_dir", "checks", "summary"} {
		if _, ok := raw[key]; !ok {
			t.Errorf("missing top-level JSON key %q in %s", key, jsonOut.String())
		}
	}

	var report doctor.Report
	if unmarshalErr := json.Unmarshal(jsonOut.Bytes(), &report); unmarshalErr != nil {
		t.Fatalf("unmarshal report: %v", unmarshalErr)
	}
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
		t.Errorf("summary.errors = %d, want 0; checks=%+v", report.Summary.Errors, report.Checks)
	}

	var textOut, textErr bytes.Buffer
	code = runDoctor(t.Context(), nil, nil, &textOut, &textErr, &deps)
	if code != protocol.ExitApproved {
		t.Fatalf("text exit code = %d, want 0; stderr=%s", code, textErr.String())
	}
	for _, needle := range []string{"cr_home:", "repo_state_dir:", "[OK]", "Summary:"} {
		if !strings.Contains(textOut.String(), needle) {
			t.Errorf("text output missing %q:\n%s", needle, textOut.String())
		}
	}

	fx.AssertWorkspaceUntouched(snap)
}

func TestRunDoctorRunnerFailuresAndWarnings(t *testing.T) {
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("git required for test: %v", err)
	}

	t.Run("missing lead_reviewer returns exit 1", func(t *testing.T) {
		fx := testutil.NewRepoFixture(t)
		t.Setenv("PATH", filepath.Dir(gitPath))
		deps := Dependencies{WorkDir: fx.RepoDir, HomeDir: fx.HomeDir, CRHome: fx.CRHome}

		var stdout, stderr bytes.Buffer
		code := runDoctor(t.Context(), []string{"--json"}, nil, &stdout, &stderr, &deps)
		if code != protocol.ExitRuntimeError {
			t.Fatalf("exit code = %d, want 1; stdout=%s", code, stdout.String())
		}
		var report doctor.Report
		if unmarshalErr := json.Unmarshal(stdout.Bytes(), &report); unmarshalErr != nil {
			t.Fatalf("unmarshal report: %v", unmarshalErr)
		}
		if report.Summary.Errors == 0 {
			t.Fatalf("expected errors > 0, got %+v", report.Summary)
		}
	})

	t.Run("only optional lens runner missing returns exit 0 with warn", func(t *testing.T) {
		fx := testutil.NewRepoFixture(t)
		fx.WriteConfig("lenses:\n  security:\n    runner: nonexistent-optional-runner\n")
		fakeBin := installFakeBinaries(t, "agy")
		t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+filepath.Dir(gitPath))
		deps := Dependencies{WorkDir: fx.RepoDir, HomeDir: fx.HomeDir, CRHome: fx.CRHome}

		var stdout, stderr bytes.Buffer
		code := runDoctor(t.Context(), []string{"--json"}, nil, &stdout, &stderr, &deps)
		if code != protocol.ExitApproved {
			t.Fatalf("exit code = %d, want 0; stdout=%s stderr=%s", code, stdout.String(), stderr.String())
		}
		var report doctor.Report
		if unmarshalErr := json.Unmarshal(stdout.Bytes(), &report); unmarshalErr != nil {
			t.Fatalf("unmarshal report: %v", unmarshalErr)
		}
		if report.Summary.Errors != 0 || report.Summary.Warnings == 0 {
			t.Fatalf("expected 0 errors and >=1 warning, got %+v", report.Summary)
		}
	})
}

func TestRunDoctorInvalidConfig(t *testing.T) {
	fx := testutil.NewRepoFixture(t)

	t.Run("invalid yaml", func(t *testing.T) {
		fx.WriteConfig("lenses: [bad yaml\n")
		deps := Dependencies{WorkDir: fx.RepoDir, HomeDir: fx.HomeDir, CRHome: fx.CRHome}
		var stdout, stderr bytes.Buffer
		code := runDoctor(t.Context(), []string{"--json"}, nil, &stdout, &stderr, &deps)
		if code != protocol.ExitRuntimeError {
			t.Fatalf("exit code = %d, want 1; stdout=%s", code, stdout.String())
		}
	})

	t.Run("missing explicit config", func(t *testing.T) {
		deps := Dependencies{
			WorkDir:    fx.RepoDir,
			HomeDir:    fx.HomeDir,
			CRHome:     fx.CRHome,
			ConfigPath: filepath.Join(fx.CRHome, "missing.yaml"),
		}
		var stdout, stderr bytes.Buffer
		code := runDoctor(t.Context(), []string{"--json"}, nil, &stdout, &stderr, &deps)
		if code != protocol.ExitRuntimeError {
			t.Fatalf("exit code = %d, want 1; stdout=%s", code, stdout.String())
		}
	})
}

func TestRunDoctorPrecedentsReadOnly(t *testing.T) {
	fx := testutil.NewRepoFixture(t)
	snap := fx.SnapshotRealGitState()

	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("git required for test: %v", err)
	}
	fakeBin := installFakeBinaries(t, "agy")
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+filepath.Dir(gitPath))

	pPath := fx.WritePrecedent(memory.Precedent{
		ID:        "stale-scope",
		Kind:      protocol.PrecedentKindExemption,
		Scope:     []string{"deleted/pkg/**"},
		Source:    "test",
		CreatedAt: "2026-12-20T00:00:00Z",
		Body:      "Keep intact.",
	})
	before, readErr := os.ReadFile(pPath)
	if readErr != nil {
		t.Fatalf("read precedent: %v", readErr)
	}

	deps := Dependencies{WorkDir: fx.RepoDir, HomeDir: fx.HomeDir, CRHome: fx.CRHome}
	var stdout, stderr bytes.Buffer
	code := runDoctor(t.Context(), []string{"--json"}, nil, &stdout, &stderr, &deps)
	if code != protocol.ExitApproved {
		t.Fatalf("exit code = %d, want 0; stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}

	var report doctor.Report
	if unmarshalErr := json.Unmarshal(stdout.Bytes(), &report); unmarshalErr != nil {
		t.Fatalf("unmarshal report: %v", unmarshalErr)
	}
	if report.Summary.Errors != 0 || report.Summary.Warnings < 2 {
		t.Fatalf("expected 0 errors and >=2 warnings, got %+v", report.Summary)
	}

	after, afterErr := os.ReadFile(pPath)
	if afterErr != nil {
		t.Fatalf("re-read precedent: %v", afterErr)
	}
	if !bytes.Equal(after, before) {
		t.Fatalf("precedent file was mutated by doctor")
	}
	fx.AssertWorkspaceUntouched(snap)
}

func TestRunDoctorProbeRunners(t *testing.T) {
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("git required for test: %v", err)
	}
	fakeBin := installFakeBinaries(t, "agy")
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+filepath.Dir(gitPath))

	t.Run("simulated 401 returns exit 1", func(t *testing.T) {
		fx := testutil.NewRepoFixture(t)
		stub := testutil.NewScriptedRunner()
		stub.SetDefault(testutil.ScriptedResponse{Err: errors.New("401 InvalidApiKey")})

		deps := Dependencies{
			WorkDir: fx.RepoDir,
			HomeDir: fx.HomeDir,
			CRHome:  fx.CRHome,
			RunnerFactory: func(_ string) (protocol.Runner, error) {
				return stub, nil
			},
		}
		var stdout, stderr bytes.Buffer
		code := runDoctor(t.Context(), []string{"--probe-runners", "--json"}, nil, &stdout, &stderr, &deps)
		if code != protocol.ExitRuntimeError {
			t.Fatalf("exit code = %d, want 1; stdout=%s", code, stdout.String())
		}
		if !strings.Contains(stdout.String(), "401 InvalidApiKey") {
			t.Errorf("expected 401 InvalidApiKey in output: %s", stdout.String())
		}
	})

	t.Run("probe success returns exit 0", func(t *testing.T) {
		fx := testutil.NewRepoFixture(t)
		stub := testutil.NewScriptedRunner()
		stub.SetDefault(testutil.ScriptedResponse{Result: protocol.RunResult{Output: "OK"}})

		deps := Dependencies{
			WorkDir: fx.RepoDir,
			HomeDir: fx.HomeDir,
			CRHome:  fx.CRHome,
			Runner:  stub,
		}
		var stdout, stderr bytes.Buffer
		code := runDoctor(t.Context(), []string{"--probe-runners", "--json"}, nil, &stdout, &stderr, &deps)
		if code != protocol.ExitApproved {
			t.Fatalf("exit code = %d, want 0; stdout=%s stderr=%s", code, stdout.String(), stderr.String())
		}
	})
}

func TestRunDoctorHelpAndBadFlags(t *testing.T) {
	deps := DefaultDependencies()
	var stdout, stderr bytes.Buffer

	if code := runDoctor(t.Context(), []string{"--help"}, nil, &stdout, &stderr, &deps); code != protocol.ExitApproved {
		t.Fatalf("--help exit code = %d, want 0", code)
	}
	if !strings.Contains(stdout.String(), "cr doctor") {
		t.Errorf("unexpected help output: %s", stdout.String())
	}

	stderr.Reset()
	if code := runDoctor(t.Context(), []string{"--unknown-flag"}, nil, &stdout, &stderr, &deps); code != protocol.ExitRuntimeError {
		t.Fatalf("unknown flag exit code = %d, want 1", code)
	}

	stderr.Reset()
	if code := runDoctor(t.Context(), []string{"extra"}, nil, &stdout, &stderr, &deps); code != protocol.ExitRuntimeError {
		t.Fatalf("extra arg exit code = %d, want 1", code)
	}
}
