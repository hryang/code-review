package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/runner"
	"github.com/hryang/code-review/internal/telemetry"
	"github.com/hryang/code-review/internal/testutil"
)

func seedPolyglot72FileRepo(t *testing.T, f *testutil.RepoFixture, linesPerProdFile int) {
	t.Helper()
	f.WriteFile("go.mod", []byte("module example.com/scale\n\ngo 1.24\n"))
	f.WriteFile("GLOSSARY.md", []byte("# Glossary\n\nAuthoritative domain glossary text.\n"))
	f.WriteFile("CODING_STANDARDS.md", []byte("# Standards\n\nKeep state writes atomic.\n"))
	f.WriteFile("docs/adr/0001-unchanged.md", []byte("# ADR-0001 Unchanged\n\nSENTINEL_UNCHANGED_ADR\n"))
	f.WriteFile("docs/specs/15-demo/spec.md", []byte("# Spec 15\n\nInitial spec.\n"))
	f.WriteFile("docs/test-plan.md", []byte("# Test Plan\n\nInitial plan.\n"))
	f.WriteFile("pnpm-lock.yaml", []byte("lockfileVersion: 9\n"))
	f.WriteFile("go.sum", []byte("example.com/dep v1.0.0 h1:aaa\n"))
	f.CommitAll("base")

	f.WriteFile("docs/specs/15-demo/spec.md", []byte("# Spec 15\n\n## Problem Statement\n\nSENTINEL_SPEC_DOC\n"))
	f.WriteFile("docs/test-plan.md", []byte("# Test Plan\n\n## Invariant\n\nSENTINEL_TEST_PLAN_DOC\n"))
	f.WriteFile("README.md", []byte("# Demo\nSENTINEL_README_NOISE\n"))
	f.WriteFile("docs/user-guide-zh.md", []byte("# Guide\nSENTINEL_USER_GUIDE_NOISE\n"))
	f.WriteFile("pnpm-lock.yaml", []byte("lockfileVersion: 9\n"+strings.Repeat("  pkg: SENTINEL_LOCK_NOISE\n", 40)))
	f.WriteFile("go.sum", []byte("example.com/dep v1.0.0 h1:aaa\n"+strings.Repeat("example.com/n v1.0.0 h1:SENTINEL_LOCK_NOISE\n", 20)))

	for i := range 22 {
		dir := fmt.Sprintf("internal/p%02d", i)
		var imp string
		switch i {
		case 0:
			imp = "\nimport \"example.com/scale/internal/p01\"\nvar _ = p01.Run\n"
		case 1:
			imp = "\nimport \"example.com/scale/internal/p00\"\nvar _ = p00.Run\n"
		default:
			imp = "\nimport \"os/exec\"\nvar _ = exec.Command\n"
		}
		var body strings.Builder
		fmt.Fprintf(&body, "package p%02d\n%s\nfunc Run() int {\n", i, imp)
		for ln := range linesPerProdFile {
			fmt.Fprintf(&body, "\t// prod line %d SENTINEL_GO_%02d\n", ln, i)
		}
		body.WriteString("\treturn 1\n}\n")
		f.WriteFile(dir+"/service.go", []byte(body.String()))
		f.WriteFile(dir+"/service_test.go", []byte(fmt.Sprintf("package p%02d\n\nimport \"testing\"\n\nfunc TestRun(t *testing.T) {\n\t// SENTINEL_TEST_NOISE_%02d\n}\n", i, i)))
	}

	extra := []struct {
		prod string
		test string
		body string
	}{
		{"web/a/app.ts", "web/a/app.spec.ts", "import { h } from '../b/helper'\nexport function run() { return h() + /* SENTINEL_TS_BODY */ 1 }\n"},
		{"web/b/helper.ts", "web/b/helper.test.ts", "export function h() { return 2 }\n"},
		{"py/api/view.py", "py/api/test_view.py", "from ..core import svc\ndef handle():\n    return svc.run()  # SENTINEL_PY_BODY\n"},
		{"py/core/svc.py", "py/core/test_svc.py", "def run():\n    return 3\n"},
		{"native/core.cpp", "native/core_test.cpp", "int calc(int x) {\n    // SENTINEL_CPP_BODY_INVARIANT\n    return x + 1;\n}\n"},
		{"scripts/sync.rb", "scripts/sync_test.rb", "def sync_item(v)\n  # SENTINEL_RUBY_BODY\n  v\nend\n"},
		{"db/schema.sql", "", "CREATE TABLE items (id INT PRIMARY KEY);\n"},
	}
	for i := range 2 {
		for _, item := range extra {
			prodPath := item.prod
			testPath := item.test
			if i == 1 {
				prodPath = "v2/" + prodPath
				if testPath != "" {
					testPath = "v2/" + testPath
				}
			}
			var sb strings.Builder
			sb.WriteString(item.body)
			for ln := range linesPerProdFile {
				fmt.Fprintf(&sb, "// pad %d\n", ln)
			}
			f.WriteFile(prodPath, []byte(sb.String()))
			if testPath != "" {
				f.WriteFile(testPath, []byte("// SENTINEL_TEST_NOISE_EXTRA\n"+strings.Repeat("// test pad\n", 15)))
			}
		}
	}
}

func newDefaultLeadPassRunnerWithoutArch() *testutil.ScriptedRunner {
	sr := testutil.NewScriptedRunner()
	for _, role := range []string{"spec", "standards", "correctness", "simplification", "security", "verification"} {
		sr.OnRole(role, testutil.ScriptedResponse{
			Result: protocol.RunResult{Output: cliTestLensOutput(role)},
		})
	}
	sr.OnRole("lead_reviewer", testutil.ScriptedResponse{
		Result: protocol.RunResult{JSON: []byte(`{"new_findings":[],"suppressed_by_precedent":[]}`)},
	})
	return sr
}

// ensureIndependentArchitectureConfig marks architecture as explicitly
// configured so legacy architecture-focused CLI tests keep the independent
// architecture pipeline instead of ProductionHeavyHost absorption.
func ensureIndependentArchitectureConfig(t *testing.T, f *testutil.RepoFixture) {
	t.Helper()
	doc := map[string]any{}
	cfgPath := filepath.Join(f.CRHome, "config.yaml")
	if data, err := os.ReadFile(filepath.Clean(cfgPath)); err == nil && strings.TrimSpace(string(data)) != "" {
		if yaml.Unmarshal(data, &doc) != nil {
			doc = map[string]any{}
		}
	}
	lenses, ok := doc["lenses"].(map[string]any)
	if !ok {
		lenses = map[string]any{}
		doc["lenses"] = lenses
	}
	arch, ok := lenses["architecture"].(map[string]any)
	if !ok {
		arch = map[string]any{}
		lenses["architecture"] = arch
	}
	if _, has := arch["model"]; has {
		return
	}
	arch["model"] = "gemini-4-carbon-high"
	spec, ok := lenses["spec"].(map[string]any)
	if !ok {
		spec = map[string]any{}
		lenses["spec"] = spec
	}
	if _, has := spec["model"]; !has {
		spec["model"] = "gemini-helium-high"
	}
	merged, err := yaml.Marshal(doc)
	if err != nil {
		t.Fatalf("marshal test config: %v", err)
	}
	f.WriteConfig(string(merged))
}

func runSpec15CLI(t *testing.T, f *testutil.RepoFixture, sr *testutil.ScriptedRunner, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	ensureIndependentArchitectureConfig(t, f)
	snap := f.SnapshotRealGitState()
	var outBuf, errBuf bytes.Buffer
	code = Execute(t.Context(), args, nil, &outBuf, &errBuf, Dependencies{
		WorkDir:       f.RepoDir,
		HomeDir:       f.HomeDir,
		CRHome:        f.CRHome,
		RunnerFactory: func(string) (protocol.Runner, error) { return sr, nil },
		Now:           time.Now,
	})
	f.AssertWorkspaceUntouched(snap)
	return code, outBuf.String(), errBuf.String()
}

func hasArchEventWithCode(t *testing.T, eventsPath, code string) bool {
	t.Helper()
	data, err := os.ReadFile(filepath.Clean(eventsPath))
	if err != nil {
		t.Fatalf("read events.jsonl: %v", err)
	}
	for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
		var ev struct {
			Role            string `json:"role"`
			SkipOrErrorCode string `json:"skip_or_error_code"`
		}
		if json.Unmarshal([]byte(line), &ev) != nil {
			continue
		}
		if ev.Role == "architecture" && ev.SkipOrErrorCode == code {
			return true
		}
	}
	return false
}

func TestSpec15Polyglot72FileLosslessInliningAndCompactBudget(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	seedPolyglot72FileRepo(t, f, 8)

	sr := defaultCleanScriptedRunner()
	code, stdout, stderr := runSpec15CLI(t, f, sr, "start", "--json")
	if code != protocol.ExitApproved {
		t.Fatalf("start exit=%d stderr=%s stdout=%s", code, stderr, stdout)
	}

	archReqs := sr.RequestsForRole("architecture")
	if len(archReqs) != 1 {
		t.Fatalf("expected 1 architecture call, got %d", len(archReqs))
	}
	prompt := archReqs[0].Prompt

	for _, want := range []string{
		`<cr_inline_production_diff complete="true"`,
		`<cr_authority_docs>`,
		`SENTINEL_UNCHANGED_ADR`,
		`SENTINEL_SPEC_DOC`,
		`SENTINEL_TEST_PLAN_DOC`,
		`SENTINEL_CPP_BODY_INVARIANT`,
		`SENTINEL_RUBY_BODY`,
		`SENTINEL_TS_BODY`,
		`SENTINEL_PY_BODY`,
		`[cycle] internal/p00 <-> internal/p01`,
		`internal/p21 -> [os/exec]`,
		`ZERO tool turns (MaxTurns=1)`,
		`<cr_arch_global_skeleton>`,
		`<cr_arch_shard_payload>`,
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("architecture prompt missing %q", want)
		}
	}
	if strings.Contains(prompt, "cap=20") {
		t.Errorf("architecture prompt must not contain cap=20 truncation")
	}

	startIdx := strings.Index(prompt, "\n<cr_inline_production_diff ")
	endIdx := strings.Index(prompt, "\n</cr_inline_production_diff>")
	if startIdx < 0 || endIdx <= startIdx {
		t.Fatal("missing <cr_inline_production_diff> block")
	}
	inlineBlock := prompt[startIdx:endIdx]
	for _, forbidden := range []string{"SENTINEL_LOCK_NOISE", "SENTINEL_TEST_NOISE", "SENTINEL_README_NOISE", "SENTINEL_USER_GUIDE_NOISE"} {
		if strings.Contains(inlineBlock, forbidden) {
			t.Errorf("inline production diff leaked noise marker %q", forbidden)
		}
	}
	if !strings.Contains(prompt, "internal/p00/service_test.go") {
		t.Errorf("expected test files preserved in <cr_diff_manifest>")
	}

	t.Run("pure-test diff with always true promotes test diff inline", func(t *testing.T) {
		ft := testutil.NewRepoFixture(t)
		ft.WriteConfig("lenses:\n  architecture:\n    always: true\n")
		ft.WriteFile("pkg/x/x_test.go", []byte("package x\nfunc TestOld() {}\n"))
		ft.CommitAll("base")
		ft.WriteFile("pkg/x/x_test.go", []byte("package x\nfunc TestNew() { /* SENTINEL_PURE_TEST_FALLBACK */ }\n"))

		srTest := defaultCleanScriptedRunner()
		c, _, errBuf := runSpec15CLI(t, ft, srTest, "start", "--json")
		if c != protocol.ExitApproved {
			t.Fatalf("pure-test start exit=%d stderr=%s", c, errBuf)
		}
		reqs := srTest.RequestsForRole("architecture")
		if len(reqs) != 1 {
			t.Fatalf("expected 1 architecture call for pure-test always:true, got %d", len(reqs))
		}
		if !strings.Contains(reqs[0].Prompt, `<cr_inline_production_diff complete="true"`) || !strings.Contains(reqs[0].Prompt, "SENTINEL_PURE_TEST_FALLBACK") {
			t.Fatalf("expected pure-test diff promoted into <cr_inline_production_diff>:\n%s", reqs[0].Prompt)
		}
	})
}

func TestSpec15ArchitectureZeroToolRetry(t *testing.T) {
	t.Run("recovers from first architecture timeout using same model and records dual telemetry", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		f.WriteFile("pkg/a/a.go", []byte("package a\nfunc A() int { return 1 }\n"))
		f.CommitAll("base")
		f.WriteFile("pkg/a/a.go", []byte("package a\ntype A interface { Run() int }\n"))

		cfg := config.Default()
		sr := newDefaultLeadPassRunnerWithoutArch()
		archCalls := 0
		sr.OnRoleFunc("architecture", func(_ context.Context, req protocol.RunRequest, _ int) (protocol.RunResult, error) {
			archCalls++
			if archCalls == 1 {
				return protocol.RunResult{}, runner.ErrTimeout
			}
			if req.Model != cfg.Lenses["architecture"].Model {
				t.Errorf("zero-tool retry changed model: got %q want %q", req.Model, cfg.Lenses["architecture"].Model)
			}
			if !strings.Contains(req.Prompt, "<cr_zero_tool_retry_override>") {
				t.Errorf("zero-tool retry prompt missing override block")
			}
			return protocol.RunResult{Output: "No architectural issues found.\n"}, nil
		})

		code, _, stderr := runSpec15CLI(t, f, sr, "start", "--json")
		if code != protocol.ExitApproved || archCalls != 2 {
			t.Fatalf("expected recovery exit 0 with 2 arch calls, got code=%d calls=%d stderr=%s", code, archCalls, stderr)
		}

		evPath := filepath.Join(f.RepoStateDir(), "stats", telemetry.EventsFileName)
		if !hasArchEventWithCode(t, evPath, protocol.WarningLensTimeout) ||
			!hasArchEventWithCode(t, evPath, "zero_tool_retry_ok") {
			t.Fatalf("expected both lens_timeout and zero_tool_retry_ok telemetry events for architecture")
		}
	})

	t.Run("canceled parent ctx suppresses retry", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		f.WriteFile("pkg/a/a.go", []byte("package a\nfunc A() int { return 1 }\n"))
		f.CommitAll("base")
		f.WriteFile("pkg/a/a.go", []byte("package a\ntype A interface { Run() int }\n"))
		ensureIndependentArchitectureConfig(t, f)

		ctx, cancel := context.WithCancel(t.Context())
		sr := newDefaultLeadPassRunnerWithoutArch()
		sr.OnRoleFunc("architecture", func(_ context.Context, _ protocol.RunRequest, _ int) (protocol.RunResult, error) {
			cancel()
			return protocol.RunResult{}, runner.ErrTimeout
		})

		snap := f.SnapshotRealGitState()
		var outBuf, errBuf bytes.Buffer
		code := Execute(ctx, []string{"start", "--json"}, nil, &outBuf, &errBuf, Dependencies{
			WorkDir:       f.RepoDir,
			HomeDir:       f.HomeDir,
			CRHome:        f.CRHome,
			RunnerFactory: func(string) (protocol.Runner, error) { return sr, nil },
			Now:           time.Now,
		})
		f.AssertWorkspaceUntouched(snap)
		stderr := errBuf.String()
		if code != protocol.ExitRuntimeError {
			t.Fatalf("canceled ctx must exit with runtime failure code 1, got %d (stderr=%s)", code, stderr)
		}
		if sr.CallCount("architecture") != 1 {
			t.Fatalf("canceled ctx must not retry: code=%d archCalls=%d stderr=%s", code, sr.CallCount("architecture"), stderr)
		}
	})
}

func TestTierBoundaryIsolationNoREADMEOrCodeInDesignShard(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("go.mod", []byte("module example.com/tieriso\n\ngo 1.24\n"))
	f.WriteFile("Makefile", []byte("all:\n\t@true\n"))
	f.WriteFile("README.md", []byte("# Demo\nBase readme.\n"))
	f.WriteFile("docs/user-guide-zh.md", []byte("# \u6307\u5357\n\u57fa\u7840\u8bf4\u660e\u3002\n"))
	f.WriteFile("CODING_STANDARDS.md", []byte("# Standards\nKeep boundaries clean.\n"))
	f.WriteFile("docs/specs/feature/spec.md", []byte("# Feature\n\n## Problem Statement\nBase.\n"))
	f.WriteFile("internal/leaf/leaf.go", []byte("package leaf\nfunc Val() int { return 0 }\n"))
	f.WriteFile("internal/leaf/leaf_test.go", []byte("package leaf\n"))
	f.WriteFile("internal/cli/app.go", []byte("package cli\nimport \"example.com/tieriso/internal/leaf\"\nfunc Run() int { return leaf.Val() }\n"))
	f.CommitAll("base")

	f.WriteFile("docs/specs/feature/spec.md", []byte("# Feature\n\n## Problem Statement\nSENTINEL_TIER0_SPEC\n"))
	f.WriteFile("internal/leaf/leaf.go", []byte("package leaf\nfunc Val() int { return 1 }\n"))
	f.WriteFile("internal/leaf/leaf_test.go", []byte("package leaf\nfunc TestVal() {}\n"))
	f.WriteFile("internal/cli/app.go", []byte("package cli\nimport \"example.com/tieriso/internal/leaf\"\nfunc Run() int { return leaf.Val() + 1 }\n"))
	f.WriteFile("Makefile", []byte("all:\n\t@echo build\n"))
	f.WriteFile("README.md", []byte("# Demo\nSENTINEL_TIER3_README\n"))
	f.WriteFile("docs/user-guide-zh.md", []byte("# \u6307\u5357\nSENTINEL_TIER3_GUIDE\n\u5b89\u88c5\u65b9\u6848\n"))
	f.WriteConfig("session:\n  shard_max_files: 2\n  shard_max_diff_bytes: 1024\nlenses:\n  architecture:\n    model: gemini-4-carbon-high\n")

	sr := defaultCleanScriptedRunner()
	code, stdout, stderr := runSpec15CLI(t, f, sr, "start", "--json")
	if code != protocol.ExitApproved {
		t.Fatalf("start exit=%d stderr=%s stdout=%s", code, stderr, stdout)
	}

	archReqs := sr.RequestsForRole("architecture")
	if len(archReqs) != 1 {
		t.Fatalf("expected exactly 1 arch call in Wave Sweep, got %d", len(archReqs))
	}
	sIdx := strings.Index(archReqs[0].Prompt, "\n<cr_inline_production_diff ")
	eIdx := strings.Index(archReqs[0].Prompt, "\n</cr_inline_production_diff>")
	if sIdx < 0 || eIdx <= sIdx {
		t.Fatal("missing <cr_inline_production_diff> block")
	}
	inline := archReqs[0].Prompt[sIdx:eIdx]
	if strings.Contains(inline, "SENTINEL_TIER3_README") || strings.Contains(inline, "SENTINEL_TIER3_GUIDE") {
		t.Errorf("architecture inline diff unexpectedly contained Tier 3 ordinary docs:\n%s", inline)
	}

	// Verify standards shards strictly isolate Tier 0 design docs from Tier 1 code and Tier 2 manifests, and skip Tier 3.
	stdReqs := sr.RequestsForRole("standards")
	if len(stdReqs) < 3 {
		t.Fatalf("expected >=3 standards shard calls covering Tier 0/1/2, got %d", len(stdReqs))
	}
	for i, req := range stdReqs {
		_, manifestPart, ok := strings.Cut(req.Prompt, "<cr_diff_manifest>")
		if !ok {
			t.Fatalf("standards shard %d missing <cr_diff_manifest>", i)
		}
		manifest, _, _ := strings.Cut(manifestPart, "</cr_diff_manifest>")
		if strings.Contains(manifest, "README.md") || strings.Contains(manifest, "docs/user-guide-zh.md") {
			t.Errorf("standards shard %d manifest leaked Tier 3 doc:\n%s", i, manifest)
		}
		hasT0 := strings.Contains(manifest, "docs/specs/feature/spec.md")
		hasT1 := strings.Contains(manifest, "internal/leaf/leaf.go") || strings.Contains(manifest, "internal/cli/app.go")
		hasT2 := strings.Contains(manifest, "Makefile") || strings.Contains(manifest, "go.mod")
		tiers := 0
		for _, present := range []bool{hasT0, hasT1, hasT2} {
			if present {
				tiers++
			}
		}
		if tiers == 0 && strings.Contains(manifest, "_test.go") {
			continue
		}
		if tiers != 1 {
			t.Errorf("standards shard %d manifest mixes tiers (T0=%t T1=%t T2=%t):\n%s", i, hasT0, hasT1, hasT2, manifest)
		}
	}
}
