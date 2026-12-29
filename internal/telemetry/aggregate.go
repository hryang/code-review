package telemetry

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/statefs"
	"github.com/hryang/code-review/internal/timewindow"
)

const (
	scannerInitialBuf = 64 * 1024
	scannerMaxBuf     = 4 * 1024 * 1024
)

// StatsOptions controls filtering for Aggregate.
type StatsOptions struct {
	Since      string
	Lens       string
	Last       int
	Session    string
	Top        int
	WorktreeID string
	Now        func() time.Time
}

type parsedOutcome struct {
	outcome Outcome
	endedAt time.Time
	seq     int
}

type parsedEvent struct {
	event Event
	ts    time.Time
}

// Aggregate reads local JSONL telemetry files (including .1 backups) under
// <repo_state_dir>/stats/ and computes a read-only protocol.StatsEnvelope.
// Nil root or missing files return an empty envelope with nil error; corrupt lines are
// counted and surfaced in Warnings.
func Aggregate(root *statefs.RepoRoot, opts StatsOptions) (protocol.StatsEnvelope, error) { //nolint:gocritic // value param preserves public StatsOptions API
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	if opts.Last < 0 {
		return protocol.StatsEnvelope{}, fmt.Errorf("last must be non-negative, got %d", opts.Last)
	}
	if opts.Top < 0 {
		return protocol.StatsEnvelope{}, fmt.Errorf("top must be non-negative, got %d", opts.Top)
	}
	sessionFilter := strings.TrimSpace(opts.Session)
	if sessionFilter != "" && opts.Last > 0 {
		return protocol.StatsEnvelope{}, errors.New("session and last filters cannot be combined")
	}

	sinceTime, hasSince, err := timewindow.ParseSince(opts.Since, now().UTC())
	if err != nil {
		return protocol.StatsEnvelope{}, err
	}

	lensFilter := strings.TrimSpace(opts.Lens)
	env := protocol.StatsEnvelope{
		SchemaVersion: protocol.SchemaVersion,
		Window: protocol.StatsWindow{
			Since:   strings.TrimSpace(opts.Since),
			Lens:    lensFilter,
			Last:    opts.Last,
			Session: sessionFilter,
			Top:     opts.Top,
		},
		Warnings: []protocol.Warning{},
		Latency: protocol.StatsLatency{
			ByRole: []protocol.RoleLatency{},
		},
		Lenses:     []protocol.LensStats{},
		Precedents: []protocol.PrecedentStats{},
	}
	if root == nil {
		return env, nil
	}

	rawOutcomes, outcomeCorrupt, err := readJSONLFiles[Outcome](
		root,
		path.Join(statsDirName, OutcomesFileName+BackupSuffix),
		path.Join(statsDirName, OutcomesFileName),
		validOutcome,
	)
	if err != nil {
		return protocol.StatsEnvelope{}, err
	}
	rawEvents, eventCorrupt, err := readJSONLFiles[Event](
		root,
		path.Join(statsDirName, EventsFileName+BackupSuffix),
		path.Join(statsDirName, EventsFileName),
		validEvent,
	)
	if err != nil {
		return protocol.StatsEnvelope{}, err
	}

	corruptTotal := outcomeCorrupt + eventCorrupt
	if corruptTotal > 0 {
		env.Warnings = append(env.Warnings, protocol.Warning{
			Code:    protocol.WarningCorruptTelemetryLines,
			Message: fmt.Sprintf("skipped %d corrupt telemetry line(s)", corruptTotal),
		})
	}

	currentWorktree := strings.TrimSpace(opts.WorktreeID)
	if currentWorktree == "" {
		currentWorktree = root.Layout().WorktreeKey
	}

	outcomes := dedupOutcomes(rawOutcomes)
	events := filterEventsBySince(rawEvents, sinceTime, hasSince)
	outcomes = filterOutcomesBySince(outcomes, sinceTime, hasSince)
	if sessionFilter != "" {
		events = filterEventsForSession(events, sessionFilter, currentWorktree)
		outcomes = filterOutcomesForSession(outcomes, sessionFilter, currentWorktree)
	}

	if opts.Last > 0 {
		allowed := selectLastSessions(outcomes, events, opts.Last)
		outcomes = filterOutcomesBySessions(outcomes, allowed)
		events = filterEventsBySessions(events, allowed)
	}

	env.Sessions = computeSessions(outcomes, events)
	env.Latency = computeLatency(events, lensFilter)
	env.Lenses = computeLenses(outcomes, lensFilter)
	env.Precedents = computePrecedents(root, outcomes)
	if sessionFilter != "" {
		env.Session = buildSessionDiagnostics(sessionFilter, currentWorktree, outcomes, events, opts.Top)
	}

	return env, nil
}

func validOutcome(o *Outcome) bool {
	return o.SchemaVersion > 0 && o.SessionID != "" && o.EndedAt != "" && o.FinalStatus.Valid()
}

func validEvent(e *Event) bool {
	return e.SchemaVersion > 0 && e.SessionID != "" && e.Timestamp != "" && e.EventType.Valid()
}

func readJSONLFiles[T any](root *statefs.RepoRoot, backupRel, activeRel string, validate func(*T) bool) (items []T, corrupt int, err error) {
	for _, p := range []string{backupRel, activeRel} {
		fileItems, fileCorrupt, readErr := readSingleJSONL(root, p, validate)
		if readErr != nil {
			return nil, corrupt, readErr
		}
		items = append(items, fileItems...)
		corrupt += fileCorrupt
	}
	return items, corrupt, nil
}

func readSingleJSONL[T any](root *statefs.RepoRoot, relPath string, validate func(*T) bool) (items []T, corrupt int, err error) {
	f, openErr := root.Open(relPath)
	if openErr != nil {
		if errors.Is(openErr, os.ErrNotExist) {
			return nil, 0, nil
		}
		return nil, 0, fmt.Errorf("open telemetry file %s: %w", path.Base(relPath), openErr)
	}
	defer func() { _ = f.Close() }()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, scannerInitialBuf), scannerMaxBuf)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var item T
		if unmarshalErr := json.Unmarshal(line, &item); unmarshalErr != nil || !validate(&item) {
			corrupt++
			continue
		}
		items = append(items, item)
	}
	if scanErr := scanner.Err(); scanErr != nil {
		corrupt++
	}
	return items, corrupt, nil
}

func sessionIdentityKey(worktreeID, sessionID string) string {
	return worktreeID + "\x00" + sessionID
}

func dedupOutcomes(raw []Outcome) []parsedOutcome {
	bySession := make(map[string]parsedOutcome, len(raw))
	for i := range raw {
		o := &raw[i]
		endedAt, err := time.Parse(time.RFC3339Nano, o.EndedAt)
		if err != nil {
			endedAt = time.Time{}
		}
		cur := parsedOutcome{outcome: *o, endedAt: endedAt.UTC(), seq: i}
		key := sessionIdentityKey(o.WorktreeID, o.SessionID)
		prev, exists := bySession[key]
		if !exists || !cur.endedAt.Before(prev.endedAt) {
			bySession[key] = cur
		}
	}

	out := make([]parsedOutcome, 0, len(bySession))
	for k := range bySession {
		out = append(out, bySession[k])
	}
	slices.SortFunc(out, func(a, b parsedOutcome) int {
		if c := a.endedAt.Compare(b.endedAt); c != 0 {
			return c
		}
		if c := cmp.Compare(a.outcome.WorktreeID, b.outcome.WorktreeID); c != 0 {
			return c
		}
		if c := cmp.Compare(a.outcome.SessionID, b.outcome.SessionID); c != 0 {
			return c
		}
		return cmp.Compare(a.seq, b.seq)
	})
	return out
}

func filterEventsForSession(events []parsedEvent, sessionID, worktreeID string) []parsedEvent {
	var preferred, fallback []parsedEvent
	for i := range events {
		e := &events[i]
		if e.event.SessionID != sessionID {
			continue
		}
		fallback = append(fallback, *e)
		if e.event.WorktreeID == "" || worktreeID == "" || e.event.WorktreeID == worktreeID {
			preferred = append(preferred, *e)
		}
	}
	if len(preferred) > 0 {
		return preferred
	}
	return fallback
}

func filterOutcomesForSession(outcomes []parsedOutcome, sessionID, worktreeID string) []parsedOutcome {
	var preferred, fallback []parsedOutcome
	for i := range outcomes {
		o := &outcomes[i]
		if o.outcome.SessionID != sessionID {
			continue
		}
		fallback = append(fallback, *o)
		if o.outcome.WorktreeID == "" || worktreeID == "" || o.outcome.WorktreeID == worktreeID {
			preferred = append(preferred, *o)
		}
	}
	if len(preferred) > 0 {
		return preferred
	}
	return fallback
}

func filterOutcomesBySince(outcomes []parsedOutcome, since time.Time, hasSince bool) []parsedOutcome {
	if !hasSince {
		return outcomes
	}
	filtered := make([]parsedOutcome, 0, len(outcomes))
	for i := range outcomes {
		if !outcomes[i].endedAt.Before(since) {
			filtered = append(filtered, outcomes[i])
		}
	}
	return filtered
}

func filterEventsBySince(raw []Event, since time.Time, hasSince bool) []parsedEvent {
	out := make([]parsedEvent, 0, len(raw))
	for i := range raw {
		e := &raw[i]
		ts, err := time.Parse(time.RFC3339Nano, e.Timestamp)
		if err != nil {
			ts = time.Time{}
		}
		ts = ts.UTC()
		if hasSince && ts.Before(since) {
			continue
		}
		out = append(out, parsedEvent{event: *e, ts: ts})
	}
	return out
}

func selectLastSessions(outcomes []parsedOutcome, events []parsedEvent, last int) map[string]bool {
	type sessionTS struct {
		id string
		ts time.Time
	}
	latest := make(map[string]time.Time, len(outcomes))
	for i := range outcomes {
		o := &outcomes[i]
		key := sessionIdentityKey(o.outcome.WorktreeID, o.outcome.SessionID)
		if prev, ok := latest[key]; !ok || o.endedAt.After(prev) {
			latest[key] = o.endedAt
		}
	}
	for i := range events {
		e := &events[i]
		key := sessionIdentityKey(e.event.WorktreeID, e.event.SessionID)
		if prev, ok := latest[key]; !ok || e.ts.After(prev) {
			latest[key] = e.ts
		}
	}

	all := make([]sessionTS, 0, len(latest))
	for id, ts := range latest {
		all = append(all, sessionTS{id: id, ts: ts})
	}
	slices.SortFunc(all, func(a, b sessionTS) int {
		if c := a.ts.Compare(b.ts); c != 0 {
			return c
		}
		return cmp.Compare(a.id, b.id)
	})

	start := max(0, len(all)-last)
	allowed := make(map[string]bool, len(all)-start)
	for _, s := range all[start:] {
		allowed[s.id] = true
	}
	return allowed
}

func filterOutcomesBySessions(outcomes []parsedOutcome, allowed map[string]bool) []parsedOutcome {
	out := make([]parsedOutcome, 0, len(outcomes))
	for i := range outcomes {
		key := sessionIdentityKey(outcomes[i].outcome.WorktreeID, outcomes[i].outcome.SessionID)
		if allowed[key] {
			out = append(out, outcomes[i])
		}
	}
	return out
}

func filterEventsBySessions(events []parsedEvent, allowed map[string]bool) []parsedEvent {
	out := make([]parsedEvent, 0, len(events))
	for i := range events {
		key := sessionIdentityKey(events[i].event.WorktreeID, events[i].event.SessionID)
		if allowed[key] {
			out = append(out, events[i])
		}
	}
	return out
}

func computeSessions(outcomes []parsedOutcome, events []parsedEvent) protocol.StatsSessions {
	var stats protocol.StatsSessions
	outcomeSessions := make(map[string]bool, len(outcomes))
	rounds := make([]int, 0, len(outcomes))
	roundSum := 0

	for i := range outcomes {
		o := &outcomes[i]
		outcomeSessions[sessionIdentityKey(o.outcome.WorktreeID, o.outcome.SessionID)] = true
		stats.Total++
		switch o.outcome.FinalStatus {
		case protocol.SessionStatusApproved:
			stats.Approved++
		case protocol.SessionStatusEscalated:
			stats.Escalated++
		case protocol.SessionStatusAborted:
			stats.Aborted++
		case protocol.SessionStatusActive:
			// Active outcomes are not expected in terminal ledger.
		default:
			// Ignore unknown statuses already filtered out.
		}
		if o.outcome.TotalRounds > 0 {
			rounds = append(rounds, o.outcome.TotalRounds)
			roundSum += o.outcome.TotalRounds
		}
	}

	abortedOnly := make(map[string]int)
	for i := range events {
		e := &events[i]
		key := sessionIdentityKey(e.event.WorktreeID, e.event.SessionID)
		if outcomeSessions[key] {
			continue
		}
		if e.event.EventType == EventTypeSessionAborted {
			if e.event.Round > abortedOnly[key] {
				abortedOnly[key] = e.event.Round
			}
		}
	}
	for _, r := range abortedOnly {
		stats.Total++
		stats.Aborted++
		if r > 0 {
			rounds = append(rounds, r)
			roundSum += r
		}
	}

	if len(rounds) > 0 {
		stats.AvgRounds = float64(roundSum) / float64(len(rounds))
		slices.Sort(rounds)
		stats.P95Rounds = float64(percentileInt(rounds, 95))
	}
	return stats
}

type roleAcc struct {
	runs                int
	skipped             int
	timeouts            int
	envUnavailable      int
	schemaRetries       int
	durations           []int64
	inputTokens         int64
	uncachedInputTokens int64
	cacheWriteTokens    int64
	cachedTokens        int64
	outputTokens        int64
	costUSD             float64
	costAccuracy        protocol.CostAccuracy
}

func computeLatency(events []parsedEvent, lensFilter string) protocol.StatsLatency {
	var snapshotMs []int64
	var compileMs []int64
	byRole := make(map[string]*roleAcc)

	for i := range events {
		e := &events[i]
		switch e.event.EventType {
		case EventTypeRoundLifecycle:
			p := e.event.RoundLifecycle
			if p != nil && (p.Phase == PhaseStart || p.Phase == PhaseReply) {
				snapshotMs = append(snapshotMs, p.SnapshotMs)
				compileMs = append(compileMs, p.ContextCompileMs)
			}
		case EventTypeRunnerInvocation:
			p := e.event.RunnerInvocation
			if p == nil || !matchesLensRole(p.Role, lensFilter) {
				continue
			}
			acc := byRole[p.Role]
			if acc == nil {
				acc = &roleAcc{}
				byRole[p.Role] = acc
			}
			accumulateRole(acc, p)
		case EventTypeGuardrailTriggered, EventTypeSessionAborted:
			// Not latency samples.
		default:
			// Ignore unknown event types.
		}
	}

	slices.Sort(snapshotMs)
	slices.Sort(compileMs)

	roles := make([]protocol.RoleLatency, 0, len(byRole))
	for role, acc := range byRole {
		slices.Sort(acc.durations)
		rl := protocol.RoleLatency{
			Role:                role,
			Runs:                acc.runs,
			Skipped:             acc.skipped,
			P50Ms:               percentileInt64(acc.durations, 50),
			P95Ms:               percentileInt64(acc.durations, 95),
			InputTokens:         acc.inputTokens,
			UncachedInputTokens: acc.uncachedInputTokens,
			CacheWriteTokens:    acc.cacheWriteTokens,
			CachedTokens:        acc.cachedTokens,
			OutputTokens:        acc.outputTokens,
			CostUSD:             acc.costUSD,
			CostAccuracy:        acc.costAccuracy,
		}
		if acc.runs > 0 {
			denom := float64(acc.runs)
			rl.TimeoutRate = float64(acc.timeouts) / denom
			rl.EnvUnavailableRate = float64(acc.envUnavailable) / denom
			rl.SchemaRetryRate = float64(acc.schemaRetries) / denom
		}
		roles = append(roles, rl)
	}
	slices.SortFunc(roles, func(a, b protocol.RoleLatency) int {
		return cmp.Compare(a.Role, b.Role)
	})

	totalCost, exactCost, estimatedCost := aggregateRoleCosts(roles)
	return protocol.StatsLatency{
		SnapshotP50Ms:       percentileInt64(snapshotMs, 50),
		ContextCompileP50Ms: percentileInt64(compileMs, 50),
		TotalCostUSD:        totalCost,
		ExactCostUSD:        exactCost,
		EstimatedCostUSD:    estimatedCost,
		ByRole:              roles,
	}
}

func aggregateRoleCosts(roles []protocol.RoleLatency) (total, exact, estimated float64) {
	for i := range roles {
		cost := roles[i].CostUSD
		total += cost
		switch roles[i].CostAccuracy {
		case protocol.CostAccuracyExact:
			exact += cost
		case protocol.CostAccuracyEstimated:
			estimated += cost
		default:
			if cost != 0 {
				estimated += cost
			}
		}
	}
	return total, exact, estimated
}

func accumulateRole(acc *roleAcc, p *RunnerInvocationPayload) {
	if p.Status == RunnerStatusSkipped {
		acc.skipped++
		return
	}
	acc.runs++
	acc.durations = append(acc.durations, p.DurationMs)
	if p.InputTokens != nil {
		acc.inputTokens += *p.InputTokens
	}
	if p.UncachedInputTokens != nil {
		acc.uncachedInputTokens += *p.UncachedInputTokens
	}
	if p.CacheWriteTokens != nil {
		acc.cacheWriteTokens += *p.CacheWriteTokens
	}
	if p.CachedTokens != nil {
		acc.cachedTokens += *p.CachedTokens
	}
	if p.OutputTokens != nil {
		acc.outputTokens += *p.OutputTokens
	}
	if p.CostUSD != nil {
		acc.costUSD += *p.CostUSD
	}
	acc.costAccuracy = mergeCostAccuracy(acc.costAccuracy, p.CostAccuracy)
	switch p.Status {
	case RunnerStatusTimeout:
		acc.timeouts++
	case RunnerStatusEnvUnavailable:
		acc.envUnavailable++
	case RunnerStatusSchemaRetryOK, RunnerStatusSchemaRetryFailed:
		acc.schemaRetries++
	case RunnerStatusOK, RunnerStatusSkipped, RunnerStatusError:
		// No special failure rate bucket.
	default:
		// Unknown status ignored.
	}
}

func mergeCostAccuracy(current, next protocol.CostAccuracy) protocol.CostAccuracy {
	if next == "" {
		return current
	}
	if current == "" {
		return next
	}
	if current == next {
		return current
	}
	return protocol.CostAccuracyEstimated
}

func matchesLensRole(role, lensFilter string) bool {
	if lensFilter == "" {
		return true
	}
	return role == lensFilter || role == "lens:"+lensFilter
}

func computeLenses(outcomes []parsedOutcome, lensFilter string) []protocol.LensStats {
	byLens := make(map[string]*protocol.LensStats)
	for i := range outcomes {
		findings := outcomes[i].outcome.Findings
		for j := range findings {
			recordBlockingFinding(byLens, &findings[j], lensFilter)
		}
	}

	out := make([]protocol.LensStats, 0, len(byLens))
	for _, ls := range byLens {
		if denom := PrecisionDenominator(*ls); denom > 0 {
			ls.PrecisionAtBlocking = float64(ls.Fixed+ls.UpheldThenFixed) / float64(denom)
		}
		out = append(out, *ls)
	}
	slices.SortFunc(out, func(a, b protocol.LensStats) int {
		return cmp.Compare(a.Lens, b.Lens)
	})
	return out
}

func recordBlockingFinding(byLens map[string]*protocol.LensStats, f *FindingOutcome, lensFilter string) {
	if f.Severity != protocol.SeverityBlocking {
		return
	}
	seen := make(map[string]bool, len(f.Lenses))
	for _, lens := range f.Lenses {
		if lens == "" || seen[lens] {
			continue
		}
		if lensFilter != "" && lens != lensFilter {
			continue
		}
		seen[lens] = true
		ls := byLens[lens]
		if ls == nil {
			ls = &protocol.LensStats{Lens: lens}
			byLens[lens] = ls
		}
		accumulateFindingResolution(ls, f.Resolution)
	}
}

func accumulateFindingResolution(ls *protocol.LensStats, res FindingResolution) {
	ls.BlockingTotal++
	switch res {
	case ResolutionFixed:
		ls.Fixed++
	case ResolutionUpheldThenFixed:
		ls.UpheldThenFixed++
	case ResolutionRebuttalAccepted:
		ls.RebuttalAccepted++
	case ResolutionOverruled:
		ls.Overruled++
	case ResolutionExempted:
		ls.Exempted++
	case ResolutionAdvisoryInformational, ResolutionOpenAborted:
		// Excluded from Precision @ Blocking numerator and denominator.
	default:
		// Unknown resolution ignored.
	}
}

type precedentFrontmatter struct {
	ID   string                 `yaml:"id"`
	Kind protocol.PrecedentKind `yaml:"kind"`
}

func computePrecedents(root *statefs.RepoRoot, outcomes []parsedOutcome) []protocol.PrecedentStats {
	hits := make(map[string]int)
	for i := range outcomes {
		for id, count := range outcomes[i].outcome.PrecedentHits {
			hits[id] += count
		}
	}

	activeKinds := loadActivePrecedentKinds(root)
	merged := make(map[string]protocol.PrecedentStats, len(activeKinds)+len(hits))

	for id, kind := range activeKinds {
		h := hits[id]
		merged[id] = protocol.PrecedentStats{
			ID:      id,
			Kind:    kind,
			Hits:    h,
			ZeroHit: h == 0,
		}
	}
	for id, h := range hits {
		if _, exists := merged[id]; exists {
			continue
		}
		merged[id] = protocol.PrecedentStats{
			ID:      id,
			Hits:    h,
			ZeroHit: h == 0,
		}
	}

	out := make([]protocol.PrecedentStats, 0, len(merged))
	for _, ps := range merged {
		out = append(out, ps)
	}
	slices.SortFunc(out, func(a, b protocol.PrecedentStats) int {
		return cmp.Compare(a.ID, b.ID)
	})
	return out
}

func loadActivePrecedentKinds(root *statefs.RepoRoot) map[string]protocol.PrecedentKind {
	entries, err := root.ReadDir(precedentsDir)
	if err != nil {
		return nil
	}
	kinds := make(map[string]protocol.PrecedentKind, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".md") {
			continue
		}
		data, err := root.ReadFile(path.Join(precedentsDir, entry.Name()))
		if err != nil {
			continue
		}
		fm := parsePrecedentFrontmatter(data)
		id := strings.TrimSpace(fm.ID)
		if id == "" {
			id = strings.TrimSuffix(entry.Name(), ".md")
		}
		kinds[id] = fm.Kind
	}
	return kinds
}

func parsePrecedentFrontmatter(data []byte) precedentFrontmatter {
	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	if !strings.HasPrefix(text, "---\n") {
		return precedentFrontmatter{}
	}
	rest := text[len("---\n"):]
	yamlBlock, _, found := strings.Cut(rest, "\n---")
	if !found {
		return precedentFrontmatter{}
	}
	var fm precedentFrontmatter
	if err := yaml.Unmarshal([]byte(yamlBlock), &fm); err != nil {
		return precedentFrontmatter{}
	}
	return fm
}

func percentileInt(sorted []int, pct int) int {
	n := len(sorted)
	if n == 0 {
		return 0
	}
	idx := int(math.Ceil(float64(pct)/100.0*float64(n))) - 1
	idx = max(0, min(idx, n-1))
	return sorted[idx]
}

func percentileInt64(sorted []int64, pct int) int64 {
	n := len(sorted)
	if n == 0 {
		return 0
	}
	idx := int(math.Ceil(float64(pct)/100.0*float64(n))) - 1
	idx = max(0, min(idx, n-1))
	return sorted[idx]
}
