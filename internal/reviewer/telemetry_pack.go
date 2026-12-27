package reviewer

import (
	"github.com/hryang/code-review/internal/lens"
	"github.com/hryang/code-review/internal/telemetry"
)

func intPtrValue(v int) *int {
	copied := v
	return &copied
}

func boolPtrValue(v bool) *bool {
	copied := v
	return &copied
}

func applyPackTelemetry(payload *telemetry.RunnerInvocationPayload, l *lens.ResolvedLens, repoCtx *RepoContextSummary) {
	if payload == nil || repoCtx == nil {
		return
	}
	if repoCtx.ShardPack != nil {
		pack := repoCtx.ShardPack
		payload.CtxpackComplete = boolPtrValue(pack.Complete)
		payload.CtxpackR0Bytes = intPtrValue(pack.Usage.R0Bytes)
		payload.CtxpackR1Bytes = intPtrValue(pack.Usage.R1Bytes)
		payload.CtxpackFolded = intPtrValue(pack.Usage.Folded)
		payload.CtxpackUnexpanded = intPtrValue(pack.Usage.Unexpanded)
		payload.CtxpackParseFallbacks = intPtrValue(pack.Usage.ParseFallbacks)
	}
	if l != nil && l.ID == lensIDSpec {
		payload.SpecDocsBytes = intPtrValue(repoCtx.SpecDocsBytes)
		payload.SpecDocsOmitted = intPtrValue(repoCtx.SpecDocsOmitted)
	}
}
