package cli

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/telemetry"
	"github.com/hryang/code-review/internal/testutil"
)

func TestSpec20CtxpackTelemetryFields(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("pkg/a/a.go", []byte("package a\nfunc A() int { return 1 }\n"))
	f.CommitAll("base")
	f.WriteFile("pkg/a/a.go", []byte("package a\nfunc A() int { return 2 }\n"))

	sr := testutil.NewScriptedRunner()
	for _, role := range []string{"standards", "correctness", "simplification", "security", "verification"} {
		sr.OnRole(role, testutil.ScriptedResponse{Result: protocol.RunResult{Output: "## " + role + "\nNo issues found.\n"}})
	}
	sr.OnRole("lead_reviewer", testutil.ScriptedResponse{
		Result: protocol.RunResult{JSON: []byte(`{"new_findings":[],"suppressed_by_precedent":[]}`)},
	})
	code, stdout, stderr := runSpec15CLI(t, f, sr, "start", "--json")
	if code != protocol.ExitApproved {
		t.Fatalf("start exit=%d stderr=%s stdout=%s", code, stderr, stdout)
	}
	events := readRunnerEvents(t, filepath.Join(f.RepoStateDir(), "stats", telemetry.EventsFileName), "correctness")
	if len(events) == 0 {
		t.Fatal("expected correctness runner event")
	}
	ev := events[0]
	if ev.MaxTurns != 1 {
		t.Errorf("max_turns=%d, want 1 (complete-context zero-tool lock)", ev.MaxTurns)
	}
	if ev.CtxpackComplete == nil || !*ev.CtxpackComplete {
		t.Errorf("ctxpack_complete=%v, want true", ev.CtxpackComplete)
	}
	if ev.CtxpackR0Bytes == nil || *ev.CtxpackR0Bytes == 0 {
		t.Errorf("ctxpack_r0_bytes=%v, want > 0", ev.CtxpackR0Bytes)
	}
	for name, ptr := range map[string]*int{
		"ctxpack_r1_bytes":        ev.CtxpackR1Bytes,
		"ctxpack_folded":          ev.CtxpackFolded,
		"ctxpack_unexpanded":      ev.CtxpackUnexpanded,
		"ctxpack_parse_fallbacks": ev.CtxpackParseFallbacks,
	} {
		if ptr == nil {
			t.Errorf("%s missing from event %+v", name, ev)
		}
	}
}

func TestSpec20SpecDocsInlineMaxTurnsAndOmission(t *testing.T) {
	t.Run("complete spec docs and diff inline", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		f.WriteFile("docs/spec.md", []byte("# Spec\n\nSENTINEL_SPEC_CONTENT\n"))
		f.WriteFile("pkg/a/a.go", []byte("package a\nfunc A() int { return 1 }\n"))
		f.CommitAll("base")
		f.WriteFile("pkg/a/a.go", []byte("package a\nfunc A() int { return 2 }\n"))

		sr := testutil.NewScriptedRunner()
		for _, role := range []string{"spec", "standards", "correctness", "simplification", "security", "verification"} {
			sr.OnRole(role, testutil.ScriptedResponse{Result: protocol.RunResult{Output: "## " + role + "\nNo issues found.\n"}})
		}
		sr.OnRole("lead_reviewer", testutil.ScriptedResponse{
			Result: protocol.RunResult{JSON: []byte(`{"new_findings":[],"suppressed_by_precedent":[]}`)},
		})
		code, stdout, stderr := runSpec15CLI(t, f, sr, "start", "--spec", "docs/spec.md", "--json")
		if code != protocol.ExitApproved {
			t.Fatalf("start exit=%d stderr=%s stdout=%s", code, stderr, stdout)
		}
		specReqs := sr.RequestsForRole("spec")
		if len(specReqs) != 1 {
			t.Fatalf("spec calls=%d, want 1", len(specReqs))
		}
		req := specReqs[0]
		if !req.DisableTools || req.MaxTurns != 1 {
			t.Errorf("spec DisableTools=%t MaxTurns=%d, want true/1", req.DisableTools, req.MaxTurns)
		}
		for _, want := range []string{`<cr_spec_docs complete="true">`, "SENTINEL_SPEC_CONTENT", "return 2", "\u4e0a\u4e0b\u6587\u5df2\u5b8c\u6574"} {
			if !strings.Contains(req.Prompt, want) {
				t.Errorf("spec prompt missing %q:\n%s", want, req.Prompt)
			}
		}
		if strings.Contains(req.Prompt, "resolved_spec_paths:") {
			t.Fatalf("spec prompt must use cr_spec_docs instead of resolved_spec_paths:\n%s", req.Prompt)
		}
		events := readRunnerEvents(t, filepath.Join(f.RepoStateDir(), "stats", telemetry.EventsFileName), "spec")
		if len(events) == 0 || events[0].SpecDocsBytes == nil || *events[0].SpecDocsBytes == 0 || events[0].SpecDocsOmitted == nil || *events[0].SpecDocsOmitted != 0 {
			t.Fatalf("unexpected spec telemetry: %+v", events)
		}
	})

	t.Run("oversized spec docs omitted whole with complete diff and MaxTurns 6", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		bigSpec := "# Big Spec\n\nSENTINEL_OMITTED_BIG_SPEC\n" + strings.Repeat("spec filler line\n", 3000)
		f.WriteFile("docs/big.md", []byte(bigSpec))
		f.WriteFile("pkg/a/a.go", []byte("package a\nfunc A() int { return 1 }\n"))
		f.CommitAll("base")
		f.WriteFile("pkg/a/a.go", []byte("package a\nfunc A() int { return 2 }\n"))

		sr := testutil.NewScriptedRunner()
		for _, role := range []string{"spec", "standards", "correctness", "simplification", "security", "verification"} {
			sr.OnRole(role, testutil.ScriptedResponse{Result: protocol.RunResult{Output: "## " + role + "\nNo issues found.\n"}})
		}
		sr.OnRole("lead_reviewer", testutil.ScriptedResponse{
			Result: protocol.RunResult{JSON: []byte(`{"new_findings":[],"suppressed_by_precedent":[]}`)},
		})
		code, stdout, stderr := runSpec15CLI(t, f, sr, "start", "--spec", "docs/big.md", "--json")
		if code != protocol.ExitApproved {
			t.Fatalf("start exit=%d stderr=%s stdout=%s", code, stderr, stdout)
		}
		specReqs := sr.RequestsForRole("spec")
		if len(specReqs) != 1 {
			t.Fatalf("spec calls=%d, want 1", len(specReqs))
		}
		req := specReqs[0]
		if req.MaxTurns != 6 {
			t.Errorf("spec MaxTurns=%d, want 6", req.MaxTurns)
		}
		if !strings.Contains(req.Prompt, "`1` \u8f6e\u5e76\u884c `Read`") {
			t.Errorf("spec docs-only prompt must allow at most 1 parallel Read:\n%s", req.Prompt)
		}
		if !strings.Contains(req.Prompt, `omitted_spec_docs:`) || !strings.Contains(req.Prompt, "docs/big.md") {
			t.Fatalf("spec prompt missing omitted docs list:\n%s", req.Prompt)
		}
		if strings.Contains(req.Prompt, "SENTINEL_OMITTED_BIG_SPEC") {
			t.Fatalf("omitted spec document body must not be inlined:\n%s", req.Prompt)
		}
		if !strings.Contains(req.Prompt, `<cr_spec_docs complete="false">`) {
			t.Fatalf("expected complete=false spec docs block:\n%s", req.Prompt)
		}
		events := readRunnerEvents(t, filepath.Join(f.RepoStateDir(), "stats", telemetry.EventsFileName), "spec")
		if len(events) == 0 || events[0].SpecDocsOmitted == nil || *events[0].SpecDocsOmitted != 1 {
			raw, _ := json.Marshal(events)
			t.Fatalf("expected spec_docs_omitted=1: %s", raw)
		}
	})
}
