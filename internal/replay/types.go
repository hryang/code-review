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
)

var (
	// ErrCaptureNotFound reports that a session has no replay capture directory.
	ErrCaptureNotFound = errors.New("replay capture not found")
	// ErrRoundNotFound reports that a captured replay round does not exist.
	ErrRoundNotFound = errors.New("replay round not found")
)

// LensReport is one redacted raw Review Lens report persisted for offline replay.
type LensReport struct {
	SchemaVersion   int    `json:"schema_version,omitempty"`
	Round           int    `json:"round,omitempty"`
	LensID          string `json:"lens_id"`
	Source          string `json:"source,omitempty"`
	Report          string `json:"report"`
	UnverifiedRetry bool   `json:"unverified_retry,omitempty"`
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
