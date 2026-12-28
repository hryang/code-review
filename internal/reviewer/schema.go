package reviewer

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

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
}

// BuildLeadRound1Prompt renders the Lead Reviewer Round 1 arbitration prompt.
func BuildLeadRound1Prompt(in *LeadRound1PromptInput) string {
	var b strings.Builder

	b.WriteString("<cr_lead_reviewer round=\"1\">\n")
	b.WriteString("You are the Lead Reviewer normalizing independent Review Lens reports into a single strict JSON verdict.\n")
	_, _ = fmt.Fprintf(&b, "base_ref: %s\ntree_sha: %s\n", in.BaseRef, in.TreeSHA)
	if in.SnapshotPatchPath != "" {
		_, _ = fmt.Fprintf(&b, "snapshot_patch_path: %s\n", in.SnapshotPatchPath)
	}
	if in.ResolvedSpecPath != "" {
		_, _ = fmt.Fprintf(&b, "resolved_spec_path: %s\n", in.ResolvedSpecPath)
	} else {
		b.WriteString("resolved_spec_path: (none — do NOT fabricate a synthetic spec)\n")
	}

	b.WriteString("\n[ARBITRATION PRIORITY & GRADING RULES]\n")
	b.WriteString("1. Precedence hierarchy: unchanged repo canonical docs, unchanged ADRs & active Precedents > Spec > generic best practices & generic simplification baseline.\n")
	b.WriteString("2. Non-empty evidence is MANDATORY for every finding; unsupported speculation MUST NOT be graded 'blocking'.\n")
	b.WriteString("3. Deduplicate overlapping root causes across lenses into a single finding, merging all contributing lens IDs into lenses[]. Inside each <candidate_cluster>, semantically merge same-root-cause candidates even when their titles differ, preserving every contributing lens in lenses[]; never require identical titles for merging.\n")
	b.WriteString("4. Undocumented Fowler code smells and 'simplification' lens findings default to 'advisory'; upgrade to 'blocking' only when violating canonical docs, ADRs, rule Precedents, or Spec Out of Scope. Residual 'simplification' candidates that conflict with explicit Spec requirements MUST be dropped by authority order (unchanged authority docs & active Precedents > Spec > generic simplification baseline).\n")
	b.WriteString("5. Assign authoritative verification_level on every finding (and keep requires_verification = verification_level != 'none'): 'new_regression_test' for any logic, boundary, state-machine, concurrency, security, fault-recovery bug or core missing behavior that slipped past existing tests; 'existing_checks' for fixing an already-failing test or compiler/lint/config wiring; 'none' for pure docs, comments, dead-code removal, or mechanical refactors.\n")
	b.WriteString("6. When an active exemption Precedent contradicts a lens finding, you MUST drop the finding from new_findings and record it in suppressed_by_precedent; NEVER leave the same issue in both new_findings and suppressed_by_precedent. Apply only the matched precedents bound to that candidate cluster.\n")
	b.WriteString("7. Respond with ONLY a valid JSON object matching the required Round 1 schema.\n")
	b.WriteString("8. Hard turn budget: ZERO tool turns (DisableTools=true, MaxTurns=0). Rely solely on <candidate_clusters> (each with its local R0 snippet in <r0_snippet>) and the lens/document lists; do NOT call any tool; output the JSON object immediately. Any candidate marked citation_unverified=true or unverified_retry=true is unverified context, never fabricated evidence.\n")
	writeArchitecturalArbitrationGuard(&b)
	writeBlockingAdmissionAndCompactnessContract(&b)
	writeAdvisoryQualityBar(&b)
	writeVerificationQualityBar(&b)

	writeLeadRound1DocumentLists(&b, in)
	writeLeadRound1LensStatus(&b, in.LensRuns)
	writeLeadRound1CandidateInput(&b, in)
	if len(in.Clusters) == 0 {
		writeExemptionPrecedentEnforcement(&b, in.Precedents, "new_findings")
	}
	b.WriteString("</cr_lead_reviewer>\n")

	return b.String()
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
		b.WriteString("\n")
		b.WriteString(RenderLeadCandidateClusters(in.Clusters, batchIndex, batchTotal))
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

// LeadRound2PromptPlan carries the rendered Round 2..N prompt together with the
// deterministic tool policy derived from verification packet completeness.
type LeadRound2PromptPlan struct {
	Prompt          string
	EnableTools     bool
	Truncated       bool
	PendingFindings int
}

// BuildLeadRound2Prompt renders the Lead Reviewer Round 2..N incremental verification prompt.
func BuildLeadRound2Prompt(req *protocol.ReplyRoundRequest, docs *memory.CanonicalDocs, precedents []memory.Precedent) string {
	return PlanLeadRound2Prompt(req, docs, precedents).Prompt
}

// PlanLeadRound2Prompt renders the Round 2..N prompt and reports whether tools
// must stay enabled (IsFinalCheck or any verification-packet/unowned-delta truncation).
func PlanLeadRound2Prompt(req *protocol.ReplyRoundRequest, docs *memory.CanonicalDocs, precedents []memory.Precedent) LeadRound2PromptPlan {
	if req == nil {
		req = &protocol.ReplyRoundRequest{}
	}
	verification := buildLeadRound2VerificationPlan(req)
	enableTools := req.IsFinalCheck || verification.truncated
	var b strings.Builder

	_, _ = fmt.Fprintf(&b, "<cr_lead_reviewer round=\"%d\" final_check=\"%t\">\n", req.Round, req.IsFinalCheck)
	if req.IsFinalCheck {
		b.WriteString("You are performing the ONE-TIME heavy-rewrite final sweep across the entire latest Net Diff.\n")
	} else {
		b.WriteString("You are the Lead Reviewer evaluating per-Finding verification packets against the active Findings ledger.\n")
	}
	_, _ = fmt.Fprintf(&b, "session_id: %s\nbase_ref: %s\ntree_sha: %s\n", req.SessionID, req.BaseRef, req.TreeSHA)
	if req.ResumeToken != "" {
		_, _ = fmt.Fprintf(&b, "resume_token: %s\n", req.ResumeToken)
	}
	if req.PatchPath != "" {
		_, _ = fmt.Fprintf(&b, "snapshot_patch_path: %s\n", req.PatchPath)
	}
	if strings.TrimSpace(req.ResolvedSpecPath) != "" {
		_, _ = fmt.Fprintf(&b, "resolved_spec_path: %s\n", req.ResolvedSpecPath)
	}

	b.WriteString("\n[ROUND 2..N REVIEW RULES]\n")
	b.WriteString("1. Precedence hierarchy: unchanged authority docs & active Precedents > Spec > generic simplification baseline. Drop residual 'simplification' findings that conflict with explicit Spec requirements.\n")
	b.WriteString("2. Verify every eligible fix or evidence-backed Rebuttal inside its matching <verification_packet>. Emit finding_updates[] ONLY for this round's pending blocking Findings (status open or partial) whose status changes; omit unchanged Findings and never emit updates for advisory or already-closed Findings.\n")
	b.WriteString("3. Only accept a fix when the patch and verification evidence actually resolve the root cause; use 'partial' when the author made a concrete improvement OR required verification evidence is missing/invalid, and 'open' only when no meaningful progress was made.\n")
	b.WriteString("4. For accepted Rebuttals representing a durable repo convention or exception, populate nominate_precedent.\n")
	b.WriteString("5. When final_check=false, emit delta_new_findings ('blocking' regressions or 'advisory' items passing [ADVISORY QUALITY BAR]) ONLY for lines modified in the verification packet delta hunks or unowned delta summary (or spillover_diff when present), or broken callers outside those lines with is_downstream_breakage: true; NEVER emit belated findings on untouched Round 1 lines. When final_check=true, inspect all of net_diff.\n")
	b.WriteString("6. Scan every modified line in the verification packets and unowned delta summary (and net_diff on final_check) for regressions (including removed guards/nil checks) before emitting the verdict.\n")
	b.WriteString("7. When an active exemption Precedent contradicts a new finding, drop it from delta_new_findings and record it in suppressed_by_precedent; NEVER leave the same issue in both delta_new_findings and suppressed_by_precedent.\n")
	b.WriteString("8. Advisory Findings never appear in the ledger or closed anchors; when final_check=true, advisory dedupe hints list only file:line | title so you do not re-file an existing advisory.\n")
	b.WriteString("9. Respond with ONLY a valid JSON object matching the required Round 2 schema.\n")
	nextRule := 10
	if specRerunTriggered(req) {
		_, _ = fmt.Fprintf(&b, "%d. A Spec delta re-review ran this round because a resolved Spec blob changed (<spec_rerun_report>). You MAY emit delta_new_findings on unchanged code lines when they violate a newly added/modified Spec clause; cite the exact spec_path:start-end clause from the changed/affected section in BOTH rule_or_spec_ref and evidence (is_downstream_breakage: true may be set for unchanged downstream code). Findings citing unchanged old Spec clauses are hard-filtered by Delta Scope Lock even when is_downstream_breakage is true.\n", nextRule)
		nextRule++
	}
	writeLeadRound2ToolBudgetRule(&b, nextRule, enableTools, req.IsFinalCheck)
	writeArchitecturalArbitrationGuard(&b)
	writeBlockingAdmissionAndCompactnessContract(&b)
	writeAdvisoryQualityBar(&b)
	writeVerificationQualityBar(&b)

	writeRound2ContextBlocks(&b, req, docs, precedents)

	closedFindings, activeFindings, advisoryFindings := partitionRound2Findings(req.Findings)
	if len(closedFindings) > 0 {
		b.WriteString("\n<closed_findings_anchors>\n")
		for i := range closedFindings {
			f := &closedFindings[i]
			_, _ = fmt.Fprintf(&b, "- %s [%s] %s %s\n", f.ID, f.Status, formatAnchorLocation(f), f.Title)
		}
		b.WriteString("</closed_findings_anchors>\n")
	}

	findingsJSON, err := json.MarshalIndent(activeFindings, "", "  ")
	if err != nil {
		findingsJSON = []byte("[]")
	}
	b.WriteString("\n<findings_ledger>\n")
	b.Write(findingsJSON)
	b.WriteString("\n</findings_ledger>\n")

	if req.IsFinalCheck && len(advisoryFindings) > 0 {
		b.WriteString("\n<advisory_dedupe_hints>\n")
		for i := range advisoryFindings {
			f := &advisoryFindings[i]
			_, _ = fmt.Fprintf(&b, "- %s\n", formatAdvisoryDedupeHint(f))
		}
		b.WriteString("</advisory_dedupe_hints>\n")
	}

	writeVerificationPackets(&b, &verification, req.FindingTestTouched)
	if verification.fullEmpiricalReport != "" {
		WriteOptionalBlock(&b, verification.fullEmpiricalReport)
	}

	if req.IsFinalCheck {
		writeRound2DeltaDiff(&b, req.Round, req.DeltaDiff, req.PatchPath)
	}

	if report := strings.TrimSpace(req.SpecRerunReport); report != "" {
		b.WriteString("\n<spec_rerun_report>\n")
		b.WriteString(report)
		if !strings.HasSuffix(report, "\n") {
			b.WriteByte('\n')
		}
		b.WriteString("</spec_rerun_report>\n")
	}

	if req.IsFinalCheck {
		writeLeadNetDiff(&b, req.NetDiff, req.PatchPath)
	} else {
		writeUnownedDeltaSummary(&b, &verification)
	}
	writeExemptionPrecedentEnforcement(&b, precedents, "delta_new_findings")
	b.WriteString("</cr_lead_reviewer>\n")

	return LeadRound2PromptPlan{
		Prompt:          b.String(),
		EnableTools:     enableTools,
		Truncated:       verification.truncated,
		PendingFindings: len(verification.packets),
	}
}

func writeLeadRound2ToolBudgetRule(b *strings.Builder, ruleNo int, enableTools, finalCheck bool) {
	switch {
	case finalCheck:
		_, _ = fmt.Fprintf(b, "%d. Hard turn budget: final_check has tools enabled (DisableTools=false, MaxTurns=0). Use at most 1 parallel Read turn ONLY to inspect paths or line ranges not inlined in <net_diff>, verification packets, or omitted files; after at most 1 parallel Read turn, call NO tools and output the JSON object immediately.\n", ruleNo)
	case enableTools:
		_, _ = fmt.Fprintf(b, "%d. Hard turn budget: some verification input was truncated (DisableTools=false, MaxTurns=0). Use at most 1 parallel Read turn ONLY to inspect files referenced by the truncated <unowned_delta_summary> or omitted empirical output; after at most 1 parallel Read turn, call NO tools and output the JSON object immediately.\n", ruleNo)
	default:
		_, _ = fmt.Fprintf(b, "%d. Hard turn budget: ZERO tool turns (DisableTools=true, MaxTurns=0). All verification packets and deltas are complete and inlined; do NOT call any tool; output the JSON object immediately.\n", ruleNo)
	}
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
	if len(deltaDiff) > maxInlineDiffBytes && patchPath != "" {
		deltaHint := patchPath
		if base, ok := strings.CutSuffix(patchPath, ".patch"); ok {
			deltaHint = base + ".delta.patch"
		}
		_, _ = fmt.Fprintf(b, "\n<delta_diff>\n[round %d delta_diff exceeds 64 KiB (%d bytes); inspect %s on demand]\n</delta_diff>\n", round, len(deltaDiff), deltaHint)
		return
	}
	truncated := truncateDiffForPrompt(deltaDiff, maxInlineDiffBytes)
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
	if len(netDiff) > maxInlineDiffBytes && patchPath != "" {
		_, _ = fmt.Fprintf(b, "\n<net_diff>\n[diff exceeds 64 KiB (%d bytes); use snapshot_patch_path=%s for on-demand inspection]\n</net_diff>\n", len(netDiff), patchPath)
		return
	}
	truncated := truncateDiffForPrompt(netDiff, maxInlineDiffBytes)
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
	b.WriteString("- Explicit Trade-off Immunity: do NOT grade inherent downsides of trade-offs explicitly declared in unchanged ADRs, Considered Options, Out of Scope (within their stated envelope), active Precedents, or 'shortcut:' comments as findings; drop speculative future-extensibility abstractions.\n")
	b.WriteString("- Architectural grading: proven [P1..P4] counterexamples (Trigger -> State Trace -> Broken Invariant, broken unchanged ADR, package dependency inversion, silent data loss or swallowed root-cause errors, O(N^2) cascade) -> 'blocking'; 1x-10x capacity tightness or unjustified magic numbers with quantitative math -> 'advisory'; genuine non-dominated route forks -> note that Author Agent may escalate to human 'cr resolve'.\n")
}

func writeAdvisoryQualityBar(b *strings.Builder) {
	b.WriteString("\n[ADVISORY QUALITY BAR — NO NUMERIC CAP, STRICT HIGH-SIGNAL ONLY]\n")
	b.WriteString("- Do NOT enforce any numeric cap on 'advisory' findings; emit every qualifying high-value advisory and drop all low-signal noise.\n")
	b.WriteString("- An 'advisory' finding is admitted ONLY if it demonstrates at least one concrete engineering payoff:\n")
	b.WriteString("  (a) Latent edge-case or cross-platform behavioral risk (e.g., NaN/overflow/empty-input hazard or architecture-dependent behavior not yet covered by a hard spec/rule);\n")
	b.WriteString("  (b) Substantive duplication or provably unreachable dead code removable via existing repo helpers or standard library primitives;\n")
	b.WriteString("  (c) Clear module cohesion or test-seam mismatch against established patterns in the same package, directly realignable with a small change.\n")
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
	b.WriteString("- ANTI-TRIVIAL RULES (single-direction anti-oscillation): for 'new_regression_test' items, once a test actually exercises the bug trigger and passes <cr_empirical_test_run>, mark 'fixed' — NEVER hold it 'partial' over test grouping/style nits. Reject tests only when they are tautological/always-true assertions or mock out the core logic under test. For 'existing_checks' and 'none' items, NEVER demand extra tests.\n")
}

func truncateDiffForPrompt(diff string, maxBytes int) string {
	if len(diff) <= maxBytes || maxBytes <= 0 {
		return diff
	}
	cut := strings.LastIndexByte(diff[:maxBytes], '\n')
	if cut <= 0 {
		cut = maxBytes
		for cut > 0 && !utf8.RuneStart(diff[cut]) {
			cut--
		}
	}
	return diff[:cut] + fmt.Sprintf("\n... [diff truncated at 64 KiB (%d bytes total); inspect workspace files in at most 1-2 batched read_file turns only if needed to verify an ambiguous citation, then output JSON immediately]\n", len(diff))
}
