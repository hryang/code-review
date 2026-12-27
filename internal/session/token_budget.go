package session

import (
	"fmt"

	"github.com/hryang/code-review/internal/protocol"
)

// applyTokenBudgetEscalation escalates a non-approved session for exceeding
// session.max_input_tokens and marks open blocking Findings escalated so
// `cr resolve` has a valid transition path.
func applyTokenBudgetEscalation(state *State, maxTokens int64) {
	if state == nil {
		return
	}
	reason := protocol.EscalationReasonTokenBudgetExceeded
	state.SessionStatus = protocol.SessionStatusEscalated
	state.ExitCode = protocol.ExitEscalated
	state.EscalationReason = &reason
	state.NextActionHint = fmt.Sprintf(
		"Session escalated (%s: %d > %d input tokens); stop automatic replies and ask a human to review or run 'cr resolve %s'.",
		reason, state.CumulativeInputTokens, maxTokens, state.SessionID,
	)
	for i := range state.Findings {
		if state.Findings[i].Severity == protocol.SeverityBlocking && state.Findings[i].Status == protocol.FindingStatusOpen {
			state.Findings[i].Status = protocol.FindingStatusEscalated
		}
	}
}
