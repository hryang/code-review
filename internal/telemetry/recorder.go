package telemetry

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/protocol"
)

// Recorder appends whitelist-only telemetry records to .review/stats/.
// All writes are best-effort and never return errors or panic.
type Recorder struct {
	mu               sync.Mutex
	repoRoot         string
	statsDir         string
	enabled          bool
	maxFileBytes     int64
	stderr           io.Writer
	now              func() time.Time
	gitignoreEnsured bool
	warned           bool
}

// NewRecorder creates a local JSONL telemetry Recorder.
// When cfg.Enabled is false, noTelemetry is true, or repoRoot is empty,
// all Record* calls are immediate no-ops.
func NewRecorder(repoRoot string, cfg config.TelemetryConfig, noTelemetry bool, stderr io.Writer, now func() time.Time) *Recorder {
	if now == nil {
		now = time.Now
	}
	cleanRoot := ""
	statsDir := ""
	if repoRoot != "" {
		cleanRoot = filepath.Clean(repoRoot)
		statsDir = filepath.Join(cleanRoot, reviewDirName, statsDirName)
	}
	maxBytes := cfg.MaxFileBytes
	if maxBytes <= 0 {
		maxBytes = config.DefaultTelemetryMaxFileBytes
	}
	return &Recorder{
		repoRoot:     cleanRoot,
		statsDir:     statsDir,
		enabled:      cfg.Enabled && !noTelemetry && cleanRoot != "",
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

	if !r.gitignoreEnsured {
		if err := config.EnsureLocalGitignore(r.repoRoot); err != nil {
			r.warnLocked(err)
			return
		}
		r.gitignoreEnsured = true
	}

	if err := os.MkdirAll(r.statsDir, 0o750); err != nil {
		r.warnLocked(err)
		return
	}

	destPath := filepath.Join(r.statsDir, fileName)
	if err := r.rotateIfNeeded(destPath); err != nil {
		r.warnLocked(err)
		return
	}

	if err := appendLine(destPath, data); err != nil {
		r.warnLocked(err)
	}
}

func (r *Recorder) rotateIfNeeded(destPath string) error {
	info, err := os.Stat(destPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("stat %s: %w", filepath.Base(destPath), err)
	}
	if info.Size() < r.maxFileBytes {
		return nil
	}
	backupPath := destPath + BackupSuffix
	if err := os.Rename(destPath, backupPath); err != nil {
		return fmt.Errorf("rotate %s: %w", filepath.Base(destPath), err)
	}
	return nil
}

func appendLine(destPath string, line []byte) error {
	f, err := os.OpenFile(destPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("open %s: %w", filepath.Base(destPath), err)
	}
	_, writeErr := f.Write(line)
	closeErr := f.Close()
	if writeErr != nil {
		return fmt.Errorf("write %s: %w", filepath.Base(destPath), writeErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close %s: %w", filepath.Base(destPath), closeErr)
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
