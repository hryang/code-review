package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/hryang/code-review/internal/diffpack"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/replay"
	"github.com/hryang/code-review/internal/session"
	"github.com/hryang/code-review/internal/telemetry"
	"github.com/hryang/code-review/internal/testutil"
)

func runTicket04CLI(
	t *testing.T,
	f *testutil.RepoFixture,
	runner protocol.Runner,
	args ...string,
) (code int, stdout, stderr string) {
	t.Helper()
	var outBuf, errBuf bytes.Buffer
	code = Execute(t.Context(), args, nil, &outBuf, &errBuf, Dependencies{
		WorkDir:       f.RepoDir,
		HomeDir:       f.HomeDir,
		CRHome:        f.CRHome,
		RunnerFactory: func(string) (protocol.Runner, error) { return runner, nil },
	})
	return code, outBuf.String(), errBuf.String()
}

func ticket04Filler(n int) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, "// r1 filler line %03d\n", i)
	}
	return b.String()
}

func ticket04LensRunnerWithLead(sr *testutil.ScriptedRunner, leadFn testutil.ScriptedFunc) {
	for _, role := range []string{"spec", "standards", "architecture", "correctness", "simplification", "security", "verification"} {
		sr.OnRole(role, testutil.ScriptedResponse{Result: protocol.RunResult{
			Output: "## " + role + "\nNo issues found.\n",
			Tokens: protocol.TokenUsage{InputTokens: 10, OutputTokens: 2},
		}})
	}
	sr.OnRoleFunc("lead_reviewer", leadFn)
}

func ticket04PromptLine(prompt, prefix string) string {
	for line := range strings.SplitSeq(prompt, "\n") {
		if trimmed, ok := strings.CutPrefix(line, prefix); ok {
			return strings.TrimSpace(trimmed)
		}
	}
	return ""
}

func ticket04BatchIDs(prompt string) []string {
	raw := ticket04PromptLine(prompt, "batch_finding_ids:")
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func ticket04BlockSpan(prompt, tag string) int {
	start := strings.Index(prompt, "<"+tag)
	closeTag := "</" + tag + ">"
	endRel := -1
	if start >= 0 {
		endRel = strings.Index(prompt[start:], closeTag)
	}
	if start < 0 || endRel < 0 {
		return 0
	}
	return endRel + len(closeTag)
}

func TestSpec22Ticket04MultiBatchOneXEmitPerBatchRouteMergeTelemetryAndLedgerIsolation(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("go.mod", []byte("module example.com/t04multi\n\ngo 1.24\n"))
	f.WriteFile("CODING_STANDARDS.md", []byte("# Standards\n\nKeep state atomic.\n"))
	findings := make([]map[string]any, 0, 16)
	for i := 1; i <= 16; i++ {
		path := fmt.Sprintf("pkg/a/f%02d.go", i)
		f.WriteFile(path, []byte(fmt.Sprintf("package a\n\nfunc Fn%02d() int {\n\treturn 1\n}\n", i)))
		lens := "correctness"
		if i == 16 {
			lens = "architecture"
		}
		findings = append(findings, map[string]any{
			"lenses": []string{lens}, "severity": "blocking", "file": path, "start_line": 4, "end_line": 4,
			"title": fmt.Sprintf("Fn%02d wrong value", i), "summary": "wrong", "evidence": path + ":4",
			"rule_or_spec_ref": "", "requires_verification": false, "verification_level": "none",
		})
	}
	f.CommitAll("seed multi batch base")
	for i := 1; i <= 16; i++ {
		path := fmt.Sprintf("pkg/a/f%02d.go", i)
		f.WriteFile(path, []byte(fmt.Sprintf("package a\n\nfunc Fn%02d() int {\n\treturn 2\n}\n%s", i, ticket04Filler(30))))
	}
	f.WriteConfig("session:\n  heavy_rewrite_ratio: 1.0\nmodels:\n  heavy:\n    runner: claude\n    model: heavy-t04\n  light:\n    runner: codex\n    model: light-t04\n")

	round1JSON, err := json.Marshal(map[string]any{"new_findings": findings, "suppressed_by_precedent": []any{}})
	if err != nil {
		t.Fatalf("marshal round1 lead JSON: %v", err)
	}
	var replyPrompts []string
	sr := testutil.NewScriptedRunner()
	ticket04LensRunnerWithLead(sr, func(_ context.Context, req protocol.RunRequest, callIndex int) (protocol.RunResult, error) {
		if callIndex == 0 {
			return protocol.RunResult{JSON: round1JSON, Tokens: protocol.TokenUsage{InputTokens: 300, OutputTokens: 30}}, nil
		}
		replyPrompts = append(replyPrompts, req.Prompt)
		ids := ticket04BatchIDs(req.Prompt)
		updates := make([]map[string]any, 0, len(ids))
		for _, id := range ids {
			status := "fixed"
			if id == "F-016" {
				status = "rebuttal_accepted"
			}
			updates = append(updates, map[string]any{
				"finding_id": id, "next_status": status, "reviewer_note": "verified " + id,
			})
		}
		delta := make([]map[string]any, 0, 12)
		for i := 1; i <= 12; i++ {
			delta = append(delta, map[string]any{
				"lenses": []string{"standards"}, "severity": "advisory",
				"file": fmt.Sprintf("pkg/a/f%02d.go", i), "start_line": 4, "end_line": 4,
				"title": fmt.Sprintf("Batch advisory A%02d", i), "summary": "adv", "evidence": fmt.Sprintf("pkg/a/f%02d.go:4", i),
				"rule_or_spec_ref": "", "requires_verification": false, "verification_level": "none",
				"is_downstream_breakage": false,
			})
		}
		raw, marshalErr := json.Marshal(map[string]any{
			"finding_updates": updates, "delta_new_findings": delta, "suppressed_by_precedent": []any{},
		})
		if marshalErr != nil {
			return protocol.RunResult{}, marshalErr
		}
		return protocol.RunResult{JSON: raw, Tokens: protocol.TokenUsage{InputTokens: int64(100 + callIndex), OutputTokens: int64(10 + callIndex)}}, nil
	})

	code, stdout, stderr := runTicket04CLI(t, f, sr, "start", "--no-exec-verify", "--json")
	if code != protocol.ExitChangesRequested {
		t.Fatalf("start exit=%d want 10 stdout=%s stderr=%s", code, stdout, stderr)
	}
	var startEnv protocol.SessionEnvelope
	if unmarshalErr := json.Unmarshal([]byte(stdout), &startEnv); unmarshalErr != nil {
		t.Fatalf("unmarshal start envelope: %v", unmarshalErr)
	}
	if len(startEnv.Findings) != 16 {
		t.Fatalf("start findings = %d, want 16", len(startEnv.Findings))
	}

	for i := 1; i <= 16; i++ {
		path := fmt.Sprintf("pkg/a/f%02d.go", i)
		content := fmt.Sprintf("package a\n\nfunc Fn%02d() int {\n\t// MULTI_BATCH_FIX_MARKER_%03d\n\treturn 3\n}\n%s", i, i, ticket04Filler(30))
		f.WriteFile(path, []byte(content))
	}
	responses := make([]protocol.FindingResponse, 0, 16)
	for i := 1; i <= 16; i++ {
		id := fmt.Sprintf("F-%03d", i)
		if i == 16 {
			responses = append(responses, protocol.FindingResponse{FindingID: id, Action: protocol.ReplyActionRebut, Summary: "rebut " + id, EvidenceRefs: []string{"pkg/a/f16.go:4"}})
			continue
		}
		responses = append(responses, fixedFix(id))
	}
	payloadPath := replyPayloadFile(t, protocol.ReplyPayload{Responses: responses})
	workspaceBefore := f.SnapshotRealGitState()
	code, stdout, stderr = runTicket04CLI(t, f, sr, "reply", startEnv.SessionID, "--input", payloadPath, "--json")
	if code != protocol.ExitApproved {
		t.Fatalf("reply exit=%d want 0 stdout=%s stderr=%s", code, stdout, stderr)
	}
	f.AssertWorkspaceUntouched(workspaceBefore)
	f.AssertGitIndexAndHeadUntouched(workspaceBefore)

	leadReqs := sr.RequestsForRole("lead_reviewer")
	if len(leadReqs) != 3 {
		t.Fatalf("lead requests = %d, want 3 (round1 + 2 multi-batch round2)", len(leadReqs))
	}
	r2a, r2b := leadReqs[1], leadReqs[2]
	if !r2a.DisableTools || r2a.MaxTurns != 0 || !r2b.DisableTools || r2b.MaxTurns != 0 {
		t.Fatalf("normal multi-batch requests must be zero-tool: a=%+v b=%+v", r2a, r2b)
	}
	if r2a.Model != "light-t04" || r2a.Effort != protocol.ReasoningEffortMedium {
		t.Errorf("batch1 route/effort = %q/%q, want light-t04/medium", r2a.Model, r2a.Effort)
	}
	if r2b.Model != "heavy-t04" || r2b.Effort != protocol.ReasoningEffortHigh {
		t.Errorf("batch2 route/effort = %q/%q, want heavy-t04/high", r2b.Model, r2b.Effort)
	}
	idsA, idsB := ticket04BatchIDs(r2a.Prompt), ticket04BatchIDs(r2b.Prompt)
	if len(idsA) != 15 || len(idsB) != 1 || idsB[0] != "F-016" {
		t.Fatalf("batch split idsA=%v idsB=%v, want 15 + [F-016]", idsA, idsB)
	}
	seenIDs := make(map[string]bool)
	for _, set := range [][]string{idsA, idsB} {
		for _, id := range set {
			if seenIDs[id] {
				t.Errorf("finding %s appears in disjoint batches more than once", id)
			}
			seenIDs[id] = true
		}
	}
	if len(seenIDs) != 16 {
		t.Fatalf("batch finding union = %d, want 16", len(seenIDs))
	}
	for idx, req := range []protocol.RunRequest{r2a, r2b} {
		if eff := diffpack.EffectivePromptBytes(req.Prompt); eff > 64*1024 {
			t.Errorf("round2 batch %d prompt eff=%d > 64 KiB", idx+1, eff)
		}
		if !strings.Contains(req.Prompt, "<shared_evidence>") || !strings.Contains(req.Prompt, "<verification_packets>") || !strings.Contains(req.Prompt, "<findings_ledger>") {
			t.Errorf("round2 batch %d missing top-level sibling blocks", idx+1)
		}
		if strings.Index(req.Prompt, "<findings_ledger>") > strings.Index(req.Prompt, "<shared_evidence>") ||
			strings.Index(req.Prompt, "<shared_evidence>") > strings.Index(req.Prompt, "<verification_packets>") {
			t.Errorf("round2 batch %d block order is not ledger < shared_evidence < packets", idx+1)
		}
		for _, id := range ticket04BatchIDs(req.Prompt) {
			marker := "MULTI_BATCH_FIX_MARKER_" + strings.TrimPrefix(id, "F-")
			if got := strings.Count(req.Prompt, marker); got != 1 {
				t.Errorf("batch %d marker %q count=%d, want 1", idx+1, marker, got)
			}
		}
	}
	for i := 1; i <= 15; i++ {
		if strings.Count(r2b.Prompt, fmt.Sprintf("MULTI_BATCH_FIX_MARKER_%03d", i)) != 0 {
			t.Errorf("batch2 leaked batch1 hunk marker %02d", i)
		}
	}
	if strings.Count(r2a.Prompt, "MULTI_BATCH_FIX_MARKER_16") != 0 {
		t.Errorf("batch1 leaked batch2 hunk marker")
	}
	if strings.Count(r2a.Prompt, "pkg/a/f01.go:4") == 0 || !strings.Contains(r2a.Prompt, "delta_refs=\"d_1@pkg/a/f01.go:") {
		t.Errorf("batch1 missing readable delta_refs foreign keys:\n%s", r2a.Prompt)
	}

	// Advisory findings emitted by both batches are deduplicated before cap/trim.
	state, err := session.Load(f.OpenRepoRoot(), startEnv.SessionID)
	if err != nil {
		t.Fatalf("load session: %v", err)
	}
	advisories := make(map[string]int)
	for i := range state.Findings {
		finding := &state.Findings[i]
		if finding.Severity == protocol.SeverityAdvisory {
			advisories[finding.Title]++
		}
	}
	if len(advisories) != 10 {
		t.Fatalf("deduped advisory count = %d, want 10: %v", len(advisories), advisories)
	}
	for i := 1; i <= 10; i++ {
		title := fmt.Sprintf("Batch advisory A%02d", i)
		if advisories[title] != 1 {
			t.Errorf("advisory %q count=%d, want 1", title, advisories[title])
		}
	}
	for _, forbidden := range []string{"Batch advisory A11", "Batch advisory A12"} {
		if advisories[forbidden] != 0 {
			t.Errorf("advisory %q should be capped after dedupe", forbidden)
		}
	}
	for i := range state.Findings {
		finding := &state.Findings[i]
		if finding.Severity == protocol.SeverityBlocking && finding.Status.IsClosed() != true {
			t.Errorf("blocking finding %s status=%s not closed", finding.ID, finding.Status)
		}
	}

	events := readTelemetryEvents(t, f)
	var lead2Events []telemetry.RunnerInvocationPayload
	var sumIn, sumOut int64
	for i := range events {
		ev := &events[i]
		if ev.EventType != telemetry.EventTypeRunnerInvocation || ev.SessionID != startEnv.SessionID || ev.RunnerInvocation == nil {
			continue
		}
		p := ev.RunnerInvocation
		if p.InputTokens != nil {
			sumIn += *p.InputTokens
		}
		if p.OutputTokens != nil {
			sumOut += *p.OutputTokens
		}
		if p.Role == "lead_reviewer" && ev.Round == 2 {
			lead2Events = append(lead2Events, *p)
		}
	}
	if len(lead2Events) != 2 {
		t.Fatalf("round2 lead telemetry events = %d, want 2 (per-batch)", len(lead2Events))
	}
	if lead2Events[0].Model != "light-t04" || lead2Events[1].Model != "heavy-t04" {
		t.Errorf("per-batch telemetry models = %q,%q, want light-t04,heavy-t04", lead2Events[0].Model, lead2Events[1].Model)
	}
	for idx, ev := range lead2Events {
		if ev.PromptLedgerBytes == nil || ev.PromptSharedEvidenceBytes == nil || ev.PromptVerificationPacketsBytes == nil {
			t.Fatalf("batch %d missing isolated prompt block telemetry: %+v", idx+1, ev)
		}
		prompt := replyPrompts[idx]
		wantLedger := ticket04BlockSpan(prompt, "findings_ledger")
		wantShared := ticket04BlockSpan(prompt, "shared_evidence")
		wantPackets := ticket04BlockSpan(prompt, "verification_packets")
		if *ev.PromptLedgerBytes != wantLedger || *ev.PromptSharedEvidenceBytes != wantShared || *ev.PromptVerificationPacketsBytes != wantPackets {
			t.Errorf("batch %d prompt block telemetry ledger=%d/%d shared=%d/%d packets=%d/%d",
				idx+1, *ev.PromptLedgerBytes, wantLedger, *ev.PromptSharedEvidenceBytes, wantShared,
				*ev.PromptVerificationPacketsBytes, wantPackets)
		}
		if *ev.PromptLedgerBytes >= len(prompt) || *ev.PromptLedgerBytes == *ev.PromptSharedEvidenceBytes+*ev.PromptVerificationPacketsBytes {
			t.Errorf("batch %d prompt_ledger_bytes looks polluted: %+v", idx+1, ev)
		}
	}

	outcomes := readTelemetryOutcomes(t, f)
	if len(outcomes) != 1 {
		t.Fatalf("outcomes = %d, want 1", len(outcomes))
	}
	if outcomes[0].TotalInputTokens != sumIn || outcomes[0].TotalOutputTokens != sumOut {
		t.Fatalf("outcome tokens (%d,%d) != events sum (%d,%d)", outcomes[0].TotalInputTokens, outcomes[0].TotalOutputTokens, sumIn, sumOut)
	}
	if state.CumulativeInputTokens != sumIn || state.CumulativeOutputTokens != sumOut {
		t.Fatalf("state cumulative tokens (%d,%d) != events sum (%d,%d)",
			state.CumulativeInputTokens, state.CumulativeOutputTokens, sumIn, sumOut)
	}
}

func TestSpec22Ticket04GiantFindingOverflowBatchCLISeam(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("go.mod", []byte("module example.com/t04giant\n\ngo 1.24\n"))
	f.WriteFile("pkg/g/giant.go", []byte("package g\n\nfunc Giant() int {\n\treturn 1\n}\n"))
	f.WriteFile("pkg/small/small.go", []byte("package small\n\nfunc Small() int {\n\treturn 1\n}\n"))
	f.CommitAll("seed giant repo")
	f.WriteFile("pkg/g/giant.go", []byte("package g\n\nfunc Giant() int {\n\treturn 2\n}\n"+ticket04Filler(3000)))
	f.WriteFile("pkg/small/small.go", []byte("package small\n\nfunc Small() int {\n\treturn 2\n}\n"+ticket04Filler(30)))
	f.WriteConfig("session:\n  heavy_rewrite_ratio: 1.0\nmodels:\n  heavy:\n    runner: claude\n    model: heavy-t04\n  light:\n    runner: codex\n    model: light-t04\n")

	round1JSON := []byte(`{"new_findings":[
		{"lenses":["correctness"],"severity":"blocking","file":"pkg/g/giant.go","start_line":4,"end_line":4,"title":"GiantBug wrong value","summary":"giant","evidence":"pkg/g/giant.go:4","rule_or_spec_ref":"","requires_verification":false,"verification_level":"none"},
		{"lenses":["correctness"],"severity":"blocking","file":"pkg/small/small.go","start_line":4,"end_line":4,"title":"SmallBug wrong value","summary":"small","evidence":"pkg/small/small.go:4","rule_or_spec_ref":"","requires_verification":false,"verification_level":"none"}
	],"suppressed_by_precedent":[]}`)
	var replyPrompts []string
	sr := testutil.NewScriptedRunner()
	ticket04LensRunnerWithLead(sr, func(_ context.Context, req protocol.RunRequest, callIndex int) (protocol.RunResult, error) {
		if callIndex == 0 {
			return protocol.RunResult{JSON: round1JSON}, nil
		}
		replyPrompts = append(replyPrompts, req.Prompt)
		ids := ticket04BatchIDs(req.Prompt)
		updates := make([]map[string]any, 0, len(ids))
		for _, id := range ids {
			updates = append(updates, map[string]any{"finding_id": id, "next_status": "fixed", "reviewer_note": "ok"})
		}
		raw, _ := json.Marshal(map[string]any{"finding_updates": updates, "delta_new_findings": []any{}, "suppressed_by_precedent": []any{}})
		return protocol.RunResult{JSON: raw}, nil
	})
	code, stdout, stderr := runTicket04CLI(t, f, sr, "start", "--no-exec-verify", "--json")
	if code != protocol.ExitChangesRequested {
		t.Fatalf("start exit=%d stdout=%s stderr=%s", code, stdout, stderr)
	}
	var startEnv protocol.SessionEnvelope
	if unmarshalErr := json.Unmarshal([]byte(stdout), &startEnv); unmarshalErr != nil {
		t.Fatalf("unmarshal start envelope: %v", unmarshalErr)
	}
	var giant strings.Builder
	giant.WriteString("package g\n\nfunc Giant() int {\n\t// GIANT_ANCHOR_MARKER\n")
	for i := range 2000 {
		fmt.Fprintf(&giant, "\t// giant filler line %04d %s\n", i, strings.Repeat("q", 55))
	}
	giant.WriteString("\t// GIANT_FAR_MARKER\n\treturn 3\n}\n")
	giant.WriteString(ticket04Filler(3000))
	f.WriteFile("pkg/g/giant.go", []byte(giant.String()))
	f.WriteFile("pkg/small/small.go", []byte("package small\n\nfunc Small() int {\n\t// SMALL_FIX_MARKER\n\treturn 3\n}\n"+ticket04Filler(30)))
	payloadPath := replyPayloadFile(t, protocol.ReplyPayload{Responses: []protocol.FindingResponse{
		fixedFix("F-001"), fixedFix("F-002"),
	}})
	code, stdout, stderr = runTicket04CLI(t, f, sr, "reply", startEnv.SessionID, "--input", payloadPath, "--json")
	if code != protocol.ExitApproved {
		t.Fatalf("reply exit=%d want 0 stdout=%s stderr=%s", code, stdout, stderr)
	}
	leadReqs := sr.RequestsForRole("lead_reviewer")
	if len(leadReqs) != 3 {
		t.Fatalf("lead requests = %d, want 3 (round1 + giant overflow + normal batch)", len(leadReqs))
	}
	r2a, r2b := leadReqs[1], leadReqs[2]
	if r2a.DisableTools || r2a.MaxTurns != 4 {
		t.Fatalf("giant overflow request DisableTools=%t MaxTurns=%d, want false/4", r2a.DisableTools, r2a.MaxTurns)
	}
	if !r2b.DisableTools || r2b.MaxTurns != 0 {
		t.Fatalf("non-overflow request DisableTools=%t MaxTurns=%d, want true/0", r2b.DisableTools, r2b.MaxTurns)
	}
	if eff := diffpack.EffectivePromptBytes(r2a.Prompt); eff > 64*1024 {
		t.Fatalf("overflow prompt eff=%d > 64 KiB", eff)
	}
	if len(ticket04BatchIDs(r2a.Prompt)) != 1 || len(ticket04BatchIDs(r2b.Prompt)) != 1 {
		t.Fatalf("giant and small must each get exclusive 1-item batches: %v %v", ticket04BatchIDs(r2a.Prompt), ticket04BatchIDs(r2b.Prompt))
	}
	for _, want := range []string{"GIANT_ANCHOR_MARKER", "<delta_pointer", "unexpanded", "lines=", "bytes=", "MaxTurns=4", "DisableTools=false"} {
		if !strings.Contains(r2a.Prompt, want) {
			t.Errorf("giant overflow prompt missing %q", want)
		}
	}
	if strings.Contains(r2a.Prompt, "GIANT_FAR_MARKER") {
		t.Errorf("giant overflow prompt must omit far range and use pointer")
	}
	if got := strings.Count(r2a.Prompt, "GIANT_ANCHOR_MARKER"); got != 1 {
		t.Errorf("giant anchor marker count=%d, want 1", got)
	}
	if strings.Contains(r2b.Prompt, "<delta_pointer") || !strings.Contains(r2b.Prompt, "SMALL_FIX_MARKER") {
		t.Errorf("normal batch must stay complete without pointers:\n%s", r2b.Prompt)
	}
}

func TestSpec22Ticket04ThreeLayerOwnershipCLISeam(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("go.mod", []byte("module example.com/t04layers\n\ngo 1.24\n"))
	f.WriteFile("pkg/a/a.go", []byte("package a\n\nfunc AlphaBug() int {\n\treturn 1\n}\n"))
	f.WriteFile("pkg/a/a_test.go", []byte("package a\n"))
	f.WriteFile("pkg/a/helper_test.go", []byte("package a\n"))
	f.WriteFile("pkg/caller/caller.go", []byte("package caller\n"))
	f.WriteFile("pkg/caller/unrelated.go", []byte("package caller\n"))
	f.WriteFile("pkg/other/other.go", []byte("package other\n"))
	f.CommitAll("seed three layer repo")
	f.WriteFile("pkg/a/a.go", []byte("package a\n\nfunc AlphaBug() int {\n\treturn 2\n}\n"+ticket04Filler(80)))
	f.WriteConfig("session:\n  heavy_rewrite_ratio: 1.0\n")

	round1JSON := []byte(`{"new_findings":[{
		"lenses":["correctness"],"severity":"blocking","file":"pkg/a/a.go","start_line":4,"end_line":4,
		"title":"AlphaBug returns wrong value","summary":"AlphaBug returns 2","evidence":"pkg/a/a.go:4 AlphaBug",
		"rule_or_spec_ref":"","requires_verification":false,"verification_level":"none"
	}],"suppressed_by_precedent":[]}`)
	var replyPrompt string
	sr := testutil.NewScriptedRunner()
	ticket04LensRunnerWithLead(sr, func(_ context.Context, req protocol.RunRequest, callIndex int) (protocol.RunResult, error) {
		if callIndex == 0 {
			return protocol.RunResult{JSON: round1JSON}, nil
		}
		replyPrompt = req.Prompt
		return protocol.RunResult{JSON: []byte(`{"finding_updates":[{"finding_id":"F-001","next_status":"fixed","reviewer_note":"fixed"}],"delta_new_findings":[],"suppressed_by_precedent":[]}`)}, nil
	})
	code, stdout, stderr := runTicket04CLI(t, f, sr, "start", "--no-exec-verify", "--json")
	if code != protocol.ExitChangesRequested {
		t.Fatalf("start exit=%d stdout=%s stderr=%s", code, stdout, stderr)
	}
	var startEnv protocol.SessionEnvelope
	if unmarshalErr := json.Unmarshal([]byte(stdout), &startEnv); unmarshalErr != nil {
		t.Fatalf("unmarshal start envelope: %v", unmarshalErr)
	}
	f.WriteFile("pkg/a/a.go", []byte("package a\n\nfunc AlphaBug() int {\n\t// LAYER1_EXACT_FILE_MARKER\n\treturn 3\n}\n"+ticket04Filler(80)))
	f.WriteFile("pkg/a/a_test.go", []byte("package a\n\n// LAYER2_PAIRED_TEST_MARKER\n"))
	f.WriteFile("pkg/a/helper_test.go", []byte("package a\n\n// NEG_SAME_DIR_HELPER_TEST_MARKER\n"))
	f.WriteFile("pkg/caller/caller.go", []byte("package caller\n\nvar _ = AlphaBug // LAYER3_SYMBOL_MARKER\n"))
	f.WriteFile("pkg/caller/unrelated.go", []byte("package caller\n\nvar _ = OtherFunc // NEG_UNRELATED_SYMBOL_MARKER\n"))
	f.WriteFile("pkg/other/other.go", []byte("package other\n\n// NEG_UNOWNED_FILE_MARKER\n"))
	payloadPath := replyPayloadFile(t, protocol.ReplyPayload{Responses: []protocol.FindingResponse{fixedFix("F-001")}})
	code, stdout, stderr = runTicket04CLI(t, f, sr, "reply", startEnv.SessionID, "--input", payloadPath, "--json")
	if code != protocol.ExitApproved {
		t.Fatalf("reply exit=%d want 0 stdout=%s stderr=%s", code, stdout, stderr)
	}
	leadReqs := sr.RequestsForRole("lead_reviewer")
	if len(leadReqs) != 2 {
		t.Fatalf("lead requests = %d, want 2", len(leadReqs))
	}
	if replyPrompt == "" {
		t.Fatal("reply prompt not captured")
	}
	packet := extractPromptBlock(t, replyPrompt, "verification_packet")
	for _, want := range []string{
		"pkg/a/a.go", "pkg/a/a_test.go", "pkg/caller/caller.go",
	} {
		if !strings.Contains(packet, want) {
			t.Errorf("packet delta_refs missing owned layer %q:\n%s", want, packet)
		}
	}
	for _, forbidden := range []string{"pkg/a/helper_test.go", "pkg/caller/unrelated.go", "pkg/other/other.go", "LAYER1_EXACT_FILE_MARKER", "LAYER2_PAIRED_TEST_MARKER", "LAYER3_SYMBOL_MARKER"} {
		if strings.Contains(packet, forbidden) {
			t.Errorf("packet must not include unowned/negative layer %q:\n%s", forbidden, packet)
		}
	}
	shared := extractPromptBlock(t, replyPrompt, "shared_evidence")
	for _, marker := range []string{
		"LAYER1_EXACT_FILE_MARKER", "LAYER2_PAIRED_TEST_MARKER", "LAYER3_SYMBOL_MARKER",
		"NEG_SAME_DIR_HELPER_TEST_MARKER", "NEG_UNRELATED_SYMBOL_MARKER", "NEG_UNOWNED_FILE_MARKER",
	} {
		if got := strings.Count(shared, marker); got != 1 {
			t.Errorf("shared_evidence marker %q count=%d, want 1", marker, got)
		}
		if got := strings.Count(replyPrompt, marker); got != 1 {
			t.Errorf("reply prompt marker %q count=%d, want 1", marker, got)
		}
	}
	unowned := extractPromptBlock(t, replyPrompt, "unowned_delta_summary")
	for _, want := range []string{"pkg/a/helper_test.go", "pkg/caller/unrelated.go", "pkg/other/other.go"} {
		if !strings.Contains(unowned, want) {
			t.Errorf("unowned summary missing isolated hunk %q:\n%s", want, unowned)
		}
	}
}

func TestSpec22Ticket04ReplayCandidateClustersV2AndV1Compatibility(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("go.mod", []byte("module example.com/t04replay\n\ngo 1.24\n"))
	f.WriteFile("pkg/a/a.go", []byte("package a\n\nfunc AlphaBug() int {\n\treturn 1\n}\n"))
	f.CommitAll("seed replay repo")
	f.WriteFile("pkg/a/a.go", []byte("package a\n\nfunc AlphaBug() int {\n\treturn 2\n}\n"))
	t.Setenv(replay.EnvVar, "1")

	sr := testutil.NewScriptedRunner()
	ticket04LensRunnerWithLead(sr, func(_ context.Context, _ protocol.RunRequest, _ int) (protocol.RunResult, error) {
		return protocol.RunResult{JSON: []byte(`{"new_findings":[],"suppressed_by_precedent":[]}`)}, nil
	})
	sr.OnRole("correctness", testutil.ScriptedResponse{Result: protocol.RunResult{
		Output: "## Findings\n- [blocking] pkg/a/a.go:4-4 | AlphaBug returns wrong value | Evidence: pkg/a/a.go:4 returns 2 | Rule: - | Boundary: -\n",
	}})
	code, stdout, stderr := runTicket04CLI(t, f, sr, "start", "--no-exec-verify", "--json")
	if code != protocol.ExitApproved {
		t.Fatalf("start exit=%d stdout=%s stderr=%s", code, stdout, stderr)
	}
	var env protocol.SessionEnvelope
	if err := json.Unmarshal([]byte(stdout), &env); err != nil {
		t.Fatalf("unmarshal start envelope: %v", err)
	}
	bundle, err := replay.LoadBundle(f.OpenRepoRoot(), env.SessionID)
	if err != nil {
		t.Fatalf("LoadBundle: %v", err)
	}
	if len(bundle.Rounds) != 1 || len(bundle.Rounds[0].CandidateClusters) == 0 {
		t.Fatalf("captured candidate-clusters.json missing: %+v", bundle.Rounds)
	}
	snapshot, err := replay.DecodeCandidateClusters(bundle.Rounds[0].CandidateClusters)
	if err != nil {
		t.Fatalf("DecodeCandidateClusters(v2 capture): %v", err)
	}
	if snapshot.SnapshotVersion != replay.CandidateClustersSnapshotV2 || len(snapshot.Clusters) == 0 {
		t.Fatalf("captured snapshot version=%d clusters=%d, want 2 and >0", snapshot.SnapshotVersion, len(snapshot.Clusters))
	}
	if len(snapshot.SharedR0) == 0 || snapshot.Clusters[0].CodeSnippetR0 == "" || len(snapshot.Clusters[0].R0Refs) == 0 {
		t.Fatalf("captured v2 shared_r0 not resolved: %+v", snapshot)
	}
	if !strings.Contains(string(bundle.Rounds[0].CandidateClusters), `"snapshot_version": 2`) {
		t.Fatalf("captured candidate-clusters.json missing snapshot_version 2:\n%s", bundle.Rounds[0].CandidateClusters)
	}

	v1 := []byte(`{"round":1,"clusters":[{"cluster_id":"cluster-001","code_snippet_r0":"package a\nfunc Old() {}\n","requires_heavy":false}],"batches":[]}`)
	decodedV1, err := replay.DecodeCandidateClusters(v1)
	if err != nil {
		t.Fatalf("DecodeCandidateClusters(v1): %v", err)
	}
	if decodedV1.SnapshotVersion != replay.CandidateClustersSnapshotV1 || len(decodedV1.Clusters) != 1 || decodedV1.Clusters[0].CodeSnippetR0 == "" {
		t.Fatalf("v1 embedded compatibility broken: %+v", decodedV1)
	}
}

func TestSpec22Ticket04PromptLedgerIsolationTelemetrySeam(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("go.mod", []byte("module example.com/t04ledger\n\ngo 1.24\n"))
	f.WriteFile("pkg/a/a.go", []byte("package a\n\nfunc A() int {\n\treturn 1\n}\n"))
	f.CommitAll("seed ledger repo")
	f.WriteFile("pkg/a/a.go", []byte("package a\n\nfunc A() int {\n\treturn 2\n}\n"+ticket04Filler(80)))
	f.WriteConfig("session:\n  heavy_rewrite_ratio: 1.0\n")
	round1JSON := []byte(`{"new_findings":[{"lenses":["correctness"],"severity":"blocking","file":"pkg/a/a.go","start_line":4,"end_line":4,"title":"A wrong","summary":"s","evidence":"pkg/a/a.go:4","rule_or_spec_ref":"","requires_verification":false,"verification_level":"none"}],"suppressed_by_precedent":[]}`)
	sr := testutil.NewScriptedRunner()
	ticket04LensRunnerWithLead(sr, func(_ context.Context, _ protocol.RunRequest, callIndex int) (protocol.RunResult, error) {
		if callIndex == 0 {
			return protocol.RunResult{JSON: round1JSON}, nil
		}
		return protocol.RunResult{JSON: []byte(`{"finding_updates":[{"finding_id":"F-001","next_status":"fixed","reviewer_note":"ok"}],"delta_new_findings":[],"suppressed_by_precedent":[]}`)}, nil
	})
	code, stdout, stderr := runTicket04CLI(t, f, sr, "start", "--no-exec-verify", "--json")
	if code != protocol.ExitChangesRequested {
		t.Fatalf("start exit=%d stdout=%s stderr=%s", code, stdout, stderr)
	}
	var startEnv protocol.SessionEnvelope
	if unmarshalErr := json.Unmarshal([]byte(stdout), &startEnv); unmarshalErr != nil {
		t.Fatalf("unmarshal start envelope: %v", unmarshalErr)
	}
	f.WriteFile("pkg/a/a.go", []byte("package a\n\nfunc A() int {\n\t// LEDGER_ISOLATION_FIX_MARKER\n\treturn 3\n}\n"+ticket04Filler(80)))
	payloadPath := replyPayloadFile(t, protocol.ReplyPayload{Responses: []protocol.FindingResponse{fixedFix("F-001")}})
	code, stdout, stderr = runTicket04CLI(t, f, sr, "reply", startEnv.SessionID, "--input", payloadPath, "--json")
	if code != protocol.ExitApproved {
		t.Fatalf("reply exit=%d stdout=%s stderr=%s", code, stdout, stderr)
	}
	leadReqs := sr.RequestsForRole("lead_reviewer")
	if len(leadReqs) != 2 {
		t.Fatalf("lead requests = %d, want 2", len(leadReqs))
	}
	round2Prompt := leadReqs[1].Prompt
	wantLedger := ticket04BlockSpan(round2Prompt, "findings_ledger")
	wantShared := ticket04BlockSpan(round2Prompt, "shared_evidence")
	wantPackets := ticket04BlockSpan(round2Prompt, "verification_packets")
	if wantLedger <= 0 || wantShared <= 0 || wantPackets <= 0 {
		t.Fatalf("round2 prompt missing blocks: ledger=%d shared=%d packets=%d", wantLedger, wantShared, wantPackets)
	}
	events := readTelemetryEvents(t, f)
	found := false
	for i := range events {
		ev := &events[i]
		if ev.EventType != telemetry.EventTypeRunnerInvocation || ev.RunnerInvocation == nil ||
			ev.RunnerInvocation.Role != "lead_reviewer" || ev.Round != 2 {
			continue
		}
		found = true
		p := ev.RunnerInvocation
		if p.PromptLedgerBytes == nil || *p.PromptLedgerBytes != wantLedger {
			t.Errorf("prompt_ledger_bytes = %v, want %d", p.PromptLedgerBytes, wantLedger)
		}
		if p.PromptSharedEvidenceBytes == nil || *p.PromptSharedEvidenceBytes != wantShared {
			t.Errorf("prompt_shared_evidence_bytes = %v, want %d", p.PromptSharedEvidenceBytes, wantShared)
		}
		if p.PromptVerificationPacketsBytes == nil || *p.PromptVerificationPacketsBytes != wantPackets {
			t.Errorf("prompt_verification_packets_bytes = %v, want %d", p.PromptVerificationPacketsBytes, wantPackets)
		}
		if *p.PromptLedgerBytes != wantLedger || *p.PromptLedgerBytes >= len(round2Prompt) ||
			*p.PromptLedgerBytes == wantShared+wantPackets+wantLedger {
			t.Errorf("prompt_ledger_bytes includes non-ledger bytes: ledger=%d shared=%d packets=%d prompt=%d",
				*p.PromptLedgerBytes, wantShared, wantPackets, len(round2Prompt))
		}
	}
	if !found {
		t.Fatal("round2 lead telemetry event not found")
	}
}
