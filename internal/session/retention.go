package session

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/statefs"
)

const (
	// DefaultActiveSessionMinRetention protects non-current ACTIVE sessions from
	// sliding-window pruning until they have been idle for at least 24 hours.
	DefaultActiveSessionMinRetention = 24 * time.Hour

	orphanWorktreeGCInterval    = 24 * time.Hour
	maxRetentionDeletesPerStart = 20
	gcStateFileName             = "gc_state.json"
	trashDirPrefix              = ".trash-"
	worktreesDirName            = "worktrees"
)

type gcState struct {
	SchemaVersion    int    `json:"schema_version"`
	LastWorktreeGCAt string `json:"last_worktree_gc_at"`
}

type diagCollector struct {
	msgs []string
}

func (d *diagCollector) add(msg string) {
	cleaned := singleLineDiag(msg)
	if cleaned != "" {
		d.msgs = append(d.msgs, cleaned)
	}
}

func (d *diagCollector) flush(stderr io.Writer) {
	if len(d.msgs) == 0 || stderr == nil {
		return
	}
	if len(d.msgs) == 1 {
		_, _ = fmt.Fprintf(stderr, "retention: %s\n", d.msgs[0])
		return
	}
	_, _ = fmt.Fprintf(stderr, "retention: %d issue(s) (%s)\n", len(d.msgs), d.msgs[0])
}

type namedDirEntry struct {
	name    string
	modTime time.Time
}

type sessionCandidate struct {
	name      string
	sessionID string
	updatedAt time.Time
	bytes     int64
}

type orphanInspection struct {
	protected    bool
	lastActiveAt time.Time
	hasJSONTime  bool
	diagMsgs     []string
}

type orphanCandidate struct {
	key          string
	lastActiveAt time.Time
}

func runPostStartRetentionGC(
	ctx context.Context,
	stateRoot *statefs.RepoRoot,
	repoRoot, currentSessionID string,
	cfg *config.SessionConfig,
	stderr io.Writer,
	nowFn func() time.Time,
) {
	if stateRoot == nil || cfg == nil {
		return
	}
	if nowFn == nil {
		nowFn = time.Now
	}
	gcNow := nowFn().UTC()
	remaining := maxRetentionDeletesPerStart

	var diag diagCollector
	remaining = pruneCurrentWorktreeSessions(stateRoot, currentSessionID, cfg, gcNow, remaining, &diag)
	pruneOrphanWorktrees(ctx, stateRoot, repoRoot, cfg, gcNow, remaining, &diag)
	diag.flush(stderr)
}

func pruneCurrentWorktreeSessions(
	stateRoot *statefs.RepoRoot,
	currentSessionID string,
	cfg *config.SessionConfig,
	gcNow time.Time,
	remaining int,
	diag *diagCollector,
) int {
	if remaining <= 0 || (cfg.MaxKeptSessions == 0 && cfg.MaxSessionsBytes == 0) {
		return remaining
	}

	sessionsRel := stateRoot.WorktreeRel(sessionsDirName)
	entries, err := stateRoot.ReadDir(sessionsRel)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			diag.add(fmt.Sprintf("read %s: %v", sessionsRel, err))
		}
		return remaining
	}

	keptCount := 1
	keptBytes := dirRegularBytes(stateRoot, path.Join(sessionsRel, currentSessionID))
	incomplete, candidates := classifyWorktreeSessions(stateRoot, sessionsRel, entries, currentSessionID, gcNow, diag)

	slices.SortFunc(incomplete, compareOldestNamedDir)
	slices.SortFunc(candidates, compareNewestSession)

	cutoff := findSessionCutoff(candidates, keptCount, keptBytes, cfg)
	queue := buildSessionDeleteQueue(incomplete, candidates, cutoff)

	for _, name := range queue {
		if remaining <= 0 {
			break
		}
		remaining--
		targetRel := path.Join(sessionsRel, name)
		if rmErr := stateRoot.RemoveAll(targetRel); rmErr != nil {
			diag.add(fmt.Sprintf("remove session %s: %v", name, rmErr))
		}
	}
	return remaining
}

func classifyWorktreeSessions(
	stateRoot *statefs.RepoRoot,
	sessionsRel string,
	entries []os.DirEntry,
	currentSessionID string,
	gcNow time.Time,
	diag *diagCollector,
) (incomplete []namedDirEntry, candidates []sessionCandidate) {
	incomplete = make([]namedDirEntry, 0)
	candidates = make([]sessionCandidate, 0)
	for _, entry := range entries {
		if !entry.IsDir() || entry.Name() == currentSessionID {
			continue
		}
		name := entry.Name()
		sessRel := path.Join(sessionsRel, name)
		data, readErr := stateRoot.ReadFile(path.Join(sessRel, stateFileName))
		if errors.Is(readErr, os.ErrNotExist) {
			incomplete = append(incomplete, namedDirEntry{name: name, modTime: dirEntryModTime(entry)})
			continue
		}
		if readErr != nil {
			diag.add(fmt.Sprintf("read session %s: %v", name, readErr))
			continue
		}

		var st State
		if unmarshalErr := json.Unmarshal(data, &st); unmarshalErr != nil {
			diag.add(fmt.Sprintf("corrupt session %s: %v", name, unmarshalErr))
			continue
		}
		if isProtectedSession(&st, gcNow) {
			continue
		}

		sid := st.SessionID
		if sid == "" {
			sid = name
		}
		candidates = append(candidates, sessionCandidate{
			name:      name,
			sessionID: sid,
			updatedAt: st.UpdatedAt,
			bytes:     dirRegularBytes(stateRoot, sessRel),
		})
	}
	return incomplete, candidates
}

func isProtectedSession(st *State, gcNow time.Time) bool {
	if st.SessionStatus == protocol.SessionStatusEscalated {
		return true
	}
	if st.SessionStatus != protocol.SessionStatusActive {
		return false
	}
	activeAt := st.UpdatedAt
	if activeAt.IsZero() {
		activeAt = st.CreatedAt
	}
	return activeAt.IsZero() || gcNow.Before(activeAt) || gcNow.Sub(activeAt) < DefaultActiveSessionMinRetention
}

func findSessionCutoff(candidates []sessionCandidate, keptCount int, keptBytes int64, cfg *config.SessionConfig) int {
	for i := range candidates {
		c := candidates[i]
		if cfg.MaxKeptSessions > 0 && keptCount+1 > cfg.MaxKeptSessions {
			return i
		}
		if cfg.MaxSessionsBytes > 0 && keptBytes+c.bytes > cfg.MaxSessionsBytes {
			return i
		}
		keptCount++
		keptBytes += c.bytes
	}
	return len(candidates)
}

func buildSessionDeleteQueue(incomplete []namedDirEntry, candidates []sessionCandidate, cutoff int) []string {
	queue := make([]string, 0, len(incomplete)+(len(candidates)-cutoff))
	for _, d := range incomplete {
		queue = append(queue, d.name)
	}
	for i := len(candidates) - 1; i >= cutoff; i-- {
		queue = append(queue, candidates[i].name)
	}
	return queue
}

func pruneOrphanWorktrees(
	ctx context.Context,
	stateRoot *statefs.RepoRoot,
	repoRoot string,
	cfg *config.SessionConfig,
	gcNow time.Time,
	remaining int,
	diag *diagCollector,
) {
	grace := cfg.OrphanWorktreeGrace.Std()
	if grace <= 0 || remaining <= 0 {
		return
	}
	if shouldThrottleWorktreeGC(stateRoot, gcNow) {
		return
	}

	liveKeys, err := statefs.LiveWorktreeKeys(ctx, repoRoot, stateRoot.Layout().WorktreeKey)
	if err != nil {
		// Fail-safe: never delete any worktree state when live worktrees are unknown.
		return
	}

	entries, err := stateRoot.ReadDir(worktreesDirName)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			saveGCState(stateRoot, gcNow, diag)
			return
		}
		diag.add(fmt.Sprintf("read %s: %v", worktreesDirName, err))
		return
	}

	trashQueue, orphans := classifyWorktreeDirs(stateRoot, entries, liveKeys, gcNow, grace, diag)
	slices.SortFunc(trashQueue, compareOldestNamedDir)
	slices.SortFunc(orphans, compareOldestOrphan)

	remaining, hasUntried := sweepTrashDirs(stateRoot, trashQueue, remaining, diag)
	if !hasUntried {
		_, hasUntried = sweepOrphanDirs(stateRoot, orphans, gcNow, grace, remaining, diag)
	}
	if !hasUntried {
		saveGCState(stateRoot, gcNow, diag)
	}
}

func shouldThrottleWorktreeGC(stateRoot *statefs.RepoRoot, gcNow time.Time) bool {
	data, err := stateRoot.ReadFile(gcStateFileName)
	if err != nil {
		return false
	}
	var st gcState
	if err := json.Unmarshal(data, &st); err != nil {
		return false
	}
	lastAt, ok := parseRFC3339Time(st.LastWorktreeGCAt)
	if !ok {
		return false
	}
	return !gcNow.Before(lastAt) && gcNow.Sub(lastAt) < orphanWorktreeGCInterval
}

func saveGCState(stateRoot *statefs.RepoRoot, gcNow time.Time, diag *diagCollector) {
	data, err := json.MarshalIndent(gcState{
		SchemaVersion:    protocol.SchemaVersion,
		LastWorktreeGCAt: gcNow.UTC().Format(time.RFC3339),
	}, "", "  ")
	if err != nil {
		diag.add(fmt.Sprintf("marshal %s: %v", gcStateFileName, err))
		return
	}
	data = append(data, '\n')
	if err := stateRoot.WriteFileAtomic(gcStateFileName, data, 0o600); err != nil {
		diag.add(fmt.Sprintf("write %s: %v", gcStateFileName, err))
	}
}

func classifyWorktreeDirs(
	stateRoot *statefs.RepoRoot,
	entries []os.DirEntry,
	liveKeys map[string]bool,
	gcNow time.Time,
	grace time.Duration,
	diag *diagCollector,
) (trashQueue []namedDirEntry, orphans []orphanCandidate) {
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		name := entry.Name()
		if strings.HasPrefix(name, trashDirPrefix) {
			trashQueue = append(trashQueue, namedDirEntry{name: name, modTime: dirEntryModTime(entry)})
			continue
		}
		if liveKeys[name] {
			continue
		}

		insp := inspectOrphanWorktree(stateRoot, name)
		for _, msg := range insp.diagMsgs {
			diag.add(msg)
		}
		if insp.protected {
			continue
		}

		lastActive := resolveOrphanLastActive(stateRoot, name, &insp)
		if !isPastGrace(lastActive, gcNow, grace) {
			continue
		}
		orphans = append(orphans, orphanCandidate{key: name, lastActiveAt: lastActive})
	}
	return trashQueue, orphans
}

func sweepTrashDirs(
	stateRoot *statefs.RepoRoot,
	trashQueue []namedDirEntry,
	remaining int,
	diag *diagCollector,
) (newRemaining int, hasUntried bool) {
	for _, item := range trashQueue {
		if remaining <= 0 {
			return 0, true
		}
		remaining--
		if err := stateRoot.RemoveAll(path.Join(worktreesDirName, item.name)); err != nil {
			diag.add(fmt.Sprintf("remove trash %s: %v", item.name, err))
		}
	}
	return remaining, false
}

func sweepOrphanDirs(
	stateRoot *statefs.RepoRoot,
	orphans []orphanCandidate,
	gcNow time.Time,
	grace time.Duration,
	remaining int,
	diag *diagCollector,
) (newRemaining int, hasUntried bool) {
	for _, cand := range orphans {
		if remaining <= 0 {
			return 0, true
		}
		lockFile, createdLock, ok := tryLockOrphanWorktree(stateRoot, cand.key, diag)
		if !ok {
			continue
		}
		if !recheckOrphanUnderLock(stateRoot, cand.key, cand.lastActiveAt, createdLock, gcNow, grace) {
			releaseRawLock(lockFile)
			continue
		}
		remaining--
		if err := removeLockedOrphanWorktree(stateRoot, cand.key, lockFile, false); err != nil {
			diag.add(fmt.Sprintf("remove orphan worktree %s: %v", cand.key, err))
		}
	}
	return remaining, false
}

func tryLockOrphanWorktree(stateRoot *statefs.RepoRoot, wtKey string, diag *diagCollector) (lockFile *os.File, createdLock, ok bool) {
	wtRel := path.Join(worktreesDirName, wtKey)
	_, statErr := stateRoot.Stat(path.Join(wtRel, lockFileName))
	createdLock = errors.Is(statErr, os.ErrNotExist)
	lockFile, err := stateRoot.OpenExistingLockFile(wtRel, lockFileName, 0o600)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			diag.add(fmt.Sprintf("open orphan lock %s: %v", wtKey, err))
		}
		return nil, false, false
	}
	if err := lockExclusiveNB(lockFile); err != nil {
		_ = lockFile.Close()
		if !errors.Is(err, ErrLocked) {
			diag.add(fmt.Sprintf("lock orphan %s: %v", wtKey, err))
		}
		return nil, false, false
	}
	return lockFile, createdLock, true
}

func recheckOrphanUnderLock(stateRoot *statefs.RepoRoot, wtKey string, preLastActive time.Time, createdLock bool, gcNow time.Time, grace time.Duration) bool {
	insp := inspectOrphanWorktree(stateRoot, wtKey)
	if insp.protected {
		return false
	}
	lastActive := preLastActive
	if insp.hasJSONTime {
		lastActive = insp.lastActiveAt
	} else if !createdLock {
		lastActive = worktreeFallbackModTime(stateRoot, wtKey)
	}
	return isPastGrace(lastActive, gcNow, grace)
}

func removeLockedOrphanWorktree(
	stateRoot *statefs.RepoRoot,
	wtKey string,
	lockFile *os.File,
	forceFallback bool,
) error {
	wtRel := path.Join(worktreesDirName, wtKey)
	if !forceFallback {
		trashName := trashDirPrefix + wtKey + "-" + randomHex8Bytes()
		trashRel := path.Join(worktreesDirName, trashName)
		if err := stateRoot.Rename(wtRel, trashRel); err == nil {
			releaseRawLock(lockFile)
			return stateRoot.RemoveAll(trashRel)
		}
	}

	// Fallback path when directory rename fails (e.g. open lock handle on Windows):
	// remove all non-lock children while still holding the lock, release the lock,
	// then issue only non-recursive Remove calls so a concurrent recreation fails safely.
	firstErr := clearNonLockChildren(stateRoot, wtRel)
	releaseRawLock(lockFile)
	if firstErr != nil {
		return firstErr
	}
	if err := stateRoot.Remove(path.Join(wtRel, lockFileName)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := stateRoot.Remove(wtRel); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func clearNonLockChildren(stateRoot *statefs.RepoRoot, wtRel string) error {
	entries, err := stateRoot.ReadDir(wtRel)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	var firstErr error
	for _, entry := range entries {
		if entry.Name() == lockFileName {
			continue
		}
		if rmErr := stateRoot.RemoveAll(path.Join(wtRel, entry.Name())); rmErr != nil && firstErr == nil {
			firstErr = rmErr
		}
	}
	return firstErr
}

func releaseRawLock(lockFile *os.File) {
	if lockFile == nil {
		return
	}
	_ = unlockFile(lockFile)
	_ = lockFile.Close()
}

const waveCheckpointDirName = "wave_checkpoint"

func inspectOrphanWorktree(stateRoot *statefs.RepoRoot, wtKey string) orphanInspection {
	var insp orphanInspection
	wtRel := path.Join(worktreesDirName, wtKey)
	inspectOrphanSessions(stateRoot, wtKey, wtRel, &insp)
	// An interrupted Round 1 may have a fresh wave_checkpoint before session.json
	// is written; treat its mtime as worktree activity so GC does not delete it.
	for _, rel := range []string{
		path.Join(wtRel, waveCheckpointDirName, "manifest.json"),
		path.Join(wtRel, waveCheckpointDirName),
	} {
		if info, err := stateRoot.Stat(rel); err == nil {
			recordMaxTime(&insp, info.ModTime().UTC())
		}
	}
	return insp
}

func inspectOrphanSessions(stateRoot *statefs.RepoRoot, wtKey, wtRel string, insp *orphanInspection) {
	sessionsRel := path.Join(wtRel, sessionsDirName)
	entries, err := stateRoot.ReadDir(sessionsRel)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		insp.protected = true
		insp.diagMsgs = append(insp.diagMsgs, fmt.Sprintf("read orphan sessions %s: %v", wtKey, err))
		return
	}

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		sessRel := path.Join(sessionsRel, entry.Name(), stateFileName)
		data, readErr := stateRoot.ReadFile(sessRel)
		if errors.Is(readErr, os.ErrNotExist) {
			continue
		}
		if readErr != nil {
			insp.protected = true
			insp.diagMsgs = append(insp.diagMsgs, fmt.Sprintf("read orphan session %s/%s: %v", wtKey, entry.Name(), readErr))
			continue
		}
		var st State
		if unmarshalErr := json.Unmarshal(data, &st); unmarshalErr != nil {
			insp.protected = true
			insp.diagMsgs = append(insp.diagMsgs, fmt.Sprintf("corrupt orphan session %s/%s: %v", wtKey, entry.Name(), unmarshalErr))
			continue
		}
		if st.SessionStatus == protocol.SessionStatusEscalated {
			insp.protected = true
		}
		ts := st.UpdatedAt
		if ts.IsZero() {
			ts = st.CreatedAt
		}
		if !ts.IsZero() {
			recordMaxTime(insp, ts.UTC())
		}
	}
}

func recordMaxTime(insp *orphanInspection, ts time.Time) {
	if !insp.hasJSONTime || ts.After(insp.lastActiveAt) {
		insp.lastActiveAt = ts
		insp.hasJSONTime = true
	}
}

func resolveOrphanLastActive(stateRoot *statefs.RepoRoot, wtKey string, insp *orphanInspection) time.Time {
	if insp.hasJSONTime {
		return insp.lastActiveAt
	}
	return worktreeFallbackModTime(stateRoot, wtKey)
}

func worktreeFallbackModTime(stateRoot *statefs.RepoRoot, wtKey string) time.Time {
	wtRel := path.Join(worktreesDirName, wtKey)
	var latest time.Time
	for _, rel := range []string{wtRel, path.Join(wtRel, lockFileName)} {
		info, err := stateRoot.Stat(rel)
		if err != nil {
			continue
		}
		mt := info.ModTime().UTC()
		if mt.After(latest) {
			latest = mt
		}
	}
	return latest
}

func isPastGrace(lastActive, gcNow time.Time, grace time.Duration) bool {
	return !lastActive.IsZero() && !gcNow.Before(lastActive) && gcNow.Sub(lastActive) >= grace
}

func dirRegularBytes(stateRoot *statefs.RepoRoot, dirRel string) int64 {
	entries, err := stateRoot.ReadDir(dirRel)
	if err != nil {
		return 0
	}
	var total int64
	for _, entry := range entries {
		if entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		if entry.IsDir() {
			total += dirRegularBytes(stateRoot, path.Join(dirRel, entry.Name()))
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

func dirEntryModTime(entry os.DirEntry) time.Time {
	info, err := entry.Info()
	if err != nil {
		return time.Time{}
	}
	return info.ModTime().UTC()
}

func parseRFC3339Time(raw string) (time.Time, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return time.Time{}, false
	}
	ts, err := time.Parse(time.RFC3339Nano, trimmed)
	if err != nil {
		return time.Time{}, false
	}
	return ts.UTC(), true
}

func randomHex8Bytes() string {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return fmt.Sprintf("%016x", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf[:])
}

func compareOldestNamedDir(a, b namedDirEntry) int {
	if a.modTime.Before(b.modTime) {
		return -1
	}
	if a.modTime.After(b.modTime) {
		return 1
	}
	return cmp.Compare(a.name, b.name)
}

func compareNewestSession(a, b sessionCandidate) int {
	if a.updatedAt.After(b.updatedAt) {
		return -1
	}
	if a.updatedAt.Before(b.updatedAt) {
		return 1
	}
	return cmp.Compare(b.sessionID, a.sessionID)
}

func compareOldestOrphan(a, b orphanCandidate) int {
	if a.lastActiveAt.Before(b.lastActiveAt) {
		return -1
	}
	if a.lastActiveAt.After(b.lastActiveAt) {
		return 1
	}
	return cmp.Compare(a.key, b.key)
}
