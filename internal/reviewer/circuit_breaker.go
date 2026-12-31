package reviewer

import (
	"fmt"
	"slices"
	"strings"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/diffpack"
)

const (
	tokenAmpWarningThresholdTokens = 120000
	tokenAmpWarningRatio           = 20
)

func validateWaveCircuitBreakers(prep *round1Prep) error {
	if prep == nil {
		return nil
	}
	archShardCount := 0
	archModel := ""
	for i := range prep.tasks {
		task := &prep.tasks[i]
		if err := checkRoutineLensModelBreaker(task); err != nil {
			return err
		}
		if !taskCarriesArchitecture(task) {
			continue
		}
		if err := checkArchInlineNoiseBreaker(task); err != nil {
			return err
		}
		if strings.TrimSpace(task.lens.Model) != "" {
			archModel = task.lens.Model
		}
		archShardCount++
	}
	return checkArchShardCapBreaker(prep, archShardCount, archModel)
}

func taskCarriesArchitecture(task *waveTask) bool {
	if task == nil {
		return false
	}
	if task.lens.ID == lensIDArchitecture {
		return true
	}
	return slices.Contains(task.lens.AbsorbedLenses, lensIDArchitecture)
}

func checkRoutineLensModelBreaker(task *waveTask) error {
	l := &task.lens
	if task.isHeavyHost || l.HeavyHost || l.ID == lensIDArchitecture || len(l.Command) > 0 {
		return nil
	}
	effRunner := defaultIfEmpty(l.Runner, config.DefaultRunner)
	if config.CanonicalRunnerName(effRunner) != config.CanonicalRunnerName(config.DefaultRunner) {
		return nil
	}
	if l.ConfigModelExplicit {
		return nil
	}
	lowerModel := strings.ToLower(l.Model)
	if strings.Contains(lowerModel, "carbon") || strings.Contains(lowerModel, "opus") {
		return fmt.Errorf("circuit-breaker: routine lens %q attempted to use model %q without explicit config.yaml override", l.ID, l.Model)
	}
	return nil
}

func checkArchInlineNoiseBreaker(task *waveTask) error {
	if task.repoCtx == nil || task.repoCtx.ArchPackedDiff == nil {
		return nil
	}
	slicesList := diffpack.SplitUnifiedDiff(task.repoCtx.ArchPackedDiff.InlineBody, buildArchExplicitT0(task.repoCtx))
	for i := range slicesList {
		sl := &slicesList[i]
		if sl.Tier == diffpack.TierT2ALockfile || diffpack.IsLockfilePath(sl.Path) {
			return fmt.Errorf("circuit-breaker: architecture inline diff leaked lockfile %q", sl.Path)
		}
		if diffpack.IsBoilerplateSlice(sl) {
			return fmt.Errorf("circuit-breaker: architecture inline diff leaked non-design prose doc %q", sl.Path)
		}
	}
	return nil
}

func checkArchShardCapBreaker(prep *round1Prep, archShardCount int, archModel string) error {
	model := strings.TrimSpace(archModel)
	if model == "" {
		model = config.DefaultArchitectureModel
	}
	caps := archInlineCapsForModel(model)
	if isAbsorbedArchitectureMode(prep) && archShardCount > 0 {
		return checkAbsorbedArchShardCapBreaker(prep, model, caps)
	}
	if archShardCount <= 1 {
		return nil
	}
	for i := range prep.tasks {
		task := &prep.tasks[i]
		if !taskCarriesArchitecture(task) || task.repoCtx == nil || task.repoCtx.ArchPackedDiff == nil {
			continue
		}
		if len(task.repoCtx.ShardFiles) == 0 {
			continue
		}
		body := task.repoCtx.ArchPackedDiff.InlineBody
		if !fitsDualPromptCaps(body, caps.ShardEff, caps.ShardRaw) {
			return fmt.Errorf("circuit-breaker: architecture shard payload %d effective / %d raw bytes exceeds %d / %d",
				diffpack.EffectivePromptBytes(body), len(body), caps.ShardEff, caps.ShardRaw)
		}
	}
	cs := collectArchCandidates(&prep.repoCtx)
	maxAllowed := archMaxShards(cs.totalEff, cs.totalRaw, caps)
	plannedCount := prep.archPlannedShardCount
	if plannedCount <= 0 {
		plannedCount = len(buildArchShardContextsForModel(prep, model))
	}
	if plannedCount > maxAllowed {
		return fmt.Errorf("circuit-breaker: architecture planned shard count %d exceeds cap %d for %d effective / %d raw uncovered bytes",
			plannedCount, maxAllowed, cs.totalEff, cs.totalRaw)
	}
	if archShardCount > maxAllowed {
		return fmt.Errorf("circuit-breaker: architecture shard count %d exceeds cap %d for %d effective / %d raw uncovered bytes",
			archShardCount, maxAllowed, cs.totalEff, cs.totalRaw)
	}
	return nil
}

func isAbsorbedArchitectureMode(prep *round1Prep) bool {
	if prep == nil {
		return false
	}
	route := prep.route
	if !route.ArchGateActive {
		return false
	}
	if route.DocHost && route.Branch == 3 {
		return true
	}
	if route.ProductionHost && (route.Branch == 4 || route.Branch == 5) {
		return route.ArchitectureAbs
	}
	return false
}

func checkAbsorbedArchShardCapBreaker(prep *round1Prep, model string, caps archInlineCaps) error {
	heavyProfile := HeavyPackingProfile(prep.cfg.Models.Heavy.Model, prep.cfg.Session)
	for i := range prep.tasks {
		task := &prep.tasks[i]
		if !taskCarriesArchitecture(task) || task.repoCtx == nil {
			continue
		}
		if body := task.repoCtx.ArchPackedDiff; body != nil {
			if !fitsDualPromptCaps(body.InlineBody, caps.ShardEff, caps.ShardRaw) {
				return fmt.Errorf("circuit-breaker: architecture shard payload %d effective / %d raw bytes exceeds %d / %d",
					diffpack.EffectivePromptBytes(body.InlineBody), len(body.InlineBody), caps.ShardEff, caps.ShardRaw)
			}
		}
		if task.repoCtx.ShardPack != nil && diffpack.EffectivePromptBytes(task.repoCtx.ShardPack.Body) > heavyProfile.HardBytes {
			return fmt.Errorf("circuit-breaker: architecture shard pack %d effective bytes exceeds heavy hard cap %d",
				diffpack.EffectivePromptBytes(task.repoCtx.ShardPack.Body), heavyProfile.HardBytes)
		}
	}
	for i := range prep.tasks {
		task := &prep.tasks[i]
		if !taskIsHeavy(task) || task.shard == nil {
			continue
		}
		if prep.route.Branch == 4 && task.shard.Index == 1 {
			continue
		}
		if task.shard.PureTestOrFixture || task.shard.Tier == 2 || task.shard.Tier == 3 {
			return fmt.Errorf("circuit-breaker: heavy host task %q landed in non-production shard %d (tier=%d pure_test=%t)",
				task.lens.ID, task.shard.Index, task.shard.Tier, task.shard.PureTestOrFixture)
		}
	}
	_ = model
	return nil
}

func taskIsHeavy(task *waveTask) bool {
	if task == nil {
		return false
	}
	return task.isHeavyHost || task.lens.HeavyHost || strings.EqualFold(strings.TrimSpace(task.lens.Tier), tierNameHeavy)
}

func amplificationWarning(lensID, prompt string, inputTokens int64) *protocolWarningOrNil {
	if lensID == lensIDVerification || inputTokens <= tokenAmpWarningThresholdTokens {
		return nil
	}
	estTokens := max(int64(1), int64(len(prompt))/4)
	if inputTokens <= tokenAmpWarningRatio*estTokens {
		return nil
	}
	ratio := float64(inputTokens) / float64(estTokens)
	return &protocolWarningOrNil{
		lensID: lensID,
		msg:    fmt.Sprintf("lens %q consumed %d input tokens (%.1fx est prompt tokens %d)", lensID, inputTokens, ratio, estTokens),
	}
}

type protocolWarningOrNil struct {
	lensID string
	msg    string
}
