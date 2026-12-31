package reviewer

import (
	"io/fs"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/lens"
)

// WaveShardPlan is the dual-pool static shard plan for one Round 1 wave.
type WaveShardPlan struct {
	HeavyShards []ReviewShard
	LightShards []ReviewShard
	Shards      []ReviewShard
}

// PlanWaveShards builds the dual-pool static shard tree: Tier 0 and Tier 1
// production/runtime shards use HeavyPackingProfile; Tier 1 pure test/fixture,
// Tier 2 and Tier 3 shards use LightPackingProfile.
func PlanWaveShards(
	src fs.FS,
	repoRoot, netDiff string,
	changedFiles []string,
	cfg config.SessionConfig, //nolint:gocritic // value param matches concise planner API
	lensesList []lens.ResolvedLens,
	models ...string,
) WaveShardPlan {
	heavyModel := config.DefaultArchitectureModel
	lightModel := config.DefaultLensModel
	if len(models) > 0 && models[0] != "" {
		heavyModel = models[0]
	}
	if len(models) > 1 && models[1] != "" {
		lightModel = models[1]
	}
	orderedPaths, patchByPath := collectShardPaths(netDiff, changedFiles)
	if len(orderedPaths) == 0 {
		return WaveShardPlan{}
	}
	units := buildShardUnits(repoRoot, orderedPaths, patchByPath)
	var heavyUnits, lightUnits []shardUnit
	for i := range units {
		u := units[i]
		if u.tier == 0 || (u.tier == 1 && !u.pureTestOrFixture) {
			heavyUnits = append(heavyUnits, u)
		} else {
			lightUnits = append(lightUnits, u)
		}
	}
	sortShardUnits(repoRoot, heavyUnits)
	sortShardUnits(repoRoot, lightUnits)

	heavyProfile := HeavyPackingProfile(heavyModel, cfg)
	lightProfile := LightPackingProfile(lightModel, lensesList, cfg)
	heavyCompiler := shardCompiler{src: src, limits: shardPackLimitsFromProfile(heavyProfile, cfg), compiler: nil}
	lightCompiler := shardCompiler{src: src, limits: shardPackLimitsFromProfile(lightProfile, cfg), compiler: nil}
	heavy := heavyCompiler.packUnits(heavyUnits)
	light := lightCompiler.packUnits(lightUnits)
	for i := range heavy {
		heavy[i].Pool = tierNameHeavy
	}
	for i := range light {
		light[i].Pool = "light"
	}
	index := 1
	for i := range heavy {
		heavy[i].Index = index
		index++
	}
	for i := range light {
		light[i].Index = index
		index++
	}
	all := make([]ReviewShard, 0, len(heavy)+len(light))
	all = append(all, heavy...)
	all = append(all, light...)
	return WaveShardPlan{HeavyShards: heavy, LightShards: light, Shards: all}
}

// WaveShardCounts returns the mutually exclusive file counts used by the
// five-branch deterministic route.
type WaveShardCounts struct {
	NProd int
	NT0   int
	NTest int
	NT2   int
	NT3   int
}

func (c WaveShardCounts) NonT3() int { return c.NProd + c.NT0 + c.NTest + c.NT2 }

// CountWaveFiles classifies changed paths into the mutually exclusive route
// counters.
func CountWaveFiles(repoRoot, netDiff string, changedFiles []string) WaveShardCounts {
	paths, patchByPath := collectShardPaths(netDiff, changedFiles)
	var counts WaveShardCounts
	for _, p := range paths {
		tier := classifyShardTier(repoRoot, p, patchByPath[p])
		switch tier {
		case 0:
			counts.NT0++
		case 1:
			if isTestMockOrFixturePath(p) {
				counts.NTest++
			} else {
				counts.NProd++
			}
		case 2:
			counts.NT2++
		default:
			counts.NT3++
		}
	}
	return counts
}

// HasTestMockOrFixtureUnit reports whether all files in files are pure
// test/mock/fixture assets.
func HasTestMockOrFixtureUnit(files []string) bool {
	if len(files) == 0 {
		return false
	}
	for _, f := range files {
		if !isTestMockOrFixturePath(f) {
			return false
		}
	}
	return true
}
