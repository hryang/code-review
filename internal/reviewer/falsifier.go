package reviewer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
)

type falsifierStageResult struct {
	Output       protocol.LeadRound1Output
	ResumeToken  string
	InputTokens  int64
	OutputTokens int64
	CostUSD      float64
	CostAccuracy protocol.CostAccuracy
	Invocations  []protocol.InvocationUsage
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
			SuppressedByPrecedent: slices.Clone(gate.Suppressed),
		},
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

		start := o.now()
		res, retried, runErr := runWithZeroToolFallback(ctx, r, &req, leadRoleName)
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

		parsed, decErr := decodeLeadRound1Output(res.JSON, res.Output)
		if decErr != nil {
			return out, fmt.Errorf("falsifier batch %d decode JSON: %w", idx+1, decErr)
		}
		for i := range parsed.NewFindings {
			out.Output.NewFindings = append(out.Output.NewFindings, normalizeLeadNewFinding(&parsed.NewFindings[i]))
		}
		out.Output.SuppressedByPrecedent = append(out.Output.SuppressedByPrecedent, parsed.SuppressedByPrecedent...)
		if res.ResumeToken != "" {
			out.ResumeToken = res.ResumeToken
		}
	}

	mergedCount := len(out.Output.NewFindings)
	_ = mergedCount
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
	fmt.Fprintf(&b, "<cr_falsifier version=\"2\" batch=\"%d/%d\">\n", batchIdx, batchTotal)
	b.WriteString("You are the hostile Counterexample Falsifier (Lead Reviewer) in cr v2.\n")
	b.WriteString("INVERSION-OF-PROOF CONTRACT: Assume each candidate cluster is FALSE or PRE-EXISTING until you prove a concrete, diff-introduced failure path.\n")
	b.WriteString("1. REJECT any candidate that is hypothetical, lacks a concrete trigger in the changed code, attacks an inherent trade-off declared in unchanged ADRs/Spec Out of Scope, or flags untouched pre-existing code without diff-caused breakage.\n")
	b.WriteString("2. KEEP only genuine defects the author would definitely fix. Deduplicate clusters pointing to the same root cause into ONE crisp finding.\n")
	b.WriteString("3. Severity: blocking = real bug, crash, data loss/corruption, security vulnerability, broken contract/invariant, or concrete spec mismatch. advisory = low-risk concrete edge-case or maintainability improvement.\n")
	b.WriteString("4. Keep verification_level consistent: none (docs/comments/mechanical), existing_checks (existing tests/build), or new_regression_test (behavioral bug needing a regression test). Set requires_verification = (verification_level != \"none\").\n")
	b.WriteString("5. Respond with ONLY a valid JSON object matching LeadRound1JSONSchema (no prose).\n")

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
		fmt.Fprintf(&b, "- [%s/P%d/conf=%.2f] %s:%d-%d %s | %s | evidence=%s | ref=%s\n",
			f.HunterID, f.Priority, f.Confidence, f.File, f.StartLine, f.EndLine,
			collapseWhitespace(f.Title), collapseWhitespace(f.Summary), collapseWhitespace(f.Evidence), f.RuleOrSpecRef)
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

func decodeLeadRound1Output(rawJSON []byte, rawOutput string) (protocol.LeadRound1Output, error) {
	raw := extractCleanJSON(rawJSON)
	if len(raw) == 0 {
		raw = extractCleanJSON([]byte(rawOutput))
	}
	if len(raw) == 0 {
		return protocol.LeadRound1Output{}, errors.New("empty falsifier JSON output")
	}
	var parsed protocol.LeadRound1Output
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return protocol.LeadRound1Output{}, err
	}
	return parsed, nil
}

func normalizeLeadNewFinding(f *protocol.LeadNewFinding) protocol.LeadNewFinding {
	out := *f
	out.File = normalizeRepoPath(out.File)
	out.Title = normalizeLeadFindingTitle(out.Title)
	out.Summary = normalizeLeadFindingSummary(out.Summary)
	if out.StartLine <= 0 && out.EndLine > 0 {
		out.StartLine = out.EndLine
	}
	if out.EndLine < out.StartLine {
		out.EndLine = out.StartLine
	}
	if out.Severity != protocol.SeverityBlocking && out.Severity != protocol.SeverityAdvisory {
		out.Severity = protocol.SeverityAdvisory
	}
	out.VerificationLevel, out.RequiresVerification = protocol.NormalizeVerification(out.VerificationLevel, out.RequiresVerification)
	if len(out.Lenses) == 0 {
		out.Lenses = []string{"correctness"}
	}
	return out
}
