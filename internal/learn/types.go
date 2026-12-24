// Package learn mines merged pull request discussions and distills scoped,
// human-gated candidate Precedents into CR_HOME candidates/.
package learn

import (
	"context"
	"time"

	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/statefs"
)

const (
	// SourceModeGH indicates PR data was fetched via read-only gh CLI calls.
	SourceModeGH = "gh"
	// SourceModeInputFile indicates PR data was loaded offline from --input JSON.
	SourceModeInputFile = "input_file"

	// DefaultLimit is the default number of merged PRs scanned.
	DefaultLimit = 20
	// MinLimit is the minimum allowed PR scan limit.
	MinLimit = 1
	// MaxLimit is the maximum allowed PR scan limit.
	MaxLimit = 100

	// DefaultGHBinary is the default GitHub CLI binary name.
	DefaultGHBinary = "gh"
	// DefaultTimeout is the default timeout for the distiller Runner invocation.
	DefaultTimeout = 120 * time.Second
)

// PRRecord is the normalized representation of a merged pull request matching
// docs/protocol-and-config-schema.md §4.6.
type PRRecord struct {
	Number       int         `json:"number"        yaml:"number"`
	Title        string      `json:"title"         yaml:"title"`
	Body         string      `json:"body"          yaml:"body"`
	MergedAt     string      `json:"merged_at"     yaml:"merged_at"`
	ChangedFiles []string    `json:"changed_files" yaml:"changed_files"`
	Reviews      []PRReview  `json:"reviews"       yaml:"reviews"`
	Comments     []PRComment `json:"comments"      yaml:"comments"`
	Threads      []PRThread  `json:"threads"       yaml:"threads"`
}

// PRReview represents a top-level pull request review submission.
type PRReview struct {
	Author string `json:"author" yaml:"author"`
	IsBot  bool   `json:"is_bot" yaml:"is_bot"`
	State  string `json:"state"  yaml:"state"`
	Body   string `json:"body"   yaml:"body"`
}

// PRComment represents a top-level pull request conversation comment.
type PRComment struct {
	Author string `json:"author" yaml:"author"`
	IsBot  bool   `json:"is_bot" yaml:"is_bot"`
	Body   string `json:"body"   yaml:"body"`
}

// PRThread represents an inline diff review comment thread entry.
type PRThread struct {
	Author   string `json:"author"    yaml:"author"`
	IsBot    bool   `json:"is_bot"    yaml:"is_bot"`
	Path     string `json:"path"      yaml:"path"`
	DiffHunk string `json:"diff_hunk" yaml:"diff_hunk"`
	Body     string `json:"body"      yaml:"body"`
	URL      string `json:"url"       yaml:"url"`
}

// Options configures a single PR mining and distillation run.
type Options struct {
	RepoRoot           string
	StateRoot          *statefs.RepoRoot
	Limit              int
	Since              string
	Repo               string
	InputPath          string
	Runner             protocol.Runner
	Model              string
	Timeout            time.Duration
	DryRun             bool
	KeepRunnerSessions bool
	GHBin              string
	RunCmd             func(ctx context.Context, name string, args ...string) ([]byte, error)
	Now                func() time.Time
}

// DistillOutput is the strict JSON payload returned by the distiller Runner.
type DistillOutput struct {
	Candidates []DistillCandidate `json:"candidates"`
}

// DistillCandidate is a single candidate rule or exemption proposed by the distiller.
type DistillCandidate struct {
	SuggestedID     string                   `json:"suggested_id"`
	Kind            protocol.PrecedentKind   `json:"kind"`
	Scope           []string                 `json:"scope"`
	Title           string                   `json:"title"`
	Principle       string                   `json:"principle"`
	Rationale       string                   `json:"rationale"`
	GoodExample     string                   `json:"good_example"`
	EnforcementHint protocol.EnforcementHint `json:"enforcement_hint"`
	SourcePRs       []int                    `json:"source_prs"`
}

// CandidateSummary describes one drafted (or dry-run previewed) candidate in Summary.
type CandidateSummary struct {
	ID              string                   `json:"id"`
	Kind            protocol.PrecedentKind   `json:"kind"`
	Scope           []string                 `json:"scope"`
	Title           string                   `json:"title"`
	EnforcementHint protocol.EnforcementHint `json:"enforcement_hint"`
	GoodExample     string                   `json:"good_example"`
	Source          string                   `json:"source"`
	Path            string                   `json:"path"`
	SourcePRs       []int                    `json:"source_prs"`
}

// Summary is the structured output emitted by cr learn --json.
type Summary struct {
	SchemaVersion     int                `json:"schema_version"`
	SourceMode        string             `json:"source_mode"`
	PRsScanned        int                `json:"prs_scanned"`
	ThreadsTotal      int                `json:"threads_total"`
	ThreadsFiltered   int                `json:"threads_filtered"`
	DryRun            bool               `json:"dry_run"`
	Candidates        []CandidateSummary `json:"candidates"`
	SkippedDuplicates []string           `json:"skipped_duplicates"`
}
