package verify

import (
	"context"
	"errors"
	"fmt"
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

	tmpDir, cleanup, err := MaterializeTree(ctx, req.RepoRoot, req.SessionID, round, req.TreeSHA)
	if err != nil {
		return reviewer.VerificationOutcome{}, fmt.Errorf("materialize verification sandbox: %w", err)
	}
	defer cleanup()

	ruleRefs := make([]string, 0, len(req.RulePrecedents))
	for i := range req.RulePrecedents {
		p := &req.RulePrecedents[i]
		if p.ID != "" {
			ruleRefs = append(ruleRefs, p.ID)
		}
	}

	topo := CompileTopology(req.RepoRoot, &req.Config, req.ChangedFiles, req.NetDiff, req.SpecPaths, ruleRefs)
	baselineBlock := runBaselineInDir(ctx, tmpDir, req)
	prompt := buildVerificationPrompt(req, &topo, baselineBlock)

	timeout := resolveVerificationTimeout(req)
	role := strings.TrimSpace(req.Lens.ID)
	if role == "" {
		role = defaultRoleName
	}

	start := time.Now()
	res, runErr := req.Runner.Run(ctx, protocol.RunRequest{
		Role:         role,
		WorkDir:      tmpDir,
		SandboxMode:  protocol.SandboxEphemeralWorktreeExec,
		ReadOnlyDirs: req.ReadOnlyDirs,
		Prompt:       prompt,
		JSONSchema:   "", // Empirical verification Review Lens emits free Markdown.
		Model:        req.Lens.Model,
		Effort:       req.Effort,
		Timeout:      timeout,
		Ephemeral:    req.Ephemeral,
	})
	dur := res.Duration
	if dur <= 0 {
		dur = time.Since(start)
	}

	outcome := reviewer.VerificationOutcome{
		Report:     res.Output,
		Duration:   dur,
		Tokens:     res.Tokens,
		RunnerName: req.Lens.Runner,
		Model:      req.Lens.Model,
	}
	if runErr != nil {
		if errors.Is(runErr, runner.ErrSandboxUnavailable) {
			outcome.EnvUnavailable = true
			outcome.Reason = runErr.Error()
			return outcome, nil
		}
		return outcome, runErr
	}

	if ok, reason := ParseEnvUnavailable(res.Output); ok {
		outcome.EnvUnavailable = true
		outcome.Reason = reason
	}
	return outcome, nil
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

func resolveVerificationTimeout(req *reviewer.VerificationRequest) time.Duration {
	if t := req.Config.Timeout.Std(); t > 0 {
		return t
	}
	if req.Timeout > 0 {
		return req.Timeout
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
		return ""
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

func buildVerificationPrompt(req *reviewer.VerificationRequest, topo *TestTopology, baselineBlock string) string {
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

	b.WriteString("\n[NON-INTERACTIVE EPHEMERAL SANDBOX DISCIPLINE]\n")
	b.WriteString("- Automated headless empirical verification inside an isolated disposable copy of the snapshot tree.\n")
	b.WriteString("- Do NOT ask the user questions, do NOT spawn nested subagents, and do NOT access external networks.\n")
	b.WriteString("- Stay strictly within the execution timeout budget by following the 3-step discipline:\n")
	b.WriteString("  1. Run narrow impacted baseline tests from <cr_test_topology> (never default to repo-wide `go test ./...`; when >6 packages are listed, prioritize the highest-risk newly added/changed production packages first).\n")
	b.WriteString("  2. Audit newly added or modified tests (principle-prove-it-works): catch always-true assertions or fake mocks that bypass the logic under test.\n")
	b.WriteString("  3. Write and execute a minimal adversarial probe (interrogate): ONLY findings proven by a real failing command with output/stack trace survive; discard suspicions that pass.\n")
	b.WriteString("- HARD TURN BUDGET (CRITICAL — PROCESS KILLED ON TIMEOUT): Reuse <cr_baseline_test_run> when present instead of re-running passing baseline tests. Complete test-authenticity audit and minimal adversarial repro probes in at most 5 tool-call turns. When <cr_test_topology> lists >5 packages, run fast CGO_ENABLED=0 go test (omit repo-wide -race; apply -race only to 1-2 concurrency-critical packages) so commands finish in <15s. By turn 6 at the latest, call NO tools and output your final Markdown verification report immediately.\n")
	b.WriteString("- If external infrastructure (DB, Docker, network) prevents running tests, output:\n")
	b.WriteString("  VERIFICATION_STATUS: env_unavailable (<reason>)\n")
	b.WriteString("- Output free-form Markdown evidence (failing command, output/stack trace, expected vs actual). Do NOT wrap output in JSON.\n")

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

	b.WriteString("\n<cr_execution_override>\n")
	b.WriteString("- Headless single-process verification: do NOT call interactive user-prompt tools (ask_question, AskUserQuestion).\n")
	b.WriteString("- Do NOT spawn nested subagents or workflows (invoke_subagent, define_subagent, run_workflow).\n")
	b.WriteString("- Do NOT call exit_plan_mode or enter_plan_mode; deliver your complete Markdown verification report directly in this turn.\n")
	b.WriteString("- HARD TURN BUDGET (CRITICAL — PROCESS KILLED ON TIMEOUT): Reuse <cr_baseline_test_run> when present instead of re-running passing baseline tests. Complete test-authenticity audit and minimal adversarial repro probes in at most 5 tool-call turns. When <cr_test_topology> lists >5 packages, run fast CGO_ENABLED=0 go test (omit repo-wide -race; apply -race only to 1-2 concurrency-critical packages) so commands finish in <15s. By turn 6 at the latest, call NO tools and output your final Markdown verification report immediately.\n")
	b.WriteString("</cr_execution_override>\n")
	return b.String()
}
