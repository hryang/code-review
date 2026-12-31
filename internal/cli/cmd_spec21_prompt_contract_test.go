package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/hryang/code-review/internal/diffpack"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/telemetry"
	"github.com/hryang/code-review/internal/testutil"
)

var staticPromptRoles = []string{"standards", "correctness", "simplification", "security", "custom_static"}

func TestSpec21StaticShardPromptsIsolateSpecAndAlignGlobalHeader(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("README.md", []byte("# CLI Demo\n\nCommand-line tool for local developer workflows.\n"))
	f.WriteFile("GLOSSARY.md", []byte("# Glossary\n\nDomain vocabulary.\n"))
	f.WriteFile("CODING_STANDARDS.md", []byte("# Standards\n\nKeep state atomic.\n"))
	f.WriteFile(".golangci.yml", []byte("version: \"2\"\n"))
	f.WriteFile("docs/specs/21-demo/spec.md", []byte("# Spec 21 Demo\n\n## Requirements\n\nBase requirement.\n"))
	f.WriteFile("auth/handler.go", []byte("package auth\n\nfunc Check(x int) bool { return x > 0 }\n"))
	f.WriteFile("pkg/alpha/alpha.go", []byte("package alpha\n\nfunc Alpha(x int) int { return x }\n"))
	f.WriteFile("pkg/beta/beta.go", []byte("package beta\n\nfunc Beta() int { return 1 }\n"))
	f.WriteFile("pkg/gamma/gamma.go", []byte("package gamma\n\nfunc Gamma() int { return 1 }\n"))
	f.WriteFile("pkg/delta/delta.go", []byte("package delta\n\nfunc Delta() int { return 1 }\n"))
	f.WriteFile("pkg/old/old.go", []byte("package old\n\nfunc Removed() {}\n"))
	f.WriteFile("pkg/ren/old.go", []byte(renamedStaticFileSource(1)))
	f.CommitAll("seed spec21 prompt contract repo")

	// Working tree changes span multiple code shards plus Tier 0 doc / deleted / renamed files.
	f.WriteFile("docs/specs/21-demo/spec.md", []byte("# Spec 21 Demo\n\n## Requirements\n\nUpdated requirement.\n"))
	f.WriteFile("auth/handler.go", []byte("package auth\n\nfunc Check(x int) bool { return x >= 0 }\n"))
	f.WriteFile("pkg/alpha/alpha.go", []byte("package alpha\n\nfunc Alpha(x int, y int) int { return x + y }\n"))
	f.WriteFile("pkg/beta/beta.go", []byte("package beta\n\nfunc Beta() int { return 2 }\n"))
	f.WriteFile("pkg/gamma/gamma.go", []byte("package gamma\n\nfunc Gamma() int { return 2 }\n"))
	f.WriteFile("pkg/delta/delta.go", []byte("package delta\n\nfunc Delta() int { return 2 }\n"))
	f.RemoveFile("pkg/old/old.go")
	f.WriteFile("pkg/ren/new.go", []byte(renamedStaticFileSource(2)))
	f.RemoveFile("pkg/ren/old.go")
	f.WriteConfig("session:\n  shard_max_files: 2\nlenses:\n  simplification:\n    enabled: true\n  security:\n    model: gemini-helium-high\n")

	lensesDir := filepath.Join(f.CRHome, "lenses")
	if err := os.MkdirAll(lensesDir, 0o700); err != nil {
		t.Fatalf("mkdir lenses dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(lensesDir, "custom_static.md"), []byte("---\nname: custom_static\n---\n# Custom Static Lens\nCheck custom rules.\n"), 0o600); err != nil {
		t.Fatalf("write custom lens: %v", err)
	}

	sr := testutil.NewScriptedRunner()
	for _, role := range []string{"spec", "standards", "architecture", "correctness", "simplification", "security", "custom_static"} {
		sr.OnRole(role, testutil.ScriptedResponse{Result: protocol.RunResult{Output: cliTestLensOutput(role)}})
	}
	sr.OnRole("lead_reviewer", testutil.ScriptedResponse{Result: protocol.RunResult{JSON: []byte(`{"new_findings":[],"suppressed_by_precedent":[]}`)}})

	code, stdout, stderr := runSpec15CLI(t, f, sr, "start", "--spec", "docs/specs/21-demo/spec.md", "--no-exec-verify", "--json")
	if code != protocol.ExitApproved {
		t.Fatalf("start exit=%d stderr=%s stdout=%s", code, stderr, stdout)
	}

	var (
		header   string
		requests []protocol.RunRequest
	)
	for _, role := range staticPromptRoles {
		roleReqs := sr.RequestsForRole(role)
		if len(roleReqs) == 0 {
			t.Fatalf("expected shard requests for %q", role)
		}
		requests = append(requests, roleReqs...)
		for i := range roleReqs {
			prompt := roleReqs[i].Prompt
			if !strings.HasPrefix(prompt, "<cr_context>\n<cr_global_header>\n") {
				t.Fatalf("%s prompt must start with <cr_context> then <cr_global_header>:\n%s", role, prompt)
			}
			gotHeader := extractPromptBlock(t, prompt, "cr_global_header")
			if header == "" {
				header = gotHeader
			} else if gotHeader != header {
				t.Fatalf("%s global header is not byte-identical across shards/static lenses:\n--- first ---\n%s\n--- got ---\n%s", role, header, gotHeader)
			}
			if eff := diffpack.EffectivePromptBytes(gotHeader); eff > 6*1024 {
				t.Errorf("%s global header effective bytes=%d > 6 KiB", role, eff)
			}
			headerIdx := strings.Index(prompt, "<cr_global_header>")
			pathIdx := strings.Index(prompt, "snapshot_patch_path:")
			scopeIdx := strings.Index(prompt, "<cr_shard_scope>")
			shardIdx := strings.Index(prompt, "<cr_shard_context")
			lensIdx := strings.Index(prompt, "lens_id:")
			if headerIdx < 0 || pathIdx < 0 || shardIdx < 0 || lensIdx < 0 {
				t.Fatalf("%s prompt missing expected ordering blocks: header=%d path=%d scope=%d shard=%d lens=%d\n%s",
					role, headerIdx, pathIdx, scopeIdx, shardIdx, lensIdx, prompt)
			}
			if scopeIdx >= 0 && (headerIdx >= pathIdx || pathIdx >= scopeIdx || scopeIdx >= shardIdx || shardIdx >= lensIdx) {
				t.Errorf("%s prompt block ordering must be header < snapshot_patch_path < shard_scope < shard_context < lens_id: header=%d path=%d scope=%d shard=%d lens=%d",
					role, headerIdx, pathIdx, scopeIdx, shardIdx, lensIdx)
			}
			if scopeIdx < 0 && (headerIdx >= pathIdx || pathIdx >= shardIdx || shardIdx >= lensIdx) {
				t.Errorf("%s prompt block ordering must be header < snapshot_patch_path < shard_context < lens_id: header=%d path=%d scope=%d shard=%d lens=%d",
					role, headerIdx, pathIdx, scopeIdx, shardIdx, lensIdx)
			}
		}
	}

	for _, want := range []string{
		"[NON-INTERACTIVE HEADLESS CONSTRAINTS]",
		"Read-only workspace",
		"- [D] pkg/old/old.go\n",
		"- [R] pkg/ren/old.go -> pkg/ren/new.go\n",
		"- [M] auth/handler.go\n",
		"- pkg/old/old.go:3 Removed [deleted]\n",
		"- pkg/alpha/alpha.go:3 Alpha [signature]\n",
	} {
		if !strings.Contains(header, want) {
			t.Errorf("global header missing %q:\n%s", want, header)
		}
	}

	// Prove cross-shard awareness: at least one shard scope omits the deleted/renamed file
	// while its global header still lists it.
	sawScopeMissingDeleted := false
	sawScopeMissingRenamed := false
	for i := range requests {
		if !strings.Contains(requests[i].Prompt, "<cr_shard_scope>") {
			continue
		}
		scope := extractPromptBlock(t, requests[i].Prompt, "cr_shard_scope")
		if !strings.Contains(scope, "pkg/old/old.go") {
			sawScopeMissingDeleted = true
		}
		if !strings.Contains(scope, "pkg/ren/new.go") {
			sawScopeMissingRenamed = true
		}
	}
	if !sawScopeMissingDeleted || !sawScopeMissingRenamed {
		t.Fatalf("expected multiple code shards where some shard scopes omit deleted/renamed files (missingDeleted=%v missingRenamed=%v)",
			sawScopeMissingDeleted, sawScopeMissingRenamed)
	}

	// Knowledge packs isolate spec paths while preserving tier isolation, security trust boundary,
	// and standards canonical docs + linter configs.
	for _, role := range staticPromptRoles {
		for _, req := range sr.RequestsForRole(role) {
			pack := extractPromptBlock(t, req.Prompt, "cr_knowledge_pack")
			if strings.Contains(pack, "spec_paths") || strings.Contains(pack, "spec_boundary_paths") {
				t.Errorf("%s knowledge pack must not expose spec paths:\n%s", role, pack)
			}
		}
	}
	simpReq := sr.RequestsForRole("simplification")[0]
	override := extractPromptBlock(t, simpReq.Prompt, "cr_execution_override")
	for _, want := range []string{
		"Requirement conformance",
		"Out of Scope",
		"`spec` Review Lens",
		"do NOT call tools to read any `Spec` document",
		"`advisory`",
		"in-package test double",
		"cross-package contract role",
	} {
		if !strings.Contains(override, want) {
			t.Errorf("simplification execution override missing %q:\n%s", want, override)
		}
	}
	secPack := extractPromptBlock(t, sr.RequestsForRole("security")[0].Prompt, "cr_knowledge_pack")
	if !strings.Contains(secPack, "project_trust_boundary:") || !strings.Contains(secPack, "Local CLI tool") {
		t.Errorf("security knowledge pack must retain project_trust_boundary:\n%s", secPack)
	}
	stdPack := extractPromptBlock(t, sr.RequestsForRole("standards")[0].Prompt, "cr_knowledge_pack")
	for _, want := range []string{"canonical_docs:", "CODING_STANDARDS.md", "linter_configs:", ".golangci.yml"} {
		if !strings.Contains(stdPack, want) {
			t.Errorf("standards knowledge pack missing %q:\n%s", want, stdPack)
		}
	}

	// PureDoc Tier 0 shard still skips code-only lenses with no_code_changes.
	var env protocol.SessionEnvelope
	if err := json.Unmarshal([]byte(stdout), &env); err != nil {
		t.Fatalf("unmarshal session envelope: %v", err)
	}
	skippedNoCode := make(map[string]bool)
	for i := range env.LensRuns {
		run := &env.LensRuns[i]
		if run.Status == "skipped" && run.SkipReason == "no_code_changes" {
			skippedNoCode[run.Lens] = true
		}
	}
	for _, role := range []string{"correctness", "simplification", "security"} {
		if !skippedNoCode[role] {
			t.Errorf("expected PureDoc shard to skip %q with no_code_changes; lens_runs=%+v", role, env.LensRuns)
		}
	}

	// Telemetry records prompt_global_header_bytes for every sharded static invocation.
	events := readTelemetryEvents(t, f)
	seen := 0
	for i := range events {
		ev := events[i]
		if ev.EventType != telemetry.EventTypeRunnerInvocation || ev.RunnerInvocation == nil {
			continue
		}
		if !isStaticPromptRole(ev.RunnerInvocation.Role) || ev.RunnerInvocation.Status == telemetry.RunnerStatusSkipped {
			continue
		}
		seen++
		got := ev.RunnerInvocation.PromptGlobalHeaderBytes
		if got == nil || *got != len(header) {
			t.Errorf("%s prompt_global_header_bytes=%v want %d", ev.RunnerInvocation.Role, got, len(header))
		}
	}
	if seen == 0 {
		t.Fatalf("no static shard runner events found")
	}
}

func renamedStaticFileSource(version int) string {
	lines := []string{
		"package ren",
		"",
		"// RenamedFile is kept stable while the legacy package path moves.",
		"// It documents the exported contract for downstream callers.",
		"// Line four keeps enough context for deterministic rename detection.",
		"// Line five keeps enough context for deterministic rename detection.",
		"// Line six keeps enough context for deterministic rename detection.",
		"// Line seven keeps enough context for deterministic rename detection.",
		"// Line eight keeps enough context for deterministic rename detection.",
		"// Line nine keeps enough context for deterministic rename detection.",
		"func RenamedFile() int {",
		fmt.Sprintf("\treturn %d", version),
		"}",
	}
	return strings.Join(lines, "\n") + "\n"
}

func extractPromptBlock(t *testing.T, prompt, tag string) string {
	t.Helper()
	open := "<" + tag
	start := strings.Index(prompt, open)
	if start < 0 {
		t.Fatalf("prompt missing <%s>:\n%s", tag, prompt)
	}
	closeTag := "</" + tag + ">"
	endRel := strings.Index(prompt[start:], closeTag)
	if endRel < 0 {
		t.Fatalf("prompt missing %s:\n%s", closeTag, prompt)
	}
	return prompt[start : start+endRel+len(closeTag)]
}

func isStaticPromptRole(role string) bool {
	return slices.Contains(staticPromptRoles, role)
}

func TestSpec21WaveCheckpointPromptSchemaVersionInvalidatesCache(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	seedWaveSweepBaseRepo(t, f)
	f.WriteConfig("session:\n  shard_max_files: 3\n")

	sr1 := newWaveSweepCleanRunner(`{"new_findings":[],"suppressed_by_precedent":[]}`)
	if code, stdout, stderr := runWaveSweepCLI(t, f, sr1, "start", "--json"); code != protocol.ExitApproved {
		t.Fatalf("run 1 exit=%d stderr=%s stdout=%s", code, stderr, stdout)
	}
	if sr1.CallCount("standards") == 0 || sr1.CallCount("correctness") == 0 {
		t.Fatalf("run 1 did not invoke static lenses: std=%d corr=%d", sr1.CallCount("standards"), sr1.CallCount("correctness"))
	}

	manifestPath := filepath.Join(f.Layout().WorktreeStateDir, "wave_checkpoint", "manifest.json")
	data, err := os.ReadFile(filepath.Clean(manifestPath))
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	var manifest map[string]any
	if unmarshalErr := json.Unmarshal(data, &manifest); unmarshalErr != nil {
		t.Fatalf("unmarshal manifest: %v", unmarshalErr)
	}
	rawVersion, ok := manifest["prompt_schema_version"]
	if !ok {
		t.Fatalf("manifest missing prompt_schema_version: %s", string(data))
	}
	version, ok := rawVersion.(float64)
	if !ok || version <= 0 {
		t.Fatalf("prompt_schema_version = %v, want positive integer", rawVersion)
	}

	// Simulate an old prompt-contract checkpoint while keeping all other fields intact.
	manifest["prompt_schema_version"] = version - 1
	oldData, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		t.Fatalf("marshal old manifest: %v", err)
	}
	oldData = append(oldData, '\n')
	if writeErr := os.WriteFile(manifestPath, oldData, 0o600); writeErr != nil {
		t.Fatalf("write old manifest: %v", writeErr)
	}

	sr2 := newWaveSweepCleanRunner(`{"new_findings":[],"suppressed_by_precedent":[]}`)
	if code, stdout, stderr := runWaveSweepCLI(t, f, sr2, "start", "--json"); code != protocol.ExitApproved {
		t.Fatalf("run 2 exit=%d stderr=%s stdout=%s", code, stderr, stdout)
	}
	if sr2.CallCount("standards") == 0 || sr2.CallCount("correctness") == 0 || sr2.CallCount("architecture") == 0 {
		t.Fatalf("prompt_schema_version mismatch did not clear and rebuild checkpoint: std=%d corr=%d arch=%d",
			sr2.CallCount("standards"), sr2.CallCount("correctness"), sr2.CallCount("architecture"))
	}
	rebuilt, err := os.ReadFile(filepath.Clean(manifestPath))
	if err != nil {
		t.Fatalf("reread manifest: %v", err)
	}
	var rebuiltManifest map[string]any
	if err := json.Unmarshal(rebuilt, &rebuiltManifest); err != nil {
		t.Fatalf("unmarshal rebuilt manifest: %v", err)
	}
	if rebuiltManifest["prompt_schema_version"] != version {
		t.Fatalf("rebuilt manifest prompt_schema_version=%v, want %v", rebuiltManifest["prompt_schema_version"], version)
	}
}
