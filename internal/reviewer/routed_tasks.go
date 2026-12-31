package reviewer

import (
	"fmt"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/diffpack"
	"github.com/hryang/code-review/internal/lens"
	"github.com/hryang/code-review/internal/protocol"
)

func cloneResolvedLens(l *lens.ResolvedLens) lens.ResolvedLens {
	var out lens.ResolvedLens
	if l != nil {
		out = *l
		out.Paths = slices.Clone(l.Paths)
		out.Command = slices.Clone(l.Command)
		out.CompanionDirs = slices.Clone(l.CompanionDirs)
		out.CompanionSkills = slices.Clone(l.CompanionSkills)
		out.AbsorbedLenses = slices.Clone(l.AbsorbedLenses)
	}
	return out
}

func heavyHostLens(base *lens.ResolvedLens, cfg *config.Config, absorbed []string) lens.ResolvedLens {
	out := cloneResolvedLens(base)
	out.HeavyHost = true
	out.Model = cfg.Models.Heavy.Model
	out.Runner = cfg.Models.Heavy.Runner
	if strings.TrimSpace(out.Model) == "" {
		out.Model = config.DefaultArchitectureModel
	}
	if strings.TrimSpace(out.Runner) == "" {
		out.Runner = config.DefaultRunner
	}
	out.Tier = tierNameHeavy
	out.AbsorbedLenses = slices.Clone(absorbed)
	return out
}

func appendLensTask(prep *round1Prep, req *protocol.Round1Request, tasks *[]waveTask,
	l lens.ResolvedLens, shard *ReviewShard, repoCtx *RepoContextSummary, heavyHost bool, //nolint:gocritic // lens value matches task builder call sites
) {
	if repoCtx == nil {
		ctxCopy := prep.repoCtx
		repoCtx = &ctxCopy
	}
	if subshards := prep.splitShardForStaticLens(req, &l, shard, repoCtx, heavyHost); len(subshards) > 0 {
		for k := range subshards {
			ss := &subshards[k]
			ctxCopy := *repoCtx
			ctxCopy.ShardFiles = slices.Clone(ss.Files)
			ctxCopy.ShardIndex = ss.Index
			ctxCopy.TotalShards = len(subshards)
			ctxCopy.ShardPack = ss.Pack
			ctxCopy.PatchPath = ss.PatchPath
			ctxCopy.ShardTier = ss.Tier
			ctxCopy.ShardTierKnown = true
			ctxCopy.ShardEffBytes = ss.EffBytes
			*tasks = append(*tasks, waveTask{lens: l, shard: ss, repoCtx: &ctxCopy, isHeavyHost: heavyHost})
		}
		return
	}
	*tasks = append(*tasks, waveTask{lens: l, shard: shard, repoCtx: repoCtx, isHeavyHost: heavyHost})
	_ = req
}

func splittableStaticLens(id string) bool {
	if id == lensIDStandards || id == lensIDSimplification {
		return true
	}
	return !isCoreHandledLens(id)
}

//nolint:gocyclo // guards profile thresholds and atomic sub-patch cache
func (prep *round1Prep) splitShardForStaticLens(
	req *protocol.Round1Request,
	l *lens.ResolvedLens,
	shard *ReviewShard,
	_ *RepoContextSummary,
	heavyHost bool,
) []ReviewShard {
	if prep == nil || l == nil || shard == nil || heavyHost || l.HeavyHost {
		return nil
	}
	if shard.Pool != tierNameHeavy || strings.TrimSpace(shard.Patch) == "" || len(shard.Files) == 0 {
		return nil
	}
	if !splittableStaticLens(l.ID) {
		return nil
	}
	profile := LensPackingProfile(l, prep.cfg.Session)
	limits := shardPackLimitsFromProfile(profile, prep.cfg.Session)
	if shard.EffBytes <= limits.HardBytes && len(shard.Files) <= limits.MaxFiles {
		return nil
	}
	key := fmt.Sprintf("%d|%s|%d|%d", shard.Index, profile.Tier, limits.HardBytes, limits.MaxFiles)
	if prep.lensSubShardCache != nil {
		if cached, ok := prep.lensSubShardCache[key]; ok {
			return cached
		}
	}
	src := prepArchSourceFS(prep)
	if src == nil {
		return nil
	}
	subs := PlanShardsForLenses(src, prep.repoRoot, shard.Patch, shard.Files, prep.cfg.Session, []lens.ResolvedLens{*l})
	if len(subs) <= 1 {
		return nil
	}
	for k := range subs {
		fileName := fmt.Sprintf("round-1.shard-%d.sub-%s-%d.patch", shard.Index, profile.Tier, k+1)
		subs[k].Pool = tierNameHeavy
		subs[k].Index = k + 1
		if prep.stateRoot != nil && req != nil && strings.TrimSpace(req.SessionID) != "" {
			rel := path.Join(prep.stateRoot.WorktreeRel(sessionsDirName, req.SessionID), fileName)
			if err := prep.stateRoot.WriteFileAtomic(rel, []byte(subs[k].Patch), 0o600); err == nil {
				subs[k].PatchPath = filepath.Join(prep.layout.RepoStateDir, filepath.FromSlash(rel))
			}
		}
		if strings.TrimSpace(subs[k].PatchPath) == "" {
			subs[k].PatchPath = shard.PatchPath
		}
	}
	if prep.lensSubShardCache == nil {
		prep.lensSubShardCache = make(map[string][]ReviewShard)
	}
	prep.lensSubShardCache[key] = subs
	return subs
}

func (*Orchestrator) appendCoreTaskIfEnabled(
	prep *round1Prep, req *protocol.Round1Request, tasks *[]waveTask, skipped *[]protocol.LensRunSummary,
	lenses []lens.ResolvedLens, lensID string, shard *ReviewShard, repoCtx *RepoContextSummary,
	absorbed []string, heavyHost bool, skipReason string,
) {
	l := resolvedLensByID(lenses, lensID)
	if l == nil {
		return
	}
	if !l.Enabled {
		*skipped = appendSkippedLens(prep, req, *skipped, l, skipReasonDisabled)
		return
	}
	if skipReason != "" {
		*skipped = appendSkippedLens(prep, req, *skipped, l, skipReason)
		return
	}
	taskLens := cloneResolvedLens(l)
	if heavyHost {
		taskLens = heavyHostLens(l, &prep.cfg, absorbed)
	} else if len(absorbed) > 0 {
		taskLens.AbsorbedLenses = slices.Clone(absorbed)
	}
	appendLensTask(prep, req, tasks, taskLens, shard, repoCtx, heavyHost)
}

func (o *Orchestrator) appendVerificationIfRunnable(
	prep *round1Prep, req *protocol.Round1Request, tasks *[]waveTask, skipped *[]protocol.LensRunSummary,
	lenses []lens.ResolvedLens,
) {
	v := resolvedLensByID(lenses, lensIDVerification)
	if v == nil {
		return
	}
	if !v.Enabled {
		*skipped = appendSkippedLens(prep, req, *skipped, v, skipReasonDisabled)
		return
	}
	if reason := o.verificationSkipReason(req); reason != "" {
		*skipped = appendSkippedLens(prep, req, *skipped, v, reason)
		return
	}
	ctxCopy := prep.repoCtx
	appendLensTask(prep, req, tasks, cloneResolvedLens(v), nil, &ctxCopy, false)
}

func appendLightSweepCorrectness(
	o *Orchestrator,
	prep *round1Prep,
	req *protocol.Round1Request,
	tasks *[]waveTask,
	skipped *[]protocol.LensRunSummary,
	lenses []lens.ResolvedLens,
	shard *ReviewShard,
	repoCtx *RepoContextSummary,
) {
	o.appendCoreTaskIfEnabled(prep, req, tasks, skipped, lenses, lensIDCorrectness, shard, repoCtx, nil, false, "")
	for i := len(*tasks) - 1; i >= 0; i-- {
		t := &(*tasks)[i]
		if t.lens.ID != lensIDCorrectness || t.shard != shard || t.isHeavyHost {
			continue
		}
		if canMergeCoreLens(&t.lens) {
			t.lens.ZeroTool = true
			t.lens.Model = prep.cfg.Models.Light.Model
			t.lens.Runner = prep.cfg.Models.Light.Runner
			if strings.TrimSpace(t.lens.Model) == "" {
				t.lens.Model = config.DefaultLensModel
			}
			if strings.TrimSpace(t.lens.Runner) == "" {
				t.lens.Runner = config.DefaultRunner
			}
		}
		break
	}
}

func (*Orchestrator) appendSecurityForShard(
	prep *round1Prep,
	req *protocol.Round1Request,
	tasks *[]waveTask,
	skipped *[]protocol.LensRunSummary,
	lenses []lens.ResolvedLens,
	shard *ReviewShard,
	repoCtx *RepoContextSummary,
) {
	security := resolvedLensByID(lenses, lensIDSecurity)
	if security == nil || !security.Enabled {
		return
	}
	if reason := securityLensSkipReason(prep, security, shardFilesForShard(shard, repoCtx)); reason != "" {
		*skipped = appendSkippedLens(prep, req, *skipped, security, reason)
		return
	}
	appendLensTask(prep, req, tasks, cloneResolvedLens(security), shard, repoCtx, false)
}

func (*Orchestrator) appendStandardsForShard(
	prep *round1Prep, req *protocol.Round1Request, tasks *[]waveTask, skipped *[]protocol.LensRunSummary,
	lenses []lens.ResolvedLens, shard *ReviewShard, repoCtx *RepoContextSummary, nonTier3 bool,
) {
	std := resolvedLensByID(lenses, lensIDStandards)
	if std == nil || !std.Enabled {
		return
	}
	if shard != nil && std.ID == lensIDStandards && shard.Tier == 3 && nonTier3 {
		*skipped = appendSkippedLens(prep, req, *skipped, std, skipReasonPathFilter)
		return
	}
	if reason := standardsShardSkipReason(std, prep, shardFilesForShard(shard, repoCtx)); reason != "" {
		*skipped = appendSkippedLens(prep, req, *skipped, std, reason)
		return
	}
	appendLensTask(prep, req, tasks, cloneResolvedLens(std), shard, repoCtx, false)
}

func shardFilesForShard(shard *ReviewShard, ctx *RepoContextSummary) []string {
	if shard != nil && len(shard.Files) > 0 {
		return shard.Files
	}
	if ctx != nil {
		return ctx.ShardFiles
	}
	return nil
}

func (*Orchestrator) appendSimplificationIfEnabled(
	prep *round1Prep, req *protocol.Round1Request, tasks *[]waveTask, lenses []lens.ResolvedLens,
	shard *ReviewShard, repoCtx *RepoContextSummary,
) {
	l := resolvedLensByID(lenses, lensIDSimplification)
	if l == nil || !l.Enabled {
		return
	}
	if shard != nil && shard.PureDoc {
		return
	}
	if repoCtx == nil {
		ctxCopy := prep.repoCtx
		repoCtx = &ctxCopy
	}
	appendLensTask(prep, req, tasks, cloneResolvedLens(l), shard, repoCtx, false)
}

func (o *Orchestrator) buildRoutedWaveTasks(
	prep *round1Prep,
	req *protocol.Round1Request,
	lenses []lens.ResolvedLens,
	specFound bool,
	archActive bool,
) (tasks []waveTask, skipped []protocol.LensRunSummary) {
	route := prep.route
	switch route.Branch {
	case 1, 6:
		return o.buildLegacyWaveTasks(prep, req, lenses, specFound, archActive)
	case 2:
		effLenses := slices.Clone(lenses)
		for i := range effLenses {
			if effLenses[i].ID == lensIDCorrectness &&
				canMergeCoreLens(&effLenses[i]) &&
				lens.ShouldActivate(&effLenses[i], req.ChangedFiles) {
				effLenses[i].ZeroTool = true
			}
		}
		if route.absorbs(lensIDSecurity) {
			effLenses = slices.DeleteFunc(effLenses, func(l lens.ResolvedLens) bool {
				return l.ID == lensIDSecurity
			})
			for i := range effLenses {
				if effLenses[i].ID == lensIDCorrectness {
					effLenses[i].AbsorbedLenses = append(slices.Clone(effLenses[i].AbsorbedLenses), lensIDSecurity)
				}
			}
		}
		return o.buildLegacyWaveTasks(prep, req, effLenses, specFound, archActive)
	case 3:
		return o.buildDocRouteTasks(prep, req, lenses, route, specFound)
	case 4:
		return o.buildBranch4Tasks(prep, req, lenses, route, specFound)
	case 5:
		return o.buildBranch5Tasks(prep, req, lenses, route, specFound)
	default:
		return o.buildLegacyWaveTasks(prep, req, lenses, specFound, archActive)
	}
}

func (o *Orchestrator) buildDocRouteTasks( //nolint:gocognit,gocyclo // branch-3 doc-host routing mirrors the documented host matrix
	prep *round1Prep,
	req *protocol.Round1Request,
	lenses []lens.ResolvedLens,
	route waveRouteDecision, //nolint:gocritic // value route mirrors computeWaveRoute output
	specFound bool,
) (tasks []waveTask, skipped []protocol.LensRunSummary) {
	skipped = make([]protocol.LensRunSummary, 0)
	heavyShards := prep.wavePlan.HeavyShards
	lightShards := prep.wavePlan.LightShards
	k := len(heavyShards)
	absorbedSpec := false
	if route.DocHost && k == 1 && route.Counts.NTest+route.Counts.NT2+route.Counts.NT3 == 0 && specFound {
		specLens := resolvedLensByID(lenses, lensIDSpec)
		if canMergeCoreLens(specLens) {
			absorbedSpec = true
		}
	}
	arch := resolvedLensByID(lenses, lensIDArchitecture)
	if route.DocHost && arch != nil { //nolint:nestif // doc-host task assembly is intentionally explicit
		for i := range heavyShards {
			s := &heavyShards[i]
			scoped := buildShardRepoContext(prep, s, max(1, k))
			if absorbedSpec {
				scoped.AbsorbedLenses = []string{lensIDSpec}
			}
			taskLens := cloneResolvedLens(arch)
			taskLens.HeavyHost = true
			taskLens.Model = prep.cfg.Models.Heavy.Model
			taskLens.Runner = prep.cfg.Models.Heavy.Runner
			if taskLens.Model == "" {
				taskLens.Model = config.DefaultArchitectureModel
			}
			if taskLens.Runner == "" {
				taskLens.Runner = config.DefaultRunner
			}
			taskLens.Tier = tierNameHeavy
			if absorbedSpec {
				taskLens.AbsorbedLenses = []string{lensIDSpec}
			}
			prepareTier0DocShardArchitectureContext(&scoped, taskLens.Model)
			taskLens.ZeroTool = k == 1 && archPromptCompleteForLens(&taskLens, &scoped, taskLens.Model)
			prep.archPlannedShardCount++
			appendLensTask(prep, req, &tasks, taskLens, s, &scoped, true)
		}
	} else if arch != nil && arch.Enabled {
		if reason := o.globalLensSkipReason(arch, req, specFound, archActiveForRoute(route, prep)); reason != "" {
			skipped = appendSkippedLens(prep, req, skipped, arch, reason)
		} else {
			ctxs := buildArchShardContextsForModel(prep, arch.Model)
			prep.archPlannedShardCount = len(ctxs)
			for i := range ctxs {
				c := ctxs[i]
				appendLensTask(prep, req, &tasks, cloneResolvedLens(arch), nil, &c, false)
			}
		}
	}
	if !absorbedSpec {
		appendSpecIndependentTask(prep, req, &tasks, &skipped, lenses, specFound, nil)
	}
	nonTier3Light := false
	for i := range heavyShards {
		s := &heavyShards[i]
		scoped := buildShardRepoContext(prep, s, max(1, k))
		if s.PureDoc {
			for _, id := range []string{lensIDCorrectness, lensIDSecurity, lensIDSimplification} {
				if l := resolvedLensByID(lenses, id); l != nil && l.Enabled {
					skipped = appendSkippedLens(prep, req, skipped, l, skipReasonNoCode)
				}
			}
		}
		o.appendStandardsForShard(prep, req, &tasks, &skipped, lenses, s, &scoped, nonTier3Light)
		appendCustomStaticLensesForShard(prep, req, &tasks, &skipped, lenses, s, &scoped, nonTier3Light)
	}
	for i := range lightShards {
		s := &lightShards[i]
		scoped := buildShardRepoContext(prep, s, len(lightShards))
		if s.PureDoc {
			o.appendStandardsForShard(prep, req, &tasks, &skipped, lenses, s, &scoped, false)
			continue
		}
		appendLightSweepCorrectness(o, prep, req, &tasks, &skipped, lenses, s, &scoped)
		o.appendSecurityForShard(prep, req, &tasks, &skipped, lenses, s, &scoped)
		o.appendStandardsForShard(prep, req, &tasks, &skipped, lenses, s, &scoped, true)
		o.appendSimplificationIfEnabled(prep, req, &tasks, lenses, s, &scoped)
		appendCustomStaticLensesForShard(prep, req, &tasks, &skipped, lenses, s, &scoped, true)
	}
	o.appendVerificationIfRunnable(prep, req, &tasks, &skipped, lenses)
	return tasks, skipped
}

func archActiveForRoute(route waveRouteDecision, prep *round1Prep) bool { //nolint:gocritic // value route mirrors computeWaveRoute output
	if prep == nil {
		return false
	}
	return route.ArchGateActive || len(prep.repoCtx.Architecture.Signals) > 0
}

func appendSpecIndependentTask(
	prep *round1Prep, req *protocol.Round1Request, tasks *[]waveTask,
	skipped *[]protocol.LensRunSummary, lenses []lens.ResolvedLens, specFound bool, shard *ReviewShard,
) {
	l := resolvedLensByID(lenses, lensIDSpec)
	if l == nil {
		return
	}
	if !l.Enabled {
		*skipped = appendSkippedLens(prep, req, *skipped, l, skipReasonDisabled)
		return
	}
	if !specFound {
		*skipped = appendSkippedLens(prep, req, *skipped, l, protocol.WarningSpecSourceNotFound)
		return
	}
	ctxCopy := prep.repoCtx
	if shard != nil {
		ctxCopy = buildShardRepoContext(prep, shard, 1)
	}
	appendLensTask(prep, req, tasks, cloneResolvedLens(l), shard, &ctxCopy, false)
}

//nolint:gocognit // branch-4 production host task assembly
func (o *Orchestrator) buildBranch4Tasks(
	prep *round1Prep,
	req *protocol.Round1Request,
	lenses []lens.ResolvedLens,
	route waveRouteDecision, //nolint:gocritic // value route mirrors computeWaveRoute output
	specFound bool,
) (tasks []waveTask, skipped []protocol.LensRunSummary) {
	skipped = make([]protocol.LensRunSummary, 0)
	if len(prep.shards) == 0 {
		return tasks, skipped
	}
	s := &prep.shards[0]
	scoped := buildShardRepoContext(prep, s, 1)
	if route.ArchitectureAbs {
		o.prepareAbsorbedArchitecture(prep, &scoped, route, s)
	}
	correctness := resolvedLensByID(lenses, lensIDCorrectness)
	if correctness != nil && correctness.Enabled {
		taskLens := heavyHostLens(correctness, &prep.cfg, route.AbsorbedLenses)
		appendLensTask(prep, req, &tasks, taskLens, s, &scoped, true)
	}
	if shouldRunBranch4LightSweep(route, prep.wavePlan) {
		for i := range prep.wavePlan.LightShards {
			ls := &prep.wavePlan.LightShards[i]
			if ls.PureDoc {
				continue
			}
			lightCtx := buildShardRepoContext(prep, ls, len(prep.wavePlan.LightShards))
			appendLightSweepCorrectness(o, prep, req, &tasks, &skipped, lenses, ls, &lightCtx)
		}
	} else if route.Counts.NonT3() >= 8 {
		appendLightSweepCorrectness(o, prep, req, &tasks, &skipped, lenses, s, &scoped)
	}
	if !route.absorbs(lensIDSecurity) {
		security := resolvedLensByID(lenses, lensIDSecurity)
		if security != nil && security.Enabled {
			if reason := securityLensSkipReason(prep, security, s.Files); reason != "" {
				skipped = appendSkippedLens(prep, req, skipped, security, reason)
			} else {
				appendLensTask(prep, req, &tasks, cloneResolvedLens(security), s, &scoped, false)
			}
		}
	}
	if !route.absorbs(lensIDArchitecture) {
		arch := resolvedLensByID(lenses, lensIDArchitecture)
		if arch != nil && arch.Enabled {
			if route.ArchGateActive {
				ctxs := buildArchShardContextsForModel(prep, arch.Model)
				prep.archPlannedShardCount = len(ctxs)
				for i := range ctxs {
					c := ctxs[i]
					appendLensTask(prep, req, &tasks, cloneResolvedLens(arch), nil, &c, false)
				}
			} else {
				skipped = appendSkippedLens(prep, req, skipped, arch, skipReasonNoArch)
			}
		}
	}
	if !route.absorbs(lensIDSpec) {
		appendSpecIndependentTask(prep, req, &tasks, &skipped, lenses, specFound, nil)
	}
	o.appendStandardsForShard(prep, req, &tasks, &skipped, lenses, s, &scoped, true)
	o.appendSimplificationIfEnabled(prep, req, &tasks, lenses, s, &scoped)
	appendCustomStaticLensesForShard(prep, req, &tasks, &skipped, lenses, s, &scoped, true)
	o.appendVerificationIfRunnable(prep, req, &tasks, &skipped, lenses)
	return tasks, skipped
}

func (o *Orchestrator) buildBranch5Tasks( //nolint:gocognit,gocyclo // branch-5 dual-pool routing mirrors the documented host matrix
	prep *round1Prep,
	req *protocol.Round1Request,
	lenses []lens.ResolvedLens,
	route waveRouteDecision, //nolint:gocritic // value route mirrors computeWaveRoute output
	specFound bool,
) (tasks []waveTask, skipped []protocol.LensRunSummary) {
	skipped = make([]protocol.LensRunSummary, 0)
	var prodShards, docShards []ReviewShard
	for i := range prep.wavePlan.HeavyShards {
		s := prep.wavePlan.HeavyShards[i]
		if s.Tier == 0 {
			docShards = append(docShards, s)
		} else {
			prodShards = append(prodShards, s)
		}
	}
	correctness := resolvedLensByID(lenses, lensIDCorrectness)
	for i := range prodShards {
		s := &prodShards[i]
		scoped := buildShardRepoContext(prep, s, len(prodShards))
		if route.ArchitectureAbs {
			o.prepareAbsorbedArchitecture(prep, &scoped, route, s)
		}
		if correctness != nil && correctness.Enabled {
			taskLens := heavyHostLens(correctness, &prep.cfg, route.AbsorbedLenses)
			appendLensTask(prep, req, &tasks, taskLens, s, &scoped, true)
		}
		if !route.absorbs(lensIDSecurity) {
			security := resolvedLensByID(lenses, lensIDSecurity)
			if security != nil && security.Enabled {
				if reason := securityLensSkipReason(prep, security, s.Files); reason != "" {
					skipped = appendSkippedLens(prep, req, skipped, security, reason)
				} else {
					appendLensTask(prep, req, &tasks, cloneResolvedLens(security), s, &scoped, false)
				}
			}
		}
		o.appendStandardsForShard(prep, req, &tasks, &skipped, lenses, s, &scoped, true)
		o.appendSimplificationIfEnabled(prep, req, &tasks, lenses, s, &scoped)
	}
	arch := resolvedLensByID(lenses, lensIDArchitecture)
	nonTier3Branch5 := len(prodShards) > 0 || len(docShards) > 0
	for i := range docShards {
		s := &docShards[i]
		scoped := buildShardRepoContext(prep, s, len(docShards))
		if s.PureDoc {
			for _, id := range []string{lensIDCorrectness, lensIDSecurity, lensIDSimplification} {
				if l := resolvedLensByID(lenses, id); l != nil && l.Enabled && !route.absorbs(id) {
					skipped = appendSkippedLens(prep, req, skipped, l, skipReasonNoCode)
				}
			}
		}
		if route.ArchitectureAbs && arch != nil && arch.Enabled {
			taskLens := cloneResolvedLens(arch)
			taskLens.HeavyHost = true
			taskLens.Model = prep.cfg.Models.Heavy.Model
			taskLens.Runner = prep.cfg.Models.Heavy.Runner
			if taskLens.Model == "" {
				taskLens.Model = config.DefaultArchitectureModel
			}
			if taskLens.Runner == "" {
				taskLens.Runner = config.DefaultRunner
			}
			taskLens.Tier = tierNameHeavy
			prepareTier0DocShardArchitectureContext(&scoped, taskLens.Model)
			taskLens.ZeroTool = len(docShards) == 1 && archPromptCompleteForLens(&taskLens, &scoped, taskLens.Model)
			prep.archPlannedShardCount++
			appendLensTask(prep, req, &tasks, taskLens, s, &scoped, true)
		}
		o.appendStandardsForShard(prep, req, &tasks, &skipped, lenses, s, &scoped, nonTier3Branch5)
		appendCustomStaticLensesForShard(prep, req, &tasks, &skipped, lenses, s, &scoped, nonTier3Branch5)
	}
	if !route.ArchitectureAbs && arch != nil && arch.Enabled {
		if route.ArchGateActive {
			ctxs := buildArchShardContextsForModel(prep, arch.Model)
			prep.archPlannedShardCount = len(ctxs)
			for i := range ctxs {
				c := ctxs[i]
				appendLensTask(prep, req, &tasks, cloneResolvedLens(arch), nil, &c, false)
			}
		} else {
			skipped = appendSkippedLens(prep, req, skipped, arch, skipReasonNoArch)
		}
	}
	// Branch 5 never absorbs spec: independent full-wave spec once.
	appendSpecIndependentTask(prep, req, &tasks, &skipped, lenses, specFound, nil)
	nonTier3Light := len(prodShards) > 0 || len(docShards) > 0
	for i := range prep.wavePlan.LightShards {
		s := &prep.wavePlan.LightShards[i]
		scoped := buildShardRepoContext(prep, s, len(prep.wavePlan.LightShards))
		if s.Tier == 3 || s.PureDoc {
			o.appendStandardsForShard(prep, req, &tasks, &skipped, lenses, s, &scoped, nonTier3Light)
			appendCustomStaticLensesForShard(prep, req, &tasks, &skipped, lenses, s, &scoped, nonTier3Light)
			continue
		}
		appendLightSweepCorrectness(o, prep, req, &tasks, &skipped, lenses, s, &scoped)
		o.appendSecurityForShard(prep, req, &tasks, &skipped, lenses, s, &scoped)
		o.appendStandardsForShard(prep, req, &tasks, &skipped, lenses, s, &scoped, true)
		o.appendSimplificationIfEnabled(prep, req, &tasks, lenses, s, &scoped)
		appendCustomStaticLensesForShard(prep, req, &tasks, &skipped, lenses, s, &scoped, true)
	}
	o.appendVerificationIfRunnable(prep, req, &tasks, &skipped, lenses)
	return tasks, skipped
}

func isCoreHandledLens(id string) bool {
	switch id {
	case lensIDCorrectness, lensIDSecurity, lensIDSpec, lensIDArchitecture, lensIDStandards, lensIDSimplification, lensIDVerification:
		return true
	default:
		return false
	}
}

func appendCustomStaticLensesForShard(
	prep *round1Prep,
	req *protocol.Round1Request,
	tasks *[]waveTask,
	skipped *[]protocol.LensRunSummary,
	lenses []lens.ResolvedLens,
	shard *ReviewShard,
	repoCtx *RepoContextSummary,
	nonTier3 bool,
) {
	for i := range lenses {
		l := &lenses[i]
		if isCoreHandledLens(l.ID) {
			continue
		}
		if !l.Enabled {
			continue
		}
		if reason := nonGlobalShardSkipReason(prep, l, shard, nonTier3); reason != "" {
			*skipped = appendSkippedLens(prep, req, *skipped, l, reason)
			continue
		}
		ctxCopy := prep.repoCtx
		if repoCtx != nil {
			ctxCopy = *repoCtx
		}
		appendLensTask(prep, req, tasks, cloneResolvedLens(l), shard, &ctxCopy, false)
	}
}

func shouldRunBranch4LightSweep(route waveRouteDecision, plan WaveShardPlan) bool { //nolint:gocritic // value route mirrors computeWaveRoute output
	if route.Branch != 4 {
		return false
	}
	if route.Counts.NonT3() >= 8 || route.Counts.NTest >= 2 {
		return len(plan.LightShards) > 0
	}
	pureTestUnits := 0
	for i := range plan.LightShards {
		if plan.LightShards[i].PureTestOrFixture {
			pureTestUnits++
		}
	}
	return pureTestUnits >= 2
}

func prepareTier0DocShardArchitectureContext(scoped *RepoContextSummary, model string) {
	if scoped == nil {
		return
	}
	caps := archInlineCapsForModel(model)
	packed := diffpack.PackArchitectureDiff(scoped.NetDiff, &diffpack.PackOptions{
		MaxBytes:    caps.ShardEff,
		MaxRawBytes: caps.ShardRaw,
		ExplicitT0:  buildArchExplicitT0(scoped),
	})
	packed.ExcludedLockfiles = 0
	packed.ExcludedTests = 0
	packed.ExcludedDocs = 0
	scoped.ArchPackedDiff = &packed
	scoped.ArchCrossShardR1 = ""
	scoped.ArchShardPath = false
}

func securityLensSkipReason(prep *round1Prep, security *lens.ResolvedLens, files []string) string {
	if security == nil || !security.Enabled {
		return skipReasonDisabled
	}
	if prep != nil && prep.securitySignals.Active {
		return ""
	}
	if lens.ShouldActivate(security, files) {
		return ""
	}
	return skipReasonPathFilter
}

func (*Orchestrator) prepareAbsorbedArchitecture(prep *round1Prep, scoped *RepoContextSummary, route waveRouteDecision, s *ReviewShard) { //nolint:gocritic // value route mirrors computeWaveRoute output
	_ = route
	if prep == nil || scoped == nil {
		return
	}
	model := prep.cfg.Models.Heavy.Model
	if strings.TrimSpace(model) == "" {
		model = config.DefaultArchitectureModel
	}
	caps := archInlineCapsForModel(model)
	src := prepArchSourceFS(prep)
	sharedBase := prep.repoCtx
	sharedBase.ArchPackedDiff = nil
	skeleton, authBlock, omitted := prepareArchSharedContext(&sharedBase, caps, src, nil)
	scoped.ArchGlobalSkeleton = skeleton
	scoped.ArchAuthorityBlock = authBlock
	scoped.ArchOmittedAuthorityDocs = omitted
	packed := diffpack.PackedDiff{InlineBody: "", Complete: true}
	if s != nil && s.Tier == 1 {
		refPatch, refCaps := buildAbsorbedArchRefT0Patch(prep, s, model)
		if strings.TrimSpace(refPatch) != "" {
			packed = diffpack.PackArchitectureDiff(refPatch, &diffpack.PackOptions{
				MaxBytes:    refCaps.AuthorityEff,
				MaxRawBytes: refCaps.AuthorityRaw,
				ExplicitT0:  buildArchExplicitT0(&prep.repoCtx),
			})
		}
		scoped.ArchCrossShardR1 = buildArchSingleCallR1(&sharedBase, s.Files, src, caps.R1Eff)
	}
	scoped.ArchPackedDiff = &packed
}

// buildAbsorbedArchRefT0Patch builds the reference Tier 0 patch for an
// absorbed-architecture production shard without duplicating Tier 1 code or
// contract/manifest files already covered elsewhere.
func buildAbsorbedArchRefT0Patch(prep *round1Prep, s *ReviewShard, model string) (string, archInlineCaps) {
	refCaps := archRefT0CapsForModel(model)
	if prep == nil || s == nil {
		return "", refCaps
	}
	fullCtx := prep.repoCtx
	cs := collectArchCandidates(&fullCtx)
	all := diffpack.SplitUnifiedDiff(fullCtx.NetDiff, cs.explicitT0)
	inShard := make(map[string]bool, len(s.Files))
	for _, f := range s.Files {
		inShard[normalizeRepoPath(f)] = true
	}
	var b strings.Builder
	for i := range all {
		sl := &all[i]
		norm := normalizeRepoPath(sl.Path)
		if norm == "" || inShard[norm] {
			continue
		}
		if diffpack.IsLockfilePath(norm) || diffpack.IsContractPath(norm) || diffpack.IsManifestPath(norm) {
			continue
		}
		tier := classifyShardTier(prep.repoRoot, norm, sl.RawPatch)
		if tier != 0 && !cs.explicitT0[norm] {
			continue
		}
		b.WriteString(sl.RawPatch)
	}
	return b.String(), refCaps
}
