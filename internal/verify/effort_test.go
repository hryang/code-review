package verify

import (
	"context"
	"strings"
	"testing"

	"github.com/hryang/code-review/internal/lens"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/reviewer"
	"github.com/hryang/code-review/internal/snapshot"
	"github.com/hryang/code-review/internal/testutil"
)

func TestExecutorForwardsReasoningEffort(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("internal/foo/calc.go", []byte("package foo\nfunc Add(a, b int) int { return a + b }\n"))
	f.CommitAll("add calc")
	snap, err := snapshot.Capture(t.Context(), snapshot.CaptureOptions{RepoRoot: f.RepoDir})
	if err != nil {
		t.Fatalf("snapshot.Capture: %v", err)
	}

	var captured protocol.ReasoningEffort
	sr := testutil.NewScriptedRunner()
	sr.OnRoleFunc("verification", func(_ context.Context, req protocol.RunRequest, _ int) (protocol.RunResult, error) {
		captured = req.Effort
		return protocol.RunResult{Output: "## Verified\nok\n"}, nil
	})

	exec := NewExecutor()
	if _, err := exec.RunVerification(t.Context(), &reviewer.VerificationRequest{
		RepoRoot:     f.RepoDir,
		SessionID:    "sess_effort_probe",
		BaseRef:      "HEAD~1",
		TreeSHA:      snap.TreeSHA,
		ChangedFiles: []string{"internal/foo/calc.go"},
		Lens:         lens.ResolvedLens{ID: "verification", Runner: "claude", Model: "deepseek-chat"},
		Runner:       sr,
		Effort:       protocol.ReasoningEffortMedium,
	}); err != nil {
		t.Fatalf("RunVerification failed: %v", err)
	}
	if captured != protocol.ReasoningEffortMedium {
		t.Fatalf("verification runner Effort = %q, want %q", captured, protocol.ReasoningEffortMedium)
	}
}

func TestBuildVerificationPromptInlinesSmallDiffAndCandidateContract(t *testing.T) {
	diff := "diff --git a/pkg/stats/median.go b/pkg/stats/median.go\n+return cp[len(cp)/2]\n"
	prompt := buildVerificationPrompt(&reviewer.VerificationRequest{
		NetDiff: diff,
		Lens:    lens.ResolvedLens{ID: "verification"},
	}, &TestTopology{}, "")
	for _, want := range []string{
		"<cr_inline_diff>",
		"return cp[len(cp)/2]",
		"[CANDIDATE OUTPUT CONTRACT — COMPACT STRUCTURED MARKDOWN]",
		"never nest findings under a `- **Findings:**` parent bullet",
		"do NOT re-read `principle-prove-it-works/SKILL.md`",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("verification prompt missing %q:\n%s", want, prompt)
		}
	}

	large := strings.Repeat("a", 33*1024)
	largePrompt := buildVerificationPrompt(&reviewer.VerificationRequest{
		NetDiff: large,
		Lens:    lens.ResolvedLens{ID: "verification"},
	}, &TestTopology{}, "")
	if strings.Contains(largePrompt, "<cr_inline_diff>") {
		t.Fatalf("large >32 KiB diff must not be inlined into verification prompt")
	}
}

func TestBuildVerificationPromptContextPackAndZeroChangedTests(t *testing.T) {
	pack := "<cr_shard_context complete=\"true\">\n<cr_diff>\n+x\n</cr_diff>\n</cr_shard_context>"
	prompt := buildVerificationPrompt(&reviewer.VerificationRequest{
		NetDiff:     "diff --git a/pkg/a.go b/pkg/a.go\n+x\n",
		ContextPack: pack,
		Lens:        lens.ResolvedLens{ID: "verification"},
	}, &TestTopology{}, "")
	if !strings.Contains(prompt, "<cr_context_pack>") || !strings.Contains(prompt, pack) {
		t.Fatalf("verification prompt missing inlined context pack:\n%s", prompt)
	}
	if strings.Contains(prompt, "<cr_inline_diff>") {
		t.Fatalf("verification prompt must omit <cr_inline_diff> when ContextPack is present:\n%s", prompt)
	}
	for _, want := range []string{
		"do NOT spend `Read`/`Glob` turns re-reading those inlined files",
		"has ZERO `changed_tests`: skip Step 2",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("verification prompt missing %q:\n%s", want, prompt)
		}
	}
}

func TestExecutorShortCircuitsNonRunnableFrontendDiff(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("package.json", []byte(`{"name":"ui","scripts":{"build":"vite build"}}`+"\n"))
	f.WriteFile("src/view.tsx", []byte("export const View = () => <div>ok</div>;\n"))
	f.CommitAll("add ui")

	sr := testutil.NewScriptedRunner()
	called := 0
	sr.OnRoleFunc("verification", func(_ context.Context, _ protocol.RunRequest, _ int) (protocol.RunResult, error) {
		called++
		return protocol.RunResult{Output: "should not run"}, nil
	})

	out, err := NewExecutor().RunVerification(t.Context(), &reviewer.VerificationRequest{
		RepoRoot:     f.RepoDir,
		SessionID:    "sess_neg02_short_circuit",
		TreeSHA:      "invalid-tree-must-not-materialize",
		ChangedFiles: []string{"src/view.tsx"},
		NetDiff:      "diff --git a/src/view.tsx b/src/view.tsx\n+export const View = () => <div>hi</div>;\n",
		Lens:         lens.ResolvedLens{ID: "verification", Runner: "claude", Model: "deepseek-chat"},
		Runner:       sr,
	})
	if err != nil {
		t.Fatalf("RunVerification short-circuit returned error: %v", err)
	}
	if called != 0 {
		t.Fatalf("expected 0 runner calls for non-runnable frontend diff, got %d", called)
	}
	if !strings.Contains(out.Report, "No runnable test harness") || !strings.Contains(out.Report, "no verified findings") {
		t.Fatalf("unexpected short-circuit report: %q", out.Report)
	}
}

func TestRunBaselineInDirNoExistingTestsBlock(t *testing.T) {
	if !canApplySeatbelt() {
		t.Skip("OS kernel sandbox unavailable in this environment")
	}
	tmp := t.TempDir()
	got := runBaselineInDir(t.Context(), tmp, &reviewer.VerificationRequest{
		RepoRoot:     tmp,
		ChangedFiles: []string{"src/view.tsx"},
	})
	if !strings.Contains(got, `status="no_existing_tests"`) {
		t.Fatalf("expected no_existing_tests baseline block, got %q", got)
	}
}
