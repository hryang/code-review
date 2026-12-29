package reviewer

import (
	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/lens"
	"github.com/hryang/code-review/internal/runner"
)

// archInlineCaps holds the one-way downward-clamped inline budgets for the
// architecture Review Lens under a model's context window.
type archInlineCaps struct {
	InlineEff    int
	InlineRaw    int
	ShardEff     int
	ShardRaw     int
	AuthorityEff int
	AuthorityRaw int
	SkeletonEff  int
	SkeletonRaw  int
	R1Eff        int
}

const (
	kib                = 1024
	window200K         = 200000
	window128K         = 131072
	window64K          = runner.ContextWindow64K
	archInlineEff200K  = 160 * kib
	archInlineRaw200K  = 240 * kib
	archShardEff200K   = 120 * kib
	archShardRaw200K   = 180 * kib
	archAuthEff200K    = 32 * kib
	archAuthRaw200K    = 48 * kib
	archSkeletonEff200 = 24 * kib
	archSkeletonRaw200 = 36 * kib
	archR1Eff200K      = 12 * kib
	lightShardCap200K  = 64 * kib
	lightShardCap64K   = 32 * kib
	lightShardCapSmall = 16 * kib

	// PackingTierS identifies the >=200k high-throughput static packing tier.
	PackingTierS = "S"
	// PackingTierA identifies the 128k / deepseek static packing tier.
	PackingTierA = "A"
	// PackingTierB identifies the 64k static packing tier.
	PackingTierB = "B"
	// PackingTierC identifies the <64k light static packing tier.
	PackingTierC = "C"
)

// PackingProfile is the capability-clamped static shard packing waterline for a
// model: soft target, hard ceiling, and per-shard file cap. It is intentionally
// capped below the raw context window so large-window models do not suffer
// attention dilution or long-thinking timeout amplification.
type PackingProfile struct {
	Tier      string
	SoftBytes int
	HardBytes int
	SoftFiles int
}

// PackingProfileForModel resolves the four-tier static packing profile for
// model. Unknown private models conservatively resolve to the standard 128k
// Tier A profile; deepseek-* models are explicitly recognized at 128k.
func PackingProfileForModel(model string) PackingProfile {
	window := runner.ResolveModelContextWindow("", model)
	switch {
	case window >= window200K:
		return PackingProfile{Tier: PackingTierS, SoftBytes: 72 * kib, HardBytes: 88 * kib, SoftFiles: 12}
	case window >= window128K:
		return PackingProfile{Tier: PackingTierA, SoftBytes: 48 * kib, HardBytes: 64 * kib, SoftFiles: 8}
	case window >= window64K:
		return PackingProfile{Tier: PackingTierB, SoftBytes: 24 * kib, HardBytes: 32 * kib, SoftFiles: 5}
	default:
		return PackingProfile{Tier: PackingTierC, SoftBytes: 12 * kib, HardBytes: 16 * kib, SoftFiles: 3}
	}
}

// clampDownwards applies the hard ceiling downward when limit is positive and
// below the profile hard cap, and keeps the soft target at or below the hard
// ceiling.
func (p PackingProfile) clampDownwards(limit int) PackingProfile {
	if limit <= 0 || limit >= p.HardBytes {
		return p
	}
	p.HardBytes = limit
	if p.SoftBytes > p.HardBytes {
		p.SoftBytes = p.HardBytes
	}
	return p
}

// SharedPackingProfile computes the unique static shard tree waterline across
// all enabled non-global Review Lenses: the minimum capability profile wins so
// every lens in a heterogeneous wave sees byte-identical shard boundaries.
// An explicit session.shard_max_diff_bytes acts as a one-way downward clamp.
func SharedPackingProfile(lensesList []lens.ResolvedLens, session config.SessionConfig) PackingProfile { //nolint:gocritic // value param matches concise session API
	var shared PackingProfile
	found := false
	for i := range lensesList {
		l := &lensesList[i]
		if !l.Enabled || isGlobalWaveLens(l.ID) {
			continue
		}
		profile := PackingProfileForModel(l.Model)
		if !found || profile.HardBytes < shared.HardBytes {
			shared = profile
			found = true
		}
	}
	if !found {
		shared = PackingProfileForModel(config.DefaultLensModel)
	}
	if session.ShardMaxDiffBytes > 0 &&
		(session.ShardMaxDiffBytesExplicit || session.ShardMaxDiffBytes != config.DefaultShardMaxDiffBytes) {
		shared = shared.clampDownwards(session.ShardMaxDiffBytes)
	}
	return shared
}

// archInlineCapsForModel returns the architecture inline, shard, skeleton,
// authority document, and cross-shard R1 budgets for model. Caps only clamp
// downward from the 200k defaults; heavy roles below 64k are rejected earlier
// by config validation.
func archInlineCapsForModel(model string) archInlineCaps {
	window := runner.ResolveModelContextWindow("", model)
	switch {
	case window >= window200K:
		return archInlineCaps{
			InlineEff:    archInlineEff200K,
			InlineRaw:    archInlineRaw200K,
			ShardEff:     archShardEff200K,
			ShardRaw:     archShardRaw200K,
			AuthorityEff: archAuthEff200K,
			AuthorityRaw: archAuthRaw200K,
			SkeletonEff:  archSkeletonEff200,
			SkeletonRaw:  archSkeletonRaw200,
			R1Eff:        archR1Eff200K,
		}
	case window >= window128K:
		return archInlineCaps{
			InlineEff:    96 * kib,
			InlineRaw:    144 * kib,
			ShardEff:     72 * kib,
			ShardRaw:     108 * kib,
			AuthorityEff: 20 * kib,
			AuthorityRaw: 30 * kib,
			SkeletonEff:  14 * kib,
			SkeletonRaw:  21 * kib,
			R1Eff:        8 * kib,
		}
	default:
		return archInlineCaps{
			InlineEff:    48 * kib,
			InlineRaw:    72 * kib,
			ShardEff:     36 * kib,
			ShardRaw:     54 * kib,
			AuthorityEff: 12 * kib,
			AuthorityRaw: 18 * kib,
			SkeletonEff:  8 * kib,
			SkeletonRaw:  12 * kib,
			R1Eff:        4 * kib,
		}
	}
}

// inlineCapForModel returns the per-shard inline diff cap for a light-tier
// Review Lens under model's context window.
func inlineCapForModel(model string) int {
	window := runner.ResolveModelContextWindow("", model)
	switch {
	case window >= window128K:
		return lightShardCap200K
	case window >= window64K:
		return lightShardCap64K
	default:
		return lightShardCapSmall
	}
}
