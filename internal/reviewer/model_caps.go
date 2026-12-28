package reviewer

import "github.com/hryang/code-review/internal/runner"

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
)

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
