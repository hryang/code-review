package reviewer

import (
	"strings"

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

// applyPromptTelemetry records byte sizes of the prompt's major sections when
// present. Unset sections are left nil so they are omitted from events.jsonl.
func applyPromptTelemetry(payload *telemetry.RunnerInvocationPayload, prompt string) {
	if payload == nil || prompt == "" {
		return
	}
	if n, ok := promptBlockBytes(prompt, "cr_global_header"); ok {
		payload.PromptGlobalHeaderBytes = intPtrValue(n)
	} else if n, ok := promptBlockBytes(prompt, "cr_arch_global_skeleton"); ok {
		payload.PromptGlobalHeaderBytes = intPtrValue(n)
	}
	if n, ok := promptBlockBytes(prompt, "cr_authority_docs"); ok {
		payload.PromptAuthorityBytes = intPtrValue(n)
	}
	if n, ok := promptLedgerBytes(prompt); ok {
		payload.PromptLedgerBytes = intPtrValue(n)
	}
	if n, ok := promptSharedEvidenceBytes(prompt); ok {
		payload.PromptSharedEvidenceBytes = intPtrValue(n)
	}
	if n, ok := promptVerificationPacketsBytes(prompt); ok {
		payload.PromptVerificationPacketsBytes = intPtrValue(n)
	}
	if n, ok := promptPayloadBytes(prompt); ok {
		payload.PromptPayloadBytes = intPtrValue(n)
	}
}

func promptLedgerBytes(prompt string) (int, bool) {
	return promptBlockBytes(prompt, "findings_ledger")
}

func promptSharedEvidenceBytes(prompt string) (int, bool) {
	return promptBlockBytes(prompt, "shared_evidence")
}

func promptVerificationPacketsBytes(prompt string) (int, bool) {
	return promptBlockBytes(prompt, "verification_packets")
}

func promptPayloadBytes(prompt string) (int, bool) {
	groups := [][]string{
		{"cr_arch_shard_payload"},
		{"cr_inline_production_diff"},
		{"cr_shard_context"},
		{"cr_spec_docs", "cr_diff"},
		{"candidate_clusters", "lens_reports", "net_diff"},
		{"verification_packets", "delta_diff", "net_diff"},
	}
	for _, tags := range groups {
		total := 0
		found := false
		for _, tag := range tags {
			if n, ok := promptBlockBytes(prompt, tag); ok {
				total += n
				found = true
			}
		}
		if found {
			return total, true
		}
	}
	return 0, false
}

func promptBlockBytes(prompt, tag string) (int, bool) {
	openPrefix := "<" + tag
	closeTag := "</" + tag + ">"
	remaining := prompt
	total := 0
	found := false
	for {
		start := strings.Index(remaining, openPrefix)
		if start < 0 {
			return total, found
		}
		if start+len(openPrefix) < len(remaining) {
			next := remaining[start+len(openPrefix)]
			if next != '>' && next != ' ' && next != '\t' && next != '\n' {
				remaining = remaining[start+len(openPrefix):]
				continue
			}
		}
		openEndRel := strings.IndexByte(remaining[start:], '>')
		if openEndRel < 0 {
			return total, found
		}
		bodyStart := start + openEndRel + 1
		closeRel := strings.Index(remaining[bodyStart:], closeTag)
		if closeRel < 0 {
			return total, found
		}
		end := bodyStart + closeRel + len(closeTag)
		total += end - start
		found = true
		remaining = remaining[end:]
	}
}
