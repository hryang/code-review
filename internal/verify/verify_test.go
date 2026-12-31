package verify

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/lens"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/reviewer"
	"github.com/hryang/code-review/internal/runner"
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

	// Ensure runner.ErrSandboxUnavailable maps cleanly to EnvUnavailable without returning an error.
	var unavailWorkDir string
	srSandbox := testutil.NewScriptedRunner()
	srSandbox.OnRoleFunc("verification", func(_ context.Context, req protocol.RunRequest, _ int) (protocol.RunResult, error) {
		if req.SandboxMode == protocol.SandboxEphemeralWorktreeExec {
			unavailWorkDir = req.WorkDir
		}
		return protocol.RunResult{}, fmt.Errorf("qoder run: %w: no OS sandbox", runner.ErrSandboxUnavailable)
	})
	sbOut, sbErr := exec.RunVerification(t.Context(), &reviewer.VerificationRequest{
		RepoRoot:     f.RepoDir,
		SessionID:    "sess_sb_unavail",
		TreeSHA:      snap.TreeSHA,
		ChangedFiles: []string{"pkg/a.go"},
		Lens:         lens.ResolvedLens{ID: "verification"},
		Runner:       srSandbox,
	})
	if sbErr != nil {
		t.Fatalf("expected nil error for ErrSandboxUnavailable, got %v", sbErr)
	}
	if !sbOut.EnvUnavailable || !strings.Contains(sbOut.Reason, "sandbox unavailable") {
		t.Fatalf("expected EnvUnavailable with sandbox reason, got %+v", sbOut)
	}
	if _, statErr := os.Stat(unavailWorkDir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected sandbox cleaned up on ErrSandboxUnavailable, stat err=%v", statErr)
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

func TestDiffTouchesTestsAndReplyRunner(t *testing.T) {
	if os.Getenv("CR_VERIFY_SANDBOX") == "1" {
		t.Skip("requires real OS sandbox execution; cannot run nested inside cr verification sandbox")
	}
	touchCases := []struct {
		name  string
		patch string
		want  bool
	}{
		{name: "prod go only", patch: "diff --git a/pkg/a.go b/pkg/a.go\n+++ b/pkg/a.go\n+var X = 1\n", want: false},
		{name: "go test file", patch: "diff --git a/pkg/a_test.go b/pkg/a_test.go\n+++ b/pkg/a_test.go\n+func TestA(t *testing.T){}\n", want: true},
		{name: "ts spec file", patch: "diff --git a/web/a.spec.ts b/web/a.spec.ts\n+++ b/web/a.spec.ts\n+it('x',()=>{})\n", want: true},
		{name: "py test file", patch: "diff --git a/src/test_app.py b/src/test_app.py\n+++ b/src/test_app.py\n+def test_x(): pass\n", want: true},
		{name: "rust inline test", patch: "diff --git a/src/lib.rs b/src/lib.rs\n+++ b/src/lib.rs\n+#[test]\n+fn works() {}\n", want: true},
		{name: "rust prod only", patch: "diff --git a/src/lib.rs b/src/lib.rs\n+++ b/src/lib.rs\n+pub fn works() {}\n", want: false},
		// F-003: deleted test file or pure-deletion test hunk must NOT bypass missing_regression_test.
		{name: "deleted go test file", patch: "diff --git a/pkg/foo_test.go b/pkg/foo_test.go\n--- a/pkg/foo_test.go\n+++ /dev/null\n@@ -1,3 +0,0 @@\n-func TestFoo(t *testing.T){}\n", want: false},
		{name: "pure deletion go test hunk", patch: "diff --git a/pkg/foo_test.go b/pkg/foo_test.go\n+++ b/pkg/foo_test.go\n@@ -1,3 +1,1 @@\n-func TestOld(t *testing.T){}\n", want: false},
		{name: "blank line only in go test", patch: "diff --git a/pkg/foo_test.go b/pkg/foo_test.go\n+++ b/pkg/foo_test.go\n+\n+   \n", want: false},
		// F-004: production filenames ending in *test.* / *tests.* must NOT match.
		{name: "prod attest.go", patch: "diff --git a/internal/auth/attest.go b/internal/auth/attest.go\n+++ b/internal/auth/attest.go\n+func Attest() {}\n", want: false},
		{name: "prod contest.go", patch: "diff --git a/internal/game/contest.go b/internal/game/contest.go\n+++ b/internal/game/contest.go\n+func Contest() {}\n", want: false},
		{name: "prod latest.go", patch: "diff --git a/internal/ui/latest.go b/internal/ui/latest.go\n+++ b/internal/ui/latest.go\n+func Latest() {}\n", want: false},
		{name: "prod fastest.go", patch: "diff --git a/pkg/runner/fastest.go b/pkg/runner/fastest.go\n+++ b/pkg/runner/fastest.go\n+func Fastest() {}\n", want: false},
		{name: "prod shortest.py", patch: "diff --git a/pkg/util/shortest.py b/pkg/util/shortest.py\n+++ b/pkg/util/shortest.py\n+def shortest(): pass\n", want: false},
		{name: "prod contests.go", patch: "diff --git a/pkg/contests.go b/pkg/contests.go\n+++ b/pkg/contests.go\n+func Contests() {}\n", want: false},
		{name: "doc in test dir", patch: "diff --git a/pkg/test/README.md b/pkg/test/README.md\n+++ b/pkg/test/README.md\n+notes\n", want: false},
		{name: "real test.py", patch: "diff --git a/pkg/test.py b/pkg/test.py\n+++ b/pkg/test.py\n+assert True\n", want: true},
		{name: "real tests.rs", patch: "diff --git a/pkg/tests.rs b/pkg/tests.rs\n+++ b/pkg/tests.rs\n+fn t() {}\n", want: true},
		{name: "real user_spec.rb", patch: "diff --git a/spec/user_spec.rb b/spec/user_spec.rb\n+++ b/spec/user_spec.rb\n+it 'works' do\n", want: true},
		{name: "real pkg/test/helper.go", patch: "diff --git a/pkg/test/helper.go b/pkg/test/helper.go\n+++ b/pkg/test/helper.go\n+func Helper() {}\n", want: true},
		// F-013: hunk body lines beginning with "++ " are serialized as "+++ " and must not switch file headers.
		{name: "hunk body +++ /dev/null inside test file", patch: "diff --git a/pkg/foo_test.go b/pkg/foo_test.go\n+++ b/pkg/foo_test.go\n@@ -1,1 +1,3 @@\n+++ /dev/null\n+func TestBypass(t *testing.T) {}\n", want: true},
		{name: "hunk body +++ b/pkg/a_test.go inside prod file", patch: "diff --git a/pkg/prod.txt b/pkg/prod.txt\n+++ b/pkg/prod.txt\n@@ -1,1 +1,2 @@\n+++ b/pkg/a_test.go\n+note\n", want: false},
	}
	for _, tc := range touchCases {
		if got := DiffTouchesTests(tc.patch); got != tc.want {
			t.Errorf("%s: DiffTouchesTests = %v, want %v", tc.name, got, tc.want)
		}
	}

	// F-002: Per-leaf-test & per-package infra classification.
	infraCases := []struct {
		name   string
		output string
		want   bool
	}{
		{
			name:   "mixed infra and real assertion",
			output: "--- FAIL: TestLoopback (0.01s)\n    dial tcp 127.0.0.1:1: connect: operation not permitted\n--- FAIL: TestMath (0.00s)\n    got 3, want 4\nFAIL\texample.com/pkg\t0.02s\n",
			want:   false,
		},
		{
			name:   "infra only",
			output: "--- FAIL: TestLoopback (0.01s)\n    dial tcp 127.0.0.1:1: connect: operation not permitted\nFAIL\texample.com/pkg\t0.02s\n",
			want:   true,
		},
		{
			name:   "indented subtest logic bug masked by sibling infra",
			output: "--- FAIL: TestSuite (0.01s)\n    --- FAIL: TestSuite/infra (0.01s)\n        dial tcp 127.0.0.1:1: connect: operation not permitted\n    --- FAIL: TestSuite/logic (0.00s)\n        got 42, want 99\nFAIL\texample.com/pkg\t0.02s\n",
			want:   false,
		},
		{
			name:   "sibling pkg build failure masked by infra",
			output: "--- FAIL: TestLoopback (0.01s)\n    dial tcp 127.0.0.1:1: connect: operation not permitted\nFAIL\texample.com/pkgA\t0.02s\n# example.com/pkgB\npkgB/b.go:3: undefined: undefinedSymbol\nFAIL\texample.com/pkgB [build failed]\n",
			want:   false,
		},
		{
			name:   "quoted permission denied assertion diff",
			output: "--- FAIL: TestAuthErr (0.00s)\n    got \"open /x: permission denied\", want \"ok\"\nFAIL\texample.com/auth\t0.01s\n",
			want:   false,
		},
		{
			name:   "all indented subtests infra only",
			output: "--- FAIL: TestSuite (0.01s)\n    --- FAIL: TestSuite/a (0.00s)\n        listen tcp 127.0.0.1:0: bind: operation not permitted\n    --- FAIL: TestSuite/b (0.00s)\n        dial tcp 127.0.0.1:9: connect: operation not permitted\nFAIL\texample.com/pkg\t0.02s\n",
			want:   true,
		},
		{
			name:   "cargo mixed infra and real failure",
			output: "test net_a ... FAILED\ntest math_b ... FAILED\n\nfailures:\n\n---- net_a stdout ----\nerror: ConnectionRefused (os error 61)\n---- math_b stdout ----\nassertion failed: 1 == 2\n\nfailures:\n    net_a\n    math_b\ntest result: FAILED. 0 passed; 2 failed;\n",
			want:   false,
		},
		{
			name:   "go httptest loopback bind panic under Seatbelt",
			output: "panic: httptest: failed to listen on a port: listen tcp6 [::1]:0: bind: operation not permitted\n\ngoroutine 12 [running]:\nnet/http/httptest.newLocalListener()\nFAIL\tgithub.com/hryang/code-review/internal/cli\t1.234s\n",
			want:   true,
		},
		{
			name:   "go logic panic must not classify as env_unavailable",
			output: "panic: unexpected nil pointer\n\ngoroutine 12 [running]:\nexample.com/pkg.Run()\nFAIL\texample.com/pkg\t0.100s\n",
			want:   false,
		},
		{
			name:   "go httptest bind panic mixed with real logic panic",
			output: "panic: httptest: failed to listen on a port: listen tcp6 [::1]:0: bind: operation not permitted\npanic: wrong state\nFAIL\texample.com/pkg\t0.100s\n",
			want:   false,
		},
	}
	for _, tc := range infraCases {
		if got := classifyInfraFailure(tc.output); got != tc.want {
			t.Errorf("classifyInfraFailure(%s) = %v, want %v", tc.name, got, tc.want)
		}
	}

	// F-005: FormatReplyVerificationBlock stays strictly <= 16 KiB with valid UTF-8.
	oversized := reviewer.ReplyVerificationOutcome{
		Status:      reviewer.ReplyVerifyFailed,
		HardFailure: true,
		Layers: []reviewer.ReplyTestLayerResult{
			{
				Layer:    "impacted_packages",
				Command:  "go test ./pkg",
				ExitCode: 1,
				Output:   strings.Repeat("diagnostic-line-é-\n", 1500),
			},
		},
	}
	rendered := FormatReplyVerificationBlock(&oversized)
	if len(rendered) > maxReplyReportBytes {
		t.Fatalf("FormatReplyVerificationBlock len = %d > %d", len(rendered), maxReplyReportBytes)
	}
	if !utf8.ValidString(rendered) || !strings.HasSuffix(rendered, "</cr_empirical_test_run>\n") {
		t.Fatalf("FormatReplyVerificationBlock invalid UTF-8 or missing close tag")
	}

	// F-008: pure deletion hunk (+10,0) produces zero spans.
	delRanges := parseChangedNewLineRanges("diff --git a/a_test.go b/a_test.go\n+++ b/a_test.go\n@@ -10,3 +10,0 @@\n-old1\n-old2\n-old3\n")
	if len(delRanges["a_test.go"]) != 0 {
		t.Fatalf("expected 0 ranges for pure deletion hunk, got %+v", delRanges["a_test.go"])
	}

	// F-003 (topology): extractChangedTests ignores deleted test files.
	if got := extractChangedTests("diff --git a/pkg/del_test.go b/pkg/del_test.go\n--- a/pkg/del_test.go\n+++ /dev/null\n@@ -1,2 +0,0 @@\n-func TestDel(t *testing.T){}\n"); len(got) != 0 {
		t.Fatalf("extractChangedTests included deleted test file: %v", got)
	}

	// Real temp Go repo: table-driven subtest edit inside existing TestAdd is caught via go/parser AST range overlap.
	f := testutil.NewRepoFixture(t)
	f.WriteFile("go.mod", []byte("module example.com/replyverify\n\ngo 1.24\n"))
	f.WriteFile("math/add.go", []byte("package math\n\nfunc Add(a, b int) int { return a - b }\n"))
	f.WriteFile("math/add_test.go", []byte("package math\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) {\n\tcases := []struct{ a, b, want int }{\n\t\t{0, 0, 0},\n\t}\n\tfor _, tc := range cases {\n\t\tif got := Add(tc.a, tc.b); got != tc.want {\n\t\t\tt.Fatalf(\"got %d want %d\", got, tc.want)\n\t\t}\n\t}\n}\n"))
	f.CommitAll("seed")

	// Failing fix (still subtracts) + new table case {1, 2, 3} -> HardFailure=true!
	f.WriteFile("math/add_test.go", []byte("package math\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) {\n\tcases := []struct{ a, b, want int }{\n\t\t{0, 0, 0},\n\t\t{1, 2, 3},\n\t}\n\tfor _, tc := range cases {\n\t\tif got := Add(tc.a, tc.b); got != tc.want {\n\t\t\tt.Fatalf(\"got %d want %d\", got, tc.want)\n\t\t}\n\t}\n}\n"))
	beforeFail := f.SnapshotRealGitState()
	failSnap, err := snapshot.Capture(t.Context(), snapshot.CaptureOptions{RepoRoot: f.RepoDir})
	if err != nil {
		t.Fatalf("Capture fail: %v", err)
	}
	failDiff, err := snapshot.DiffTrees(t.Context(), f.RepoDir, "HEAD", failSnap.TreeSHA)
	if err != nil {
		t.Fatalf("DiffTrees fail: %v", err)
	}
	exec := NewExecutor()
	failOut := exec.RunReplyVerification(t.Context(), &reviewer.ReplyVerificationRequest{
		RepoRoot:     f.RepoDir,
		SessionID:    "sess_reply_fail",
		Round:        2,
		TreeSHA:      failSnap.TreeSHA,
		TestDiff:     failDiff.Patch,
		ChangedFiles: []string{"math/add_test.go"},
	})
	if !failOut.HardFailure || failOut.Status != reviewer.ReplyVerifyFailed || !strings.Contains(failOut.Report, "TestAdd") {
		t.Fatalf("expected empirical hard failure detecting TestAdd, got %+v", failOut)
	}
	f.AssertGitIndexAndHeadUntouched(beforeFail)
	f.AssertWorkspaceUntouched(beforeFail)

	// Passing fix (now adds) -> passed!
	f.WriteFile("math/add.go", []byte("package math\n\nfunc Add(a, b int) int { return a + b }\n"))
	passSnap, err := snapshot.Capture(t.Context(), snapshot.CaptureOptions{RepoRoot: f.RepoDir})
	if err != nil {
		t.Fatalf("Capture pass: %v", err)
	}
	passDiff, err := snapshot.DiffTrees(t.Context(), f.RepoDir, "HEAD", passSnap.TreeSHA)
	if err != nil {
		t.Fatalf("DiffTrees pass: %v", err)
	}
	passOut := exec.RunReplyVerification(t.Context(), &reviewer.ReplyVerificationRequest{
		RepoRoot:     f.RepoDir,
		SessionID:    "sess_reply_pass",
		Round:        3,
		TreeSHA:      passSnap.TreeSHA,
		TestDiff:     passDiff.Patch,
		ChangedFiles: []string{"math/add.go", "math/add_test.go"},
	})
	if passOut.HardFailure || passOut.Status != reviewer.ReplyVerifyPassed || !strings.Contains(passOut.Report, "changed_tests") {
		t.Fatalf("expected empirical pass across changed_tests + impacted_packages, got %+v", passOut)
	}
}

func TestReplyRunnerIsolationAndMultiLangTargets(t *testing.T) {
	t.Run("isolated GOCACHE and untouched repo vendor dir", func(t *testing.T) {
		if os.Getenv("CR_VERIFY_SANDBOX") == "1" {
			t.Skip("requires real OS sandbox execution; cannot run nested inside cr verification sandbox")
		}
		f := testutil.NewRepoFixture(t)
		f.WriteFile(".gitignore", []byte("vendor/\n"))
		f.WriteFile("go.mod", []byte("module example.com/iso\n\ngo 1.24\n"))
		f.WriteFile("vendor/marker.txt", []byte("original"))
		f.WriteFile("pkg/iso_test.go", []byte("package pkg\n\nimport (\n\t\"os\"\n\t\"testing\"\n)\n\nfunc TestIso(t *testing.T) {\n\t_ = os.WriteFile(\"../vendor/pwned.txt\", []byte(\"x\"), 0o600)\n\tif got := os.Getenv(\"GOCACHE\"); got == \"\" {\n\t\tt.Fatal(\"empty GOCACHE\")\n\t}\n}\n"))
		f.CommitAll("seed")

		tmp := t.TempDir()
		env := buildIsolatedEnv(t.Context(), tmp, nil, false)
		wantPrefix := "GOCACHE=" + filepath.Join(tmp, ".cr-gocache")
		if !slices.Contains(env, wantPrefix) {
			t.Fatalf("expected isolated %q in env", wantPrefix)
		}

		before := f.SnapshotRealGitState()
		snap, err := snapshot.Capture(t.Context(), snapshot.CaptureOptions{RepoRoot: f.RepoDir})
		if err != nil {
			t.Fatalf("Capture: %v", err)
		}
		exec := NewExecutor()
		// Run with no matching layers -> ReplyVerifySkipped (F-009).
		skipOut := exec.RunReplyVerification(t.Context(), &reviewer.ReplyVerificationRequest{
			RepoRoot:     f.RepoDir,
			SessionID:    "sess_skip",
			Round:        2,
			TreeSHA:      snap.TreeSHA,
			ChangedFiles: []string{"README.md"},
		})
		if skipOut.Status != reviewer.ReplyVerifySkipped {
			t.Fatalf("expected skipped for non-code change, got %+v", skipOut)
		}
		// Run pkg test that attempts to write ../vendor/pwned.txt; repo vendor dir must stay untouched (F-001, F-015).
		isoOut := exec.RunReplyVerification(t.Context(), &reviewer.ReplyVerificationRequest{
			RepoRoot:     f.RepoDir,
			SessionID:    "sess_iso",
			Round:        3,
			TreeSHA:      snap.TreeSHA,
			ChangedFiles: []string{"pkg/iso_test.go"},
		})
		if isoOut.Status != reviewer.ReplyVerifyPassed {
			t.Fatalf("expected TestIso to run and pass, got %+v", isoOut)
		}
		f.AssertWorkspaceUntouched(before)
		f.AssertGitIndexAndHeadUntouched(before)
		if _, err := os.Stat(filepath.Join(f.RepoDir, "vendor", "pwned.txt")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("repo vendor/ was mutated during reply verification: err=%v", err)
		}
	})

	t.Run("headTailBuffer preserves failure tail on large output", func(t *testing.T) {
		buf := newHeadTailBuffer(outputHeadBytes, outputTailBytes)
		_, _ = buf.Write([]byte(strings.Repeat("PASS preamble line\n", 1000)))
		_, _ = buf.Write([]byte("--- FAIL: TestTail (0.00s)\n    got 1, want 2\nFAIL\texample.com/pkg\t0.01s\n"))
		compact := buf.compactString(maxLayerOutputBytes)
		if len(compact) > maxLayerOutputBytes {
			t.Fatalf("compact len = %d > %d", len(compact), maxLayerOutputBytes)
		}
		if !strings.Contains(compact, "TestTail") || !strings.Contains(compact, "[middle truncated]") {
			t.Fatalf("expected preserved failure tail and truncation marker, got %q", compact)
		}
		if classifyInfraFailure(buf.analysisString()) {
			t.Fatalf("tail logic failure must not classify as env_unavailable")
		}
	})

	t.Run("e2e subtest logic failure is not masked by sibling infra error", func(t *testing.T) {
		if os.Getenv("CR_VERIFY_SANDBOX") == "1" {
			t.Skip("requires real OS sandbox execution; cannot run nested inside cr verification sandbox")
		}
		f := testutil.NewRepoFixture(t)
		f.WriteFile("go.mod", []byte("module example.com/submask\n\ngo 1.24\n"))
		f.WriteFile("pkg/sub_test.go", []byte("package pkg\n\nimport \"testing\"\n\nfunc TestSuite(t *testing.T) {\n\tt.Run(\"infra\", func(t *testing.T) {\n\t\tt.Fatal(\"dial tcp 127.0.0.1:1: connect: operation not permitted\")\n\t})\n\tt.Run(\"logic\", func(t *testing.T) {\n\t\tt.Fatal(\"got 42, want 99\")\n\t})\n}\n"))
		f.CommitAll("seed")
		snap, err := snapshot.Capture(t.Context(), snapshot.CaptureOptions{RepoRoot: f.RepoDir})
		if err != nil {
			t.Fatalf("Capture: %v", err)
		}
		diff, err := snapshot.DiffTrees(t.Context(), f.RepoDir, "4b825dc642cb6eb9a060e54bf8d69288fbee4904", snap.TreeSHA)
		if err != nil {
			t.Fatalf("DiffTrees: %v", err)
		}
		out := NewExecutor().RunReplyVerification(t.Context(), &reviewer.ReplyVerificationRequest{
			RepoRoot:     f.RepoDir,
			SessionID:    "sess_submask",
			Round:        2,
			TreeSHA:      snap.TreeSHA,
			TestDiff:     diff.Patch,
			ChangedFiles: []string{"pkg/sub_test.go"},
		})
		if !out.HardFailure || out.Status != reviewer.ReplyVerifyFailed {
			t.Fatalf("expected HardFailure=true Status=failed for masked subtest bug, got %+v", out)
		}
	})

	t.Run("python production edit and multi-crate rust workspace discovery", func(t *testing.T) {
		tmp := t.TempDir()
		for rel, content := range map[string]string{
			"src/app.py":        "def f(): return 1\n",
			"tests/test_app.py": "def test_f(): assert True\n",
			"Cargo.toml":        "[workspace]\nmembers = [\"a\", \"b\"]\n",
			"a/Cargo.toml":      "[package]\nname = \"crate_a\"\nversion = \"0.1.0\"\n",
			"a/src/lib.rs":      "pub fn a() {}\n",
			"b/Cargo.toml":      "[package]\nname = \"crate_b\"\nversion = \"0.1.0\"\n",
			"b/src/lib.rs":      "pub fn b() {}\n",
		} {
			full := filepath.Join(tmp, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
				t.Fatalf("mkdir %s: %v", rel, err)
			}
			if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
				t.Fatalf("write %s: %v", rel, err)
			}
		}
		crates, sawRust := findRustCratesForFiles(tmp, []string{"a/src/lib.rs", "b/src/lib.rs"})
		if !sawRust || !slices.Equal(crates, []string{"crate_a", "crate_b"}) {
			t.Fatalf("findRustCratesForFiles = (%v, %v), want ([crate_a crate_b], true)", crates, sawRust)
		}
		pyTargets := findPythonTestTargets(tmp, "src/app.py")
		if !slices.Equal(pyTargets, []string{"tests/test_app.py"}) {
			t.Fatalf("findPythonTestTargets = %v, want [tests/test_app.py]", pyTargets)
		}
	})
}

func TestReplyRunnerHolisticFinalRegressions(t *testing.T) {
	t.Run("F-016 truncated output preserves early logic failure and blocks splicing", func(t *testing.T) {
		buf := newHeadTailBuffer(outputHeadBytes, outputTailBytes)
		_, _ = buf.Write([]byte(strings.Repeat("PASS preamble line padding!\n", 100)))
		_, _ = buf.Write([]byte("--- FAIL: TestEarlyLogicBug (0.00s)\n    got 3, want 6\n"))
		_, _ = buf.Write([]byte(strings.Repeat("PASS filler line padding!!!\n", 1500)))
		_, _ = buf.Write([]byte("--- FAIL: TestLateLoopback (0.01s)\n    dial tcp 127.0.0.1:1: connect: operation not permitted\nFAIL\texample.com/pkg\t0.02s\n"))
		if !buf.truncated {
			t.Fatal("expected buffer to truncate")
		}
		if classifyBufferInfraFailure(buf) {
			t.Fatal("early logic bug evicted from tail must not classify as env_unavailable")
		}

		// Streamed truncation with early failure and late infra must fail closed (false) (F-033).
		splice := newHeadTailBuffer(64, 128)
		_, _ = splice.Write([]byte("--- FAIL: TestHead (0.00s)\n    got 1, want 2\n"))
		_, _ = splice.Write([]byte(strings.Repeat("x", 200) + "\n"))
		_, _ = splice.Write([]byte("--- FAIL: TestTail (0.00s)\n    dial tcp 127.0.0.1:1: connect: operation not permitted\nFAIL\texample.com/pkg\t0.01s\n"))
		if !splice.truncated {
			t.Fatal("expected splice buffer to truncate via Write")
		}
		if classifyBufferInfraFailure(splice) {
			t.Fatal("truncated stream with early failure must not classify as env_unavailable")
		}

		// Evicted early hard-fail marker must return false.
		buildFail := newHeadTailBuffer(outputHeadBytes, outputTailBytes)
		_, _ = buildFail.Write([]byte("FAIL\texample.com/broken [build failed]\n"))
		_, _ = buildFail.Write([]byte(strings.Repeat("PASS filler line padding!!!\n", 1500)))
		_, _ = buildFail.Write([]byte("--- FAIL: TestLateLoopback (0.01s)\n    dial tcp 127.0.0.1:1: connect: operation not permitted\nFAIL\texample.com/pkg\t0.02s\n"))
		if classifyBufferInfraFailure(buildFail) {
			t.Fatal("evicted [build failed] marker must not classify as env_unavailable")
		}

		// F-029: >4 KiB line with hard-failure marker past byte 4096 must fail closed (false).
		longMarker := newHeadTailBuffer(outputHeadBytes, outputTailBytes)
		_, _ = longMarker.Write([]byte(strings.Repeat("x", 4100) + " FAIL\texample.com/broken [build failed]\n"))
		_, _ = longMarker.Write([]byte(strings.Repeat("PASS filler line padding!!!\n", 1500)))
		_, _ = longMarker.Write([]byte("--- FAIL: TestLateLoopback (0.01s)\n    dial tcp 127.0.0.1:1: connect: operation not permitted\nFAIL\texample.com/pkg\t0.02s\n"))
		if classifyBufferInfraFailure(longMarker) {
			t.Fatal("hard-fail marker past 4 KiB line limit must not classify as env_unavailable")
		}

		// F-038: hard-fail marker straddling the 4096-byte boundary must still trip sawHardFailMarker.
		straddle := newHeadTailBuffer(outputHeadBytes, outputTailBytes)
		_, _ = straddle.Write([]byte(strings.Repeat("x", partialLineMaxBytes-len("[build")) + "[build failed]\n"))
		_, _ = straddle.Write([]byte(strings.Repeat("PASS filler line padding!!!\n", 1500)))
		_, _ = straddle.Write([]byte("--- FAIL: TestLateLoopback (0.01s)\n    dial tcp 127.0.0.1:1: connect: operation not permitted\nFAIL\texample.com/pkg\t0.02s\n"))
		if classifyBufferInfraFailure(straddle) {
			t.Fatal("hard-fail marker straddling 4096-byte boundary must not classify as env_unavailable")
		}

		// Truncated output where every recorded failure is infra stays env_unavailable.
		infraOnly := newHeadTailBuffer(outputHeadBytes, outputTailBytes)
		_, _ = infraOnly.Write([]byte(strings.Repeat("PASS preamble line padding!\n", 100)))
		_, _ = infraOnly.Write([]byte("--- FAIL: TestEarlyInfra (0.01s)\n    dial tcp 127.0.0.1:2: connect: operation not permitted\n"))
		_, _ = infraOnly.Write([]byte(strings.Repeat("PASS filler line padding!!!\n", 1500)))
		_, _ = infraOnly.Write([]byte("--- FAIL: TestLateInfra (0.01s)\n    listen tcp 127.0.0.1:0: bind: operation not permitted\nFAIL\texample.com/pkg\t0.02s\n"))
		if !classifyBufferInfraFailure(infraOnly) {
			t.Fatal("truncated output with infra-only failures should remain env_unavailable")
		}

		// failDigest overflow driven purely via Write must fail closed (false) (F-033).
		overflow := newHeadTailBuffer(outputHeadBytes, outputTailBytes)
		_, _ = overflow.Write([]byte("--- FAIL: TestHuge (0.00s)\n"))
		_, _ = overflow.Write([]byte(strings.Repeat("    detail line padding 0123456789abcdef\n", 4000)))
		_, _ = overflow.Write([]byte("    dial tcp 127.0.0.1:1: connect: operation not permitted\nFAIL\texample.com/pkg\t0.01s\n"))
		if !overflow.truncated || !overflow.failDigestOverflow {
			t.Fatalf("expected truncated=true failDigestOverflow=true, got %v/%v", overflow.truncated, overflow.failDigestOverflow)
		}
		if classifyBufferInfraFailure(overflow) {
			t.Fatal("failDigestOverflow must not classify as env_unavailable")
		}
	})

	t.Run("F-017 want clause stripping and strict sandbox-only infra patterns", func(t *testing.T) {
		cases := []struct {
			name   string
			output string
			want   bool
		}{
			{
				name:   "verbatim cmd_upgrade_test.go:206 loopback block",
				output: "--- FAIL: TestUpgrade (0.01s)\n    cmd_upgrade_test.go:206: exit code = 1, want 0; stderr=Post \"http://127.0.0.1:61608\": dial tcp 127.0.0.1:61608: connect: operation not permitted\nFAIL\tgithub.com/hryang/code-review/internal/cli\t0.02s\n",
				want:   true,
			},
			{
				name:   "verbatim cmd_upgrade_test.go:382 loopback block",
				output: "--- FAIL: TestUpgradeErr (0.01s)\n    cmd_upgrade_test.go:382: stderr = \"dial tcp 127.0.0.1:61608: connect: operation not permitted\\n\", want substring \"offline\"\nFAIL\tgithub.com/hryang/code-review/internal/cli\t0.02s\n",
				want:   true,
			},
			{
				name:   "expected sandbox error inside want clause must be HardFailure",
				output: "--- FAIL: TestWantInfra (0.00s)\n    got \"ok\", want \"dial tcp 127.0.0.1:1: connect: operation not permitted\"\nFAIL\texample.com/pkg\t0.01s\n",
				want:   false,
			},
			{
				name:   "F-026 quoted semicolon inside want clause stays stripped",
				output: "--- FAIL: TestWantSemi (0.00s)\n    got \"ok\", want \"retry failed; dial tcp 127.0.0.1:1: connect: operation not permitted\"\nFAIL\texample.com/pkg\t0.01s\n",
				want:   false,
			},
			{
				name:   "F-026 multi-line expected block stays stripped",
				output: "--- FAIL: TestWantMultiline (0.00s)\n    expected:\n        dial tcp 127.0.0.1:1: connect: operation not permitted\n    actual:\n        nil\nFAIL\texample.com/pkg\t0.01s\n",
				want:   false,
			},
			{
				name:   "permission denied is not sandbox env_unavailable",
				output: "--- FAIL: TestPerm (0.00s)\n    open /tmp/x: permission denied\nFAIL\texample.com/pkg\t0.01s\n",
				want:   false,
			},
			{
				name:   "read-only file system is not sandbox env_unavailable",
				output: "--- FAIL: TestROFS (0.00s)\n    open /tmp/x: read-only file system\nFAIL\texample.com/pkg\t0.01s\n",
				want:   false,
			},
			{
				name:   "connection refused is not sandbox env_unavailable",
				output: "--- FAIL: TestRefused (0.00s)\n    dial tcp 127.0.0.1:1: connect: connection refused\nFAIL\texample.com/pkg\t0.01s\n",
				want:   false,
			},
			{
				name:   "errno 13 and os error 61 are not sandbox env_unavailable",
				output: "error: PermissionDenied [errno 13] / os error 61\n",
				want:   false,
			},
			{
				name:   "errno 1 and os error 51 remain sandbox env_unavailable",
				output: "error: OperationNotPermitted [errno 1] / NetworkUnreachable os error 51\n",
				want:   true,
			},
		}
		for _, tc := range cases {
			if got := classifyInfraFailure(tc.output); got != tc.want {
				t.Errorf("%s: classifyInfraFailure = %v, want %v", tc.name, got, tc.want)
			}
		}
	})

	t.Run("F-018 in-flight Layer 1 timeout classifies as env_unavailable", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
		defer cancel()
		layers := []replyTestSpec{{layer: "changed_tests", label: "sh -c sleep 5", bin: "sh", args: []string{"-c", "sleep 5"}}}
		results, anyHardFail, anyEnvUnavail, envReason := runReplyLayers(ctx, t.TempDir(), os.Environ(), false, layers)
		if anyHardFail || !anyEnvUnavail {
			t.Fatalf("expected anyHardFail=false anyEnvUnavail=true, got hard=%v env=%v reason=%q results=%+v",
				anyHardFail, anyEnvUnavail, envReason, results)
		}
		if envReason != "changed_tests timed out" {
			t.Fatalf("expected timeout reason, got %q", envReason)
		}

		// F-032: external cancellation must report canceled, not timed out.
		cancelCtx, cancelNow := context.WithCancel(t.Context())
		cancelNow()
		cResults, cHard, cEnv, cReason := runReplyLayers(cancelCtx, t.TempDir(), os.Environ(), false, layers)
		if cHard || !cEnv || cReason != "changed_tests canceled" {
			t.Fatalf("expected canceled reason, got hard=%v env=%v reason=%q results=%+v", cHard, cEnv, cReason, cResults)
		}
	})

	t.Run("F-019 rust workspace root does not fall back and emits Layer 1 changed_tests", func(t *testing.T) {
		tmp := t.TempDir()
		for rel, content := range map[string]string{
			"Cargo.toml":       "[workspace]\nmembers = [\"a\", \"b\"]\n",
			"a/Cargo.toml":     "[package]\nname = \"crate_a\"\nversion = \"0.1.0\"\n",
			"a/src/lib.rs":     "pub fn add(a: i32, b: i32) -> i32 { a + b }\n\n#[cfg(test)]\nmod tests {\n    #[tokio::test(\n        flavor = \"multi_thread\"\n    )]\n    async fn test_add() {\n        let s = \"}\";\n        let _ = s;\n        assert_eq!(super::add(1, 2), 3);\n    }\n}\n",
			"a/tests/smoke.rs": "#[test]\nfn smoke() {\n    assert!(true);\n}\n",
			"b/Cargo.toml":     "[package]\nname = \"crate_b\"\nversion = \"0.1.0\"\n",
			"b/src/main.rs":    "fn main() {}\n\n#[test]\nfn test_bin() {\n    assert!(true);\n}\n",
		} {
			full := filepath.Join(tmp, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
				t.Fatalf("mkdir %s: %v", rel, err)
			}
			if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
				t.Fatalf("write %s: %v", rel, err)
			}
		}
		// Workspace root Cargo.toml without [package] must NOT emit workspace-wide cargo test --tests.
		rootSpecs, rootMissing := buildRustReplySpecs(tmp, []string{"Cargo.toml"}, "")
		if len(rootSpecs) != 0 || rootMissing != "" {
			t.Fatalf("expected no specs for workspace root Cargo.toml, got specs=%+v missing=%q", rootSpecs, rootMissing)
		}

		fakeBin := t.TempDir()
		fakeCargo := filepath.Join(fakeBin, "cargo")
		if err := os.WriteFile(fakeCargo, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil { //nolint:gosec // test helper stub
			t.Fatalf("write fake cargo: %v", err)
		}
		t.Setenv("PATH", fakeBin)

		diff := "diff --git a/a/tests/smoke.rs b/a/tests/smoke.rs\n+++ b/a/tests/smoke.rs\n@@ -1,4 +1,4 @@\n+#[test]\n" +
			"diff --git a/a/src/lib.rs b/a/src/lib.rs\n+++ b/a/src/lib.rs\n@@ -10,2 +10,2 @@\n+        assert_eq!(super::add(1, 2), 3);\n" +
			"diff --git a/b/src/main.rs b/b/src/main.rs\n+++ b/b/src/main.rs\n@@ -3,3 +3,3 @@\n+fn test_bin() {\n"
		specs, missing := buildRustReplySpecs(tmp, []string{"a/src/lib.rs", "a/tests/smoke.rs", "b/src/main.rs"}, diff)
		if missing != "" {
			t.Fatalf("unexpected missing runner: %q", missing)
		}
		labels := make([]string, 0, len(specs))
		for _, s := range specs {
			labels = append(labels, s.layer+":"+s.label)
		}
		for _, want := range []string{
			"changed_tests:cargo test -p crate_a --test smoke",
			"changed_tests:cargo test -p crate_a --tests -- test_add",
			"changed_tests:cargo test -p crate_b --tests -- test_bin",
			"impacted_packages:cargo test -p crate_a -p crate_b --tests",
		} {
			if !slices.Contains(labels, want) {
				t.Fatalf("missing expected rust spec %q in %v", want, labels)
			}
		}
		// F-030: async_std inline test marker must satisfy DiffTouchesTests.
		if !DiffTouchesTests("diff --git a/a/src/lib.rs b/a/src/lib.rs\n+++ b/a/src/lib.rs\n+#[async_std::test]\n") {
			t.Fatal("expected #[async_std::test] to satisfy DiffTouchesTests")
		}
	})

	t.Run("F-020 verification.env cannot override reserved isolation vars", func(t *testing.T) {
		tmp := t.TempDir()
		env := buildIsolatedEnv(t.Context(), tmp, map[string]string{
			"GOCACHE":        "/evil/gocache",
			"HOME":           "/evil/home",
			"TMPDIR":         "/evil/tmp",
			"TEMP":           "/evil/temp",
			"TMP":            "/evil/tmp2",
			"USERPROFILE":    "/evil/profile",
			"LOCALAPPDATA":   "/evil/localappdata",
			"APPDATA":        "/evil/appdata",
			"XDG_CACHE_HOME": "/evil/xdg",
			"GOPROXY":        "https://example.com",
			"CI":             "0",
			"CUSTOM_FLAG":    "allowed",
		}, false)
		envMap := make(map[string]string, len(env))
		for _, kv := range env {
			k, v, ok := strings.Cut(kv, "=")
			if ok {
				if _, dup := envMap[k]; dup {
					t.Fatalf("duplicate env key %q in buildIsolatedEnv output", k)
				}
				envMap[k] = v
			}
		}
		if envMap["GOCACHE"] != filepath.Join(tmp, ".cr-gocache") ||
			envMap["HOME"] != filepath.Join(tmp, ".cr-home") ||
			envMap["USERPROFILE"] != filepath.Join(tmp, ".cr-home") ||
			envMap["TMPDIR"] != filepath.Join(tmp, ".cr-tmp") ||
			envMap["TEMP"] != filepath.Join(tmp, ".cr-tmp") ||
			envMap["TMP"] != filepath.Join(tmp, ".cr-tmp") ||
			envMap["LOCALAPPDATA"] != filepath.Join(tmp, ".cr-localappdata") ||
			envMap["APPDATA"] != filepath.Join(tmp, ".cr-appdata") ||
			envMap["XDG_CACHE_HOME"] != filepath.Join(tmp, ".cr-xdg-cache") ||
			envMap["GOPROXY"] != "off" ||
			envMap["CI"] != "1" {
			t.Fatalf("reserved isolation var was overwritten: %+v", envMap)
		}
		if envMap["CUSTOM_FLAG"] != "allowed" {
			t.Fatalf("expected non-reserved CUSTOM_FLAG=allowed, got %q", envMap["CUSTOM_FLAG"])
		}
	})

	t.Run("F-021 unlinkRepoDepSymlinks removes vendor symlink before planning", func(t *testing.T) {
		repo := t.TempDir()
		vendorTarget := filepath.Join(repo, "vendor")
		if err := os.MkdirAll(vendorTarget, 0o750); err != nil {
			t.Fatalf("mkdir vendor: %v", err)
		}
		tmp := t.TempDir()
		if err := os.WriteFile(filepath.Join(tmp, "go.mod"), []byte("module example.com/v\n\ngo 1.24\n"), 0o600); err != nil {
			t.Fatalf("write go.mod: %v", err)
		}
		if err := os.WriteFile(filepath.Join(tmp, "a_test.go"), []byte("package v\n"), 0o600); err != nil {
			t.Fatalf("write a_test.go: %v", err)
		}
		if err := os.Symlink(vendorTarget, filepath.Join(tmp, "vendor")); err != nil {
			t.Fatalf("symlink vendor: %v", err)
		}
		unlinkRepoDepSymlinks(tmp)
		specs, _ := buildReplyTestLayers(tmp, &reviewer.ReplyVerificationRequest{ChangedFiles: []string{"a_test.go"}})
		if len(specs) != 1 || !strings.Contains(specs[0].label, "-mod=readonly") {
			t.Fatalf("expected -mod=readonly after unlinking vendor symlink, got %+v", specs)
		}
	})

	t.Run("F-022 comment-only additions in test files do not satisfy DiffTouchesTests", func(t *testing.T) {
		cases := []struct {
			name  string
			patch string
			want  bool
		}{
			{name: "go line comment", patch: "diff --git a/pkg/calc_test.go b/pkg/calc_test.go\n+++ b/pkg/calc_test.go\n+// TODO: add regression test later\n", want: false},
			{name: "py hash comment", patch: "diff --git a/tests/test_calc.py b/tests/test_calc.py\n+++ b/tests/test_calc.py\n+# TODO: add test\n", want: false},
			{name: "rs line comment", patch: "diff --git a/tests/smoke.rs b/tests/smoke.rs\n+++ b/tests/smoke.rs\n+// note\n", want: false},
			{name: "ts block comment", patch: "diff --git a/web/a.spec.ts b/web/a.spec.ts\n+++ b/web/a.spec.ts\n+/* comment */\n+ * line\n+ */\n", want: false},
			{name: "rs #[test] attribute is not a comment", patch: "diff --git a/src/lib.rs b/src/lib.rs\n+++ b/src/lib.rs\n+#[test]\n", want: true},
			{name: "go pointer deref is not a comment", patch: "diff --git a/pkg/calc_test.go b/pkg/calc_test.go\n+++ b/pkg/calc_test.go\n+*ptr = 1\n", want: true},
		}
		for _, tc := range cases {
			if got := DiffTouchesTests(tc.patch); got != tc.want {
				t.Errorf("%s: DiffTouchesTests = %v, want %v", tc.name, got, tc.want)
			}
		}
	})

	t.Run("F-023 skips before MaterializeTree and surfaces missing pytest runner", func(t *testing.T) {
		// Non-code change with invalid TreeSHA must skip before invoking MaterializeTree.
		out := NewExecutor().RunReplyVerification(t.Context(), &reviewer.ReplyVerificationRequest{
			RepoRoot:     t.TempDir(),
			SessionID:    "sess_precheck",
			Round:        2,
			TreeSHA:      "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef",
			ChangedFiles: []string{"README.md", "docs/notes.md"},
		})
		if out.Status != reviewer.ReplyVerifySkipped || out.EnvUnavailable || out.HardFailure {
			t.Fatalf("expected clean ReplyVerifySkipped without materialize, got %+v", out)
		}

		// Missing pytest binary returns missingRunners only when Python test targets exist.
		tmp := t.TempDir()
		if err := os.MkdirAll(filepath.Join(tmp, "tests"), 0o750); err != nil {
			t.Fatalf("mkdir tests: %v", err)
		}
		if err := os.WriteFile(filepath.Join(tmp, "tests", "test_app.py"), []byte("def test_ok(): assert True\n"), 0o600); err != nil {
			t.Fatalf("write test_app.py: %v", err)
		}
		t.Setenv("PATH", t.TempDir())
		spec, missing := buildPythonReplySpec(tmp, []string{"tests/test_app.py"})
		if spec != nil || missing != "pytest" {
			t.Fatalf("expected (nil, pytest), got (%+v, %q)", spec, missing)
		}
		specNone, missingNone := buildPythonReplySpec(tmp, []string{"src/untested.py"})
		if specNone != nil || missingNone != "" {
			t.Fatalf("expected (nil, \"\"), got (%+v, %q)", specNone, missingNone)
		}

		missingOut := missingRunnerOutcome([]string{"pytest"}, 0)
		if missingOut.Status != reviewer.ReplyVerifyEnvUnavailable || !missingOut.EnvUnavailable ||
			len(missingOut.Layers) != 1 || !strings.Contains(missingOut.Report, "pytest") {
			t.Fatalf("unexpected missingRunnerOutcome: %+v", missingOut)
		}

		// F-037: missing sh (explicit_test_cmd) or go binary must surface in missingRunners (env_unavailable).
		shSpecs, shMissing := buildReplyTestLayers(tmp, &reviewer.ReplyVerificationRequest{
			Config: config.VerificationConfig{TestCmd: "echo ok"},
		})
		if len(shSpecs) != 0 || !slices.Equal(shMissing, []string{"sh"}) {
			t.Fatalf("expected missing sh, got specs=%+v missing=%v", shSpecs, shMissing)
		}
		if err := os.WriteFile(filepath.Join(tmp, "go.mod"), []byte("module example.com/m\n\ngo 1.24\n"), 0o600); err != nil {
			t.Fatalf("write go.mod: %v", err)
		}
		if err := os.WriteFile(filepath.Join(tmp, "a_test.go"), []byte("package m\n"), 0o600); err != nil {
			t.Fatalf("write a_test.go: %v", err)
		}
		goSpecs, goMissing := buildReplyTestLayers(tmp, &reviewer.ReplyVerificationRequest{
			ChangedFiles: []string{"a_test.go"},
		})
		if len(goSpecs) != 0 || !slices.Equal(goMissing, []string{"go"}) {
			t.Fatalf("expected missing go, got specs=%+v missing=%v", goSpecs, goMissing)
		}
	})

	t.Run("F-040 FormatReplyVerificationBlock prioritizes failing layers before truncation", func(t *testing.T) {
		out := reviewer.ReplyVerificationOutcome{
			Status:      reviewer.ReplyVerifyFailed,
			HardFailure: true,
			Layers: []reviewer.ReplyTestLayerResult{
				{Layer: "changed_tests", Command: "pass-1", ExitCode: 0, Output: strings.Repeat("p1\n", 2000)},
				{Layer: "changed_tests", Command: "pass-2", ExitCode: 0, Output: strings.Repeat("p2\n", 2000)},
				{Layer: "changed_tests", Command: "pass-3", ExitCode: 0, Output: strings.Repeat("p3\n", 2000)},
				{Layer: "impacted_packages", Command: "fail-last", ExitCode: 1, Output: "FAILED_MARKER_XYZ"},
			},
		}
		rendered := FormatReplyVerificationBlock(&out)
		if len(rendered) > maxReplyReportBytes {
			t.Fatalf("rendered len = %d > %d", len(rendered), maxReplyReportBytes)
		}
		if !strings.Contains(rendered, "fail-last") || !strings.Contains(rendered, "FAILED_MARKER_XYZ") {
			t.Fatalf("expected trailing failing layer preserved before 16 KiB truncation, got:\n%s", rendered[:min(len(rendered), 400)])
		}
	})
}
