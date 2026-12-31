package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/memory"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/telemetry"
	"github.com/hryang/code-review/internal/testutil"
)

type routingRunnerRegistry struct {
	mu       sync.Mutex
	byName   map[string]*testutil.ScriptedRunner
	requests []string
}

func newRoutingRunnerRegistry(runners map[string]*testutil.ScriptedRunner) *routingRunnerRegistry {
	return &routingRunnerRegistry{byName: runners}
}

func (r *routingRunnerRegistry) factory(name string) (protocol.Runner, error) {
	canonical := config.CanonicalRunnerName(name)
	r.mu.Lock()
	r.requests = append(r.requests, canonical)
	r.mu.Unlock()
	if sr, ok := r.byName[canonical]; ok {
		return sr, nil
	}
	return nil, fmt.Errorf("routing test: unexpected runner %q", name)
}

const routingRound1FindingTemplate = `{
  "new_findings": [{
    "lenses": %s,
    "severity": "blocking",
    "file": "pkg/a/a.go",
    "start_line": 7,
    "end_line": 7,
    "title": "Routing finding",
    "summary": "Finding used to drive Round 2 routing tests.",
    "evidence": "pkg/a/a.go:7",
    "rule_or_spec_ref": "",
    "requires_verification": false,
    "verification_level": "none"
  }],
  "suppressed_by_precedent": []
}`

const routingRound2FixedTemplate = `{
  "finding_updates": [{"finding_id":"F-001","next_status":"fixed","reviewer_note":"verified"}],
  "delta_new_findings": [],
  "suppressed_by_precedent": []
}`

func routingRound1Finding(lenses ...string) string {
	raw, _ := json.Marshal(lenses)
	return fmt.Sprintf(routingRound1FindingTemplate, string(raw))
}

func routingRound1VerificationFinding(lenses ...string) string {
	raw, _ := json.Marshal(lenses)
	return fmt.Sprintf(`{
  "new_findings": [{
    "lenses": %s,
    "severity": "blocking",
    "file": "pkg/a/a.go",
    "start_line": 7,
    "end_line": 7,
    "title": "Routing verification finding",
    "summary": "Finding used to drive Round 2 verification routing tests.",
    "evidence": "pkg/a/a.go:7",
    "rule_or_spec_ref": "",
    "requires_verification": true,
    "verification_level": "existing_checks"
  }],
  "suppressed_by_precedent": []
}`, string(raw))
}

func testPrecedent(id, scope, body string) memory.Precedent {
	return memory.Precedent{
		ID:        id,
		Kind:      protocol.PrecedentKindRule,
		Scope:     []string{scope},
		Source:    "test",
		CreatedAt: "2026-12-28",
		Body:      body,
	}
}

func newRoutingRunner(round1JSON, round2JSON string, lensOutputs map[string]string) *testutil.ScriptedRunner {
	sr := testutil.NewScriptedRunner()
	roles := []string{"spec", "standards", "correctness", "simplification", "security", "architecture", "verification"}
	for _, role := range roles {
		out := "## " + role + "\nNo issues found.\n"
		if lensOutputs == nil {
			out = cliTestLensOutput(role)
		}
		if override, ok := lensOutputs[role]; ok {
			out = override
		}
		sr.OnRole(role, testutil.ScriptedResponse{Result: protocol.RunResult{Output: out}})
	}
	for role, out := range lensOutputs {
		if !slices.Contains(roles, role) {
			sr.OnRole(role, testutil.ScriptedResponse{Result: protocol.RunResult{Output: out}})
		}
	}
	if strings.TrimSpace(round1JSON) == "" {
		round1JSON = `{"new_findings":[],"suppressed_by_precedent":[]}`
	}
	if strings.TrimSpace(round2JSON) == "" {
		round2JSON = routingRound2FixedTemplate
	}
	finalJSON := `{"finding_updates":[],"delta_new_findings":[],"suppressed_by_precedent":[]}`
	sr.OnRoleFunc("lead_reviewer", func(_ context.Context, req protocol.RunRequest, _ int) (protocol.RunResult, error) {
		switch {
		case strings.Contains(req.Prompt, `<cr_lead_reviewer round="1"`):
			return protocol.RunResult{JSON: []byte(round1JSON)}, nil
		case strings.Contains(req.Prompt, `final_check="true"`):
			return protocol.RunResult{JSON: []byte(finalJSON)}, nil
		default:
			return protocol.RunResult{JSON: []byte(round2JSON)}, nil
		}
	})
	return sr
}

func seedLeadRoutingRepo(t *testing.T, f *testutil.RepoFixture) {
	t.Helper()
	f.WriteFile("go.mod", []byte("module example.com/leadrouting\n\ngo 1.24\n"))
	f.WriteFile("docs/specs/01-demo/spec.md", []byte("# Demo Spec\n\n## Requirement\nReturn 1.\n"))
	f.WriteFile("docs/test-plan.md", []byte("# Test Plan\n\nSmoke checks.\n"))
	f.WriteFile("docs/adr/0001-base.md", []byte("# ADR-0001 Base\n\nKeep state writes atomic.\n"))
	f.WriteFile("pkg/a/a.go", []byte("package a\n\nfunc Alpha() int {\n\treturn 1\n}\n"))
	f.WriteFile("pkg/a/a_test.go", []byte("package a\n\nimport \"testing\"\n\nfunc TestAlpha(t *testing.T) {\n\tif Alpha() != 1 {\n\t\tt.Fatal(\"bad\")\n\t}\n}\n"))
	f.WriteFile("pkg/b/b.go", []byte("package b\n\nfunc Beta(a, b int) int { return a + b }\n"))
	f.CommitAll("seed lead routing repo")
	f.WriteFile("pkg/a/a.go", routingExtraWith(0))
}

func routingExtraWith(value int) []byte {
	var b strings.Builder
	b.WriteString("package a\n\nfunc Alpha() int {\n\treturn 1\n}\n\nfunc Extra() int {\n")
	for i := range 100 {
		fmt.Fprintf(&b, "\t// routing filler %d\n", i)
	}
	fmt.Fprintf(&b, "\treturn %d\n}\n", value)
	return []byte(b.String())
}

func routingConfig(heavyRunner, heavyModel, lightRunner, lightModel, extra string) string {
	base := fmt.Sprintf(`models:
  heavy:
    runner: %s
    model: %s
  light:
    runner: %s
    model: %s
`, heavyRunner, heavyModel, lightRunner, lightModel)
	doc := map[string]any{}
	if err := yaml.Unmarshal([]byte(base+"\n"+extra), &doc); err != nil {
		return base + extra
	}
	lenses, ok := doc["lenses"].(map[string]any)
	if !ok {
		lenses = map[string]any{}
		doc["lenses"] = lenses
	}
	// Keep the legacy independent multi-lens wave for routing tests: explicit
	// correctness override prevents ProductionHeavyHost absorption.
	if _, exists := lenses["correctness"]; !exists {
		lenses["correctness"] = map[string]any{"runner": lightRunner, "model": lightModel}
	}
	if _, exists := lenses["simplification"]; !exists {
		lenses["simplification"] = map[string]any{"enabled": true}
	}
	merged, err := yaml.Marshal(doc)
	if err != nil {
		return base + extra
	}
	return string(merged)
}

func runLeadRoutingCLI(t *testing.T, f *testutil.RepoFixture, reg *routingRunnerRegistry, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var outBuf, errBuf bytes.Buffer
	code = Execute(t.Context(), args, nil, &outBuf, &errBuf, Dependencies{
		WorkDir:       f.RepoDir,
		HomeDir:       f.HomeDir,
		CRHome:        f.CRHome,
		RunnerFactory: reg.factory,
		Now:           time.Now,
	})
	return code, outBuf.String(), errBuf.String()
}

func startLeadRoutingSession(t *testing.T, f *testutil.RepoFixture, reg *routingRunnerRegistry, args ...string) protocol.SessionEnvelope {
	t.Helper()
	baseArgs := append([]string{"start", "--no-exec-verify", "--json"}, args...)
	return runLeadRoutingStart(t, f, reg, baseArgs...)
}

func startLeadRoutingSessionWithExecVerify(t *testing.T, f *testutil.RepoFixture, reg *routingRunnerRegistry, args ...string) protocol.SessionEnvelope {
	t.Helper()
	baseArgs := append([]string{"start", "--json"}, args...)
	return runLeadRoutingStart(t, f, reg, baseArgs...)
}

func runLeadRoutingStart(t *testing.T, f *testutil.RepoFixture, reg *routingRunnerRegistry, args ...string) protocol.SessionEnvelope {
	t.Helper()
	code, stdout, stderr := runLeadRoutingCLI(t, f, reg, args...)
	if code != protocol.ExitApproved && code != protocol.ExitChangesRequested {
		t.Fatalf("start exit=%d stdout=%s stderr=%s", code, stdout, stderr)
	}
	var env protocol.SessionEnvelope
	if err := json.Unmarshal([]byte(stdout), &env); err != nil {
		t.Fatalf("unmarshal start envelope: %v\n%s", err, stdout)
	}
	return env
}

func replyLeadRoutingSession(t *testing.T, f *testutil.RepoFixture, reg *routingRunnerRegistry, sessionID string, payload protocol.ReplyPayload, extraFlags ...string) (code int, stdout, stderr string) {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal reply payload: %v", err)
	}
	payloadPath := filepath.Join(t.TempDir(), "reply.json")
	if err := os.WriteFile(payloadPath, raw, 0o600); err != nil {
		t.Fatalf("write reply payload: %v", err)
	}
	args := append([]string{"reply", sessionID, "--input", payloadPath, "--json"}, extraFlags...)
	return runLeadRoutingCLI(t, f, reg, args...)
}

func leadInvocationEvents(t *testing.T, f *testutil.RepoFixture) []telemetry.RunnerInvocationPayload {
	t.Helper()
	events := readTelemetryEvents(t, f)
	out := make([]telemetry.RunnerInvocationPayload, 0)
	for i := range events {
		ev := &events[i]
		if ev.EventType == telemetry.EventTypeRunnerInvocation && ev.RunnerInvocation != nil && ev.RunnerInvocation.Role == "lead_reviewer" {
			out = append(out, *ev.RunnerInvocation)
		}
	}
	return out
}

func assertFinalCheckRoutingCalls(t *testing.T, heavyReqs, lightReqs []protocol.RunRequest, stdout, stderr string) {
	t.Helper()
	if len(heavyReqs) != 2 || len(lightReqs) != 1 {
		t.Fatalf("final check lead calls heavy=%d light=%d, want 2/1 stdout=%s stderr=%s", len(heavyReqs), len(lightReqs), stdout, stderr)
	}
	if heavyReqs[1].Model != "heavy-model-v1" || lightReqs[0].Model != "light-model-v1" {
		t.Fatalf("final check models heavy=%q light=%q, want heavy-model-v1/light-model-v1", heavyReqs[1].Model, lightReqs[0].Model)
	}
}

func assertHeavyRound2RoutingCalls(t *testing.T, heavyReqs, lightReqs []protocol.RunRequest, stdout, stderr string) {
	t.Helper()
	if len(heavyReqs) != 2 {
		t.Fatalf("heavy runner lead calls = %d, want 2 (round1 + heavy round2); codex calls=%d stdout=%s stderr=%s",
			len(heavyReqs), len(lightReqs), stdout, stderr)
	}
	if len(lightReqs) != 0 {
		t.Fatalf("light runner lead calls = %d, want 0", len(lightReqs))
	}
}

func TestSpec21LeadRoutingExplicitLockPrecedenceAndHeterogeneousRound1(t *testing.T) {
	t.Run("explicit lead lock wins across Round 1 and Round 2 without auto switch", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		seedLeadRoutingRepo(t, f)
		f.WriteConfig(routingConfig("claude", "heavy-model-v1", "codex", "light-model-v1", `lead_reviewer:
  runner: qoder
  model: locked-model-v9
lenses:
  architecture:
    always: true
`))
		archFinding := "## architecture\n- [blocking] pkg/a/a.go:7-7 | Extra none | Evidence: pkg/a/a.go:7 extra function has no contract | Rule: - | Boundary: api\n"
		claude := newRoutingRunner(routingRound1Finding("correctness"), routingRound2FixedTemplate, map[string]string{"architecture": archFinding})
		codex := newRoutingRunner(routingRound1Finding("correctness"), routingRound2FixedTemplate, nil)
		qoder := newRoutingRunner(routingRound1Finding("correctness"), routingRound2FixedTemplate, nil)
		reg := newRoutingRunnerRegistry(map[string]*testutil.ScriptedRunner{"claude": claude, "codex": codex, "qoder": qoder})

		env := startLeadRoutingSession(t, f, reg)
		f.WriteFile("pkg/a/a.go", routingExtraWith(1))
		code, stdout, stderr := replyLeadRoutingSession(t, f, reg, env.SessionID, protocol.ReplyPayload{
			Responses: []protocol.FindingResponse{{FindingID: "F-001", Action: protocol.ReplyActionFix, Summary: "routine fix"}},
		})
		if code != protocol.ExitApproved {
			t.Fatalf("reply exit=%d want 0 stdout=%s stderr=%s", code, stdout, stderr)
		}
		if got := len(claude.RequestsForRole("lead_reviewer")); got != 0 {
			t.Fatalf("heavy runner claude got %d lead requests, want 0 under explicit lock", got)
		}
		if got := len(codex.RequestsForRole("lead_reviewer")); got != 0 {
			t.Fatalf("light runner codex got %d lead requests, want 0 under explicit lock", got)
		}
		leadReqs := qoder.RequestsForRole("lead_reviewer")
		if len(leadReqs) != 2 {
			t.Fatalf("explicit qoder lead calls = %d, want 2", len(leadReqs))
		}
		for i, req := range leadReqs {
			if req.Model != "locked-model-v9" {
				t.Errorf("explicit lead call %d model = %q, want locked-model-v9", i, req.Model)
			}
		}
		events := leadInvocationEvents(t, f)
		if len(events) != 2 {
			t.Fatalf("lead telemetry events = %d, want 2", len(events))
		}
		for i, ev := range events {
			if ev.Runner != "qoder" || ev.Model != "locked-model-v9" || ev.LeadTierReason != "explicit_lock" {
				t.Errorf("lead telemetry %d = runner:%q model:%q reason:%q, want qoder/locked-model-v9/explicit_lock", i, ev.Runner, ev.Model, ev.LeadTierReason)
			}
		}
	})

	t.Run("heterogeneous Round 1 heavy source candidate switches to models.heavy", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		seedLeadRoutingRepo(t, f)
		f.WriteConfig(routingConfig("claude", "heavy-model-v1", "codex", "light-model-v1", `lenses:
  architecture:
    always: true
`))
		archFinding := "## architecture\n- [blocking] pkg/a/a.go:7-7 | Extra none | Evidence: pkg/a/a.go:7 extra function has no contract | Rule: docs/adr/0001-base.md | Boundary: api\n"
		claude := newRoutingRunner("", "", map[string]string{"architecture": archFinding})
		codex := newRoutingRunner("", "", nil)
		reg := newRoutingRunnerRegistry(map[string]*testutil.ScriptedRunner{"claude": claude, "codex": codex})
		_ = startLeadRoutingSession(t, f, reg)
		leadReqs := claude.RequestsForRole("lead_reviewer")
		if len(leadReqs) != 1 || leadReqs[0].Model != "heavy-model-v1" {
			t.Fatalf("heavy runner lead requests = %+v, want 1 x heavy-model-v1", leadReqs)
		}
		if got := len(codex.RequestsForRole("lead_reviewer")); got != 0 {
			t.Fatalf("light runner lead requests = %d, want 0", got)
		}
		events := leadInvocationEvents(t, f)
		if len(events) != 1 || events[0].Runner != "claude" || events[0].Model != "heavy-model-v1" || events[0].LeadTierReason != "heavy_source_candidate" {
			t.Fatalf("lead telemetry = %+v, want claude/heavy-model-v1/heavy_source_candidate", events)
		}
	})

	t.Run("heterogeneous Round 1 custom tier heavy lens triggers heavy_source_candidate", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		seedLeadRoutingRepo(t, f)
		lensDir := filepath.Join(f.CRHome, "lenses")
		if err := os.MkdirAll(lensDir, 0o750); err != nil {
			t.Fatalf("mkdir lenses: %v", err)
		}
		if err := os.WriteFile(filepath.Join(lensDir, "custom_heavy.md"), []byte("---\nenabled: true\nalways: true\n---\n# Custom Heavy\nReview deeply.\n"), 0o600); err != nil {
			t.Fatalf("write custom_heavy lens: %v", err)
		}
		f.WriteConfig(routingConfig("claude", "heavy-model-v1", "codex", "light-model-v1", `lenses:
  custom_heavy:
    enabled: true
    always: true
    tier: heavy
`))
		customFinding := "## custom_heavy\n- [blocking] pkg/a/a.go:7-7 | Custom contract concern | Evidence: pkg/a/a.go:7 exported Extra lacks contract | Rule: - | Boundary: api\n"
		claude := newRoutingRunner("", "", map[string]string{"custom_heavy": customFinding})
		codex := newRoutingRunner("", "", nil)
		reg := newRoutingRunnerRegistry(map[string]*testutil.ScriptedRunner{"claude": claude, "codex": codex})
		_ = startLeadRoutingSession(t, f, reg)
		leadReqs := claude.RequestsForRole("lead_reviewer")
		if len(leadReqs) != 1 || leadReqs[0].Model != "heavy-model-v1" {
			t.Fatalf("heavy runner lead requests = %+v, want 1 x heavy-model-v1", leadReqs)
		}
		events := leadInvocationEvents(t, f)
		if len(events) != 1 || events[0].LeadTierReason != "heavy_source_candidate" {
			t.Fatalf("lead telemetry reason = %+v, want heavy_source_candidate", events)
		}
	})

	t.Run("cross-lens polarity conflict forces models.heavy", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		seedLeadRoutingRepo(t, f)
		f.WriteConfig(routingConfig("claude", "heavy-model-v1", "codex", "light-model-v1", ""))
		specFinding := "## spec\n- [blocking] pkg/a/a.go:7-7 | Keep public contract | Evidence: Spec requires preserving the public API contract | Rule: docs/specs/01-demo/spec.md | Boundary: api\n"
		simplifyFinding := "## simplification\n- [advisory] pkg/a/a.go:7-7 | Remove redundant wrapper | Evidence: Simplify wrapper and delete redundant helper | Rule: - | Boundary: -\n"
		claude := newRoutingRunner("", "", nil)
		codex := newRoutingRunner("", "", map[string]string{"spec": specFinding, "simplification": simplifyFinding})
		reg := newRoutingRunnerRegistry(map[string]*testutil.ScriptedRunner{"claude": claude, "codex": codex})
		_ = startLeadRoutingSession(t, f, reg, "--spec", "docs/specs/01-demo/spec.md")
		leadReqs := claude.RequestsForRole("lead_reviewer")
		if len(leadReqs) != 1 || leadReqs[0].Model != "heavy-model-v1" {
			t.Fatalf("heavy runner lead requests = %+v, want 1 x heavy-model-v1", leadReqs)
		}
		if got := len(codex.RequestsForRole("lead_reviewer")); got != 0 {
			t.Fatalf("light runner lead requests = %d, want 0", got)
		}
		events := leadInvocationEvents(t, f)
		if len(events) != 1 || events[0].LeadTierReason != "cross_lens_conflict" {
			t.Fatalf("lead telemetry = %+v, want cross_lens_conflict", events)
		}
	})

	t.Run("modified T0 design doc immunity forces models.heavy", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		seedLeadRoutingRepo(t, f)
		f.WriteFile("docs/specs/01-demo/spec.md", []byte("# Demo Spec\n\n## Requirement\nReturn 2 with new clause.\n"))
		f.WriteConfig(routingConfig("claude", "heavy-model-v1", "codex", "light-model-v1", ""))
		standardsFinding := "## standards\n- [blocking] docs/specs/01-demo/spec.md:3-3 | Spec clause drift | Evidence: docs/specs/01-demo/spec.md:3 conflicts with implementation | Rule: CODING_STANDARDS.md | Boundary: doc\n"
		claude := newRoutingRunner("", "", nil)
		codex := newRoutingRunner("", "", map[string]string{"standards": standardsFinding})
		reg := newRoutingRunnerRegistry(map[string]*testutil.ScriptedRunner{"claude": claude, "codex": codex})
		_ = startLeadRoutingSession(t, f, reg)
		leadReqs := claude.RequestsForRole("lead_reviewer")
		if len(leadReqs) != 1 || leadReqs[0].Model != "heavy-model-v1" {
			t.Fatalf("heavy runner lead requests = %+v, want 1 x heavy-model-v1", leadReqs)
		}
		events := leadInvocationEvents(t, f)
		if len(events) != 1 || events[0].LeadTierReason != "authority_or_immunity" {
			t.Fatalf("lead telemetry = %+v, want authority_or_immunity", events)
		}
	})

	t.Run("active path-scoped precedent immunity forces models.heavy", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		seedLeadRoutingRepo(t, f)
		f.WritePrecedent(testPrecedent("pkg-rule", "pkg/a/**", "pkg/a must keep Alpha stable."))
		f.WriteConfig(routingConfig("claude", "heavy-model-v1", "codex", "light-model-v1", ""))
		correctnessFinding := "## correctness\n- [blocking] pkg/a/a.go:7-7 | Extra return check | Evidence: pkg/a/a.go:7 Extra returns a constant | Rule: - | Boundary: pkg\n"
		claude := newRoutingRunner("", "", nil)
		codex := newRoutingRunner("", "", map[string]string{"correctness": correctnessFinding})
		reg := newRoutingRunnerRegistry(map[string]*testutil.ScriptedRunner{"claude": claude, "codex": codex})
		_ = startLeadRoutingSession(t, f, reg)
		leadReqs := claude.RequestsForRole("lead_reviewer")
		if len(leadReqs) != 1 || leadReqs[0].Model != "heavy-model-v1" {
			t.Fatalf("heavy runner lead requests = %+v, want 1 x heavy-model-v1", leadReqs)
		}
		events := leadInvocationEvents(t, f)
		if len(events) != 1 || events[0].LeadTierReason != "authority_or_immunity" {
			t.Fatalf("lead telemetry = %+v, want authority_or_immunity", events)
		}
	})

	t.Run("pure light cluster stays on models.heavy while calibrated switch is false", func(t *testing.T) {
		f := testutil.NewRepoFixture(t)
		seedLeadRoutingRepo(t, f)
		f.WriteConfig(routingConfig("claude", "heavy-model-v1", "codex", "light-model-v1", ""))
		correctnessFinding := "## correctness\n- [blocking] pkg/a/a.go:7-7 | Extra return check | Evidence: pkg/a/a.go:7 Extra returns a constant | Rule: - | Boundary: pkg\n"
		claude := newRoutingRunner("", "", nil)
		codex := newRoutingRunner("", "", map[string]string{"correctness": correctnessFinding})
		reg := newRoutingRunnerRegistry(map[string]*testutil.ScriptedRunner{"claude": claude, "codex": codex})
		_ = startLeadRoutingSession(t, f, reg)
		leadReqs := claude.RequestsForRole("lead_reviewer")
		if len(leadReqs) != 1 || leadReqs[0].Model != "heavy-model-v1" {
			t.Fatalf("heavy runner lead requests = %+v, want 1 x heavy-model-v1", leadReqs)
		}
		if got := len(codex.RequestsForRole("lead_reviewer")); got != 0 {
			t.Fatalf("light runner lead requests = %d, want 0", got)
		}
		events := leadInvocationEvents(t, f)
		if len(events) != 1 || events[0].Runner != "claude" || events[0].Model != "heavy-model-v1" || events[0].LeadTierReason != "pure_light_cluster" {
			t.Fatalf("lead telemetry = %+v, want claude/heavy-model-v1/pure_light_cluster", events)
		}
	})
}

func TestSpec21LeadRoutingRound2HeavyTriggers(t *testing.T) {
	tests := []struct {
		name           string
		round1Lenses   []string
		configExtra    string
		startArgs      []string
		round2Response protocol.ReplyPayload
		round1JSON     string
		round2JSON     string
		runExecVerify  bool
		mutate         func(t *testing.T, f *testutil.RepoFixture)
		wantReason     string
		wantSpecRerun  bool
	}{
		{
			name:           "is_final_check",
			round1Lenses:   []string{"correctness"},
			configExtra:    "session:\n  heavy_rewrite_ratio: 0.001\n",
			runExecVerify:  true,
			round2Response: protocol.ReplyPayload{Responses: []protocol.FindingResponse{{FindingID: "F-001", Action: protocol.ReplyActionFix, Summary: "fix"}}},
			mutate: func(_ *testing.T, f *testutil.RepoFixture) {
				f.WriteFile("pkg/a/a.go", routingExtraWith(1))
			},
			wantReason: "is_final_check",
		},
		{
			name:         "rebuttal",
			round1Lenses: []string{"correctness"},
			round2Response: protocol.ReplyPayload{Responses: []protocol.FindingResponse{{
				FindingID: "F-001", Action: protocol.ReplyActionRebut, Summary: "matches design",
				EvidenceRefs: []string{"docs/adr/0001-base.md:1"},
			}}},
			round2JSON: `{"finding_updates":[{"finding_id":"F-001","next_status":"rebuttal_accepted","reviewer_note":"accepted"}],"delta_new_findings":[],"suppressed_by_precedent":[]}`,
			mutate:     func(_ *testing.T, _ *testutil.RepoFixture) {},
			wantReason: "rebuttal",
		},
		{
			name:           "open heavy-source blocking finding",
			round1Lenses:   []string{"architecture"},
			round2Response: protocol.ReplyPayload{Responses: []protocol.FindingResponse{{FindingID: "F-001", Action: protocol.ReplyActionFix, Summary: "fix arch"}}},
			mutate: func(_ *testing.T, f *testutil.RepoFixture) {
				f.WriteFile("pkg/a/a.go", routingExtraWith(1))
			},
			wantReason: "heavy_source_finding",
		},
		{
			name:          "empirical sandbox hard failure",
			round1Lenses:  []string{"correctness"},
			runExecVerify: true,
			round1JSON:    routingRound1VerificationFinding("correctness"),
			round2Response: protocol.ReplyPayload{Responses: []protocol.FindingResponse{{
				FindingID: "F-001", Action: protocol.ReplyActionFix, Summary: "fix",
				Verification: &protocol.VerificationEvidence{Command: "go test ./pkg/a", OutputSummary: "PASS"},
			}}},
			mutate: func(_ *testing.T, f *testutil.RepoFixture) {
				f.WriteFile("pkg/a/a_test.go", []byte("package a\n\nimport \"testing\"\n\nfunc TestAlpha(t *testing.T) {\n\tt.Fatal(\"boom\")\n}\n"))
			},
			wantReason: "empirical_test_failed",
		},
		{
			name:           "delta touches Tier 0 doc",
			round1Lenses:   []string{"correctness"},
			startArgs:      []string{"--spec", "docs/specs/01-demo/spec.md"},
			round2Response: protocol.ReplyPayload{Responses: []protocol.FindingResponse{{FindingID: "F-001", Action: protocol.ReplyActionFix, Summary: "fix"}}},
			mutate: func(_ *testing.T, f *testutil.RepoFixture) {
				f.WriteFile("docs/test-plan.md", []byte("# Test Plan\n\nUpdated smoke checks.\n"))
			},
			wantReason: "tier0_delta",
		},
		{
			name:           "dirty Spec rerun protection",
			round1Lenses:   []string{"correctness"},
			startArgs:      []string{"--spec", "docs/specs/01-demo/spec.md"},
			round2Response: protocol.ReplyPayload{Responses: []protocol.FindingResponse{{FindingID: "F-001", Action: protocol.ReplyActionFix, Summary: "fix"}}},
			mutate: func(_ *testing.T, f *testutil.RepoFixture) {
				f.WriteFile("docs/specs/01-demo/spec.md", []byte("# Demo Spec\n\n## Requirement\nReturn 1 with stricter bounds.\n"))
			},
			wantReason:    "tier0_delta",
			wantSpecRerun: true,
		},
		{
			name:           "delta architecture signals",
			round1Lenses:   []string{"correctness"},
			round2Response: protocol.ReplyPayload{Responses: []protocol.FindingResponse{{FindingID: "F-001", Action: protocol.ReplyActionFix, Summary: "fix"}}},
			mutate: func(_ *testing.T, f *testutil.RepoFixture) {
				f.WriteFile("pkg/beta/beta.go", []byte("package beta\n\ntype Runner interface { Run() int }\n\nfunc Sum(a, b int) int { return a + b }\n"))
			},
			wantReason: "architecture_signals",
		},
		{
			name:           "delta deletes test declarations",
			round1Lenses:   []string{"correctness"},
			round2Response: protocol.ReplyPayload{Responses: []protocol.FindingResponse{{FindingID: "F-001", Action: protocol.ReplyActionFix, Summary: "fix"}}},
			mutate: func(_ *testing.T, f *testutil.RepoFixture) {
				f.WriteFile("pkg/a/a_test.go", []byte("package a\n"))
			},
			wantReason: "test_deletions",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if os.Getenv("CR_VERIFY_SANDBOX") == "1" && tc.name == "empirical sandbox hard failure" {
				t.Skip("requires real OS sandbox execution; cannot run nested inside cr verification sandbox")
			}
			f := testutil.NewRepoFixture(t)
			seedLeadRoutingRepo(t, f)
			f.WriteConfig(routingConfig("claude", "heavy-model-v1", "codex", "light-model-v1", tc.configExtra))
			round2JSON := tc.round2JSON
			if round2JSON == "" {
				round2JSON = routingRound2FixedTemplate
			}
			round1JSON := tc.round1JSON
			if round1JSON == "" {
				round1JSON = routingRound1Finding(tc.round1Lenses...)
			}
			claude := newRoutingRunner(round1JSON, round2JSON, nil)
			codex := newRoutingRunner(round1JSON, round2JSON, nil)
			reg := newRoutingRunnerRegistry(map[string]*testutil.ScriptedRunner{"claude": claude, "codex": codex})

			var env protocol.SessionEnvelope
			if tc.runExecVerify {
				env = startLeadRoutingSessionWithExecVerify(t, f, reg, tc.startArgs...)
			} else {
				env = startLeadRoutingSession(t, f, reg, tc.startArgs...)
			}
			if tc.mutate != nil {
				tc.mutate(t, f)
			}
			_, stdout, stderr := replyLeadRoutingSession(t, f, reg, env.SessionID, tc.round2Response)
			leadReqs := claude.RequestsForRole("lead_reviewer")
			codexReqs := codex.RequestsForRole("lead_reviewer")
			if tc.wantReason == "is_final_check" {
				assertFinalCheckRoutingCalls(t, leadReqs, codexReqs, stdout, stderr)
			} else {
				assertHeavyRound2RoutingCalls(t, leadReqs, codexReqs, stdout, stderr)
			}
			if tc.wantSpecRerun {
				if got := len(codex.RequestsForRole("spec")); got != 2 {
					t.Fatalf("spec rerun calls = %d, want 2 (round1 + round2 dirty spec)", got)
				}
			}
			events := leadInvocationEvents(t, f)
			if len(events) < 2 {
				t.Fatalf("lead telemetry events = %d, want >= 2", len(events))
			}
			last := events[len(events)-1]
			if last.Runner != "claude" || last.Model != "heavy-model-v1" || last.LeadTierReason != tc.wantReason {
				t.Fatalf("last lead telemetry = runner:%q model:%q reason:%q, want claude/heavy-model-v1/%s", last.Runner, last.Model, last.LeadTierReason, tc.wantReason)
			}
		})
	}
}

func TestSpec21LeadRoutingRoutineFixDowngradesAcrossRunners(t *testing.T) {
	cases := []struct {
		name       string
		heavy      string
		heavyModel string
		light      string
		lightModel string
	}{
		{name: "agy to agy", heavy: "agy", heavyModel: "heavy-agy-v1", light: "agy", lightModel: "light-agy-v1"},
		{name: "claude to claude", heavy: "claude", heavyModel: "heavy-claude-v1", light: "claude", lightModel: "light-claude-v1"},
		{name: "codex to codex", heavy: "codex", heavyModel: "heavy-codex-v1", light: "codex", lightModel: "light-codex-v1"},
		{name: "qoder to qoder", heavy: "qoder", heavyModel: "heavy-qoder-v1", light: "qoder", lightModel: "light-qoder-v1"},
		{name: "heterogeneous claude heavy to codex light", heavy: "claude", heavyModel: "heavy-claude-v1", light: "codex", lightModel: "light-codex-v1"},
		{name: "heterogeneous codex heavy to agy light", heavy: "codex", heavyModel: "heavy-codex-v1", light: "agy", lightModel: "light-agy-v1"},
		{name: "heterogeneous qoder heavy to claude light", heavy: "qoder", heavyModel: "heavy-qoder-v1", light: "claude", lightModel: "light-claude-v1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := testutil.NewRepoFixture(t)
			seedLeadRoutingRepo(t, f)
			f.WriteConfig(routingConfig(tc.heavy, tc.heavyModel, tc.light, tc.lightModel, ""))
			var heavyRunner, lightRunner *testutil.ScriptedRunner
			runners := map[string]*testutil.ScriptedRunner{}
			if config.CanonicalRunnerName(tc.heavy) == config.CanonicalRunnerName(tc.light) {
				shared := newRoutingRunner(routingRound1Finding("correctness"), routingRound2FixedTemplate, nil)
				heavyRunner, lightRunner = shared, shared
				runners[config.CanonicalRunnerName(tc.heavy)] = shared
			} else {
				heavyRunner = newRoutingRunner(routingRound1Finding("correctness"), routingRound2FixedTemplate, nil)
				lightRunner = newRoutingRunner(routingRound1Finding("correctness"), routingRound2FixedTemplate, nil)
				runners[config.CanonicalRunnerName(tc.heavy)] = heavyRunner
				runners[config.CanonicalRunnerName(tc.light)] = lightRunner
			}
			reg := newRoutingRunnerRegistry(runners)

			env := startLeadRoutingSession(t, f, reg)
			f.WriteFile("pkg/a/a.go", routingExtraWith(2))
			code, stdout, stderr := replyLeadRoutingSession(t, f, reg, env.SessionID, protocol.ReplyPayload{
				Responses: []protocol.FindingResponse{{FindingID: "F-001", Action: protocol.ReplyActionFix, Summary: "routine fix"}},
			})
			if code != protocol.ExitApproved {
				t.Fatalf("reply exit=%d want 0 stdout=%s stderr=%s", code, stdout, stderr)
			}

			events := leadInvocationEvents(t, f)
			if len(events) != 2 {
				t.Fatalf("lead telemetry events = %d, want 2: %+v", len(events), events)
			}
			round1 := events[0]
			if round1.Runner != tc.heavy || round1.Model != tc.heavyModel || round1.LeadTierReason != "pure_light_cluster" {
				t.Errorf("round1 telemetry = runner:%q model:%q reason:%q, want %s/%s/pure_light_cluster", round1.Runner, round1.Model, round1.LeadTierReason, tc.heavy, tc.heavyModel)
			}
			round2 := events[1]
			if round2.Runner != tc.light || round2.Model != tc.lightModel || round2.LeadTierReason != "routine_fix_verification" {
				t.Errorf("round2 telemetry = runner:%q model:%q reason:%q, want %s/%s/routine_fix_verification", round2.Runner, round2.Model, round2.LeadTierReason, tc.light, tc.lightModel)
			}

			heavyReqs := heavyRunner.RequestsForRole("lead_reviewer")
			lightReqs := lightRunner.RequestsForRole("lead_reviewer")
			if config.CanonicalRunnerName(tc.heavy) == config.CanonicalRunnerName(tc.light) {
				if len(heavyReqs) != 2 {
					t.Fatalf("same-runner lead requests = %d, want 2: %+v", len(heavyReqs), heavyReqs)
				}
				if heavyReqs[0].Model != tc.heavyModel || heavyReqs[1].Model != tc.lightModel {
					t.Fatalf("same-runner lead models = [%q, %q], want [%q, %q]", heavyReqs[0].Model, heavyReqs[1].Model, tc.heavyModel, tc.lightModel)
				}
				return
			}
			if len(heavyReqs) != 1 || heavyReqs[0].Model != tc.heavyModel {
				t.Errorf("heavy runner lead requests = %+v, want 1 x %s", heavyReqs, tc.heavyModel)
			}
			if len(lightReqs) != 1 || lightReqs[0].Model != tc.lightModel {
				t.Errorf("light runner lead requests = %+v, want 1 x %s", lightReqs, tc.lightModel)
			}
		})
	}
}
