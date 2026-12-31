package reviewer

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/memory"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/runner"
	"github.com/hryang/code-review/internal/telemetry"
	"github.com/hryang/code-review/internal/testutil"
)

type fakeVerificationExecutor struct {
	called       int
	lastReq      VerificationRequest
	outcome      VerificationOutcome
	err          error
	replyCalled  int
	lastReplyReq ReplyVerificationRequest
	replyOutcome ReplyVerificationOutcome
}

func (f *fakeVerificationExecutor) RunVerification(_ context.Context, req *VerificationRequest) (VerificationOutcome, error) {
	f.called++
	if req != nil {
		f.lastReq = *req
	}
	return f.outcome, f.err
}

func (f *fakeVerificationExecutor) RunReplyVerification(_ context.Context, req *ReplyVerificationRequest) ReplyVerificationOutcome {
	f.replyCalled++
	if req != nil {
		f.lastReplyReq = *req
	}
	if f.replyOutcome.Status == "" {
		return ReplyVerificationOutcome{Status: ReplyVerifySkipped}
	}
	return f.replyOutcome
}

func TestDiscoverSpecsFourTiers(t *testing.T) {
	t.Run("tier 1 explicit flag and config spec_paths", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		f.WriteFile("custom/explicit.md", []byte("# Explicit Spec\n"))
		f.WriteFile("rfcs/cfg-spec.md", []byte("# Config Spec\n"))
		f.WriteFile("rfcs/changed.md", []byte("# Changed Spec\n"))
		f.CommitAll("add specs")

		got := DiscoverSpecs(t.Context(), f.RepoDir, "HEAD~1", "custom/explicit.md", []string{"rfcs/cfg-spec.md"}, []string{"rfcs/changed.md"})
		if !got.Found || got.Tier != 1 || got.ResolvedSpecPath != "custom/explicit.md" {
			t.Fatalf("unexpected tier 1 flag discovery: %+v", got)
		}

		gotCfg := DiscoverSpecs(t.Context(), f.RepoDir, "HEAD~1", "", []string{"rfcs/cfg-spec.md"}, []string{"rfcs/changed.md"})
		if !gotCfg.Found || gotCfg.Tier != 1 || gotCfg.ResolvedSpecPath != "rfcs/cfg-spec.md" {
			t.Fatalf("unexpected tier 1 config discovery: %+v", gotCfg)
		}
	})

	t.Run("tier 2 co-changed design doc excludes generic and canonical docs", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		f.WriteFile("CHANGELOG.md", []byte("# Changelog\n"))
		f.WriteFile("README.md", []byte("# Readme\n"))
		f.WriteFile("LICENSE.md", []byte("MIT\n"))
		f.WriteFile("GLOSSARY.md", []byte("# Glossary\n"))
		f.WriteFile("CODING_STANDARDS.md", []byte("# Standards\n"))
		f.WriteFile("CONTRIBUTING.md", []byte("# Contributing\n"))
		f.WriteFile("AGENTS.md", []byte("# Agents\n"))
		f.WriteFile("CLAUDE.md", []byte("# Claude\n"))
		f.WriteFile(".review/notes.md", []byte("# Internal\n"))
		f.WriteFile("rfcs/auth-design.md", []byte("# Auth Design\n"))

		changed := []string{
			"CHANGELOG.md", "README.md", "LICENSE.md", "GLOSSARY.md",
			"CODING_STANDARDS.md", "CONTRIBUTING.md", "AGENTS.md", "CLAUDE.md",
			".review/notes.md", "rfcs/auth-design.md",
		}
		got := DiscoverSpecs(t.Context(), f.RepoDir, "main", "", nil, changed)
		if !got.Found || got.Tier != 2 || got.ResolvedSpecPath != "rfcs/auth-design.md" {
			t.Fatalf("unexpected tier 2 discovery: %+v", got)
		}
	})

	t.Run("tier 3 tracked md matches branch slug and commit ticket refs", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		f.WriteFile("rfcs/auth-design.md", []byte("---\ntitle: OAuth Login\nticket: PROJ-42\n---\n\n# Authentication Redesign\n"))
		f.WriteFile("notes/unrelated.md", []byte("# Grocery List\n"))
		f.CommitAll("add design docs")

		f.AddBranch("feat/auth-design")
		got := DiscoverSpecs(t.Context(), f.RepoDir, "main", "", nil, []string{"pkg/server.go"})
		if !got.Found || got.Tier != 3 || got.ResolvedSpecPath != "rfcs/auth-design.md" {
			t.Fatalf("unexpected tier 3 branch match: %+v", got)
		}

		// Match via commit log ticket reference on a generic branch name.
		f.AddBranch("work")
		f.WriteFile("pkg/x.go", []byte("package pkg\n"))
		f.CommitAll("implement PROJ-42 token check")
		gotTicket := DiscoverSpecs(t.Context(), f.RepoDir, "main", "", nil, []string{"pkg/x.go"})
		if !gotTicket.Found || gotTicket.Tier != 3 || gotTicket.ResolvedSpecPath != "rfcs/auth-design.md" {
			t.Fatalf("unexpected tier 3 ticket match: %+v", gotTicket)
		}
	})

	t.Run("tier 4 absent returns spec_source_not_found warning", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		f.WriteFile("CHANGELOG.md", []byte("# Changelog\n"))
		f.WriteFile("pkg/foo.go", []byte("package pkg\n"))
		f.CommitAll("ordinary change")

		got := DiscoverSpecs(t.Context(), f.RepoDir, "HEAD~1", "", nil, []string{"CHANGELOG.md", "pkg/foo.go"})
		if got.Found || got.Warning == nil {
			t.Fatalf("expected Found=false with warning, got %+v", got)
		}
		if got.Warning.Code != protocol.WarningSpecSourceNotFound || got.Warning.Lens != "spec" {
			t.Fatalf("unexpected warning: %+v", got.Warning)
		}
		if !strings.Contains(got.Warning.Message, "--spec") || !strings.Contains(got.Warning.Message, "/to-spec") {
			t.Fatalf("warning missing --spec / /to-spec guidance: %s", got.Warning.Message)
		}
	})
}

func TestOrchestratorTailoredContextReadOnlyDirsAndNoLensJSONSchema(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("README.md", []byte("# cr\n\nA local CLI code review tool with subcommands and flags.\n"))
	f.WriteFile(".golangci.yml", []byte("version: '2'\n"))
	f.WriteFile("CODING_STANDARDS.md", []byte("# Standards\nUse stdlib.\n"))
	f.WriteFile("rfcs/auth-design.md", []byte("# Auth Design\nAdd token check.\n"))
	f.WritePrecedent(memory.Precedent{
		ID:        "allow-auth-log",
		Kind:      protocol.PrecedentKindExemption,
		Scope:     []string{"auth/**"},
		Source:    "human",
		CreatedAt: "2026-12-22",
		Body:      "Structured auth audit logging is explicitly permitted here.",
	})
	f.WritePrecedent(memory.Precedent{
		ID:        "strict-ctx",
		Kind:      protocol.PrecedentKindRule,
		Scope:     []string{"auth/**"},
		Source:    "human",
		CreatedAt: "2026-12-22",
		Body:      "Always propagate context.Context.",
	})
	f.WriteFile("auth/handler.go", []byte("package auth\nfunc Check() bool { return true }\n"))
	f.WriteFile("go.mod", []byte("module example.com/demo\n\ngo 1.27\n"))
	f.CommitAll("add auth handler and deps")

	netDiff := `diff --git a/auth/handler.go b/auth/handler.go
new file mode 100644
--- /dev/null
+++ b/auth/handler.go
@@ -0,0 +1,2 @@
+package auth
+func Check() bool { return true }
diff --git a/go.mod b/go.mod
--- a/go.mod
+++ b/go.mod
@@ -1,3 +1,5 @@
 module example.com/demo
 
 go 1.27
+
+require github.com/pkg/errors v0.9.1
`
	layout := f.Layout()
	sessionDir := filepath.Join(layout.WorktreeStateDir, "sessions", "sess_test_01")
	if err := os.MkdirAll(sessionDir, 0o750); err != nil {
		t.Fatalf("mkdir session dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sessionDir, "round-1.patch"), []byte(netDiff), 0o600); err != nil {
		t.Fatalf("write patch: %v", err)
	}

	// Place external ponytail-review + companion ponytail dir in isolated HOME and opt in via skill:.
	f.WriteConfig("lenses:\n  simplification:\n    enabled: true\n    skill: ponytail-review\n  correctness:\n    tier: light\n")
	ponytailReviewDir := filepath.Join(f.HomeDir, ".agents", "skills", "ponytail-review")
	ponytailCompDir := filepath.Join(f.HomeDir, ".agents", "skills", "ponytail")
	for _, d := range []string{ponytailReviewDir, ponytailCompDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	if err := os.WriteFile(filepath.Join(ponytailReviewDir, "SKILL.md"), []byte("# Ponytail Review\nCheck YAGNI.\n"), 0o600); err != nil {
		t.Fatalf("write ponytail-review SKILL.md: %v", err)
	}
	if err := os.WriteFile(filepath.Join(ponytailCompDir, "SKILL.md"), []byte("# Ponytail Companion\n"), 0o600); err != nil {
		t.Fatalf("write ponytail SKILL.md: %v", err)
	}

	sr := testutil.NewScriptedRunner()
	for _, role := range []string{"spec", "standards", "architecture", "correctness", "simplification", "security"} {
		sr.OnRole(role, testutil.ScriptedResponse{
			Result: protocol.RunResult{Output: "## " + role + "\nAll findings inspected.\n"},
		})
	}
	sr.OnRole("correctness", testutil.ScriptedResponse{Result: protocol.RunResult{Output: "- [blocking] auth/handler.go:2-2 | stub check | Evidence: handler always returns true | Rule: - | Boundary: -\n"}})
	round1JSON := `{"new_findings":[{"lenses":["correctness"],"severity":"blocking","file":"auth/handler.go","start_line":2,"end_line":2,"title":"Stub check","summary":"Always returns true","evidence":"auth/handler.go:2","rule_or_spec_ref":"rfcs/auth-design.md","requires_verification":true}],"suppressed_by_precedent":[{"precedent_id":"allow-auth-log","lens":"security","reason":"exempted"}]}`
	sr.OnRole("lead_reviewer", testutil.ScriptedResponse{
		Result: protocol.RunResult{
			JSON:        []byte(round1JSON),
			ResumeToken: "tok_lead_1",
			Tokens:      protocol.TokenUsage{InputTokens: 120, OutputTokens: 45},
		},
	})

	verifyExec := &fakeVerificationExecutor{
		outcome: VerificationOutcome{Report: "## verification\nNo failures proven.\n"},
	}

	orch := NewOrchestrator(&OrchestratorOptions{
		HomeDir: f.HomeDir,
		CRHome:  f.CRHome,
		RunnerFactory: func(string) (protocol.Runner, error) {
			return sr, nil
		},
		VerificationRunner: verifyExec,
		CacheRoot:          filepath.Join(t.TempDir(), "cache"),
	})

	res, err := orch.StartRound1(t.Context(), protocol.Round1Request{
		RepoRoot:     f.RepoDir,
		SessionID:    "sess_test_01",
		BaseRef:      "HEAD~1",
		TreeSHA:      "abc123",
		NetDiff:      netDiff,
		ChangedFiles: []string{"auth/handler.go", "go.mod", "rfcs/auth-design.md"},
	})
	if err != nil {
		t.Fatalf("StartRound1 failed: %v", err)
	}
	if res.ResolvedSpecPath != "rfcs/auth-design.md" {
		t.Fatalf("expected resolved_spec_path rfcs/auth-design.md, got %q", res.ResolvedSpecPath)
	}
	if verifyExec.called != 1 {
		t.Fatalf("expected verification executor called once, got %d", verifyExec.called)
	}

	// Verify NO Review Lens received a JSONSchema and all used repo-read-only sandbox.
	wantCalls := map[string]int{
		"spec":           1,
		"architecture":   1,
		"standards":      3, // Tier 0 design doc + Tier 1 code + Tier 2 go.mod
		"correctness":    2, // Tier 1 code + Tier 2 go.mod (skips pure-doc Tier 0)
		"simplification": 2,
		"security":       2,
	}
	for _, role := range []string{"spec", "standards", "architecture", "correctness", "simplification", "security"} {
		reqs := sr.RequestsForRole(role)
		if len(reqs) != wantCalls[role] {
			t.Fatalf("expected %d call(s) for lens %q, got %d", wantCalls[role], role, len(reqs))
		}
		if reqs[0].JSONSchema != "" {
			t.Fatalf("lens %q must NOT receive JSONSchema, got %q", role, reqs[0].JSONSchema)
		}
		if reqs[0].SandboxMode != protocol.SandboxRepoReadOnly {
			t.Fatalf("lens %q expected repo-read-only, got %q", role, reqs[0].SandboxMode)
		}
		if !containsStr(reqs[0].ReadOnlyDirs, sessionDir) {
			t.Fatalf("lens %q missing session dir in ReadOnlyDirs: %v", role, reqs[0].ReadOnlyDirs)
		}
		if !strings.Contains(reqs[0].Prompt, "round-1.") {
			t.Fatalf("lens %q prompt missing round-1 patch path", role)
		}
	}

	// standards: matched precedents & .golangci.yml + axis_focus
	stdReq := sr.RequestsForRole("standards")[0]
	for _, want := range []string{"strict-ctx", "allow-auth-log", ".golangci.yml", "axis_focus: standards"} {
		if !strings.Contains(stdReq.Prompt, want) {
			t.Fatalf("standards prompt missing %q:\n%s", want, stdReq.Prompt)
		}
	}

	// correctness: readable checklist.md dir & commit log
	corrReq := sr.RequestsForRole("correctness")[0]
	if !dirContainsFile(corrReq.ReadOnlyDirs, "checklist.md") {
		t.Fatalf("correctness ReadOnlyDirs missing checklist.md: %v", corrReq.ReadOnlyDirs)
	}
	if !strings.Contains(corrReq.Prompt, "add auth handler and deps") {
		t.Fatalf("correctness prompt missing commit log:\n%s", corrReq.Prompt)
	}

	// simplification: focus_ranges, spec boundary, dep highlights, ponytail companion dir
	simpReqs := sr.RequestsForRole("simplification")
	var simpJoined strings.Builder
	for i := range simpReqs {
		simpJoined.WriteString(simpReqs[i].Prompt)
	}
	for _, want := range []string{"auth/handler.go:1-2", "rfcs/auth-design.md", "github.com/pkg/errors", "full"} {
		if !strings.Contains(simpJoined.String(), want) {
			t.Fatalf("simplification prompts missing %q:\n%s", want, simpJoined.String())
		}
	}
	if !containsStr(simpReqs[0].ReadOnlyDirs, ponytailCompDir) {
		t.Fatalf("simplification ReadOnlyDirs missing ponytail companion dir %s: %v", ponytailCompDir, simpReqs[0].ReadOnlyDirs)
	}

	// security: readable references/ dir, local CLI trust boundary, exemption precedent
	secReqs := sr.RequestsForRole("security")
	var secJoined strings.Builder
	for i := range secReqs {
		secJoined.WriteString(secReqs[i].Prompt)
	}
	if !dirContainsFile(secReqs[0].ReadOnlyDirs, filepath.Join("references", "injection.md")) {
		t.Fatalf("security ReadOnlyDirs missing references/injection.md: %v", secReqs[0].ReadOnlyDirs)
	}
	for _, want := range []string{"Local CLI tool", "allow-auth-log", "auth/handler.go", "go.mod"} {
		if !strings.Contains(secJoined.String(), want) {
			t.Fatalf("security prompts missing %q:\n%s", want, secJoined.String())
		}
	}

	// Lead Reviewer received JSONSchema and resume token preserved.
	leadReq := sr.RequestsForRole("lead_reviewer")[0]
	if leadReq.JSONSchema == "" {
		t.Fatal("lead_reviewer must receive JSONSchema")
	}
	if res.ResumeToken != "" || !leadReq.Ephemeral || len(res.Output.NewFindings) != 1 || len(res.Output.SuppressedByPrecedent) != 1 {
		t.Fatalf("unexpected Round 1 result: %+v (ephemeral=%t)", res, leadReq.Ephemeral)
	}
}

func TestOrchestratorSkipsAbsentSpecAndSecurityOnDocChange(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("notes.md", []byte("# Just notes\n"))
	f.WriteFile("README.md", []byte("# Updated\n"))
	f.CommitAll("update readme")

	sr := testutil.NewScriptedRunner()
	sr.SetDefault(testutil.ScriptedResponse{
		Result: protocol.RunResult{Output: "Clean review.\n"},
	})
	sr.OnRole("lead_reviewer", testutil.ScriptedResponse{
		Result: protocol.RunResult{JSON: []byte(`{"new_findings":[],"suppressed_by_precedent":[]}`)},
	})

	orch := NewOrchestrator(&OrchestratorOptions{
		HomeDir: f.HomeDir,
		CRHome:  f.CRHome,
		RunnerFactory: func(string) (protocol.Runner, error) {
			return sr, nil
		},
		CacheRoot: filepath.Join(t.TempDir(), "cache"),
	})

	res, err := orch.StartRound1(t.Context(), protocol.Round1Request{
		RepoRoot:     f.RepoDir,
		SessionID:    "sess_doc_01",
		BaseRef:      "HEAD~1",
		TreeSHA:      "def456",
		NetDiff:      "diff --git a/README.md b/README.md\n--- a/README.md\n+++ b/README.md\n@@ -1 +1 @@\n-# Test Repo\n+# Updated\n",
		ChangedFiles: []string{"README.md"},
	})
	if err != nil {
		t.Fatalf("StartRound1 failed: %v", err)
	}
	if res.ResolvedSpecPath != "" {
		t.Fatalf("expected empty resolved_spec_path, got %q", res.ResolvedSpecPath)
	}
	if sr.CallCount("spec") != 0 {
		t.Fatalf("expected spec lens skipped when spec absent, got %d calls", sr.CallCount("spec"))
	}
	if sr.CallCount("security") != 0 {
		t.Fatalf("expected security lens skipped on doc-only change, got %d calls", sr.CallCount("security"))
	}
	if sr.CallCount("verification") != 0 {
		t.Fatalf("expected verification lens skipped on doc-only change, got %d calls", sr.CallCount("verification"))
	}

	foundSpecWarn := false
	for _, w := range res.Warnings {
		if w.Code == protocol.WarningSpecSourceNotFound && strings.Contains(w.Message, "--spec") && strings.Contains(w.Message, "/to-spec") {
			foundSpecWarn = true
		}
	}
	if !foundSpecWarn {
		t.Fatalf("expected spec_source_not_found warning, got %+v", res.Warnings)
	}

	// Ensure no synthetic spec was injected into running lenses.
	for _, req := range sr.RequestsForRole("standards") {
		if strings.Contains(req.Prompt, "synthetic spec:") {
			t.Fatalf("unexpected synthetic spec in standards prompt")
		}
	}

	// Ensure telemetry recorded spec_source_not_found guardrail.
	evData, err := os.ReadFile(filepath.Join(f.RepoStateDir(), "stats", telemetry.EventsFileName))
	if err != nil {
		t.Fatalf("read events.jsonl: %v", err)
	}
	if !strings.Contains(string(evData), string(telemetry.GuardrailSpecSourceNotFound)) {
		t.Fatalf("expected spec_source_not_found guardrail event in telemetry:\n%s", string(evData))
	}
}

func TestOrchestratorPartialTimeoutAndAllFailed(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("CODING_STANDARDS.md", []byte("# Standards\nUse clear names.\n"))
	f.WriteFile("pkg/a.go", []byte("package pkg\n"))
	f.CommitAll("add a.go")

	t.Run("single lens timeout degrades gracefully", func(t *testing.T) {
		sr := testutil.NewScriptedRunner()
		sr.OnRole("standards", testutil.ScriptedResponse{Err: runner.ErrTimeout})
		sr.OnRole("correctness", testutil.ScriptedResponse{Result: protocol.RunResult{Output: "No issues.\n"}})
		sr.OnRole("simplification", testutil.ScriptedResponse{Result: protocol.RunResult{Output: "Lean.\n"}})
		sr.OnRole("lead_reviewer", testutil.ScriptedResponse{
			Result: protocol.RunResult{JSON: []byte(`{"new_findings":[],"suppressed_by_precedent":[]}`)},
		})

		orch := NewOrchestrator(&OrchestratorOptions{
			HomeDir:       f.HomeDir,
			CRHome:        f.CRHome,
			RunnerFactory: func(string) (protocol.Runner, error) { return sr, nil },
			CacheRoot:     filepath.Join(t.TempDir(), "cache"),
		})
		res, err := orch.StartRound1(t.Context(), protocol.Round1Request{
			RepoRoot:     f.RepoDir,
			SessionID:    "sess_timeout",
			BaseRef:      "HEAD~1",
			NetDiff:      "diff --git a/pkg/a.go b/pkg/a.go\n",
			ChangedFiles: []string{"pkg/a.go"},
		})
		if err != nil {
			t.Fatalf("expected graceful degradation, got error: %v", err)
		}
		foundTimeout := false
		for _, w := range res.Warnings {
			if w.Code == protocol.WarningLensTimeout && w.Lens == "standards" {
				foundTimeout = true
			}
		}
		if !foundTimeout {
			t.Fatalf("expected lens_timeout warning for standards, got %+v", res.Warnings)
		}
	})

	t.Run("all active lenses fail returns error", func(t *testing.T) {
		sr := testutil.NewScriptedRunner()
		sr.SetDefault(testutil.ScriptedResponse{Err: errors.New("boom")})

		orch := NewOrchestrator(&OrchestratorOptions{
			HomeDir:       f.HomeDir,
			CRHome:        f.CRHome,
			RunnerFactory: func(string) (protocol.Runner, error) { return sr, nil },
			CacheRoot:     filepath.Join(t.TempDir(), "cache"),
		})
		_, err := orch.StartRound1(t.Context(), protocol.Round1Request{
			RepoRoot:     f.RepoDir,
			SessionID:    "sess_allfail",
			BaseRef:      "HEAD~1",
			NetDiff:      "diff --git a/pkg/a.go b/pkg/a.go\n",
			ChangedFiles: []string{"pkg/a.go"},
		})
		if err == nil || !strings.Contains(err.Error(), "all") {
			t.Fatalf("expected all-lenses-failed error, got %v", err)
		}
		if sr.CallCount("lead_reviewer") != 0 {
			t.Fatalf("lead_reviewer must not run when all lenses fail")
		}
	})
}

func TestOrchestratorLeadSchemaRetryAndRound2ResumeToken(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("pkg/a.go", []byte("package pkg\n"))
	f.CommitAll("add a.go")

	cfg := config.Default()
	sr := testutil.NewScriptedRunner()
	sr.SetDefault(testutil.ScriptedResponse{Result: protocol.RunResult{Output: "- [blocking] pkg/a.go:1-1 | bug | Evidence: package declaration always broken | Rule: - | Boundary: -\n"}})

	// First Lead Reviewer Round 1 call returns malformed JSON; retry succeeds.
	sr.OnRoleCall("lead_reviewer", 0, testutil.ScriptedResponse{
		Result: protocol.RunResult{JSON: []byte("{invalid json"), Tokens: protocol.TokenUsage{InputTokens: 50, OutputTokens: 10}},
	})
	sr.OnRoleCall("lead_reviewer", 1, testutil.ScriptedResponse{
		Result: protocol.RunResult{
			JSON:        []byte(`{"new_findings":[],"suppressed_by_precedent":[]}`),
			ResumeToken: "resume_round1",
			Tokens:      protocol.TokenUsage{InputTokens: 60, OutputTokens: 20},
		},
	})
	// Lead Reviewer Round 2 call receives resume_round1.
	sr.OnRoleCall("lead_reviewer", 2, testutil.ScriptedResponse{
		Result: protocol.RunResult{
			JSON:        []byte(`{"finding_updates":[{"finding_id":"F-001","next_status":"fixed","reviewer_note":"looks good"}],"delta_new_findings":[],"suppressed_by_precedent":[]}`),
			ResumeToken: "resume_round2",
		},
	})

	orch := NewOrchestrator(&OrchestratorOptions{
		HomeDir:       f.HomeDir,
		CRHome:        f.CRHome,
		Config:        &cfg,
		RunnerFactory: func(string) (protocol.Runner, error) { return sr, nil },
		CacheRoot:     filepath.Join(t.TempDir(), "cache"),
	})

	r1, err := orch.StartRound1(t.Context(), protocol.Round1Request{
		RepoRoot:     f.RepoDir,
		SessionID:    "sess_retry",
		BaseRef:      "HEAD~1",
		NetDiff:      "diff --git a/pkg/a.go b/pkg/a.go\n",
		ChangedFiles: []string{"pkg/a.go"},
	})
	if err != nil {
		t.Fatalf("StartRound1 failed after schema retry: %v", err)
	}
	if r1.ResumeToken != "" {
		t.Fatalf("expected empty ResumeToken (stateless lead reviewer), got %q", r1.ResumeToken)
	}
	if sr.CallCount("lead_reviewer") != 2 {
		t.Fatalf("expected 2 lead_reviewer calls (1 retry), got %d", sr.CallCount("lead_reviewer"))
	}

	// Verify Round 2 stays stateless (empty ResumeToken, Ephemeral=true) with ledger.
	r2, err := orch.ReplyRound(t.Context(), protocol.ReplyRoundRequest{
		RepoRoot:  f.RepoDir,
		SessionID: "sess_retry",
		Round:     2,
		BaseRef:   "HEAD~1",
		TreeSHA:   "tree2",
		NetDiff:   "net",
		DeltaDiff: "delta",
		Findings: []protocol.Finding{
			{ID: "F-001", Severity: protocol.SeverityBlocking, Status: protocol.FindingStatusOpen, File: "pkg/a.go", Title: "Bug"},
		},
		Responses: []protocol.FindingResponse{
			{FindingID: "F-001", Action: protocol.ReplyActionFix, Summary: "fixed"},
		},
	})
	if err != nil {
		t.Fatalf("ReplyRound failed: %v", err)
	}
	if r2.ResumeToken != "" || len(r2.Output.FindingUpdates) != 1 || r2.Output.FindingUpdates[0].NextStatus != protocol.FindingStatusFixed {
		t.Fatalf("unexpected round 2 result: %+v", r2)
	}

	leadRound2Req := sr.RequestsForRole("lead_reviewer")[2]
	if leadRound2Req.ResumeToken != "" || !leadRound2Req.Ephemeral {
		t.Fatalf("expected stateless round 2 lead reviewer, got token=%q ephemeral=%t", leadRound2Req.ResumeToken, leadRound2Req.Ephemeral)
	}
	if leadRound2Req.JSONSchema != LeadRound2JSONSchema {
		t.Fatalf("expected LeadRound2JSONSchema on round 2")
	}

	// Verify schema_retry_ok was recorded in events.jsonl.
	evRaw, err := os.ReadFile(filepath.Join(f.RepoStateDir(), "stats", telemetry.EventsFileName))
	if err != nil {
		t.Fatalf("read events.jsonl: %v", err)
	}
	foundRetryOK := false
	for line := range strings.SplitSeq(strings.TrimSpace(string(evRaw)), "\n") {
		var evt telemetry.Event
		if err := json.Unmarshal([]byte(line), &evt); err != nil {
			continue
		}
		if evt.EventType == telemetry.EventTypeRunnerInvocation &&
			evt.RunnerInvocation != nil &&
			evt.RunnerInvocation.Role == "lead_reviewer" &&
			evt.RunnerInvocation.Status == telemetry.RunnerStatusSchemaRetryOK {
			foundRetryOK = true
			if evt.RunnerInvocation.InputTokens == nil || *evt.RunnerInvocation.InputTokens != 110 {
				t.Fatalf("expected summed input tokens 110 on retry, got %v", evt.RunnerInvocation.InputTokens)
			}
		}
	}
	if !foundRetryOK {
		t.Fatalf("expected schema_retry_ok telemetry event in:\n%s", string(evRaw))
	}
}

func TestOrchestratorVerificationEnvUnavailable(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("pkg/a.go", []byte("package pkg\n"))
	f.CommitAll("add a.go")

	sr := testutil.NewScriptedRunner()
	sr.SetDefault(testutil.ScriptedResponse{Result: protocol.RunResult{Output: "OK\n"}})
	sr.OnRole("lead_reviewer", testutil.ScriptedResponse{
		Result: protocol.RunResult{JSON: []byte(`{"new_findings":[],"suppressed_by_precedent":[]}`)},
	})

	verifyExec := &fakeVerificationExecutor{
		outcome: VerificationOutcome{
			EnvUnavailable: true,
			Reason:         "docker daemon unavailable",
		},
	}

	orch := NewOrchestrator(&OrchestratorOptions{
		HomeDir:            f.HomeDir,
		CRHome:             f.CRHome,
		RunnerFactory:      func(string) (protocol.Runner, error) { return sr, nil },
		VerificationRunner: verifyExec,
		CacheRoot:          filepath.Join(t.TempDir(), "cache"),
	})

	res, err := orch.StartRound1(t.Context(), protocol.Round1Request{
		RepoRoot:     f.RepoDir,
		SessionID:    "sess_env_unavail",
		BaseRef:      "HEAD~1",
		NetDiff:      "diff --git a/pkg/a.go b/pkg/a.go\n",
		ChangedFiles: []string{"pkg/a.go"},
	})
	if err != nil {
		t.Fatalf("StartRound1 failed: %v", err)
	}
	found := false
	for _, w := range res.Warnings {
		if w.Code == protocol.WarningVerificationEnvUnavailable && strings.Contains(w.Message, "docker daemon") {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected verification_env_unavailable warning, got %+v", res.Warnings)
	}
}

func TestOrchestratorVerificationSkippedWhenNilOrFlagged(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("pkg/a.go", []byte("package pkg\n"))
	f.CommitAll("add a.go")

	sr := testutil.NewScriptedRunner()
	sr.SetDefault(testutil.ScriptedResponse{Result: protocol.RunResult{Output: "OK\n"}})
	sr.OnRole("lead_reviewer", testutil.ScriptedResponse{
		Result: protocol.RunResult{JSON: []byte(`{"new_findings":[],"suppressed_by_precedent":[]}`)},
	})

	orch := NewOrchestrator(&OrchestratorOptions{
		HomeDir:       f.HomeDir,
		CRHome:        f.CRHome,
		RunnerFactory: func(string) (protocol.Runner, error) { return sr, nil },
		CacheRoot:     filepath.Join(t.TempDir(), "cache"),
	})
	res, err := orch.StartRound1(t.Context(), protocol.Round1Request{
		RepoRoot:     f.RepoDir,
		SessionID:    "sess_noverify",
		BaseRef:      "HEAD~1",
		NetDiff:      "diff --git a/pkg/a.go b/pkg/a.go\n",
		ChangedFiles: []string{"pkg/a.go"},
	})
	if err != nil {
		t.Fatalf("StartRound1 failed: %v", err)
	}
	verifySkipped := false
	for _, lr := range res.LensRuns {
		if lr.Lens == "verification" && lr.Status == "skipped" {
			verifySkipped = true
		}
	}
	if !verifySkipped {
		t.Fatalf("expected verification lens marked skipped when executor nil, got %+v", res.LensRuns)
	}

	// Verify explicit NoExecVerify skips even when executor is present.
	verifyExec := &fakeVerificationExecutor{outcome: VerificationOutcome{Report: "ok"}}
	orch2 := NewOrchestrator(&OrchestratorOptions{
		HomeDir:            f.HomeDir,
		CRHome:             f.CRHome,
		RunnerFactory:      func(string) (protocol.Runner, error) { return sr, nil },
		VerificationRunner: verifyExec,
		CacheRoot:          filepath.Join(t.TempDir(), "cache"),
	})
	if _, err := orch2.StartRound1(t.Context(), protocol.Round1Request{
		RepoRoot:     f.RepoDir,
		SessionID:    "sess_flag",
		BaseRef:      "HEAD~1",
		NetDiff:      "diff --git a/pkg/a.go b/pkg/a.go\n",
		ChangedFiles: []string{"pkg/a.go"},
		NoExecVerify: true,
	}); err != nil {
		t.Fatalf("StartRound1 with NoExecVerify failed: %v", err)
	}
	if verifyExec.called != 0 {
		t.Fatalf("expected verification executor not called when NoExecVerify=true")
	}
}

func TestStartRound1AllLensesFailedIncludesDetails(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("CODING_STANDARDS.md", []byte("# Standards\nUse clear names.\n"))
	f.WriteFile("pkg/a.go", []byte("package pkg\n"))
	f.CommitAll("seed")

	sr := testutil.NewScriptedRunner()
	for _, role := range []string{"spec", "standards", "architecture", "correctness", "simplification", "security"} {
		sr.OnRole(role, testutil.ScriptedResponse{
			Err: context.DeadlineExceeded,
		})
	}
	orch := NewOrchestrator(&OrchestratorOptions{
		HomeDir: f.HomeDir,
		CRHome:  f.CRHome,
		RunnerFactory: func(string) (protocol.Runner, error) {
			return sr, nil
		},
		VerificationRunner: &fakeVerificationExecutor{err: errors.New("empty verification report")},
		CacheRoot:          filepath.Join(t.TempDir(), "cache"),
	})

	_, err := orch.StartRound1(t.Context(), protocol.Round1Request{
		RepoRoot:     f.RepoDir,
		SessionID:    "sess_all_fail",
		BaseRef:      "HEAD~1",
		NetDiff:      "diff --git a/pkg/a.go b/pkg/a.go\n",
		ChangedFiles: []string{"pkg/a.go"},
	})
	if err == nil {
		t.Fatal("expected error when all active review lenses fail")
	}
	msg := err.Error()
	for _, want := range []string{"active review lens(es) failed", "standards/lens_timeout", "verification/lens_failed", "empty verification report"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q missing %q", msg, want)
		}
	}
}

func containsStr(slice []string, want string) bool {
	for _, s := range slice {
		if filepath.Clean(s) == filepath.Clean(want) {
			return true
		}
	}
	return false
}

func dirContainsFile(dirs []string, rel string) bool {
	for _, d := range dirs {
		if _, err := os.Stat(filepath.Join(d, rel)); err == nil {
			return true
		}
	}
	return false
}

type recordingCleanerRunner struct {
	mu      sync.Mutex
	cleaned [][]string
	onRun   func(protocol.RunRequest) (protocol.RunResult, error)
}

func (r *recordingCleanerRunner) Run(_ context.Context, req protocol.RunRequest) (protocol.RunResult, error) { //nolint:gocritic // satisfies protocol.Runner interface signature
	return r.onRun(req)
}

func (r *recordingCleanerRunner) CleanConversations(_ context.Context, ids []string) error {
	r.mu.Lock()
	r.cleaned = append(r.cleaned, slices.Clone(ids))
	r.mu.Unlock()
	return nil
}

func TestOrchestratorEphemeralLensesAndKeepRunnerSessions(t *testing.T) {
	for _, keep := range []bool{false, true} {
		name := "default_ephemeral"
		if keep {
			name = "keep_runner_sessions"
		}
		t.Run(name, func(t *testing.T) {
			f := testutil.NewRepoFixture(t)
			f.WriteFile("pkg/a.go", []byte("package pkg\nfunc A() int { return 1 }\n"))
			f.CommitAll("add pkg")

			cfg := config.Default()
			cfg.Session.KeepRunnerSessions = keep

			var mu sync.Mutex
			var seenLensEphemeral []bool
			var seenVerifyEphemeral []bool
			var leadOrphanFlags []bool
			rec := &recordingCleanerRunner{
				onRun: func(req protocol.RunRequest) (protocol.RunResult, error) {
					if req.Role == leadRoleName {
						mu.Lock()
						leadOrphanFlags = append(leadOrphanFlags, req.CleanOrphanRetry)
						mu.Unlock()
						return protocol.RunResult{ResumeToken: "lead-tok", JSON: []byte(`{"new_findings":[],"suppressed_by_precedent":[]}`)}, nil
					}
					mu.Lock()
					seenLensEphemeral = append(seenLensEphemeral, req.Ephemeral)
					mu.Unlock()
					return protocol.RunResult{Output: "- [blocking] pkg/a.go:1-1 | bug | Evidence: package declaration always broken | Rule: - | Boundary: -\n"}, nil
				},
			}
			vExec := &capturingVerifyExecutor{onRun: func(req *VerificationRequest) {
				mu.Lock()
				seenVerifyEphemeral = append(seenVerifyEphemeral, req.Ephemeral)
				mu.Unlock()
			}}
			orch := NewOrchestrator(&OrchestratorOptions{
				HomeDir:            f.HomeDir,
				CRHome:             f.CRHome,
				Config:             &cfg,
				RunnerFactory:      func(string) (protocol.Runner, error) { return rec, nil },
				VerificationRunner: vExec,
				CacheRoot:          filepath.Join(t.TempDir(), "cache"),
			})

			if _, err := orch.StartRound1(t.Context(), protocol.Round1Request{
				RepoRoot:     f.RepoDir,
				SessionID:    "sess_eph",
				BaseRef:      "HEAD~1",
				NetDiff:      "diff --git a/pkg/a.go b/pkg/a.go\n+var X = 1\n",
				ChangedFiles: []string{"pkg/a.go"},
			}); err != nil {
				t.Fatalf("StartRound1: %v", err)
			}

			wantEphemeral := !keep
			if len(seenLensEphemeral) == 0 || len(seenVerifyEphemeral) == 0 || len(leadOrphanFlags) == 0 {
				t.Fatalf("missing invocations: lens=%v verify=%v lead=%v", seenLensEphemeral, seenVerifyEphemeral, leadOrphanFlags)
			}
			for _, got := range append(append(seenLensEphemeral, seenVerifyEphemeral...), leadOrphanFlags...) {
				if got != wantEphemeral {
					t.Fatalf("ephemeral/orphan flag = %v, want %v", got, wantEphemeral)
				}
			}

			orch.CleanSessionConversations(t.Context(), []string{"lead-tok"})
			if keep && len(rec.cleaned) != 0 {
				t.Fatalf("expected zero clean calls when keep_runner_sessions=true, got %v", rec.cleaned)
			}
			if !keep && (len(rec.cleaned) != 1 || !slices.Equal(rec.cleaned[0], []string{"lead-tok"})) {
				t.Fatalf("expected [lead-tok] cleaned, got %v", rec.cleaned)
			}
		})
	}
}

type capturingVerifyExecutor struct {
	onRun func(*VerificationRequest)
}

func (c *capturingVerifyExecutor) RunVerification(_ context.Context, req *VerificationRequest) (VerificationOutcome, error) {
	if c.onRun != nil {
		c.onRun(req)
	}
	return VerificationOutcome{Report: "ok"}, nil
}

func (*capturingVerifyExecutor) RunReplyVerification(context.Context, *ReplyVerificationRequest) ReplyVerificationOutcome {
	return ReplyVerificationOutcome{Status: ReplyVerifySkipped}
}

func TestCleanSessionConversationsResolvesCRHomeAndWarnsOnError(t *testing.T) {
	// F-004: Config == nil && CRHome == "" must resolve HomeDir/.cr/config.yaml.
	home := t.TempDir()
	crDir := filepath.Join(home, ".cr")
	if err := os.MkdirAll(crDir, 0o750); err != nil {
		t.Fatalf("mkdir .cr: %v", err)
	}
	if err := os.WriteFile(filepath.Join(crDir, "config.yaml"), []byte("session:\n  keep_runner_sessions: true\n"), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	t.Setenv("CR_HOME", "")

	rec := &recordingCleanerRunner{
		onRun: func(protocol.RunRequest) (protocol.RunResult, error) { return protocol.RunResult{}, nil },
	}
	orch := NewOrchestrator(&OrchestratorOptions{
		HomeDir:       home,
		RunnerFactory: func(string) (protocol.Runner, error) { return rec, nil },
	})
	orch.CleanSessionConversations(t.Context(), []string{"lead-keep"})
	if len(rec.cleaned) != 0 {
		t.Fatalf("expected zero clean calls when HomeDir/.cr/config.yaml sets keep_runner_sessions=true, got %v", rec.cleaned)
	}

	// F-007: cleanup errors stay non-fatal and emit a concise warning to stderr.
	var stderrBuf strings.Builder
	failRunner := &failingCleanerRunner{err: errors.New("agy storage locked")}
	warnOrch := NewOrchestrator(&OrchestratorOptions{
		HomeDir:       t.TempDir(),
		CRHome:        t.TempDir(),
		RunnerFactory: func(string) (protocol.Runner, error) { return failRunner, nil },
		Stderr:        &stderrBuf,
	})
	warnOrch.CleanSessionConversations(t.Context(), []string{"lead-warn"})
	if !strings.Contains(stderrBuf.String(), "warning: runner conversation cleanup") || !strings.Contains(stderrBuf.String(), "agy storage locked") {
		t.Fatalf("expected diagnostic warning on stderr, got %q", stderrBuf.String())
	}
}

type failingCleanerRunner struct {
	err error
}

func (*failingCleanerRunner) Run(context.Context, protocol.RunRequest) (protocol.RunResult, error) {
	return protocol.RunResult{}, nil
}

func (f *failingCleanerRunner) CleanConversations(context.Context, []string) error {
	return f.err
}

func TestOrchestratorSpecPinnedAndFourTierDiffPack(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("docs/specs/main.md", []byte("# Main Spec\n\n## Problem Statement\nMain.\n"))
	f.WriteFile("docs/specs/other.md", []byte("# Other Spec\n\n## Problem Statement\nOther.\n"))
	f.WriteFile("pkg/a/a.go", []byte("package a\nfunc A() int { return 1 }\n"))
	f.CommitAll("base")
	f.WriteFile("docs/specs/main.md", []byte("# Main Spec\n\n## Problem Statement\nMain updated.\n"))
	f.WriteFile("docs/specs/other.md", []byte("# Other Spec\n\n## Problem Statement\nOther updated.\n"))
	f.WriteFile("pkg/a/a.go", []byte("package a\nfunc A() int { return 2 }\n"))

	sr := testutil.NewScriptedRunner()
	for _, role := range []string{"spec", "standards", "correctness", "simplification", "security", "architecture", "verification"} {
		sr.OnRole(role, testutil.ScriptedResponse{Result: protocol.RunResult{Output: "ok\n"}})
	}
	sr.OnRole("lead_reviewer", testutil.ScriptedResponse{Result: protocol.RunResult{JSON: []byte(`{"new_findings":[],"suppressed_by_precedent":[]}`)}})

	orch := NewOrchestrator(&OrchestratorOptions{
		HomeDir:       f.HomeDir,
		CRHome:        f.CRHome,
		RunnerFactory: func(string) (protocol.Runner, error) { return sr, nil },
	})

	resPinned, err := orch.StartRound1(t.Context(), protocol.Round1Request{
		RepoRoot:     f.RepoDir,
		SessionID:    "sess_pin_1",
		BaseRef:      "HEAD",
		SpecPath:     "docs/specs/main.md",
		ChangedFiles: []string{"docs/specs/main.md", "docs/specs/other.md", "pkg/a/a.go"},
		NetDiff: "diff --git a/docs/specs/other.md b/docs/specs/other.md\n@@ -1 +1 @@\n+OTHER_SENTINEL\n" +
			"diff --git a/docs/specs/main.md b/docs/specs/main.md\n@@ -1 +1 @@\n+MAIN_SENTINEL\n" +
			"diff --git a/pkg/a/a.go b/pkg/a/a.go\n@@ -1 +1 @@\n+UNCOVERED_CODE\n",
	})
	if err != nil {
		t.Fatalf("StartRound1 pinned: %v", err)
	}
	if resPinned.ResolvedSpecPath != "docs/specs/main.md" {
		t.Fatalf("expected ResolvedSpecPath=docs/specs/main.md, got %q", resPinned.ResolvedSpecPath)
	}
	corrReqs := sr.RequestsForRole("correctness")
	if len(corrReqs) != 1 {
		t.Fatalf("expected 1 merged correctness call carrying architecture, got %d", len(corrReqs))
	}
	p := corrReqs[0].Prompt
	for _, sentinel := range []string{"UNCOVERED_CODE", "MAIN_SENTINEL", "OTHER_SENTINEL"} {
		if !strings.Contains(p, sentinel) {
			t.Fatalf("expected %s in merged correctness prompt", sentinel)
		}
	}

	resUnpinned, err := orch.StartRound1(t.Context(), protocol.Round1Request{
		RepoRoot:     f.RepoDir,
		SessionID:    "sess_pin_2",
		BaseRef:      "HEAD",
		ChangedFiles: []string{"docs/specs/main.md", "docs/specs/other.md"},
		NetDiff:      "diff --git a/docs/specs/main.md b/docs/specs/main.md\n@@ -1 +1 @@\n+## Problem Statement\n",
	})
	if err != nil {
		t.Fatalf("StartRound1 unpinned: %v", err)
	}
	if resUnpinned.ResolvedSpecPath == "" {
		t.Fatalf("expected ResolvedSpecPath discovered via Tier 2")
	}
}
