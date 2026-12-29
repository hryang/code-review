package telemetry

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/statefs"
)

// Recorder appends whitelist-only telemetry records under CR_HOME stats/.
// All writes are best-effort and never return errors or panic.
type Recorder struct {
	mu           sync.Mutex
	root         *statefs.RepoRoot
	worktreeID   string
	enabled      bool
	maxFileBytes int64
	stderr       io.Writer
	now          func() time.Time
	warned       bool
}

// NewRecorder creates a local JSONL telemetry Recorder backed by statefs.RepoRoot.
// When cfg.Enabled is false, noTelemetry is true, or root is nil,
// all Record* calls are immediate no-ops.
func NewRecorder(root *statefs.RepoRoot, cfg config.TelemetryConfig, noTelemetry bool, stderr io.Writer, now func() time.Time) *Recorder {
	if now == nil {
		now = time.Now
	}
	maxBytes := cfg.MaxFileBytes
	if maxBytes <= 0 {
		maxBytes = config.DefaultTelemetryMaxFileBytes
	}
	worktreeID := ""
	if root != nil {
		worktreeID = root.Layout().WorktreeKey
	}
	return &Recorder{
		root:         root,
		worktreeID:   worktreeID,
		enabled:      cfg.Enabled && !noTelemetry && root != nil,
		maxFileBytes: maxBytes,
		stderr:       stderr,
		now:          now,
	}
}

// RecordRoundLifecycle appends a round_lifecycle event to events.jsonl.
func (r *Recorder) RecordRoundLifecycle(sessionID string, round int, payload *RoundLifecyclePayload) {
	if r == nil || !r.enabled || payload == nil {
		return
	}
	evt := Event{
		SchemaVersion:  protocol.SchemaVersion,
		Timestamp:      r.timestamp(),
		SessionID:      sessionID,
		WorktreeID:     r.worktreeID,
		Round:          round,
		EventType:      EventTypeRoundLifecycle,
		RoundLifecycle: payload,
	}
	r.writeRecord(EventsFileName, evt)
}

// RecordRunnerInvocation appends a runner_invocation event to events.jsonl.
func (r *Recorder) RecordRunnerInvocation(sessionID string, round int, payload *RunnerInvocationPayload) {
	if r == nil || !r.enabled || payload == nil {
		return
	}
	evt := Event{
		SchemaVersion:    protocol.SchemaVersion,
		Timestamp:        r.timestamp(),
		SessionID:        sessionID,
		WorktreeID:       r.worktreeID,
		Round:            round,
		EventType:        EventTypeRunnerInvocation,
		RunnerInvocation: payload,
	}
	r.writeRecord(EventsFileName, evt)
}

// RecordGuardrail appends a guardrail_triggered event to events.jsonl.
func (r *Recorder) RecordGuardrail(sessionID string, round int, payload GuardrailPayload) {
	if r == nil || !r.enabled {
		return
	}
	evt := Event{
		SchemaVersion: protocol.SchemaVersion,
		Timestamp:     r.timestamp(),
		SessionID:     sessionID,
		WorktreeID:    r.worktreeID,
		Round:         round,
		EventType:     EventTypeGuardrailTriggered,
		Guardrail:     &payload,
	}
	r.writeRecord(EventsFileName, evt)
}

// RecordSessionAborted appends a session_aborted event to events.jsonl.
func (r *Recorder) RecordSessionAborted(sessionID string, round int, payload SessionAbortedPayload) {
	if r == nil || !r.enabled {
		return
	}
	evt := Event{
		SchemaVersion:  protocol.SchemaVersion,
		Timestamp:      r.timestamp(),
		SessionID:      sessionID,
		WorktreeID:     r.worktreeID,
		Round:          round,
		EventType:      EventTypeSessionAborted,
		SessionAborted: &payload,
	}
	r.writeRecord(EventsFileName, evt)
}

// RecordOutcome appends a terminal session attribution record to outcomes.jsonl.
func (r *Recorder) RecordOutcome(outcome *Outcome) {
	if r == nil || !r.enabled || outcome == nil {
		return
	}
	clean := sanitizeOutcome(outcome)
	if clean.WorktreeID == "" {
		clean.WorktreeID = r.worktreeID
	}
	if clean.EndedAt == "" {
		clean.EndedAt = r.timestamp()
	}
	r.writeRecord(OutcomesFileName, clean)
}

func (r *Recorder) timestamp() string {
	return r.now().UTC().Format(time.RFC3339Nano)
}

func (r *Recorder) writeRecord(fileName string, record any) {
	data, err := json.Marshal(record)
	if err != nil {
		r.warnOnce(err)
		return
	}
	data = append(data, '\n')

	r.mu.Lock()
	defer r.mu.Unlock()

	if err := r.root.MkdirAll(statsDirName, 0o700); err != nil {
		r.warnLocked(err)
		return
	}

	destRel := path.Join(statsDirName, fileName)
	if err := r.rotateIfNeeded(destRel); err != nil {
		r.warnLocked(err)
		return
	}

	if err := r.appendLine(destRel, data); err != nil {
		r.warnLocked(err)
	}
}

func (r *Recorder) rotateIfNeeded(destRel string) error {
	info, err := r.root.Stat(destRel)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("stat %s: %w", path.Base(destRel), err)
	}
	if info.Size() < r.maxFileBytes {
		return nil
	}
	backupRel := destRel + BackupSuffix
	if err := r.root.Rename(destRel, backupRel); err != nil {
		return fmt.Errorf("rotate %s: %w", path.Base(destRel), err)
	}
	return nil
}

func (r *Recorder) appendLine(destRel string, line []byte) error {
	f, err := r.root.OpenAppend(destRel, 0o600)
	if err != nil {
		return fmt.Errorf("open %s: %w", path.Base(destRel), err)
	}
	_, writeErr := f.Write(line)
	closeErr := f.Close()
	if writeErr != nil {
		return fmt.Errorf("write %s: %w", path.Base(destRel), writeErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close %s: %w", path.Base(destRel), closeErr)
	}
	return nil
}

func (r *Recorder) warnOnce(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.warnLocked(err)
}

func (r *Recorder) warnLocked(err error) {
	if r.warned || r.stderr == nil || err == nil {
		return
	}
	r.warned = true
	msg := strings.ReplaceAll(err.Error(), "\n", " ")
	msg = strings.ReplaceAll(msg, "\r", " ")
	_, _ = fmt.Fprintf(r.stderr, "telemetry warning: %s\n", msg)
}
