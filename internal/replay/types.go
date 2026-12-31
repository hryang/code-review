// Package replay implements bounded, redacted, opt-in offline replay capture
// (CR_CAPTURE_REPLAY=1) under a Review Session directory and a pure offline
// reader entry point for zero-token clustering and prompt verification.
package replay

import (
	"encoding/json"
	"errors"
)

const (
	// EnvVar enables replay capture when set to "1". It is intentionally not a
	// config.yaml key.
	EnvVar = "CR_CAPTURE_REPLAY"
	// DirName is the per-session replay capture directory name.
	DirName = "replay"
	// MaxFileBytes is the hard cap for one captured replay artifact (512 KiB).
	MaxFileBytes int64 = 512 * 1024
	// MaxSessionBytes is the hard cap for all replay artifacts in one session (8 MiB).
	MaxSessionBytes int64 = 8 * 1024 * 1024
	// CandidateClustersSnapshotV1 is the legacy embedded R0 candidate cluster format.
	CandidateClustersSnapshotV1 = 1
	// CandidateClustersSnapshotV2 is the top-level deduplicated shared_r0 format.
	CandidateClustersSnapshotV2 = 2
)

var (
	// ErrCaptureNotFound reports that a session has no replay capture directory.
	ErrCaptureNotFound = errors.New("replay capture not found")
	// ErrRoundNotFound reports that a captured replay round does not exist.
	ErrRoundNotFound = errors.New("replay round not found")
)

// LensReport is one redacted raw Review Lens report persisted for offline replay.
type LensReport struct {
	SchemaVersion   int      `json:"schema_version,omitempty"`
	Round           int      `json:"round,omitempty"`
	LensID          string   `json:"lens_id"`
	Source          string   `json:"source,omitempty"`
	Report          string   `json:"report"`
	UnverifiedRetry bool     `json:"unverified_retry,omitempty"`
	ZeroTool        bool     `json:"zero_tool,omitempty"`
	LensTier        string   `json:"lens_tier,omitempty"`
	AbsorbedLenses  []string `json:"absorbed_lenses,omitempty"`
	SecuritySignals []string `json:"security_signals,omitempty"`
}

// LeadExchange pairs one captured Lead Reviewer prompt with its structured output.
type LeadExchange struct {
	Label  string `json:"label,omitempty"`
	Input  string `json:"input"`
	Output string `json:"output"`
}

// RoundBundle aggregates all replay artifacts captured for one Review Session round.
type RoundBundle struct {
	Round             int             `json:"round"`
	LensReports       []LensReport    `json:"lens_reports"`
	CandidateClusters json.RawMessage `json:"candidate_clusters,omitempty"`
	LeadExchanges     []LeadExchange  `json:"lead_exchanges"`
}

// Bundle is the complete offline replay payload for one Review Session.
type Bundle struct {
	SchemaVersion int           `json:"schema_version"`
	SessionID     string        `json:"session_id"`
	Rounds        []RoundBundle `json:"rounds"`
}

// SharedR0Slice is one deduplicated R0 excerpt in a snapshot_version 2
// candidate-clusters.json snapshot.
type SharedR0Slice struct {
	ID        string `json:"id"`
	Path      string `json:"path"`
	Lines     string `json:"lines,omitempty"`
	StartLine int    `json:"start_line,omitempty"`
	EndLine   int    `json:"end_line,omitempty"`
	Form      string `json:"form,omitempty"`
	Truncated bool   `json:"truncated,omitempty"`
	Body      string `json:"body"`
	Effective int    `json:"effective_bytes,omitempty"`
}

// CandidateClusterSnapshotView is the normalized offline view of one candidate
// cluster accepted from either snapshot_version 1 or 2.
type CandidateClusterSnapshotView struct {
	ClusterID         string            `json:"cluster_id"`
	PrimaryPackage    string            `json:"primary_package,omitempty"`
	Candidates        []json.RawMessage `json:"candidates,omitempty"`
	MatchedPrecedents []json.RawMessage `json:"matched_precedents,omitempty"`
	CodeSnippetR0     string            `json:"code_snippet_r0,omitempty"`
	R0Refs            []string          `json:"r0_refs,omitempty"`
	RequiresHeavy     bool              `json:"requires_heavy,omitempty"`
}

// CandidateClustersSnapshot is the normalized offline view of candidate-clusters.json.
// SnapshotVersion reports the source format (1 for embedded v1, 2 for shared_r0 v2).
// For v1 inputs, SharedR0 and R0Refs are synthesized deduplicated views while
// CodeSnippetR0 remains populated for backward-compatible consumers.
type CandidateClustersSnapshot struct {
	SnapshotVersion int                            `json:"snapshot_version,omitempty"`
	Round           int                            `json:"round,omitempty"`
	Funnel          json.RawMessage                `json:"funnel,omitempty"`
	SharedR0        []SharedR0Slice                `json:"shared_r0"`
	Clusters        []CandidateClusterSnapshotView `json:"clusters"`
	Batches         json.RawMessage                `json:"batches,omitempty"`
}
