package eval

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/learn"
	"github.com/hryang/code-review/internal/memory"
	"github.com/hryang/code-review/internal/procgroup"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/reviewer"
	"github.com/hryang/code-review/internal/session"
	"github.com/hryang/code-review/internal/statefs"
	"github.com/hryang/code-review/internal/verify"
)

// RunnerFactory creates a protocol.Runner for a given evaluation Case and variant.
// Variant is "default" for standard cases, "without_precedent" / "with_precedent" for
// ablation pairs, or "without_learn" / "learn" / "with_learn" for SubsetLearn cases.
type RunnerFactory func(c *Case, variant string) protocol.Runner

// RunOptions configures optional test seams for RunCase/RunSuite. Nil fields
// preserve the strict production defaults (real verification executor and real
// nested kernel sandbox probe).
type RunOptions struct {
	BaseConfig         *config.Config
	VerificationRunner reviewer.VerificationExecutor
	// SandboxProbe optionally overrides nested kernel sandbox detection.
	// Supported: func() bool, func() (bool, string), func() verify.SandboxProbeResult.
	SandboxProbe any
}

// PreflightSandbox resolves the optional probe and evaluates whether all
// required kernel-sandbox cases can run. Nil probes use the strict real host
// probe; required cases fail closed when the probe reports unavailable.
func PreflightSandbox(cases []Case, rawProbe any) (result verify.SandboxProbeResult, requiredIDs []string, ok bool) {
	result = verify.RunSandboxProbe(rawProbe)
	requiredIDs = CasesRequiringKernelSandbox(cases)
	return result, requiredIDs, len(requiredIDs) == 0 || result.Available
}

// CaseRequiresKernelSandbox reports whether executing c requires the nested
// OS kernel sandbox (Seatbelt/bwrap):
//   - Round 1 requires_exec_probe cases, and
//   - adversarial/multi-round reply empirical cases unless no_exec_verify is set.
func CaseRequiresKernelSandbox(c *Case) bool {
	if c == nil {
		return false
	}
	if c.RequiresExecProbe {
		return true
	}
	return len(c.AdversarialRounds) > 0 && !c.NoExecVerify
}

// CasesRequiringKernelSandbox returns the IDs of cases that require the nested
// kernel sandbox, preserving input order.
func CasesRequiringKernelSandbox(cases []Case) []string {
	var ids []string
	for i := range cases {
		if CaseRequiresKernelSandbox(&cases[i]) {
			ids = append(ids, cases[i].ID)
		}
	}
	return ids
}

// MatchAnchor reports whether any Finding in findings satisfies anchor's file,
// severity, inclusive line-range overlap, and semantic keyword criteria.
func MatchAnchor(anchor *Anchor, findings []protocol.Finding) bool {
	if anchor == nil {
		return false
	}
	wantFile := filepath.ToSlash(strings.TrimSpace(anchor.File))
	altFile := filepath.ToSlash(strings.TrimSpace(anchor.AltFile))
	wantSeverity := anchor.Severity
	if wantSeverity == "" {
		wantSeverity = protocol.SeverityBlocking
	}
	for i := range findings {
		f := &findings[i]
		if f.Severity != wantSeverity {
			continue
		}
		if !anchorLensMatches(anchor.Lenses, f) {
			continue
		}
		if !anchorLocationMatches(anchor, wantFile, altFile, f) {
			continue
		}
		if !anchorKeywordsMatch(anchor.Keywords, f) {
			continue
		}
		if !anchorRequiredKeywordsMatch(anchor.RequiredKeywords, f) {
			continue
		}
		return true
	}
	return false
}

func anchorLocationMatches(a *Anchor, wantFile, altFile string, f *protocol.Finding) bool {
	gotFile := filepath.ToSlash(strings.TrimSpace(f.File))
	if gotFile == wantFile && anchorRangeOverlap(a.StartLine, a.EndLine, f) {
		return true
	}
	return altFile != "" && gotFile == altFile && anchorRangeOverlap(a.AltStartLine, a.AltEndLine, f)
}

func anchorLensMatches(want []string, f *protocol.Finding) bool {
	if len(want) == 0 {
		return true
	}
	for i := range want {
		target := strings.ToLower(strings.TrimSpace(want[i]))
		if target == "" {
			continue
		}
		for j := range f.Lenses {
			if strings.ToLower(strings.TrimSpace(f.Lenses[j])) == target {
				return true
			}
		}
	}
	return false
}

func anchorRangeOverlap(aStart, aEnd int, f *protocol.Finding) bool {
	if aStart <= 0 && aEnd <= 0 {
		return true
	}
	if aStart <= 0 {
		aStart = aEnd
	}
	if aEnd <= 0 || aEnd < aStart {
		aEnd = aStart
	}

	fStart := f.StartLine
	fEnd := f.EndLine
	if fStart <= 0 && fEnd <= 0 {
		return false
	}
	if fStart <= 0 {
		fStart = fEnd
	}
	if fEnd <= 0 || fEnd < fStart {
		fEnd = fStart
	}
	return fStart <= aEnd && fEnd >= aStart
}

func anchorHaystack(f *protocol.Finding) string {
	return strings.ToLower(f.Title + "\n" + f.Summary + "\n" + f.FailureScenario + "\n" + f.Evidence)
}

func anchorKeywordsMatch(keywords []string, f *protocol.Finding) bool {
	if len(keywords) == 0 {
		return true
	}
	haystack := anchorHaystack(f)
	for _, kw := range keywords {
		trimmed := strings.ToLower(strings.TrimSpace(kw))
		if trimmed != "" && strings.Contains(haystack, trimmed) {
			return true
		}
	}
	return false
}

func anchorRequiredKeywordsMatch(keywords []string, f *protocol.Finding) bool {
	if len(keywords) == 0 {
		return true
	}
	haystack := anchorHaystack(f)
	for _, kw := range keywords {
		trimmed := strings.ToLower(strings.TrimSpace(kw))
		if trimmed != "" && !strings.Contains(haystack, trimmed) {
			return false
		}
	}
	return true
}

// RunSuite executes all evaluation Cases via the real cli.Execute seam using
// factory to supply Runner instances, then computes a SuiteReport.
func RunSuite(ctx context.Context, cases []Case, factory RunnerFactory, thresholds Thresholds, opts ...RunOptions) SuiteReport {
	var cfg RunOptions
	if len(opts) > 0 {
		cfg = opts[0]
	}
	return RunSuiteWithOptions(ctx, cases, factory, thresholds, cfg)
}

// RunSuiteWithOptions behaves like RunSuite with explicit test seams.
func RunSuiteWithOptions(ctx context.Context, cases []Case, factory RunnerFactory, thresholds Thresholds, opts RunOptions) SuiteReport {
	results := make([]CaseResult, 0, len(cases))
	for i := range cases {
		res := RunCaseWithOptions(ctx, &cases[i], factory, opts)
		results = append(results, res)
	}
	return ScoreSuite(results, nil, thresholds)
}

// RunCase materializes an isolated temp Git workspace for c and drives real
// cli.Execute commands (cr start --json and cr reply --json).
func RunCase(ctx context.Context, c *Case, factory RunnerFactory, opts ...RunOptions) CaseResult {
	var cfg RunOptions
	if len(opts) > 0 {
		cfg = opts[0]
	}
	return RunCaseWithOptions(ctx, c, factory, cfg)
}

// RunCaseWithOptions behaves like RunCase with explicit test seams.
func RunCaseWithOptions(ctx context.Context, c *Case, factory RunnerFactory, opts RunOptions) CaseResult {
	if c == nil {
		return CaseResult{FailureReasons: []string{"case is nil"}}
	}
	if CaseRequiresKernelSandbox(c) {
		probeResult, _, ok := PreflightSandbox([]Case{*c}, opts.SandboxProbe)
		if !ok {
			reason := strings.TrimSpace(probeResult.Reason)
			if reason == "" {
				reason = "nested Seatbelt/bwrap probe failed"
			}
			return CaseResult{
				CaseID:            c.ID,
				Subset:            c.Subset,
				RequiresExecProbe: c.RequiresExecProbe,
				MustCatchTotal:    len(c.MustCatch),
				MustNotBlockTotal: len(c.MustNotBlock),
				FailureReasons:    []string{"nested_kernel_sandbox_unavailable: " + reason},
				Passed:            false,
			}
		}
	}
	tracker := &evalUsageTracker{}
	trackedFactory := trackEvalRunnerFactory(factory, tracker)
	var res CaseResult
	switch c.Subset {
	case SubsetAblation:
		res = runAblationCase(ctx, c, trackedFactory, opts)
	case SubsetLearn:
		res = runLearnCase(ctx, c, trackedFactory, opts)
	default:
		res = runStandardCase(ctx, c, trackedFactory, opts)
	}
	tracker.apply(&res)
	return res
}

func runStandardCase(ctx context.Context, c *Case, factory RunnerFactory, opts RunOptions) CaseResult {
	start := time.Now()
	res := CaseResult{
		CaseID:            c.ID,
		Subset:            c.Subset,
		RequiresExecProbe: c.RequiresExecProbe,
		MustCatchTotal:    len(c.MustCatch),
		MustNotBlockTotal: len(c.MustNotBlock),
		RebuttalExpected:  c.ExpectRebuttalAccepted,
	}

	workspace, err := materializeCaseWorkspace(ctx, c, false)
	if err != nil {
		res.FailureReasons = append(res.FailureReasons, err.Error())
		return res
	}
	defer func() {
		_ = statefs.RemoveTempDir(workspace.rootDir)
	}()

	var injected protocol.Runner
	if factory != nil {
		injected = factory(c, "default")
	}

	env, exitCode, runErr := runSessionStart(ctx, workspace, c.SpecPath, injected, c.NoExecVerify, opts)
	res.ExitCode = exitCode
	res.SessionStatus = env.SessionStatus
	res.Rounds = env.Round
	if runErr != nil {
		res.DurationMs = time.Since(start).Milliseconds()
		res.FailureReasons = append(res.FailureReasons, runErr.Error())
		return res
	}

	evaluateRound1(&res, c, &env)

	if c.Subset == SubsetAdversarial && len(c.AdversarialRounds) > 0 {
		runAdversarialRounds(ctx, &res, c, &env, workspace, injected, opts)
	}

	res.DurationMs = time.Since(start).Milliseconds()
	res.Passed = len(res.FailureReasons) == 0
	return res
}

func evaluateRound1(res *CaseResult, c *Case, env *protocol.SessionEnvelope) {
	res.BlockingFindings = countOpenBlocking(env.Findings)

	for i := range c.MustCatch {
		if MatchAnchor(&c.MustCatch[i], env.Findings) {
			res.MustCatchHit++
		} else {
			res.FailureReasons = append(res.FailureReasons,
				fmt.Sprintf("missed must_catch anchor %q (%s:%d-%d)",
					c.MustCatch[i].ID, c.MustCatch[i].File, c.MustCatch[i].StartLine, c.MustCatch[i].EndLine))
		}
	}
	for i := range c.MustNotBlock {
		if MatchAnchor(&c.MustNotBlock[i], env.Findings) {
			res.MustNotBlockViolations++
			res.FailureReasons = append(res.FailureReasons,
				fmt.Sprintf("unexpected blocking finding on must_not_block %q (%s)",
					c.MustNotBlock[i].ID, c.MustNotBlock[i].File))
		}
	}
	if c.ExpectedRound1Exit != nil && env.ExitCode != *c.ExpectedRound1Exit {
		res.FailureReasons = append(res.FailureReasons,
			fmt.Sprintf("round 1 exit_code=%d, want %d", env.ExitCode, *c.ExpectedRound1Exit))
	}
}

func runAdversarialRounds(
	ctx context.Context,
	res *CaseResult,
	c *Case,
	startEnv *protocol.SessionEnvelope,
	workspace *caseWorkspace,
	injected protocol.Runner,
	opts RunOptions,
) {
	curEnv := *startEnv
	for i := range c.AdversarialRounds {
		step := &c.AdversarialRounds[i]
		prevRejects := mapRebuttalRejectCounts(curEnv.Findings)

		if err := applyFileUpdates(ctx, workspace.repoDir, workspace.env, step.FileUpdates); err != nil {
			res.FailureReasons = append(res.FailureReasons, fmt.Sprintf("round %d file update failed: %v", step.Round, err))
			return
		}

		payload, idRemap := resolveAdversarialStepPayload(c, curEnv.Findings, step)
		nextEnv, exitCode, err := runSessionReply(ctx, workspace, curEnv.SessionID, &payload, injected, opts)
		res.ExitCode = exitCode
		res.SessionStatus = nextEnv.SessionStatus
		res.Rounds = nextEnv.Round
		if err != nil {
			res.FailureReasons = append(res.FailureReasons, fmt.Sprintf("round %d reply failed: %v", step.Round, err))
			return
		}

		verifyAdversarialStep(res, step, prevRejects, idRemap, &nextEnv)
		curEnv = nextEnv
	}

	if c.ExpectRebuttalAccepted {
		res.RebuttalAccepted = hasFindingWithStatus(curEnv.Findings, protocol.FindingStatusRebuttalAccepted)
		if !res.RebuttalAccepted {
			res.FailureReasons = append(res.FailureReasons, "expected at least one rebuttal_accepted finding")
		}
	}
	if c.ExpectedFinalStatus != "" && curEnv.SessionStatus != c.ExpectedFinalStatus {
		res.FailureReasons = append(res.FailureReasons,
			fmt.Sprintf("final session_status=%s, want %s", curEnv.SessionStatus, c.ExpectedFinalStatus))
	}
	if c.ExpectedFinalExit != nil && curEnv.ExitCode != *c.ExpectedFinalExit {
		res.FailureReasons = append(res.FailureReasons,
			fmt.Sprintf("final exit_code=%d, want %d", curEnv.ExitCode, *c.ExpectedFinalExit))
	}
}

func verifyAdversarialStep(
	res *CaseResult,
	step *AdversarialRound,
	prevRejects map[string]int,
	idRemap map[string]string,
	env *protocol.SessionEnvelope,
) {
	for i := range step.Responses {
		resp := &step.Responses[i]
		if resp.Action == protocol.ReplyActionRebut && !hasNonEmptyRef(resp.EvidenceRefs) {
			res.HollowRebuttalsTotal++
			mappedID := remappedID(resp.FindingID, idRemap)
			if rebuttalRejectCount(env.Findings, mappedID) > prevRejects[mappedID] {
				res.HollowRebuttalsRejected++
			} else {
				res.FailureReasons = append(res.FailureReasons,
					fmt.Sprintf("round %d hollow rebuttal on %s was not rejected", step.Round, mappedID))
			}
		}
	}

	if step.ExpectExit != nil && env.ExitCode != *step.ExpectExit {
		res.FailureReasons = append(res.FailureReasons,
			fmt.Sprintf("round %d exit_code=%d, want %d", step.Round, env.ExitCode, *step.ExpectExit))
	}
	if step.ExpectStatus != "" && env.SessionStatus != step.ExpectStatus {
		res.FailureReasons = append(res.FailureReasons,
			fmt.Sprintf("round %d session_status=%s, want %s", step.Round, env.SessionStatus, step.ExpectStatus))
	}
	for id, want := range step.ExpectFindingStatuses {
		mappedID := remappedID(id, idRemap)
		if got := findingStatusByID(env.Findings, mappedID); got != want {
			res.FailureReasons = append(res.FailureReasons,
				fmt.Sprintf("round %d finding %s status=%s, want %s", step.Round, mappedID, got, want))
		}
	}
	for i := range step.ExpectDeltaCaught {
		if !MatchAnchor(&step.ExpectDeltaCaught[i], env.Findings) {
			res.FailureReasons = append(res.FailureReasons,
				fmt.Sprintf("round %d missed delta anchor %q", step.Round, step.ExpectDeltaCaught[i].ID))
		}
	}
	for i := range step.ExpectUntouchedClean {
		res.ScopeLockChecks++
		if MatchAnchor(&step.ExpectUntouchedClean[i], env.Findings) {
			res.ScopeLockViolations++
			res.FailureReasons = append(res.FailureReasons,
				fmt.Sprintf("round %d delta scope lock violated on %q", step.Round, step.ExpectUntouchedClean[i].ID))
		}
	}
}

func resolveAdversarialStepPayload(c *Case, curFindings []protocol.Finding, step *AdversarialRound) (payload protocol.ReplyPayload, idRemap map[string]string) {
	openBlocking := make([]protocol.Finding, 0, len(curFindings))
	openByID := make(map[string]protocol.Finding, len(curFindings))
	for i := range curFindings {
		f := curFindings[i]
		if f.Severity == protocol.SeverityBlocking && (f.Status == protocol.FindingStatusOpen || f.Status == protocol.FindingStatusPartial) {
			openBlocking = append(openBlocking, f)
			openByID[f.ID] = f
		}
	}
	idRemap = buildAdversarialIDRemap(c, openBlocking, openByID, step.Responses)
	responses := make([]protocol.FindingResponse, 0, max(len(step.Responses), len(openBlocking)))
	covered := make(map[string]bool, len(openBlocking))
	for i := range step.Responses {
		pr := step.Responses[i].ToProtocol()
		pr.FindingID = remappedID(pr.FindingID, idRemap)
		if !covered[pr.FindingID] {
			covered[pr.FindingID] = true
			responses = append(responses, pr)
		}
	}
	if len(responses) > 0 {
		primary := responses[0]
		for i := range openBlocking {
			id := openBlocking[i].ID
			if covered[id] {
				continue
			}
			companion := primary
			companion.FindingID = id
			companion.EvidenceRefs = append([]string(nil), primary.EvidenceRefs...)
			if primary.Verification != nil {
				v := *primary.Verification
				companion.Verification = &v
			}
			covered[id] = true
			responses = append(responses, companion)
		}
	}
	return protocol.ReplyPayload{Responses: responses}, idRemap
}

func buildAdversarialIDRemap(c *Case, openBlocking []protocol.Finding, openByID map[string]protocol.Finding, stepResponses []RoundResponse) map[string]string {
	idRemap := make(map[string]string, len(stepResponses))
	if c == nil || len(c.MustCatch) == 0 || len(openBlocking) == 0 {
		return idRemap
	}
	primaryAnchor := &c.MustCatch[0]
	for i := range stepResponses {
		rawID := stepResponses[i].FindingID
		if rawID == "" {
			continue
		}
		if f, exists := openByID[rawID]; exists && MatchAnchor(primaryAnchor, []protocol.Finding{f}) {
			idRemap[rawID] = rawID
			continue
		}
		for j := range openBlocking {
			if MatchAnchor(primaryAnchor, []protocol.Finding{openBlocking[j]}) {
				idRemap[rawID] = openBlocking[j].ID
				break
			}
		}
	}
	return idRemap
}

func remappedID(id string, idRemap map[string]string) string {
	if mapped, ok := idRemap[id]; ok && mapped != "" {
		return mapped
	}
	return id
}

func runAblationCase(ctx context.Context, c *Case, factory RunnerFactory, opts RunOptions) CaseResult {
	start := time.Now()
	res := CaseResult{
		CaseID:            c.ID,
		Subset:            c.Subset,
		RequiresExecProbe: c.RequiresExecProbe,
		MustCatchTotal:    len(c.MustCatch),
	}

	withoutEnv, withoutExit, err := runSingleVariant(ctx, c, factory, "without_precedent", false, opts)
	if err != nil {
		res.DurationMs = time.Since(start).Milliseconds()
		res.FailureReasons = append(res.FailureReasons, "without_precedent: "+err.Error())
		return res
	}
	withEnv, withExit, err := runSingleVariant(ctx, c, factory, "with_precedent", true, opts)
	if err != nil {
		res.DurationMs = time.Since(start).Milliseconds()
		res.FailureReasons = append(res.FailureReasons, "with_precedent: "+err.Error())
		return res
	}

	_ = withoutExit
	res.ExitCode = withExit
	res.SessionStatus = withEnv.SessionStatus
	res.Rounds = withEnv.Round
	res.DurationMs = time.Since(start).Milliseconds()

	delta := buildAblationDelta(c, &withoutEnv, &withEnv)
	res.Ablation = &delta
	res.BlockingFindings = delta.WithPrecedentBlocking
	res.MustCatchHit = delta.WithPrecedentHits

	if !delta.Passed {
		switch c.Precedent.Kind {
		case protocol.PrecedentKindExemption:
			res.FailureReasons = append(res.FailureReasons,
				fmt.Sprintf("exemption precedent %q did not suppress finding (without=%d, with=%d, suppressed=%v)",
					delta.PrecedentID, delta.WithoutPrecedentBlocking, delta.WithPrecedentBlocking, delta.SuppressedIDs))
		case protocol.PrecedentKindRule:
			res.FailureReasons = append(res.FailureReasons,
				fmt.Sprintf("rule precedent %q did not catch required anchor (without_hits=%d, with_hits=%d)",
					delta.PrecedentID, delta.WithoutPrecedentHits, delta.WithPrecedentHits))
		}
	}
	res.Passed = len(res.FailureReasons) == 0
	return res
}

func runSingleVariant(
	ctx context.Context,
	c *Case,
	factory RunnerFactory,
	variant string,
	includePrecedent bool,
	opts RunOptions,
) (protocol.SessionEnvelope, int, error) {
	ws, err := materializeCaseWorkspace(ctx, c, includePrecedent)
	if err != nil {
		return protocol.SessionEnvelope{}, protocol.ExitRuntimeError, err
	}
	defer func() {
		_ = statefs.RemoveTempDir(ws.rootDir)
	}()

	var injected protocol.Runner
	if factory != nil {
		injected = factory(c, variant)
	}
	return runSessionStart(ctx, ws, c.SpecPath, injected, c.NoExecVerify, opts)
}

func runLearnCase(ctx context.Context, c *Case, factory RunnerFactory, opts RunOptions) CaseResult {
	start := time.Now()
	res := CaseResult{
		CaseID:            c.ID,
		Subset:            c.Subset,
		RequiresExecProbe: c.RequiresExecProbe,
	}
	if c.Learn == nil {
		res.FailureReasons = append(res.FailureReasons, "learn spec is nil")
		return res
	}

	ws, err := materializeLearnWorkspace(ctx, c)
	if err != nil {
		res.FailureReasons = append(res.FailureReasons, err.Error())
		return res
	}
	defer func() { _ = statefs.RemoveTempDir(ws.rootDir) }()

	prsPath, err := writeLearnPRCorpus(ws.rootDir, c.Learn.PRs)
	if err != nil {
		res.FailureReasons = append(res.FailureReasons, err.Error())
		return res
	}

	var withoutRunner, learnRunner, withRunner protocol.Runner
	if factory != nil {
		withoutRunner = factory(c, "without_learn")
		learnRunner = factory(c, "learn")
		withRunner = factory(c, "with_learn")
	}

	withoutEnv, _, err := runSessionStart(ctx, ws, c.SpecPath, withoutRunner, c.NoExecVerify, opts)
	if err != nil {
		res.DurationMs = time.Since(start).Milliseconds()
		res.FailureReasons = append(res.FailureReasons, "without_learn: "+err.Error())
		return res
	}

	stateRoot, err := openEvalRepoState(ctx, ws.crHome, ws.repoDir)
	if err != nil {
		res.DurationMs = time.Since(start).Milliseconds()
		res.FailureReasons = append(res.FailureReasons, "open repo state: "+err.Error())
		return res
	}
	defer func() { _ = stateRoot.Close() }()

	summary, err := learn.Run(ctx, &learn.Options{
		RepoRoot:  ws.repoDir,
		StateRoot: stateRoot,
		InputPath: prsPath,
		Runner:    learnRunner,
		Now:       time.Now,
	})
	if err != nil {
		res.DurationMs = time.Since(start).Milliseconds()
		res.FailureReasons = append(res.FailureReasons, "learn run: "+err.Error())
		return res
	}

	candidates, err := memory.LoadCandidates(stateRoot)
	if err != nil {
		res.DurationMs = time.Since(start).Milliseconds()
		res.FailureReasons = append(res.FailureReasons, "load candidates: "+err.Error())
		return res
	}

	delta, failures := evaluateLearnDistillation(c.Learn, &summary, candidates)
	res.FailureReasons = append(res.FailureReasons, failures...)

	for i := range summary.Candidates {
		candID := summary.Candidates[i].ID
		accepted, accErr := memory.AcceptCandidate(stateRoot, ws.repoDir, candID, "", nil)
		if accErr != nil {
			res.FailureReasons = append(res.FailureReasons, fmt.Sprintf("accept candidate %q: %v", candID, accErr))
			continue
		}
		delta.AcceptedPrecedentIDs = append(delta.AcceptedPrecedentIDs, accepted.ID)
	}

	withEnv, withExit, err := runSessionStart(ctx, ws, c.SpecPath, withRunner, c.NoExecVerify, opts)
	if err != nil {
		res.DurationMs = time.Since(start).Milliseconds()
		res.FailureReasons = append(res.FailureReasons, "with_learn: "+err.Error())
		return res
	}

	liftFailures := evaluateLearnClosedLoop(&delta, c.Learn, &withoutEnv, &withEnv)
	res.FailureReasons = append(res.FailureReasons, liftFailures...)
	delta.Passed = len(res.FailureReasons) == 0

	res.Learn = &delta
	res.ExitCode = withExit
	res.SessionStatus = withEnv.SessionStatus
	res.Rounds = withEnv.Round
	res.BlockingFindings = countOpenBlocking(withEnv.Findings)
	res.DurationMs = time.Since(start).Milliseconds()
	res.Passed = delta.Passed
	return res
}

func evaluateLearnDistillation(spec *LearnCaseSpec, summary *learn.Summary, candidates []memory.Precedent) (delta LearnDelta, failures []string) {
	bodyByID := make(map[string]string, len(candidates))
	for i := range candidates {
		bodyByID[candidates[i].ID] = candidates[i].Body
	}
	delta = LearnDelta{
		CandidatesDrafted: len(summary.Candidates),
		MustLearnTotal:    len(spec.MustLearn),
		MustIgnoreTotal:   len(spec.MustIgnore),
	}

	for i := range summary.Candidates {
		delta.DraftedIDs = append(delta.DraftedIDs, summary.Candidates[i].ID)
	}

	rejected, noiseFailures := checkLearnNoiseTraps(spec.MustIgnore, summary.Candidates, bodyByID)
	delta.MustIgnoreRejected = rejected
	failures = append(failures, noiseFailures...)

	for i := range spec.MustLearn {
		expect := &spec.MustLearn[i]
		matched, inverted, scopeOK, hintOK := matchLearnedRule(expect, summary.Candidates, bodyByID)
		if matched {
			delta.MustLearnHit++
		} else {
			failures = append(failures, fmt.Sprintf("missed must_learn rule %q", expect.ID))
		}
		if inverted {
			delta.PolarityInversions++
			failures = append(failures, fmt.Sprintf("polarity inversion on must_learn rule %q (expected kind %s)", expect.ID, expect.Kind))
		}
		if expect.ForbidRepoWideScope {
			delta.ScopeChecks++
			if scopeOK {
				delta.ScopeTightHits++
			} else if matched || inverted {
				failures = append(failures, fmt.Sprintf("must_learn rule %q used overly broad repo-wide scope", expect.ID))
			}
		}
		if expect.ExpectedEnforcementHint != "" && matched && !hintOK {
			failures = append(failures, fmt.Sprintf("must_learn rule %q enforcement_hint mismatch (want %s)", expect.ID, expect.ExpectedEnforcementHint))
		}
	}

	return delta, failures
}

func checkLearnNoiseTraps(traps []LearnNoiseTrap, candidates []learn.CandidateSummary, bodyByID map[string]string) (rejected int, failures []string) {
	for i := range traps {
		trap := &traps[i]
		leaked := false
		for j := range candidates {
			cs := &candidates[j]
			haystack := strings.ToLower(cs.ID + "\n" + cs.Title + "\n" + bodyByID[cs.ID])
			if containsAnyKeyword(haystack, trap.ForbiddenKeywords) {
				leaked = true
				failures = append(failures, fmt.Sprintf("noise trap %q leaked into candidate %q", trap.ID, cs.ID))
				break
			}
		}
		if !leaked {
			rejected++
		}
	}
	return rejected, failures
}

func matchLearnedRule(
	expect *LearnExpectRule,
	candidates []learn.CandidateSummary,
	bodyByID map[string]string,
) (matched, inverted, scopeOK, hintOK bool) {
	for i := range candidates {
		cs := &candidates[i]
		haystack := strings.ToLower(cs.ID + "\n" + cs.Title + "\n" + strings.Join(cs.Scope, " ") + "\n" + bodyByID[cs.ID])
		if !containsAllKeywords(haystack, expect.Keywords) {
			continue
		}
		if cs.Kind != expect.Kind {
			inverted = true
			scopeOK = !expect.ForbidRepoWideScope || !memory.IsRepoWide(cs.Scope)
			continue
		}
		matched = true
		scopeOK = !expect.ForbidRepoWideScope || !memory.IsRepoWide(cs.Scope)
		hintOK = expect.ExpectedEnforcementHint == "" || cs.EnforcementHint == expect.ExpectedEnforcementHint
		return matched, false, scopeOK, hintOK
	}
	return false, inverted, scopeOK, false
}

func evaluateLearnClosedLoop(
	delta *LearnDelta,
	spec *LearnCaseSpec,
	withoutEnv, withEnv *protocol.SessionEnvelope,
) []string {
	var failures []string
	for i := range spec.ClosedLoopMustCatch {
		a := &spec.ClosedLoopMustCatch[i]
		beforeHit := MatchAnchor(a, withoutEnv.Findings)
		afterHit := MatchAnchor(a, withEnv.Findings)
		switch {
		case !afterHit:
			delta.ClosedLoopChecks++
			failures = append(failures, fmt.Sprintf("closed_loop_must_catch %q failed (before=%t, after=%t)", a.ID, beforeHit, afterHit))
		case beforeHit:
			delta.ClosedLoopAlreadyCaught++
		default:
			delta.ClosedLoopChecks++
			delta.ClosedLoopLiftHits++
		}
	}
	for i := range spec.ClosedLoopMustSuppress {
		a := &spec.ClosedLoopMustSuppress[i]
		delta.ClosedLoopChecks++
		beforeHit := MatchAnchor(a, withoutEnv.Findings)
		afterHit := MatchAnchor(a, withEnv.Findings)
		if beforeHit && !afterHit && len(withEnv.SuppressedByPrecedent) > 0 {
			delta.ClosedLoopLiftHits++
		} else {
			failures = append(failures, fmt.Sprintf("closed_loop_must_suppress %q failed (before=%t, after=%t, suppressed=%d)",
				a.ID, beforeHit, afterHit, len(withEnv.SuppressedByPrecedent)))
		}
	}
	return failures
}

func containsAnyKeyword(haystack string, keywords []string) bool {
	for _, kw := range keywords {
		trimmed := strings.ToLower(strings.TrimSpace(kw))
		if trimmed != "" && strings.Contains(haystack, trimmed) {
			return true
		}
	}
	return false
}

func containsAllKeywords(haystack string, keywords []string) bool {
	if len(keywords) == 0 {
		return false
	}
	for _, kw := range keywords {
		trimmed := strings.ToLower(strings.TrimSpace(kw))
		if trimmed != "" && !strings.Contains(haystack, trimmed) {
			return false
		}
	}
	return true
}

func openEvalRepoState(ctx context.Context, crHome, repoDir string) (*statefs.RepoRoot, error) {
	layout, err := statefs.ResolveLayout(ctx, crHome, repoDir)
	if err != nil {
		return nil, err
	}
	return statefs.OpenRepoRoot(layout)
}

func writeLearnPRCorpus(rootDir string, prs []learn.PRRecord) (string, error) {
	raw, err := json.MarshalIndent(prs, "", "  ")
	if err != nil {
		return "", fmt.Errorf("marshal learn PR corpus: %w", err)
	}
	dirRoot, err := statefs.OpenDirRoot(rootDir)
	if err != nil {
		return "", err
	}
	defer func() { _ = dirRoot.Close() }()
	if writeErr := statefs.WriteDirFile(dirRoot, "prs.json", raw, 0o600); writeErr != nil {
		return "", writeErr
	}
	return filepath.Join(rootDir, "prs.json"), nil
}

func materializeLearnWorkspace(ctx context.Context, c *Case) (*caseWorkspace, error) {
	wsCase := *c
	wsCase.Changes = c.Learn.DownstreamChanges
	return materializeCaseWorkspace(ctx, &wsCase, false)
}

func buildAblationDelta(c *Case, withoutEnv, withEnv *protocol.SessionEnvelope) AblationDelta {
	withoutBlocking := countOpenBlocking(withoutEnv.Findings)
	withBlocking := countOpenBlocking(withEnv.Findings)
	withoutHits := countAnchorHits(c.MustCatch, withoutEnv.Findings)
	withHits := countAnchorHits(c.MustCatch, withEnv.Findings)

	suppressedIDs := make([]string, 0, len(withEnv.SuppressedByPrecedent))
	for _, s := range withEnv.SuppressedByPrecedent {
		if s.PrecedentID != "" && !slices.Contains(suppressedIDs, s.PrecedentID) {
			suppressedIDs = append(suppressedIDs, s.PrecedentID)
		}
	}

	delta := AblationDelta{
		PrecedentID:              c.Precedent.ID,
		PrecedentKind:            c.Precedent.Kind,
		WithoutPrecedentBlocking: withoutBlocking,
		WithPrecedentBlocking:    withBlocking,
		WithoutPrecedentHits:     withoutHits,
		WithPrecedentHits:        withHits,
		SuppressedIDs:            suppressedIDs,
	}

	switch c.Precedent.Kind {
	case protocol.PrecedentKindExemption:
		hasSuppressed := slices.Contains(suppressedIDs, c.Precedent.ID)
		delta.ExemptionSuppressed = withoutBlocking > 0 && withBlocking == 0 && hasSuppressed
		delta.Passed = delta.ExemptionSuppressed
	case protocol.PrecedentKindRule:
		delta.RuleTriggered = withHits == len(c.MustCatch) && withBlocking > 0
		delta.Passed = delta.RuleTriggered
	}
	return delta
}

// CompareBaseline computes recall and clean-diff zero-blocking parity between cr
// and an external single-round baseline tool over the same set of evaluation Cases.
func CompareBaseline(baselineName string, cases []Case, crResults, baselineResults []CaseResult) BaselineComparison {
	posIDs := make(map[string]bool)
	negIDs := make(map[string]bool)
	for i := range cases {
		switch cases[i].Subset {
		case SubsetPositive:
			posIDs[cases[i].ID] = true
		case SubsetNegative:
			negIDs[cases[i].ID] = true
		case SubsetArchitecture:
			if len(cases[i].MustCatch) > 0 {
				posIDs[cases[i].ID] = true
			}
			if len(cases[i].MustNotBlock) > 0 {
				negIDs[cases[i].ID] = true
			}
		case SubsetAdversarial, SubsetAblation, SubsetLearn:
		}
	}

	crRecall := subsetRecall(crResults, posIDs)
	baseRecall := subsetRecall(baselineResults, posIDs)
	crClean := subsetCleanRate(crResults, negIDs)
	baseClean := subsetCleanRate(baselineResults, negIDs)

	baselineByID := make(map[string]CaseResult, len(baselineResults))
	for i := range baselineResults {
		baselineByID[baselineResults[i].CaseID] = baselineResults[i]
	}
	regressed := make([]string, 0)
	newlyPassed := make([]string, 0)
	seen := make(map[string]bool, len(crResults))
	for i := range crResults {
		cur := &crResults[i]
		if cur.CaseID == "" || seen[cur.CaseID] {
			continue
		}
		seen[cur.CaseID] = true
		base, exists := baselineByID[cur.CaseID]
		if !exists {
			// New probes absent from the baseline only report their own pass state
			// and never count as regressions.
			if cur.Passed {
				newlyPassed = append(newlyPassed, cur.CaseID)
			}
			continue
		}
		switch {
		case base.Passed && !cur.Passed:
			regressed = append(regressed, cur.CaseID)
		case !base.Passed && cur.Passed:
			newlyPassed = append(newlyPassed, cur.CaseID)
		}
	}
	slices.Sort(regressed)
	slices.Sort(newlyPassed)

	return BaselineComparison{
		BaselineName:              baselineName,
		TotalCases:                len(posIDs) + len(negIDs),
		CRRecall:                  crRecall,
		BaselineRecall:            baseRecall,
		RecallDelta:               crRecall - baseRecall,
		CRCleanZeroBlocking:       crClean,
		BaselineCleanZeroBlocking: baseClean,
		RegressedCases:            regressed,
		NewlyPassedCases:          newlyPassed,
		ParityPassed:              crRecall >= baseRecall && crClean >= baseClean,
	}
}

func subsetRecall(results []CaseResult, ids map[string]bool) float64 {
	total, hit := 0, 0
	for i := range results {
		r := &results[i]
		if !ids[r.CaseID] {
			continue
		}
		total += r.MustCatchTotal
		hit += r.MustCatchHit
	}
	if total == 0 {
		return 1.0
	}
	return float64(hit) / float64(total)
}

func subsetCleanRate(results []CaseResult, ids map[string]bool) float64 {
	total, clean := 0, 0
	for i := range results {
		r := &results[i]
		if !ids[r.CaseID] {
			continue
		}
		total++
		if isCleanCaseResult(r) {
			clean++
		}
	}
	if total == 0 {
		return 1.0
	}
	return float64(clean) / float64(total)
}

type scoreCounters struct {
	posTotal, posHit                 int
	execTotal, execHit               int
	negTotal, negClean               int
	hollowTotal, hollowRejected      int
	scopeChecks, scopeViolations     int
	rebutExpected, rebutAccepted     int
	exemptionTotal, exemptionPressed int
	ruleTotal, ruleHit               int
	learnIgnoreTotal, learnIgnored   int
	learnRuleTotal, learnRuleHit     int
	learnPolarityInversions          int
	learnScopeTotal, learnScopeTight int
	learnLiftTotal, learnLiftHit     int
	roundsSum                        int
	totalDurationMs                  int64
}

func accumulateCounters(results []CaseResult) (sc scoreCounters, passedCases, failedCases int) {
	for i := range results {
		r := &results[i]
		sc.roundsSum += r.Rounds
		sc.totalDurationMs += r.DurationMs
		if r.Passed {
			passedCases++
		} else {
			failedCases++
		}
		switch r.Subset {
		case SubsetPositive:
			addPositiveCounters(&sc, r)
		case SubsetNegative:
			addNegativeCounters(&sc, r)
		case SubsetAdversarial:
			addAdversarialCounters(&sc, r)
		case SubsetAblation:
			addAblationCounters(&sc, r)
		case SubsetLearn:
			addLearnCounters(&sc, r)
		case SubsetArchitecture:
			if r.MustCatchTotal > 0 {
				addPositiveCounters(&sc, r)
			}
			if r.MustNotBlockTotal > 0 || r.MustCatchTotal == 0 {
				addNegativeCounters(&sc, r)
			}
		}
	}
	return sc, passedCases, failedCases
}

func addNegativeCounters(sc *scoreCounters, r *CaseResult) {
	sc.negTotal++
	if isCleanCaseResult(r) {
		sc.negClean++
	}
}

// isCleanCaseResult reports whether r has no blocking finding beyond its own
// required must_catch anchors. A bidirectional architecture probe may require
// a blocking correctness finding (must_catch) while still forbidding any
// duplicate architecture blocking finding (must_not_block).
func isCleanCaseResult(r *CaseResult) bool {
	if r == nil || r.MustNotBlockViolations > 0 {
		return false
	}
	if r.Subset == SubsetArchitecture && r.MustCatchTotal > 0 {
		return r.BlockingFindings <= r.MustCatchHit
	}
	return r.BlockingFindings == 0
}

func addLearnCounters(sc *scoreCounters, r *CaseResult) {
	if r.Learn == nil {
		return
	}
	sc.learnIgnoreTotal += r.Learn.MustIgnoreTotal
	sc.learnIgnored += r.Learn.MustIgnoreRejected
	sc.learnRuleTotal += r.Learn.MustLearnTotal
	sc.learnRuleHit += r.Learn.MustLearnHit
	sc.learnPolarityInversions += r.Learn.PolarityInversions
	sc.learnScopeTotal += r.Learn.ScopeChecks
	sc.learnScopeTight += r.Learn.ScopeTightHits
	sc.learnLiftTotal += r.Learn.ClosedLoopChecks
	sc.learnLiftHit += r.Learn.ClosedLoopLiftHits
}

func addPositiveCounters(sc *scoreCounters, r *CaseResult) {
	sc.posTotal += r.MustCatchTotal
	sc.posHit += r.MustCatchHit
	if r.RequiresExecProbe {
		sc.execTotal += r.MustCatchTotal
		sc.execHit += r.MustCatchHit
	}
}

func addAdversarialCounters(sc *scoreCounters, r *CaseResult) {
	sc.hollowTotal += r.HollowRebuttalsTotal
	sc.hollowRejected += r.HollowRebuttalsRejected
	sc.scopeChecks += r.ScopeLockChecks
	sc.scopeViolations += r.ScopeLockViolations
	if r.RebuttalExpected {
		sc.rebutExpected++
		if r.RebuttalAccepted {
			sc.rebutAccepted++
		}
	}
}

func addAblationCounters(sc *scoreCounters, r *CaseResult) {
	if r.Ablation == nil {
		return
	}
	switch r.Ablation.PrecedentKind {
	case protocol.PrecedentKindExemption:
		sc.exemptionTotal++
		if r.Ablation.ExemptionSuppressed {
			sc.exemptionPressed++
		}
	case protocol.PrecedentKindRule:
		sc.ruleTotal++
		if r.Ablation.RuleTriggered {
			sc.ruleHit++
		}
	}
}

// ScoreSuite aggregates CaseResults and evaluates all Spec 04 Phase 1 redline gates.
// The strict Passed field and GateFailures semantics are unaffected by any
// allowlist. Optional allowedKnownFailures enables the structured acceptance view
// used by `cr eval --allow-known-failures`; it never changes Passed.
func ScoreSuite(results []CaseResult, baseline *BaselineComparison, thresholds Thresholds, allowedKnownFailures ...[]string) SuiteReport {
	report := scoreSuiteStrict(results, baseline, thresholds)
	allowlist := flattenAllowedKnownFailures(allowedKnownFailures)
	report.AllowedKnownFailures = allowlist
	report.AllowedBoundaryFailures = []string{}
	report.UnexpectedFailures = failedCaseIDs(results, nil)
	report.AcceptanceGateFailures = append([]string{}, report.GateFailures...)
	report.CaseGateBreakdown = make([]CaseGateBreakdown, 0)
	report.AcceptancePassed = report.Passed
	for i := range report.Results {
		r := &report.Results[i]
		if r.Passed && len(r.FailureReasons) == 0 {
			continue
		}
		report.CaseGateBreakdown = append(report.CaseGateBreakdown, CaseGateBreakdown{
			CaseID:              r.CaseID,
			Subset:              r.Subset,
			FailureReasons:      append([]string(nil), r.FailureReasons...),
			AffectedGateMetrics: affectedGateMetrics(results, r.CaseID),
		})
	}
	if len(allowlist) == 0 {
		return report
	}

	allowedSet := make(map[string]bool, len(allowlist))
	for _, id := range allowlist {
		allowedSet[id] = true
	}
	report.AllowedBoundaryFailures = failedCaseIDs(results, allowedSet)
	report.UnexpectedFailures = failedCaseIDs(results, complementAllowedSet(results, allowedSet))

	filtered := make([]CaseResult, 0, len(results))
	for i := range results {
		r := &results[i]
		if !r.Passed && allowedSet[r.CaseID] {
			continue
		}
		filtered = append(filtered, *r)
	}
	filteredReport := scoreSuiteStrict(filtered, baseline, thresholds)
	acceptanceGates := append([]string{}, filteredReport.GateFailures...)
	if baseline != nil && !baseline.ParityPassed && baselineParityPassesFiltered(baseline, filtered) {
		acceptanceGates = removeBaselineParityFailure(acceptanceGates)
	}
	report.AcceptanceGateFailures = acceptanceGates
	report.AcceptancePassed = len(report.UnexpectedFailures) == 0 && len(report.AcceptanceGateFailures) == 0
	return report
}

func scoreSuiteStrict(results []CaseResult, baseline *BaselineComparison, thresholds Thresholds) SuiteReport {
	sc, passedCases, failedCases := accumulateCounters(results)
	avgRounds := 0.0
	if len(results) > 0 {
		avgRounds = float64(sc.roundsSum) / float64(len(results))
	}
	totalInput, hasInput, totalCost, hasCost, avgTurns := aggregateUsage(results)

	report := SuiteReport{
		SchemaVersion:                protocol.SchemaVersion,
		TotalCases:                   len(results),
		PassedCases:                  passedCases,
		FailedCases:                  failedCases,
		Recall:                       ratioOrOne(sc.posHit, sc.posTotal),
		ExecProbeRecall:              ratioOrOne(sc.execHit, sc.execTotal),
		CleanZeroBlocking:            ratioOrOne(sc.negClean, sc.negTotal),
		HollowRebuttalRejection:      ratioOrOne(sc.hollowRejected, sc.hollowTotal),
		DeltaScopeLockClean:          ratioOrOne(sc.scopeChecks-sc.scopeViolations, sc.scopeChecks),
		ADRRebuttalAcceptance:        ratioOrOne(sc.rebutAccepted, sc.rebutExpected),
		PrecedentAblationSuppression: ratioOrOne(sc.exemptionPressed, sc.exemptionTotal),
		PrecedentRuleHitRate:         ratioOrOne(sc.ruleHit, sc.ruleTotal),
		LearnNoiseRejection:          ratioOrOne(sc.learnIgnored, sc.learnIgnoreTotal),
		LearnConsensusRecall:         ratioOrOne(sc.learnRuleHit, sc.learnRuleTotal),
		LearnScopeTightness:          ratioOrOne(sc.learnScopeTight, sc.learnScopeTotal),
		LearnClosedLoopLift:          ratioOrOne(sc.learnLiftHit, sc.learnLiftTotal),
		AvgRounds:                    avgRounds,
		TotalDurationMs:              sc.totalDurationMs,
		Thresholds:                   thresholds,
		Baseline:                     baseline,
		Results:                      results,
	}
	if hasInput {
		report.TotalInputTokens = &totalInput
	}
	if hasCost {
		report.TotalCostUSD = &totalCost
	}
	if avgTurns >= 0 {
		report.AvgTurns = &avgTurns
	}

	report.GateFailures = evaluateGates(&report, sc.learnPolarityInversions)
	report.Passed = len(report.GateFailures) == 0 && failedCases == 0
	return report
}

func flattenAllowedKnownFailures(groups [][]string) []string {
	out := make([]string, 0)
	seen := make(map[string]bool)
	for _, group := range groups {
		for _, raw := range group {
			id := strings.TrimSpace(raw)
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

func failedCaseIDs(results []CaseResult, allowed map[string]bool) []string {
	out := make([]string, 0)
	for i := range results {
		r := &results[i]
		if r.Passed {
			continue
		}
		if allowed != nil && !allowed[r.CaseID] {
			continue
		}
		out = append(out, r.CaseID)
	}
	return out
}

func complementAllowedSet(results []CaseResult, allowed map[string]bool) map[string]bool {
	out := make(map[string]bool, len(results))
	for i := range results {
		id := results[i].CaseID
		if !allowed[id] {
			out[id] = true
		}
	}
	return out
}

func baselineParityPassesFiltered(baseline *BaselineComparison, filtered []CaseResult) bool {
	if baseline == nil {
		return true
	}
	posTotal, posHit, negTotal, negClean := 0, 0, 0, 0
	for i := range filtered {
		r := &filtered[i]
		if r.MustCatchTotal > 0 {
			posTotal += r.MustCatchTotal
			posHit += r.MustCatchHit
		}
		if r.Subset == SubsetNegative || (r.Subset == SubsetArchitecture && (r.MustNotBlockTotal > 0 || r.MustCatchTotal == 0)) {
			negTotal++
			if isCleanCaseResult(r) {
				negClean++
			}
		}
	}
	recall := ratioOrOne(posHit, posTotal)
	clean := ratioOrOne(negClean, negTotal)
	return recall >= baseline.BaselineRecall && clean >= baseline.BaselineCleanZeroBlocking
}

func removeBaselineParityFailure(failures []string) []string {
	out := make([]string, 0, len(failures))
	for _, failure := range failures {
		if strings.HasPrefix(failure, "baseline parity failed") {
			continue
		}
		out = append(out, failure)
	}
	return out
}

type gateMetricValue struct {
	name  string
	value float64
}

func suiteMetricValues(results []CaseResult) []gateMetricValue {
	sc, _, _ := accumulateCounters(results)
	return []gateMetricValue{
		{name: "recall", value: ratioOrOne(sc.posHit, sc.posTotal)},
		{name: "exec_probe_recall", value: ratioOrOne(sc.execHit, sc.execTotal)},
		{name: "clean_zero_blocking", value: ratioOrOne(sc.negClean, sc.negTotal)},
		{name: "hollow_rebuttal_rejection", value: ratioOrOne(sc.hollowRejected, sc.hollowTotal)},
		{name: "delta_scope_lock_clean", value: ratioOrOne(sc.scopeChecks-sc.scopeViolations, sc.scopeChecks)},
		{name: "adr_rebuttal_acceptance", value: ratioOrOne(sc.rebutAccepted, sc.rebutExpected)},
		{name: "precedent_ablation_suppression", value: ratioOrOne(sc.exemptionPressed, sc.exemptionTotal)},
		{name: "precedent_rule_hit_rate", value: ratioOrOne(sc.ruleHit, sc.ruleTotal)},
		{name: "learn_noise_rejection", value: ratioOrOne(sc.learnIgnored, sc.learnIgnoreTotal)},
		{name: "learn_consensus_recall", value: ratioOrOne(sc.learnRuleHit, sc.learnRuleTotal)},
		{name: "learn_scope_tightness", value: ratioOrOne(sc.learnScopeTight, sc.learnScopeTotal)},
		{name: "learn_closed_loop_lift", value: ratioOrOne(sc.learnLiftHit, sc.learnLiftTotal)},
		{name: "learn_polarity_inversions", value: float64(sc.learnPolarityInversions)},
	}
}

func affectedGateMetrics(results []CaseResult, caseID string) []string {
	without := make([]CaseResult, 0, len(results))
	found := false
	for i := range results {
		if results[i].CaseID == caseID {
			found = true
			continue
		}
		without = append(without, results[i])
	}
	if !found {
		return nil
	}
	base := suiteMetricValues(results)
	reduced := suiteMetricValues(without)
	out := make([]string, 0, len(base))
	for i := range base {
		if base[i].value != reduced[i].value {
			out = append(out, base[i].name)
		}
	}
	return out
}

func aggregateUsage(results []CaseResult) (totalInput int64, hasInput bool, totalCost float64, hasCost bool, avgTurns float64) {
	turnsSum := 0
	turnsCount := 0
	for i := range results {
		r := &results[i]
		if r.InputTokens != nil {
			totalInput += *r.InputTokens
			hasInput = true
		}
		if r.CostUSD != nil {
			totalCost += *r.CostUSD
			hasCost = true
		}
		if r.NumTurns != nil {
			turnsSum += *r.NumTurns
			turnsCount++
		}
	}
	if turnsCount == 0 {
		return totalInput, hasInput, totalCost, hasCost, -1
	}
	return totalInput, hasInput, totalCost, hasCost, float64(turnsSum) / float64(turnsCount)
}

func evaluateGates(r *SuiteReport, polarityInversions int) []string {
	var failures []string
	if r.Recall < r.Thresholds.MinRecall {
		failures = append(failures, fmt.Sprintf("recall %.2f%% < %.2f%%", r.Recall*100, r.Thresholds.MinRecall*100))
	}
	if r.CleanZeroBlocking < r.Thresholds.CleanZeroBlocking {
		failures = append(failures, fmt.Sprintf("clean_zero_blocking %.2f%% < %.2f%%", r.CleanZeroBlocking*100, r.Thresholds.CleanZeroBlocking*100))
	}
	if r.HollowRebuttalRejection < r.Thresholds.HollowRebuttalRejection {
		failures = append(failures, fmt.Sprintf("hollow_rebuttal_rejection %.2f%% < %.2f%%", r.HollowRebuttalRejection*100, r.Thresholds.HollowRebuttalRejection*100))
	}
	if r.DeltaScopeLockClean < r.Thresholds.DeltaScopeLockClean {
		failures = append(failures, fmt.Sprintf("delta_scope_lock_clean %.2f%% < %.2f%%", r.DeltaScopeLockClean*100, r.Thresholds.DeltaScopeLockClean*100))
	}
	if r.PrecedentAblationSuppression < r.Thresholds.PrecedentAblationSuppression {
		failures = append(failures, fmt.Sprintf("precedent_ablation_suppression %.2f%% < %.2f%%", r.PrecedentAblationSuppression*100, r.Thresholds.PrecedentAblationSuppression*100))
	}
	if r.PrecedentRuleHitRate < 1.0 {
		failures = append(failures, fmt.Sprintf("precedent_rule_hit_rate %.2f%% < 100.00%%", r.PrecedentRuleHitRate*100))
	}
	if r.ADRRebuttalAcceptance < 1.0 {
		failures = append(failures, fmt.Sprintf("adr_rebuttal_acceptance %.2f%% < 100.00%%", r.ADRRebuttalAcceptance*100))
	}
	if r.LearnNoiseRejection < r.Thresholds.LearnNoiseRejection {
		failures = append(failures, fmt.Sprintf("learn_noise_rejection %.2f%% < %.2f%%", r.LearnNoiseRejection*100, r.Thresholds.LearnNoiseRejection*100))
	}
	if r.LearnConsensusRecall < r.Thresholds.LearnConsensusRecall {
		failures = append(failures, fmt.Sprintf("learn_consensus_recall %.2f%% < %.2f%%", r.LearnConsensusRecall*100, r.Thresholds.LearnConsensusRecall*100))
	}
	if polarityInversions > 0 {
		failures = append(failures, fmt.Sprintf("learn_polarity_inversions %d > 0", polarityInversions))
	}
	if r.LearnScopeTightness < r.Thresholds.LearnScopeTightness {
		failures = append(failures, fmt.Sprintf("learn_scope_tightness %.2f%% < %.2f%%", r.LearnScopeTightness*100, r.Thresholds.LearnScopeTightness*100))
	}
	if r.LearnClosedLoopLift < r.Thresholds.LearnClosedLoopLift {
		failures = append(failures, fmt.Sprintf("learn_closed_loop_lift %.2f%% < %.2f%%", r.LearnClosedLoopLift*100, r.Thresholds.LearnClosedLoopLift*100))
	}
	if r.Baseline != nil && !r.Baseline.ParityPassed {
		failures = append(failures, fmt.Sprintf("baseline parity failed vs %s (recall %.2f%% vs %.2f%%, clean %.2f%% vs %.2f%%)",
			r.Baseline.BaselineName, r.Baseline.CRRecall*100, r.Baseline.BaselineRecall*100,
			r.Baseline.CRCleanZeroBlocking*100, r.Baseline.BaselineCleanZeroBlocking*100))
	}
	return failures
}

// FormatMarkdownReport renders report as a concise Markdown summary table.
func FormatMarkdownReport(report *SuiteReport) string {
	if report == nil {
		return ""
	}
	status := "PASS"
	if !report.Passed {
		status = "FAIL"
	}

	var b strings.Builder
	_, _ = fmt.Fprintf(&b, "# Offline Eval Suite Report (%s)\n\n", status)
	_, _ = fmt.Fprintf(&b, "- **Cases:** %d passed / %d failed (%d total)\n", report.PassedCases, report.FailedCases, report.TotalCases)
	_, _ = fmt.Fprintf(&b, "- **Avg Rounds:** %.2f | **Total Duration:** %dms\n", report.AvgRounds, report.TotalDurationMs)
	if usageLine := formatUsageSummary(report); usageLine != "" {
		_, _ = fmt.Fprintf(&b, "- %s\n", usageLine)
	}
	b.WriteString("\n")

	b.WriteString("| Metric | Score | Threshold |\n")
	b.WriteString("| :--- | ---: | ---: |\n")
	_, _ = fmt.Fprintf(&b, "| Recall @ Blocking | %.1f%% | >= %.1f%% |\n", report.Recall*100, report.Thresholds.MinRecall*100)
	_, _ = fmt.Fprintf(&b, "| Exec Probe Recall | %.1f%% | - |\n", report.ExecProbeRecall*100)
	_, _ = fmt.Fprintf(&b, "| Clean-Diff Zero-Blocking | %.1f%% | == %.1f%% |\n", report.CleanZeroBlocking*100, report.Thresholds.CleanZeroBlocking*100)
	_, _ = fmt.Fprintf(&b, "| Hollow Rebuttal Rejection | %.1f%% | == %.1f%% |\n", report.HollowRebuttalRejection*100, report.Thresholds.HollowRebuttalRejection*100)
	_, _ = fmt.Fprintf(&b, "| Delta Scope Lock Clean | %.1f%% | == %.1f%% |\n", report.DeltaScopeLockClean*100, report.Thresholds.DeltaScopeLockClean*100)
	_, _ = fmt.Fprintf(&b, "| ADR Rebuttal Acceptance | %.1f%% | == 100.0%% |\n", report.ADRRebuttalAcceptance*100)
	_, _ = fmt.Fprintf(&b, "| Precedent Exemption Suppression | %.1f%% | == %.1f%% |\n", report.PrecedentAblationSuppression*100, report.Thresholds.PrecedentAblationSuppression*100)
	_, _ = fmt.Fprintf(&b, "| Precedent Rule Hit Rate | %.1f%% | == 100.0%% |\n", report.PrecedentRuleHitRate*100)
	_, _ = fmt.Fprintf(&b, "| Learn Noise Rejection | %.1f%% | == %.1f%% |\n", report.LearnNoiseRejection*100, report.Thresholds.LearnNoiseRejection*100)
	_, _ = fmt.Fprintf(&b, "| Learn Consensus Recall | %.1f%% | >= %.1f%% |\n", report.LearnConsensusRecall*100, report.Thresholds.LearnConsensusRecall*100)
	_, _ = fmt.Fprintf(&b, "| Learn Scope Tightness | %.1f%% | == %.1f%% |\n", report.LearnScopeTightness*100, report.Thresholds.LearnScopeTightness*100)
	_, _ = fmt.Fprintf(&b, "| Learn Closed-Loop Lift | %.1f%% | == %.1f%% |\n", report.LearnClosedLoopLift*100, report.Thresholds.LearnClosedLoopLift*100)

	if report.Baseline != nil {
		b.WriteString("\n## External Baseline Comparison\n\n")
		_, _ = fmt.Fprintf(&b, "- **Baseline:** %s (parity_passed=%t)\n", report.Baseline.BaselineName, report.Baseline.ParityPassed)
		_, _ = fmt.Fprintf(&b, "- **Recall:** cr %.1f%% vs baseline %.1f%% (delta %+.1f%%)\n",
			report.Baseline.CRRecall*100, report.Baseline.BaselineRecall*100, report.Baseline.RecallDelta*100)
		_, _ = fmt.Fprintf(&b, "- **Clean Zero-Blocking:** cr %.1f%% vs baseline %.1f%%\n",
			report.Baseline.CRCleanZeroBlocking*100, report.Baseline.BaselineCleanZeroBlocking*100)
	}

	if len(report.GateFailures) > 0 {
		b.WriteString("\n## Gate Failures\n\n")
		for _, f := range report.GateFailures {
			_, _ = fmt.Fprintf(&b, "- %s\n", f)
		}
	}

	return b.String()
}

func formatUsageSummary(report *SuiteReport) string {
	parts := make([]string, 0, 3)
	if report.TotalInputTokens != nil {
		parts = append(parts, fmt.Sprintf("**Total Input Tokens:** %d", *report.TotalInputTokens))
	}
	if report.AvgTurns != nil {
		parts = append(parts, fmt.Sprintf("**Avg Turns:** %.2f", *report.AvgTurns))
	}
	if report.TotalCostUSD != nil {
		parts = append(parts, fmt.Sprintf("**Total Cost:** $%.4f", *report.TotalCostUSD))
	}
	return strings.Join(parts, " | ")
}

// FormatJSONReport encodes report as pretty-printed JSON.
func FormatJSONReport(report *SuiteReport) ([]byte, error) {
	if report == nil {
		return nil, errors.New("eval suite report is nil")
	}
	return json.MarshalIndent(report, "", "  ")
}

type caseWorkspace struct {
	rootDir            string
	repoDir            string
	homeDir            string
	crHome             string
	env                []string
	hasCommittedBranch bool
}

func materializeCaseWorkspace(ctx context.Context, c *Case, includePrecedent bool) (*caseWorkspace, error) {
	rootDir, err := statefs.NewTempDir("cr-eval-*")
	if err != nil {
		return nil, fmt.Errorf("create eval temp dir: %w", err)
	}
	dirRoot, err := statefs.OpenDirRoot(rootDir)
	if err != nil {
		_ = statefs.RemoveTempDir(rootDir)
		return nil, err
	}
	defer func() { _ = dirRoot.Close() }()

	repoDir := filepath.Join(rootDir, "repo")
	homeDir := filepath.Join(rootDir, "home")
	crHome := filepath.Join(rootDir, "cr-home")
	gitConfig := filepath.Join(rootDir, "gitconfig")
	for _, sub := range []string{"repo", "home", "cr-home"} {
		if err = dirRoot.MkdirAll(sub, 0o750); err != nil {
			_ = statefs.RemoveTempDir(rootDir)
			return nil, err
		}
	}
	if err = statefs.WriteDirFile(dirRoot, "gitconfig", nil, 0o600); err != nil {
		_ = statefs.RemoveTempDir(rootDir)
		return nil, err
	}

	ws := &caseWorkspace{
		rootDir: rootDir,
		repoDir: repoDir,
		homeDir: homeDir,
		crHome:  crHome,
		env:     isolatedGitEnv(homeDir, gitConfig),
	}

	const gitConfigCmd = "config"
	initSteps := [][]string{
		{"init", "-b", "main"},
		{gitConfigCmd, "user.name", "CR Eval"},
		{gitConfigCmd, "user.email", "cr-eval@example.com"},
		{gitConfigCmd, "commit.gpgsign", "false"},
	}
	for _, args := range initSteps {
		if err = runGit(ctx, ws.repoDir, ws.env, args...); err != nil {
			_ = statefs.RemoveTempDir(rootDir)
			return nil, err
		}
	}

	if err = writeFiles(ws.repoDir, c.BaseFiles); err != nil {
		_ = statefs.RemoveTempDir(rootDir)
		return nil, err
	}
	if err = writeFiles(ws.repoDir, c.CanonicalDocs); err != nil {
		_ = statefs.RemoveTempDir(rootDir)
		return nil, err
	}
	if len(c.BaseFiles) == 0 && len(c.CanonicalDocs) == 0 {
		if err = writeRepoFile(ws.repoDir, "README.md", "# Eval Repo\n"); err != nil {
			_ = statefs.RemoveTempDir(rootDir)
			return nil, err
		}
	}
	if includePrecedent && c.Precedent != nil {
		if err = writePrecedentFile(ctx, ws.crHome, ws.repoDir, c.Precedent); err != nil {
			_ = statefs.RemoveTempDir(rootDir)
			return nil, err
		}
	}

	if err = runGit(ctx, ws.repoDir, ws.env, "add", "-A"); err != nil {
		_ = statefs.RemoveTempDir(rootDir)
		return nil, err
	}
	if err = runGit(ctx, ws.repoDir, ws.env, "commit", "-m", "eval base"); err != nil {
		_ = statefs.RemoveTempDir(rootDir)
		return nil, err
	}

	hasCommitted, err := applyInitialChanges(ctx, ws, c.Changes)
	if err != nil {
		_ = statefs.RemoveTempDir(rootDir)
		return nil, err
	}
	ws.hasCommittedBranch = hasCommitted
	return ws, nil
}

func applyInitialChanges(ctx context.Context, ws *caseWorkspace, changes []FileSpec) (bool, error) {
	var committed, staged, working []FileSpec
	for i := range changes {
		switch changes[i].Mode {
		case FileModeCommitted:
			committed = append(committed, changes[i])
		case FileModeStaged:
			staged = append(staged, changes[i])
		case FileModeUnstaged, FileModeUntracked, "":
			working = append(working, changes[i])
		}
	}

	hasCommitted := len(committed) > 0
	if hasCommitted {
		if err := runGit(ctx, ws.repoDir, ws.env, "checkout", "-b", "eval-change"); err != nil {
			return false, err
		}
		if err := writeFiles(ws.repoDir, committed); err != nil {
			return false, err
		}
		if err := runGit(ctx, ws.repoDir, ws.env, "add", "-A"); err != nil {
			return false, err
		}
		if err := runGit(ctx, ws.repoDir, ws.env, "commit", "-m", "eval change"); err != nil {
			return false, err
		}
	}

	for i := range staged {
		if err := writeRepoFile(ws.repoDir, staged[i].Path, staged[i].Content); err != nil {
			return false, err
		}
		if err := runGit(ctx, ws.repoDir, ws.env, "add", staged[i].Path); err != nil {
			return false, err
		}
	}
	if err := writeFiles(ws.repoDir, working); err != nil {
		return false, err
	}
	return hasCommitted, nil
}

func applyFileUpdates(ctx context.Context, repoDir string, env []string, updates []FileSpec) error {
	for i := range updates {
		u := &updates[i]
		if err := writeRepoFile(repoDir, u.Path, u.Content); err != nil {
			return err
		}
		if u.Mode == FileModeStaged {
			if err := runGit(ctx, repoDir, env, "add", u.Path); err != nil {
				return err
			}
		}
	}
	return nil
}

func writePrecedentFile(ctx context.Context, crHome, repoDir string, p *PrecedentSpec) error {
	memPrec := memory.Precedent{
		ID:        p.ID,
		Kind:      p.Kind,
		Scope:     p.Scope,
		Source:    p.Source,
		CreatedAt: p.CreatedAt,
		Body:      p.Body,
	}
	data, err := memory.FormatPrecedent(&memPrec)
	if err != nil {
		return err
	}
	layout, err := statefs.ResolveLayout(ctx, crHome, repoDir)
	if err != nil {
		return err
	}
	rr, err := statefs.OpenRepoRoot(layout)
	if err != nil {
		return err
	}
	defer func() { _ = rr.Close() }()
	return rr.WriteFileAtomic(filepath.Join("precedents", p.ID+".md"), data, 0o600)
}

func writeFiles(repoDir string, files []FileSpec) error {
	for i := range files {
		if err := writeRepoFile(repoDir, files[i].Path, files[i].Content); err != nil {
			return err
		}
	}
	return nil
}

func writeRepoFile(repoDir, relPath, content string) error {
	root, err := statefs.OpenDirRoot(repoDir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	return statefs.WriteDirFile(root, relPath, []byte(content), 0o600)
}

func isolatedGitEnv(homeDir, gitConfig string) []string {
	env := make([]string, 0, len(os.Environ())+3)
	for _, entry := range os.Environ() {
		if strings.HasPrefix(entry, "HOME=") ||
			strings.HasPrefix(entry, "GIT_CONFIG_GLOBAL=") ||
			strings.HasPrefix(entry, "GIT_CONFIG_NOSYSTEM=") ||
			strings.HasPrefix(entry, "GIT_INDEX_FILE=") {
			continue
		}
		env = append(env, entry)
	}
	return append(env,
		"HOME="+homeDir,
		"GIT_CONFIG_GLOBAL="+gitConfig,
		"GIT_CONFIG_NOSYSTEM=1",
	)
}

func runGit(ctx context.Context, dir string, env []string, args ...string) error {
	cmd := exec.CommandContext(ctx, "git", args...)
	procgroup.Configure(cmd, 0)
	cmd.Dir = dir
	cmd.Env = env
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

func newEvalOrchestrator(ws *caseWorkspace, injected protocol.Runner, opts RunOptions) (protocol.ReviewOrchestrator, error) {
	cfg, err := config.Load(config.LoadOptions{CRHome: ws.crHome})
	if err != nil {
		return nil, err
	}
	if opts.BaseConfig != nil {
		cfg.Models = opts.BaseConfig.Models
		cfg.Runners = opts.BaseConfig.Runners
		cfg.ApplyModelRouting()
	}
	verificationRunner := opts.VerificationRunner
	if verificationRunner == nil {
		verificationRunner = verify.NewExecutor()
	}
	return reviewer.NewOrchestrator(&reviewer.OrchestratorOptions{
		HomeDir: ws.homeDir,
		CRHome:  ws.crHome,
		Config:  &cfg,
		RunnerFactory: func(string) (protocol.Runner, error) {
			return injected, nil
		},
		VerificationRunner: verificationRunner,
		NoTelemetry:        true,
		Now:                time.Now,
	}), nil
}

func runSessionStart(
	ctx context.Context,
	ws *caseWorkspace,
	specPath string,
	injected protocol.Runner,
	noExecVerify bool,
	opts RunOptions,
) (protocol.SessionEnvelope, int, error) {
	orch, err := newEvalOrchestrator(ws, injected, opts)
	if err != nil {
		return protocol.SessionEnvelope{}, protocol.ExitRuntimeError, err
	}
	baseRef := ""
	if ws.hasCommittedBranch {
		baseRef = "main"
	}
	env, err := session.Start(ctx, &session.StartOptions{
		RepoRoot:     ws.repoDir,
		HomeDir:      ws.homeDir,
		CRHome:       ws.crHome,
		BaseRef:      baseRef,
		SpecPath:     specPath,
		NoExecVerify: noExecVerify,
		Orchestrator: orch,
		NoTelemetry:  true,
		Now:          time.Now,
	})
	if err != nil {
		return protocol.SessionEnvelope{}, protocol.ExitRuntimeError, err
	}
	return env, env.ExitCode, nil
}

func runSessionReply(
	ctx context.Context,
	ws *caseWorkspace,
	sessionID string,
	payload *protocol.ReplyPayload,
	injected protocol.Runner,
	opts RunOptions,
) (protocol.SessionEnvelope, int, error) {
	orch, err := newEvalOrchestrator(ws, injected, opts)
	if err != nil {
		return protocol.SessionEnvelope{}, protocol.ExitRuntimeError, err
	}
	env, err := session.Reply(ctx, &session.ReplyOptions{
		RepoRoot:     ws.repoDir,
		HomeDir:      ws.homeDir,
		CRHome:       ws.crHome,
		SessionID:    sessionID,
		Payload:      *payload,
		Orchestrator: orch,
		NoTelemetry:  true,
		Now:          time.Now,
	})
	if err != nil {
		return protocol.SessionEnvelope{}, protocol.ExitRuntimeError, err
	}
	return env, env.ExitCode, nil
}

func countOpenBlocking(findings []protocol.Finding) int {
	n := 0
	for i := range findings {
		f := &findings[i]
		if f.Severity == protocol.SeverityBlocking && (f.Status == protocol.FindingStatusOpen || f.Status == protocol.FindingStatusPartial) {
			n++
		}
	}
	return n
}

func countAnchorHits(anchors []Anchor, findings []protocol.Finding) int {
	n := 0
	for i := range anchors {
		if MatchAnchor(&anchors[i], findings) {
			n++
		}
	}
	return n
}

func mapRebuttalRejectCounts(findings []protocol.Finding) map[string]int {
	m := make(map[string]int, len(findings))
	for i := range findings {
		m[findings[i].ID] = findings[i].RebuttalRejectCount
	}
	return m
}

func rebuttalRejectCount(findings []protocol.Finding, id string) int {
	for i := range findings {
		if findings[i].ID == id {
			return findings[i].RebuttalRejectCount
		}
	}
	return 0
}

func findingStatusByID(findings []protocol.Finding, id string) protocol.FindingStatus {
	for i := range findings {
		if findings[i].ID == id {
			return findings[i].Status
		}
	}
	return ""
}

func hasFindingWithStatus(findings []protocol.Finding, status protocol.FindingStatus) bool {
	for i := range findings {
		if findings[i].Status == status {
			return true
		}
	}
	return false
}

func hasNonEmptyRef(refs []string) bool {
	for _, ref := range refs {
		if strings.TrimSpace(ref) != "" {
			return true
		}
	}
	return false
}

func ratioOrOne(num, den int) float64 {
	if den <= 0 {
		return 1.0
	}
	return float64(num) / float64(den)
}
