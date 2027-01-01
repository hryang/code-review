package reviewer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/memory"
	"github.com/hryang/code-review/internal/pricing"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/telemetry"
)

const replyPromptMaxEff = 32 * kib

func (o *Orchestrator) runReplyStage(
	ctx context.Context,
	cfg *config.Config,
	req *protocol.ReplyRoundRequest,
	precedents []memory.Precedent,
	rec *telemetry.Recorder,
) (protocol.ReplyRoundResult, error) {
	var res protocol.ReplyRoundResult
	res.Output.FindingUpdates = []protocol.LeadFindingUpdate{}
	res.Output.DeltaNewFindings = []protocol.LeadDeltaFinding{}
	res.Output.SuppressedByPrecedent = []protocol.SuppressedFinding{}

	verifyOut := o.maybeRunReplyVerification(ctx, cfg, req, &res)

	if req.VerificationOnly && len(req.Responses) == 0 && verifyOut != nil && verifyOut.Status != ReplyVerifySkipped {
		res.Output.FindingUpdates = buildVerificationOnlyUpdates(req.Findings, verifyOut)
		return res, nil
	}

	runnerName, model, price := resolveLeadModel(cfg)
	r, err := o.runnerFactory(runnerName)
	if err != nil {
		return res, fmt.Errorf("reply init runner %q: %w", runnerName, err)
	}

	prompt := buildReplyPrompt(req, verifyOut, precedents)
	runReq := protocol.RunRequest{
		Role:         leadRoleName,
		WorkDir:      req.RepoRoot,
		SandboxMode:  protocol.SandboxRepoReadOnly,
		Prompt:       prompt,
		JSONSchema:   LeadRound2JSONSchema,
		Model:        model,
		Effort:       protocol.ReasoningEffortHigh,
		MaxTurns:     leadRound2MaxTurns,
		DisableTools: false,
		ResumeToken:  req.ResumeToken,
		Ephemeral:    !cfg.Session.KeepRunnerSessions,
	}

	start := o.now()
	runRes, retried, runErr := runWithZeroToolFallback(ctx, r, &runReq, leadRoleName)
	dur := runRes.Duration
	if dur <= 0 {
		dur = o.now().Sub(start)
	}
	tokens := finalizeInvocationTokens(cfg, pricing.TierHeavy, runnerName, model, price, runRes.Tokens)
	res.TotalInputTokens = tokens.InputTokens
	res.TotalOutputTokens = tokens.OutputTokens

	status := classifyTelemetryRunnerStatus(runErr, retried)
	payload := telemetry.RunnerInvocationPayload{
		Role:        leadRoleName,
		LensSource:  telemetry.LensSourceNA,
		SandboxMode: protocol.SandboxRepoReadOnly,
		Runner:      runnerName,
		Model:       model,
		Status:      status,
		DurationMs:  dur.Milliseconds(),
		PromptBytes: int64(len(prompt)),
		OutputBytes: int64(len(runRes.JSON) + len(runRes.Output)),
		LensTier:    pricing.TierHeavy,
	}
	fillTokenTelemetry(&payload, &tokens)
	rec.RecordRunnerInvocation(req.SessionID, req.Round, &payload)

	if runErr != nil {
		return res, fmt.Errorf("reply falsifier failed: %w", runErr)
	}

	parsed, decErr := decodeLeadRound2Output(runRes.JSON, runRes.Output)
	if decErr != nil {
		return res, fmt.Errorf("reply decode JSON: %w", decErr)
	}

	res.Output = applyReplyPostClamps(req, parsed, verifyOut, rec)
	res.ResumeToken = runRes.ResumeToken
	return res, nil
}

func (o *Orchestrator) maybeRunReplyVerification(
	ctx context.Context,
	cfg *config.Config,
	req *protocol.ReplyRoundRequest,
	res *protocol.ReplyRoundResult,
) *ReplyVerificationOutcome {
	if req.NoExecVerify || o.verificationRunner == nil {
		return nil
	}
	findingFiles := make([]string, 0, len(req.Findings))
	targetScopes := make([]string, 0, len(req.Findings))
	for i := range req.Findings {
		f := &req.Findings[i]
		if f.Status.IsClosed() {
			continue
		}
		if norm := normalizeRepoPath(f.File); norm != "" {
			findingFiles = append(findingFiles, norm)
		}
		target, _ := VerificationScopesForFinding(f)
		if target != "" && !slices.Contains(targetScopes, target) {
			targetScopes = append(targetScopes, target)
		}
	}
	if !req.ForceEmpiricalVerification && len(findingFiles) == 0 && strings.TrimSpace(req.TestVerifyDiff) == "" {
		return nil
	}

	manifest := BuildDiffManifest(req.DeltaDiff, nil)
	changed := make([]string, 0, len(manifest.Files))
	for i := range manifest.Files {
		changed = append(changed, manifest.Files[i].Path)
	}

	out := o.verificationRunner.RunReplyVerification(ctx, &ReplyVerificationRequest{
		RepoRoot:     req.RepoRoot,
		SessionID:    req.SessionID,
		Round:        req.Round,
		TreeSHA:      req.TreeSHA,
		TestDiff:     req.TestVerifyDiff,
		ChangedFiles: changed,
		FindingFiles: findingFiles,
		TargetScopes: targetScopes,
		Config:       cfg.Verification,
	})
	if out.Status == ReplyVerifySkipped {
		return &out
	}

	res.EmpiricalVerificationPerformed = true
	res.EmpiricalVerificationPassed = out.Status == ReplyVerifyPassed
	res.EmpiricalFailure = out.Status == ReplyVerifyFailed || out.HardFailure
	res.UnattributedFailure = out.UnattributedFailure
	res.FailedScopes = slices.Clone(out.FailedScopes)
	res.EmpiricalFailureTargets = slices.Clone(out.FailedScopes)
	// Never synthesize PassedScopes on env_unavailable.
	if out.Status != ReplyVerifyEnvUnavailable {
		res.PassedScopes = slices.Clone(out.PassedScopes)
	}
	return &out
}

func buildVerificationOnlyUpdates(findings []protocol.Finding, out *ReplyVerificationOutcome) []protocol.LeadFindingUpdate {
	updates := make([]protocol.LeadFindingUpdate, 0, len(findings))
	for i := range findings {
		f := &findings[i]
		if f.Status.IsClosed() {
			continue
		}
		next := protocol.FindingStatusPartial
		note := "Empirical verification did not pass for this finding's package scope."
		if out.Status == ReplyVerifyEnvUnavailable {
			note = "Empirical verification environment unavailable; cannot mark fixed."
		} else if VerificationScopesPassed(out, f) && !out.HardFailure {
			next = protocol.FindingStatusFixed
			note = "Empirical package-scoped verification passed."
		}
		updates = append(updates, protocol.LeadFindingUpdate{
			FindingID:    f.ID,
			NextStatus:   next,
			ReviewerNote: note,
		})
	}
	return updates
}

func buildReplyPrompt(req *protocol.ReplyRoundRequest, verifyOut *ReplyVerificationOutcome, precedents []memory.Precedent) string {
	var b strings.Builder
	fmt.Fprintf(&b, "<cr_reply_verifier version=\"2\" round=\"%d\" final_check=\"%t\">\n", req.Round, req.IsFinalCheck)
	b.WriteString("Evaluate author responses against the delta diff, empirical test output, and authority docs.\n")
	b.WriteString("1. Mark fixed ONLY when the root cause in code is resolved AND required verification passed.\n")
	b.WriteString("2. Accept rebut ONLY when backed by concrete code, Spec, or unchanged ADR evidence. Reject hollow rebuttals.\n")
	b.WriteString("3. Emit delta_new_findings ONLY for defects introduced by <delta_diff> (or direct downstream breakage).\n")
	fmt.Fprintf(&b, "4. Turn budget: MaxTurns=%d. Respond with ONLY valid JSON matching LeadRound2JSONSchema.\n", leadRound2MaxTurns)

	b.WriteString("\n<active_findings>\n")
	for i := range req.Findings {
		f := &req.Findings[i]
		fmt.Fprintf(&b, "- %s [%s/%s] %s:%d-%d level=%s title=%q summary=%q\n",
			f.ID, f.Severity, f.Status, f.File, f.StartLine, f.EndLine, f.VerificationLevel, f.Title, f.Summary)
	}
	b.WriteString("</active_findings>\n")

	if len(req.Responses) > 0 {
		b.WriteString("\n<author_responses>\n")
		for i := range req.Responses {
			resp := &req.Responses[i]
			fmt.Fprintf(&b, "- %s action=%s refs=[%s] summary=%q\n",
				resp.FindingID, resp.Action, strings.Join(resp.EvidenceRefs, ","), resp.Summary)
		}
		b.WriteString("</author_responses>\n")
	}

	if verifyOut != nil && strings.TrimSpace(verifyOut.Report) != "" {
		fmt.Fprintf(&b, "\n<empirical_test_report status=%q>\n%s\n</empirical_test_report>\n",
			verifyOut.Status, capEffectiveText(strings.TrimSpace(verifyOut.Report), 8*kib))
	} else if strings.TrimSpace(req.EmpiricalTestReport) != "" {
		b.WriteString("\n<empirical_test_report>\n")
		b.WriteString(capEffectiveText(strings.TrimSpace(req.EmpiricalTestReport), 8*kib))
		b.WriteString("\n</empirical_test_report>\n")
	}

	if len(precedents) > 0 {
		b.WriteString("\n")
		b.WriteString(renderPrecedentsBlock(precedents))
	}
	if strings.TrimSpace(req.DeltaDiff) != "" {
		b.WriteString("\n<delta_diff>\n")
		b.WriteString(capEffectiveText(req.DeltaDiff, 14*kib))
		b.WriteString("\n</delta_diff>\n")
	}
	b.WriteString("</cr_reply_verifier>\n")
	return capEffectiveText(b.String(), replyPromptMaxEff)
}

func decodeLeadRound2Output(rawJSON []byte, rawOutput string) (protocol.LeadRound2Output, error) {
	raw := extractCleanJSON(rawJSON)
	if len(raw) == 0 {
		raw = extractCleanJSON([]byte(rawOutput))
	}
	if len(raw) == 0 {
		return protocol.LeadRound2Output{}, errors.New("empty reply JSON output")
	}
	var parsed protocol.LeadRound2Output
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return protocol.LeadRound2Output{}, err
	}
	return parsed, nil
}

func applyReplyPostClamps(
	req *protocol.ReplyRoundRequest,
	parsed protocol.LeadRound2Output,
	verifyOut *ReplyVerificationOutcome,
	rec *telemetry.Recorder,
) protocol.LeadRound2Output {
	findingByID := make(map[string]*protocol.Finding, len(req.Findings))
	for i := range req.Findings {
		findingByID[req.Findings[i].ID] = &req.Findings[i]
	}
	respByID := make(map[string]*protocol.FindingResponse, len(req.Responses))
	for i := range req.Responses {
		respByID[req.Responses[i].FindingID] = &req.Responses[i]
	}

	out := protocol.LeadRound2Output{
		FindingUpdates:        make([]protocol.LeadFindingUpdate, 0, len(parsed.FindingUpdates)),
		DeltaNewFindings:      []protocol.LeadDeltaFinding{},
		SuppressedByPrecedent: slices.Clone(parsed.SuppressedByPrecedent),
	}

	for i := range parsed.FindingUpdates {
		u := parsed.FindingUpdates[i]
		f := findingByID[u.FindingID]
		resp := respByID[u.FindingID]
		clampFindingUpdate(&u, f, resp, req, verifyOut, rec)
		out.FindingUpdates = append(out.FindingUpdates, u)
	}

	hunks, deleted, symbols := indexDiffCausality(req.DeltaDiff)
	changed := make(map[string]bool, len(hunks)+len(deleted))
	for k := range hunks {
		changed[k] = true
	}
	for k := range deleted {
		changed[k] = true
	}
	for i := range parsed.DeltaNewFindings {
		df := normalizeLeadDeltaFinding(&parsed.DeltaNewFindings[i])
		onDelta := isOnDiff(df.File, df.StartLine, df.EndLine, hunks, changed, deleted[df.File])
		if !onDelta && !df.IsDownstreamBreakage {
			rec.RecordGuardrail(req.SessionID, req.Round, telemetry.GuardrailPayload{
				Guardrail: telemetry.GuardrailDeltaScopeLockFiltered,
				Count:     1,
			})
			continue
		}
		if !onDelta && df.IsDownstreamBreakage {
			cand := hunterCandidate{File: df.File, Title: df.Title, Summary: df.Summary, Evidence: df.Evidence}
			if len(changed) > 0 && !citesDiffCausality(&cand, changed, symbols) {
				rec.RecordGuardrail(req.SessionID, req.Round, telemetry.GuardrailPayload{
					Guardrail: telemetry.GuardrailDeltaScopeLockFiltered,
					Count:     1,
				})
				continue
			}
		}
		out.DeltaNewFindings = append(out.DeltaNewFindings, df)
	}

	return out
}

func clampFindingUpdate(
	u *protocol.LeadFindingUpdate,
	f *protocol.Finding,
	resp *protocol.FindingResponse,
	req *protocol.ReplyRoundRequest,
	verifyOut *ReplyVerificationOutcome,
	rec *telemetry.Recorder,
) {
	if u.NextStatus == protocol.FindingStatusRebuttalAccepted && resp != nil && resp.Action == protocol.ReplyActionRebut {
		if len(resp.EvidenceRefs) == 0 && !hasConcreteEvidenceRef(resp.Summary) {
			u.NextStatus = protocol.FindingStatusOpen
			u.ReviewerNote = strings.TrimSpace(u.ReviewerNote + " [clamped: hollow rebuttal lacks evidence_refs]")
			rec.RecordGuardrail(req.SessionID, req.Round, telemetry.GuardrailPayload{
				Guardrail: telemetry.GuardrailEmptyRebuttalRejected,
				FindingID: u.FindingID,
				Count:     1,
			})
			return
		}
	}

	if u.NextStatus != protocol.FindingStatusFixed || f == nil || !f.RequiresVerification {
		return
	}

	if f.VerificationLevel == protocol.VerificationLevelNewRegressionTest && req.FindingTestTouched != nil {
		if touched, ok := req.FindingTestTouched[f.ID]; ok && !touched {
			u.NextStatus = protocol.FindingStatusPartial
			u.ReviewerNote = strings.TrimSpace(u.ReviewerNote + " [clamped: missing regression test change]")
			rec.RecordGuardrail(req.SessionID, req.Round, telemetry.GuardrailPayload{
				Guardrail: telemetry.GuardrailMissingRegressionTest,
				FindingID: u.FindingID,
				Count:     1,
			})
			return
		}
	}

	if verifyOut != nil && verifyOut.Status != ReplyVerifySkipped {
		clampEmpiricalVerification(u, f, req, verifyOut, rec)
	}
}

func clampEmpiricalVerification(
	u *protocol.LeadFindingUpdate,
	f *protocol.Finding,
	req *protocol.ReplyRoundRequest,
	verifyOut *ReplyVerificationOutcome,
	rec *telemetry.Recorder,
) {
	if verifyOut.Status == ReplyVerifyFailed || verifyOut.HardFailure {
		target, _ := VerificationScopesForFinding(f)
		if slices.Contains(verifyOut.FailedScopes, target) || verifyOut.UnattributedFailure {
			u.NextStatus = protocol.FindingStatusPartial
			u.ReviewerNote = strings.TrimSpace(u.ReviewerNote + " [clamped: empirical sandbox test run failed]")
			rec.RecordGuardrail(req.SessionID, req.Round, telemetry.GuardrailPayload{
				Guardrail: telemetry.GuardrailEmpiricalTestFailed,
				FindingID: u.FindingID,
				Count:     1,
			})
			return
		}
	}
	if verifyOut.Status != ReplyVerifyEnvUnavailable && !VerificationScopesPassed(verifyOut, f) {
		u.NextStatus = protocol.FindingStatusPartial
		u.ReviewerNote = strings.TrimSpace(u.ReviewerNote + " [clamped: package scope not verified green]")
		rec.RecordGuardrail(req.SessionID, req.Round, telemetry.GuardrailPayload{
			Guardrail: telemetry.GuardrailMissingVerificationEvidence,
			FindingID: u.FindingID,
			Count:     1,
		})
	}
}

func hasConcreteEvidenceRef(summary string) bool {
	lower := strings.ToLower(summary)
	return strings.Contains(lower, "adr-") ||
		strings.Contains(lower, "docs/") ||
		strings.Contains(lower, ".go:") ||
		strings.Contains(lower, ".rs:") ||
		strings.Contains(lower, ".py:") ||
		strings.Contains(lower, ".ts:")
}

func normalizeLeadDeltaFinding(df *protocol.LeadDeltaFinding) protocol.LeadDeltaFinding {
	out := *df
	out.File = normalizeRepoPath(out.File)
	out.Title = normalizeLeadFindingTitle(out.Title)
	out.Summary = normalizeLeadFindingSummary(out.Summary)
	if strings.TrimSpace(out.FailureScenario) != "" {
		out.FailureScenario = normalizeFailureScenario(out.FailureScenario)
	}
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
		out.Lenses = []string{lensIDCorrectness}
	}
	return out
}
