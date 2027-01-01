package protocol

// LeadVerdict is the tri-state falsifier verdict for a surviving Round 1 finding.
type LeadVerdict string

const (
	// VerdictConfirmed indicates the failure path is concretely reachable.
	VerdictConfirmed LeadVerdict = "confirmed"
	// VerdictPlausible indicates the unguarded mechanism exists but trigger depends on runtime conditions.
	VerdictPlausible LeadVerdict = "plausible"
)

// Valid reports whether v is a recognized LeadVerdict.
func (v LeadVerdict) Valid() bool {
	return v == VerdictConfirmed || v == VerdictPlausible
}

// LeadImpact classifies the consequence of a surviving finding.
type LeadImpact string

const (
	// ImpactCrash is a crash or panic consequence.
	ImpactCrash LeadImpact = "crash"
	// ImpactDataLoss is data loss or corruption.
	ImpactDataLoss LeadImpact = "data_loss"
	// ImpactSecurity is a security vulnerability.
	ImpactSecurity LeadImpact = "security"
	// ImpactCorrectness is a behavioral correctness defect.
	ImpactCorrectness LeadImpact = "correctness"
	// ImpactMaintainability is a maintainability defect.
	ImpactMaintainability LeadImpact = "maintainability"
)

// Valid reports whether i is a recognized LeadImpact.
func (i LeadImpact) Valid() bool {
	switch i {
	case ImpactCrash, ImpactDataLoss, ImpactSecurity, ImpactCorrectness, ImpactMaintainability:
		return true
	default:
		return false
	}
}

// RefutationBasis records why the falsifier dropped an input cluster.
type RefutationBasis string

const (
	// RefutationBasisGuardLine cites a concrete source guard line.
	RefutationBasisGuardLine RefutationBasis = "guard_line"
	// RefutationBasisTypeGuarantee cites a type-level guarantee.
	RefutationBasisTypeGuarantee RefutationBasis = "type_guarantee"
	// RefutationBasisADRQuote cites an unchanged ADR/Spec trade-off line.
	RefutationBasisADRQuote RefutationBasis = "adr_quote"
	// RefutationBasisNoMechanism marks pure speculation with no code mechanism.
	RefutationBasisNoMechanism RefutationBasis = "no_mechanism"
)

// Valid reports whether b is a recognized RefutationBasis.
func (b RefutationBasis) Valid() bool {
	switch b {
	case RefutationBasisGuardLine, RefutationBasisTypeGuarantee, RefutationBasisADRQuote, RefutationBasisNoMechanism:
		return true
	default:
		return false
	}
}

// LeadRefutation records a dropped input cluster with its evidence basis.
type LeadRefutation struct {
	ClusterID string          `json:"cluster_id"`
	File      string          `json:"file"`
	StartLine int             `json:"start_line"`
	EndLine   int             `json:"end_line"`
	Title     string          `json:"title"`
	Reason    string          `json:"reason"`
	Basis     RefutationBasis `json:"basis"`
	GuardRef  string          `json:"guard_ref"`
}

// LeadMerge records a same-root-cause merge declaration.
type LeadMerge struct {
	TargetClusterID  string   `json:"target_cluster_id"`
	TargetTitle      string   `json:"target_title"`
	SourceClusterIDs []string `json:"source_cluster_ids"`
	MechanismSame    bool     `json:"mechanism_same"`
	TriggerSame      bool     `json:"trigger_same"`
	FixSame          bool     `json:"fix_same"`
}

// Stage2ADroppedEntry records one Stage 2a gate drop.
type Stage2ADroppedEntry struct {
	File           string `json:"file"`
	Line           int    `json:"line"`
	CandidateCount int    `json:"candidate_count"`
	Reason         string `json:"reason"`
	PrecedentID    string `json:"precedent_id,omitempty"`
}

// Stage2BDroppedEntry records one refuted Stage 2b cluster.
type Stage2BDroppedEntry struct {
	ClusterID      string `json:"cluster_id"`
	File           string `json:"file"`
	Line           int    `json:"line"`
	CandidateCount int    `json:"candidate_count"`
	Reason         string `json:"reason"`
	GuardRef       string `json:"guard_ref,omitempty"`
}

// Stage2BMergedEntry records one Stage 2b merge declaration.
type Stage2BMergedEntry struct {
	SourceClusterIDs []string `json:"source_cluster_ids"`
	TargetClusterID  string   `json:"target_cluster_id"`
	TargetTitle      string   `json:"target_title"`
	CandidateCount   int      `json:"candidate_count"`
	Reason           string   `json:"reason"`
}

// Stage2BSuppressedEntry records one Stage 2b precedent suppression.
type Stage2BSuppressedEntry struct {
	ClusterID      string `json:"cluster_id"`
	PrecedentID    string `json:"precedent_id,omitempty"`
	File           string `json:"file,omitempty"`
	Line           int    `json:"line,omitempty"`
	CandidateCount int    `json:"candidate_count"`
	Reason         string `json:"reason,omitempty"`
}

// AdvisoryTrimmedEntry records one active advisory removed by session-level capping.
type AdvisoryTrimmedEntry struct {
	File   string `json:"file"`
	Line   int    `json:"line"`
	Title  string `json:"title,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// StageDiagnostics captures bounded zero-token Stage 1/2a/2b funnel diagnostics.
type StageDiagnostics struct {
	SchemaVersion               int                      `json:"schema_version"`
	Truncated                   bool                     `json:"truncated"`
	Stage1Candidates            int                      `json:"stage1_candidates"`
	Stage2ADroppedCount         int                      `json:"stage2a_dropped_count"`
	Stage2ASurvivingCandidates  int                      `json:"stage2a_surviving_candidates"`
	Stage2AClusters             int                      `json:"stage2a_clusters"`
	Stage2SyntheticClusters     int                      `json:"stage2_synthetic_clusters"`
	Stage2SyntheticCandidates   int                      `json:"stage2_synthetic_candidates"`
	Stage2ADropped              []Stage2ADroppedEntry    `json:"stage2a_dropped"`
	Stage2BRefutedClusters      int                      `json:"stage2b_refuted_clusters"`
	Stage2BRefutedCandidates    int                      `json:"stage2b_refuted_candidates"`
	Stage2BMergedClusters       int                      `json:"stage2b_merged_clusters"`
	Stage2BMergedCandidates     int                      `json:"stage2b_merged_candidates"`
	Stage2BSuppressedClusters   int                      `json:"stage2b_suppressed_clusters"`
	Stage2BSuppressedCandidates int                      `json:"stage2b_suppressed_candidates"`
	Stage2BKeptClusters         int                      `json:"stage2b_kept_clusters"`
	Stage2BKeptCandidates       int                      `json:"stage2b_kept_candidates"`
	Stage2BDropped              []Stage2BDroppedEntry    `json:"stage2b_dropped"`
	Stage2BMerged               []Stage2BMergedEntry     `json:"stage2b_merged"`
	Stage2BSuppressed           []Stage2BSuppressedEntry `json:"stage2b_suppressed"`
	AdvisoryTrimmedFindings     int                      `json:"advisory_trimmed_findings"`
	AdvisoryTrimmed             []AdvisoryTrimmedEntry   `json:"advisory_trimmed"`
	FinalFindings               int                      `json:"final_findings"`
	FinalKeptFindingsEmitted    int                      `json:"final_kept_findings_emitted"`
}
