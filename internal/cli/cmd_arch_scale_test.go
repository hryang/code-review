package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/diffpack"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/runner"
	"github.com/hryang/code-review/internal/session"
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

	// Modified T0 design/spec/test-plan docs (must never be misclassified as T2B tests).
	f.WriteFile("docs/specs/15-demo/spec.md", []byte("# Spec 15\n\n## Problem Statement\n\nSENTINEL_SPEC_DOC\n"))
	f.WriteFile("docs/test-plan.md", []byte("# Test Plan\n\n## Invariant\n\nSENTINEL_TEST_PLAN_DOC\n"))

	// Lockfile noise (T2A).
	f.WriteFile("pnpm-lock.yaml", []byte("lockfileVersion: 9\n"+strings.Repeat("  pkg: SENTINEL_LOCK_NOISE\n", 40)))
	f.WriteFile("go.sum", []byte("example.com/dep v1.0.0 h1:aaa\n"+strings.Repeat("example.com/n v1.0.0 h1:SENTINEL_LOCK_NOISE\n", 20)))

	// 36 polyglot production files (22 Go with 2-pkg SCC cycle + 14 TS/Py/C++/Ruby/SQL).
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

func writeLargeGoFiles(f *testutil.RepoFixture, pkgPrefix string, seedBase bool) {
	const count = 24
	const lines = 160
	if seedBase {
		for i := range count {
			rel := fmt.Sprintf("internal/%s%02d/big.go", pkgPrefix, i)
			f.WriteFile(rel, []byte(fmt.Sprintf("package %s%02d\n\nfunc Old() int { return 0 }\n", pkgPrefix, i)))
		}
		f.CommitAll("base")
	}
	for i := range count {
		rel := fmt.Sprintf("internal/%s%02d/big.go", pkgPrefix, i)
		var sb strings.Builder
		fmt.Fprintf(&sb, "package %s%02d\n\nfunc Big() int {\n", pkgPrefix, i)
		for ln := range lines {
			fmt.Fprintf(&sb, "\t// %s line %03d payload padding 0123456789abcdef\n", pkgPrefix, ln)
		}
		sb.WriteString("\treturn 1\n}\n")
		f.WriteFile(rel, []byte(sb.String()))
	}
}

func newDefaultLeadPassRunnerWithoutArch() *testutil.ScriptedRunner {
	sr := testutil.NewScriptedRunner()
	for _, role := range []string{"spec", "standards", "correctness", "simplification", "security", "verification"} {
		sr.OnRole(role, testutil.ScriptedResponse{
			Result: protocol.RunResult{Output: "## " + role + "\nNo issues found.\n"},
		})
	}
	sr.OnRole("lead_reviewer", testutil.ScriptedResponse{
		Result: protocol.RunResult{JSON: []byte(`{"new_findings":[],"suppressed_by_precedent":[]}`)},
	})
	return sr
}

func runSpec15CLI(t *testing.T, f *testutil.RepoFixture, sr *testutil.ScriptedRunner, args ...string) (code int, stdout, stderr string) {
	t.Helper()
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

func hasEventWithRoleAndCode(t *testing.T, eventsPath, role, code string) bool {
	t.Helper()
	data, err := os.ReadFile(filepath.Clean(eventsPath))
	if err != nil {
		t.Fatalf("read events.jsonl: %v", err)
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		var ev struct {
			Role            string `json:"role"`
			SkipOrErrorCode string `json:"skip_or_error_code"`
			Status          string `json:"status"`
		}
		if err := json.Unmarshal([]byte(trimmed), &ev); err != nil {
			continue
		}
		if ev.Role == role && ev.SkipOrErrorCode == code {
			return true
		}
	}
	return false
}

func hasArchCallInPhase(reqs []protocol.RunRequest, phase string) bool {
	marker := "phase: " + phase
	for i := range reqs {
		if strings.Contains(reqs[i].Prompt, marker) {
			return true
		}
	}
	return false
}

func TestSpec15Polyglot72FileLosslessInliningAndCompactBudget(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	seedPolyglot72FileRepo(t, f, 8)

	sr := defaultCleanScriptedRunner()
	code, stdout, stderr := runSpec15CLI(t, f, sr, "start", "--no-batch", "--json")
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
		`at most 2 parallel read-only tool turns`,
		`by turn 3 at the latest`,
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("architecture prompt missing %q", want)
		}
	}
	if strings.Contains(prompt, "cap=20") {
		t.Errorf("architecture prompt must not contain cap=20 truncation")
	}

	// Verify lockfile and test file bodies did NOT enter <cr_inline_production_diff>.
	startIdx := strings.Index(prompt, "\n<cr_inline_production_diff ")
	endIdx := strings.Index(prompt, "\n</cr_inline_production_diff>")
	if startIdx < 0 || endIdx <= startIdx {
		t.Fatal("missing <cr_inline_production_diff> block")
	}
	inlineBlock := prompt[startIdx:endIdx]
	for _, forbidden := range []string{"SENTINEL_LOCK_NOISE", "SENTINEL_TEST_NOISE"} {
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
		c, _, errBuf := runSpec15CLI(t, ft, srTest, "start", "--no-batch", "--json")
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

func TestSpec15AdaptiveBatchSchedulingBothTiersAndExactOmittedLineRanges(t *testing.T) {
	t.Run("<=128KiB defers pure-code batches and runs holistic_final once with prior_batches_digest", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		seedPolyglot72FileRepo(t, f, 4)
		f.WriteConfig("session:\n  batch_max_files: 20\n  batch_max_lines: 1200\n")

		sr := defaultCleanScriptedRunner()
		sr.OnRoleCall("lead_reviewer", 0, testutil.ScriptedResponse{
			Result: protocol.RunResult{
				JSON: []byte(`{"new_findings":[{"lenses":["standards"],"severity":"advisory","file":"docs/specs/15-demo/spec.md","start_line":1,"end_line":2,"title":"SENTINEL_PRIOR_BATCH_DIGEST","summary":"prior batch advisory","evidence":"line 1","requires_verification":false,"verification_level":"none"}],"suppressed_by_precedent":[]}`),
			},
		})
		code, stdout, stderr := runSpec15CLI(t, f, sr, "start", "--json")
		if code != protocol.ExitApproved {
			t.Fatalf("start exit=%d stderr=%s stdout=%s", code, stderr, stdout)
		}

		// Architecture should run on tier-0 design-doc batch + holistic_final (skipping pure-code package batches).
		archReqs := sr.RequestsForRole("architecture")
		if len(archReqs) != 2 {
			t.Fatalf("expected 2 architecture calls (tier-0 doc batch + holistic_final), got %d", len(archReqs))
		}
		if !strings.Contains(archReqs[0].Prompt, "phase: package_batch") || !strings.Contains(archReqs[0].Prompt, "SENTINEL_SPEC_DOC") {
			t.Errorf("expected first arch call on tier-0 design doc batch")
		}
		finalPrompt := archReqs[1].Prompt
		for _, want := range []string{
			"phase: holistic_final",
			`<cr_inline_production_diff complete="true"`,
			"<cr_global_change_overview>",
			"<cr_prior_batches_digest>",
			"SENTINEL_PRIOR_BATCH_DIGEST",
		} {
			if !strings.Contains(finalPrompt, want) {
				t.Errorf("holistic_final arch prompt missing %q", want)
			}
		}
		// Verify a single parsed JSONL event record carries both role=="architecture" and deferred_to_holistic_final.
		evPath := filepath.Join(f.RepoStateDir(), "stats", telemetry.EventsFileName)
		if !hasEventWithRoleAndCode(t, evPath, "architecture", "deferred_to_holistic_final") {
			t.Errorf("expected single events.jsonl record with role=architecture and skip_or_error_code=deferred_to_holistic_final")
		}
	})

	t.Run(">180KiB runs per-batch arch and emits exact patch_lines index and prior_arch_digest", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		f.WriteConfig("session:\n  batch_max_files: 20\n  batch_max_lines: 1200\n")
		writeLargeGoFiles(f, "big", true)

		sr := defaultCleanScriptedRunner()
		sr.OnRoleCall("lead_reviewer", 0, testutil.ScriptedResponse{
			Result: protocol.RunResult{
				JSON: []byte(`{"new_findings":[{"lenses":["architecture"],"severity":"advisory","file":"internal/big00/big.go","start_line":1,"end_line":3,"title":"SENTINEL_PRIOR_ARCH_ADVISORY","summary":"batch arch note","evidence":"line 1","requires_verification":false,"verification_level":"none"}],"suppressed_by_precedent":[]}`),
			},
		})
		code, stdout, stderr := runSpec15CLI(t, f, sr, "start", "--json")
		if code != protocol.ExitApproved {
			t.Fatalf("start exit=%d stderr=%s stdout=%s", code, stderr, stdout)
		}

		archReqs := sr.RequestsForRole("architecture")
		if len(archReqs) < 3 {
			t.Fatalf("expected >= 3 architecture calls (multiple package_batches + holistic_final), got %d", len(archReqs))
		}
		for i := range len(archReqs) - 1 {
			if !strings.Contains(archReqs[i].Prompt, `<cr_inline_production_diff complete="true"`) {
				t.Errorf("package_batch arch call %d should have complete=true inline diff", i)
			}
		}
		finalPrompt := archReqs[len(archReqs)-1].Prompt
		if !strings.Contains(finalPrompt, "phase: holistic_final") || !strings.Contains(finalPrompt, `<cr_inline_production_diff complete="false"`) {
			t.Fatalf("expected holistic_final complete=false for >180KiB diff")
		}
		for _, want := range []string{"<cr_prior_arch_digest>", "SENTINEL_PRIOR_ARCH_ADVISORY"} {
			if !strings.Contains(finalPrompt, want) {
				t.Errorf("holistic_final prompt missing %q", want)
			}
		}

		// Verify inline body <= 160 KiB and valid UTF-8 with bounds checks.
		sIdx := strings.Index(finalPrompt, "\n<cr_inline_production_diff ")
		eIdx := strings.Index(finalPrompt, "\n</cr_inline_production_diff>")
		if sIdx < 0 || eIdx <= sIdx {
			t.Fatal("missing <cr_inline_production_diff> block in holistic_final prompt")
		}
		inlineBody := finalPrompt[sIdx+1 : eIdx]
		if !utf8.ValidString(inlineBody) {
			t.Fatal("holistic_final inline diff is not valid UTF-8")
		}
		if _, after, ok := strings.Cut(inlineBody, "\n"); ok {
			if len(after) > diffpack.MaxArchInlineDiffBytes {
				t.Fatalf("inline content exceeded 160 KiB: %d > %d", len(after), diffpack.MaxArchInlineDiffBytes)
			}
		}

		// Verify omitted patch_lines start AND end align with on-disk round-N.patch diff --git blocks.
		patchPath := extractPromptLineValue(finalPrompt, "snapshot_patch_path: ")
		if patchPath == "" {
			t.Fatal("missing snapshot_patch_path in holistic_final prompt")
		}
		patchBytes, err := os.ReadFile(filepath.Clean(patchPath))
		if err != nil {
			t.Fatalf("read patch file %s: %v", patchPath, err)
		}
		patchLines := strings.Split(strings.TrimSuffix(string(patchBytes), "\n"), "\n")

		omRe := regexp.MustCompile(`- \[[AMDR]\] ([^ ]+) \(\+\d+/-\d+\) patch_lines=(\d+)-(\d+)`)
		matches := omRe.FindAllStringSubmatch(finalPrompt, -1)
		if len(matches) == 0 {
			t.Fatalf("expected omitted production files with patch_lines in holistic_final prompt")
		}
		for _, m := range matches {
			filePath := m[1]
			startLine, _ := strconv.Atoi(m[2])
			endLine, _ := strconv.Atoi(m[3])
			if startLine < 1 || endLine < startLine || endLine > len(patchLines) {
				t.Fatalf("out-of-bounds patch_lines %d-%d for %s (total=%d)", startLine, endLine, filePath, len(patchLines))
			}
			if !strings.Contains(patchLines[startLine-1], filePath) {
				t.Fatalf("patch_lines start %d for %s points to %q", startLine, filePath, patchLines[startLine-1])
			}
			if endLine < len(patchLines) && !strings.HasPrefix(patchLines[endLine], "diff --git ") {
				t.Fatalf("patch_lines end %d for %s does not terminate before next diff header (next line=%q)", endLine, filePath, patchLines[endLine])
			}
		}
	})

	t.Run("slice 1 <=128KiB approved then slice 2 >180KiB re-evaluates defer policy to false", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		f.WriteConfig("session:\n  batch_max_files: 20\n  batch_max_lines: 1200\n")
		f.WriteFile("pkg/s1a/a.go", []byte("package s1a\n\nfunc A() int { return 1 }\n"))
		f.WriteFile("pkg/s1b/b.go", []byte("package s1b\n\nfunc B() int { return 1 }\n"))
		f.CommitAll("base")
		f.WriteFile("pkg/s1a/a.go", []byte("package s1a\n\nfunc A() int { return 2 }\n"))
		f.WriteFile("pkg/s1b/b.go", []byte("package s1b\n\nfunc B() int { return 2 }\n"))

		sr1 := defaultCleanScriptedRunner()
		code1, stdout1, stderr1 := runSpec15CLI(t, f, sr1, "start", "--batch", "--json")
		if code1 != protocol.ExitApproved {
			t.Fatalf("slice 1 start exit=%d stderr=%s stdout=%s", code1, stderr1, stdout1)
		}
		rr := f.OpenRepoRoot()
		defer func() { _ = rr.Close() }()
		cov1, warns1 := session.LoadBatchCoverage(rr, time.Now())
		if len(warns1) != 0 || !cov1.HolisticFinalDone || cov1.DeferArchToHolistic == nil || !*cov1.DeferArchToHolistic {
			t.Fatalf("expected slice 1 HolisticFinalDone=true DeferArchToHolistic=true, got cov=%+v warns=%+v", cov1, warns1)
		}

		// Slice 2: keep slice 1 files untouched (HasMatchingPriorRecord=true) and add >180 KiB pure-code files.
		writeLargeGoFiles(f, "s2big", false)

		sr2 := defaultCleanScriptedRunner()
		code2, stdout2, stderr2 := runSpec15CLI(t, f, sr2, "start", "--json")
		if code2 != protocol.ExitApproved {
			t.Fatalf("slice 2 start exit=%d stderr=%s stdout=%s", code2, stderr2, stdout2)
		}
		cov2, warns2 := session.LoadBatchCoverage(rr, time.Now())
		if len(warns2) != 0 || cov2.DeferArchToHolistic == nil || *cov2.DeferArchToHolistic {
			t.Fatalf("expected slice 2 DeferArchToHolistic flipped to false, got cov=%+v warns=%+v", cov2, warns2)
		}
		if !hasArchCallInPhase(sr2.RequestsForRole("architecture"), "package_batch") {
			t.Fatalf("expected architecture to run on slice 2 pure-code package_batch passes")
		}
	})
}

func TestSpec15HolisticFinalZeroToolRetryAndFailClosed(t *testing.T) {
	t.Run("recovers from first holistic_final timeout using same model and records dual telemetry", func(t *testing.T) {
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

		code, _, stderr := runSpec15CLI(t, f, sr, "start", "--batch", "--json")
		if code != protocol.ExitApproved || archCalls != 2 {
			t.Fatalf("expected recovery exit 0 with 2 arch calls, got code=%d calls=%d stderr=%s", code, archCalls, stderr)
		}

		evPath := filepath.Join(f.RepoStateDir(), "stats", telemetry.EventsFileName)
		if !hasEventWithRoleAndCode(t, evPath, "architecture", protocol.WarningLensTimeout) ||
			!hasEventWithRoleAndCode(t, evPath, "architecture", "zero_tool_retry_ok") {
			t.Fatalf("expected both lens_timeout and zero_tool_retry_ok telemetry events for architecture")
		}
	})

	t.Run("double timeout fails closed with exit 1 and preserves batch_coverage.json", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		f.WriteFile("pkg/a/a.go", []byte("package a\nfunc A() int { return 1 }\n"))
		f.CommitAll("base")
		f.WriteFile("pkg/a/a.go", []byte("package a\ntype A interface { Run() int }\n"))

		sr := defaultCleanScriptedRunner()
		sr.OnRole("architecture", testutil.ScriptedResponse{Err: runner.ErrTimeout})

		code, _, stderr := runSpec15CLI(t, f, sr, "start", "--batch", "--json")
		if code != protocol.ExitRuntimeError {
			t.Fatalf("expected exit 1 on double timeout, got %d stderr=%s", code, stderr)
		}
		if sr.CallCount("architecture") != 2 {
			t.Fatalf("expected exactly 2 arch calls (initial + 1 retry), got %d", sr.CallCount("architecture"))
		}
		if !strings.Contains(stderr, "zero-tool retry") {
			t.Errorf("expected dual-stage error summary in stderr, got %s", stderr)
		}
		rr := f.OpenRepoRoot()
		defer func() { _ = rr.Close() }()
		cov, warns := session.LoadBatchCoverage(rr, time.Now())
		if len(warns) != 0 || cov.Files["pkg/a/a.go"].ApprovedBlob == "" {
			t.Fatalf("expected batch_coverage.json preserved on double timeout, got cov=%+v warns=%+v", cov, warns)
		}
	})

	t.Run("canceled parent ctx suppresses retry", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		f.WriteFile("pkg/a/a.go", []byte("package a\nfunc A() int { return 1 }\n"))
		f.CommitAll("base")
		f.WriteFile("pkg/a/a.go", []byte("package a\ntype A interface { Run() int }\n"))

		ctx, cancel := context.WithCancel(t.Context())
		sr := newDefaultLeadPassRunnerWithoutArch()
		sr.OnRoleFunc("architecture", func(_ context.Context, _ protocol.RunRequest, _ int) (protocol.RunResult, error) {
			cancel()
			return protocol.RunResult{}, runner.ErrTimeout
		})

		snap := f.SnapshotRealGitState()
		var outBuf, errBuf bytes.Buffer
		code := Execute(ctx, []string{"start", "--batch", "--json"}, nil, &outBuf, &errBuf, Dependencies{
			WorkDir:       f.RepoDir,
			HomeDir:       f.HomeDir,
			CRHome:        f.CRHome,
			RunnerFactory: func(string) (protocol.Runner, error) { return sr, nil },
			Now:           time.Now,
		})
		f.AssertWorkspaceUntouched(snap)
		stderr := errBuf.String()
		if code != protocol.ExitRuntimeError || sr.CallCount("architecture") != 1 {
			t.Fatalf("canceled ctx must not retry: code=%d archCalls=%d stderr=%s", code, sr.CallCount("architecture"), stderr)
		}
	})

	t.Run("stale defer=true expands >160KiB, flips to false, refuses zero-tool retry when unreviewed, and fails closed", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		f.WriteFile("pkg/a/a.go", []byte("package a\nfunc A() int { return 1 }\n"))
		f.CommitAll("base")
		// Expanded past 160 KiB after a persisted defer=true marker with empty coverage.
		var sb strings.Builder
		sb.WriteString("package a\nfunc A() int {\n")
		for ln := range 2800 {
			fmt.Fprintf(&sb, "\t// expanded line %04d padding payload 0123456789abcdef0123456789\n", ln)
		}
		sb.WriteString("\treturn 2\n}\n")
		f.WriteFile("pkg/a/a.go", []byte(sb.String()))

		rr := f.OpenRepoRoot()
		defer func() { _ = rr.Close() }()
		deferTrue := true
		cov := session.EmptyBatchCoverage(time.Now())
		cov.DeferArchToHolistic = &deferTrue
		if err := session.SaveBatchCoverage(rr, &cov, time.Now()); err != nil {
			t.Fatalf("save coverage: %v", err)
		}

		sr := defaultCleanScriptedRunner()
		sr.OnRole("architecture", testutil.ScriptedResponse{Err: runner.ErrTimeout})

		code, _, stderr := runSpec15CLI(t, f, sr, "start", "--batch", "--json")
		if code != protocol.ExitRuntimeError {
			t.Fatalf("expected exit 1 fail-closed, got %d stderr=%s", code, stderr)
		}
		covAfter, warnsAfter := session.LoadBatchCoverage(rr, time.Now())
		if len(warnsAfter) != 0 || covAfter.DeferArchToHolistic == nil || *covAfter.DeferArchToHolistic {
			t.Fatalf("expected DeferArchToHolistic flipped to false, got cov=%+v warns=%+v", covAfter, warnsAfter)
		}
		archReqs := sr.RequestsForRole("architecture")
		if !hasArchCallInPhase(archReqs, "holistic_final") {
			t.Fatalf("expected holistic_final architecture call before failing closed (total=%d)", len(archReqs))
		}
		for i := range archReqs {
			if strings.Contains(archReqs[i].Prompt, "<cr_zero_tool_retry_override>") {
				t.Fatalf("must not invoke zero-tool retry when expanded holistic_final is incomplete and unreviewed")
			}
		}
	})

	t.Run(">180KiB branch with unreviewed omitted files refuses zero-tool retry", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		f.WriteConfig("session:\n  batch_max_files: 20\n  batch_max_lines: 1200\n")
		writeLargeGoFiles(f, "u", true)

		sr := defaultCleanScriptedRunner()
		sr.OnRole("architecture", testutil.ScriptedResponse{Err: runner.ErrTimeout})

		code, _, stderr := runSpec15CLI(t, f, sr, "start", "--json")
		if code != protocol.ExitRuntimeError {
			t.Fatalf("expected exit 1 fail-closed for unreviewed omitted files, got %d stderr=%s", code, stderr)
		}
		archReqs := sr.RequestsForRole("architecture")
		if !hasArchCallInPhase(archReqs, "holistic_final") {
			t.Fatalf("expected holistic_final architecture call before failing closed (total=%d)", len(archReqs))
		}
		for i := range archReqs {
			if strings.Contains(archReqs[i].Prompt, "<cr_zero_tool_retry_override>") {
				t.Fatalf("must not invoke zero-tool retry when omitted >180KiB files lack arch coverage")
			}
		}
	})

	t.Run(">180KiB branch packs uncovered leaf file inline and allows zero-tool retry when omitted files are covered", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		f.WriteConfig("session:\n  batch_max_files: 1\n  batch_max_lines: 1200\n")
		for i := range 24 {
			rel := fmt.Sprintf("internal/c%02d/big.go", i)
			f.WriteFile(rel, []byte(fmt.Sprintf("package c%02d\n\nfunc Old() int { return 0 }\n", i)))
		}
		f.WriteFile("internal/zleaf/leaf.go", []byte("package zleaf\n\nfunc Helper() int { return 1 }\n"))
		f.CommitAll("base")
		writeLargeGoFiles(f, "c", false)
		f.WriteFile("internal/zleaf/leaf.go", []byte("package zleaf\n\nfunc Helper() int {\n\t// SENTINEL_UNCOVERED_LEAF\n\treturn 2\n}\n"))

		cfg := config.Default()
		sr := newDefaultLeadPassRunnerWithoutArch()
		holisticArchCalls := 0
		var firstHolisticPrompt string
		sr.OnRoleFunc("architecture", func(_ context.Context, req protocol.RunRequest, _ int) (protocol.RunResult, error) {
			if strings.Contains(req.Prompt, "phase: holistic_final") {
				holisticArchCalls++
				if holisticArchCalls == 1 {
					firstHolisticPrompt = req.Prompt
					return protocol.RunResult{}, runner.ErrTimeout
				}
				if req.Model != cfg.Lenses["architecture"].Model {
					t.Errorf("zero-tool retry changed model: got %q want %q", req.Model, cfg.Lenses["architecture"].Model)
				}
				if !strings.Contains(req.Prompt, "<cr_zero_tool_retry_override>") {
					t.Errorf("expected <cr_zero_tool_retry_override> on retry")
				}
			}
			return protocol.RunResult{Output: "No architectural issues found.\n"}, nil
		})

		code, stdout, stderr := runSpec15CLI(t, f, sr, "start", "--json")
		if code != protocol.ExitApproved || holisticArchCalls != 2 {
			t.Fatalf("expected exit 0 with 2 holistic arch calls, got code=%d holisticArchCalls=%d stderr=%s stdout=%s", code, holisticArchCalls, stderr, stdout)
		}
		sIdx := strings.Index(firstHolisticPrompt, "\n<cr_inline_production_diff complete=\"false\"")
		eIdx := strings.Index(firstHolisticPrompt, "\n</cr_inline_production_diff>")
		if sIdx < 0 || eIdx <= sIdx {
			t.Fatalf("expected incomplete inline production diff block in holistic_final prompt")
		}
		if !strings.Contains(firstHolisticPrompt[sIdx:eIdx], "SENTINEL_UNCOVERED_LEAF") {
			t.Fatalf("expected uncovered leaf file prioritized inside inline production diff")
		}
	})
}

func extractPromptLineValue(prompt, prefix string) string {
	for line := range strings.SplitSeq(prompt, "\n") {
		if after, ok := strings.CutPrefix(strings.TrimSpace(line), prefix); ok {
			return strings.TrimSpace(after)
		}
	}
	return ""
}
