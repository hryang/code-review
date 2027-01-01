package reviewer

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/memory"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/testutil"
)

func TestSpec26HunterPromptFiveAnglesAdaptiveTurnsAndPacking(t *testing.T) {
	if got := adaptiveMaxTurnsForFiles(1); got != 5 {
		t.Fatalf("adaptiveMaxTurnsForFiles(1)=%d want 5", got)
	}
	if got := adaptiveMaxTurnsForFiles(2); got != 6 {
		t.Fatalf("adaptiveMaxTurnsForFiles(2)=%d want 6", got)
	}
	if got := adaptiveMaxTurnsForFiles(4); got != 8 {
		t.Fatalf("adaptiveMaxTurnsForFiles(4)=%d want 8", got)
	}
	if got := adaptiveMaxTurnsForFiles(6); got != 10 {
		t.Fatalf("adaptiveMaxTurnsForFiles(6)=%d want 10", got)
	}
	if got := adaptiveMaxTurnsForFiles(50); got != 10 {
		t.Fatalf("adaptiveMaxTurnsForFiles(50)=%d want 10", got)
	}

	cfg := baseTestConfig()
	cfg.Models.Plus = []config.ModelTierConfig{{Runner: "codex", Model: "gpt-6.2-sol"}}
	plan := &ChangePlan{
		GlobalSpecBlock: "<cr_spec_docs>spec</cr_spec_docs>",
		HeavyLCUs: []LogicalChangeUnit{
			{ID: "heavy-01", Kind: LCUHeavy, Files: []string{"a.go", "b.go", "c.go", "d.go", "e.go", "f.go"}},
			{ID: "heavy-02", Kind: LCUHeavy, Files: []string{"g.go", "h.go"}},
		},
		LightLCUs: []LogicalChangeUnit{
			{ID: "light-01", Kind: LCULight, Files: []string{"doc.md"}},
		},
	}
	jobs, _ := buildHunterJobs(cfg, plan, protocol.ReviewTierPlus, true, 2)
	var sawHeavy6, sawHeavy2, sawLight, sawSpec, sawPlus bool
	for i := range jobs {
		j := &jobs[i]
		switch j.spec.id {
		case "primary-heavy":
			switch j.lcu.ID {
			case "heavy-01":
				sawHeavy6 = true
				if j.spec.maxTurns != 10 || !strings.Contains(j.prompt, "MaxTurns=10") {
					t.Fatalf("heavy-01 maxTurns=%d prompt missing MaxTurns=10", j.spec.maxTurns)
				}
			case "heavy-02":
				sawHeavy2 = true
				if j.spec.maxTurns != 6 || !strings.Contains(j.prompt, "MaxTurns=6") {
					t.Fatalf("heavy-02 maxTurns=%d prompt missing MaxTurns=6", j.spec.maxTurns)
				}
			}
		case "primary-light":
			sawLight = true
			if j.spec.maxTurns != 2 || !strings.Contains(j.prompt, "MaxTurns=2") {
				t.Fatalf("light maxTurns=%d want 2 with prompt MaxTurns=2", j.spec.maxTurns)
			}
		case roleSpecContract:
			sawSpec = true
			if j.spec.maxTurns != 3 || !strings.Contains(j.prompt, "MaxTurns=3") {
				t.Fatalf("spec_contract maxTurns=%d prompt missing MaxTurns=3", j.spec.maxTurns)
			}
			if !strings.Contains(j.prompt, "failure_scenario") || !strings.Contains(j.prompt, "Fix:") {
				t.Fatalf("spec_contract prompt must require failure_scenario and Fix:")
			}
		case "plus-1":
			sawPlus = true
			if j.spec.maxTurns != 10 && j.spec.maxTurns != 6 {
				t.Fatalf("plus hunter unexpected maxTurns=%d", j.spec.maxTurns)
			}
		}
	}
	if !sawHeavy6 || !sawHeavy2 || !sawLight || !sawSpec || !sawPlus {
		t.Fatalf("missing jobs: heavy6=%v heavy2=%v light=%v spec=%v plus=%v", sawHeavy6, sawHeavy2, sawLight, sawSpec, sawPlus)
	}
	lightPrompt := ""
	for i := range jobs {
		if jobs[i].spec.id == "primary-light" {
			lightPrompt = jobs[i].prompt
		}
	}
	for _, needle := range []string{"Angle A", "Angle B", "Angle C", "Angle D", "Angle E", "unchanged lines", "upstream", "downstream", "failure_scenario", "Fix:"} {
		if !strings.Contains(lightPrompt, needle) {
			t.Fatalf("hunter prompt missing %q", needle)
		}
	}
	if strings.Contains(lightPrompt, "SINGLE-PASS NEGATIVE HALTING CONTRACT") {
		t.Fatalf("hunter prompt must not contain single-pass negative halting contract")
	}

	// Packing: 200K + 10 small files must split into 2 heavy LCUs with MaxFiles=8 / 64 KiB.
	repo := t.TempDir()
	netDiff := strings.Builder{}
	files := make([]string, 0, 10)
	for i := range 10 {
		name := filepath.ToSlash(filepath.Join("pkg", "p", string(rune('a'+i))+".go"))
		files = append(files, name)
		netDiff.WriteString("diff --git a/" + name + " b/" + name + "\n--- a/" + name + "\n+++ b/" + name + "\n@@ -1,1 +1,1 @@\n-old\n+new line " + name + "\n")
	}
	cfgHeavy := baseTestConfig()
	cfgHeavy.Models.Heavy.Model = "claude-opus-5"
	plan2, err := CompileChangePlan(t.Context(), &protocol.Round1Request{
		RepoRoot: repo, SessionID: "sess_pack", NetDiff: netDiff.String(), ChangedFiles: files,
	}, cfgHeavy, nil)
	if err != nil {
		t.Fatalf("CompileChangePlan: %v", err)
	}
	defer plan2.Close()
	if plan2.HeavyCapBytes != 64*kib || plan2.HeavyCapFiles != 8 {
		t.Fatalf("heavy caps = %d bytes / %d files, want 64KiB/8", plan2.HeavyCapBytes, plan2.HeavyCapFiles)
	}
	if len(plan2.HeavyLCUs) != 2 {
		t.Fatalf("heavy LCUs = %d, want 2 for 10 files", len(plan2.HeavyLCUs))
	}
	if len(plan2.HeavyLCUs[0].Files) != 5 || len(plan2.HeavyLCUs[1].Files) != 5 {
		t.Fatalf("heavy LCU file split = %d/%d, want balanced 5/5", len(plan2.HeavyLCUs[0].Files), len(plan2.HeavyLCUs[1].Files))
	}
}

func TestSpec26SummaryNormalizationAndRetry(t *testing.T) {
	prefix := strings.Repeat("prefix-", 130)
	tail := strings.Repeat("tail-", 100)
	summary := normalizeLeadFindingSummary(prefix + " Fix: " + tail)
	if len(summary) > leadMaxSummaryBytes {
		t.Fatalf("summary bytes=%d want <= %d", len(summary), leadMaxSummaryBytes)
	}
	if !strings.Contains(summary, "Fix: ") || !utf8.ValidString(summary) {
		t.Fatalf("summary must preserve Fix tail and valid UTF-8: %q", summary)
	}
	_, gotTail, ok := splitSummaryFixParts(summary)
	if !ok || len("Fix: "+gotTail) > leadMaxFixBytes+len("Fix: ") || !strings.HasSuffix(gotTail, "...") {
		t.Fatalf("fix tail not truncated with ellipsis <=300B: len=%d tail=%q", len(gotTail), gotTail)
	}
	scenario := normalizeFailureScenario(strings.Repeat("\u573a\u666f", 200))
	if len(scenario) > leadMaxFailureScenarioBytes || !utf8.ValidString(scenario) {
		t.Fatalf("failure scenario bytes=%d invalid utf8=%v", len(scenario), !utf8.ValidString(scenario))
	}

	// Schema retry (top-level required) and contract retry are independent, max once each.
	sr := testutil.NewScriptedRunner()
	schema := `{"type":"object","required":["ok","extra"]}`
	sr.OnRoleCall("r", 0, testutil.ScriptedResponse{Result: protocol.RunResult{JSON: []byte(`{"ok":false}`), Tokens: protocol.TokenUsage{InputTokens: 10, OutputTokens: 1}}})
	sr.OnRoleCall("r", 1, testutil.ScriptedResponse{Result: protocol.RunResult{JSON: []byte(`{"ok":false,"extra":1}`), Tokens: protocol.TokenUsage{InputTokens: 20, OutputTokens: 2}}})
	sr.OnRoleCall("r", 2, testutil.ScriptedResponse{Result: protocol.RunResult{JSON: []byte(`{"ok":true,"extra":1}`), Tokens: protocol.TokenUsage{InputTokens: 30, OutputTokens: 3}}})
	req := &protocol.RunRequest{Role: "r", JSONSchema: schema, Prompt: "base", MaxTurns: 4, Ephemeral: true, StructuredMaxTurns: 2}
	validate := func(raw []byte) (string, error) {
		var obj map[string]any
		if err := json.Unmarshal(raw, &obj); err != nil {
			return "", err
		}
		if ok, _ := obj["ok"].(bool); !ok {
			return "", os.ErrInvalid
		}
		return "ok", nil
	}
	res, val, retried, err := runWithContractRetry(t.Context(), sr, req, "test_stage", validate)
	if err != nil {
		t.Fatalf("runWithContractRetry: %v", err)
	}
	if !retried || val != "ok" {
		t.Fatalf("retried=%v val=%q", retried, val)
	}
	if sr.CallCount("r") != 3 {
		t.Fatalf("calls=%d want 3 (schema retry once + contract retry once)", sr.CallCount("r"))
	}
	if res.Tokens.InputTokens != 60 || res.Tokens.OutputTokens != 6 {
		t.Fatalf("combined tokens = %+v want input60 output6", res.Tokens)
	}
	reqs := sr.RequestsForRole("r")
	if !strings.Contains(reqs[1].Prompt, "[SCHEMA_VALIDATION_ERROR]") {
		t.Fatalf("second call must carry schema validation suffix: %s", reqs[1].Prompt)
	}
	if !strings.Contains(reqs[2].Prompt, "contract validation errors") || !reqs[2].DisableTools || reqs[2].MaxTurns != 2 || !reqs[2].Ephemeral {
		t.Fatalf("contract retry request wrong: %+v", reqs[2])
	}
}

//nolint:unparam // test helper keeps explicit file dimension for readability
func rawCluster(id, file string, start, end, priority int, conf float64) candidateCluster {
	cand := hunterCandidate{
		Dimension: "correctness", Priority: priority, Confidence: conf, File: file, StartLine: start, EndLine: end,
		Title: "candidate", Summary: "candidate Fix: fix", FailureScenario: "scenario", Evidence: file + ":4", VerificationLevel: protocol.VerificationLevelNone,
		HunterID: "primary-heavy", RunnerName: "claude", LCUID: "heavy-01",
	}
	return candidateCluster{
		ID: id, File: file, StartLine: start, EndLine: end, MaxPriority: priority, MaxConfidence: conf,
		Dimensions: []string{"correctness"}, Hunters: []string{"primary-heavy:heavy-01"}, Findings: []hunterCandidate{cand},
	}
}

//nolint:unparam // test helper keeps explicit cluster parameter for readability
func leadFinding(clusterID string, sev protocol.FindingSeverity, verdict protocol.LeadVerdict, impact protocol.LeadImpact) protocol.LeadNewFinding {
	return protocol.LeadNewFinding{
		Lenses: []string{"correctness"}, Severity: sev, File: "pkg/calc/calc.go", StartLine: 4, EndLine: 4,
		Title: "bug in " + clusterID, Summary: "bug Fix: fix root cause", FailureScenario: "trigger", Verdict: verdict, Impact: impact,
		SourceClusterIDs: []string{clusterID}, Evidence: "pkg/calc/calc.go:4", VerificationLevel: protocol.VerificationLevelNone,
	}
}

func TestSpec26LeadContractValidationCoverageMergeRefuteAndGuardRef(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("pkg/calc/calc.go", []byte("package calc\n\nfunc Divide(a,b int) int {\n\treturn a/(b-1)\n}\n"))
	f.WriteFile("docs/adr/0001-decision.md", []byte("# ADR-0001\nDecision line.\n"))
	plan := &ChangePlan{
		RepoRoot:      f.RepoDir,
		ChangedFiles:  []string{"pkg/calc/calc.go"},
		CanonicalDocs: memory.CanonicalDocs{ADRs: []string{"docs/adr/0001-decision.md"}},
	}
	batch := []candidateCluster{
		rawCluster("C-001", "pkg/calc/calc.go", 4, 4, 1, 0.9),
		rawCluster("C-002", "pkg/calc/calc.go", 12, 12, 2, 0.5),
	}
	marshalLead := func(out protocol.LeadRound1Output) []byte {
		if out.NewFindings == nil {
			out.NewFindings = []protocol.LeadNewFinding{}
		}
		if out.Refutations == nil {
			out.Refutations = []protocol.LeadRefutation{}
		}
		if out.Merges == nil {
			out.Merges = []protocol.LeadMerge{}
		}
		if out.SuppressedByPrecedent == nil {
			out.SuppressedByPrecedent = []protocol.SuppressedFinding{}
		}
		raw, err := json.Marshal(out)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		return raw
	}

	// Valid merge: C-002 merges into unique target C-001; metadata folds into target.
	validMerge := protocol.LeadRound1Output{
		NewFindings: []protocol.LeadNewFinding{leadFinding("C-001", protocol.SeverityBlocking, protocol.VerdictConfirmed, protocol.ImpactCorrectness)},
		Merges:      []protocol.LeadMerge{{TargetClusterID: "C-001", TargetTitle: "bug", SourceClusterIDs: []string{"C-002"}, MechanismSame: true, TriggerSame: true, FixSame: true}},
	}
	got, err := validateAndNormalizeLeadRaw(marshalLead(validMerge), plan, batch)
	if err != nil {
		t.Fatalf("valid merge rejected: %v", err)
	}
	if len(got.NewFindings) != 1 || len(got.NewFindings[0].SourceClusterIDs) != 1 || got.NewFindings[0].SourceClusterIDs[0] != "C-001" || len(got.NewFindings[0].SourceHunters) != 1 {
		t.Fatalf("merged metadata wrong: %+v", got.NewFindings)
	}
	if got.NewFindings[0].ClusterMaxPriority == nil || *got.NewFindings[0].ClusterMaxPriority != 1 {
		t.Fatalf("merged priority metadata wrong: %+v", got.NewFindings[0].ClusterMaxPriority)
	}

	// Valid split of same anchor C-001 plus merge target validation.
	split := protocol.LeadRound1Output{
		NewFindings: []protocol.LeadNewFinding{
			leadFinding("C-001", protocol.SeverityBlocking, protocol.VerdictConfirmed, protocol.ImpactCorrectness),
			leadFinding("C-001", protocol.SeverityBlocking, protocol.VerdictConfirmed, protocol.ImpactCrash),
		},
		Refutations: []protocol.LeadRefutation{{ClusterID: "C-002", File: "pkg/calc/calc.go", StartLine: 12, EndLine: 12, Title: "guard", Reason: "guarded", Basis: protocol.RefutationBasisGuardLine, GuardRef: "pkg/calc/calc.go:4"}},
		Merges:      []protocol.LeadMerge{{TargetClusterID: "C-001", TargetTitle: "bug", SourceClusterIDs: []string{"C-002"}, MechanismSame: true, TriggerSame: true, FixSame: true}},
	}
	if _, err := validateAndNormalizeLeadRaw(marshalLead(split), plan, batch); err == nil || !strings.Contains(err.Error(), "split anchors") {
		t.Fatalf("merge target split anchor must fail, got %v", err)
	}

	// Guard ref validation: valid file:line and valid unchanged adr:path:line pass; bad syntax/missing line/modified adr fail.
	for i, ref := range []string{"pkg/calc/calc.go:4", "adr:docs/adr/0001-decision.md:2"} {
		out := protocol.LeadRound1Output{
			NewFindings: []protocol.LeadNewFinding{leadFinding("C-001", protocol.SeverityBlocking, protocol.VerdictConfirmed, protocol.ImpactCorrectness)},
			Refutations: []protocol.LeadRefutation{{ClusterID: "C-002", File: "pkg/calc/calc.go", StartLine: 12, EndLine: 12, Title: "ref", Reason: "reason", Basis: protocol.RefutationBasisGuardLine, GuardRef: ref}},
		}
		if _, err := validateAndNormalizeLeadRaw(marshalLead(out), plan, batch); err != nil {
			t.Fatalf("case %d valid guard_ref %q rejected: %v", i, ref, err)
		}
	}
	for _, ref := range []string{"", "no-line", "pkg/calc/calc.go:999", "adr:docs/adr/0001-decision.md:999"} {
		out := protocol.LeadRound1Output{
			NewFindings: []protocol.LeadNewFinding{leadFinding("C-001", protocol.SeverityBlocking, protocol.VerdictConfirmed, protocol.ImpactCorrectness)},
			Refutations: []protocol.LeadRefutation{{ClusterID: "C-002", File: "pkg/calc/calc.go", StartLine: 12, EndLine: 12, Title: "ref", Reason: "reason", Basis: protocol.RefutationBasisGuardLine, GuardRef: ref}},
		}
		if _, err := validateAndNormalizeLeadRaw(marshalLead(out), plan, batch); err == nil {
			t.Fatalf("invalid guard_ref %q accepted", ref)
		}
	}
	modifiedPlan := *plan
	modifiedPlan.ChangedFiles = []string{"pkg/calc/calc.go", "docs/adr/0001-decision.md"}
	outMod := protocol.LeadRound1Output{
		NewFindings: []protocol.LeadNewFinding{leadFinding("C-001", protocol.SeverityBlocking, protocol.VerdictConfirmed, protocol.ImpactCorrectness)},
		Refutations: []protocol.LeadRefutation{{ClusterID: "C-002", File: "pkg/calc/calc.go", StartLine: 12, EndLine: 12, Title: "ref", Reason: "reason", Basis: protocol.RefutationBasisADRQuote, GuardRef: "adr:docs/adr/0001-decision.md:2"}},
	}
	if _, err := validateAndNormalizeLeadRaw(marshalLead(outMod), &modifiedPlan, batch); err == nil {
		t.Fatalf("modified ADR guard_ref accepted")
	}
	noMech := protocol.LeadRound1Output{
		NewFindings: []protocol.LeadNewFinding{leadFinding("C-001", protocol.SeverityBlocking, protocol.VerdictConfirmed, protocol.ImpactCorrectness)},
		Refutations: []protocol.LeadRefutation{{ClusterID: "C-002", File: "pkg/calc/calc.go", StartLine: 12, EndLine: 12, Title: "ref", Reason: "no mechanism", Basis: protocol.RefutationBasisNoMechanism, GuardRef: ""}},
	}
	if _, err := validateAndNormalizeLeadRaw(marshalLead(noMech), plan, batch); err != nil {
		t.Fatalf("no_mechanism without guard_ref rejected: %v", err)
	}

	// Coverage closure and deterministic severity checks.
	missingCoverage := protocol.LeadRound1Output{NewFindings: []protocol.LeadNewFinding{leadFinding("C-001", protocol.SeverityBlocking, protocol.VerdictConfirmed, protocol.ImpactCorrectness)}}
	if _, err := validateAndNormalizeLeadRaw(marshalLead(missingCoverage), plan, batch); err == nil || !strings.Contains(err.Error(), "not covered") {
		t.Fatalf("missing cluster coverage must fail, got %v", err)
	}
	badSeverity := protocol.LeadRound1Output{
		NewFindings: []protocol.LeadNewFinding{leadFinding("C-001", protocol.SeverityAdvisory, protocol.VerdictConfirmed, protocol.ImpactCorrectness)},
		Refutations: []protocol.LeadRefutation{{ClusterID: "C-002", File: "pkg/calc/calc.go", StartLine: 12, EndLine: 12, Title: "ref", Reason: "no mechanism", Basis: protocol.RefutationBasisNoMechanism}},
	}
	if _, err := validateAndNormalizeLeadRaw(marshalLead(badSeverity), plan, batch); err == nil || !strings.Contains(err.Error(), "severity") {
		t.Fatalf("severity mismatch must fail, got %v", err)
	}
	multiSource := protocol.LeadRound1Output{NewFindings: []protocol.LeadNewFinding{leadFinding("C-001", protocol.SeverityBlocking, protocol.VerdictConfirmed, protocol.ImpactCorrectness)}}
	multiSource.NewFindings[0].SourceClusterIDs = []string{"C-001", "C-002"}
	if _, err := validateAndNormalizeLeadRaw(marshalLead(multiSource), plan, batch); err == nil {
		t.Fatalf("multi-source finding must fail")
	}
	allMergeNoTarget := protocol.LeadRound1Output{
		Merges: []protocol.LeadMerge{{TargetClusterID: "C-001", TargetTitle: "target", SourceClusterIDs: []string{"C-002"}, MechanismSame: true, TriggerSame: true, FixSame: true}},
	}
	if _, err := validateAndNormalizeLeadRaw(marshalLead(allMergeNoTarget), plan, batch); err == nil || !strings.Contains(err.Error(), "retained anchor") {
		t.Fatalf("all-merge without target must fail, got %v", err)
	}
	mergeFalse := protocol.LeadRound1Output{
		NewFindings: []protocol.LeadNewFinding{leadFinding("C-001", protocol.SeverityBlocking, protocol.VerdictConfirmed, protocol.ImpactCorrectness)},
		Merges:      []protocol.LeadMerge{{TargetClusterID: "C-001", TargetTitle: "target", SourceClusterIDs: []string{"C-002"}, MechanismSame: true, TriggerSame: false, FixSame: true}},
	}
	if _, err := validateAndNormalizeLeadRaw(marshalLead(mergeFalse), plan, batch); err == nil {
		t.Fatalf("merge with false three-element flag must fail")
	}
	// Missing Fix: / failure_scenario contract validation.
	noFix := leadFinding("C-001", protocol.SeverityBlocking, protocol.VerdictConfirmed, protocol.ImpactCorrectness)
	noFix.Summary = "no fix marker"
	if _, err := validateAndNormalizeLeadRaw(marshalLead(protocol.LeadRound1Output{NewFindings: []protocol.LeadNewFinding{noFix}, Refutations: []protocol.LeadRefutation{{ClusterID: "C-002", File: "pkg/calc/calc.go", StartLine: 12, EndLine: 12, Title: "r", Reason: "r", Basis: protocol.RefutationBasisNoMechanism}}}), plan, batch); err == nil {
		t.Fatalf("missing Fix: must fail")
	}
}

type failingVerifyExecutor struct{}

func (*failingVerifyExecutor) RunVerification(context.Context, *VerificationRequest) (VerificationOutcome, error) {
	return VerificationOutcome{Report: "verification_status: fail\ntest failed at pkg/calc/calc.go:4", Mode: protocol.VerificationModeEmpiricalExec}, nil
}

func (*failingVerifyExecutor) RunReplyVerification(context.Context, *ReplyVerificationRequest) ReplyVerificationOutcome {
	return ReplyVerificationOutcome{Status: ReplyVerifySkipped}
}

func TestSpec26TriStateSyntheticDiagnosticsAndZeroCandidateShortCircuit(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	f.WriteFile("pkg/calc/calc.go", []byte("package calc\n\nfunc Divide(a, b int) int {\n\treturn a / (b - 1)\n}\n"))

	// Clean 0-candidate short-circuit remains zero Lead calls with closed zero diagnostics.
	srZero := testutil.NewScriptedRunner()
	srZero.OnRole(roleHunter, testutil.ScriptedResponse{Result: protocol.RunResult{JSON: []byte(`{"findings":[]}`)}})
	orchZero := NewOrchestrator(&OrchestratorOptions{HomeDir: f.HomeDir, CRHome: f.CRHome, Config: baseTestConfig(), RunnerFactory: func(string) (protocol.Runner, error) { return srZero, nil }, NoTelemetry: true})
	resZero, err := orchZero.StartRound1(t.Context(), protocol.Round1Request{RepoRoot: f.RepoDir, SessionID: "s26_zero", BaseRef: "HEAD", NetDiff: sampleCalcDiff, ChangedFiles: []string{"pkg/calc/calc.go"}, NoExecVerify: true})
	if err != nil {
		t.Fatalf("zero StartRound1: %v", err)
	}
	if len(srZero.RequestsForRole(leadRoleName)) != 0 {
		t.Fatalf("zero-candidate short-circuit must skip Lead")
	}
	d0 := resZero.StageDiagnostics
	if d0 == nil || d0.Stage1Candidates != 0 || d0.Stage2BKeptClusters != 0 || d0.FinalFindings != 0 {
		t.Fatalf("zero diagnostics wrong: %+v", d0)
	}

	// Synthetic C-EMPIRICAL is appended even when Hunter clusters are non-empty.
	hunterJSON := []byte(`{"findings":[{"dimension":"correctness","priority":1,"confidence":0.9,"file":"pkg/calc/calc.go","start_line":4,"end_line":4,"title":"div","summary":"div Fix: guard zero","failure_scenario":"b==1 panics","evidence":"pkg/calc/calc.go:4","rule_or_spec_ref":"","verification_level":"none"}]}`)
	lead := protocol.LeadRound1Output{
		NewFindings: []protocol.LeadNewFinding{
			leadFinding("C-001", protocol.SeverityBlocking, protocol.VerdictPlausible, protocol.ImpactCrash),
			{File: "pkg/calc/calc.go", StartLine: 4, EndLine: 4, Title: "empirical failure", Summary: "test fails Fix: restore invariant", FailureScenario: "verification_status: fail", Verdict: protocol.VerdictConfirmed, Impact: protocol.ImpactCorrectness, Lenses: []string{"verification"}, Severity: protocol.SeverityBlocking, SourceClusterIDs: []string{empiricalClusterID}, Evidence: "pkg/calc/calc.go:4", VerificationLevel: protocol.VerificationLevelNone},
		},
		Refutations: []protocol.LeadRefutation{}, Merges: []protocol.LeadMerge{}, SuppressedByPrecedent: []protocol.SuppressedFinding{},
	}
	leadRaw, _ := json.Marshal(lead)
	sr := testutil.NewScriptedRunner()
	sr.OnRole(roleHunter, testutil.ScriptedResponse{Result: protocol.RunResult{JSON: hunterJSON}})
	sr.OnRole(leadRoleName, testutil.ScriptedResponse{Result: protocol.RunResult{JSON: leadRaw}})
	orch := NewOrchestrator(&OrchestratorOptions{
		HomeDir: f.HomeDir, CRHome: f.CRHome, Config: baseTestConfig(),
		RunnerFactory:      func(string) (protocol.Runner, error) { return sr, nil },
		VerificationRunner: &failingVerifyExecutor{}, NoTelemetry: true,
	})
	res, err := orch.StartRound1(t.Context(), protocol.Round1Request{RepoRoot: f.RepoDir, SessionID: "s26_synth", BaseRef: "HEAD", NetDiff: sampleCalcDiff, ChangedFiles: []string{"pkg/calc/calc.go"}})
	if err != nil {
		t.Fatalf("synthetic StartRound1: %v", err)
	}
	if len(res.Output.NewFindings) != 2 {
		t.Fatalf("findings=%d want 2: %+v", len(res.Output.NewFindings), res.Output.NewFindings)
	}
	d := res.StageDiagnostics
	if d == nil {
		t.Fatalf("missing StageDiagnostics")
	}
	if d.Stage1Candidates != 1 || d.Stage2ASurvivingCandidates != 1 || d.Stage2AClusters != 1 || d.Stage2SyntheticClusters != 1 || d.Stage2SyntheticCandidates != 1 {
		t.Fatalf("stage 2a/synthetic counters wrong: %+v", d)
	}
	if d.Stage1Candidates != d.Stage2ADroppedCount+d.Stage2ASurvivingCandidates {
		t.Fatalf("candidate stage2a closure broken: %+v", d)
	}
	if d.Stage2AClusters+d.Stage2SyntheticClusters != d.Stage2BRefutedClusters+d.Stage2BMergedClusters+d.Stage2BSuppressedClusters+d.Stage2BKeptClusters {
		t.Fatalf("cluster closure broken: %+v", d)
	}
	if d.Stage2ASurvivingCandidates+d.Stage2SyntheticCandidates != d.Stage2BRefutedCandidates+d.Stage2BMergedCandidates+d.Stage2BSuppressedCandidates+d.Stage2BKeptCandidates {
		t.Fatalf("candidate closure broken: %+v", d)
	}
	if d.Stage2BKeptClusters != 2 || d.Stage2BKeptCandidates != 2 || d.FinalFindings != 2 || d.FinalKeptFindingsEmitted != 2 {
		t.Fatalf("kept/final counters wrong: %+v", d)
	}
	if !strings.Contains(sr.RequestsForRole(leadRoleName)[0].Prompt, empiricalClusterID) {
		t.Fatalf("falsifier prompt missing synthetic C-EMPIRICAL cluster")
	}

	// Refuted with guard_ref is recorded as refuted_with_guard.
	refute := protocol.LeadRound1Output{
		NewFindings: []protocol.LeadNewFinding{}, Merges: []protocol.LeadMerge{}, SuppressedByPrecedent: []protocol.SuppressedFinding{},
		Refutations: []protocol.LeadRefutation{{ClusterID: "C-001", File: "pkg/calc/calc.go", StartLine: 4, EndLine: 4, Title: "guarded", Reason: "guard at line4", Basis: protocol.RefutationBasisGuardLine, GuardRef: "pkg/calc/calc.go:4"}},
	}
	refuteRaw, _ := json.Marshal(refute)
	srR := testutil.NewScriptedRunner()
	srR.OnRole(roleHunter, testutil.ScriptedResponse{Result: protocol.RunResult{JSON: hunterJSON}})
	srR.OnRole(leadRoleName, testutil.ScriptedResponse{Result: protocol.RunResult{JSON: refuteRaw}})
	orchR := NewOrchestrator(&OrchestratorOptions{HomeDir: f.HomeDir, CRHome: f.CRHome, Config: baseTestConfig(), RunnerFactory: func(string) (protocol.Runner, error) { return srR, nil }, NoTelemetry: true})
	resR, err := orchR.StartRound1(t.Context(), protocol.Round1Request{RepoRoot: f.RepoDir, SessionID: "s26_refute", BaseRef: "HEAD", NetDiff: sampleCalcDiff, ChangedFiles: []string{"pkg/calc/calc.go"}, NoExecVerify: true})
	if err != nil {
		t.Fatalf("refute StartRound1: %v", err)
	}
	if len(resR.Output.NewFindings) != 0 || resR.StageDiagnostics == nil || resR.StageDiagnostics.Stage2BRefutedClusters != 1 || len(resR.StageDiagnostics.Stage2BDropped) != 1 || resR.StageDiagnostics.Stage2BDropped[0].Reason != "refuted_with_guard" || resR.StageDiagnostics.Stage2BDropped[0].GuardRef != "pkg/calc/calc.go:4" {
		t.Fatalf("refuted diagnostics wrong: %+v", resR.StageDiagnostics)
	}
}

func TestSpec26GateLineDistSixAndDiagnosticsBounds(t *testing.T) {
	// Two candidates 10 lines apart stay separate; two within 6 lines cluster together.
	base := hunterCandidate{Dimension: "correctness", Priority: 1, Confidence: 0.9, File: "pkg/calc/calc.go", Title: "t", Summary: "s Fix: f", FailureScenario: "x", Evidence: "e", VerificationLevel: protocol.VerificationLevelNone, HunterID: "primary-heavy", RunnerName: "claude", LCUID: "heavy-01"}
	a, b, c := base, base, base
	a.StartLine, a.EndLine = 10, 10
	b.StartLine, b.EndLine = 20, 20
	c.StartLine, c.EndLine = 30, 30
	d := base
	d.StartLine, d.EndLine = 34, 34
	gated := []gatedCandidate{{cand: a}, {cand: b}, {cand: c}, {cand: d}}
	clusters := clusterCandidates(gated)
	if len(clusters) != 3 {
		t.Fatalf("clusters=%d want 3 (10/20 separate, 30+34 same)", len(clusters))
	}

	// FinalizeStageDiagnostics bounds strings and bounds JSON while preserving closure counters.
	big := &protocol.StageDiagnostics{
		SchemaVersion: 1, Stage1Candidates: 500, Stage2ADroppedCount: 500, Stage2ASurvivingCandidates: 0,
		Stage2AClusters: 0, Stage2BRefutedClusters: 0, Stage2BKeptClusters: 0,
		FinalKeptFindingsEmitted: 500, FinalFindings: 500,
	}
	for range 200 {
		big.Stage2ADropped = append(big.Stage2ADropped, protocol.Stage2ADroppedEntry{
			File: strings.Repeat("\u957f\u8def\u5f84/", 80), Line: 1, CandidateCount: 1, Reason: strings.Repeat("r", 300),
		})
	}
	got := FinalizeStageDiagnostics(big)
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if len(raw) > 16*1024 {
		t.Fatalf("diagnostics bytes=%d want <=16KiB", len(raw))
	}
	if !got.Truncated {
		t.Fatalf("expected truncated=true")
	}
	if got.Stage1Candidates != 500 || got.Stage2ADroppedCount != 500 || got.FinalKeptFindingsEmitted != 500 || got.FinalFindings != 500 {
		t.Fatalf("counts must not be truncated: %+v", got)
	}
	if len(got.Stage2ADropped) == 0 || len([]rune(got.Stage2ADropped[0].Reason)) > 120 || len([]rune(got.Stage2ADropped[0].File)) > 120 {
		t.Fatalf("string summaries must be <=120 runes: %+v", got.Stage2ADropped[0])
	}
}

func TestSpec26LeadNormalizationRestoredAndMergedPrioritySeverity(t *testing.T) {
	plan := &ChangePlan{RepoRoot: t.TempDir()}
	batch := []candidateCluster{
		rawCluster("C-001", "pkg/calc/calc.go", 4, 4, 2, 0.6),
		rawCluster("C-002", "pkg/calc/calc.go", 12, 12, 1, 0.9),
	}
	f := leadFinding("C-001", protocol.SeverityBlocking, protocol.VerdictConfirmed, protocol.ImpactCorrectness)
	f.File = "./pkg/calc/calc.go"
	f.StartLine = 0
	f.EndLine = 7
	f.Lenses = []string{}
	out := protocol.LeadRound1Output{
		NewFindings:           []protocol.LeadNewFinding{f},
		Refutations:           []protocol.LeadRefutation{},
		Merges:                []protocol.LeadMerge{{TargetClusterID: "C-001", TargetTitle: "bug", SourceClusterIDs: []string{"C-002"}, MechanismSame: true, TriggerSame: true, FixSame: true}},
		SuppressedByPrecedent: []protocol.SuppressedFinding{},
	}
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	got, err := validateAndNormalizeLeadRaw(raw, plan, batch)
	if err != nil {
		t.Fatalf("valid merged-priority normalization rejected: %v", err)
	}
	if got.NewFindings[0].File != "pkg/calc/calc.go" || got.NewFindings[0].StartLine != 7 || got.NewFindings[0].EndLine != 7 || len(got.NewFindings[0].Lenses) != 1 {
		t.Fatalf("lead normalization regression: %+v", got.NewFindings[0])
	}
	// Anchor P2 + merged source P1 -> deterministic confirmed severity must be blocking via min merged priority.
	if got.NewFindings[0].Severity != protocol.SeverityBlocking || got.NewFindings[0].ClusterMaxPriority == nil || *got.NewFindings[0].ClusterMaxPriority != 1 {
		t.Fatalf("merged source priority severity wrong: %+v", got.NewFindings[0])
	}
}

func TestSpec26AdvisoryRankingAndSessionRerank(t *testing.T) {
	findings := make([]protocol.LeadNewFinding, 0, 17)
	p2 := 2
	c := 0.5
	for i := range 16 {
		file := "a_" + string(rune('a'+i)) + ".go"
		if i >= 10 {
			file = "m_" + string(rune('a'+i-10)) + ".go"
		}
		findings = append(findings, protocol.LeadNewFinding{
			Severity: protocol.SeverityAdvisory, Lenses: []string{"standards"}, File: file, StartLine: 1, EndLine: 1, Title: "low",
			Summary: "low Fix: f", FailureScenario: "s", Verdict: protocol.VerdictPlausible, Impact: protocol.ImpactMaintainability,
			SourceClusterIDs: []string{"C-001"}, SourceHunters: []string{"primary-heavy:heavy-01"}, ClusterMaxPriority: &p2, ClusterMaxConfidence: &c,
		})
	}
	p1 := 1
	highConf := 0.9
	high := protocol.LeadNewFinding{
		Severity: protocol.SeverityAdvisory, Lenses: []string{"security", "correctness"}, File: "z_security.go", StartLine: 1, EndLine: 1, Title: "high",
		Summary: "high Fix: f", FailureScenario: "s", Verdict: protocol.VerdictPlausible, Impact: protocol.ImpactMaintainability,
		SourceClusterIDs: []string{"C-002"}, SourceHunters: []string{"primary-heavy:heavy-01", "plus-1:heavy-01"}, ClusterMaxPriority: &p1, ClusterMaxConfidence: &highConf,
	}
	findings = append(findings, high)
	kept, dropped, droppedCount := TrimLeadNewFindingsAdvisoriesWithTrimmed(findings, AdvisorySessionCap)
	if droppedCount != 2 || len(dropped) != 2 || len(kept) != 15 {
		t.Fatalf("kept=%d dropped=%d/%d want 15/2", len(kept), len(dropped), droppedCount)
	}
	if kept[0].File != "z_security.go" {
		t.Fatalf("top ranked advisory should be z_security.go, got %s", kept[0].File)
	}
	for i := range kept {
		if kept[i].File == "z_security.go" && i != 0 {
			t.Fatalf("high-priority advisory order changed: %d", i)
		}
	}
	for i := range dropped {
		if dropped[i].File == "z_security.go" {
			t.Fatalf("high-priority z_security.go must not be dropped")
		}
	}
}
