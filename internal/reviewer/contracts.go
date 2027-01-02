// Package reviewer implements the cr v2 four-stage typed review pipeline:
// Compile -> Hunt -> Falsify -> Prove.
package reviewer

import (
	"context"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/diffpack"
	"github.com/hryang/code-review/internal/lens"
	"github.com/hryang/code-review/internal/memory"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/runner"
	"github.com/hryang/code-review/internal/statefs"
)

// DiffFileEntry describes one changed file inside a compiled manifest.
type DiffFileEntry struct {
	Path         string
	OldPath      string
	Status       string
	AddedLines   int
	DeletedLines int
	FocusRanges  []string
}

// DiffManifest summarizes changed files and focus line ranges derived from NetDiff.
type DiffManifest struct {
	Files       []DiffFileEntry
	FocusRanges []string
}

// BuildDiffManifest parses netDiff (or falls back to changedFiles) into a compact manifest.
func BuildDiffManifest(netDiff string, changedFiles []string) DiffManifest {
	entries := make(map[string]*DiffFileEntry)
	order := make([]string, 0)
	ensure := func(p string) *DiffFileEntry {
		if e, ok := entries[p]; ok {
			return e
		}
		e := &DiffFileEntry{Path: p, Status: "M"}
		entries[p] = e
		order = append(order, p)
		return e
	}

	var cur *DiffFileEntry
	newLine := 0
	for line := range strings.SplitSeq(netDiff, "\n") {
		if strings.HasPrefix(line, "diff --git ") {
			cur = beginDiffManifestEntry(line, ensure)
			newLine = 0
			continue
		}
		if cur != nil {
			newLine = applyDiffManifestLine(line, cur, newLine)
		}
	}

	for _, raw := range changedFiles {
		if norm := normalizeRepoPath(raw); norm != "" {
			ensure(norm)
		}
	}

	var manifest DiffManifest
	for _, p := range order {
		e := entries[p]
		if e == nil {
			continue
		}
		e.FocusRanges = compactLineRangeStrings(e.FocusRanges)
		manifest.Files = append(manifest.Files, *e)
		for _, r := range e.FocusRanges {
			manifest.FocusRanges = append(manifest.FocusRanges, p+":"+r)
		}
	}
	return manifest
}

func beginDiffManifestEntry(line string, ensure func(string) *DiffFileEntry) *DiffFileEntry {
	oldP, newP := diffpack.ParseGitDiffPaths(line)
	if newP == "" {
		return nil
	}
	cur := ensure(newP)
	if oldP != "" && oldP != newP {
		cur.OldPath = oldP
		cur.Status = "R"
	}
	return cur
}

func applyDiffManifestLine(line string, cur *DiffFileEntry, newLine int) int {
	switch {
	case strings.HasPrefix(line, "new file mode"):
		cur.Status = "A"
	case strings.HasPrefix(line, "deleted file mode"):
		cur.Status = "D"
	case strings.HasPrefix(line, "@@ "):
		if start, ok := parseHunkNewStart(line); ok {
			return start
		}
	case strings.HasPrefix(line, "+") && !strings.HasPrefix(line, "+++"):
		cur.AddedLines++
		if newLine > 0 {
			cur.FocusRanges = append(cur.FocusRanges, strconv.Itoa(newLine))
			return newLine + 1
		}
	case strings.HasPrefix(line, "-") && !strings.HasPrefix(line, "---"):
		cur.DeletedLines++
	case strings.HasPrefix(line, " ") && newLine > 0:
		return newLine + 1
	}
	return newLine
}

func compactLineRangeStrings(raw []string) []string {
	if len(raw) == 0 {
		return nil
	}
	nums := make([]int, 0, len(raw))
	for _, s := range raw {
		if n, err := strconv.Atoi(s); err == nil && n > 0 {
			nums = append(nums, n)
		}
	}
	if len(nums) == 0 {
		return nil
	}
	slices.Sort(nums)
	nums = slices.Compact(nums)
	var out []string
	start, end := nums[0], nums[0]
	for _, n := range nums[1:] {
		if n == end+1 {
			end = n
			continue
		}
		out = append(out, formatRange(start, end))
		start, end = n, n
	}
	out = append(out, formatRange(start, end))
	return out
}

func formatRange(start, end int) string {
	if end > start {
		return strconv.Itoa(start) + "-" + strconv.Itoa(end)
	}
	return strconv.Itoa(start)
}

// VerificationRequest describes inputs passed to the pluggable VerificationExecutor.
type VerificationRequest struct {
	RepoRoot       string
	SessionID      string
	BaseRef        string
	TreeSHA        string
	NetDiff        string
	ContextPack    string
	PatchPath      string
	ChangedFiles   []string
	SpecPaths      []string
	CanonicalDocs  []string
	RulePrecedents []memory.Precedent
	Lens           lens.ResolvedLens
	AssetDirs      []string
	ReadOnlyDirs   []string
	DiffManifest   DiffManifest
	Timeout        time.Duration
	Runner         protocol.Runner
	Config         config.VerificationConfig
	LeadModel      string
	Ephemeral      bool
	Effort         protocol.ReasoningEffort
}

// VerificationOutcome captures the result returned by a VerificationExecutor.
type VerificationOutcome struct {
	Report         string
	Mode           protocol.VerificationMode
	SandboxMode    protocol.SandboxMode
	EnvUnavailable bool
	Reason         string
	Duration       time.Duration
	Tokens         protocol.TokenUsage
	RunnerName     string
	Model          string
	PromptBytes    int64
	OutputBytes    int64
}

// VerificationExecutor runs Round 1 empirical verification probes and Round 2..N
// deterministic package-scoped test runs.
type VerificationExecutor interface {
	RunVerification(ctx context.Context, req *VerificationRequest) (VerificationOutcome, error)
	RunReplyVerification(ctx context.Context, req *ReplyVerificationRequest) ReplyVerificationOutcome
}

// ReplyVerificationRequest configures deterministic two-layer sandbox test execution
// before Round 2..N Lead Reviewer arbitration.
type ReplyVerificationRequest struct {
	RepoRoot     string
	SessionID    string
	Round        int
	TreeSHA      string
	TestDiff     string
	ChangedFiles []string
	FindingFiles []string
	TargetScopes []string
	Config       config.VerificationConfig
}

// ReplyTestLayerResult records the outcome of one deterministic test layer.
type ReplyTestLayerResult struct {
	Layer               string
	Command             string
	ExitCode            int
	EnvUnavailable      bool
	Duration            time.Duration
	Output              string
	PassedScopes        []string
	FailedScopes        []string
	UnattributedFailure bool
}

// ReplyVerificationStatus classifies the outcome of a deterministic Round 2..N reply test run.
type ReplyVerificationStatus string

const (
	// ReplyVerifyPassed indicates all executed reply test layers exited 0.
	ReplyVerifyPassed ReplyVerificationStatus = "passed"
	// ReplyVerifyFailed indicates at least one layer hit a real test/build failure.
	ReplyVerifyFailed ReplyVerificationStatus = "failed"
	// ReplyVerifyEnvUnavailable indicates failures were strictly sandbox/infra constraints or timeout.
	ReplyVerifyEnvUnavailable ReplyVerificationStatus = "env_unavailable"
	// ReplyVerifySkipped indicates reply verification did not execute.
	ReplyVerifySkipped ReplyVerificationStatus = "skipped"
)

// ReplyVerificationOutcome aggregates deterministic Round 2..N sandbox test execution results.
type ReplyVerificationOutcome struct {
	Status              ReplyVerificationStatus
	HardFailure         bool
	EnvUnavailable      bool
	Reason              string
	Duration            time.Duration
	Layers              []ReplyTestLayerResult
	Report              string
	PassedScopes        []string
	FailedScopes        []string
	UnattributedFailure bool
}

// OrchestratorOptions configures a v2 Orchestrator instance.
type OrchestratorOptions struct {
	HomeDir            string
	CRHome             string
	ConfigPath         string
	Config             *config.Config
	RunnerFactory      func(name string) (protocol.Runner, error)
	VerificationRunner VerificationExecutor
	CacheRoot          string
	NoTelemetry        bool
	Stderr             io.Writer
	Now                func() time.Time
}

// Orchestrator implements protocol.ReviewOrchestrator using the v2 four-stage
// typed JSON pipeline: Compile -> Hunt -> Falsify -> Prove.
type Orchestrator struct {
	homeDir            string
	crHome             string
	configPath         string
	cfg                *config.Config
	runnerFactory      func(name string) (protocol.Runner, error)
	verificationRunner VerificationExecutor
	cacheRoot          string
	noTelemetry        bool
	stderr             io.Writer
	now                func() time.Time
}

var _ protocol.SessionConversationCleaner = (*Orchestrator)(nil)

// NewOrchestrator constructs a v2 Orchestrator with sensible defaults.
func NewOrchestrator(opts *OrchestratorOptions) *Orchestrator {
	var o Orchestrator
	if opts != nil {
		o.homeDir = opts.HomeDir
		o.crHome = opts.CRHome
		o.configPath = opts.ConfigPath
		if opts.Config != nil {
			copied := *opts.Config
			o.cfg = &copied
		}
		o.runnerFactory = opts.RunnerFactory
		o.verificationRunner = opts.VerificationRunner
		o.cacheRoot = opts.CacheRoot
		o.noTelemetry = opts.NoTelemetry
		o.stderr = opts.Stderr
		o.now = opts.Now
	}
	if o.runnerFactory == nil {
		if o.cfg != nil {
			o.runnerFactory = runner.NewFactory(o.cfg.Runners.Claude.ClaudeOptions())
		} else {
			o.runnerFactory = runner.NewByName
		}
	}
	if o.cacheRoot == "" {
		if resolved, err := statefs.ResolveCRHome(o.crHome, o.homeDir); err == nil {
			o.cacheRoot = filepath.Join(resolved, "cache", "lenses")
		} else {
			o.cacheRoot = filepath.Join(os.TempDir(), "cr-lenses")
		}
	}
	if o.now == nil {
		o.now = time.Now
	}
	return &o
}

// WriteStringList renders a YAML-style key/list block when items is non-empty.
func WriteStringList(b *strings.Builder, key string, items []string) {
	if b == nil || len(items) == 0 {
		return
	}
	b.WriteString(key)
	b.WriteString(":\n")
	for _, item := range items {
		b.WriteString("  - ")
		b.WriteString(item)
		b.WriteByte('\n')
	}
}

// WriteCompanionPrinciples renders mandatory companion principle SKILL.md bodies
// directly into a prompt so models receive them with zero extra read turns.
func WriteCompanionPrinciples(b *strings.Builder, skills []lens.CompanionSkill) {
	if b == nil || len(skills) == 0 {
		return
	}
	written := false
	for i := range skills {
		body := strings.TrimSpace(skills[i].Content)
		if body == "" {
			continue
		}
		if !written {
			b.WriteString("\n<cr_companion_principles>\n")
			written = true
		}
		b.WriteString("<companion_skill name=\"")
		b.WriteString(skills[i].Name)
		b.WriteString("\">\n")
		b.WriteString(body)
		b.WriteString("\n</companion_skill>\n")
	}
	if written {
		b.WriteString("</cr_companion_principles>\n")
	}
}

// VerificationScopesForFinding maps a Finding to its target package scope and
// expected paired test scope.
func VerificationScopesForFinding(f *protocol.Finding) (target, paired string) {
	if f == nil {
		return "", ""
	}
	norm := normalizeRepoPath(f.File)
	if norm == "" {
		return "", ""
	}
	dir := path.Dir(norm)
	if dir == "." || dir == "" {
		return ".", "."
	}
	if diffpack.IsTestCodePath(norm) {
		return dir, dir
	}
	return dir, dir
}

// VerificationScopesPassed reports whether all required target scopes for f are
// explicitly green in out. An env_unavailable outcome never passes.
func VerificationScopesPassed(out *ReplyVerificationOutcome, f *protocol.Finding) bool {
	if out == nil || out.Status == ReplyVerifyEnvUnavailable {
		return false
	}
	target, _ := VerificationScopesForFinding(f)
	if target == "" {
		return false
	}
	passed := make(map[string]bool, len(out.PassedScopes))
	for _, s := range out.PassedScopes {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			passed[trimmed] = true
		}
	}
	failed := make(map[string]bool, len(out.FailedScopes))
	for _, s := range out.FailedScopes {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			failed[trimmed] = true
		}
	}
	return passed[target] && !failed[target]
}
