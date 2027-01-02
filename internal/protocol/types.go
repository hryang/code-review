// Package protocol defines canonical exit codes, enums, wire payloads,
// runner contracts, and orchestration interfaces shared across cr packages.
package protocol

import (
	"context"
	"time"
)

// SchemaVersion is the current JSON wire schema version emitted by cr.
const SchemaVersion = 1

// VerificationMaxTurns caps Round 1 empirical/static verification Runner calls.
const VerificationMaxTurns = 6

// Semantic CLI exit codes defined in docs/protocol-and-config-schema.md.
const (
	ExitApproved         = 0
	ExitChangesRequested = 10
	ExitEscalated        = 20
	ExitRuntimeError     = 1
)

// SessionStatus represents the lifecycle state of a Review Session.
type SessionStatus string

const (
	// SessionStatusActive indicates open or partial blocking Findings remain.
	SessionStatusActive SessionStatus = "ACTIVE"
	// SessionStatusApproved indicates zero unresolved blocking Findings remain.
	SessionStatusApproved SessionStatus = "APPROVED"
	// SessionStatusEscalated indicates human arbitration is required.
	SessionStatusEscalated SessionStatus = "ESCALATED"
	// SessionStatusAborted indicates the session terminated due to runtime failure or interruption.
	SessionStatusAborted SessionStatus = "ABORTED"
)

// Valid reports whether s is a recognized SessionStatus.
func (s SessionStatus) Valid() bool {
	switch s {
	case SessionStatusActive, SessionStatusApproved, SessionStatusEscalated, SessionStatusAborted:
		return true
	default:
		return false
	}
}

// FindingSeverity distinguishes blocking Findings from non-blocking suggestions.
type FindingSeverity string

const (
	// SeverityBlocking requires resolution before a Review Session can be approved.
	SeverityBlocking FindingSeverity = "blocking"
	// SeverityAdvisory is informational and never blocks approval.
	SeverityAdvisory FindingSeverity = "advisory"
)

// Valid reports whether s is a recognized FindingSeverity.
func (s FindingSeverity) Valid() bool {
	switch s {
	case SeverityBlocking, SeverityAdvisory:
		return true
	default:
		return false
	}
}

// FindingStatus represents the seven-state lifecycle of a single Finding.
type FindingStatus string

const (
	// FindingStatusOpen marks an unresolved Finding.
	FindingStatusOpen FindingStatus = "open"
	// FindingStatusPartial marks a partially addressed or unverified Finding.
	FindingStatusPartial FindingStatus = "partial"
	// FindingStatusFixed marks a Finding verified as fixed.
	FindingStatusFixed FindingStatus = "fixed"
	// FindingStatusRebuttalAccepted marks a Finding closed via accepted Rebuttal.
	FindingStatusRebuttalAccepted FindingStatus = "rebuttal_accepted"
	// FindingStatusEscalated marks a Finding paused for human resolution.
	FindingStatusEscalated FindingStatus = "escalated"
	// FindingStatusOverruled marks a Finding dismissed by human ruling without becoming a Precedent.
	FindingStatusOverruled FindingStatus = "overruled"
	// FindingStatusExempted marks a Finding exempted by human ruling and Precedent nomination.
	FindingStatusExempted FindingStatus = "exempted"
)

// Valid reports whether s is a recognized FindingStatus.
func (s FindingStatus) Valid() bool {
	switch s {
	case FindingStatusOpen,
		FindingStatusPartial,
		FindingStatusFixed,
		FindingStatusRebuttalAccepted,
		FindingStatusEscalated,
		FindingStatusOverruled,
		FindingStatusExempted:
		return true
	default:
		return false
	}
}

// IsClosed reports whether the Finding status no longer blocks session approval.
func (s FindingStatus) IsClosed() bool {
	switch s {
	case FindingStatusFixed,
		FindingStatusRebuttalAccepted,
		FindingStatusOverruled,
		FindingStatusExempted:
		return true
	case FindingStatusOpen,
		FindingStatusPartial,
		FindingStatusEscalated:
		return false
	default:
		return false
	}
}

// VerificationLevel specifies the authoritative proof requirement assigned by Lead Reviewer.
type VerificationLevel string

const (
	// VerificationLevelNone requires no runtime test execution (docs, comments, mechanical refactors).
	VerificationLevelNone VerificationLevel = "none"
	// VerificationLevelExistingChecks requires existing checks/tests/lint to pass without adding new tests.
	VerificationLevelExistingChecks VerificationLevel = "existing_checks"
	// VerificationLevelNewRegressionTest requires adding/extending a regression test covering the bug trigger.
	VerificationLevelNewRegressionTest VerificationLevel = "new_regression_test"
)

// Valid reports whether v is a recognized VerificationLevel.
func (v VerificationLevel) Valid() bool {
	switch v {
	case VerificationLevelNone, VerificationLevelExistingChecks, VerificationLevelNewRegressionTest:
		return true
	default:
		return false
	}
}

// NormalizeVerification reconciles VerificationLevel and legacy RequiresVerification.
// Missing/invalid levels fall back deterministically from legacyRequires, and
// requires_verification is always derived as (level != VerificationLevelNone).
func NormalizeVerification(level VerificationLevel, legacyRequires bool) (VerificationLevel, bool) {
	if !level.Valid() {
		if legacyRequires {
			return VerificationLevelExistingChecks, true
		}
		return VerificationLevelNone, false
	}
	return level, level != VerificationLevelNone
}

// ReplyAction enumerates actions an Author Agent may submit via cr reply.
type ReplyAction string

const (
	// ReplyActionFix reports a code change intended to resolve a Finding.
	ReplyActionFix ReplyAction = "fix"
	// ReplyActionRebut submits an evidence-backed Rebuttal against a Finding.
	ReplyActionRebut ReplyAction = "rebut"
	// ReplyActionEscalate requests immediate Escalation to a human reviewer.
	ReplyActionEscalate ReplyAction = "escalate"
)

// Valid reports whether a is a recognized ReplyAction.
func (a ReplyAction) Valid() bool {
	switch a {
	case ReplyActionFix, ReplyActionRebut, ReplyActionEscalate:
		return true
	default:
		return false
	}
}

// ResolveAction enumerates human arbitration actions submitted via cr resolve.
type ResolveAction string

const (
	// ResolveActionUphold keeps the Finding blocking with human guidance.
	ResolveActionUphold ResolveAction = "uphold"
	// ResolveActionOverrule closes the Finding as overruled for this session.
	ResolveActionOverrule ResolveAction = "overrule"
	// ResolveActionExempt closes the Finding as exempted and drafts a Precedent candidate.
	ResolveActionExempt ResolveAction = "exempt"
)

// Valid reports whether a is a recognized ResolveAction.
func (a ResolveAction) Valid() bool {
	switch a {
	case ResolveActionUphold, ResolveActionOverrule, ResolveActionExempt:
		return true
	default:
		return false
	}
}

// PrecedentKind classifies a Precedent as either a mandatory rule or an exemption.
type PrecedentKind string

const (
	// PrecedentKindRule records a mandatory check rule bound to a path scope.
	PrecedentKindRule PrecedentKind = "rule"
	// PrecedentKindExemption records an approved exception bound to a path scope.
	PrecedentKindExemption PrecedentKind = "exemption"
)

// Valid reports whether k is a recognized PrecedentKind.
func (k PrecedentKind) Valid() bool {
	switch k {
	case PrecedentKindRule, PrecedentKindExemption:
		return true
	default:
		return false
	}
}

// EnforcementHint classifies where a learned Precedent should be promoted permanently.
type EnforcementHint string

const (
	// EnforcementMechanicalCheck indicates a rule best enforced via linter or AST test.
	EnforcementMechanicalCheck EnforcementHint = "mechanical_check"
	// EnforcementJudgmentRule indicates a semantic/API rule best documented in CODING_STANDARDS.md.
	EnforcementJudgmentRule EnforcementHint = "judgment_rule"
	// EnforcementADRDecision indicates an architectural trade-off best captured in docs/adr/.
	EnforcementADRDecision EnforcementHint = "adr_decision"
)

// Valid reports whether h is a recognized EnforcementHint.
func (h EnforcementHint) Valid() bool {
	switch h {
	case EnforcementMechanicalCheck, EnforcementJudgmentRule, EnforcementADRDecision:
		return true
	default:
		return false
	}
}

// LensResolvedSource identifies the effective origin from which a Review Lens loaded.
type LensResolvedSource string

const (
	// LensResolvedRepo indicates a repository-local read-only skill under .agents/skills/.
	LensResolvedRepo LensResolvedSource = "repo"
	// LensResolvedExternal indicates an external mounted skill directory.
	LensResolvedExternal LensResolvedSource = "external"
	// LensResolvedVendored indicates the built-in vendored baseline snapshot.
	LensResolvedVendored LensResolvedSource = "vendored"
	// LensResolvedNativeCmd indicates a configured native read-only review command.
	LensResolvedNativeCmd LensResolvedSource = "native_cmd"
)

// Valid reports whether s is a recognized LensResolvedSource.
func (s LensResolvedSource) Valid() bool {
	switch s {
	case LensResolvedRepo, LensResolvedExternal, LensResolvedVendored, LensResolvedNativeCmd:
		return true
	default:
		return false
	}
}

// SandboxMode controls filesystem isolation for external Runner invocations.
type SandboxMode string

const (
	// SandboxRepoReadOnly mounts the target repository read-only.
	SandboxRepoReadOnly SandboxMode = "repo-read-only"
	// SandboxEphemeralWorktreeExec runs inside a disposable temp snapshot with no network access.
	SandboxEphemeralWorktreeExec SandboxMode = "ephemeral-worktree-exec"
)

// Valid reports whether m is a recognized SandboxMode.
func (m SandboxMode) Valid() bool {
	switch m {
	case SandboxRepoReadOnly, SandboxEphemeralWorktreeExec:
		return true
	default:
		return false
	}
}

// VerificationMode identifies how Round 1 verification was executed.
type VerificationMode string

const (
	// VerificationModeEmpiricalExec indicates tests/probes were executed in the
	// isolated host sandbox with a Runner that supports ephemeral execution.
	VerificationModeEmpiricalExec VerificationMode = "empirical_exec"
	// VerificationModeStaticReadOnlyFallback indicates the verification lens ran
	// in read-only static falsification mode without executing probes.
	VerificationModeStaticReadOnlyFallback VerificationMode = "static_readonly_fallback"
)

// Valid reports whether m is a recognized VerificationMode.
func (m VerificationMode) Valid() bool {
	switch m {
	case VerificationModeEmpiricalExec, VerificationModeStaticReadOnlyFallback:
		return true
	default:
		return false
	}
}

// Standard warning codes emitted in warnings[].code.
const (
	WarningSpecSourceNotFound         = "spec_source_not_found"
	WarningSpecBlobCompareFailed      = "spec_blob_compare_failed"
	WarningLensTimeout                = "lens_timeout"
	WarningLensFailed                 = "lens_failed"
	WarningLensMaxTurns               = "lens_max_turns"
	WarningVerificationEnvUnavailable = "verification_env_unavailable"
	WarningOrphanPrecedentScope       = "orphan_precedent_scope"
	WarningUnpromotedPrecedents       = "unpromoted_precedents"
	WarningSkippedUntrackedFiles      = "skipped_untracked_files"
	WarningCorruptTelemetryLines      = "corrupt_telemetry_lines"
	WarningHighTokenAmplification     = "high_token_amplification" //nolint:gosec // G101: warning code identifier, not a credential
)

// Standard Review Lens skip reason codes emitted in lens_runs[].skip_reason
// and runner_invocation.skip_or_error_code.
const (
	SkipReasonDisabled               = "disabled"
	SkipReasonPathFilter             = "path_filter"
	SkipReasonNoCodeChanges          = "no_code_changes"
	SkipReasonNoArchitecturalSignals = "no_architectural_signals"
	SkipReasonNoDocumentedStandards  = "no_documented_standards"
	SkipReasonNoExecVerify           = "no_exec_verify"
	SkipReasonNoVerificationExecutor = "no_verification_executor"
)

// ValidLensSkipReason reports whether reason is a recognized Review Lens skip reason code.
func ValidLensSkipReason(reason string) bool {
	switch reason {
	case SkipReasonDisabled,
		SkipReasonPathFilter,
		SkipReasonNoCodeChanges,
		SkipReasonNoArchitecturalSignals,
		SkipReasonNoDocumentedStandards,
		SkipReasonNoExecVerify,
		SkipReasonNoVerificationExecutor:
		return true
	default:
		return false
	}
}

// EscalationReasonTokenBudgetExceeded identifies an Escalation caused by hitting session.max_input_tokens.
const EscalationReasonTokenBudgetExceeded = "token_budget_exceeded" //nolint:gosec // G101: escalation reason identifier, not a credential

// EscalationReasonEmpiricalVerificationStalled identifies an Escalation caused
// by repeated unresolved empirical verification failures.
const EscalationReasonEmpiricalVerificationStalled = "empirical_verification_stalled"

// SessionEnvelope is the JSON response emitted by cr start, cr reply, cr status, and cr resolve --json.
type SessionEnvelope struct {
	SchemaVersion                  int                  `json:"schema_version"`
	SessionID                      string               `json:"session_id"`
	SessionStatus                  SessionStatus        `json:"session_status"`
	ExitCode                       int                  `json:"exit_code"`
	Round                          int                  `json:"round"`
	BaseRef                        string               `json:"base_ref"`
	TreeSHA                        string               `json:"tree_sha"`
	EmptyDiff                      bool                 `json:"empty_diff"`
	ResolvedSpecPath               string               `json:"resolved_spec_path"`
	ResolvedSpecPaths              []string             `json:"resolved_spec_paths,omitempty"`
	Counts                         Counts               `json:"counts"`
	EscalationReason               *string              `json:"escalation_reason"`
	PendingEmpiricalFailure        bool                 `json:"pending_empirical_failure,omitempty"`
	EmpiricalFailureTargets        []string             `json:"empirical_failure_targets,omitempty"`
	PendingEmpiricalFailureStrikes int                  `json:"pending_empirical_failure_strikes,omitempty"`
	Findings                       []Finding            `json:"findings"`
	SuppressedByPrecedent          []SuppressedFinding  `json:"suppressed_by_precedent"`
	CandidatePrecedents            []CandidatePrecedent `json:"candidate_precedents"`
	LensRuns                       []LensRunSummary     `json:"lens_runs"`
	Warnings                       []Warning            `json:"warnings"`
	NextActionHint                 string               `json:"next_action_hint"`
}

// Counts summarizes Finding counts inside a Review Session.
type Counts struct {
	BlockingOpen      int `json:"blocking_open"`
	BlockingFixed     int `json:"blocking_fixed"`
	BlockingEscalated int `json:"blocking_escalated"`
	AdvisoryTotal     int `json:"advisory_total"`
}

// FindingHistoryEntry records one prior Review Round exchange for stateless Lead Reviewer folding.
type FindingHistoryEntry struct {
	Round         int           `json:"round"`
	Action        ReplyAction   `json:"action"`
	AuthorSummary string        `json:"author_summary"`
	ReviewerNote  string        `json:"reviewer_note"`
	NextStatus    FindingStatus `json:"next_status"`
}

// Finding represents a confirmed review Finding tracked across rounds.
type Finding struct {
	ID                   string                `json:"id"`
	Severity             FindingSeverity       `json:"severity"`
	Status               FindingStatus         `json:"status"`
	Lenses               []string              `json:"lenses"`
	File                 string                `json:"file"`
	StartLine            int                   `json:"start_line"`
	EndLine              int                   `json:"end_line"`
	Title                string                `json:"title"`
	Summary              string                `json:"summary"`
	Evidence             string                `json:"evidence"`
	RuleOrSpecRef        string                `json:"rule_or_spec_ref"`
	RequiresVerification bool                  `json:"requires_verification"`
	VerificationLevel    VerificationLevel     `json:"verification_level"`
	OpenedRound          int                   `json:"opened_round,omitempty"`
	LateBlocking         bool                  `json:"late_blocking,omitempty"`
	RebuttalRejectCount  int                   `json:"rebuttal_reject_count"`
	StalledFixCount      int                   `json:"stalled_fix_count"`
	HumanGuidance        *string               `json:"human_guidance"`
	LastReviewerNote     *string               `json:"last_reviewer_note"`
	History              []FindingHistoryEntry `json:"history,omitempty"`
	LensTier             string                `json:"lens_tier,omitempty"`
	FailureScenario      string                `json:"failure_scenario,omitempty"`
	Verdict              LeadVerdict           `json:"verdict,omitempty"`
	Impact               LeadImpact            `json:"impact,omitempty"`
	SourceClusterIDs     []string              `json:"source_cluster_ids,omitempty"`
	SourceHunters        []string              `json:"source_hunters,omitempty"`
	ClusterMaxPriority   *int                  `json:"cluster_max_priority,omitempty"`
	ClusterMaxConfidence *float64              `json:"cluster_max_confidence,omitempty"`
}

// SuppressedFinding records a raw finding suppressed by an active Precedent.
type SuppressedFinding struct {
	ClusterID   string `json:"cluster_id,omitempty"`
	PrecedentID string `json:"precedent_id"`
	Lens        string `json:"lens"`
	Reason      string `json:"reason"`
	File        string `json:"file,omitempty"`
	StartLine   int    `json:"start_line,omitempty"`
	EndLine     int    `json:"end_line,omitempty"`
}

// CandidatePrecedent summarizes a drafted Precedent candidate awaiting human review.
type CandidatePrecedent struct {
	ID     string        `json:"id"`
	Kind   PrecedentKind `json:"kind"`
	Scope  []string      `json:"scope"`
	Source string        `json:"source"`
}

// LensRunSummary records execution metadata for one Review Lens invocation.
type LensRunSummary struct {
	Lens            string             `json:"lens"`
	Status          string             `json:"status"`
	ResolvedSource  LensResolvedSource `json:"resolved_source"`
	DurationMs      int64              `json:"duration_ms"`
	SkipReason      string             `json:"skip_reason,omitempty"`
	LensTier        string             `json:"lens_tier,omitempty"`
	AbsorbedLenses  []string           `json:"absorbed_lenses,omitempty"`
	ZeroTool        bool               `json:"zero_tool,omitempty"`
	SecuritySignals []string           `json:"security_signals,omitempty"`
}

// Warning carries a non-fatal structured diagnostic emitted during execution.
type Warning struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Lens    string `json:"lens,omitempty"`
}

// ReplyPayload is the structured request payload passed to cr reply --input.
type ReplyPayload struct {
	Responses []FindingResponse `json:"responses"`
}

// FindingResponse describes an Author Agent action for a single blocking Finding.
type FindingResponse struct {
	FindingID    string                `json:"finding_id"`
	Action       ReplyAction           `json:"action"`
	Summary      string                `json:"summary"`
	Verification *VerificationEvidence `json:"verification,omitempty"`
	EvidenceRefs []string              `json:"evidence_refs"`
}

// VerificationEvidence captures test verification output or justification for a fix.
type VerificationEvidence struct {
	Command          string `json:"command"`
	OutputSummary    string `json:"output_summary"`
	UnverifiedReason string `json:"unverified_reason"`
}

// LensListEnvelope is the JSON response emitted by cr lens list --json.
type LensListEnvelope struct {
	SchemaVersion int            `json:"schema_version"`
	Lenses        []LensListItem `json:"lenses"`
}

// LensListItem describes the resolved configuration and health of a single Review Lens.
type LensListItem struct {
	ID                    string                 `json:"id"`
	Enabled               bool                   `json:"enabled"`
	Always                bool                   `json:"always"`
	Paths                 []string               `json:"paths"`
	ResolvedSource        LensResolvedSource     `json:"resolved_source"`
	OriginPath            string                 `json:"origin_path"`
	Runner                string                 `json:"runner"`
	Model                 string                 `json:"model"`
	SandboxMode           SandboxMode            `json:"sandbox_mode"`
	AxisFocus             string                 `json:"axis_focus"`
	CompatibilityWarnings []CompatibilityWarning `json:"compatibility_warnings"`
}

// CompatibilityWarning reports a compatibility issue found during lens inspection.
type CompatibilityWarning struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// StatsEnvelope is the JSON response emitted by cr stats --json.
type StatsEnvelope struct {
	SchemaVersion int                      `json:"schema_version"`
	Window        StatsWindow              `json:"window"`
	Warnings      []Warning                `json:"warnings"`
	Sessions      StatsSessions            `json:"sessions"`
	Latency       StatsLatency             `json:"latency"`
	Lenses        []LensStats              `json:"lenses"`
	Precedents    []PrecedentStats         `json:"precedents"`
	Session       *StatsSessionDiagnostics `json:"session,omitempty"`
}

// StatsWindow reflects the filter parameters applied to a stats report.
type StatsWindow struct {
	Since   string `json:"since"`
	Lens    string `json:"lens"`
	Last    int    `json:"last"`
	Session string `json:"session,omitempty"`
	Top     int    `json:"top,omitempty"`
}

// StatsSessionDiagnostics is the single-session profiling view emitted when
// cr stats runs with --session <id>.
type StatsSessionDiagnostics struct {
	SessionID     string               `json:"session_id"`
	WorktreeID    string               `json:"worktree_id,omitempty"`
	Outcome       *StatsSessionOutcome `json:"outcome,omitempty"`
	ExecutedCalls int                  `json:"executed_calls"`
	SkippedCalls  int                  `json:"skipped_calls"`
	Billing       StatsTokenBilling    `json:"billing"`
	CtxpackGroups []StatsCtxpackGroup  `json:"ctxpack_groups"`
	TopCalls      []StatsTopCall       `json:"top_calls"`
}

// StatsSessionOutcome summarizes the terminal outcome for a profiled session.
type StatsSessionOutcome struct {
	FinalStatus     SessionStatus `json:"final_status,omitempty"`
	TotalRounds     int           `json:"total_rounds"`
	TotalDurationMs int64         `json:"total_duration_ms"`
	EndedAt         string        `json:"ended_at,omitempty"`
}

// StatsBillingBucket carries one token billing bucket's volume and computed cost.
type StatsBillingBucket struct {
	Tokens  int64   `json:"tokens"`
	CostUSD float64 `json:"cost_usd"`
}

// StatsTokenBilling exposes the four token billing buckets plus visible-output
// versus hidden-thinking ratio diagnostics.
type StatsTokenBilling struct {
	UncachedInput              StatsBillingBucket `json:"uncached_input"`
	CacheWrite                 StatsBillingBucket `json:"cache_write"`
	CachedInput                StatsBillingBucket `json:"cached_input"`
	Output                     StatsBillingBucket `json:"output"`
	CostUSD                    float64            `json:"cost_usd"`
	CostAccuracy               CostAccuracy       `json:"cost_accuracy,omitempty"`
	VisibleOutputBytes         int64              `json:"visible_output_bytes"`
	OutputTokensPerVisibleByte float64            `json:"output_tokens_per_visible_byte"`
	EstimatedVisibleTokens     int64              `json:"estimated_visible_tokens"`
	EstimatedThinkingTokens    int64              `json:"estimated_thinking_tokens"`
	EstimatedThinkingRatio     float64            `json:"estimated_thinking_ratio"`
}

// StatsCtxpackGroup aggregates calls by their ctxpack_complete state.
type StatsCtxpackGroup struct {
	CtxpackComplete     string  `json:"ctxpack_complete"`
	Calls               int     `json:"calls"`
	CostUSD             float64 `json:"cost_usd"`
	InputTokens         int64   `json:"input_tokens"`
	UncachedInputTokens int64   `json:"uncached_input_tokens"`
	CacheWriteTokens    int64   `json:"cache_write_tokens"`
	CachedTokens        int64   `json:"cached_tokens"`
	OutputTokens        int64   `json:"output_tokens"`
	VisibleOutputBytes  int64   `json:"visible_output_bytes"`
}

// StatsTopCall captures one of the most expensive Runner invocations in a session.
type StatsTopCall struct {
	Timestamp           string       `json:"ts"`
	Round               int          `json:"round"`
	Role                string       `json:"role"`
	Runner              string       `json:"runner"`
	Model               string       `json:"model"`
	Status              string       `json:"status"`
	CostUSD             float64      `json:"cost_usd"`
	CostAccuracy        CostAccuracy `json:"cost_accuracy,omitempty"`
	DurationMs          int64        `json:"duration_ms"`
	PromptBytes         int64        `json:"prompt_bytes"`
	OutputBytes         int64        `json:"output_bytes"`
	InputTokens         int64        `json:"input_tokens"`
	UncachedInputTokens int64        `json:"uncached_input_tokens"`
	CacheWriteTokens    int64        `json:"cache_write_tokens"`
	CachedTokens        int64        `json:"cached_tokens"`
	OutputTokens        int64        `json:"output_tokens"`
	CtxpackComplete     *bool        `json:"ctxpack_complete,omitempty"`
	NumTurns            *int         `json:"num_turns,omitempty"`
	MaxTurns            *int         `json:"max_turns,omitempty"`
}

// StatsSessions summarizes Review Session outcomes and convergence rounds.
type StatsSessions struct {
	Total     int     `json:"total"`
	Approved  int     `json:"approved"`
	Escalated int     `json:"escalated"`
	Aborted   int     `json:"aborted"`
	AvgRounds float64 `json:"avg_rounds"`
	P95Rounds float64 `json:"p95_rounds"`
}

// StatsLatency aggregates phase and per-role latency metrics.
type StatsLatency struct {
	SnapshotP50Ms       int64         `json:"snapshot_p50_ms"`
	ContextCompileP50Ms int64         `json:"context_compile_p50_ms"`
	TotalCostUSD        float64       `json:"total_cost_usd"`
	ExactCostUSD        float64       `json:"exact_cost_usd"`
	EstimatedCostUSD    float64       `json:"estimated_cost_usd"`
	ByRole              []RoleLatency `json:"by_role"`
}

// RoleLatency summarizes execution reliability, latency, token usage, and cost for one role.
type RoleLatency struct {
	Role                string       `json:"role"`
	Runs                int          `json:"runs"`
	Skipped             int          `json:"skipped"`
	TimeoutRate         float64      `json:"timeout_rate"`
	EnvUnavailableRate  float64      `json:"env_unavailable_rate"`
	SchemaRetryRate     float64      `json:"schema_retry_rate"`
	P50Ms               int64        `json:"p50_ms"`
	P95Ms               int64        `json:"p95_ms"`
	InputTokens         int64        `json:"input_tokens"`
	UncachedInputTokens int64        `json:"uncached_input_tokens"`
	CacheWriteTokens    int64        `json:"cache_write_tokens"`
	CachedTokens        int64        `json:"cached_tokens"`
	OutputTokens        int64        `json:"output_tokens"`
	CostUSD             float64      `json:"cost_usd"`
	CostAccuracy        CostAccuracy `json:"cost_accuracy"`
}

// LensStats summarizes attribution metrics for a single Review Lens.
type LensStats struct {
	Lens                string  `json:"lens"`
	BlockingTotal       int     `json:"blocking_total"`
	Fixed               int     `json:"fixed"`
	UpheldThenFixed     int     `json:"upheld_then_fixed"`
	RebuttalAccepted    int     `json:"rebuttal_accepted"`
	Overruled           int     `json:"overruled"`
	Exempted            int     `json:"exempted"`
	PrecisionAtBlocking float64 `json:"precision_at_blocking"`
}

// PrecedentStats summarizes hit counts for a single Precedent.
type PrecedentStats struct {
	ID      string        `json:"id"`
	Kind    PrecedentKind `json:"kind"`
	Hits    int           `json:"hits"`
	ZeroHit bool          `json:"zero_hit"`
}

// LeadRound1Output is the structured output required from Lead Reviewer on Round 1.
type LeadRound1Output struct {
	NewFindings           []LeadNewFinding    `json:"new_findings"`
	Refutations           []LeadRefutation    `json:"refutations"`
	Merges                []LeadMerge         `json:"merges"`
	SuppressedByPrecedent []SuppressedFinding `json:"suppressed_by_precedent"`
}

// LeadNewFinding describes a normalized Finding proposed by Lead Reviewer in Round 1.
type LeadNewFinding struct {
	Lenses               []string          `json:"lenses"`
	LensTier             string            `json:"lens_tier,omitempty"`
	Severity             FindingSeverity   `json:"severity"`
	File                 string            `json:"file"`
	StartLine            int               `json:"start_line"`
	EndLine              int               `json:"end_line"`
	Title                string            `json:"title"`
	Summary              string            `json:"summary"`
	FailureScenario      string            `json:"failure_scenario"`
	Verdict              LeadVerdict       `json:"verdict"`
	Impact               LeadImpact        `json:"impact"`
	SourceClusterIDs     []string          `json:"source_cluster_ids"`
	SourceHunters        []string          `json:"source_hunters,omitempty"`
	ClusterMaxPriority   *int              `json:"cluster_max_priority,omitempty"`
	ClusterMaxConfidence *float64          `json:"cluster_max_confidence,omitempty"`
	Evidence             string            `json:"evidence"`
	RuleOrSpecRef        string            `json:"rule_or_spec_ref"`
	RequiresVerification bool              `json:"requires_verification"`
	VerificationLevel    VerificationLevel `json:"verification_level"`
}

// LeadRound2Output is the structured output required from Lead Reviewer on Round 2..N.
type LeadRound2Output struct {
	FindingUpdates        []LeadFindingUpdate `json:"finding_updates"`
	DeltaNewFindings      []LeadDeltaFinding  `json:"delta_new_findings"`
	SuppressedByPrecedent []SuppressedFinding `json:"suppressed_by_precedent"`
}

// LeadFindingUpdate reports the Lead Reviewer verdict on an existing Finding.
type LeadFindingUpdate struct {
	FindingID         string                   `json:"finding_id"`
	NextStatus        FindingStatus            `json:"next_status"`
	ReviewerNote      string                   `json:"reviewer_note"`
	NominatePrecedent *LeadPrecedentNomination `json:"nominate_precedent,omitempty"`
}

// LeadDeltaFinding describes a newly introduced Finding emitted during Round 2..N review.
type LeadDeltaFinding struct {
	Lenses               []string          `json:"lenses"`
	LensTier             string            `json:"lens_tier,omitempty"`
	Severity             FindingSeverity   `json:"severity"`
	File                 string            `json:"file"`
	StartLine            int               `json:"start_line"`
	EndLine              int               `json:"end_line"`
	Title                string            `json:"title"`
	Summary              string            `json:"summary"`
	FailureScenario      string            `json:"failure_scenario,omitempty"`
	Priority             *int              `json:"priority,omitempty"`
	Confidence           *float64          `json:"confidence,omitempty"`
	Evidence             string            `json:"evidence"`
	RuleOrSpecRef        string            `json:"rule_or_spec_ref"`
	RequiresVerification bool              `json:"requires_verification"`
	VerificationLevel    VerificationLevel `json:"verification_level"`
	IsDownstreamBreakage bool              `json:"is_downstream_breakage"`
}

// LeadPrecedentNomination proposes a candidate Precedent distilled from a Finding resolution.
type LeadPrecedentNomination struct {
	SuggestedID    string        `json:"suggested_id"`
	Kind           PrecedentKind `json:"kind"`
	SuggestedScope []string      `json:"suggested_scope"`
	Rationale      string        `json:"rationale"`
}

// CostAccuracy describes how trustworthy a computed invocation cost is.
type CostAccuracy string

const (
	// CostAccuracyExact indicates a public API list price or explicit user pricing override.
	CostAccuracyExact CostAccuracy = "exact"
	// CostAccuracyEstimated indicates a tier reference price for subscription/Credits backends.
	CostAccuracyEstimated CostAccuracy = "estimated"
)

// TokenUsage records four-bucket input/output token counts, turns, and cost reported by a Runner.
type TokenUsage struct {
	InputTokens         int64        `json:"input_tokens"`
	UncachedInputTokens int64        `json:"uncached_input_tokens,omitempty"`
	CacheWriteTokens    int64        `json:"cache_write_tokens,omitempty"`
	CachedInputTokens   int64        `json:"cached_tokens,omitempty"`
	OutputTokens        int64        `json:"output_tokens"`
	NumTurns            int          `json:"num_turns,omitempty"`
	CostUSD             float64      `json:"cost_usd,omitempty"`
	CostAccuracy        CostAccuracy `json:"cost_accuracy,omitempty"`
}

// ReasoningEffort is the internal (non-configurable) reasoning level scheduled
// per role and translated by each Runner into CLI-specific flags.
type ReasoningEffort string

const (
	// ReasoningEffortLow maps to low reasoning effort for lightweight grader calls.
	ReasoningEffortLow ReasoningEffort = "low"
	// ReasoningEffortNone disables reasoning/thinking when explicitly scheduled (reserved for future tuning).
	ReasoningEffortNone ReasoningEffort = "none"
	// ReasoningEffortMedium enables moderate reasoning for routine arbitration and custom lenses.
	ReasoningEffortMedium ReasoningEffort = "medium"
	// ReasoningEffortHigh enables deep reasoning for built-in lenses and adversarial review.
	ReasoningEffortHigh ReasoningEffort = "high"
	// ReasoningEffortXHigh enables extra-high reasoning depth on supported runners.
	ReasoningEffortXHigh ReasoningEffort = "xhigh"
)

// ReviewTier selects single-hunter (base) vs cross-family dual-hunter (plus) execution.
type ReviewTier string

const (
	// ReviewTierBase runs a single primary heavy hunter per heavy LCU.
	ReviewTierBase ReviewTier = "base"
	// ReviewTierPlus runs cross-family hunters concurrently on each heavy LCU.
	ReviewTierPlus ReviewTier = "plus"
)

// Valid reports whether t is empty (unset) or a recognized ReviewTier.
func (t ReviewTier) Valid() bool {
	switch t {
	case "", ReviewTierBase, ReviewTierPlus:
		return true
	default:
		return false
	}
}

// Runner executes a single headless Review Lens or Lead Reviewer invocation.
type Runner interface {
	Run(ctx context.Context, req RunRequest) (RunResult, error)
}

// EphemeralExecCapable is optionally implemented by Runners that can enforce
// SandboxEphemeralWorktreeExec natively. Runners that do not implement it are
// assumed capable; read-only CLI runners such as qodercli return false.
type EphemeralExecCapable interface {
	SupportsEphemeralWorktreeExec() bool
}

// SupportsEphemeralWorktreeExec reports whether r can safely enforce an
// ephemeral worktree execution sandbox.
func SupportsEphemeralWorktreeExec(r Runner) bool {
	if r == nil {
		return false
	}
	if capable, ok := r.(EphemeralExecCapable); ok {
		return capable.SupportsEphemeralWorktreeExec()
	}
	return true
}

// RunRequest describes one invocation sent to an external Agent CLI runner.
type RunRequest struct {
	Role               string
	WorkDir            string
	SandboxMode        SandboxMode
	ReadOnlyDirs       []string
	Prompt             string
	JSONSchema         string
	ResumeToken        string
	Model              string
	Effort             ReasoningEffort
	MaxTurns           int
	DisableTools       bool
	Timeout            time.Duration
	Ephemeral          bool
	CleanOrphanRetry   bool
	StructuredMaxTurns int
}

// ConversationCleaner is optionally implemented by Runners whose headless CLI
// persists conversations locally (such as agy) and supports deleting retired IDs.
type ConversationCleaner interface {
	CleanConversations(ctx context.Context, ids []string) error
}

// SessionConversationCleaner is optionally implemented by ReviewOrchestrator
// implementations to clean retired Lead Reviewer conversation IDs when
// session.keep_runner_sessions is false.
type SessionConversationCleaner interface {
	CleanSessionConversations(ctx context.Context, ids []string)
}

// RunResult captures the raw output and telemetry metadata returned by a Runner.
type RunResult struct {
	Output      string
	JSON        []byte
	ResumeToken string
	Tokens      TokenUsage
	Duration    time.Duration
}

// Round1Request carries inputs for initial Review Lens Wave Sweep fan-out and Lead Reviewer arbitration.
type Round1Request struct {
	RepoRoot                 string
	SessionID                string
	Round                    int
	BaseRef                  string
	TreeSHA                  string
	BaseTreeSHA              string
	NetDiff                  string
	PatchPath                string
	SpecPath                 string
	ChangedFiles             []string
	NoExecVerify             bool
	NoCache                  bool
	Style                    bool
	Tier                     ReviewTier
	PriorInputTokens         int64
	MaxInputTokens           int64
	DisablePlusAutoDiscovery bool
	StructuredMaxTurns       int
}

// Round1Result carries normalized Round 1 arbitration results.
type Round1Result struct {
	Output              LeadRound1Output
	LensRuns            []LensRunSummary
	Warnings            []Warning
	ResolvedSpecPath    string
	ResolvedSpecPaths   []string
	ResumeToken         string
	TotalInputTokens    int64
	TotalOutputTokens   int64
	CostUSD             float64
	CostAccuracy        CostAccuracy
	Invocations         []InvocationUsage
	ContextCompileMs    int64
	BudgetExceeded      bool
	BudgetExceededCause string
	StageDiagnostics    *StageDiagnostics `json:"stage_diagnostics,omitempty"`
}

// InvocationUsage records per-call token and cost accounting for a Runner invocation.
type InvocationUsage struct {
	Role         string       `json:"role"`
	Runner       string       `json:"runner"`
	Model        string       `json:"model"`
	InputTokens  int64        `json:"input_tokens"`
	OutputTokens int64        `json:"output_tokens"`
	CostUSD      float64      `json:"cost_usd"`
	CostAccuracy CostAccuracy `json:"cost_accuracy,omitempty"`
	CostKnown    bool         `json:"cost_known"`
	Status       string       `json:"status,omitempty"`
}

// ReplyRoundRequest carries inputs for stateless Round 2..N Lead Reviewer evaluation.
type ReplyRoundRequest struct {
	RepoRoot                   string
	SessionID                  string
	Round                      int
	BaseRef                    string
	TreeSHA                    string
	NetDiff                    string
	DeltaDiff                  string
	PatchPath                  string
	ResolvedSpecPath           string
	ResolvedSpecPaths          []string
	SpecRerunPaths             []string
	SpecDeltaDiff              string
	SpecRerunReport            string
	Findings                   []Finding
	Responses                  []FindingResponse
	ResumeToken                string
	IsFinalCheck               bool
	NoExecVerify               bool
	TestVerifyDiff             string
	FindingTestTouched         map[string]bool
	EmpiricalTestReport        string
	ForceEmpiricalVerification bool
	VerificationOnly           bool
	EmpiricalFailureTargets    []string
	PriorInputTokens           int64
	MaxInputTokens             int64
}

// ReplyRoundResult carries incremental Round 2..N review results.
type ReplyRoundResult struct {
	Output                         LeadRound2Output
	LensRuns                       []LensRunSummary
	Warnings                       []Warning
	SpecRerunReport                string
	ResumeToken                    string
	TotalInputTokens               int64
	TotalOutputTokens              int64
	BudgetExceeded                 bool
	BudgetExceededCause            string
	EmpiricalVerificationPerformed bool
	EmpiricalVerificationPassed    bool
	EmpiricalFailure               bool
	EmpiricalFailureTargets        []string
	PassedScopes                   []string
	FailedScopes                   []string
	UnattributedFailure            bool
}

// ReviewOrchestrator coordinates Review Lens execution and Lead Reviewer arbitration
// across rounds so CLI commands remain decoupled from concrete runner wiring.
type ReviewOrchestrator interface {
	StartRound1(ctx context.Context, req Round1Request) (Round1Result, error)
	ReplyRound(ctx context.Context, req ReplyRoundRequest) (ReplyRoundResult, error)
}
