package reviewer

import (
	"github.com/hryang/code-review/internal/lens"
	"github.com/hryang/code-review/internal/protocol"
)

// lensReasoningEffort schedules the internal reasoning level for a Review Lens
// invocation based on its responsibility. It is never user-configurable.
// All seven built-in lenses default to High conservatively; custom lenses keep Medium.
func lensReasoningEffort(l *lens.ResolvedLens) protocol.ReasoningEffort {
	if l == nil {
		return ""
	}
	switch l.ID {
	case lensIDArchitecture, lensIDSpec, lensIDStandards, lensIDSimplification,
		lensIDCorrectness, lensIDSecurity, lensIDVerification:
		return protocol.ReasoningEffortHigh
	default:
		return protocol.ReasoningEffortMedium
	}
}

// replyRoundReasoningEffort schedules Round 2..N Lead Reviewer reasoning:
// rebuttal adjudication and final checks require high effort; routine rounds medium.
func replyRoundReasoningEffort(req *protocol.ReplyRoundRequest) protocol.ReasoningEffort {
	if req == nil {
		return protocol.ReasoningEffortMedium
	}
	if req.IsFinalCheck || hasRebutResponse(req.Responses) {
		return protocol.ReasoningEffortHigh
	}
	return protocol.ReasoningEffortMedium
}
