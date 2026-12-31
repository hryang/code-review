package reviewer

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hryang/code-review/internal/diffpack"
	"github.com/hryang/code-review/internal/lens"
	"github.com/hryang/code-review/internal/protocol"
)

func TestFrameStaticReadOnlyReportStripsPassAndPrefixes(t *testing.T) {
	report := "## Verification\nVERIFICATION_STATUS: pass\n- [blocking] pkg/a.go:1 crash\n  `Verification_Status: passed`\n"
	framed := FrameStaticReadOnlyReport(report)
	if !strings.HasPrefix(framed, StaticReadOnlyFallbackPrefix) {
		t.Fatalf("missing static prefix:\n%s", framed)
	}
	if strings.Contains(strings.ToLower(framed), "verification_status: pass") {
		t.Fatalf("runtime pass authority was not stripped:\n%s", framed)
	}
	if !strings.Contains(framed, "pkg/a.go:1 crash") {
		t.Fatalf("finding evidence lost:\n%s", framed)
	}
	// Idempotent framing must not duplicate the marker.
	again := FrameStaticReadOnlyReport(framed)
	if strings.Count(again, StaticReadOnlyFallbackPrefix) != 1 {
		t.Fatalf("prefix duplicated:\n%s", again)
	}
}

func TestCollectStaticDiagnosticsFiltersChangedFilesAndStaysZeroWrite(t *testing.T) {
	repo := t.TempDir()
	if err := os.WriteFile(filepath.Join(repo, "go.mod"), []byte("module example.com/diag\n\ngo 1.24\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, "pkg"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "pkg", "a.go"), []byte("package pkg\nfunc A() int { return 1 }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "pkg", "b.go"), []byte("package pkg\nfunc B() int { return 2 }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	beforeA, _ := os.ReadFile(filepath.Join(repo, "pkg", "a.go"))
	beforeB, _ := os.ReadFile(filepath.Join(repo, "pkg", "b.go"))

	binDir := t.TempDir()
	fakeGo := filepath.Join(binDir, "go")
	script := `#!/bin/sh
printf '%s\n' 'pkg/a.go:3:2: changed file warning'
printf '%s\n' 'pkg/b.go:4:2: unchanged file noise'
exit 1
`
	if err := os.WriteFile(fakeGo, []byte(script), 0o700); err != nil { //nolint:gosec // fake go tool in test temp dir
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	diag := CollectStaticDiagnostics(t.Context(), repo, []string{"pkg/a.go"})
	if !strings.Contains(diag.Block, "<cr_static_diagnostics") || !strings.Contains(diag.Block, "pkg/a.go:3:2: changed file warning") {
		t.Fatalf("missing filtered diagnostics block: %q", diag.Block)
	}
	if strings.Contains(diag.Block, "pkg/b.go") {
		t.Fatalf("unchanged file noise leaked: %q", diag.Block)
	}
	if diffpack.EffectivePromptBytes(diag.Block) > StaticDiagnosticsMaxEff {
		t.Fatalf("diagnostics block %d eff > %d", diffpack.EffectivePromptBytes(diag.Block), StaticDiagnosticsMaxEff)
	}
	if diag.Digest == "" {
		t.Fatal("expected non-empty digest")
	}
	afterA, _ := os.ReadFile(filepath.Join(repo, "pkg", "a.go"))
	afterB, _ := os.ReadFile(filepath.Join(repo, "pkg", "b.go"))
	if !bytes.Equal(beforeA, afterA) || !bytes.Equal(beforeB, afterB) {
		t.Fatal("static diagnostics mutated reviewed files")
	}
	entries, err := os.ReadDir(repo)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("static diagnostics created repo files: %v", entries)
	}
}

func TestCollectStaticDiagnosticsSilentOnCanceledContext(t *testing.T) {
	repo := t.TempDir()
	if err := os.WriteFile(filepath.Join(repo, "go.mod"), []byte("module example.com/diag\n\ngo 1.24\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "a.go"), []byte("package diag\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if diag := CollectStaticDiagnostics(ctx, repo, []string{"a.go"}); diag.Block != "" || diag.Digest != "" {
		t.Fatalf("canceled diagnostics should degrade silently, got %+v", diag)
	}
}

func TestWaveCheckpointFingerprintIncludesStaticDiagnosticsDigest(t *testing.T) {
	ckpt := &waveCheckpoint{manifest: waveCheckpointManifest{
		PromptSchemaVersion: promptSchemaVersion,
		WholeRepoTreeSHA:    "tree",
		BaseTreeSHA:         "base",
	}}
	resolved := newBaseResolvedLensForTest()
	task := &waveTask{lens: resolved, repoCtx: &RepoContextSummary{StaticDiagnosticsDigest: "digest-a"}}
	fpA := ckpt.taskFingerprint(task, nil)
	task.repoCtx.StaticDiagnosticsDigest = "digest-b"
	fpB := ckpt.taskFingerprint(task, nil)
	if fpA == fpB {
		t.Fatal("StaticDiagnosticsDigest change must invalidate task fingerprint")
	}
}

func TestLeadRound1PromptInjectsStaticDiagnostics(t *testing.T) {
	block := "<cr_static_diagnostics tool=\"go vet\">\npkg/a.go:3:2: bad\n</cr_static_diagnostics>\n"
	prompt := BuildLeadRound1Prompt(&LeadRound1PromptInput{BaseRef: "main", TreeSHA: "tree", StaticDiagnostics: block})
	if !strings.Contains(prompt, block) {
		t.Fatalf("lead prompt missing static diagnostics:\n%s", prompt)
	}
}

func newBaseResolvedLensForTest() lens.ResolvedLens {
	return lens.ResolvedLens{ID: lensIDCorrectness, Enabled: true, ResolvedSource: protocol.LensResolvedVendored, Tier: "heavy", Model: "m"}
}
