package reviewer

import (
	"io/fs"
	"slices"
	"strings"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/ctxpack"
	"github.com/hryang/code-review/internal/diffpack"
	"github.com/hryang/code-review/internal/lens"
)

const (
	waveHostNone       = "none"
	waveHostProduction = "production_heavy"
	waveHostDoc        = "doc_heavy"
)

type waveRouteDecision struct {
	Branch          int
	Counts          WaveShardCounts
	HostMode        string
	HeavyProfile    PackingProfile
	LightProfile    PackingProfile
	ProductionHost  bool
	DocHost         bool
	AbsorbedLenses  []string
	SpecAbsorbed    bool
	ArchitectureAbs bool
	ArchGateActive  bool
	NonTier3Eff     int
}

func resolvedLensByID(lenses []lens.ResolvedLens, id string) *lens.ResolvedLens {
	for i := range lenses {
		if lenses[i].ID == id {
			return &lenses[i]
		}
	}
	return nil
}

func canMergeCoreLens(l *lens.ResolvedLens) bool {
	if l == nil || !l.Enabled || l.ResolvedSource != "vendored" || l.HasExplicitOverride {
		return false
	}
	return true
}

func archGateActiveForLens(l *lens.ResolvedLens, archActive bool, changedFiles []string) bool {
	if l == nil || !l.Enabled {
		return false
	}
	gate := archActive || l.Always || len(l.Paths) > 0
	return gate && lens.ShouldActivate(l, changedFiles)
}

func nonTier3PatchAndCompiledEff(src fs.FS, repoRoot, netDiff string, changedFiles []string, hardBytes int) (patchStr string, filesOut []string, effOut int) {
	paths, patchByPath := collectShardPaths(netDiff, changedFiles)
	var patch strings.Builder
	for _, p := range paths {
		if classifyShardTier(repoRoot, p, patchByPath[p]) == 3 {
			continue
		}
		filesOut = append(filesOut, p)
		patch.WriteString(patchByPath[p])
	}
	patchStr = patch.String()
	pack := ctxpack.Compile(src, patchStr, max(1, hardBytes))
	return patchStr, filesOut, diffpack.EffectivePromptBytes(pack.Body)
}

//nolint:gocognit,gocyclo // five-branch first-match routing table
func computeWaveRoute(
	lenses []lens.ResolvedLens,
	cfg *config.Config,
	counts WaveShardCounts,
	archActive bool,
	specFound bool,
	changedFiles []string,
	src fs.FS,
	repoRoot, netDiff string,
) waveRouteDecision {
	heavyModel := cfg.Models.Heavy.Model
	if strings.TrimSpace(heavyModel) == "" {
		heavyModel = config.DefaultArchitectureModel
	}
	lightModel := cfg.Models.Light.Model
	if strings.TrimSpace(lightModel) == "" {
		lightModel = config.DefaultLensModel
	}
	heavyProfile := HeavyPackingProfile(heavyModel, cfg.Session)
	lightProfile := LightPackingProfile(lightModel, lenses, cfg.Session)
	route := waveRouteDecision{
		Counts:       counts,
		HeavyProfile: heavyProfile,
		LightProfile: lightProfile,
		HostMode:     waveHostNone,
	}
	correctness := resolvedLensByID(lenses, lensIDCorrectness)
	arch := resolvedLensByID(lenses, lensIDArchitecture)
	security := resolvedLensByID(lenses, lensIDSecurity)
	specLens := resolvedLensByID(lenses, lensIDSpec)
	correctnessHost := canMergeCoreLens(correctness) && lens.ShouldActivate(correctness, changedFiles)
	archGate := archGateActiveForLens(arch, archActive, changedFiles)
	route.ArchGateActive = archGate
	securityActive := security != nil && security.Enabled && (AnalyzeSecuritySignals(netDiff, changedFiles).Active || security.Always)

	switch {
	case counts.NonT3() == 0:
		route.Branch = 1
	case counts.NProd == 0 && counts.NT0 == 0 && counts.NTest+counts.NT2 > 0:
		route.Branch = 2
	case counts.NProd == 0 && counts.NT0 > 0:
		route.Branch = 3
		if canMergeCoreLens(arch) && archGate {
			route.HostMode = waveHostDoc
			route.DocHost = true
		}
	case counts.NProd >= 1 && correctnessHost:
		_, _, eff := nonTier3PatchAndCompiledEff(src, repoRoot, netDiff, changedFiles, heavyProfile.HardBytes)
		route.NonTier3Eff = eff
		if counts.NonT3() <= singleSessionFileCap(heavyProfile) && eff <= min(64*1024, heavyProfile.HardBytes) {
			route.Branch = 4
		} else {
			route.Branch = 5
		}
		route.HostMode = waveHostProduction
		route.ProductionHost = true
		if canMergeCoreLens(arch) && archGate {
			route.AbsorbedLenses = append(route.AbsorbedLenses, lensIDArchitecture)
			route.ArchitectureAbs = true
		}
		if securityActive && canMergeCoreLens(security) {
			route.AbsorbedLenses = append(route.AbsorbedLenses, lensIDSecurity)
		}
		if specFound && canMergeCoreLens(specLens) {
			if route.Branch == 4 && counts.NT3 == 0 {
				route.AbsorbedLenses = append(route.AbsorbedLenses, lensIDSpec)
				route.SpecAbsorbed = true
			}
		}
	default:
		// Branch 6: production files with non-mergeable/inactive correctness.
		route.Branch = 6
	}
	if route.Branch == 2 && canMergeCoreLens(correctness) && lens.ShouldActivate(correctness, changedFiles) &&
		securityActive && canMergeCoreLens(security) && lens.ShouldActivate(security, changedFiles) {
		route.AbsorbedLenses = append(route.AbsorbedLenses, lensIDSecurity)
	}
	return route
}

func (r waveRouteDecision) absorbs(id string) bool { //nolint:gocritic // value receiver keeps route helpers concise
	return slices.Contains(r.AbsorbedLenses, id)
}
