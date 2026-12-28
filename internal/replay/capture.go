package replay

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/statefs"
)

const sessionsDirName = "sessions"

// Capture writes bounded, redacted replay artifacts atomically through *os.Root.
// All methods are best-effort no-ops when disabled and never affect exit codes.
type Capture struct {
	mu              sync.Mutex
	root            *statefs.RepoRoot
	sessionID       string
	enabled         bool
	stderr          io.Writer
	now             func() time.Time
	maxFileBytes    int64
	maxSessionBytes int64
	stopped         bool
	warned          bool
}

// EnvEnabled reports whether CR_CAPTURE_REPLAY is explicitly set to "1".
func EnvEnabled() bool {
	return strings.TrimSpace(os.Getenv(EnvVar)) == "1"
}

// NewCapture constructs a replay capture handle. When enabled is false, no
// directory or file is created under the session.
func NewCapture(root *statefs.RepoRoot, sessionID string, enabled bool, stderr io.Writer, now func() time.Time) *Capture {
	return NewCaptureWithLimits(root, sessionID, enabled, stderr, now, MaxFileBytes, MaxSessionBytes)
}

// NewCaptureWithLimits constructs a replay capture handle with explicit byte caps.
// It exists for deterministic tests of the session/blob watermarks.
func NewCaptureWithLimits(
	root *statefs.RepoRoot,
	sessionID string,
	enabled bool,
	stderr io.Writer,
	now func() time.Time,
	maxFileBytes, maxSessionBytes int64,
) *Capture {
	if now == nil {
		now = time.Now
	}
	if maxFileBytes <= 0 {
		maxFileBytes = MaxFileBytes
	}
	if maxSessionBytes <= 0 {
		maxSessionBytes = MaxSessionBytes
	}
	return &Capture{
		root:            root,
		sessionID:       strings.TrimSpace(sessionID),
		enabled:         enabled && root != nil && validSessionID(sessionID),
		stderr:          stderr,
		now:             now,
		maxFileBytes:    maxFileBytes,
		maxSessionBytes: maxSessionBytes,
	}
}

// WriteLensReports atomically persists all redacted raw lens reports for a round.
func (c *Capture) WriteLensReports(round int, reports []LensReport) {
	if c == nil || !c.enabled || round <= 0 || len(reports) == 0 {
		return
	}
	for i := range reports {
		rep := reports[i]
		if rep.SchemaVersion <= 0 {
			rep.SchemaVersion = protocol.SchemaVersion
		}
		if rep.Round <= 0 {
			rep.Round = round
		}
		rep.Report = Redact(rep.Report)
		data, err := json.MarshalIndent(rep, "", "  ")
		if err != nil {
			c.warnOnce(fmt.Sprintf("marshal lens report: %v", err))
			continue
		}
		data = append(data, '\n')
		c.writeArtifact(round, fmt.Sprintf("lens-report-%03d.json", i+1), data)
	}
}

// WriteCandidateClusters atomically persists the Go-side candidate cluster
// snapshot for a round when clustering data is available.
func (c *Capture) WriteCandidateClusters(round int, clusters any) {
	if c == nil || !c.enabled || round <= 0 || clusters == nil {
		return
	}
	data, err := json.MarshalIndent(clusters, "", "  ")
	if err != nil {
		c.warnOnce(fmt.Sprintf("marshal candidate clusters: %v", err))
		return
	}
	data = append(data, '\n')
	c.writeArtifact(round, "candidate-clusters.json", []byte(Redact(string(data))))
}

// WriteLeadInput atomically persists the redacted Lead Reviewer prompt for a round.
func (c *Capture) WriteLeadInput(round int, label, prompt string) {
	if c == nil || !c.enabled || round <= 0 {
		return
	}
	c.writeArtifact(round, "lead-input"+labelSuffix(label)+".txt", []byte(Redact(prompt)))
}

// WriteLeadOutput atomically persists the redacted Lead Reviewer output for a round.
func (c *Capture) WriteLeadOutput(round int, label string, output []byte) {
	if c == nil || !c.enabled || round <= 0 || len(output) == 0 {
		return
	}
	c.writeArtifact(round, "lead-output"+labelSuffix(label)+".json", []byte(Redact(string(output))))
}

func labelSuffix(label string) string {
	cleaned := sanitizeLabel(label)
	if cleaned == "" {
		return ""
	}
	return "-" + cleaned
}

func sanitizeLabel(label string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(label) {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
		}
	}
	return strings.Trim(b.String(), "-")
}

func (c *Capture) writeArtifact(round int, name string, data []byte) {
	if c == nil || !c.enabled {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stopped {
		return
	}
	if int64(len(data)) > c.maxFileBytes {
		// Skip only this artifact; later artifacts can still fit the session cap.
		c.warnLocked(fmt.Sprintf("file limit %d bytes exceeded by %s; skipping artifact", c.maxFileBytes, name))
		return
	}
	existing := c.sessionReplayBytesLocked()
	if existing+int64(len(data)) > c.maxSessionBytes {
		c.stopLocked(fmt.Sprintf("session limit %d bytes exceeded at %s", c.maxSessionBytes, name))
		return
	}
	rel := path.Join(c.replayRelLocked(), fmt.Sprintf("round-%d", round), name)
	if err := c.root.WriteFileAtomic(rel, data, 0o600); err != nil {
		c.stopLocked(fmt.Sprintf("write %s: %v", name, err))
	}
}

func (c *Capture) replayRelLocked() string {
	return path.Join(c.root.WorktreeRel(sessionsDirName, c.sessionID), DirName)
}

func (c *Capture) sessionReplayBytesLocked() int64 {
	return dirBytes(c.root, c.replayRelLocked())
}

func dirBytes(root *statefs.RepoRoot, dirRel string) int64 {
	entries, err := root.ReadDir(dirRel)
	if err != nil {
		return 0
	}
	var total int64
	for _, entry := range entries {
		if entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		subRel := path.Join(dirRel, entry.Name())
		if entry.IsDir() {
			total += dirBytes(root, subRel)
			continue
		}
		if !entry.Type().IsRegular() {
			continue
		}
		info, infoErr := entry.Info()
		if infoErr != nil || !info.Mode().IsRegular() {
			continue
		}
		total += info.Size()
	}
	return total
}

func (c *Capture) warnOnce(msg string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.warnLocked(msg)
}

func (c *Capture) stopLocked(msg string) {
	c.stopped = true
	c.warnLocked(msg)
}

func (c *Capture) warnLocked(msg string) {
	if c.warned {
		return
	}
	c.warned = true
	if c.stderr == nil {
		return
	}
	cleaned := strings.Join(strings.Fields(strings.NewReplacer("\n", " ", "\r", " ").Replace(msg)), " ")
	if cleaned == "" {
		return
	}
	_, _ = fmt.Fprintf(c.stderr, "replay capture: %s\n", cleaned)
}

func validSessionID(id string) bool {
	trimmed := strings.TrimSpace(id)
	if trimmed == "" || trimmed == "." || trimmed == ".." {
		return false
	}
	if strings.ContainsAny(trimmed, `/\`) || strings.Contains(trimmed, "..") {
		return false
	}
	return true
}
