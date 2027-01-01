// Package bench adapts cr v2 single-pass reviews to the Validation Bench JSON schema.
package bench

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/hryang/code-review/internal/protocol"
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
	Repo         string `json:"repo"`
	PR           int    `json:"pr"`
	BaseSHA      string `json:"base_sha"`
	HeadSHA      string `json:"head_sha"`
	MergeBaseSHA string `json:"merge_base_sha"`
	BaseCommit   string `json:"base_commit"`
	Title        string `json:"title"`
	Description  string `json:"description"`
	PRNumber     int    `json:"pr_number"`
}

// Options configures a single-pass Validation Bench execution.
type Options struct {
	RepoRoot             string
	BaseRef              string
	Tier                 protocol.ReviewTier
	InstructionPath      string
	ExecVerify           bool
	CRHome               string
	HomeDir              string
	ConfigPath           string
	NoTelemetry          bool
	Orchestrator         protocol.ReviewOrchestrator
	Stderr               io.Writer
	Now                  func() time.Time
	Blind                bool
	Hermetic             bool
	KeepSnapshots        bool
	StructuredTurns      int
	Deps                 RuntimeDeps
	GitRemoteURLTemplate string
}

var taskMetaRE = regexp.MustCompile(`<!--\s*validation-bench-task\s+([A-Za-z0-9+/=_\-\s]+?)\s*-->`)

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
	encoded := strings.Map(func(r rune) rune {
		if r == ' ' || r == '\n' || r == '\r' || r == '\t' {
			return -1
		}
		return r
	}, string(match[1]))
	decoded, err := decodeBase64Flexible(encoded)
	if err != nil {
		return TaskMetadata{}, fmt.Errorf("decode validation-bench-task metadata: %w", err)
	}
	var meta TaskMetadata
	if err := json.Unmarshal(decoded, &meta); err != nil {
		return TaskMetadata{}, fmt.Errorf("parse validation-bench-task JSON: %w", err)
	}
	return meta, nil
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
	const (
		maxWindowRunes   = 800
		maxEvidenceRunes = 200
		scenarioLabel    = "Failure scenario: "
		fixLabel         = "Fix: "
		evidenceLabel    = "Evidence: "
	)
	title := strings.TrimSpace(f.Title)
	summaryPrefix, fixTail, hasFix := splitCommentFixTail(strings.TrimSpace(f.Summary))
	failure := strings.TrimSpace(f.FailureScenario)
	evidence := strings.TrimSpace(f.Evidence)

	titleBlock := ""
	if title != "" {
		titleBlock = "**" + title + "**"
	}
	scenarioPart := ""
	if failure != "" {
		scenarioPart = scenarioLabel + failure
	}
	fixPart := ""
	if hasFix {
		if fixTail == "" {
			fixPart = strings.TrimSuffix(fixLabel, " ")
		} else {
			fixPart = fixLabel + fixTail
		}
	}

	base := joinCommentBlocks(titleBlock, scenarioPart, fixPart)
	prefix := summaryPrefix
	if prefix != "" {
		budget := maxWindowRunes - runeLen(base)
		if base != "" {
			budget -= len("\n\n")
		}
		if budget <= 0 {
			prefix = ""
		} else if runeLen(prefix) > budget {
			prefix = string([]rune(prefix)[:budget])
		}
	}
	critical := joinCommentBlocks(titleBlock, prefix, scenarioPart, fixPart)
	if runeLen(critical) > maxWindowRunes {
		// Defensive cap: normalized fields already guarantee the critical blocks fit.
		critical = string([]rune(critical)[:maxWindowRunes])
	}
	body := critical
	if evidence != "" {
		ev := evidenceLabel + truncateCommentRunes(evidence, maxEvidenceRunes)
		body = joinCommentBlocks(body, ev)
	}
	if body == "" {
		return "Review finding reported."
	}
	return body
}

func splitCommentFixTail(summary string) (prefix, tail string, hasFix bool) {
	before, after, ok := strings.CutLast(summary, "Fix:")
	if !ok {
		return strings.TrimSpace(summary), "", false
	}
	return strings.TrimSpace(before), strings.TrimSpace(after), true
}

func joinCommentBlocks(blocks ...string) string {
	var b strings.Builder
	for _, block := range blocks {
		if block == "" {
			continue
		}
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString(block)
	}
	return b.String()
}

func runeLen(s string) int { return len([]rune(s)) }

func truncateCommentRunes(s string, maxRunes int) string {
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes])
}

func decodeBase64Flexible(encoded string) ([]byte, error) {
	encodings := []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding}
	var lastErr error
	for _, enc := range encodings {
		decoded, err := enc.DecodeString(encoded)
		if err == nil {
			return decoded, nil
		}
		lastErr = err
	}
	return nil, lastErr
}
