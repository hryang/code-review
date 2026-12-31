package reviewer

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/hryang/code-review/internal/diffpack"
	"github.com/hryang/code-review/internal/memory"
	"github.com/hryang/code-review/internal/protocol"
)

const maxInlineDiffBytes = 64 * 1024

// LeadRound1JSONSchema is the canonical JSON Schema enforced on Lead Reviewer
// Round 1 arbitration output (docs/protocol-and-config-schema.md Section 5).
const LeadRound1JSONSchema = `{
  "type": "object",
  "additionalProperties": false,
  "required": ["new_findings", "suppressed_by_precedent"],
  "properties": {
    "new_findings": {
      "type": "array",
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["lenses", "severity", "file", "start_line", "end_line", "title", "summary", "evidence", "rule_or_spec_ref", "requires_verification", "verification_level"],
        "properties": {
          "lenses": { "type": "array", "items": { "type": "string" } },
          "severity": { "type": "string", "enum": ["blocking", "advisory"] },
          "file": { "type": "string" },
          "start_line": { "type": "integer" },
          "end_line": { "type": "integer" },
          "title": { "type": "string" },
          "summary": { "type": "string" },
          "evidence": { "type": "string" },
          "rule_or_spec_ref": { "type": "string" },
          "requires_verification": { "type": "boolean" },
          "verification_level": { "type": "string", "enum": ["none", "existing_checks", "new_regression_test"] }
        }
      }
    },
    "suppressed_by_precedent": {
      "type": "array",
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["precedent_id", "lens", "reason"],
        "properties": {
          "precedent_id": { "type": "string" },
          "lens": { "type": "string" },
          "reason": { "type": "string" },
          "file": { "type": "string" },
          "start_line": { "type": "integer" },
          "end_line": { "type": "integer" }
        }
      }
    }
  }
}`

// LeadRound2JSONSchema is the canonical JSON Schema enforced on Lead Reviewer
// Round 2..N incremental verification output (docs/protocol-and-config-schema.md Section 5).
const LeadRound2JSONSchema = `{
  "type": "object",
  "additionalProperties": false,
  "required": ["finding_updates", "delta_new_findings", "suppressed_by_precedent"],
  "properties": {
    "finding_updates": {
      "type": "array",
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["finding_id", "next_status", "reviewer_note"],
        "properties": {
          "finding_id": { "type": "string" },
          "next_status": { "type": "string", "enum": ["open", "partial", "fixed", "rebuttal_accepted", "escalated", "overruled", "exempted"] },
          "reviewer_note": { "type": "string" },
          "nominate_precedent": {
            "type": "object",
            "additionalProperties": false,
            "required": ["suggested_id", "kind", "suggested_scope", "rationale"],
            "properties": {
              "suggested_id": { "type": "string" },
              "kind": { "type": "string", "enum": ["rule", "exemption"] },
              "suggested_scope": { "type": "array", "items": { "type": "string" } },
              "rationale": { "type": "string" }
            }
          }
        }
      }
    },
    "delta_new_findings": {
      "type": "array",
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["lenses", "severity", "file", "start_line", "end_line", "title", "summary", "evidence", "rule_or_spec_ref", "requires_verification", "verification_level", "is_downstream_breakage"],
        "properties": {
          "lenses": { "type": "array", "items": { "type": "string" } },
          "severity": { "type": "string", "enum": ["blocking", "advisory"] },
          "file": { "type": "string" },
          "start_line": { "type": "integer" },
          "end_line": { "type": "integer" },
          "title": { "type": "string" },
          "summary": { "type": "string" },
          "evidence": { "type": "string" },
          "rule_or_spec_ref": { "type": "string" },
          "requires_verification": { "type": "boolean" },
          "verification_level": { "type": "string", "enum": ["none", "existing_checks", "new_regression_test"] },
          "is_downstream_breakage": { "type": "boolean" }
        }
      }
    },
    "suppressed_by_precedent": {
      "type": "array",
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["precedent_id", "lens", "reason"],
        "properties": {
          "precedent_id": { "type": "string" },
          "lens": { "type": "string" },
          "reason": { "type": "string" },
          "file": { "type": "string" },
          "start_line": { "type": "integer" },
          "end_line": { "type": "integer" }
        }
      }
    }
  }
}`

// LensReport stores the raw Markdown report returned by one successful Review Lens.
type LensReport struct {
	LensID          string                      `json:"lens_id"`
	Source          protocol.LensResolvedSource `json:"source"`
	Report          string                      `json:"report"`
	UnverifiedRetry bool                        `json:"unverified_retry,omitempty"`
	ZeroTool        bool                        `json:"zero_tool,omitempty"`
	LensTier        string                      `json:"lens_tier,omitempty"`
	AbsorbedLenses  []string                    `json:"absorbed_lenses,omitempty"`
	SecuritySignals []string                    `json:"security_signals,omitempty"`
}

// LeadRound1PromptInput aggregates inputs sent to Lead Reviewer on Round 1.
type LeadRound1PromptInput struct {
	BaseRef            string
	TreeSHA            string
	NetDiff            string
	SnapshotPatchPath  string
	ResolvedSpecPath   string
	SpecPaths          []string
	ModifiedDesignDocs []string
	ExcludedPaths      []string
	CanonicalDocs      memory.CanonicalDocs
	Precedents         []memory.Precedent
	Reports            []LensReport
	Clusters           []CandidateCluster
	BatchIndex         int
	BatchTotal         int
	LensRuns           []protocol.LensRunSummary
	StaticDiagnostics  string
	EnableTools        bool
}

// BuildLeadRound1Prompt renders the Lead Reviewer Round 1 arbitration prompt.
func BuildLeadRound1Prompt(in *LeadRound1PromptInput) string {
	var b strings.Builder
	writeLeadRound1Prefix(&b, in)
	writeLeadRound1CandidateInput(&b, in)
	if len(in.Clusters) == 0 {
		writeExemptionPrecedentEnforcement(&b, in.Precedents, "new_findings")
	}
	b.WriteString("</cr_lead_reviewer>\n")

	return b.String()
}

// leadRound1PromptPrefix renders the fixed prompt prefix before the candidate
// cluster block so batch packing can reserve exact prompt budget.
func leadRound1PromptPrefix(in *LeadRound1PromptInput) string {
	var b strings.Builder
	writeLeadRound1Prefix(&b, in)
	return b.String()
}

func writeLeadRound1Prefix(b *strings.Builder, in *LeadRound1PromptInput) {
	b.WriteString("<cr_lead_reviewer round=\"1\">\n")
	b.WriteString("You are the Lead Reviewer normalizing independent Review Lens reports into a single strict JSON verdict.\n")
	_, _ = fmt.Fprintf(b, "base_ref: %s\ntree_sha: %s\n", in.BaseRef, in.TreeSHA)
	if in.SnapshotPatchPath != "" {
		_, _ = fmt.Fprintf(b, "snapshot_patch_path: %s\n", in.SnapshotPatchPath)
	}
	if in.ResolvedSpecPath != "" {
		_, _ = fmt.Fprintf(b, "resolved_spec_path: %s\n", in.ResolvedSpecPath)
	} else {
		b.WriteString("resolved_spec_path: (none — do NOT fabricate a synthetic spec)\n")
	}

	b.WriteString("\n[ARBITRATION PRIORITY & GRADING RULES]\n")
	b.WriteString("1. Precedence hierarchy: unchanged repo canonical docs, unchanged ADRs & active Precedents > Spec > generic best practices & generic simplification baseline.\n")
	b.WriteString("2. Non-empty evidence is MANDATORY for every finding; unsupported speculation MUST NOT be graded 'blocking'.\n")
	b.WriteString("3. Deduplicate overlapping root causes across lenses into a single finding, merging all contributing lens IDs into lenses[]. Inside each candidate_cluster, semantically merge same-root-cause candidates even when their titles differ, preserving every contributing lens in lenses[]; never require identical titles for merging. When multiple candidates in the same candidate_cluster target the same short function (<= 15 lines) and describe facets or consequences of one defective check (e.g., an invalid-input check returning (nil, nil) and the resulting unverified session/caller behavior), merge them into ONE root-cause finding.\n")
	b.WriteString("4. Undocumented Fowler code smells and 'simplification' lens findings default to 'advisory'; upgrade to 'blocking' only when violating canonical docs, ADRs, rule Precedents, or Spec Out of Scope. Residual 'simplification' candidates that conflict with explicit Spec requirements MUST be dropped by authority order (unchanged authority docs & active Precedents > Spec > generic simplification baseline).\n")
	b.WriteString("5. Assign authoritative verification_level on every finding (and keep requires_verification = verification_level != 'none'): 'new_regression_test' for any logic, boundary, state-machine, concurrency, security, fault-recovery bug or core missing behavior that slipped past existing tests; 'existing_checks' for fixing an already-failing test or compiler/lint/config wiring; 'none' for pure docs, comments, dead-code removal, or mechanical refactors.\n")
	b.WriteString("6. When an active exemption Precedent contradicts a lens finding, you MUST drop the finding from new_findings and record it in suppressed_by_precedent; NEVER leave the same issue in both new_findings and suppressed_by_precedent. Apply only the matched precedents bound to that candidate cluster. Enforce kind=rule Precedents ONLY on code directly performing the regulated operation; drop speculative rule-precedent candidates targeting stateless string/SQL formatters that accept no batch/collection or when another file in the package owns the cap.\n")
	b.WriteString("7. Respond with ONLY a valid JSON object matching the required Round 1 schema.\n")
	if in.EnableTools {
		b.WriteString("8. Read-only verification tools are enabled (DisableTools=false, MaxTurns=6; Read/Grep/Glob only). For each actionable candidate, verify its reachable trigger path in source when needed: a substantive defect confirmed by source inspection is graded 'blocking' (do NOT downgrade merely because upstream evidence is brief); a candidate refuted by source inspection MUST be dropped. Any candidate marked citation_unverified=true or unverified_retry=true is unverified context until verified from source; never fabricate evidence.\n")
	} else {
		b.WriteString("8. Hard turn budget: ZERO tool turns (DisableTools=true, MaxTurns=0). Rely solely on candidate_clusters (whose clusters reference deduplicated top-level shared_evidence R0 slices via readable r0_refs=\"id@path:start-end\" foreign keys) and the lens/document lists; do NOT call any tool; output the JSON object immediately. Any candidate marked citation_unverified=true or unverified_retry=true is unverified context, never fabricated evidence.\n")
	}
	writeArchitecturalArbitrationGuard(b)
	writeBlockingAdmissionAndCompactnessContract(b)
	writeAdvisoryQualityBar(b)
	writeVerificationQualityBar(b)

	writeLeadRound1DocumentLists(b, in)
	if diag := strings.TrimSpace(in.StaticDiagnostics); diag != "" {
		b.WriteString("\n")
		b.WriteString(diag)
		if !strings.HasSuffix(diag, "\n") {
			b.WriteByte('\n')
		}
	}
	writeLeadRound1LensStatus(b, in.LensRuns)
	if len(in.Clusters) > 0 && clustersHaveExemptionPrecedents(in.Clusters) {
		writeClusterExemptionEnforcement(b)
	}
}

// leadRound1CandidateBlockBudget returns the effective-byte budget available to
// the rendered candidate_clusters block after the prompt prefix and closing
// envelope consumed their share of the 64 KiB hard cap.
func leadRound1CandidateBlockBudget(prefixEff int) int {
	// writeLeadRound1CandidateInput wraps rendered with "\n" + rendered + "\n",
	// and BuildLeadRound1Prompt appends "</cr_lead_reviewer>\n".
	const trailing = "\n</cr_lead_reviewer>\n"
	overhead := prefixEff + 1 + diffpack.EffectivePromptBytes(trailing)
	return leadBatchMaxEffectiveBytes - overhead
}

func writeLeadRound1DocumentLists(b *strings.Builder, in *LeadRound1PromptInput) {
	if allDocs := filterModifiedCanonicalDocs(in.CanonicalDocs.All(), slices.Concat(in.ModifiedDesignDocs, in.ExcludedPaths), in.NetDiff); len(allDocs) > 0 {
		b.WriteString("\n<canonical_docs>\n")
		for _, doc := range allDocs {
			_, _ = fmt.Fprintf(b, "- %s\n", doc)
		}
		b.WriteString("</canonical_docs>\n")
	}
	if len(in.SpecPaths) > 0 {
		b.WriteString("\n<spec_paths>\n")
		for _, sp := range in.SpecPaths {
			_, _ = fmt.Fprintf(b, "- %s\n", sp)
		}
		b.WriteString("</spec_paths>\n")
	}
	if len(in.ModifiedDesignDocs) > 0 {
		b.WriteString("\n<modified_design_docs>\n")
		for _, doc := range in.ModifiedDesignDocs {
			_, _ = fmt.Fprintf(b, "- %s\n", doc)
		}
		b.WriteString("</modified_design_docs>\n")
	}
	if len(in.Clusters) == 0 && len(in.Precedents) > 0 {
		b.WriteString("\n<matched_precedents>\n")
		writePrecedentsSection(b, in.Precedents, "")
		b.WriteString("</matched_precedents>\n")
	}
}

func writeLeadRound1LensStatus(b *strings.Builder, runs []protocol.LensRunSummary) {
	b.WriteString("\n<lens_run_status>\n")
	for i := range runs {
		run := &runs[i]
		if run.SkipReason != "" {
			_, _ = fmt.Fprintf(b, "- %s: status=%s source=%s duration_ms=%d skip_reason=%s\n",
				run.Lens, run.Status, run.ResolvedSource, run.DurationMs, run.SkipReason)
			continue
		}
		_, _ = fmt.Fprintf(b, "- %s: status=%s source=%s duration_ms=%d\n",
			run.Lens, run.Status, run.ResolvedSource, run.DurationMs)
	}
	b.WriteString("</lens_run_status>\n")
}

func writeLeadRound1CandidateInput(b *strings.Builder, in *LeadRound1PromptInput) {
	if len(in.Clusters) > 0 {
		batchIndex := max(1, in.BatchIndex)
		batchTotal := max(in.BatchTotal, batchIndex)
		prefixEff := diffpack.EffectivePromptBytes(b.String())
		budget := leadRound1CandidateBlockBudget(prefixEff)
		if budget <= 0 {
			budget = 1
		}
		rendered := renderLeadCandidateClustersWithCap(in.Clusters, batchIndex, batchTotal, budget)
		b.WriteString("\n")
		b.WriteString(rendered)
		b.WriteString("\n")
		return
	}
	if len(in.Reports) > 0 {
		b.WriteString("\n<lens_reports>\n")
		for i := range in.Reports {
			rep := &in.Reports[i]
			_, _ = fmt.Fprintf(b, "<lens_report id=%q source=%q>\n%s\n</lens_report>\n",
				rep.LensID, rep.Source, strings.TrimSpace(rep.Report))
		}
		b.WriteString("</lens_reports>\n")
		return
	}
	if in.BatchTotal > 0 {
		batchIndex := max(1, in.BatchIndex)
		batchTotal := max(in.BatchTotal, batchIndex)
		b.WriteString("\n")
		_, _ = fmt.Fprintf(b, "<candidate_clusters batch=%q total=%q></candidate_clusters>",
			strconv.Itoa(batchIndex), strconv.Itoa(batchTotal))
		b.WriteString("\n")
	}
}

// LeadRound2PromptPlan carries one rendered Round 2..N batch prompt together
// with the deterministic tool policy and batch metadata.
type LeadRound2PromptPlan struct {
	Prompt           string
	EnableTools      bool
	MaxTurns         int
	Truncated        bool
	PendingFindings  int
	BatchID          string
	BatchIndex       int
	BatchTotal       int
	FindingIDs       []string
	IsDeltaSweep     bool
	Overflow         bool
	EffectiveBytes   int
	includeSpecRerun bool
	routeDeltaDiff   string
}

// BuildLeadRound2Prompt renders the Lead Reviewer Round 2..N incremental verification prompt.
func BuildLeadRound2Prompt(req *protocol.ReplyRoundRequest, docs *memory.CanonicalDocs, precedents []memory.Precedent) string {
	return PlanLeadRound2Prompt(req, docs, precedents).Prompt
}

// PlanLeadRound2Prompt renders the first (or sole) Round 2..N prompt batch and
// reports whether tools must stay enabled (IsFinalCheck, giant Finding overflow,
// or any truncated/split evidence). Multi-batch orchestration uses
// PlanLeadRound2Batches.
func PlanLeadRound2Prompt(req *protocol.ReplyRoundRequest, docs *memory.CanonicalDocs, precedents []memory.Precedent) LeadRound2PromptPlan {
	plans := PlanLeadRound2Batches(req, docs, precedents)
	if len(plans) == 0 {
		return LeadRound2PromptPlan{}
	}
	return plans[0]
}

// PlanLeadRound2Batches renders all disjoint Round 2..N verification/delta-sweep
// batch prompts for one round.
func PlanLeadRound2Batches(req *protocol.ReplyRoundRequest, docs *memory.CanonicalDocs, precedents []memory.Precedent) []LeadRound2PromptPlan {
	return planLeadRound2PromptBatches(req, docs, precedents)
}

func specRerunTriggered(req *protocol.ReplyRoundRequest) bool {
	if req == nil {
		return false
	}
	return len(req.SpecRerunPaths) > 0 || strings.TrimSpace(req.SpecRerunReport) != ""
}

func partitionRound2Findings(findings []protocol.Finding) (closed, active, advisories []protocol.Finding) {
	active = make([]protocol.Finding, 0, len(findings))
	for i := range findings {
		f := &findings[i]
		if f.Severity == protocol.SeverityAdvisory {
			advisories = append(advisories, *f)
			continue
		}
		if f.Status.IsClosed() {
			closed = append(closed, *f)
			continue
		}
		active = append(active, *f)
	}
	return closed, active, advisories
}

func formatAdvisoryDedupeHint(f *protocol.Finding) string {
	location := "-"
	switch {
	case f.File != "" && f.StartLine > 0:
		location = fmt.Sprintf("%s:%d", f.File, f.StartLine)
	case f.File != "":
		location = f.File
	}
	return fmt.Sprintf("%s | %s", location, strings.Join(strings.Fields(f.Title), " "))
}

func formatAnchorLocation(f *protocol.Finding) string {
	switch {
	case f.File == "":
		return "-"
	case f.StartLine > 0 && f.EndLine > f.StartLine:
		return fmt.Sprintf("%s:%d-%d", f.File, f.StartLine, f.EndLine)
	case f.StartLine > 0:
		return fmt.Sprintf("%s:%d", f.File, f.StartLine)
	default:
		return f.File
	}
}

func writeRound2DeltaDiff(b *strings.Builder, round int, deltaDiff, patchPath string) {
	writeRound2DeltaDiffLimit(b, round, deltaDiff, patchPath, maxInlineDiffBytes)
}

func writeRound2DeltaDiffLimit(b *strings.Builder, round int, deltaDiff, patchPath string, maxEff int) {
	if strings.TrimSpace(deltaDiff) == "" {
		b.WriteString("\n<delta_diff>\n\n</delta_diff>\n")
		return
	}
	if maxEff <= 0 {
		deltaHint := patchPath
		if base, ok := strings.CutSuffix(patchPath, ".patch"); ok {
			deltaHint = base + ".delta.patch"
		}
		if deltaHint == "" {
			deltaHint = "snapshot patch"
		}
		_, _ = fmt.Fprintf(b, "\n<delta_diff>\n[round %d delta_diff omitted (%d bytes); inspect %s on demand]\n</delta_diff>\n", round, len(deltaDiff), deltaHint)
		return
	}
	if len(deltaDiff) > maxEff && patchPath != "" && maxEff >= maxInlineDiffBytes {
		deltaHint := patchPath
		if base, ok := strings.CutSuffix(patchPath, ".patch"); ok {
			deltaHint = base + ".delta.patch"
		}
		_, _ = fmt.Fprintf(b, "\n<delta_diff>\n[round %d delta_diff exceeds 64 KiB (%d bytes); inspect %s on demand]\n</delta_diff>\n", round, len(deltaDiff), deltaHint)
		return
	}
	truncated := truncateDiffForPromptLimit(deltaDiff, maxEff)
	b.WriteString("\n<delta_diff>\n")
	b.WriteString(truncated)
	if truncated != "" && !strings.HasSuffix(truncated, "\n") {
		b.WriteByte('\n')
	}
	b.WriteString("</delta_diff>\n")
}

func writeRound2ContextBlocks(b *strings.Builder, req *protocol.ReplyRoundRequest, docs *memory.CanonicalDocs, precedents []memory.Precedent) {
	diffSrc := req.NetDiff
	if strings.TrimSpace(diffSrc) == "" {
		diffSrc = req.DeltaDiff
	}
	manifest := BuildDiffManifest(diffSrc, nil)
	arch := AnalyzeArchitecture(req.RepoRoot, diffSrc, &manifest, nil, docs)

	if docs != nil {
		if allDocs := filterModifiedCanonicalDocs(docs.All(), arch.ModifiedDesignDocs, diffSrc); len(allDocs) > 0 {
			b.WriteString("\n<canonical_docs>\n")
			for _, doc := range allDocs {
				_, _ = fmt.Fprintf(b, "- %s\n", doc)
			}
			b.WriteString("</canonical_docs>\n")
		}
	}
	if len(arch.ModifiedDesignDocs) > 0 {
		b.WriteString("\n<modified_design_docs>\n")
		for _, doc := range arch.ModifiedDesignDocs {
			_, _ = fmt.Fprintf(b, "- %s\n", doc)
		}
		b.WriteString("</modified_design_docs>\n")
	}
	if len(precedents) > 0 {
		b.WriteString("\n<matched_precedents>\n")
		writePrecedentsSection(b, precedents, "")
		b.WriteString("</matched_precedents>\n")
	}
}

func writeLeadNetDiff(b *strings.Builder, netDiff, patchPath string) {
	writeLeadNetDiffLimit(b, netDiff, patchPath, maxInlineDiffBytes)
}

func writeLeadNetDiffLimit(b *strings.Builder, netDiff, patchPath string, maxEff int) {
	if strings.TrimSpace(netDiff) == "" {
		b.WriteString("\n<net_diff>\n\n</net_diff>\n")
		return
	}
	if maxEff <= 0 {
		hint := patchPath
		if hint == "" {
			hint = "snapshot patch"
		}
		_, _ = fmt.Fprintf(b, "\n<net_diff>\n[diff omitted (%d bytes); use snapshot_patch_path=%s for on-demand inspection]\n</net_diff>\n", len(netDiff), hint)
		return
	}
	if len(netDiff) > maxEff && patchPath != "" && maxEff >= maxInlineDiffBytes {
		_, _ = fmt.Fprintf(b, "\n<net_diff>\n[diff exceeds 64 KiB (%d bytes); use snapshot_patch_path=%s for on-demand inspection]\n</net_diff>\n", len(netDiff), patchPath)
		return
	}
	truncated := truncateDiffForPromptLimit(netDiff, maxEff)
	b.WriteString("\n<net_diff>\n")
	b.WriteString(truncated)
	if truncated != "" && !strings.HasSuffix(truncated, "\n") {
		b.WriteByte('\n')
	}
	b.WriteString("</net_diff>\n")
}

func filterModifiedCanonicalDocs(allDocs, modifiedDocs []string, diff string) []string {
	if len(allDocs) == 0 {
		return nil
	}
	excluded := normalizePathSet(modifiedDocs)
	for line := range strings.SplitSeq(diff, "\n") {
		if strings.HasPrefix(line, "diff --git ") {
			oldP, newP := diffpack.ParseGitDiffPaths(line)
			if newP != "" {
				excluded[newP] = true
			}
			if oldP != "" {
				excluded[oldP] = true
			}
		}
	}
	return filterOutPaths(allDocs, excluded)
}

func writeArchitecturalArbitrationGuard(b *strings.Builder) {
	b.WriteString("\n[CIRCULAR-AUTHORITY & ARCHITECTURAL ARBITRATION GUARD]\n")
	b.WriteString("- Unchanged committed ADRs, CODING_STANDARDS.md, and active Precedents hold supreme authority. Any Spec or design document added or modified in the current diff (<modified_design_docs>) is a subject under audit and MUST NOT self-exempt falsified [P1..P4] architectural defects reported by the 'architecture' lens.\n")
	b.WriteString("- Explicit Trade-off Immunity: do NOT grade inherent downsides of trade-offs explicitly declared in unchanged ADRs, Considered Options, Out of Scope (within their stated envelope), active Precedents, or 'shortcut:' comments as findings; drop speculative future-extensibility abstractions (ordinary code/doc comments on changed functions describing omitted input validation are NOT 'shortcut:' trade-offs and NEVER immunize a reachable runtime panic/crash or contract defect).\n")
	b.WriteString("- Architectural grading: proven [P1..P4] counterexamples (Trigger -> State Trace -> Broken Invariant, broken unchanged ADR, package dependency inversion, silent data loss or swallowed root-cause errors, O(N^2) cascade) -> 'blocking'; 1x-10x capacity tightness or unjustified magic numbers with quantitative math -> 'advisory'; genuine non-dominated route forks -> note that Author Agent may escalate to human 'cr resolve'.\n")
	b.WriteString("- Stage D non-duplication: do NOT include 'architecture' in lenses[] for a pure T1 <-> T1 1-hop function return-value, boolean, or unit/scale bug across an unchanged valid unidirectional package import when no dependency inversion/cycle, T0 doc/ADR/spec mismatch, or persistent state lifecycle is involved; attribute that finding solely to correctness. (P4 swallowed root-cause errors that discard or collapse a non-nil underlying err into a static error string without wrapping are NOT excluded and remain valid P4 architectural defects.) Pure doc-to-doc broken Markdown links with zero implementation files belong solely to 'standards', NOT 'architecture'.\n")
	b.WriteString("- Stage D cross-boundary citation hygiene: include 'architecture' in lenses[] ONLY when the finding crosses >= 2 distinct implementation package directories OR a T0 doc (.md) <-> T1 implementation file boundary; whenever 'architecture' is in lenses[], rule_or_spec_ref and/or evidence MUST cite exact repository-relative file paths with extensions on both sides of the boundary (never bare shorthand like 'ADR-0011' or 'Spec 20').\n")
}

func writeAdvisoryQualityBar(b *strings.Builder) {
	b.WriteString("\n[ADVISORY QUALITY BAR — NO NUMERIC CAP, STRICT HIGH-SIGNAL ONLY]\n")
	b.WriteString("- Do NOT enforce any numeric cap on 'advisory' findings; emit every qualifying high-value advisory and drop all low-signal noise.\n")
	b.WriteString("- An 'advisory' finding is admitted ONLY if it demonstrates at least one concrete engineering payoff:\n")
	b.WriteString("  (a) Latent edge-case or cross-platform behavioral risk (e.g., NaN/precision or cross-platform behavioral nuance that does not crash or corrupt data);\n")
	b.WriteString("  (b) Substantive duplication or provably unreachable dead code removable via existing repo helpers or standard library primitives;\n")
	b.WriteString("  (c) Clear module cohesion or test-seam mismatch against established patterns in the same package, directly realignable with a small change;\n")
	b.WriteString("  (d) Unjustified architectural/spec capacity, timeout, batch-size, or byte-cap magic numbers or 1x–10x envelope tightness backed by quantitative math.\n")
	b.WriteString("- MANDATORY DROP LIST (silently discard; NEVER emit as findings):\n")
	b.WriteString("  (1) Hypothetical future-proofing commentary (e.g., 'fine for now, consider moving if this spreads later');\n")
	b.WriteString("  (2) Trivial compatibility forwarding wrappers, existing internal parameter-grouping nits, or subjective naming/style preferences;\n")
	b.WriteString("  (3) Oscillating trade-off nits that fault a reasonable reuse/decoupling choice for its inherent flip side;\n")
	b.WriteString("  (4) Vague 'consider...' suggestions lacking a concrete failure trigger or measurable simplification.\n")
}

func writeVerificationQualityBar(b *strings.Builder) {
	b.WriteString("\n[HIGH-VALUE VERIFICATION BAR — PROPORTIONAL PROOF, NO TRIVIAL TESTS]\n")
	b.WriteString("- Review-side owns the test bar via finding.verification_level (Author Agent does NOT guess):\n")
	b.WriteString("  (1) 'new_regression_test': any real logic, boundary, state-machine, concurrency, security, fault-recovery bug or missing behavior that escaped existing tests. Re-running unmodified existing tests NEVER proves the fix — require a new or extended regression test (merged into existing table-driven/invariant suites when natural) that fails if the bug returns.\n")
	b.WriteString("  (2) 'existing_checks': fixing an already-failing existing test, compiler/lint error, or config wiring — accept real command/test output; do NOT ask for new tests.\n")
	b.WriteString("  (3) 'none': pure docs, comments, dead-code cleanup, or mechanical refactors — no runtime test execution required.\n")
	b.WriteString("- ANTI-TRIVIAL RULES (single-direction anti-oscillation): for 'new_regression_test' items, once a test actually exercises the bug trigger and passes the empirical test run block, mark 'fixed' — NEVER hold it 'partial' over test grouping/style nits. Reject tests only when they are tautological/always-true assertions or mock out the core logic under test. For 'existing_checks' and 'none' items, NEVER demand extra tests.\n")
}

func truncateDiffForPromptLimit(diff string, maxEff int) string {
	return truncateDiffForPrompt(diff, maxEff)
}

func truncateDiffForPrompt(diff string, maxEff int) string {
	if maxEff <= 0 {
		return ""
	}
	if diffpack.EffectivePromptBytes(diff) <= maxEff {
		return diff
	}
	suffix := fmt.Sprintf("\n... [diff truncated at %d bytes budget (%d bytes total); inspect workspace files in at most 1-2 batched read_file turns only if needed to verify an ambiguous citation, then output JSON immediately]\n", maxEff, len(diff))
	suffixEff := diffpack.EffectivePromptBytes(suffix)
	if maxEff <= suffixEff {
		return ""
	}
	cut, _ := diffpack.CutDualCapLineAndUTF8Safe(diff, maxEff-suffixEff, len(diff))
	return cut + suffix
}
