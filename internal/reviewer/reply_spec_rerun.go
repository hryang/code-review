package reviewer

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/diffpack"
	"github.com/hryang/code-review/internal/lens"
	"github.com/hryang/code-review/internal/memory"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/snapshot"
	"github.com/hryang/code-review/internal/telemetry"
)

type replySpecOutcome struct {
	report      string
	inputTokens int64
	summaries   []protocol.LensRunSummary
	warnings    []protocol.Warning
}

func replySpecPaths(req *protocol.ReplyRoundRequest) []string {
	if req == nil {
		return nil
	}
	out := make([]string, 0, len(req.ResolvedSpecPaths)+len(req.SpecRerunPaths)+1)
	seen := make(map[string]bool, len(req.ResolvedSpecPaths)+len(req.SpecRerunPaths)+1)
	add := func(raw string) {
		norm := normalizeRepoPath(raw)
		if norm == "" || seen[norm] {
			return
		}
		seen[norm] = true
		out = append(out, norm)
	}
	for _, p := range req.ResolvedSpecPaths {
		add(p)
	}
	add(req.ResolvedSpecPath)
	for _, p := range req.SpecRerunPaths {
		add(p)
	}
	return out
}

func (o *Orchestrator) runReplySpecRerun(
	ctx context.Context,
	rec *telemetry.Recorder,
	req *protocol.ReplyRoundRequest,
	cfg *config.Config,
	crHome string,
	docs *memory.CanonicalDocs,
	matchedPrecedents []memory.Precedent,
	readOnlyDirs []string,
) replySpecOutcome {
	repoRoot := filepath.Clean(req.RepoRoot)
	lenses, err := lens.ResolveAll(repoRoot, o.homeDir, crHome, cfg)
	if err != nil {
		return replySpecOutcome{
			summaries: []protocol.LensRunSummary{{
				Lens:   lensIDSpec,
				Status: "failed",
			}},
			warnings: []protocol.Warning{{
				Code:    protocol.WarningLensFailed,
				Lens:    lensIDSpec,
				Message: fmt.Sprintf("spec delta re-review lens resolution failed: %v", err),
			}},
		}
	}
	var specLens *lens.ResolvedLens
	for i := range lenses {
		if lenses[i].ID == lensIDSpec {
			copied := lenses[i]
			specLens = &copied
			break
		}
	}
	if specLens == nil || !specLens.Enabled {
		source := protocol.LensResolvedVendored
		if specLens != nil {
			source = specLens.ResolvedSource
		}
		rec.RecordRunnerInvocation(req.SessionID, req.Round, &telemetry.RunnerInvocationPayload{
			Role:            lensIDSpec,
			LensSource:      toTelemetryLensSource(source),
			SandboxMode:     protocol.SandboxRepoReadOnly,
			Status:          telemetry.RunnerStatusSkipped,
			SkipOrErrorCode: skipReasonDisabled,
		})
		return replySpecOutcome{
			summaries: []protocol.LensRunSummary{{
				Lens:           lensIDSpec,
				Status:         "skipped",
				ResolvedSource: source,
				SkipReason:     skipReasonDisabled,
			}},
		}
	}

	assetDirs, err := lens.MaterializeAssets(o.cacheRoot, specLens)
	if err != nil {
		return replySpecRunFailure(req, rec, specLens, defaultIfEmpty(specLens.Runner, config.DefaultRunner), specLens.Model, 0, 0, 0, err)
	}
	dirs := mergeReadOnlyDirs(assetDirs, readOnlyDirs)

	model := strings.TrimSpace(specLens.Model)
	if model == "" {
		model = strings.TrimSpace(cfg.Models.Light.Model)
	}
	if model == "" {
		model = config.DefaultLensModel
	}
	runnerName := defaultIfEmpty(specLens.Runner, defaultIfEmpty(cfg.LeadReviewer.Runner, config.DefaultRunner))

	specPaths := replySpecPaths(req)
	repoCtx := RepoContextSummary{
		BaseRef:           req.BaseRef,
		PatchPath:         req.PatchPath,
		RepoRoot:          repoRoot,
		NetDiff:           req.NetDiff,
		SpecPaths:         specPaths,
		MatchedPrecedents: matchedPrecedents,
		DiffManifest:      BuildDiffManifest(req.NetDiff, nil),
		SpecDeltaDiff:     req.SpecDeltaDiff,
	}
	if docs != nil {
		repoCtx.CanonicalDocs = *docs
	}
	var treeFS *snapshot.TreeFS
	var src fs.FS
	if looksLikeGitObjectSHA(req.TreeSHA) {
		opened, openErr := snapshot.OpenTreeFS(ctx, repoRoot, req.TreeSHA)
		if openErr != nil {
			return replySpecRunFailure(req, rec, specLens, runnerName, model, 0, 0, 0, fmt.Errorf("open snapshot TreeFS for %s: %w", req.TreeSHA, openErr))
		}
		treeFS = opened
		src = opened
		defer func() { _ = treeFS.Close() }()
	} else {
		src = os.DirFS(repoRoot)
	}
	repoCtx.SpecDocsBlock, repoCtx.OmittedSpecDocs, repoCtx.SpecDocsComplete, repoCtx.SpecDocsBytes = BuildSpecDocsBlock(src, specPaths, model)
	repoCtx.SpecDocsOmitted = len(repoCtx.OmittedSpecDocs)
	specDiffBody := buildInlineShardDiff(req.NetDiff)
	if diffpack.EffectivePromptBytes(specDiffBody) <= inlineCapForModel(model) {
		repoCtx.SpecInlineDiff = specDiffBody
		repoCtx.SpecDiffComplete = true
	}

	prompt := BuildLensPrompt(&LensPromptInput{
		Lens:      specLens,
		Context:   &repoCtx,
		AssetDirs: assetDirs,
	})
	runner, err := o.runnerFactory(runnerName)
	if err != nil {
		return replySpecRunFailure(req, rec, specLens, runnerName, model, int64(len(prompt)), 0, lensMaxTurns(specLens, &repoCtx), err)
	}
	timeout := cfg.Lenses[lensIDSpec].Timeout.Std()
	if timeout <= 0 {
		timeout = config.DefaultLensTimeout
	}
	maxTurns := lensMaxTurns(specLens, &repoCtx)
	start := o.now()
	res, err := runner.Run(ctx, protocol.RunRequest{
		Role:         lensIDSpec,
		WorkDir:      repoRoot,
		SandboxMode:  specLens.SandboxMode,
		ReadOnlyDirs: dirs,
		Prompt:       prompt,
		JSONSchema:   "",
		Model:        model,
		Effort:       lensReasoningEffort(specLens),
		MaxTurns:     maxTurns,
		Timeout:      timeout,
		Ephemeral:    !cfg.Session.KeepRunnerSessions,
	})
	dur := res.Duration
	if dur <= 0 {
		dur = o.now().Sub(start)
	}
	if err != nil {
		return replySpecRunFailure(req, rec, specLens, runnerName, model, int64(len(prompt)), dur, maxTurns, err)
	}
	if strings.TrimSpace(res.Output) == "" {
		return replySpecRunFailure(req, rec, specLens, runnerName, model, int64(len(prompt)), dur, maxTurns, errors.New("empty spec delta re-review report"))
	}

	payload := &telemetry.RunnerInvocationPayload{
		Role:        lensIDSpec,
		LensSource:  toTelemetryLensSource(specLens.ResolvedSource),
		SandboxMode: specLens.SandboxMode,
		Runner:      runnerName,
		Model:       model,
		Status:      telemetry.RunnerStatusOK,
		DurationMs:  elapsedMs(dur),
		PromptBytes: int64(len(prompt)),
		OutputBytes: int64(len(res.Output)),
		MaxTurns:    intPtrIfPositive(maxTurns),
	}
	applyPackTelemetry(payload, specLens, &repoCtx)
	applyPromptTelemetry(payload, prompt)
	fillTokenTelemetry(payload, finalizeInvocationTokens(cfg, lensIDSpec, runnerName, model, res.Tokens))
	rec.RecordRunnerInvocation(req.SessionID, req.Round, payload)
	return replySpecOutcome{
		report:      res.Output,
		inputTokens: res.Tokens.InputTokens,
		summaries: []protocol.LensRunSummary{{
			Lens:           lensIDSpec,
			Status:         "ok",
			ResolvedSource: specLens.ResolvedSource,
			DurationMs:     elapsedMs(dur),
		}},
	}
}

func replySpecRunFailure(
	req *protocol.ReplyRoundRequest,
	rec *telemetry.Recorder,
	specLens *lens.ResolvedLens,
	runnerName, model string,
	promptBytes int64,
	dur time.Duration,
	maxTurns int,
	err error,
) replySpecOutcome {
	statusStr, telStatus, warnCode := classifyLensRunError(err)
	source := protocol.LensResolvedVendored
	sandboxMode := protocol.SandboxRepoReadOnly
	if specLens != nil {
		source = specLens.ResolvedSource
		sandboxMode = specLens.SandboxMode
	}
	rec.RecordRunnerInvocation(req.SessionID, req.Round, &telemetry.RunnerInvocationPayload{
		Role:            lensIDSpec,
		LensSource:      toTelemetryLensSource(source),
		SandboxMode:     sandboxMode,
		Runner:          runnerName,
		Model:           model,
		Status:          telStatus,
		SkipOrErrorCode: warnCode,
		DurationMs:      elapsedMs(dur),
		PromptBytes:     promptBytes,
		MaxTurns:        intPtrIfPositive(maxTurns),
	})
	return replySpecOutcome{
		summaries: []protocol.LensRunSummary{{
			Lens:           lensIDSpec,
			Status:         statusStr,
			ResolvedSource: source,
			DurationMs:     elapsedMs(dur),
		}},
		warnings: []protocol.Warning{{
			Code:    warnCode,
			Lens:    lensIDSpec,
			Message: fmt.Sprintf("lens %q %s: %v", lensIDSpec, statusStr, err),
		}},
	}
}

func mergeReadOnlyDirs(assetDirs, sessionDirs []string) []string {
	out := make([]string, 0, len(assetDirs)+len(sessionDirs))
	seen := make(map[string]bool, len(assetDirs)+len(sessionDirs))
	for _, d := range assetDirs {
		clean := filepath.Clean(d)
		if d == "" || seen[clean] {
			continue
		}
		seen[clean] = true
		out = append(out, clean)
	}
	for _, d := range sessionDirs {
		clean := filepath.Clean(d)
		if d == "" || seen[clean] {
			continue
		}
		seen[clean] = true
		out = append(out, clean)
	}
	return out
}
