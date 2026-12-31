// Package bench adapts cr v2 single-pass reviews to the Validation Bench JSON schema.
package bench

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/session"
	"github.com/hryang/code-review/internal/statefs"
)

// Comment matches one entry in the Validation Bench stdout JSON envelope.
type Comment struct {
	FilePath  string `json:"file_path"`
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`
	Severity  string `json:"severity"`
	Body      string `json:"body"`
}

// Output is the strict stdout JSON envelope expected by Validation Bench.
type Output struct {
	Comments []Comment `json:"comments"`
}

// TaskMetadata captures optional metadata decoded from an embedded
// `<!-- validation-bench-task <base64-json> -->` comment in instruction.md.
type TaskMetadata struct {
	BaseCommit  string `json:"base_commit"`
	Title       string `json:"title"`
	Description string `json:"description"`
	PRNumber    int    `json:"pr_number"`
}

// Options configures a single-pass Validation Bench execution.
type Options struct {
	RepoRoot        string
	BaseRef         string
	Tier            protocol.ReviewTier
	InstructionPath string
	ExecVerify      bool
	CRHome          string
	HomeDir         string
	ConfigPath      string
	NoTelemetry     bool
	Orchestrator    protocol.ReviewOrchestrator
	Stderr          io.Writer
	Now             func() time.Time
}

var taskMetaRE = regexp.MustCompile(`<!--\s*validation-bench-task\s+([A-Za-z0-9+/=_-]+)\s*-->`)

// ParseInstruction decodes optional Validation Bench metadata from instructionPath.
func ParseInstruction(instructionPath string) (TaskMetadata, error) {
	trimmed := strings.TrimSpace(instructionPath)
	if trimmed == "" {
		return TaskMetadata{}, nil
	}
	data, err := os.ReadFile(filepath.Clean(trimmed))
	if err != nil {
		return TaskMetadata{}, fmt.Errorf("read instruction file: %w", err)
	}
	match := taskMetaRE.FindSubmatch(data)
	if len(match) != 2 {
		return TaskMetadata{}, nil
	}
	encoded := string(match[1])
	decoded, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		decoded, err = base64.RawStdEncoding.DecodeString(encoded)
		if err != nil {
			return TaskMetadata{}, fmt.Errorf("decode validation-bench-task metadata: %w", err)
		}
	}
	var meta TaskMetadata
	if err := json.Unmarshal(decoded, &meta); err != nil {
		return TaskMetadata{}, fmt.Errorf("parse validation-bench-task JSON: %w", err)
	}
	return meta, nil
}

// Run executes a single-pass cr v2 Round 1 review and maps Findings into Output.
func Run(ctx context.Context, opts *Options) (Output, error) {
	out := Output{Comments: []Comment{}}
	if opts == nil || strings.TrimSpace(opts.RepoRoot) == "" {
		return out, errors.New("repo root is required")
	}
	if opts.Orchestrator == nil {
		return out, errors.New("review orchestrator is required")
	}

	baseRef := strings.TrimSpace(opts.BaseRef)
	if opts.InstructionPath != "" {
		meta, err := ParseInstruction(opts.InstructionPath)
		if err != nil {
			return out, err
		}
		if baseRef == "" && strings.TrimSpace(meta.BaseCommit) != "" {
			baseRef = strings.TrimSpace(meta.BaseCommit)
		}
	}

	tier := opts.Tier
	if !tier.Valid() {
		return out, fmt.Errorf("invalid review tier %q: must be base or plus", tier)
	}

	crHome := strings.TrimSpace(opts.CRHome)
	if crHome == "" {
		tmpHome, err := statefs.NewTempDir("cr-bench-*")
		if err != nil {
			return out, fmt.Errorf("create temp CR_HOME: %w", err)
		}
		defer func() {
			_ = statefs.RemoveTempDir(tmpHome)
		}()
		crHome = tmpHome
	}

	env, err := session.Start(ctx, &session.StartOptions{
		RepoRoot:     filepath.Clean(opts.RepoRoot),
		HomeDir:      opts.HomeDir,
		CRHome:       crHome,
		ConfigPath:   opts.ConfigPath,
		BaseRef:      baseRef,
		NoExecVerify: !opts.ExecVerify,
		NoCache:      true,
		Tier:         tier,
		Orchestrator: opts.Orchestrator,
		NoTelemetry:  opts.NoTelemetry,
		Stderr:       opts.Stderr,
		Now:          opts.Now,
	})
	if err != nil {
		return out, err
	}

	out.Comments = MapFindingsToComments(env.Findings)
	return out, nil
}

// MapFindingsToComments converts protocol Findings into Validation Bench Comments.
func MapFindingsToComments(findings []protocol.Finding) []Comment {
	comments := make([]Comment, 0, len(findings))
	for i := range findings {
		f := &findings[i]
		startLine := max(1, f.StartLine)
		endLine := max(startLine, f.EndLine)
		comments = append(comments, Comment{
			FilePath:  f.File,
			StartLine: startLine,
			EndLine:   endLine,
			Severity:  mapFindingSeverity(f),
			Body:      formatCommentBody(f),
		})
	}
	return comments
}

func mapFindingSeverity(f *protocol.Finding) string {
	if f.Severity != protocol.SeverityBlocking {
		return "P2"
	}
	haystack := strings.ToLower(f.Title + " " + f.Summary)
	for _, kw := range []string{"data loss", "corruption", "crash", "panic", "nil pointer", "vulnerability", "injection", "deadlock", "auth bypass", "rce"} {
		if strings.Contains(haystack, kw) {
			return "P0"
		}
	}
	return "P1"
}

func formatCommentBody(f *protocol.Finding) string {
	var b strings.Builder
	title := strings.TrimSpace(f.Title)
	summary := strings.TrimSpace(f.Summary)
	evidence := strings.TrimSpace(f.Evidence)
	if title != "" {
		b.WriteString("**")
		b.WriteString(title)
		b.WriteString("**")
	}
	if summary != "" {
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString(summary)
	}
	if evidence != "" {
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString("Evidence: ")
		b.WriteString(evidence)
	}
	if b.Len() == 0 {
		return "Review finding reported."
	}
	return b.String()
}
