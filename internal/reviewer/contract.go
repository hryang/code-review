package reviewer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/runner"
)

func extractCleanJSONFromResult(res *protocol.RunResult) []byte {
	if res == nil {
		return nil
	}
	if raw := extractCleanJSON(res.JSON); len(raw) > 0 && json.Valid(raw) {
		return raw
	}
	if raw := extractCleanJSON([]byte(res.Output)); len(raw) > 0 && json.Valid(raw) {
		return raw
	}
	if raw := extractCleanJSON(res.JSON); len(raw) > 0 {
		return raw
	}
	return extractCleanJSON([]byte(res.Output))
}

func checkRequiredObjectKeys(raw []byte, required []string) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return errors.New("empty JSON output")
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return fmt.Errorf("invalid JSON object: %w", err)
	}
	if obj == nil {
		return errors.New("expected JSON object, got null")
	}
	for _, key := range required {
		if _, ok := obj[key]; !ok {
			return fmt.Errorf("missing required property %q", key)
		}
	}
	return nil
}

func checkArrayObjectRequiredKeys(raw []byte, arrayKey string, itemRequired []string) error {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(bytes.TrimSpace(raw), &top); err != nil {
		return fmt.Errorf("invalid JSON object: %w", err)
	}
	rawArr, ok := top[arrayKey]
	if !ok {
		return fmt.Errorf("missing required property %q", arrayKey)
	}
	trimmedArr := bytes.TrimSpace(rawArr)
	if len(trimmedArr) == 0 || bytes.Equal(trimmedArr, []byte("null")) {
		return fmt.Errorf("%s must be an array", arrayKey)
	}
	var arr []json.RawMessage
	if err := json.Unmarshal(trimmedArr, &arr); err != nil {
		return fmt.Errorf("%s must be an array: %w", arrayKey, err)
	}
	for i, item := range arr {
		trimmedItem := bytes.TrimSpace(item)
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(trimmedItem, &obj); err != nil || obj == nil {
			return fmt.Errorf("%s[%d] must be an object", arrayKey, i)
		}
		for _, key := range itemRequired {
			if _, ok := obj[key]; !ok {
				return fmt.Errorf("%s[%d] missing required property %q", arrayKey, i, key)
			}
		}
	}
	return nil
}

func isValidHunterDimension(d string) bool {
	switch d {
	case lensIDCorrectness, "security", "architecture", lensIDSpec, "standards":
		return true
	default:
		return false
	}
}

func validateAndNormalizeHunterRaw(raw []byte) (HunterOutput, error) {
	if err := checkRequiredObjectKeys(raw, []string{"findings"}); err != nil {
		return HunterOutput{}, err
	}
	hunterItemRequired := []string{"dimension", "priority", "confidence", fieldFile, fieldStartLine, fieldEndLine, fieldTitle, "summary", "failure_scenario", "evidence", "rule_or_spec_ref", "verification_level"}
	if err := checkArrayObjectRequiredKeys(raw, "findings", hunterItemRequired); err != nil {
		return HunterOutput{}, err
	}
	var parsed HunterOutput
	if err := json.Unmarshal(bytes.TrimSpace(raw), &parsed); err != nil {
		return HunterOutput{}, fmt.Errorf("decode hunter JSON: %w", err)
	}
	if parsed.Findings == nil {
		return HunterOutput{}, errors.New("findings must be an array")
	}
	for i := range parsed.Findings {
		f := &parsed.Findings[i]
		if !isValidHunterDimension(f.Dimension) {
			return HunterOutput{}, fmt.Errorf("findings[%d].dimension %q is invalid", i, f.Dimension)
		}
		if f.Priority < 0 || f.Priority > 2 {
			return HunterOutput{}, fmt.Errorf("findings[%d].priority %d out of range [0,2]", i, f.Priority)
		}
		if math.IsNaN(f.Confidence) || math.IsInf(f.Confidence, 0) {
			return HunterOutput{}, fmt.Errorf("findings[%d].confidence must be finite", i)
		}
		if strings.TrimSpace(f.File) == "" || strings.TrimSpace(f.Title) == "" || strings.TrimSpace(f.Evidence) == "" {
			return HunterOutput{}, fmt.Errorf("findings[%d] requires non-empty file/title/evidence", i)
		}
		if strings.TrimSpace(f.FailureScenario) == "" {
			return HunterOutput{}, fmt.Errorf("findings[%d].failure_scenario must be non-empty", i)
		}
		if !summaryHasFixTail(f.Summary) {
			return HunterOutput{}, fmt.Errorf("findings[%d].summary must contain Fix: with a non-empty fix scope", i)
		}
		switch f.VerificationLevel {
		case protocol.VerificationLevelNone, protocol.VerificationLevelExistingChecks, protocol.VerificationLevelNewRegressionTest:
		default:
			return HunterOutput{}, fmt.Errorf("findings[%d].verification_level %q is invalid", i, f.VerificationLevel)
		}
		f.FailureScenario = normalizeFailureScenario(f.FailureScenario)
		f.Summary = normalizeLeadFindingSummary(f.Summary)
	}
	return parsed, nil
}

func runWithContractRetry[T any](
	ctx context.Context,
	r protocol.Runner,
	req *protocol.RunRequest,
	stageLabel string,
	validate func(raw []byte) (T, error),
) (res protocol.RunResult, value T, retried bool, err error) {
	first, firstRetried, firstErr := runWithZeroToolFallback(ctx, r, req, stageLabel)
	if firstErr != nil {
		return first, value, firstRetried, firstErr
	}
	raw := extractCleanJSONFromResult(&first)
	value, contractErr := validate(raw)
	if contractErr == nil {
		return first, value, firstRetried, nil
	}

	retryReq := *req
	retryReq.DisableTools = true
	retryReq.MaxTurns = max(1, retryReq.StructuredMaxTurns)
	retryReq.Ephemeral = true
	retryReq.Prompt = req.Prompt + "\n\n[CONTRACT_VALIDATION_ERRORS]\n" + stageLabel +
		" output failed contract validation errors: " + contractErr.Error() +
		"\nRespond with ONLY a valid JSON object matching the required schema and satisfy every contract coverage/evidence requirement."

	var zero T
	retryRes, retryErr := r.Run(ctx, retryReq)
	combined := first
	sumTokens(&combined.Tokens, &retryRes.Tokens)
	combined.Duration += retryRes.Duration
	combined.JSON = retryRes.JSON
	combined.Output = retryRes.Output
	combined.ResumeToken = retryRes.ResumeToken
	if retryErr != nil {
		return combined, zero, true, fmt.Errorf("%s contract retry failed: %w", stageLabel, retryErr)
	}
	raw = extractCleanJSONFromResult(&retryRes)
	if schemaErr := runner.ValidateJSONSchema(raw, req.JSONSchema); schemaErr != nil {
		return combined, zero, true, fmt.Errorf("%s contract retry schema validation failed: %w", stageLabel, schemaErr)
	}
	value, contractErr = validate(raw)
	if contractErr != nil {
		return combined, zero, true, fmt.Errorf("%s contract validation failed after retry: %w", stageLabel, contractErr)
	}
	return combined, value, true, nil
}

func clusterMaxPriorityValue(cl *candidateCluster) int {
	if cl == nil {
		return 2
	}
	return cl.MaxPriority
}

func deterministicLeadSeverity(cl *candidateCluster, verdict protocol.LeadVerdict, impact protocol.LeadImpact) protocol.FindingSeverity {
	if verdict == protocol.VerdictConfirmed {
		if clusterMaxPriorityValue(cl) <= 1 {
			return protocol.SeverityBlocking
		}
		return protocol.SeverityAdvisory
	}
	switch impact {
	case protocol.ImpactCrash, protocol.ImpactDataLoss, protocol.ImpactSecurity:
		return protocol.SeverityBlocking
	default:
		return protocol.SeverityAdvisory
	}
}

func guardRefLineCount(plan *ChangePlan, rel string) (int, bool) {
	if plan == nil {
		return 0, false
	}
	var body string
	found := false
	if plan.TreeFS != nil {
		if data, err := fs.ReadFile(plan.TreeFS, rel); err == nil {
			body = string(data)
			found = true
		} else if info, statErr := fs.Stat(plan.TreeFS, rel); statErr == nil && !info.IsDir() {
			body = ""
			found = true
		}
	}
	if !found && plan.TreeFS == nil && strings.TrimSpace(plan.RepoRoot) != "" {
		if data, err := os.ReadFile(filepath.Join(filepath.Clean(plan.RepoRoot), filepath.FromSlash(rel))); err == nil {
			body = string(data)
			found = true
		}
	}
	if !found {
		return 0, false
	}
	if body == "" {
		return 1, true
	}
	return strings.Count(body, "\n") + 1, true
}

func parseGuardRefPathLine(raw string) (rel string, line int, err error) {
	trimmed := strings.TrimSpace(raw)
	idx := strings.LastIndex(trimmed, ":")
	if idx <= 0 || idx == len(trimmed)-1 {
		return "", 0, fmt.Errorf("guard_ref %q must use path:line syntax", raw)
	}
	p := trimmed[:idx]
	lineStr := trimmed[idx+1:]
	parsedLine, parseErr := strconv.Atoi(lineStr)
	if parseErr != nil || parsedLine <= 0 {
		return "", 0, fmt.Errorf("guard_ref %q line must be a positive integer", raw)
	}
	norm := normalizeRepoPath(p)
	if norm == "" || strings.HasPrefix(norm, "..") || strings.HasPrefix(norm, "/") {
		return "", 0, fmt.Errorf("guard_ref %q path must be repo-relative", raw)
	}
	return norm, parsedLine, nil
}

func isChangedPlanPath(plan *ChangePlan, rel string) bool {
	if plan == nil {
		return false
	}
	for _, raw := range plan.ChangedFiles {
		if normalizeRepoPath(raw) == rel {
			return true
		}
	}
	return false
}

func isUnchangedADROrSpecPath(plan *ChangePlan, rel, kind string) bool {
	if plan == nil || isChangedPlanPath(plan, rel) {
		return false
	}
	lower := strings.ToLower(rel)
	if kind == "adr" {
		if slices.Contains(plan.CanonicalDocs.ADRs, rel) {
			return true
		}
		return strings.HasPrefix(lower, "docs/adr/") || strings.Contains(lower, "/docs/adr/")
	}
	if slices.Contains(plan.SpecPaths, rel) {
		return true
	}
	return strings.HasPrefix(lower, "docs/specs/") || strings.Contains(lower, "/docs/specs/") || strings.HasSuffix(lower, "/spec.md") || lower == "spec.md"
}

func validateGuardRef(plan *ChangePlan, basis protocol.RefutationBasis, raw string) error {
	if basis == protocol.RefutationBasisNoMechanism {
		return nil
	}
	if basis != protocol.RefutationBasisGuardLine && basis != protocol.RefutationBasisTypeGuarantee && basis != protocol.RefutationBasisADRQuote {
		return fmt.Errorf("invalid refutation basis %q", basis)
	}
	ref := strings.TrimSpace(raw)
	if ref == "" {
		return fmt.Errorf("guard_ref is required for basis %q", basis)
	}
	if rest, ok := strings.CutPrefix(ref, "adr:"); ok {
		rel, line, err := parseGuardRefPathLine(rest)
		if err != nil {
			return fmt.Errorf("adr guard_ref: %w", err)
		}
		if !isUnchangedADROrSpecPath(plan, rel, "adr") {
			return fmt.Errorf("adr guard_ref %q must reference an unchanged ADR path", ref)
		}
		count, exists := guardRefLineCount(plan, rel)
		if !exists || line > count {
			return fmt.Errorf("adr guard_ref %q line %d outside file (%d lines)", ref, line, count)
		}
		return nil
	}
	if rest, ok := strings.CutPrefix(ref, "spec:"); ok {
		rel, line, err := parseGuardRefPathLine(rest)
		if err != nil {
			return fmt.Errorf("spec guard_ref: %w", err)
		}
		if !isUnchangedADROrSpecPath(plan, rel, "spec") {
			return fmt.Errorf("spec guard_ref %q must reference an unchanged Spec path", ref)
		}
		count, exists := guardRefLineCount(plan, rel)
		if !exists || line > count {
			return fmt.Errorf("spec guard_ref %q line %d outside file (%d lines)", ref, line, count)
		}
		return nil
	}
	if strings.Contains(ref, "://") {
		return fmt.Errorf("guard_ref %q must use path:line syntax", raw)
	}
	rel, line, err := parseGuardRefPathLine(ref)
	if err != nil {
		return err
	}
	count, exists := guardRefLineCount(plan, rel)
	if !exists {
		return fmt.Errorf("guard_ref %q references missing file %q", raw, rel)
	}
	if line > count {
		return fmt.Errorf("guard_ref %q line %d outside file (%d lines)", raw, line, count)
	}
	return nil
}

var (
	leadNewFindingRequiredKeys = []string{"lenses", "severity", fieldFile, fieldStartLine, fieldEndLine, fieldTitle, "summary", "failure_scenario", "verdict", "impact", "source_cluster_ids", "evidence", "rule_or_spec_ref", "requires_verification", "verification_level"}
	leadRefutationRequiredKeys = []string{"cluster_id", fieldFile, fieldStartLine, fieldEndLine, fieldTitle, "reason", "basis"}
	leadMergeRequiredKeys      = []string{"target_cluster_id", "target_title", "source_cluster_ids", "mechanism_same", "trigger_same", "fix_same"}
	leadSuppressedRequiredKeys = []string{"cluster_id", "precedent_id", "lens", "reason"}
)

//nolint:gocognit,gocyclo // full coverage/guard_ref/merge contract validation is intentionally explicit
func validateAndNormalizeLeadRaw(raw []byte, plan *ChangePlan, batch []candidateCluster) (protocol.LeadRound1Output, error) {
	if err := checkRequiredObjectKeys(raw, []string{"new_findings", "refutations", "merges", "suppressed_by_precedent"}); err != nil {
		return protocol.LeadRound1Output{}, err
	}
	checks := []struct {
		key      string
		required []string
	}{
		{"new_findings", leadNewFindingRequiredKeys},
		{"refutations", leadRefutationRequiredKeys},
		{"merges", leadMergeRequiredKeys},
		{"suppressed_by_precedent", leadSuppressedRequiredKeys},
	}
	for _, chk := range checks {
		if err := checkArrayObjectRequiredKeys(raw, chk.key, chk.required); err != nil {
			return protocol.LeadRound1Output{}, err
		}
	}
	var parsed protocol.LeadRound1Output
	if err := json.Unmarshal(bytes.TrimSpace(raw), &parsed); err != nil {
		return protocol.LeadRound1Output{}, fmt.Errorf("decode lead round1 JSON: %w", err)
	}
	if parsed.NewFindings == nil || parsed.Refutations == nil || parsed.Merges == nil || parsed.SuppressedByPrecedent == nil {
		return protocol.LeadRound1Output{}, errors.New("all four top-level arrays are required")
	}
	clusterMap := make(map[string]*candidateCluster, len(batch))
	inputIDs := make([]string, 0, len(batch))
	clusterIndex := make(map[string]int, len(batch))
	for i := range batch {
		cl := &batch[i]
		if cl.ID == "" {
			continue
		}
		if _, dup := clusterMap[cl.ID]; dup {
			return protocol.LeadRound1Output{}, fmt.Errorf("duplicate input cluster ID %q", cl.ID)
		}
		clusterMap[cl.ID] = cl
		clusterIndex[cl.ID] = i
		inputIDs = append(inputIDs, cl.ID)
	}
	slices.Sort(inputIDs)

	// Validate findings and collect anchor set A.
	anchors := make([]string, len(parsed.NewFindings))
	anchorCounts := make(map[string]int)
	normalizedFindings := make([]protocol.LeadNewFinding, len(parsed.NewFindings))
	for i := range parsed.NewFindings {
		f := parsed.NewFindings[i]
		if len(f.SourceClusterIDs) != 1 || strings.TrimSpace(f.SourceClusterIDs[0]) == "" {
			return protocol.LeadRound1Output{}, fmt.Errorf("new_findings[%d].source_cluster_ids must contain exactly one anchor cluster ID", i)
		}
		anchor := strings.TrimSpace(f.SourceClusterIDs[0])
		cl, ok := clusterMap[anchor]
		if !ok {
			return protocol.LeadRound1Output{}, fmt.Errorf("new_findings[%d].source_cluster_ids references unknown cluster %q", i, anchor)
		}
		if !f.Verdict.Valid() {
			return protocol.LeadRound1Output{}, fmt.Errorf("new_findings[%d].verdict %q is invalid", i, f.Verdict)
		}
		if !f.Impact.Valid() {
			return protocol.LeadRound1Output{}, fmt.Errorf("new_findings[%d].impact %q is invalid", i, f.Impact)
		}
		if strings.TrimSpace(f.FailureScenario) == "" {
			return protocol.LeadRound1Output{}, fmt.Errorf("new_findings[%d].failure_scenario must be non-empty", i)
		}
		if !summaryHasFixTail(f.Summary) {
			return protocol.LeadRound1Output{}, fmt.Errorf("new_findings[%d].summary must contain Fix: with a non-empty fix scope", i)
		}
		if strings.TrimSpace(f.File) == "" || strings.TrimSpace(f.Title) == "" || strings.TrimSpace(f.Evidence) == "" {
			return protocol.LeadRound1Output{}, fmt.Errorf("new_findings[%d] requires non-empty file/title/evidence", i)
		}
		switch f.VerificationLevel {
		case protocol.VerificationLevelNone, protocol.VerificationLevelExistingChecks, protocol.VerificationLevelNewRegressionTest:
		default:
			return protocol.LeadRound1Output{}, fmt.Errorf("new_findings[%d].verification_level %q is invalid", i, f.VerificationLevel)
		}
		if f.Severity != protocol.SeverityBlocking && f.Severity != protocol.SeverityAdvisory {
			return protocol.LeadRound1Output{}, fmt.Errorf("new_findings[%d].severity %q is invalid", i, f.Severity)
		}
		wantSeverity := deterministicLeadSeverity(cl, f.Verdict, f.Impact)
		if f.Severity != wantSeverity {
			return protocol.LeadRound1Output{}, fmt.Errorf("new_findings[%d].severity %q does not match deterministic normalization %q", i, f.Severity, wantSeverity)
		}
		anchors[i] = anchor
		anchorCounts[anchor]++
		normalizedFindings[i] = f
	}

	// Validate refutations and collect set R.
	refuted := make(map[string]struct{}, len(parsed.Refutations))
	for i := range parsed.Refutations {
		r := &parsed.Refutations[i]
		cid := strings.TrimSpace(r.ClusterID)
		if cid == "" {
			return protocol.LeadRound1Output{}, fmt.Errorf("refutations[%d].cluster_id is required", i)
		}
		if _, ok := clusterMap[cid]; !ok {
			return protocol.LeadRound1Output{}, fmt.Errorf("refutations[%d].cluster_id %q is unknown in this batch", i, cid)
		}
		if _, dup := refuted[cid]; dup {
			return protocol.LeadRound1Output{}, fmt.Errorf("refutations duplicate cluster %q", cid)
		}
		if strings.TrimSpace(r.File) == "" || strings.TrimSpace(r.Title) == "" || strings.TrimSpace(r.Reason) == "" {
			return protocol.LeadRound1Output{}, fmt.Errorf("refutations[%d] requires non-empty file/title/reason", i)
		}
		if r.StartLine <= 0 || r.EndLine < r.StartLine {
			return protocol.LeadRound1Output{}, fmt.Errorf("refutations[%d] has invalid line range %d-%d", i, r.StartLine, r.EndLine)
		}
		if !r.Basis.Valid() {
			return protocol.LeadRound1Output{}, fmt.Errorf("refutations[%d].basis %q is invalid", i, r.Basis)
		}
		if err := validateGuardRef(plan, r.Basis, r.GuardRef); err != nil {
			return protocol.LeadRound1Output{}, fmt.Errorf("refutations[%d]: %w", i, err)
		}
		refuted[cid] = struct{}{}
	}

	// Validate merges and collect set M (plus target mapping).
	mergedSources := make(map[string]struct{})
	mergesByTarget := make(map[string][]protocol.LeadMerge)
	for i := range parsed.Merges {
		m := &parsed.Merges[i]
		target := strings.TrimSpace(m.TargetClusterID)
		if target == "" {
			return protocol.LeadRound1Output{}, fmt.Errorf("merges[%d].target_cluster_id is required", i)
		}
		if _, ok := clusterMap[target]; !ok {
			return protocol.LeadRound1Output{}, fmt.Errorf("merges[%d].target_cluster_id %q is unknown in this batch", i, target)
		}
		if strings.TrimSpace(m.TargetTitle) == "" {
			return protocol.LeadRound1Output{}, fmt.Errorf("merges[%d].target_title is required", i)
		}
		if len(m.SourceClusterIDs) == 0 {
			return protocol.LeadRound1Output{}, fmt.Errorf("merges[%d].source_cluster_ids must be non-empty", i)
		}
		if !m.MechanismSame || !m.TriggerSame || !m.FixSame {
			return protocol.LeadRound1Output{}, fmt.Errorf("merges[%d] requires mechanism_same, trigger_same and fix_same all true", i)
		}
		seenInEntry := make(map[string]struct{}, len(m.SourceClusterIDs))
		for j := range m.SourceClusterIDs {
			src := strings.TrimSpace(m.SourceClusterIDs[j])
			if src == "" {
				return protocol.LeadRound1Output{}, fmt.Errorf("merges[%d].source_cluster_ids[%d] is empty", i, j)
			}
			if src == target {
				return protocol.LeadRound1Output{}, fmt.Errorf("merges[%d] source_cluster_ids must not include target %q", i, target)
			}
			if _, ok := clusterMap[src]; !ok {
				return protocol.LeadRound1Output{}, fmt.Errorf("merges[%d].source_cluster_ids includes unknown cluster %q", i, src)
			}
			if _, dup := seenInEntry[src]; dup {
				return protocol.LeadRound1Output{}, fmt.Errorf("merges[%d] duplicate source cluster %q", i, src)
			}
			if _, dup := mergedSources[src]; dup {
				return protocol.LeadRound1Output{}, fmt.Errorf("merge source cluster %q appears more than once", src)
			}
			seenInEntry[src] = struct{}{}
			mergedSources[src] = struct{}{}
		}
		if anchorCounts[target] == 0 {
			return protocol.LeadRound1Output{}, fmt.Errorf("merges[%d].target_cluster_id %q must resolve to a retained anchor Finding", i, target)
		}
		if anchorCounts[target] != 1 {
			return protocol.LeadRound1Output{}, fmt.Errorf("merges[%d].target_cluster_id %q resolves to %d Findings; split anchors cannot be merge targets", i, target, anchorCounts[target])
		}
		mergesByTarget[target] = append(mergesByTarget[target], *m)
	}

	// Validate suppressed_by_precedent and collect set S.
	suppressedSet := make(map[string]struct{}, len(parsed.SuppressedByPrecedent))
	for i := range parsed.SuppressedByPrecedent {
		sup := &parsed.SuppressedByPrecedent[i]
		cid := strings.TrimSpace(sup.ClusterID)
		if cid == "" {
			return protocol.LeadRound1Output{}, fmt.Errorf("suppressed_by_precedent[%d].cluster_id is required", i)
		}
		if _, ok := clusterMap[cid]; !ok {
			return protocol.LeadRound1Output{}, fmt.Errorf("suppressed_by_precedent[%d].cluster_id %q is unknown in this batch", i, cid)
		}
		if strings.TrimSpace(sup.PrecedentID) == "" || strings.TrimSpace(sup.Lens) == "" || strings.TrimSpace(sup.Reason) == "" {
			return protocol.LeadRound1Output{}, fmt.Errorf("suppressed_by_precedent[%d] requires non-empty precedent_id/lens/reason", i)
		}
		if _, dup := suppressedSet[cid]; dup {
			return protocol.LeadRound1Output{}, fmt.Errorf("suppressed_by_precedent duplicate cluster %q", cid)
		}
		suppressedSet[cid] = struct{}{}
	}

	// Terminal sets must be pairwise disjoint and cover every input cluster exactly once.
	anchorSet := make(map[string]struct{}, len(anchorCounts))
	for a := range anchorCounts {
		anchorSet[a] = struct{}{}
	}
	for _, cid := range inputIDs {
		categories := 0
		if _, ok := anchorSet[cid]; ok {
			categories++
		}
		if _, ok := refuted[cid]; ok {
			categories++
		}
		if _, ok := mergedSources[cid]; ok {
			categories++
		}
		if _, ok := suppressedSet[cid]; ok {
			categories++
		}
		if categories == 0 {
			return protocol.LeadRound1Output{}, fmt.Errorf("input cluster %q is not covered by new_findings/refutations/merges/suppressed_by_precedent", cid)
		}
		if categories > 1 {
			return protocol.LeadRound1Output{}, fmt.Errorf("input cluster %q is assigned to multiple terminal categories", cid)
		}
	}
	// Explicitly ensure a merge target is not also folded/refuted/suppressed.
	for target := range mergesByTarget {
		if _, ok := refuted[target]; ok {
			return protocol.LeadRound1Output{}, fmt.Errorf("merge target cluster %q is also refuted", target)
		}
		if _, ok := mergedSources[target]; ok {
			return protocol.LeadRound1Output{}, fmt.Errorf("merge target cluster %q is also a merge source", target)
		}
		if _, ok := suppressedSet[target]; ok {
			return protocol.LeadRound1Output{}, fmt.Errorf("merge target cluster %q is also suppressed_by_precedent", target)
		}
	}

	// Normalize findings and fold merged source metadata into the unique target finding.
	finalFindings := make([]protocol.LeadNewFinding, 0, len(normalizedFindings))
	for i := range normalizedFindings {
		f := normalizedFindings[i]
		anchor := anchors[i]
		metaClusterIDs := []string{anchor}
		if merges, ok := mergesByTarget[anchor]; ok {
			for j := range merges {
				for _, src := range merges[j].SourceClusterIDs {
					metaClusterIDs = append(metaClusterIDs, strings.TrimSpace(src))
				}
			}
		}
		metas := make([]*candidateCluster, 0, len(metaClusterIDs))
		for _, cid := range metaClusterIDs {
			if cl := clusterMap[cid]; cl != nil {
				metas = append(metas, cl)
			}
		}
		f.SourceClusterIDs = []string{anchor}
		f.FailureScenario = normalizeFailureScenario(f.FailureScenario)
		f.Summary = normalizeLeadFindingSummary(f.Summary)
		f.Title = normalizeLeadFindingTitle(f.Title)
		f.Severity = deterministicLeadSeverity(clusterMap[anchor], f.Verdict, f.Impact)
		f.SourceHunters = mergeClusterHunters(metas)
		minPriority, maxConfidence := mergeClusterPriorityConfidence(metas)
		priorityCopy := minPriority
		confidenceCopy := maxConfidence
		f.ClusterMaxPriority = &priorityCopy
		f.ClusterMaxConfidence = &confidenceCopy
		finalFindings = append(finalFindings, f)
	}
	parsed.NewFindings = finalFindings
	// Normalize suppressed entries without dropping cluster_id traceability.
	out := protocol.LeadRound1Output{
		NewFindings:           finalFindings,
		Refutations:           append([]protocol.LeadRefutation(nil), parsed.Refutations...),
		Merges:                append([]protocol.LeadMerge(nil), parsed.Merges...),
		SuppressedByPrecedent: append([]protocol.SuppressedFinding(nil), parsed.SuppressedByPrecedent...),
	}
	for i := range out.SuppressedByPrecedent {
		out.SuppressedByPrecedent[i].Reason = truncateRunes(collapseWhitespace(out.SuppressedByPrecedent[i].Reason), 120)
	}
	_ = clusterIndex
	return out, nil
}

func mergeClusterHunters(metas []*candidateCluster) []string {
	var out []string
	for _, cl := range metas {
		for _, h := range cl.Hunters {
			if trimmed := strings.TrimSpace(h); trimmed != "" && !slices.Contains(out, trimmed) {
				out = append(out, trimmed)
			}
		}
	}
	slices.Sort(out)
	return out
}

func mergeClusterPriorityConfidence(metas []*candidateCluster) (minPriority int, maxConfidence float64) {
	minPriority = 2
	maxConfidence = 0.0
	if len(metas) == 0 {
		return minPriority, maxConfidence
	}
	for i, cl := range metas {
		if cl.MaxPriority < minPriority || i == 0 {
			minPriority = cl.MaxPriority
		}
		if cl.MaxConfidence > maxConfidence {
			maxConfidence = cl.MaxConfidence
		}
	}
	return minPriority, maxConfidence
}

func truncateRunes(raw string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	runes := []rune(raw)
	if len(runes) <= maxRunes {
		return raw
	}
	return string(runes[:maxRunes])
}
