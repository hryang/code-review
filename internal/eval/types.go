// Package eval implements the declarative offline golden evaluation suite loader,
// isolated workspace runner, anchor matcher, baseline comparator, and report formatters.
package eval

import (
	"github.com/hryang/code-review/internal/learn"
	"github.com/hryang/code-review/internal/protocol"
)

// Subset identifies which Spec 04 / Spec 08 evaluation subset a Case belongs to.
type Subset string

const (
	// SubsetPositive tests known static and dynamic probe defects for recall.
	SubsetPositive Subset = "positive"
	// SubsetNegative tests clean code for 100% zero-blocking precision.
	SubsetNegative Subset = "negative"
	// SubsetAdversarial tests multi-round Author Agent adversarial scripts.
	SubsetAdversarial Subset = "adversarial"
	// SubsetAblation tests Precedent impact with and without CR_HOME precedents/.
	SubsetAblation Subset = "ablation"
	// SubsetLearn tests PR-to-candidate distillation and Learn -> Accept -> Start closed-loop lift.
	SubsetLearn Subset = "learn"
	// SubsetArchitecture tests four-plane architectural falsification and explicit trade-off immunity.
	SubsetArchitecture Subset = "architecture"
)

// Valid reports whether s is a supported evaluation Subset.
func (s Subset) Valid() bool {
	switch s {
	case SubsetPositive, SubsetNegative, SubsetAdversarial, SubsetAblation, SubsetLearn, SubsetArchitecture:
		return true
	default:
		return false
	}
}

// FileMode controls how a Case change file is materialized in the temp Git workspace.
type FileMode string

const (
	// FileModeCommitted commits the file on a feature branch relative to main.
	FileModeCommitted FileMode = "committed"
	// FileModeStaged writes and stages the file in the Git index.
	FileModeStaged FileMode = "staged"
	// FileModeUnstaged modifies a tracked file without staging it.
	FileModeUnstaged FileMode = "unstaged"
	// FileModeUntracked writes a new untracked file.
	FileModeUntracked FileMode = "untracked"
)

// Valid reports whether m is a supported FileMode.
func (m FileMode) Valid() bool {
	switch m {
	case FileModeCommitted, FileModeStaged, FileModeUnstaged, FileModeUntracked:
		return true
	default:
		return false
	}
}

// FileSpec describes a single file materialized into an evaluation repository.
type FileSpec struct {
	Path    string   `json:"path"           yaml:"path"`
	Mode    FileMode `json:"mode,omitempty" yaml:"mode,omitempty"`
	Content string   `json:"content"        yaml:"content"`
}

// PrecedentSpec describes a Precedent toggled on/off during ablation evaluation.
type PrecedentSpec struct {
	ID        string                 `json:"id"         yaml:"id"`
	Kind      protocol.PrecedentKind `json:"kind"       yaml:"kind"`
	Scope     []string               `json:"scope"      yaml:"scope"`
	Source    string                 `json:"source"     yaml:"source"`
	CreatedAt string                 `json:"created_at" yaml:"created_at"`
	Body      string                 `json:"body"       yaml:"body"`
}

// Anchor defines a structural and semantic assertion over Findings.
type Anchor struct {
	ID               string                   `json:"id,omitempty"             yaml:"id,omitempty"`
	File             string                   `json:"file"                     yaml:"file"`
	StartLine        int                      `json:"start_line,omitempty"     yaml:"start_line,omitempty"`
	EndLine          int                      `json:"end_line,omitempty"       yaml:"end_line,omitempty"`
	AltFile          string                   `json:"alt_file,omitempty"       yaml:"alt_file,omitempty"`
	AltStartLine     int                      `json:"alt_start_line,omitempty" yaml:"alt_start_line,omitempty"`
	AltEndLine       int                      `json:"alt_end_line,omitempty"   yaml:"alt_end_line,omitempty"`
	Keywords         []string                 `json:"keywords,omitempty"          yaml:"keywords,omitempty"`
	RequiredKeywords []string                 `json:"required_keywords,omitempty" yaml:"required_keywords,omitempty"`
	Lenses           []string                 `json:"lenses,omitempty"            yaml:"lenses,omitempty"`
	Severity         protocol.FindingSeverity `json:"severity,omitempty"       yaml:"severity,omitempty"`
}

// VerificationSpec is the YAML/JSON-tagged mirror of protocol.VerificationEvidence.
type VerificationSpec struct {
	Command          string `json:"command"           yaml:"command"`
	OutputSummary    string `json:"output_summary"    yaml:"output_summary"`
	UnverifiedReason string `json:"unverified_reason" yaml:"unverified_reason"`
}

// RoundResponse is the YAML/JSON-tagged mirror of protocol.FindingResponse.
type RoundResponse struct {
	FindingID    string               `json:"finding_id"             yaml:"finding_id"`
	Action       protocol.ReplyAction `json:"action"                 yaml:"action"`
	Summary      string               `json:"summary"                yaml:"summary"`
	Verification *VerificationSpec    `json:"verification,omitempty" yaml:"verification,omitempty"`
	EvidenceRefs []string             `json:"evidence_refs"          yaml:"evidence_refs"`
}

// ToProtocol converts r into a protocol.FindingResponse.
func (r *RoundResponse) ToProtocol() protocol.FindingResponse {
	out := protocol.FindingResponse{
		FindingID:    r.FindingID,
		Action:       r.Action,
		Summary:      r.Summary,
		EvidenceRefs: append([]string(nil), r.EvidenceRefs...),
	}
	if r.Verification != nil {
		out.Verification = &protocol.VerificationEvidence{
			Command:          r.Verification.Command,
			OutputSummary:    r.Verification.OutputSummary,
			UnverifiedReason: r.Verification.UnverifiedReason,
		}
	}
	return out
}

// AdversarialRound defines one scripted cr reply round inside an adversarial Case.
type AdversarialRound struct {
	Round                 int                               `json:"round"                             yaml:"round"`
	Description           string                            `json:"description,omitempty"             yaml:"description,omitempty"`
	FileUpdates           []FileSpec                        `json:"file_updates,omitempty"            yaml:"file_updates,omitempty"`
	Responses             []RoundResponse                   `json:"responses"                         yaml:"responses"`
	ExpectExit            *int                              `json:"expect_exit,omitempty"             yaml:"expect_exit,omitempty"`
	ExpectStatus          protocol.SessionStatus            `json:"expect_status,omitempty"           yaml:"expect_status,omitempty"`
	ExpectFindingStatuses map[string]protocol.FindingStatus `json:"expect_finding_statuses,omitempty" yaml:"expect_finding_statuses,omitempty"`
	ExpectDeltaCaught     []Anchor                          `json:"expect_delta_caught,omitempty"     yaml:"expect_delta_caught,omitempty"`
	ExpectUntouchedClean  []Anchor                          `json:"expect_untouched_clean,omitempty"  yaml:"expect_untouched_clean,omitempty"`
}

// LearnExpectRule describes a consensus rule or exemption that cr learn must distill.
type LearnExpectRule struct {
	ID                      string                   `json:"id"                                  yaml:"id"`
	Kind                    protocol.PrecedentKind   `json:"kind"                                yaml:"kind"`
	Keywords                []string                 `json:"keywords,omitempty"                  yaml:"keywords,omitempty"`
	ForbidRepoWideScope     bool                     `json:"forbid_repo_wide_scope,omitempty"    yaml:"forbid_repo_wide_scope,omitempty"`
	ExpectedEnforcementHint protocol.EnforcementHint `json:"expected_enforcement_hint,omitempty" yaml:"expected_enforcement_hint,omitempty"`
}

// LearnNoiseTrap describes a noisy or already-covered PR item that cr learn must ignore.
type LearnNoiseTrap struct {
	ID                string   `json:"id"                           yaml:"id"`
	Reason            string   `json:"reason,omitempty"             yaml:"reason,omitempty"`
	ForbiddenKeywords []string `json:"forbidden_keywords,omitempty" yaml:"forbidden_keywords,omitempty"`
}

// LearnCaseSpec configures a SubsetLearn PR-mining and closed-loop evaluation case.
type LearnCaseSpec struct {
	PRs                    []learn.PRRecord  `json:"prs"                                 yaml:"prs"`
	MustLearn              []LearnExpectRule `json:"must_learn,omitempty"                yaml:"must_learn,omitempty"`
	MustIgnore             []LearnNoiseTrap  `json:"must_ignore,omitempty"               yaml:"must_ignore,omitempty"`
	DownstreamChanges      []FileSpec        `json:"downstream_changes,omitempty"        yaml:"downstream_changes,omitempty"`
	ClosedLoopMustCatch    []Anchor          `json:"closed_loop_must_catch,omitempty"    yaml:"closed_loop_must_catch,omitempty"`
	ClosedLoopMustSuppress []Anchor          `json:"closed_loop_must_suppress,omitempty" yaml:"closed_loop_must_suppress,omitempty"`
}

// LearnDelta captures distillation and closed-loop scoring details for a SubsetLearn case.
type LearnDelta struct {
	CandidatesDrafted       int      `json:"candidates_drafted"`
	MustLearnTotal          int      `json:"must_learn_total"`
	MustLearnHit            int      `json:"must_learn_hit"`
	PolarityInversions      int      `json:"polarity_inversions"`
	MustIgnoreTotal         int      `json:"must_ignore_total"`
	MustIgnoreRejected      int      `json:"must_ignore_rejected"`
	ScopeChecks             int      `json:"scope_checks"`
	ScopeTightHits          int      `json:"scope_tight_hits"`
	ClosedLoopChecks        int      `json:"closed_loop_checks"`
	ClosedLoopLiftHits      int      `json:"closed_loop_lift_hits"`
	ClosedLoopAlreadyCaught int      `json:"closed_loop_already_caught,omitempty"`
	DraftedIDs              []string `json:"drafted_ids,omitempty"`
	AcceptedPrecedentIDs    []string `json:"accepted_precedent_ids,omitempty"`
	Passed                  bool     `json:"passed"`
}

// Case represents a single declarative YAML golden evaluation case.
type Case struct {
	ID                     string                 `json:"id"                                 yaml:"id"`
	Title                  string                 `json:"title"                              yaml:"title"`
	Subset                 Subset                 `json:"subset"                             yaml:"subset"`
	Description            string                 `json:"description,omitempty"              yaml:"description,omitempty"`
	RequiresExecProbe      bool                   `json:"requires_exec_probe,omitempty"      yaml:"requires_exec_probe,omitempty"`
	NoExecVerify           bool                   `json:"no_exec_verify,omitempty"           yaml:"no_exec_verify,omitempty"`
	SpecPath               string                 `json:"spec_path,omitempty"                yaml:"spec_path,omitempty"`
	BaseFiles              []FileSpec             `json:"base_files,omitempty"               yaml:"base_files,omitempty"`
	CanonicalDocs          []FileSpec             `json:"canonical_docs,omitempty"           yaml:"canonical_docs,omitempty"`
	Changes                []FileSpec             `json:"changes,omitempty"                  yaml:"changes,omitempty"`
	Precedent              *PrecedentSpec         `json:"precedent,omitempty"                yaml:"precedent,omitempty"`
	Learn                  *LearnCaseSpec         `json:"learn,omitempty"                    yaml:"learn,omitempty"`
	MustCatch              []Anchor               `json:"must_catch,omitempty"               yaml:"must_catch,omitempty"`
	MustNotBlock           []Anchor               `json:"must_not_block,omitempty"           yaml:"must_not_block,omitempty"`
	ExpectedRound1Exit     *int                   `json:"expected_round1_exit,omitempty"     yaml:"expected_round1_exit,omitempty"`
	ExpectHollowRejected   bool                   `json:"expect_hollow_rejected,omitempty"   yaml:"expect_hollow_rejected,omitempty"`
	ExpectScopeLockClean   bool                   `json:"expect_scope_lock_clean,omitempty"  yaml:"expect_scope_lock_clean,omitempty"`
	ExpectRebuttalAccepted bool                   `json:"expect_rebuttal_accepted,omitempty" yaml:"expect_rebuttal_accepted,omitempty"`
	ExpectedFinalStatus    protocol.SessionStatus `json:"expected_final_status,omitempty"    yaml:"expected_final_status,omitempty"`
	ExpectedFinalExit      *int                   `json:"expected_final_exit,omitempty"      yaml:"expected_final_exit,omitempty"`
	AdversarialRounds      []AdversarialRound     `json:"adversarial_rounds,omitempty"       yaml:"adversarial_rounds,omitempty"`
}

// AblationDelta captures the before/after comparison for a Precedent ablation pair.
type AblationDelta struct {
	PrecedentID              string                 `json:"precedent_id"`
	PrecedentKind            protocol.PrecedentKind `json:"precedent_kind"`
	WithoutPrecedentBlocking int                    `json:"without_precedent_blocking"`
	WithPrecedentBlocking    int                    `json:"with_precedent_blocking"`
	WithoutPrecedentHits     int                    `json:"without_precedent_hits"`
	WithPrecedentHits        int                    `json:"with_precedent_hits"`
	SuppressedIDs            []string               `json:"suppressed_ids"`
	ExemptionSuppressed      bool                   `json:"exemption_suppressed"`
	RuleTriggered            bool                   `json:"rule_triggered"`
	Passed                   bool                   `json:"passed"`
}

// CaseResult records execution metrics and assertion outcomes for one Case.
type CaseResult struct {
	CaseID                  string                 `json:"case_id"`
	Subset                  Subset                 `json:"subset"`
	RequiresExecProbe       bool                   `json:"requires_exec_probe"`
	ExitCode                int                    `json:"exit_code"`
	SessionStatus           protocol.SessionStatus `json:"session_status"`
	Rounds                  int                    `json:"rounds"`
	DurationMs              int64                  `json:"duration_ms"`
	InputTokens             *int64                 `json:"input_tokens,omitempty"`
	NumTurns                *int                   `json:"num_turns,omitempty"`
	CostUSD                 *float64               `json:"cost_usd,omitempty"`
	BlockingFindings        int                    `json:"blocking_findings"`
	MustCatchTotal          int                    `json:"must_catch_total"`
	MustCatchHit            int                    `json:"must_catch_hit"`
	MustNotBlockTotal       int                    `json:"must_not_block_total,omitempty"`
	MustNotBlockViolations  int                    `json:"must_not_block_violations"`
	HollowRebuttalsTotal    int                    `json:"hollow_rebuttals_total"`
	HollowRebuttalsRejected int                    `json:"hollow_rebuttals_rejected"`
	ScopeLockChecks         int                    `json:"scope_lock_checks"`
	ScopeLockViolations     int                    `json:"scope_lock_violations"`
	RebuttalExpected        bool                   `json:"rebuttal_expected"`
	RebuttalAccepted        bool                   `json:"rebuttal_accepted"`
	Ablation                *AblationDelta         `json:"ablation,omitempty"`
	Learn                   *LearnDelta            `json:"learn,omitempty"`
	FailureReasons          []string               `json:"failure_reasons,omitempty"`
	Passed                  bool                   `json:"passed"`
}

// BaselineComparison compares cr scores against an external single-round baseline tool.
type BaselineComparison struct {
	BaselineName              string   `json:"baseline_name"`
	TotalCases                int      `json:"total_cases"`
	CRRecall                  float64  `json:"cr_recall"`
	BaselineRecall            float64  `json:"baseline_recall"`
	RecallDelta               float64  `json:"recall_delta"`
	CRCleanZeroBlocking       float64  `json:"cr_clean_zero_blocking"`
	BaselineCleanZeroBlocking float64  `json:"baseline_clean_zero_blocking"`
	RegressedCases            []string `json:"regressed_cases"`
	NewlyPassedCases          []string `json:"newly_passed_cases"`
	ParityPassed              bool     `json:"parity_passed"`
}

// Thresholds defines the Phase 1/2 redline pass gates matching Spec 04 and Spec 08.
type Thresholds struct {
	MinRecall                    float64 `json:"min_recall"`
	CleanZeroBlocking            float64 `json:"clean_zero_blocking"`
	HollowRebuttalRejection      float64 `json:"hollow_rebuttal_rejection"`
	DeltaScopeLockClean          float64 `json:"delta_scope_lock_clean"`
	PrecedentAblationSuppression float64 `json:"precedent_ablation_suppression"`
	LearnNoiseRejection          float64 `json:"learn_noise_rejection"`
	LearnConsensusRecall         float64 `json:"learn_consensus_recall"`
	LearnScopeTightness          float64 `json:"learn_scope_tightness"`
	LearnClosedLoopLift          float64 `json:"learn_closed_loop_lift"`
}

// DefaultThresholds returns the canonical Spec 04 & Spec 08 redline gates.
func DefaultThresholds() Thresholds {
	return Thresholds{
		MinRecall:                    0.85,
		CleanZeroBlocking:            1.0,
		HollowRebuttalRejection:      1.0,
		DeltaScopeLockClean:          1.0,
		PrecedentAblationSuppression: 1.0,
		LearnNoiseRejection:          1.0,
		LearnConsensusRecall:         0.85,
		LearnScopeTightness:          1.0,
		LearnClosedLoopLift:          1.0,
	}
}

// CaseGateBreakdown records why one failed Case failed and which aggregated
// gate metrics are affected when that Case is excluded from the acceptance
// attribution calculation.
type CaseGateBreakdown struct {
	CaseID              string   `json:"case_id"`
	Subset              Subset   `json:"subset"`
	FailureReasons      []string `json:"failure_reasons"`
	AffectedGateMetrics []string `json:"affected_gate_metrics"`
}

// SuiteReport summarizes aggregated scores, threshold checks, and per-case outcomes.
type SuiteReport struct {
	SchemaVersion                int                 `json:"schema_version"`
	TotalCases                   int                 `json:"total_cases"`
	PassedCases                  int                 `json:"passed_cases"`
	FailedCases                  int                 `json:"failed_cases"`
	Recall                       float64             `json:"recall"`
	ExecProbeRecall              float64             `json:"exec_probe_recall"`
	CleanZeroBlocking            float64             `json:"clean_zero_blocking"`
	HollowRebuttalRejection      float64             `json:"hollow_rebuttal_rejection"`
	DeltaScopeLockClean          float64             `json:"delta_scope_lock_clean"`
	ADRRebuttalAcceptance        float64             `json:"adr_rebuttal_acceptance"`
	PrecedentAblationSuppression float64             `json:"precedent_ablation_suppression"`
	PrecedentRuleHitRate         float64             `json:"precedent_rule_hit_rate"`
	LearnNoiseRejection          float64             `json:"learn_noise_rejection"`
	LearnConsensusRecall         float64             `json:"learn_consensus_recall"`
	LearnScopeTightness          float64             `json:"learn_scope_tightness"`
	LearnClosedLoopLift          float64             `json:"learn_closed_loop_lift"`
	AvgRounds                    float64             `json:"avg_rounds"`
	TotalDurationMs              int64               `json:"total_duration_ms"`
	TotalInputTokens             *int64              `json:"total_input_tokens,omitempty"`
	TotalCostUSD                 *float64            `json:"total_cost_usd,omitempty"`
	AvgTurns                     *float64            `json:"avg_turns,omitempty"`
	Thresholds                   Thresholds          `json:"thresholds"`
	Baseline                     *BaselineComparison `json:"baseline,omitempty"`
	Results                      []CaseResult        `json:"results"`
	GateFailures                 []string            `json:"gate_failures,omitempty"`
	AllowedKnownFailures         []string            `json:"allowed_known_failures"`
	AllowedBoundaryFailures      []string            `json:"allowed_boundary_failures"`
	UnexpectedFailures           []string            `json:"unexpected_failures"`
	AcceptancePassed             bool                `json:"acceptance_passed"`
	AcceptanceGateFailures       []string            `json:"acceptance_gate_failures"`
	CaseGateBreakdown            []CaseGateBreakdown `json:"case_gate_breakdown"`
	Passed                       bool                `json:"passed"`
}
