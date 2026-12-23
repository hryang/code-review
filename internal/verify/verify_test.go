package verify

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/lens"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/reviewer"
	"github.com/hryang/code-review/internal/snapshot"
	"github.com/hryang/code-review/internal/testutil"
)

func TestMaterializeTreeExportsSnapshotLinksIgnoredDepsAndCleansUp(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile(".gitignore", []byte("node_modules/\n.venv/\n"))
	f.WriteFile("vendor/lib.go", []byte("package vendor\n// tracked vendor\n"))
	f.WriteFile("scripts/run.sh", []byte("#!/bin/sh\necho ok\n"))
	if err := os.Chmod(filepath.Join(f.RepoDir, "scripts", "run.sh"), 0o750); err != nil { //nolint:gosec // test verifies executable bit preservation
		t.Fatalf("chmod run.sh: %v", err)
	}
	f.CommitAll("add tracked files")

	// Add uncommitted untracked file that must appear in the snapshot TreeSHA.
	f.WriteFile("internal/foo/new.go", []byte("package foo\nfunc Hello() string { return \"hi\" }\n"))
	// Add ignored local dependency directories that must be symlinked.
	f.WriteFile("node_modules/pkg/index.js", []byte("module.exports = 1;\n"))
	f.WriteFile(".venv/pyvenv.cfg", []byte("home = /usr/bin\n"))

	realState := f.SnapshotRealGitState()
	snap, err := snapshot.Capture(t.Context(), snapshot.CaptureOptions{
		RepoRoot: f.RepoDir,
	})
	if err != nil {
		t.Fatalf("snapshot.Capture: %v", err)
	}

	tmpDir, cleanup, err := MaterializeTree(t.Context(), f.RepoDir, "sess:abc/123", 2, snap.TreeSHA)
	if err != nil {
		t.Fatalf("MaterializeTree: %v", err)
	}
	if cleanup == nil {
		t.Fatal("expected non-nil cleanup func")
	}

	base := filepath.Base(tmpDir)
	if !strings.HasPrefix(base, "cr-verify-sess-abc-123-r2-") {
		t.Fatalf("unexpected temp dir prefix: %q", base)
	}

	// Verify untracked file from snapshot is present and writable.
	newFilePath := filepath.Join(tmpDir, "internal", "foo", "new.go")
	got, err := os.ReadFile(newFilePath)
	if err != nil {
		t.Fatalf("expected untracked snapshot file in temp dir: %v", err)
	}
	if !strings.Contains(string(got), "Hello()") {
		t.Fatalf("unexpected content in %s: %q", newFilePath, string(got))
	}
	probeFile := filepath.Join(tmpDir, "probe_test.go")
	if wErr := os.WriteFile(probeFile, []byte("package main\n"), 0o600); wErr != nil {
		t.Fatalf("temp dir must be writable: %v", wErr)
	}

	// Verify executable mode preserved.
	runInfo, err := os.Stat(filepath.Join(tmpDir, "scripts", "run.sh"))
	if err != nil {
		t.Fatalf("stat scripts/run.sh: %v", err)
	}
	if runInfo.Mode()&0o100 == 0 {
		t.Fatalf("expected executable bit preserved, got mode %v", runInfo.Mode())
	}

	// Verify ignored dep dirs are symlinked and tracked vendor/ is NOT overwritten by symlink.
	for _, dep := range []string{"node_modules", ".venv"} {
		info, lstatErr := os.Lstat(filepath.Join(tmpDir, dep))
		if lstatErr != nil {
			t.Fatalf("expected symlink for %s: %v", dep, lstatErr)
		}
		if info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("expected %s to be a symlink, got mode %v", dep, info.Mode())
		}
	}
	vendorInfo, err := os.Lstat(filepath.Join(tmpDir, "vendor"))
	if err != nil {
		t.Fatalf("stat vendor: %v", err)
	}
	if vendorInfo.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("tracked vendor dir must remain a real directory, not a symlink")
	}

	// Cleanup must be idempotent and leave zero residue.
	cleanup()
	cleanup()
	if _, err := os.Stat(tmpDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected temp dir removed after cleanup, stat err=%v", err)
	}

	// Real repo must be untouched and have no probe file.
	if _, err := os.Stat(filepath.Join(f.RepoDir, "probe_test.go")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("probe file leaked into real repo: %v", err)
	}
	f.AssertWorkspaceUntouched(realState)
}

func TestMaterializeTreeRejectsInvalidInputsAndTraversal(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	if _, _, err := MaterializeTree(t.Context(), f.RepoDir, "s1", 1, ""); err == nil {
		t.Fatal("expected error for empty treeSHA")
	}
	if _, _, err := MaterializeTree(t.Context(), f.RepoDir, "s1", 1, "--output=/tmp/evil"); err == nil {
		t.Fatal("expected error for flag-like treeSHA")
	}

	dest := t.TempDir()
	for _, bad := range []string{"", "/etc/passwd", "../escape", "a/../../escape", `a\b`} {
		if _, err := safeTarTarget(dest, bad); err == nil {
			t.Fatalf("expected safeTarTarget to reject %q", bad)
		}
	}
	if err := writeTarSymlink(dest, filepath.Join(dest, "link"), "../../outside"); err == nil {
		t.Fatal("expected writeTarSymlink to reject escaping relative symlink")
	}
	if err := writeTarSymlink(dest, filepath.Join(dest, "abs"), "/etc/passwd"); err == nil {
		t.Fatal("expected writeTarSymlink to reject absolute symlink")
	}
}

func TestCompileTopologyGoNarrowPackageAndHints(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("Makefile", []byte("test:\n\tgo test -race ./...\n"))

	diff := `diff --git a/internal/foo/bar.go b/internal/foo/bar.go
--- a/internal/foo/bar.go
+++ b/internal/foo/bar.go
@@ -1 +1,3 @@
 package foo
+func Bar() int { return 42 }
diff --git a/internal/foo/bar_test.go b/internal/foo/bar_test.go
new file mode 100644
--- /dev/null
+++ b/internal/foo/bar_test.go
@@ -0,0 +1,5 @@
+package foo
+import "testing"
+func TestBar(t *testing.T) {
+	if Bar() != 42 { t.Fatal("bad") }
+}
`
	topo := CompileTopology(
		f.RepoDir,
		&config.VerificationConfig{},
		[]string{"internal/foo/bar.go", "internal/foo/bar_test.go"},
		diff,
		[]string{"docs/specs/foo.md"},
		[]string{"prec-001"},
	)

	if !slices.Contains(topo.ImpactedTargets, "go test ./internal/foo") {
		t.Fatalf("expected narrow target go test ./internal/foo, got %v", topo.ImpactedTargets)
	}
	for _, tgt := range topo.ImpactedTargets {
		if strings.Contains(tgt, "./...") {
			t.Fatalf("impacted targets must never contain repo-wide ./...: %v", topo.ImpactedTargets)
		}
	}
	if !slices.Contains(topo.ChangedTests, "internal/foo/bar_test.go: TestBar") {
		t.Fatalf("expected TestBar in ChangedTests, got %v", topo.ChangedTests)
	}
	if !slices.Contains(topo.ExplicitCommands, "go test -race ./...") {
		t.Fatalf("expected Makefile test hint, got %v", topo.ExplicitCommands)
	}
	if !slices.Contains(topo.LanguageHints, "Go race detector flag (-race) recommended") {
		t.Fatalf("expected -race hint in LanguageHints, got %v", topo.LanguageHints)
	}
	if !slices.Contains(topo.Contracts, "docs/specs/foo.md") || !slices.Contains(topo.Contracts, "prec-001") {
		t.Fatalf("expected contracts to include spec and precedent, got %v", topo.Contracts)
	}

	block := FormatTopologyBlock(&topo)
	for _, want := range []string{"<cr_test_topology>", "go test ./internal/foo", "TestBar", "docs/specs/foo.md", "</cr_test_topology>"} {
		if !strings.Contains(block, want) {
			t.Fatalf("formatted block missing %q:\n%s", want, block)
		}
	}

	// Explicit cfg.TestCmd overrides Makefile scan.
	override := CompileTopology(
		f.RepoDir,
		&config.VerificationConfig{TestCmd: "go test -tags=unit ./internal/foo"},
		[]string{"internal/foo/bar.go"},
		diff,
		nil,
		nil,
	)
	if !slices.Equal(override.ExplicitCommands, []string{"go test -tags=unit ./internal/foo"}) {
		t.Fatalf("expected cfg.TestCmd override, got %v", override.ExplicitCommands)
	}
}

func TestCompileTopologyMultiLanguageTargets(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("web/app.test.ts", []byte("it('works', () => {})\n"))
	f.WriteFile("tests/test_worker.py", []byte("def test_run(): pass\n"))
	f.WriteFile("crates/core/Cargo.toml", []byte("[package]\nname = \"cr-core\"\nversion = \"0.1.0\"\n"))
	f.WriteFile("crates/core/src/lib.rs", []byte("pub fn ok() -> bool { true }\n"))

	diff := `diff --git a/web/app.test.ts b/web/app.test.ts
+++ b/web/app.test.ts
@@ -1 +1,2 @@
+it('handles empty', () => {})
diff --git a/tests/test_worker.py b/tests/test_worker.py
+++ b/tests/test_worker.py
@@ -1 +1,2 @@
+def test_empty(): pass
`
	topo := CompileTopology(
		f.RepoDir,
		nil,
		[]string{"web/app.ts", "src/worker.py", "crates/core/src/lib.rs"},
		diff,
		nil,
		nil,
	)

	for _, want := range []string{"web/app.test.ts", "tests/test_worker.py", "cargo test -p cr-core --lib"} {
		if !slices.Contains(topo.ImpactedTargets, want) {
			t.Fatalf("expected target %q in %v", want, topo.ImpactedTargets)
		}
	}
	for _, want := range []string{"web/app.test.ts: handles empty", "tests/test_worker.py: test_empty"} {
		if !slices.Contains(topo.ChangedTests, want) {
			t.Fatalf("expected changed test %q in %v", want, topo.ChangedTests)
		}
	}
}

func TestExecutorSandboxProbeAndCleanup(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("internal/foo/calc.go", []byte("package foo\nfunc Add(a, b int) int { return a + b }\n"))
	f.CommitAll("add calc")
	realState := f.SnapshotRealGitState()

	snap, err := snapshot.Capture(t.Context(), snapshot.CaptureOptions{RepoRoot: f.RepoDir})
	if err != nil {
		t.Fatalf("snapshot.Capture: %v", err)
	}

	var capturedWorkDir string
	sr := testutil.NewScriptedRunner()
	sr.OnRoleFunc("verification", func(_ context.Context, req protocol.RunRequest, _ int) (protocol.RunResult, error) {
		capturedWorkDir = req.WorkDir
		if req.SandboxMode != protocol.SandboxEphemeralWorktreeExec {
			t.Errorf("expected SandboxEphemeralWorktreeExec, got %q", req.SandboxMode)
		}
		if req.JSONSchema != "" {
			t.Errorf("expected empty JSONSchema for verification lens")
		}
		if !strings.HasPrefix(filepath.Base(req.WorkDir), "cr-verify-sess_probe-r1-") {
			t.Errorf("unexpected sandbox WorkDir: %q", req.WorkDir)
		}
		if !strings.Contains(req.Prompt, "<cr_test_topology>") || !strings.Contains(req.Prompt, "go test ./internal/foo") {
			t.Errorf("prompt missing narrow test topology:\n%s", req.Prompt)
		}
		// Write simulated adversarial probe inside disposable WorkDir.
		probePath := filepath.Join(req.WorkDir, "internal", "foo", "adversarial_probe_test.go")
		if wErr := os.WriteFile(probePath, []byte("package foo\n"), 0o600); wErr != nil {
			return protocol.RunResult{}, wErr
		}
		return protocol.RunResult{Output: "## Verified\nAll probes passed.\n"}, nil
	})

	exec := NewExecutor()
	out, err := exec.RunVerification(t.Context(), &reviewer.VerificationRequest{
		RepoRoot:     f.RepoDir,
		SessionID:    "sess_probe",
		BaseRef:      "HEAD~1",
		TreeSHA:      snap.TreeSHA,
		ChangedFiles: []string{"internal/foo/calc.go"},
		Lens:         lens.ResolvedLens{ID: "verification", Runner: "agy", SkillContent: "Interrogate."},
		Runner:       sr,
	})
	if err != nil {
		t.Fatalf("RunVerification failed: %v", err)
	}
	if out.EnvUnavailable {
		t.Fatalf("unexpected EnvUnavailable: %+v", out)
	}
	if capturedWorkDir == "" {
		t.Fatal("runner was not invoked")
	}
	if _, statErr := os.Stat(capturedWorkDir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected sandbox WorkDir destroyed after return, stat err=%v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(f.RepoDir, "internal", "foo", "adversarial_probe_test.go")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("probe file leaked into real repo: %v", statErr)
	}
	f.AssertWorkspaceUntouched(realState)
}

func TestExecutorEnvUnavailableAndErrorCleanup(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("pkg/a.go", []byte("package pkg\n"))
	f.CommitAll("add pkg")
	snap, err := snapshot.Capture(t.Context(), snapshot.CaptureOptions{RepoRoot: f.RepoDir})
	if err != nil {
		t.Fatalf("snapshot.Capture: %v", err)
	}

	sr := testutil.NewScriptedRunner()
	sr.OnRole("verification", testutil.ScriptedResponse{
		Result: protocol.RunResult{
			Output: "Cannot run integration test.\n  VERIFICATION_STATUS: env_unavailable (no docker daemon)\n",
		},
	})

	exec := NewExecutor()
	out, err := exec.RunVerification(t.Context(), &reviewer.VerificationRequest{
		RepoRoot:     f.RepoDir,
		SessionID:    "sess_env",
		TreeSHA:      snap.TreeSHA,
		ChangedFiles: []string{"pkg/a.go"},
		Lens:         lens.ResolvedLens{ID: "verification"},
		Runner:       sr,
	})
	if err != nil {
		t.Fatalf("RunVerification failed: %v", err)
	}
	if !out.EnvUnavailable || out.Reason != "no docker daemon" {
		t.Fatalf("expected env_unavailable with reason 'no docker daemon', got %+v", out)
	}

	// Ensure cleanup runs even when the runner returns an error.
	var errWorkDir string
	srErr := testutil.NewScriptedRunner()
	srErr.OnRoleFunc("verification", func(_ context.Context, req protocol.RunRequest, _ int) (protocol.RunResult, error) {
		errWorkDir = req.WorkDir
		return protocol.RunResult{}, errors.New("boom")
	})
	if _, runErr := exec.RunVerification(t.Context(), &reviewer.VerificationRequest{
		RepoRoot:     f.RepoDir,
		SessionID:    "sess_err",
		TreeSHA:      snap.TreeSHA,
		ChangedFiles: []string{"pkg/a.go"},
		Lens:         lens.ResolvedLens{ID: "verification"},
		Runner:       srErr,
	}); runErr == nil {
		t.Fatal("expected error from runner")
	}
	if _, statErr := os.Stat(errWorkDir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected sandbox cleaned up on error, stat err=%v", statErr)
	}
}

func TestExecutorPromptExposesAssetDirsAndCompanionPrinciplesRegression(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("pkg/a.go", []byte("package pkg\nfunc A() int { return 1 }\n"))
	f.CommitAll("add pkg")
	snap, err := snapshot.Capture(t.Context(), snapshot.CaptureOptions{RepoRoot: f.RepoDir})
	if err != nil {
		t.Fatalf("snapshot.Capture: %v", err)
	}

	cfg := config.Default()
	lenses, err := lens.ResolveAll(f.RepoDir, f.HomeDir, f.CRHome, &cfg)
	if err != nil {
		t.Fatalf("ResolveAll: %v", err)
	}
	var verifyLens lens.ResolvedLens
	for i := range lenses {
		if lenses[i].ID == "verification" {
			verifyLens = lenses[i]
		}
	}
	assetDirs, err := lens.MaterializeAssets(filepath.Join(t.TempDir(), "cache"), &verifyLens)
	if err != nil {
		t.Fatalf("MaterializeAssets: %v", err)
	}

	var capturedPrompt string
	sr := testutil.NewScriptedRunner()
	sr.OnRoleFunc("verification", func(_ context.Context, req protocol.RunRequest, _ int) (protocol.RunResult, error) {
		capturedPrompt = req.Prompt
		return protocol.RunResult{Output: "All verified.\n"}, nil
	})

	exec := NewExecutor()
	_, err = exec.RunVerification(t.Context(), &reviewer.VerificationRequest{
		RepoRoot:     f.RepoDir,
		SessionID:    "sess_asset_reg",
		TreeSHA:      snap.TreeSHA,
		ChangedFiles: []string{"pkg/a.go"},
		Lens:         verifyLens,
		AssetDirs:    assetDirs,
		ReadOnlyDirs: assetDirs,
		Runner:       sr,
	})
	if err != nil {
		t.Fatalf("RunVerification: %v", err)
	}

	ctxEnd := strings.Index(capturedPrompt, "</cr_context>")
	assetIdx := strings.Index(capturedPrompt, "asset_dirs:\n  - "+assetDirs[0])
	if assetIdx < 0 || assetIdx >= ctxEnd {
		t.Fatalf("expected asset_dirs inside <cr_context>:\n%s", capturedPrompt)
	}
	lensClose := strings.Index(capturedPrompt, "</cr_lens_instructions>")
	compOpen := strings.Index(capturedPrompt, "<cr_companion_principles>")
	compClose := strings.Index(capturedPrompt, "</cr_companion_principles>")
	overrideOpen := strings.Index(capturedPrompt, "<cr_execution_override>")
	if lensClose >= compOpen || compOpen >= compClose || compClose >= overrideOpen {
		t.Fatalf("unexpected block ordering lensClose=%d compOpen=%d compClose=%d overrideOpen=%d",
			lensClose, compOpen, compClose, overrideOpen)
	}
	if !strings.Contains(capturedPrompt[compOpen:compClose], "principle-prove-it-works") ||
		!strings.Contains(capturedPrompt[compOpen:compClose], "Proxies") {
		t.Fatalf("missing inlined principle-prove-it-works body:\n%s", capturedPrompt[compOpen:compClose])
	}

	// When AssetDirs is empty, sessionDir in ReadOnlyDirs must NOT leak under asset_dirs:.
	var noAssetPrompt string
	sr2 := testutil.NewScriptedRunner()
	sr2.OnRoleFunc("verification", func(_ context.Context, req protocol.RunRequest, _ int) (protocol.RunResult, error) {
		noAssetPrompt = req.Prompt
		return protocol.RunResult{Output: "All verified.\n"}, nil
	})
	if _, err = exec.RunVerification(t.Context(), &reviewer.VerificationRequest{
		RepoRoot:     f.RepoDir,
		SessionID:    "sess_no_asset_leak",
		TreeSHA:      snap.TreeSHA,
		ChangedFiles: []string{"pkg/a.go"},
		Lens:         lens.ResolvedLens{ID: "verification"},
		ReadOnlyDirs: []string{"/home/u/.cr/repos/demo/sessions/sess_no_asset_leak"},
		Runner:       sr2,
	}); err != nil {
		t.Fatalf("RunVerification(no assets): %v", err)
	}
	if strings.Contains(noAssetPrompt, "asset_dirs:") {
		t.Fatalf("expected no asset_dirs leak when AssetDirs is empty:\n%s", noAssetPrompt)
	}
}

func TestParseEnvUnavailable(t *testing.T) {
	tests := []struct {
		name   string
		report string
		wantOK bool
		reason string
	}{
		{name: "paren reason", report: "VERIFICATION_STATUS: env_unavailable (no docker daemon)", wantOK: true, reason: "no docker daemon"},
		{name: "lowercase bullet", report: "- verification_status: env_unavailable: postgres unreachable", wantOK: true, reason: "postgres unreachable"},
		{name: "no reason", report: "  VERIFICATION_STATUS: env_unavailable  ", wantOK: true, reason: ""},
		{name: "different status", report: "VERIFICATION_STATUS: ok", wantOK: false},
		{name: "embedded prose", report: "If blocked, emit VERIFICATION_STATUS: env_unavailable (x).", wantOK: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ok, reason := ParseEnvUnavailable(tc.report)
			if ok != tc.wantOK || reason != tc.reason {
				t.Fatalf("ParseEnvUnavailable(%q) = (%v, %q), want (%v, %q)", tc.report, ok, reason, tc.wantOK, tc.reason)
			}
		})
	}
}
