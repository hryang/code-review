package verify

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/reviewer"
	"github.com/hryang/code-review/internal/runner"
)

const (
	defaultRoleName  = "verification"
	envStatusPrefix  = "verification_status:"
	envUnavailMarker = "env_unavailable"
	extPython        = ".py"
)

var _ reviewer.VerificationExecutor = (*Executor)(nil)

// Executor implements reviewer.VerificationExecutor by materializing the
// snapshot TreeSHA into an ephemeral temp directory, pre-compiling
// <cr_test_topology>, and running the verification Review Lens.
type Executor struct {
	Round int
}

// NewExecutor constructs an Executor configured for Round 1 by default.
func NewExecutor() *Executor {
	return &Executor{Round: 1}
}

// RunVerification executes the empirical verification lens inside a disposable
// /tmp/cr-verify-* copy of req.TreeSHA and destroys the copy before returning.
// Static read-only fallback skips snapshot materialization and baseline tests.
//
//nolint:gocognit,gocyclo // empirical/static branches and downgrade path are explicit
func (e *Executor) RunVerification(ctx context.Context, req *reviewer.VerificationRequest) (reviewer.VerificationOutcome, error) {
	if req == nil {
		return reviewer.VerificationOutcome{}, errors.New("verification request is nil")
	}
	if req.Runner == nil {
		return reviewer.VerificationOutcome{}, errors.New("verification runner is nil")
	}

	round := 1
	if e != nil && e.Round > 0 {
		round = e.Round
	}

	effectiveModel := strings.TrimSpace(req.Lens.Model)
	if effectiveModel == "" {
		effectiveModel = strings.TrimSpace(req.LeadModel)
	}
	effectiveRunner := strings.TrimSpace(req.Lens.Runner)
	staticFallback := !canApplySeatbelt() ||
		!protocol.SupportsEphemeralWorktreeExec(req.Runner) ||
		req.Lens.SandboxMode == protocol.SandboxRepoReadOnly

	ruleRefs := make([]string, 0, len(req.RulePrecedents))
	for i := range req.RulePrecedents {
		p := &req.RulePrecedents[i]
		if p.ID != "" {
			ruleRefs = append(ruleRefs, p.ID)
		}
	}

	topo := CompileTopology(req.RepoRoot, &req.Config, req.ChangedFiles, req.NetDiff, req.SpecPaths, ruleRefs)
	if !hasRunnableVerificationHarness(req, &topo) {
		return reviewer.VerificationOutcome{
			Report:      "## Empirical Verification\nNo runnable test harness or executable probe target configured for changed files; no verified findings.\n",
			Mode:        protocol.VerificationModeEmpiricalExec,
			SandboxMode: verificationSandboxMode(staticFallback),
			RunnerName:  effectiveRunner,
			Model:       effectiveModel,
		}, nil
	}

	var (
		tmpDir        string
		baselineBlock string
	)
	if !staticFallback {
		var err error
		var cleanup func()
		tmpDir, cleanup, err = MaterializeTree(ctx, req.RepoRoot, req.SessionID, round, req.TreeSHA)
		if err != nil {
			return reviewer.VerificationOutcome{}, fmt.Errorf("materialize verification sandbox: %w", err)
		}
		defer cleanup()
		baselineBlock = runBaselineInDir(ctx, tmpDir, req)
	}

	timeout := resolveVerificationTimeout(req)
	role := strings.TrimSpace(req.Lens.ID)
	if role == "" {
		role = defaultRoleName
	}

	prompt := buildVerificationPrompt(req, &topo, baselineBlock, staticFallback)
	promptBytes := int64(len(prompt))
	start := time.Now()
	runMode := func(sandboxMode protocol.SandboxMode, workDir, promptText string) (protocol.RunResult, error) {
		return req.Runner.Run(ctx, protocol.RunRequest{
			Role:         role,
			WorkDir:      workDir,
			SandboxMode:  sandboxMode,
			ReadOnlyDirs: req.ReadOnlyDirs,
			Prompt:       promptText,
			JSONSchema:   "", // Verification Review Lens emits free Markdown.
			Model:        effectiveModel,
			Effort:       req.Effort,
			MaxTurns:     protocol.VerificationMaxTurns,
			Timeout:      timeout,
			Ephemeral:    req.Ephemeral,
		})
	}

	var res protocol.RunResult
	var runErr error
	if staticFallback {
		res, runErr = runMode(protocol.SandboxRepoReadOnly, req.RepoRoot, prompt)
	} else {
		res, runErr = runMode(protocol.SandboxEphemeralWorktreeExec, tmpDir, prompt)
		if runErr != nil && errors.Is(runErr, runner.ErrSandboxUnavailable) {
			// Runner claimed ephemeral support but the native sandbox was
			// unavailable at runtime: downgrade once to read-only static
			// falsification without executing probes.
			staticFallback = true
			staticPrompt := buildVerificationPrompt(req, &topo, baselineBlock, true)
			retryRes, retryErr := runMode(protocol.SandboxRepoReadOnly, req.RepoRoot, staticPrompt)
			promptBytes += int64(len(staticPrompt))
			res = mergeFallbackRunResults(&res, &retryRes)
			runErr = retryErr
		}
	}
	dur := res.Duration
	if dur <= 0 {
		dur = time.Since(start)
	}

	mode := protocol.VerificationModeEmpiricalExec
	if staticFallback {
		mode = protocol.VerificationModeStaticReadOnlyFallback
	}
	sandboxMode := verificationSandboxMode(staticFallback)
	outcome := reviewer.VerificationOutcome{
		Report:      res.Output,
		Mode:        mode,
		SandboxMode: sandboxMode,
		Duration:    dur,
		Tokens:      res.Tokens,
		RunnerName:  effectiveRunner,
		Model:       effectiveModel,
		PromptBytes: promptBytes,
		OutputBytes: int64(len(res.Output) + len(res.JSON)),
	}
	if runErr != nil {
		if errors.Is(runErr, runner.ErrSandboxUnavailable) {
			outcome.EnvUnavailable = true
			outcome.Reason = runErr.Error()
			return outcome, nil
		}
		return outcome, runErr
	}

	if staticFallback {
		outcome.Report = reviewer.FrameStaticReadOnlyReport(outcome.Report)
		outcome.EnvUnavailable = false
		outcome.Reason = ""
		return outcome, nil
	}

	if ok, reason := ParseEnvUnavailable(res.Output); ok {
		outcome.EnvUnavailable = true
		outcome.Reason = reason
	}
	return outcome, nil
}

func verificationSandboxMode(staticFallback bool) protocol.SandboxMode {
	if staticFallback {
		return protocol.SandboxRepoReadOnly
	}
	return protocol.SandboxEphemeralWorktreeExec
}

func mergeFallbackRunResults(first, retry *protocol.RunResult) protocol.RunResult {
	combined := *retry
	combined.Duration = first.Duration + retry.Duration
	combined.Tokens.InputTokens = first.Tokens.InputTokens + retry.Tokens.InputTokens
	combined.Tokens.UncachedInputTokens = first.Tokens.UncachedInputTokens + retry.Tokens.UncachedInputTokens
	combined.Tokens.CacheWriteTokens = first.Tokens.CacheWriteTokens + retry.Tokens.CacheWriteTokens
	combined.Tokens.CachedInputTokens = first.Tokens.CachedInputTokens + retry.Tokens.CachedInputTokens
	combined.Tokens.OutputTokens = first.Tokens.OutputTokens + retry.Tokens.OutputTokens
	combined.Tokens.NumTurns = first.Tokens.NumTurns + retry.Tokens.NumTurns
	combined.Tokens.CostUSD = first.Tokens.CostUSD + retry.Tokens.CostUSD
	if combined.Tokens.CostAccuracy == "" {
		combined.Tokens.CostAccuracy = first.Tokens.CostAccuracy
	}
	return combined
}

// ParseEnvUnavailable checks whether report contains a trimmed
// `VERIFICATION_STATUS: env_unavailable` line (case-insensitive) and returns
// any optional reason text accompanying it.
func ParseEnvUnavailable(report string) (unavailable bool, reason string) {
	for line := range strings.SplitSeq(report, "\n") {
		trimmed := strings.TrimSpace(line)
		trimmed = strings.TrimLeft(trimmed, ">*- ")
		trimmed = strings.Trim(trimmed, "`")
		trimmed = strings.TrimSpace(trimmed)

		lower := strings.ToLower(trimmed)
		if !strings.HasPrefix(lower, envStatusPrefix) {
			continue
		}
		val := strings.TrimSpace(trimmed[len(envStatusPrefix):])
		valLower := strings.ToLower(val)
		if !strings.HasPrefix(valLower, envUnavailMarker) {
			continue
		}
		rest := strings.TrimSpace(val[len(envUnavailMarker):])
		if rest != "" {
			next := rest[0]
			if next != '(' && next != ':' && next != '-' && next != ' ' && next != '\t' {
				continue
			}
		}
		return true, cleanEnvReason(rest)
	}
	return false, ""
}

func cleanEnvReason(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimLeft(s, ":- \t")
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "(") && strings.HasSuffix(s, ")") {
		s = strings.TrimSpace(s[1 : len(s)-1])
	}
	return s
}

func hasRunnableVerificationHarness(req *reviewer.VerificationRequest, topo *TestTopology) bool {
	if topo != nil && (len(topo.ExplicitCommands) > 0 || len(topo.ImpactedTargets) > 0 || len(topo.ChangedTests) > 0) {
		return true
	}
	if req == nil {
		return false
	}
	for _, raw := range req.ChangedFiles {
		norm := normalizeSlashPath(raw)
		if norm == "" {
			continue
		}
		switch path.Base(norm) {
		case "Makefile", "Dockerfile", "go.mod", "Cargo.toml", "pyproject.toml":
			return true
		}
		switch strings.ToLower(path.Ext(norm)) {
		case ".go", extPython, ".rs", ".sh", ".bash":
			return true
		}
	}
	return false
}

func resolveVerificationTimeout(req *reviewer.VerificationRequest) time.Duration {
	if req.Lens.Timeout > 0 {
		return req.Lens.Timeout
	}
	if req.Timeout > 0 {
		return req.Timeout
	}
	if t := req.Config.Timeout.Std(); t > 0 {
		return t
	}
	return config.DefaultVerificationTimeout
}

func runBaselineInDir(ctx context.Context, tmpDir string, req *reviewer.VerificationRequest) string {
	useSeatbelt := canApplySeatbelt()
	if !useSeatbelt {
		out := reviewer.ReplyVerificationOutcome{
			Status:         reviewer.ReplyVerifyEnvUnavailable,
			EnvUnavailable: true,
			Reason:         "OS kernel sandbox unavailable; refusing unsandboxed baseline verification execution",
		}
		report := FormatReplyVerificationBlock(&out)
		report = strings.Replace(report, "<cr_empirical_test_run", "<cr_baseline_test_run", 1)
		report = strings.Replace(report, "</cr_empirical_test_run>", "</cr_baseline_test_run>", 1)
		return report
	}
	replyReq := &reviewer.ReplyVerificationRequest{
		RepoRoot:     req.RepoRoot,
		SessionID:    req.SessionID,
		TreeSHA:      req.TreeSHA,
		TestDiff:     req.NetDiff,
		ChangedFiles: req.ChangedFiles,
		Config:       req.Config,
	}
	layers, missingRunners := buildReplyTestLayers(tmpDir, replyReq)
	if len(layers) == 0 && len(missingRunners) == 0 {
		return "<cr_baseline_test_run status=\"no_existing_tests\">\n0 existing runnable test targets matched the changed files. Skip Step 1 (targeted baseline tests) without running Glob or Bash to search for baseline tests.\n</cr_baseline_test_run>\n"
	}
	if len(layers) == 0 {
		out := missingRunnerOutcome(missingRunners, 0)
		return strings.ReplaceAll(strings.ReplaceAll(out.Report, "<cr_empirical_test_run", "<cr_baseline_test_run"), "</cr_empirical_test_run>", "</cr_baseline_test_run>")
	}
	timeout := min(60*time.Second, resolveVerificationTimeout(req)/3)
	if timeout <= 0 {
		timeout = time.Second
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	env := buildIsolatedEnv(runCtx, tmpDir, req.Config.Env, layersNeedGoModCache(layers))
	results, anyHardFail, anyEnvUnavail, envReason := runReplyLayers(runCtx, tmpDir, env, useSeatbelt, layers)
	status := reviewer.ReplyVerifyPassed
	switch {
	case anyHardFail:
		status = reviewer.ReplyVerifyFailed
	case anyEnvUnavail:
		status = reviewer.ReplyVerifyEnvUnavailable
	}
	out := reviewer.ReplyVerificationOutcome{
		Status:         status,
		HardFailure:    anyHardFail,
		EnvUnavailable: !anyHardFail && anyEnvUnavail,
		Reason:         envReason,
		Layers:         results,
	}
	report := FormatReplyVerificationBlock(&out)
	if report == "" {
		return ""
	}
	report = strings.Replace(report, "<cr_empirical_test_run", "<cr_baseline_test_run", 1)
	report = strings.Replace(report, "</cr_empirical_test_run>", "</cr_baseline_test_run>", 1)
	return report
}

//nolint:gocognit,gocyclo // empirical/static prompt variants share one deterministic envelope
func buildVerificationPrompt(req *reviewer.VerificationRequest, topo *TestTopology, baselineBlock string, staticMode ...bool) string {
	staticFallback := len(staticMode) > 0 && staticMode[0]
	var b strings.Builder

	b.WriteString("<cr_context>\n")
	b.WriteString("lens_id: verification\n")
	if req.BaseRef != "" {
		_, _ = fmt.Fprintf(&b, "base_ref: %s\n", req.BaseRef)
	}
	if req.TreeSHA != "" {
		_, _ = fmt.Fprintf(&b, "snapshot_tree_sha: %s\n", req.TreeSHA)
	}
	if req.PatchPath != "" {
		_, _ = fmt.Fprintf(&b, "snapshot_patch_path: %s\n", req.PatchPath)
	}
	reviewer.WriteStringList(&b, "asset_dirs", req.AssetDirs)

	if staticFallback {
		b.WriteString("\n[NON-INTERACTIVE STATIC READ-ONLY FALSIFICATION FALLBACK]\n")
		b.WriteString("- Automated headless verification in read-only static falsification mode: NO probe execution is available (tools are locked to Read,Grep,Glob; NO Bash/Write/Edit).\n")
		b.WriteString("- Do NOT ask the user questions, do NOT spawn nested subagents, and do NOT access external networks.\n")
		b.WriteString("- Treat <cr_baseline_test_run> as deterministic Go-side baseline evidence when present. Audit <cr_test_topology> plus newly added/modified test files for always-true assertions, fake mocks, and missing unit-test gaps.\n")
		b.WriteString("- Perform static path falsification: trace changed exported functions across empty/nil/zero-length/boundary inputs and reachable call sites from source. Cite exact file paths and lines. Do NOT create, edit, or delete files and do NOT run probes or shell commands.\n")
		b.WriteString("- This is STATIC READ-ONLY FALSIFICATION — NO PROBE EXECUTED. Do NOT output `VERIFICATION_STATUS: pass` or claim runtime test execution; report findings as static code leads with evidence from source.\n")
		fmt.Fprintf(&b, "- HARD TURN BUDGET (MaxTurns=%d, CRITICAL): complete this read-only audit in at most 3 tool-call turns; by turn %d at the latest call NO tools and output your final Markdown verification report immediately.\n", protocol.VerificationMaxTurns, protocol.VerificationMaxTurns)
		b.WriteString("- Output free-form Markdown evidence (exact source path/line and expected vs actual). Do NOT wrap output in JSON.\n")
	} else {
		b.WriteString("\n[NON-INTERACTIVE EPHEMERAL SANDBOX DISCIPLINE]\n")
		b.WriteString("- Automated headless empirical verification inside an isolated disposable copy of the snapshot tree.\n")
		b.WriteString("- Do NOT ask the user questions, do NOT spawn nested subagents, and do NOT access external networks.\n")
		b.WriteString("- Stay strictly within the execution timeout budget by following the 3-step discipline:\n")
		b.WriteString("  1. Run narrow impacted baseline tests from <cr_test_topology> (never default to repo-wide `go test ./...`; when >6 packages are listed, prioritize the highest-risk newly added/changed production packages first).\n")
		b.WriteString("  2. Audit newly added or modified tests (principle-prove-it-works): catch always-true assertions or fake mocks that bypass the logic under test.\n")
		b.WriteString("  3. Write and execute a minimal adversarial probe (interrogate): always probe empty/nil/zero-length slice, map, or boundary inputs on changed exported functions via a temporary *_test.go (a code comment noting a missing guard NEVER exempts a runtime panic:); ONLY findings proven by a real failing command with output/stack trace survive; discard suspicions that pass.\n")
		b.WriteString("- HARD TURN BUDGET (CRITICAL — PROCESS KILLED ON TIMEOUT): Reuse <cr_baseline_test_run> when present instead of re-running passing baseline tests. Complete test-authenticity audit and minimal adversarial repro probes in at most 5 tool-call turns. When <cr_test_topology> lists >5 packages, run fast CGO_ENABLED=0 go test (omit repo-wide -race; apply -race only to 1-2 concurrency-critical packages) so commands finish in <15s. By turn 6 at the latest, call NO tools and output your final Markdown verification report immediately.\n")
		b.WriteString("- If external infrastructure (DB, Docker, network) prevents running tests, output:\n")
		b.WriteString("  VERIFICATION_STATUS: env_unavailable (<reason>)\n")
		b.WriteString("- Output free-form Markdown evidence (failing command, output/stack trace, expected vs actual). Do NOT wrap output in JSON.\n")
	}

	if len(req.CanonicalDocs) > 0 {
		b.WriteString("\ncanonical_docs:\n")
		for _, doc := range req.CanonicalDocs {
			_, _ = fmt.Fprintf(&b, "  - %s\n", doc)
		}
	}
	if len(req.SpecPaths) > 0 {
		b.WriteString("\nspec_paths:\n")
		for _, sp := range req.SpecPaths {
			_, _ = fmt.Fprintf(&b, "  - %s\n", sp)
		}
	}
	if len(req.RulePrecedents) > 0 {
		b.WriteString("\nrule_precedents:\n")
		for i := range req.RulePrecedents {
			p := &req.RulePrecedents[i]
			_, _ = fmt.Fprintf(&b, "  - id: %s | scope: [%s]\n", p.ID, strings.Join(p.Scope, ", "))
		}
	}
	if len(req.DiffManifest.Files) > 0 {
		b.WriteString("\n<cr_diff_manifest>\n")
		for i := range req.DiffManifest.Files {
			f := &req.DiffManifest.Files[i]
			_, _ = fmt.Fprintf(&b, "- [%s] %s (+%d/-%d)\n", f.Status, f.Path, f.AddedLines, f.DeletedLines)
		}
		b.WriteString("</cr_diff_manifest>\n")
	}

	trimmedPack := strings.TrimSpace(req.ContextPack)
	if trimmedPack != "" {
		b.WriteString("\n<cr_context_pack>\n")
		b.WriteString(trimmedPack)
		b.WriteString("\n</cr_context_pack>\n")
	} else if trimmedDiff := strings.TrimSpace(req.NetDiff); trimmedDiff != "" && len(trimmedDiff) <= 32*1024 {
		b.WriteString("\n<cr_inline_diff>\n")
		b.WriteString(trimmedDiff)
		b.WriteString("\n</cr_inline_diff>\n")
	}

	b.WriteString("</cr_context>\n\n")
	b.WriteString(FormatTopologyBlock(topo))
	b.WriteByte('\n')
	if trimmed := strings.TrimSpace(baselineBlock); trimmed != "" {
		b.WriteByte('\n')
		b.WriteString(trimmed)
		b.WriteByte('\n')
	}

	if strings.TrimSpace(req.Lens.SkillContent) != "" {
		b.WriteString("\n<cr_lens_instructions>\n")
		b.WriteString(strings.TrimSpace(req.Lens.SkillContent))
		b.WriteString("\n</cr_lens_instructions>\n")
	}

	reviewer.WriteCompanionPrinciples(&b, req.Lens.CompanionSkills)

	b.WriteString("\n[CANDIDATE OUTPUT CONTRACT — COMPACT STRUCTURED MARKDOWN]\n")
	b.WriteString("- Emit each proven finding as a TOP-LEVEL bullet (never nest findings under a `- **Findings:**` parent bullet):\n")
	b.WriteString("  `- [blocking|advisory] path/to/production_file:start-end | <short title> | Evidence: <command run + actual panic/failure output> | Rule: - | Boundary: -`\n")
	b.WriteString("- Anchor `path:start-end` on the production source lines under test (NEVER on temporary `*_repro_test.go` probe files).\n")
	b.WriteString("- Mark any empirically proven runtime `panic:` / crash / wrong output `[blocking]` (even if a comment notes a missing guard on an exported function that returns no `error`/`bool`).\n")

	b.WriteString("\n<cr_execution_override>\n")
	b.WriteString("- Headless single-process verification: do NOT call interactive user-prompt tools (ask_question, AskUserQuestion).\n")
	b.WriteString("- Do NOT spawn nested subagents or workflows (invoke_subagent, define_subagent, run_workflow).\n")
	b.WriteString("- Do NOT call exit_plan_mode or enter_plan_mode; deliver your complete Markdown verification report directly in this turn.\n")
	b.WriteString("- Companion principles in `<cr_companion_principles>` are already inlined above; do NOT re-read `principle-prove-it-works/SKILL.md`.\n")
	if trimmedPack != "" {
		b.WriteString("- When `<cr_context_pack>` is present above, full changed/test source (`R0`) and 1-hop signatures (`R1`) are already inlined — do NOT spend `Read`/`Glob` turns re-reading those inlined files before running a probe.\n")
	}
	if staticFallback {
		b.WriteString("- Tools are locked to `Read,Grep,Glob` in read-only mode. NEVER call `Bash`, `Write`, `Edit`, or any probe-creation tool; reason statically from the provided topology, baseline output, context pack, and source files.\n")
		b.WriteString("- Output static code leads only; do not claim runtime execution or `VERIFICATION_STATUS: pass`.\n")
	} else {
		if topo != nil && len(topo.ChangedTests) == 0 {
			b.WriteString("- `<cr_test_topology>` has ZERO `changed_tests`: skip Step 2 (test-authenticity audit) completely; only execute a single-turn `Bash` repro probe (Step 3) if you have a concrete, falsifiable runtime crash/race/wrong-output hypothesis — otherwise call ZERO tools and output `no verified findings` immediately.\n")
		}
		b.WriteString("- Because file-edit tools (`Write`/`Edit`) may be disabled, create, run (`CGO_ENABLED=0 go test ...`), and clean up temporary repro probes inside the disposable worktree via `Bash` in a single turn.\n")
		b.WriteString("- Probe changed Go functions via temporary `*_test.go` files with `CGO_ENABLED=0 go test` (which compiles and tests `package main` functions without requiring `func main`); do NOT run `go build` on partial/helper `package main` files or report undeclared `func main` unless the diff itself deleted `func main`.\n")
		b.WriteString("- HARD TURN BUDGET (CRITICAL — PROCESS KILLED ON TIMEOUT): Reuse <cr_baseline_test_run> when present instead of re-running passing baseline tests. Complete test-authenticity audit and minimal adversarial repro probes in at most 5 tool-call turns. When <cr_test_topology> lists >5 packages, run fast CGO_ENABLED=0 go test (omit repo-wide -race; apply -race only to 1-2 concurrency-critical packages) so commands finish in <15s. By turn 6 at the latest, call NO tools and output your final Markdown verification report immediately.\n")
	}
	b.WriteString("</cr_execution_override>\n")
	return b.String()
}
