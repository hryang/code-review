// Package telemetry implements zero-network, whitelist-only local JSONL telemetry
// recording (events.jsonl and outcomes.jsonl) and read-only aggregation for cr stats.
package telemetry

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"

	"github.com/hryang/code-review/internal/protocol"
)

const (
	statsDirName     = "stats"
	precedentsDir    = "precedents"
	maxCodeLen       = 64
	maxRuleRefLen    = 128
	maxIdentifierLen = 128

	// EventsFileName is the runtime lifecycle and invocation JSONL stream filename.
	EventsFileName = "events.jsonl"
	// OutcomesFileName is the terminal session attribution JSONL ledger filename.
	OutcomesFileName = "outcomes.jsonl"
	// BackupSuffix is appended when rotating a JSONL file past its size threshold.
	BackupSuffix = ".1"
)

// EventType enumerates standard event types recorded in events.jsonl.
type EventType string

const (
	// EventTypeRoundLifecycle records snapshot, context compilation, and diff stats for a round.
	EventTypeRoundLifecycle EventType = "round_lifecycle"
	// EventTypeRunnerInvocation records a single external Runner invocation outcome and latency.
	EventTypeRunnerInvocation EventType = "runner_invocation"
	// EventTypeGuardrailTriggered records when an engine guardrail intervened or blocked an action.
	EventTypeGuardrailTriggered EventType = "guardrail_triggered"
	// EventTypeSessionAborted records an abrupt termination or exit-1 failure.
	EventTypeSessionAborted EventType = "session_aborted"
)

// Valid reports whether t is a recognized EventType.
func (t EventType) Valid() bool {
	switch t {
	case EventTypeRoundLifecycle,
		EventTypeRunnerInvocation,
		EventTypeGuardrailTriggered,
		EventTypeSessionAborted:
		return true
	default:
		return false
	}
}

// RoundPhase identifies which command phase emitted a round_lifecycle event.
type RoundPhase string

const (
	// PhaseStart identifies a cr start round.
	PhaseStart RoundPhase = "start"
	// PhaseReply identifies a cr reply round.
	PhaseReply RoundPhase = "reply"
	// PhaseResolve identifies a cr resolve action.
	PhaseResolve RoundPhase = "resolve"
	// PhaseAborted identifies an aborted round lifecycle event.
	PhaseAborted RoundPhase = "aborted"
)

// Valid reports whether p is a recognized RoundPhase.
func (p RoundPhase) Valid() bool {
	switch p {
	case PhaseStart, PhaseReply, PhaseResolve, PhaseAborted:
		return true
	default:
		return false
	}
}

// LensSource identifies the origin category recorded on runner_invocation events.
type LensSource string

const (
	// LensSourceRepo indicates a repository-local lens.
	LensSourceRepo LensSource = "repo"
	// LensSourceExternal indicates an external skill asset.
	LensSourceExternal LensSource = "external"
	// LensSourceVendored indicates a built-in vendored baseline lens.
	LensSourceVendored LensSource = "vendored"
	// LensSourceNativeCmd indicates a native read-only review command.
	LensSourceNativeCmd LensSource = "native_cmd"
	// LensSourceNA indicates roles without a lens source (such as lead_reviewer).
	LensSourceNA LensSource = "n/a"
)

// RunnerStatus classifies the terminal result of one Runner invocation.
type RunnerStatus string

const (
	// RunnerStatusOK indicates the invocation succeeded with valid output.
	RunnerStatusOK RunnerStatus = "ok"
	// RunnerStatusSkipped indicates the role was skipped before invoking a subprocess.
	RunnerStatusSkipped RunnerStatus = "skipped"
	// RunnerStatusTimeout indicates the invocation exceeded its timeout deadline.
	RunnerStatusTimeout RunnerStatus = "timeout"
	// RunnerStatusError indicates a non-timeout runtime failure.
	RunnerStatusError RunnerStatus = "error"
	// RunnerStatusEnvUnavailable indicates the required verification environment was unavailable.
	RunnerStatusEnvUnavailable RunnerStatus = "env_unavailable"
	// RunnerStatusSchemaRetryOK indicates structured output succeeded after a retry.
	RunnerStatusSchemaRetryOK RunnerStatus = "schema_retry_ok"
	// RunnerStatusSchemaRetryFailed indicates structured output still failed after retrying.
	RunnerStatusSchemaRetryFailed RunnerStatus = "schema_retry_failed"
)

// GuardrailType enumerates engine guardrails tracked in guardrail_triggered events.
type GuardrailType string

const (
	// GuardrailMissingVerificationEvidence marks a fix blocked for missing verification evidence.
	GuardrailMissingVerificationEvidence GuardrailType = "missing_verification_evidence"
	// GuardrailMissingRegressionTest marks a new_regression_test fix clamped for missing test changes.
	GuardrailMissingRegressionTest GuardrailType = "missing_regression_test"
	// GuardrailEmpiricalTestFailed marks a fix clamped because empirical sandbox tests failed.
	GuardrailEmpiricalTestFailed GuardrailType = "empirical_test_failed"
	// GuardrailEmptyRebuttalRejected marks a Rebuttal rejected for empty evidence_refs.
	GuardrailEmptyRebuttalRejected GuardrailType = "empty_rebuttal_rejected"
	// GuardrailDeltaScopeLockFiltered marks an out-of-scope Finding filtered by Delta Scope Lock.
	GuardrailDeltaScopeLockFiltered GuardrailType = "delta_scope_lock_filtered"
	// GuardrailHeavyRewriteFinalSweep marks a final full-diff pass triggered by heavy rewrite ratio.
	GuardrailHeavyRewriteFinalSweep GuardrailType = "heavy_rewrite_final_sweep"
	// GuardrailStallRebuttalEscalated marks Escalation caused by repeated rejected Rebuttals.
	GuardrailStallRebuttalEscalated GuardrailType = "stall_rebuttal_escalated"
	// GuardrailStallFixEscalated marks Escalation caused by stalled fix attempts.
	GuardrailStallFixEscalated GuardrailType = "stall_fix_escalated"
	// GuardrailMaxRoundsEscalated marks Escalation triggered by reaching the max rounds cap.
	GuardrailMaxRoundsEscalated GuardrailType = "max_rounds_escalated"
	// GuardrailSpecSourceNotFound marks spec axis skip when no spec document is found.
	GuardrailSpecSourceNotFound GuardrailType = "spec_source_not_found"
)

// FindingResolution enumerates terminal attribution categories in outcomes.jsonl.
type FindingResolution string

const (
	// ResolutionFixed marks a Finding fixed without human escalation.
	ResolutionFixed FindingResolution = "fixed"
	// ResolutionRebuttalAccepted marks a Finding closed via accepted Rebuttal.
	ResolutionRebuttalAccepted FindingResolution = "rebuttal_accepted"
	// ResolutionUpheldThenFixed marks a Finding fixed after human uphold ruling.
	ResolutionUpheldThenFixed FindingResolution = "upheld_then_fixed"
	// ResolutionOverruled marks a Finding dismissed by human overrule ruling.
	ResolutionOverruled FindingResolution = "overruled"
	// ResolutionExempted marks a Finding exempted by human ruling.
	ResolutionExempted FindingResolution = "exempted"
	// ResolutionAdvisoryInformational marks a non-blocking advisory Finding.
	ResolutionAdvisoryInformational FindingResolution = "advisory_informational"
	// ResolutionOpenAborted marks a Finding still open when the session aborted.
	ResolutionOpenAborted FindingResolution = "open_aborted"
)

// RoundLifecyclePayload carries whitelist-only metrics for a round_lifecycle event.
type RoundLifecyclePayload struct {
	Phase                     RoundPhase `json:"phase"`
	SnapshotMs                int64      `json:"snapshot_ms"`
	ContextCompileMs          int64      `json:"context_compile_ms"`
	DiffFiles                 int        `json:"diff_files"`
	DiffAddedLines            int        `json:"diff_added_lines"`
	DiffDeletedLines          int        `json:"diff_deleted_lines"`
	SkippedLargeOrBinaryCount int        `json:"skipped_large_or_binary_count"`
	ResolvedSpecFound         bool       `json:"resolved_spec_found"`
	AbortReason               string     `json:"abort_reason,omitempty"`
}

// RunnerInvocationPayload carries whitelist-only metadata for a runner_invocation event.
type RunnerInvocationPayload struct {
	Role                           string                `json:"role"`
	LensSource                     LensSource            `json:"lens_source"`
	SandboxMode                    protocol.SandboxMode  `json:"sandbox_mode"`
	Runner                         string                `json:"runner"`
	Model                          string                `json:"model"`
	Status                         RunnerStatus          `json:"status"`
	SkipOrErrorCode                string                `json:"skip_or_error_code,omitempty"`
	ArchitectureSignals            []string              `json:"architecture_signals,omitempty"`
	DurationMs                     int64                 `json:"duration_ms"`
	PromptBytes                    int64                 `json:"prompt_bytes"`
	OutputBytes                    int64                 `json:"output_bytes"`
	InputTokens                    *int64                `json:"input_tokens,omitempty"`
	UncachedInputTokens            *int64                `json:"uncached_input_tokens,omitempty"`
	CacheWriteTokens               *int64                `json:"cache_write_tokens,omitempty"`
	CachedTokens                   *int64                `json:"cached_tokens,omitempty"`
	OutputTokens                   *int64                `json:"output_tokens,omitempty"`
	NumTurns                       *int                  `json:"num_turns,omitempty"`
	MaxTurns                       *int                  `json:"max_turns,omitempty"`
	CostUSD                        *float64              `json:"cost_usd,omitempty"`
	CostAccuracy                   protocol.CostAccuracy `json:"cost_accuracy,omitempty"`
	CtxpackComplete                *bool                 `json:"ctxpack_complete,omitempty"`
	CtxpackR0Bytes                 *int                  `json:"ctxpack_r0_bytes,omitempty"`
	CtxpackR1Bytes                 *int                  `json:"ctxpack_r1_bytes,omitempty"`
	CtxpackFolded                  *int                  `json:"ctxpack_folded,omitempty"`
	CtxpackUnexpanded              *int                  `json:"ctxpack_unexpanded,omitempty"`
	CtxpackParseFallbacks          *int                  `json:"ctxpack_parse_fallbacks,omitempty"`
	SpecDocsBytes                  *int                  `json:"spec_docs_bytes,omitempty"`
	SpecDocsOmitted                *int                  `json:"spec_docs_omitted,omitempty"`
	PromptGlobalHeaderBytes        *int                  `json:"prompt_global_header_bytes,omitempty"`
	PromptAuthorityBytes           *int                  `json:"prompt_authority_bytes,omitempty"`
	PromptPayloadBytes             *int                  `json:"prompt_payload_bytes,omitempty"`
	PromptLedgerBytes              *int                  `json:"prompt_ledger_bytes,omitempty"`
	PromptSharedEvidenceBytes      *int                  `json:"prompt_shared_evidence_bytes,omitempty"`
	PromptVerificationPacketsBytes *int                  `json:"prompt_verification_packets_bytes,omitempty"`
	LeadRawCandidates              *int                  `json:"lead_raw_candidates,omitempty"`
	LeadValidCandidates            *int                  `json:"lead_valid_candidates,omitempty"`
	LeadClusters                   *int                  `json:"lead_clusters,omitempty"`
	LeadMergedFindings             *int                  `json:"lead_merged_findings,omitempty"`
	LeadAdvisoryDropped            *int                  `json:"lead_advisory_dropped,omitempty"`
	LeadTierReason                 string                `json:"lead_tier_reason,omitempty"`
	VerifyToolTriggered            *bool                 `json:"verify_tool_triggered,omitempty"`
	LensTier                       string                `json:"lens_tier,omitempty"`
	AbsorbedLenses                 []string              `json:"absorbed_lenses,omitempty"`
	SecuritySignals                []string              `json:"security_signals,omitempty"`
	VerificationMode               string                `json:"verification_mode,omitempty"`
}

// GuardrailPayload carries whitelist-only fields for a guardrail_triggered event.
type GuardrailPayload struct {
	Guardrail GuardrailType `json:"guardrail"`
	FindingID string        `json:"finding_id,omitempty"`
	Count     int           `json:"count"`
}

// SessionAbortedPayload carries whitelist-only fields for a session_aborted event.
type SessionAbortedPayload struct {
	ExitCode   int    `json:"exit_code"`
	ErrorClass string `json:"error_class"`
}

// Event represents a single line in CR_HOME stats/events.jsonl.
// It serializes as a flat JSON object containing the common header plus the
// whitelist payload matching EventType.
type Event struct {
	SchemaVersion    int                      `json:"schema_version"`
	Timestamp        string                   `json:"ts"`
	SessionID        string                   `json:"session_id"`
	WorktreeID       string                   `json:"worktree_id,omitempty"`
	Round            int                      `json:"round"`
	EventType        EventType                `json:"event_type"`
	RoundLifecycle   *RoundLifecyclePayload   `json:"-"`
	RunnerInvocation *RunnerInvocationPayload `json:"-"`
	Guardrail        *GuardrailPayload        `json:"-"`
	SessionAborted   *SessionAbortedPayload   `json:"-"`
}

type eventHeader struct {
	SchemaVersion int       `json:"schema_version"`
	Timestamp     string    `json:"ts"`
	SessionID     string    `json:"session_id"`
	WorktreeID    string    `json:"worktree_id,omitempty"`
	Round         int       `json:"round"`
	EventType     EventType `json:"event_type"`
}

type roundLifecycleWire struct {
	eventHeader
	RoundLifecyclePayload
}

type runnerInvocationWire struct {
	eventHeader
	RunnerInvocationPayload
}

type guardrailWire struct {
	eventHeader
	GuardrailPayload
}

type sessionAbortedWire struct {
	eventHeader
	SessionAbortedPayload
}

// MarshalJSON encodes Event as a flat JSON object containing only the header
// and the whitelist fields corresponding to EventType.
func (e Event) MarshalJSON() ([]byte, error) { //nolint:gocritic // value receiver ensures json.Marshal handles both Event and *Event
	hdr := eventHeader{
		SchemaVersion: e.SchemaVersion,
		Timestamp:     e.Timestamp,
		SessionID:     sanitizeIdentifier(e.SessionID),
		WorktreeID:    sanitizeIdentifier(e.WorktreeID),
		Round:         e.Round,
		EventType:     e.EventType,
	}

	switch e.EventType {
	case EventTypeRoundLifecycle:
		if e.RoundLifecycle == nil {
			return nil, fmt.Errorf("telemetry event %s missing payload", e.EventType)
		}
		p := sanitizeRoundLifecycle(e.RoundLifecycle)
		return json.Marshal(roundLifecycleWire{eventHeader: hdr, RoundLifecyclePayload: p})
	case EventTypeRunnerInvocation:
		if e.RunnerInvocation == nil {
			return nil, fmt.Errorf("telemetry event %s missing payload", e.EventType)
		}
		p := sanitizeRunnerInvocation(e.RunnerInvocation)
		return json.Marshal(runnerInvocationWire{eventHeader: hdr, RunnerInvocationPayload: p})
	case EventTypeGuardrailTriggered:
		if e.Guardrail == nil {
			return nil, fmt.Errorf("telemetry event %s missing payload", e.EventType)
		}
		p := sanitizeGuardrail(*e.Guardrail)
		return json.Marshal(guardrailWire{eventHeader: hdr, GuardrailPayload: p})
	case EventTypeSessionAborted:
		if e.SessionAborted == nil {
			return nil, fmt.Errorf("telemetry event %s missing payload", e.EventType)
		}
		p := sanitizeSessionAborted(*e.SessionAborted)
		return json.Marshal(sessionAbortedWire{eventHeader: hdr, SessionAbortedPayload: p})
	default:
		return nil, fmt.Errorf("unknown telemetry event_type %q", e.EventType)
	}
}

// UnmarshalJSON decodes a flat events.jsonl record into Event and its typed payload.
func (e *Event) UnmarshalJSON(data []byte) error {
	var hdr eventHeader
	if err := json.Unmarshal(data, &hdr); err != nil {
		return err
	}
	if hdr.SchemaVersion <= 0 {
		return fmt.Errorf("invalid schema_version %d", hdr.SchemaVersion)
	}
	if !hdr.EventType.Valid() {
		return fmt.Errorf("invalid event_type %q", hdr.EventType)
	}

	out := Event{
		SchemaVersion: hdr.SchemaVersion,
		Timestamp:     hdr.Timestamp,
		SessionID:     hdr.SessionID,
		WorktreeID:    hdr.WorktreeID,
		Round:         hdr.Round,
		EventType:     hdr.EventType,
	}

	switch hdr.EventType {
	case EventTypeRoundLifecycle:
		var p RoundLifecyclePayload
		if err := json.Unmarshal(data, &p); err != nil {
			return err
		}
		out.RoundLifecycle = &p
	case EventTypeRunnerInvocation:
		var p RunnerInvocationPayload
		if err := json.Unmarshal(data, &p); err != nil {
			return err
		}
		out.RunnerInvocation = &p
	case EventTypeGuardrailTriggered:
		var p GuardrailPayload
		if err := json.Unmarshal(data, &p); err != nil {
			return err
		}
		out.Guardrail = &p
	case EventTypeSessionAborted:
		var p SessionAbortedPayload
		if err := json.Unmarshal(data, &p); err != nil {
			return err
		}
		out.SessionAborted = &p
	default:
		return fmt.Errorf("invalid event_type %q", hdr.EventType)
	}

	*e = out
	return nil
}

// Outcome represents a single terminal attribution record in CR_HOME stats/outcomes.jsonl.
type Outcome struct {
	SchemaVersion              int                    `json:"schema_version"`
	SessionID                  string                 `json:"session_id"`
	WorktreeID                 string                 `json:"worktree_id,omitempty"`
	EndedAt                    string                 `json:"ended_at"`
	FinalStatus                protocol.SessionStatus `json:"final_status"`
	TotalRounds                int                    `json:"total_rounds"`
	TotalDurationMs            int64                  `json:"total_duration_ms"`
	TotalInputTokens           int64                  `json:"total_input_tokens"`
	TotalOutputTokens          int64                  `json:"total_output_tokens"`
	CandidatePrecedentsDrafted int                    `json:"candidate_precedents_drafted"`
	Findings                   []FindingOutcome       `json:"findings"`
	PrecedentHits              map[string]int         `json:"precedent_hits"`
	NearDuplicatePairs         *int                   `json:"near_duplicate_pairs,omitempty"`
	NearDuplicateRate          *float64               `json:"near_duplicate_rate,omitempty"`
	ArchCrossBoundaryRate      *float64               `json:"arch_cross_boundary_rate,omitempty"`
	LateBlockingFindings       *int                   `json:"late_blocking_findings,omitempty"`
}

// FindingOutcome records the terminal resolution of one Finding inside an Outcome.
type FindingOutcome struct {
	ID         string                   `json:"id"`
	Lenses     []string                 `json:"lenses"`
	Severity   protocol.FindingSeverity `json:"severity"`
	Resolution FindingResolution        `json:"resolution"`
	RoundsOpen int                      `json:"rounds_open"`
	RuleRef    string                   `json:"rule_ref,omitempty"`
}

func sanitizeRoundLifecycle(p *RoundLifecyclePayload) RoundLifecyclePayload {
	clean := *p
	clean.AbortReason = sanitizeCode(clean.AbortReason)
	return clean
}

func sanitizeRunnerInvocation(p *RunnerInvocationPayload) RunnerInvocationPayload {
	clean := *p
	clean.Role = sanitizeIdentifier(clean.Role)
	clean.Runner = sanitizeCode(clean.Runner)
	clean.Model = sanitizeIdentifier(clean.Model)
	clean.SkipOrErrorCode = sanitizeCode(clean.SkipOrErrorCode)
	clean.LeadTierReason = sanitizeCode(clean.LeadTierReason)
	if len(clean.ArchitectureSignals) > 0 {
		signals := make([]string, 0, len(clean.ArchitectureSignals))
		for _, sig := range clean.ArchitectureSignals {
			if s := sanitizeCode(sig); s != "" && s != redactedToken {
				signals = append(signals, s)
			}
		}
		if len(signals) > 0 {
			clean.ArchitectureSignals = signals
		} else {
			clean.ArchitectureSignals = nil
		}
	}
	return clean
}

func sanitizeGuardrail(p GuardrailPayload) GuardrailPayload {
	p.FindingID = sanitizeIdentifier(p.FindingID)
	return p
}

func sanitizeSessionAborted(p SessionAbortedPayload) SessionAbortedPayload {
	p.ErrorClass = sanitizeCode(p.ErrorClass)
	return p
}

func sanitizeOutcome(o *Outcome) Outcome {
	clean := *o
	if clean.SchemaVersion <= 0 {
		clean.SchemaVersion = protocol.SchemaVersion
	}
	clean.SessionID = sanitizeIdentifier(clean.SessionID)
	clean.WorktreeID = sanitizeIdentifier(clean.WorktreeID)

	findings := make([]FindingOutcome, len(clean.Findings))
	for i := range clean.Findings {
		f := &clean.Findings[i]
		lenses := make([]string, 0, len(f.Lenses))
		for _, lens := range f.Lenses {
			if cleaned := sanitizeIdentifier(lens); cleaned != "" {
				lenses = append(lenses, cleaned)
			}
		}
		findings[i] = FindingOutcome{
			ID:         sanitizeIdentifier(f.ID),
			Lenses:     lenses,
			Severity:   f.Severity,
			Resolution: f.Resolution,
			RoundsOpen: f.RoundsOpen,
			RuleRef:    sanitizeRuleRef(f.RuleRef),
		}
	}
	clean.Findings = findings

	hits := make(map[string]int, len(clean.PrecedentHits))
	for id, count := range clean.PrecedentHits {
		if cleaned := sanitizeIdentifier(id); cleaned != "" && count >= 0 {
			hits[cleaned] = count
		}
	}
	clean.PrecedentHits = hits
	clean.NearDuplicatePairs = sanitizeOptionalNonNegativeInt(clean.NearDuplicatePairs)
	clean.NearDuplicateRate = sanitizeOptionalRate(clean.NearDuplicateRate)
	clean.ArchCrossBoundaryRate = sanitizeOptionalRate(clean.ArchCrossBoundaryRate)
	clean.LateBlockingFindings = sanitizeOptionalNonNegativeInt(clean.LateBlockingFindings)

	return clean
}

func sanitizeOptionalNonNegativeInt(v *int) *int {
	if v == nil || *v < 0 {
		return nil
	}
	copied := *v
	return &copied
}

func sanitizeOptionalRate(v *float64) *float64 {
	if v == nil || math.IsNaN(*v) || math.IsInf(*v, 0) || *v < 0 {
		return nil
	}
	copied := *v
	return &copied
}

// sanitizeCode only permits a single short identifier/enum token (<= 64 chars).
// Inputs containing whitespace, newlines, or code/diff punctuation are replaced
// with "redacted" so raw source code, diffs, or prompts can never enter telemetry.
const redactedToken = "redacted"

func sanitizeCode(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if len(trimmed) > maxCodeLen {
		return redactedToken
	}
	for _, r := range trimmed {
		if !isAlphaNum(r) && r != '_' && r != '-' && r != '.' && r != ':' {
			return redactedToken
		}
	}
	return trimmed
}

// sanitizeIdentifier restricts IDs, role names, and model names to safe ASCII tokens.
func sanitizeIdentifier(raw string) string {
	return sanitizeChars(raw, maxIdentifierLen, func(r rune) bool {
		return isAlphaNum(r) || r == '_' || r == '-' || r == '.' || r == ':' || r == '/'
	})
}

// sanitizeRuleRef only permits a short safe path/anchor reference token.
func sanitizeRuleRef(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || len(trimmed) > maxRuleRefLen {
		return ""
	}
	for _, r := range trimmed {
		if !isAlphaNum(r) && r != '_' && r != '-' && r != '.' && r != ':' && r != '/' && r != '#' {
			return ""
		}
	}
	return trimmed
}

func sanitizeChars(raw string, maxLen int, allowed func(rune) bool) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(min(len(trimmed), maxLen))
	prevUnderscore := false
	for _, r := range trimmed {
		if b.Len() >= maxLen {
			break
		}
		if allowed(r) {
			b.WriteRune(r)
			prevUnderscore = false
			continue
		}
		if !prevUnderscore {
			b.WriteByte('_')
			prevUnderscore = true
		}
	}
	return strings.Trim(b.String(), "_")
}

func isAlphaNum(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
}

// PrecisionDenominator returns the total resolved blocking Finding count used as
// the denominator for Precision @ Blocking.
func PrecisionDenominator(l protocol.LensStats) int {
	return l.Fixed + l.UpheldThenFixed + l.RebuttalAccepted + l.Overruled + l.Exempted
}
