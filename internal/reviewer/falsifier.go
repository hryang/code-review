package reviewer

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/diffpack"
	"github.com/hryang/code-review/internal/pricing"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/telemetry"
)

const (
	falsifierMaxClustersPerBatch = 15
	falsifierMaxBatchEffBytes    = 64 * kib
	falsifierExcerptPadLines     = 15
	empiricalClusterID           = "C-EMPIRICAL"
)

type falsifierStageResult struct {
	Output              protocol.LeadRound1Output
	ResumeToken         string
	InputTokens         int64
	OutputTokens        int64
	CostUSD             float64
	CostAccuracy        protocol.CostAccuracy
	Invocations         []protocol.InvocationUsage
	Batches             []falsifierBatchResult
	SyntheticClusters   int
	SyntheticCandidates int
}

type falsifierBatchResult struct {
	Clusters []candidateCluster
	Output   protocol.LeadRound1Output
}

func (o *Orchestrator) runFalsifier(
	ctx context.Context,
	cfg *config.Config,
	plan *ChangePlan,
	gate *gateResult,
	verifyOut *VerificationOutcome,
	rec *telemetry.Recorder,
	structuredTurns int,
) (falsifierStageResult, error) {
	out := falsifierStageResult{
		Output: protocol.LeadRound1Output{
			NewFindings:           []protocol.LeadNewFinding{},
			Refutations:           []protocol.LeadRefutation{},
			Merges:                []protocol.LeadMerge{},
			SuppressedByPrecedent: slices.Clone(gate.Suppressed),
		},
		Batches: []falsifierBatchResult{},
	}

	if len(gate.Clusters) == 0 && !hasEmpiricalFailure(verifyOut) {
		return out, nil
	}

	runnerName, model, price := resolveLeadModel(cfg)
	r, err := o.runnerFactory(runnerName)
	if err != nil {
		return out, fmt.Errorf("falsifier init runner %q: %w", runnerName, err)
	}

	batches := batchClusters(gate.Clusters, plan)
	if hasEmpiricalFailure(verifyOut) {
		synthetic := synthesizeEmpiricalCluster(verifyOut)
		out.SyntheticClusters = 1
		out.SyntheticCandidates = 1
		if len(batches) == 0 {
			batches = [][]candidateCluster{{synthetic}}
		} else {
			batches[0] = append(batches[0], synthetic)
		}
	}
	if len(batches) == 0 {
		batches = [][]candidateCluster{{}}
	}

	for idx, batch := range batches {
		prompt := buildFalsifierPrompt(plan, batch, verifyOut, idx+1, len(batches))
		req := protocol.RunRequest{
			Role:               leadRoleName,
			WorkDir:            plan.RepoRoot,
			SandboxMode:        protocol.SandboxRepoReadOnly,
			Prompt:             prompt,
			JSONSchema:         LeadRound1JSONSchema,
			Model:              model,
			Effort:             protocol.ReasoningEffortHigh,
			MaxTurns:           falsifierMaxTurns,
			DisableTools:       false,
			Ephemeral:          true,
			StructuredMaxTurns: normalizedStructuredTurns(structuredTurns),
		}
		batchCopy := append([]candidateCluster(nil), batch...)

		start := o.now()
		res, parsed, retried, runErr := runWithContractRetry(ctx, r, &req, leadRoleName,
			func(raw []byte) (protocol.LeadRound1Output, error) {
				return validateAndNormalizeLeadRaw(raw, plan, batchCopy)
			})
		dur := res.Duration
		if dur <= 0 {
			dur = o.now().Sub(start)
		}
		tokens := finalizeInvocationTokens(cfg, pricing.TierHeavy, runnerName, model, price, res.Tokens)
		out.InputTokens += tokens.InputTokens
		out.OutputTokens += tokens.OutputTokens
		out.CostUSD += tokens.CostUSD
		out.CostAccuracy = mergeReviewCostAccuracy(out.CostAccuracy, tokens.CostAccuracy)
		status := classifyTelemetryRunnerStatus(runErr, retried)
		out.Invocations = append(out.Invocations, protocol.InvocationUsage{
			Role:         leadRoleName,
			Runner:       runnerName,
			Model:        model,
			InputTokens:  tokens.InputTokens,
			OutputTokens: tokens.OutputTokens,
			CostUSD:      tokens.CostUSD,
			CostAccuracy: tokens.CostAccuracy,
			CostKnown:    tokens.CostAccuracy != "" || tokens.InputTokens > 0 || tokens.OutputTokens > 0,
			Status:       string(status),
		})

		rawCount, validCount, clusterCount := gate.RawCount, gate.ValidCount, len(batch)
		payload := telemetry.RunnerInvocationPayload{
			Role:                leadRoleName,
			LensSource:          telemetry.LensSourceNA,
			SandboxMode:         protocol.SandboxRepoReadOnly,
			Runner:              runnerName,
			Model:               model,
			Status:              status,
			DurationMs:          dur.Milliseconds(),
			PromptBytes:         int64(len(prompt)),
			OutputBytes:         int64(len(res.JSON) + len(res.Output)),
			LensTier:            pricing.TierHeavy,
			LeadRawCandidates:   &rawCount,
			LeadValidCandidates: &validCount,
			LeadClusters:        &clusterCount,
		}
		fillTokenTelemetry(&payload, &tokens)
		rec.RecordRunnerInvocation(plan.SessionID, 1, &payload)

		if runErr != nil {
			return out, fmt.Errorf("falsifier batch %d failed: %w", idx+1, runErr)
		}

		out.Output.NewFindings = append(out.Output.NewFindings, parsed.NewFindings...)
		out.Output.Refutations = append(out.Output.Refutations, parsed.Refutations...)
		out.Output.Merges = append(out.Output.Merges, parsed.Merges...)
		out.Output.SuppressedByPrecedent = append(out.Output.SuppressedByPrecedent, parsed.SuppressedByPrecedent...)
		out.Batches = append(out.Batches, falsifierBatchResult{Clusters: batchCopy, Output: parsed})
		if res.ResumeToken != "" {
			out.ResumeToken = res.ResumeToken
		}
	}
	return out, nil
}

func resolveLeadModel(cfg *config.Config) (runnerName, model string, price *pricing.Rates) {
	runnerName = strings.TrimSpace(cfg.LeadReviewer.Runner)
	model = strings.TrimSpace(cfg.LeadReviewer.Model)
	if runnerName == "" {
		runnerName = cfg.Models.Heavy.Runner
	}
	if model == "" {
		model = cfg.Models.Heavy.Model
	}
	return runnerName, model, cfg.Models.Heavy.Pricing
}

func hasEmpiricalFailure(out *VerificationOutcome) bool {
	if out == nil || out.Mode == protocol.VerificationModeStaticReadOnlyFallback || out.EnvUnavailable {
		return false
	}
	lower := strings.ToLower(out.Report)
	return strings.Contains(lower, "verification_status: fail") || strings.Contains(lower, "verification_status:fail")
}

var empiricalFileLineRE = regexp.MustCompile(`([A-Za-z0-9_./\-]+\.[A-Za-z0-9]+):(\d+)`)

func synthesizeEmpiricalCluster(out *VerificationOutcome) candidateCluster {
	report := ""
	if out != nil {
		report = strings.TrimSpace(out.Report)
	}
	file := lensIDVerification
	line := 1
	if m := empiricalFileLineRE.FindStringSubmatch(report); len(m) == 3 {
		if rel := normalizeRepoPath(m[1]); rel != "" {
			file = rel
		}
		if n, err := strconvAtoiPositive(m[2]); err == nil {
			line = n
		}
	}
	scenario := normalizeFailureScenario(report)
	if scenario == "" {
		scenario = "verification_status: fail"
	}
	summary := "Empirical verification failed. Fix: preserve the failing verification scenario and restore the broken invariant before close."
	summary = normalizeLeadFindingSummary(summary)
	cand := hunterCandidate{
		Dimension:         lensIDVerification,
		Priority:          1,
		Confidence:        1.0,
		File:              file,
		StartLine:         line,
		EndLine:           line,
		Title:             "Empirical verification failure",
		Summary:           summary,
		FailureScenario:   scenario,
		Evidence:          truncateRunes(report, 500),
		RuleOrSpecRef:     "",
		VerificationLevel: protocol.VerificationLevelExistingChecks,
		HunterID:          lensIDVerification,
		RunnerName:        lensIDVerification,
		Model:             "",
		LCUID:             "",
		LCUKind:           LCUHeavy,
	}
	return candidateCluster{
		ID:            empiricalClusterID,
		Package:       packageDirOf(file),
		File:          file,
		StartLine:     line,
		EndLine:       line,
		MaxPriority:   1,
		MaxConfidence: 1.0,
		Dimensions:    []string{lensIDVerification},
		Hunters:       []string{lensIDVerification},
		Findings:      []hunterCandidate{cand},
	}
}

func strconvAtoiPositive(raw string) (int, error) {
	var n int
	if _, err := fmt.Sscanf(raw, "%d", &n); err != nil || n <= 0 {
		return 0, errors.New("not a positive integer")
	}
	return n, nil
}

func batchClusters(clusters []candidateCluster, plan *ChangePlan) [][]candidateCluster {
	if len(clusters) == 0 {
		return nil
	}
	var batches [][]candidateCluster
	var cur []candidateCluster
	curEff := 0
	for i := range clusters {
		cl := clusters[i]
		eff := diffpack.EffectivePromptBytes(renderClusterBlock(&cl)) +
			diffpack.EffectivePromptBytes(readLineExcerpt(plan, cl.File, cl.StartLine, cl.EndLine))
		if len(cur) > 0 && (len(cur) >= falsifierMaxClustersPerBatch || curEff+eff > falsifierMaxBatchEffBytes) {
			batches = append(batches, cur)
			cur = nil
			curEff = 0
		}
		cur = append(cur, cl)
		curEff += eff
	}
	if len(cur) > 0 {
		batches = append(batches, cur)
	}
	return batches
}

func buildFalsifierPrompt(
	plan *ChangePlan,
	batch []candidateCluster,
	verifyOut *VerificationOutcome,
	batchIdx, batchTotal int,
) string {
	var b strings.Builder
	fmt.Fprintf(&b, "<cr_falsifier version=\"3\" batch=\"%d/%d\">\n", batchIdx, batchTotal)
	b.WriteString("You are the hostile tri-state Counterexample Falsifier (Lead Reviewer) in cr v2.\n")
	b.WriteString("TRI-STATE ADJUDICATION CONTRACT (CONFIRMED / PLAUSIBLE / REFUTED):\n")
	b.WriteString("1. CONFIRMED: keep only when the failure path is concretely reachable in changed or re-exposed code; severity = blocking for source cluster P0/P1, advisory for P2.\n")
	b.WriteString("2. PLAUSIBLE: keep (do NOT drop) when the defect mechanism genuinely exists and is unguarded in source but depends on runtime timing/crash window/config; severity = blocking when impact is crash/data_loss/security, otherwise advisory.\n")
	b.WriteString("3. REFUTED: drop only with verifiable evidence in refutations[]: basis guard_line|type_guarantee|adr_quote requires guard_ref strictly as path:line, adr:path:line or spec:path:line with valid existing line(s); basis no_mechanism covers pure speculation with no code mechanism and may leave guard_ref empty.\n")
	b.WriteString("4. INDEPENDENT ROOT CAUSES: split distinct mechanisms even within <=6 lines. Merge ONLY when mechanism_same, trigger_same and fix_same are all true; a merge target_cluster_id must resolve to exactly one retained anchor finding (a split anchor cannot be a target) and source_cluster_ids must not contain target.\n")
	b.WriteString("5. CLOSED COVERAGE CONTRACT: every input <cluster id> in this batch must belong to exactly one terminal set: A = anchors used by new_findings[].source_cluster_ids (each finding has exactly ONE anchor cluster ID; same anchor may back multiple split findings), R = refutations[].cluster_id, M = union of merges[].source_cluster_ids, S = suppressed_by_precedent[].cluster_id (non-empty reason). A, R, M, S must be pairwise disjoint and their union must equal all input cluster IDs. Missing, duplicate, multi-source/new_findings>1 anchor, unknown cluster IDs or all-merge-without-target are contract failures.\n")
	b.WriteString("6. Required finding fields: lenses, severity, file, start_line, end_line, title, summary ending with Fix: and a counterfactual root-cause fix closure (if fixing only the downstream symptom leaves upstream stale state or silent fallback, include that upstream/validation fix), failure_scenario (concrete state/input chain and wrong result, <=300 bytes), verdict, impact (crash|data_loss|security|correctness|maintainability), source_cluster_ids, evidence, rule_or_spec_ref, requires_verification, verification_level. Severity must match deterministic normalization for source cluster MaxPriority + verdict/impact.\n")
	b.WriteString("7. Keep verification_level consistent: none, existing_checks, or new_regression_test; requires_verification = (verification_level != \"none\").\n")
	fmt.Fprintf(&b, "8. Turn budget: MaxTurns=%d. Respond with ONLY a valid JSON object matching LeadRound1JSONSchema (no prose).\n", falsifierMaxTurns)

	if strings.TrimSpace(plan.PrecedentsBlock) != "" {
		b.WriteString("\n")
		b.WriteString(plan.PrecedentsBlock)
	}
	if verifyOut != nil && strings.TrimSpace(verifyOut.Report) != "" {
		b.WriteString("\n<empirical_verification mode=\"")
		b.WriteString(string(verifyOut.Mode))
		b.WriteString("\">\n")
		b.WriteString(capEffectiveText(strings.TrimSpace(verifyOut.Report), 12*kib))
		b.WriteString("\n</empirical_verification>\n")
	}

	b.WriteString("\n<shared_evidence>\n")
	seenExcerpts := make(map[string]bool)
	for i := range batch {
		cl := &batch[i]
		key := fmt.Sprintf("%s:%d-%d", cl.File, max(1, cl.StartLine-falsifierExcerptPadLines), cl.EndLine+falsifierExcerptPadLines)
		if seenExcerpts[key] {
			continue
		}
		seenExcerpts[key] = true
		excerpt := readLineExcerpt(plan, cl.File, cl.StartLine, cl.EndLine)
		if excerpt != "" {
			fmt.Fprintf(&b, "<excerpt file=%q lines=\"%d-%d\">\n%s\n</excerpt>\n",
				cl.File, max(1, cl.StartLine-falsifierExcerptPadLines), cl.EndLine+falsifierExcerptPadLines, excerpt)
		}
	}
	b.WriteString("</shared_evidence>\n")

	b.WriteString("\n<candidate_clusters>\n")
	for i := range batch {
		b.WriteString(renderClusterBlock(&batch[i]))
	}
	b.WriteString("</candidate_clusters>\n")
	b.WriteString("</cr_falsifier>\n")
	return b.String()
}

func renderClusterBlock(cl *candidateCluster) string {
	var b strings.Builder
	fmt.Fprintf(&b, "<cluster id=%q file=%q lines=\"%d-%d\" max_p=\"P%d\" dims=%q cross_family=\"%t\">\n",
		cl.ID, cl.File, cl.StartLine, cl.EndLine, cl.MaxPriority, strings.Join(cl.Dimensions, ","), cl.CrossFamily)
	for i := range cl.Findings {
		f := &cl.Findings[i]
		fmt.Fprintf(&b, "- [%s/P%d/conf=%.2f] %s:%d-%d %s | %s | failure_scenario=%s | evidence=%s | ref=%s\n",
			f.HunterID, f.Priority, f.Confidence, f.File, f.StartLine, f.EndLine,
			collapseWhitespace(f.Title), collapseWhitespace(f.Summary), collapseWhitespace(f.FailureScenario), collapseWhitespace(f.Evidence), f.RuleOrSpecRef)
	}
	b.WriteString("</cluster>\n")
	return b.String()
}

func readLineExcerpt(plan *ChangePlan, rel string, start, end int) string {
	body := readPlanFile(plan.TreeFS, plan.RepoRoot, rel)
	if body == "" {
		return ""
	}
	lines := strings.Split(body, "\n")
	lo := max(1, start-falsifierExcerptPadLines)
	hi := min(len(lines), end+falsifierExcerptPadLines)
	if lo > hi {
		return ""
	}
	var b strings.Builder
	for i := lo; i <= hi; i++ {
		fmt.Fprintf(&b, "%d: %s\n", i, lines[i-1])
	}
	return strings.TrimRight(b.String(), "\n")
}
