package learn

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/hryang/code-review/internal/memory"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/testutil"
)

func TestParseSince(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		name    string
		raw     string
		wantOK  bool
		want    time.Time
		wantErr bool
	}{
		{name: "empty", raw: "", wantOK: false},
		{name: "rfc3339", raw: "2026-12-01T10:00:00Z", wantOK: true, want: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)},
		{name: "date only", raw: "2026-12-10", wantOK: true, want: time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)},
		{name: "hours duration", raw: "48h", wantOK: true, want: now.Add(-48 * time.Hour)},
		{name: "days shorthand", raw: "7d", wantOK: true, want: now.Add(-7 * 24 * time.Hour)},
		{name: "negative duration", raw: "-24h", wantErr: true},
		{name: "bogus", raw: "last-week", wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok, err := ParseSince(tc.raw, now)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ParseSince(%q) expected error, got nil", tc.raw)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseSince(%q) unexpected error: %v", tc.raw, err)
			}
			if ok != tc.wantOK {
				t.Fatalf("ParseSince(%q) ok=%v, want %v", tc.raw, ok, tc.wantOK)
			}
			if ok && !got.Equal(tc.want) {
				t.Fatalf("ParseSince(%q) = %s, want %s", tc.raw, got, tc.want)
			}
		})
	}
}

func TestTruncateAndFiltering(t *testing.T) {
	// PR body > 60 lines gets truncated to 60 lines.
	lines := make([]string, 85)
	for i := range lines {
		lines[i] = fmt.Sprintf("line %02d", i+1)
	}
	truncatedLines := strings.Split(TruncatePRBody(strings.Join(lines, "\n")), "\n")
	if len(truncatedLines) != 60 {
		t.Fatalf("TruncatePRBody lines = %d, want 60", len(truncatedLines))
	}

	// PR body > 4096 bytes with multibyte UTF-8 truncates cleanly on rune boundary.
	longUTF8 := strings.Repeat("\u00e9", 3000) // 6000 bytes of multi-byte UTF-8
	gotUTF8 := TruncatePRBody(longUTF8)
	if len(gotUTF8) > maxPRBodyBytes {
		t.Fatalf("TruncatePRBody bytes = %d, want <= %d", len(gotUTF8), maxPRBodyBytes)
	}
	if !utf8.ValidString(gotUTF8) {
		t.Fatalf("TruncatePRBody produced invalid UTF-8")
	}

	// Diff hunk > 40 lines retains trailing 40 lines.
	hunkLines := make([]string, 65)
	for i := range hunkLines {
		hunkLines[i] = fmt.Sprintf("+hunk line %02d", i+1)
	}
	gotHunk := strings.Split(TruncateDiffHunk(strings.Join(hunkLines, "\n")), "\n")
	if len(gotHunk) != 40 || gotHunk[0] != "+hunk line 26" || gotHunk[39] != "+hunk line 65" {
		t.Fatalf("unexpected TruncateDiffHunk result: len=%d first=%q last=%q", len(gotHunk), gotHunk[0], gotHunk[len(gotHunk)-1])
	}

	// Bot and trivial comment filtering.
	if !IsBotAuthor("dependabot[bot]", false) || !IsBotAuthor("renovate-bot", false) || !IsBotAuthor("human", true) {
		t.Fatalf("expected bot authors to be filtered")
	}
	if IsBotAuthor("alice", false) {
		t.Fatalf("human author wrongly treated as bot")
	}
	for _, trivial := range []string{"", "LGTM!", "nit: rename", "+1", "looks good to me", "looks good to me, ship it!"} {
		if !IsTrivialComment(trivial) {
			t.Errorf("expected %q to be trivial", trivial)
		}
	}
	if IsTrivialComment("Please propagate ctx into the repository call so cancellations stop work promptly.") {
		t.Errorf("meaningful review comment wrongly marked trivial")
	}
}

func TestRunInputFileDistillDedupeDryRunAndIsolation(t *testing.T) {
	fix := testutil.NewRepoFixture(t)
	fix.WriteFile(".golangci.yml", []byte("version: \"2\"\n"))
	fix.WriteFile("CODING_STANDARDS.md", []byte("# Standards\n"))
	fix.WriteFile("internal/store/db.go", []byte("package store\n"))
	fix.CommitAll("add linter, standards, and store")
	snap := fix.SnapshotRealGitState()

	rr := fix.OpenRepoRoot()
	fix.WritePrecedent(memory.Precedent{
		ID:        "existing-active",
		Kind:      protocol.PrecedentKindRule,
		Scope:     []string{"internal/store/**"},
		Source:    "manual",
		CreatedAt: "2026-12-20",
		Body:      "Already accepted.",
	})
	if _, err := memory.DraftCandidate(rr, memory.Precedent{
		ID:        "existing-candidate",
		Kind:      protocol.PrecedentKindRule,
		Scope:     []string{"internal/store/**"},
		Source:    "pr-learn:#1",
		CreatedAt: "2026-12-20",
		Body:      "Already drafted.",
	}); err != nil {
		t.Fatalf("seed candidate: %v", err)
	}

	prs := []PRRecord{
		{
			Number:       12,
			Title:        "Enforce context cancellation in store queries",
			Body:         strings.Repeat("Design motivation line\n", 80),
			MergedAt:     "2026-12-18T10:00:00Z",
			ChangedFiles: []string{"internal/store/db.go"},
			Reviews: []PRReview{
				{Author: "alice", State: "CHANGES_REQUESTED", Body: "Please keep SQL query helpers accepting context.Context as the first parameter for graceful cancellation."},
				{Author: "codecov[bot]", State: "COMMENTED", Body: "Coverage dropped by 0.2% across internal/store/db.go in this pull request."},
			},
			Comments: []PRComment{
				{Author: "bob", Body: "LGTM!"},
			},
			Threads: []PRThread{
				{
					Author:   "carol",
					Path:     "internal/store/db.go",
					DiffHunk: strings.Repeat("+line\n", 55),
					Body:     "We intentionally allow prepared statement caching in internal/store/ to keep p99 latency predictable.",
				},
				{
					Author: "review-bot",
					Path:   "internal/store/db.go",
					Body:   "Automated style bot comment long enough to exceed twenty characters.",
				},
			},
		},
		{
			Number:       2,
			Title:        "Old merged PR outside since window",
			MergedAt:     "2026-10-01T00:00:00Z",
			ChangedFiles: []string{"internal/store/db.go"},
			Comments: []PRComment{
				{Author: "alice", Body: "This older discussion should be excluded by the since filter window."},
			},
		},
	}

	inputPath := filepath.Join(t.TempDir(), "prs.json")
	rawPRs, err := json.Marshal(prs)
	if err != nil {
		t.Fatalf("marshal prs: %v", err)
	}
	if writeErr := os.WriteFile(inputPath, rawPRs, 0o600); writeErr != nil {
		t.Fatalf("write input prs.json: %v", writeErr)
	}

	distillResp := DistillOutput{
		Candidates: []DistillCandidate{
			{
				SuggestedID:     "store-ctx-first",
				Kind:            protocol.PrecedentKindRule,
				Scope:           []string{"internal/store/**"},
				Title:           "Pass context first in store helpers",
				Principle:       "Accept context.Context as the first parameter in all store query functions.",
				Rationale:       "Ensures request cancellations terminate in-flight database queries cleanly.",
				GoodExample:     "func (s *Store) Load(ctx context.Context, id string) error",
				EnforcementHint: protocol.EnforcementMechanicalCheck,
				SourcePRs:       []int{12, 12},
			},
			{
				SuggestedID:     "store-adr-cache",
				Kind:            protocol.PrecedentKindExemption,
				Scope:           []string{"internal/store/**"},
				Title:           "Prepared statement cache trade-off",
				Principle:       "Keep bounded prepared statement caching inside internal/store/.",
				Rationale:       "Trades small per-connection memory for predictable p99 latency.",
				GoodExample:     "",
				EnforcementHint: protocol.EnforcementADRDecision,
				SourcePRs:       []int{12},
			},
			{
				SuggestedID:     "store-judgment",
				Kind:            protocol.PrecedentKindRule,
				Scope:           []string{"internal/store/**"},
				Title:           "Semantic transaction boundary",
				Principle:       "Keep transaction scopes narrow around cohesive aggregate mutations.",
				Rationale:       "Avoids holding row locks across external RPC calls.",
				GoodExample:     "internal/store/db.go",
				EnforcementHint: protocol.EnforcementJudgmentRule,
				SourcePRs:       []int{12},
			},
			{
				SuggestedID:     "existing-active",
				Kind:            protocol.PrecedentKindRule,
				Scope:           []string{"internal/store/**"},
				Title:           "Dup active",
				Principle:       "Duplicate of active precedent.",
				Rationale:       "Should be skipped.",
				EnforcementHint: protocol.EnforcementJudgmentRule,
				SourcePRs:       []int{12},
			},
			{
				SuggestedID:     "existing-candidate",
				Kind:            protocol.PrecedentKindRule,
				Scope:           []string{"internal/store/**"},
				Title:           "Dup candidate",
				Principle:       "Duplicate of candidate precedent.",
				Rationale:       "Should be skipped.",
				EnforcementHint: protocol.EnforcementJudgmentRule,
				SourcePRs:       []int{12},
			},
		},
	}
	respBytes, err := json.Marshal(distillResp)
	if err != nil {
		t.Fatalf("marshal distillResp: %v", err)
	}

	sr := testutil.NewScriptedRunner()
	sr.OnRole("learn-distiller", testutil.ScriptedResponse{
		Result: protocol.RunResult{JSON: respBytes},
	})

	// First verify --dry-run writes nothing to disk.
	drySummary, err := Run(t.Context(), &Options{
		RepoRoot:  fix.RepoDir,
		StateRoot: rr,
		InputPath: inputPath,
		Since:     "2026-12-01",
		Runner:    sr,
		DryRun:    true,
		Now:       func() time.Time { return time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC) },
	})
	if err != nil {
		t.Fatalf("dry-run failed: %v", err)
	}
	if !drySummary.DryRun || drySummary.SourceMode != SourceModeInputFile {
		t.Fatalf("unexpected dry-run summary header: %+v", drySummary)
	}
	if drySummary.PRsScanned != 1 || drySummary.ThreadsTotal != 5 || drySummary.ThreadsFiltered != 2 {
		t.Fatalf("unexpected dry-run counts: %+v", drySummary)
	}
	if len(drySummary.Candidates) != 3 || len(drySummary.SkippedDuplicates) != 2 {
		t.Fatalf("unexpected dry-run candidates/dups: %+v", drySummary)
	}
	if _, statErr := os.Stat(filepath.Join(fix.RepoStateDir(), "candidates", "store-ctx-first.md")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("dry-run unexpectedly wrote candidate file: %v", statErr)
	}

	// Verify prompt injected LinterConfigs, CanonicalDocs, existing IDs, and used SandboxRepoReadOnly.
	reqs := sr.RequestsForRole("learn-distiller")
	if len(reqs) != 1 {
		t.Fatalf("expected 1 runner call, got %d", len(reqs))
	}
	if reqs[0].SandboxMode != protocol.SandboxRepoReadOnly {
		t.Fatalf("SandboxMode = %q, want %q", reqs[0].SandboxMode, protocol.SandboxRepoReadOnly)
	}
	for _, want := range []string{".golangci.yml", "CODING_STANDARDS.md", "existing-active", "existing-candidate"} {
		if !strings.Contains(reqs[0].Prompt, want) {
			t.Errorf("prompt missing %q", want)
		}
	}

	// Now run without DryRun and verify candidates/ isolation and 3-part markdown.
	liveSummary, err := Run(t.Context(), &Options{
		RepoRoot:  fix.RepoDir,
		StateRoot: rr,
		InputPath: inputPath,
		Since:     "2026-12-01",
		Runner:    sr,
		Now:       func() time.Time { return time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC) },
	})
	if err != nil {
		t.Fatalf("live Run failed: %v", err)
	}
	if len(liveSummary.Candidates) != 3 {
		t.Fatalf("expected 3 drafted candidates, got %d", len(liveSummary.Candidates))
	}

	// Verify active precedents/ still only has existing-active (no leak from learn!).
	active, _, err := memory.LoadPrecedents(rr, fix.RepoDir)
	if err != nil {
		t.Fatalf("LoadPrecedents: %v", err)
	}
	if len(active) != 1 || active[0].ID != "existing-active" {
		t.Fatalf("learn leaked into active precedents/: %+v", active)
	}

	// Verify 3-part markdown with Good Example and omitted Good Example when empty.
	rawCtx, err := os.ReadFile(filepath.Join(fix.RepoStateDir(), "candidates", "store-ctx-first.md"))
	if err != nil {
		t.Fatalf("read store-ctx-first.md: %v", err)
	}
	for _, needle := range []string{"enforcement_hint: mechanical_check", "source: pr-learn:#12", "## Principle", "## Why / Trade-off", "## Good Example"} {
		if !strings.Contains(string(rawCtx), needle) {
			t.Errorf("store-ctx-first.md missing %q:\n%s", needle, string(rawCtx))
		}
	}

	rawADR, err := os.ReadFile(filepath.Join(fix.RepoStateDir(), "candidates", "store-adr-cache.md"))
	if err != nil {
		t.Fatalf("read store-adr-cache.md: %v", err)
	}
	if !strings.Contains(string(rawADR), "enforcement_hint: adr_decision") {
		t.Errorf("store-adr-cache.md missing adr_decision hint:\n%s", string(rawADR))
	}
	if strings.Contains(string(rawADR), "## Good Example") {
		t.Errorf("store-adr-cache.md should omit empty Good Example section:\n%s", string(rawADR))
	}

	fix.AssertWorkspaceUntouched(snap)
}

func TestRunZeroThreadsShortCircuits(t *testing.T) {
	fix := testutil.NewRepoFixture(t)
	prs := []PRRecord{
		{
			Number: 7,
			Title:  "Only bots and lgtm",
			Reviews: []PRReview{
				{Author: "dependabot[bot]", Body: "Automated dependency update summary exceeding twenty chars."},
			},
			Comments: []PRComment{
				{Author: "alice", Body: "LGTM"},
			},
		},
	}
	inputPath := filepath.Join(t.TempDir(), "empty.json")
	raw, _ := json.Marshal(prs)
	if err := os.WriteFile(inputPath, raw, 0o600); err != nil {
		t.Fatalf("write input: %v", err)
	}

	sr := testutil.NewScriptedRunner()
	summary, err := Run(t.Context(), &Options{
		RepoRoot:  fix.RepoDir,
		InputPath: inputPath,
		Runner:    sr,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if summary.ThreadsTotal != 2 || summary.ThreadsFiltered != 0 || len(summary.Candidates) != 0 {
		t.Fatalf("unexpected short-circuit summary: %+v", summary)
	}
	if len(sr.Requests()) != 0 {
		t.Fatalf("expected 0 runner calls on zero filtered discussions, got %d", len(sr.Requests()))
	}
}

func TestLoadPRsFromFileEnvelopeAndErrors(t *testing.T) {
	dir := t.TempDir()
	envPath := filepath.Join(dir, "env.json")
	if err := os.WriteFile(envPath, []byte(`{"prs":[{"number":9,"title":"wrapped"}]}`), 0o600); err != nil {
		t.Fatalf("write env.json: %v", err)
	}
	prs, err := LoadPRsFromFile(envPath)
	if err != nil || len(prs) != 1 || prs[0].Number != 9 {
		t.Fatalf("LoadPRsFromFile envelope = (%+v, %v), want 1 PR #9", prs, err)
	}

	badPath := filepath.Join(dir, "bad.json")
	if writeErr := os.WriteFile(badPath, []byte(`{"wrong":[]}`), 0o600); writeErr != nil {
		t.Fatalf("write bad.json: %v", writeErr)
	}
	if _, err := LoadPRsFromFile(badPath); err == nil {
		t.Fatalf("expected error for object without prs field")
	}
}

func TestFetchPRsViaFakeGHReadOnlyAndAuthError(t *testing.T) {
	var calls [][]string
	runCmd := func(_ context.Context, name string, args ...string) ([]byte, error) {
		calls = append(calls, append([]string{name}, args...))
		if len(args) >= 2 && args[0] == "repo" && args[1] == "view" {
			return []byte("acme/widget\n"), nil
		}
		if len(args) >= 2 && args[0] == "pr" && args[1] == "list" {
			return []byte(`[{"number":42,"title":"Add retry","body":"Motivation","mergedAt":"2026-12-19T00:00:00Z","files":[{"path":"pkg/retry.go"}],"reviews":[{"author":{"login":"alice"},"state":"CHANGES_REQUESTED","body":"Please add jitter to exponential backoff retries."}],"comments":[]}]`), nil
		}
		if len(args) >= 2 && args[0] == "api" && args[1] == "repos/acme/widget/pulls/42/comments" {
			return []byte(`[{"user":{"login":"bob","type":"User"},"path":"pkg/retry.go","diff_hunk":"@@ -1 +1 @@\n+retry()","body":"Document max retry budget on the public client option.","html_url":"https://example.invalid/42"}]`), nil
		}
		return nil, fmt.Errorf("unexpected command: %s %v", name, args)
	}

	prs, mode, err := FetchPRs(t.Context(), &Options{
		GHBin:  "gh",
		RunCmd: runCmd,
	}, 10)
	if err != nil {
		t.Fatalf("FetchPRs fake gh: %v", err)
	}
	if mode != SourceModeGH || len(prs) != 1 || prs[0].Number != 42 || len(prs[0].Threads) != 1 {
		t.Fatalf("unexpected fake gh result: mode=%q prs=%+v", mode, prs)
	}
	if len(calls) != 3 {
		t.Fatalf("expected 3 read-only gh calls, got %d: %v", len(calls), calls)
	}
	for _, call := range calls {
		for _, arg := range call {
			if slices.Contains([]string{"-X", "--method", "-f", "-F", "post", "patch", "delete"}, strings.ToLower(arg)) {
				t.Fatalf("non-read-only gh flag detected in %v", call)
			}
		}
	}

	// Unauthenticated error includes actionable hint.
	_, _, err = FetchPRs(t.Context(), &Options{
		GHBin: "gh",
		RunCmd: func(context.Context, string, ...string) ([]byte, error) {
			return nil, errors.New("exit status 1: HTTP 401: Bad credentials")
		},
	}, 10)
	if err == nil || !strings.Contains(err.Error(), "gh auth login") || !strings.Contains(err.Error(), "--input") {
		t.Fatalf("expected actionable auth error, got %v", err)
	}
}

func TestLearnRunPassesEphemeralFlag(t *testing.T) {
	f := testutil.NewRepoFixture(t)
	stateRoot := f.OpenRepoRoot()
	inputPath := filepath.Join(t.TempDir(), "prs.json")
	raw := `[{"number":7,"title":"Refactor","body":"b","merged_at":"2026-12-20T00:00:00Z","changed_files":["a.go"],"reviews":[{"author":"alice","is_bot":false,"state":"CHANGES_REQUESTED","body":"Always wrap external IO errors with explicit operation context."}],"comments":[],"threads":[]}]`
	if err := os.WriteFile(inputPath, []byte(raw), 0o600); err != nil {
		t.Fatalf("write input: %v", err)
	}

	for _, keep := range []bool{false, true} {
		var captured protocol.RunRequest
		sr := testutil.NewScriptedRunner()
		sr.OnRoleFunc("learn-distiller", func(_ context.Context, req protocol.RunRequest, _ int) (protocol.RunResult, error) {
			captured = req
			return protocol.RunResult{JSON: []byte(`{"candidates":[]}`)}, nil
		})
		if _, err := Run(t.Context(), &Options{
			RepoRoot:           f.RepoDir,
			StateRoot:          stateRoot,
			InputPath:          inputPath,
			Runner:             sr,
			DryRun:             true,
			KeepRunnerSessions: keep,
		}); err != nil {
			t.Fatalf("learn.Run(keep=%v): %v", keep, err)
		}
		if captured.Ephemeral != !keep || captured.CleanOrphanRetry != !keep {
			t.Fatalf("keep=%v: got Ephemeral=%v CleanOrphanRetry=%v, want %v",
				keep, captured.Ephemeral, captured.CleanOrphanRetry, !keep)
		}
	}
}

func TestBuildDistillPromptMapsExemptionsToJudgmentRule(t *testing.T) {
	prompt, err := BuildDistillPrompt([]PRRecord{{Number: 214, Title: "SQL exemption"}}, nil, nil, nil, nil)
	if err != nil {
		t.Fatalf("BuildDistillPrompt: %v", err)
	}
	for _, want := range []string{
		`any scoped review exemption (kind="exemption"`,
		`For kind="exemption", state the agreed scoped exception clearly`,
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("distill prompt missing %q:\n%s", want, prompt)
		}
	}
}
