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
}

const (
	kib                = 1024
	window200K         = 200000
	window128K         = 131072
	window64K          = runner.ContextWindow64K
	archInlineEff200K  = 160 * kib
	archInlineRaw200K  = 240 * kib
	archShardEff200K   = 140 * kib
	archShardRaw200K   = 210 * kib
	archAuthEff200K    = 32 * kib
	archAuthRaw200K    = 48 * kib
	lightShardCap200K  = 64 * kib
	lightShardCap64K   = 32 * kib
	lightShardCapSmall = 16 * kib
)

// archInlineCapsForModel returns the architecture inline, shard, and authority
// document budgets for model. Caps only clamp downward from the 200k defaults;
// heavy roles below 64k are rejected earlier by config validation.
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
		}
	case window >= window128K:
		return archInlineCaps{
			InlineEff:    96 * kib,
			InlineRaw:    144 * kib,
			ShardEff:     84 * kib,
			ShardRaw:     126 * kib,
			AuthorityEff: 24 * kib,
			AuthorityRaw: 36 * kib,
		}
	default:
		return archInlineCaps{
			InlineEff:    48 * kib,
			InlineRaw:    72 * kib,
			ShardEff:     42 * kib,
			ShardRaw:     63 * kib,
			AuthorityEff: 16 * kib,
			AuthorityRaw: 24 * kib,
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
