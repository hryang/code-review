package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/hryang/code-review/internal/memory"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/testutil"
)

func TestPrecedentCLIListAcceptRejectAndGitHygiene(t *testing.T) {
	ctx := t.Context()
	fix := testutil.NewRepoFixture(t)
	fix.WriteFile("src/hot-path/batch.go", []byte("package hotpath\n"))
	fix.WriteFile("src/legacy/old.go", []byte("package legacy\n"))
	fix.CommitAll("add sample packages")

	deps := Dependencies{
		WorkDir: fix.RepoDir,
		HomeDir: fix.HomeDir,
	}

	// Draft two candidates: one to accept with overrides, one to reject.
	if _, err := memory.DraftCandidate(fix.RepoDir, memory.Precedent{
		ID:        "hot-path-sql",
		Kind:      protocol.PrecedentKindRule,
		Scope:     []string{"src/legacy/**"},
		Source:    "resolve:sess_1/F-001",
		CreatedAt: "2026-12-22",
		Body:      "Allow parameterized SQL in batch hot path.",
	}); err != nil {
		t.Fatalf("DraftCandidate hot-path-sql: %v", err)
	}
	if _, err := memory.DraftCandidate(fix.RepoDir, memory.Precedent{
		ID:        "drop-me",
		Kind:      protocol.PrecedentKindExemption,
		Scope:     []string{"src/legacy/**"},
		Source:    "rebuttal:sess_1/F-002",
		CreatedAt: "2026-12-22",
		Body:      "Should be rejected.",
	}); err != nil {
		t.Fatalf("DraftCandidate drop-me: %v", err)
	}

	// Before acceptance, neither candidate leaks into active precedents or MatchPrecedents.
	activeBefore, warningsBefore, err := memory.LoadPrecedents(fix.RepoDir)
	if err != nil {
		t.Fatalf("LoadPrecedents before accept: %v", err)
	}
	if len(warningsBefore) != 0 || len(memory.MatchPrecedents(activeBefore, []string{"src/hot-path/batch.go", "src/legacy/old.go"})) != 0 {
		t.Fatalf("candidates leaked into active precedents: %+v warnings=%+v", activeBefore, warningsBefore)
	}

	// List all (--json).
	var stdout, stderr bytes.Buffer
	code := Execute(ctx, []string{"precedent", "list", "--json"}, nil, &stdout, &stderr, deps)
	if code != protocol.ExitApproved {
		t.Fatalf("list --json exit = %d, stderr=%s", code, stderr.String())
	}
	var listEnv precedentListEnvelope
	if err = json.Unmarshal(stdout.Bytes(), &listEnv); err != nil {
		t.Fatalf("invalid list JSON: %v\nraw: %s", err, stdout.String())
	}
	if len(listEnv.Precedents) != 0 || len(listEnv.Candidates) != 2 {
		t.Fatalf("unexpected list envelope: %+v", listEnv)
	}

	// Accept hot-path-sql with --kind and --scope overrides placed after <id>.
	stdout.Reset()
	stderr.Reset()
	code = Execute(ctx, []string{
		"precedent", "accept", "hot-path-sql",
		"--kind", "exemption",
		"--scope", "src/hot-path/**",
		"--scope", "src/legacy/**",
		"--json",
	}, nil, &stdout, &stderr, deps)
	if code != protocol.ExitApproved {
		t.Fatalf("accept exit = %d, stderr=%s", code, stderr.String())
	}
	var acceptEnv precedentAcceptEnvelope
	if err = json.Unmarshal(stdout.Bytes(), &acceptEnv); err != nil {
		t.Fatalf("invalid accept JSON: %v\nraw: %s", err, stdout.String())
	}
	if acceptEnv.Precedent.Kind != protocol.PrecedentKindExemption {
		t.Errorf("accepted kind = %q, want exemption", acceptEnv.Precedent.Kind)
	}
	wantScope := []string{"src/hot-path/**", "src/legacy/**"}
	if !reflect.DeepEqual(acceptEnv.Precedent.Scope, wantScope) {
		t.Errorf("accepted scope = %v, want %v", acceptEnv.Precedent.Scope, wantScope)
	}

	// Now MatchPrecedents hits hot-path-sql for src/hot-path/batch.go.
	activeAfter, _, err := memory.LoadPrecedents(fix.RepoDir)
	if err != nil {
		t.Fatalf("LoadPrecedents after accept: %v", err)
	}
	matched := memory.MatchPrecedents(activeAfter, []string{"src/hot-path/batch.go"})
	if len(matched) != 1 || matched[0].ID != "hot-path-sql" {
		t.Fatalf("matched = %+v, want [hot-path-sql]", matched)
	}

	// Duplicate ID accept must fail with exit 1.
	if _, err := memory.DraftCandidate(fix.RepoDir, memory.Precedent{
		ID:        "hot-path-sql",
		Kind:      protocol.PrecedentKindRule,
		Scope:     []string{"src/hot-path/**"},
		Source:    "dup",
		CreatedAt: "2026-12-22",
	}); err != nil {
		t.Fatalf("DraftCandidate dup: %v", err)
	}
	stdout.Reset()
	stderr.Reset()
	code = Execute(ctx, []string{"precedent", "accept", "hot-path-sql"}, nil, &stdout, &stderr, deps)
	if code != protocol.ExitRuntimeError {
		t.Fatalf("duplicate accept exit = %d, want %d", code, protocol.ExitRuntimeError)
	}
	if !strings.Contains(stderr.String(), "already exists") {
		t.Errorf("duplicate accept stderr = %q, want already exists", stderr.String())
	}

	// Reject drop-me (--json).
	stdout.Reset()
	stderr.Reset()
	code = Execute(ctx, []string{"precedent", "reject", "drop-me", "--json"}, nil, &stdout, &stderr, deps)
	if code != protocol.ExitApproved {
		t.Fatalf("reject exit = %d, stderr=%s", code, stderr.String())
	}
	var rejectEnv precedentRejectEnvelope
	if err := json.Unmarshal(stdout.Bytes(), &rejectEnv); err != nil {
		t.Fatalf("invalid reject JSON: %v", err)
	}
	if !rejectEnv.Rejected || rejectEnv.ID != "drop-me" {
		t.Fatalf("unexpected reject envelope: %+v", rejectEnv)
	}

	// Git hygiene: .review/candidates/ is ignored; .review/precedents/hot-path-sql.md is visible.
	gitStatus := fix.RunGit("status", "--porcelain")
	if strings.Contains(gitStatus, "candidates") {
		t.Fatalf("git status leaked candidates directory:\n%s", gitStatus)
	}
	if !strings.Contains(gitStatus, ".review/precedents/hot-path-sql.md") &&
		!strings.Contains(gitStatus, ".review/") {
		t.Fatalf("expected .review/precedents/hot-path-sql.md to be visible in git status:\n%s", gitStatus)
	}
	untracked := fix.RunGit("ls-files", "--others", "--exclude-standard")
	if strings.Contains(untracked, "candidates") {
		t.Fatalf("ls-files leaked ignored candidates:\n%s", untracked)
	}
	if !strings.Contains(untracked, ".review/precedents/hot-path-sql.md") {
		t.Fatalf("ls-files missing accepted precedent:\n%s", untracked)
	}
}

func TestPrecedentCLIOrphanWarningAndRepoWideHint(t *testing.T) {
	ctx := t.Context()
	fix := testutil.NewRepoFixture(t)
	fix.WriteFile("src/legacy/old.go", []byte("package legacy\n"))
	fix.CommitAll("add legacy")

	deps := Dependencies{
		WorkDir: fix.RepoDir,
		HomeDir: fix.HomeDir,
	}

	if _, err := memory.DraftCandidate(fix.RepoDir, memory.Precedent{
		ID:        "legacy-only",
		Kind:      protocol.PrecedentKindExemption,
		Scope:     []string{"src/legacy/**"},
		Source:    "resolve:sess_2/F-001",
		CreatedAt: "2026-12-22",
	}); err != nil {
		t.Fatalf("DraftCandidate legacy-only: %v", err)
	}
	if _, err := memory.DraftCandidate(fix.RepoDir, memory.Precedent{
		ID:        "repo-wide",
		Kind:      protocol.PrecedentKindRule,
		Scope:     []string{"**"},
		Source:    "resolve:sess_2/F-002",
		CreatedAt: "2026-12-22",
	}); err != nil {
		t.Fatalf("DraftCandidate repo-wide: %v", err)
	}

	// Accept legacy-only.
	var stdout, stderr bytes.Buffer
	if code := Execute(ctx, []string{"precedent", "accept", "legacy-only"}, nil, &stdout, &stderr, deps); code != protocol.ExitApproved {
		t.Fatalf("accept legacy-only exit = %d, stderr=%s", code, stderr.String())
	}

	// Accept repo-wide and verify promotion hint is emitted in text mode.
	stdout.Reset()
	stderr.Reset()
	if code := Execute(ctx, []string{"precedent", "accept", "repo-wide"}, nil, &stdout, &stderr, deps); code != protocol.ExitApproved {
		t.Fatalf("accept repo-wide exit = %d, stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "CODING_STANDARDS.md") {
		t.Errorf("expected promotion hint in stdout, got %q", stdout.String())
	}

	// Remove src/legacy/ and verify list emits orphan_precedent_scope warning.
	if err := os.RemoveAll(filepath.Join(fix.RepoDir, "src", "legacy")); err != nil {
		t.Fatalf("remove src/legacy: %v", err)
	}

	stdout.Reset()
	stderr.Reset()
	if code := Execute(ctx, []string{"precedent", "list", "--active", "--json"}, nil, &stdout, &stderr, deps); code != protocol.ExitApproved {
		t.Fatalf("list --active --json exit = %d, stderr=%s", code, stderr.String())
	}
	var env precedentListEnvelope
	if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
		t.Fatalf("invalid list JSON: %v", err)
	}
	if len(env.Warnings) != 1 || env.Warnings[0].Code != protocol.WarningOrphanPrecedentScope {
		t.Fatalf("expected 1 orphan_precedent_scope warning, got %+v", env.Warnings)
	}
	if len(env.Candidates) != 0 {
		t.Fatalf("expected --active to omit candidates, got %+v", env.Candidates)
	}

	// Text mode also marks [ORPHAN].
	stdout.Reset()
	stderr.Reset()
	if code := Execute(ctx, []string{"precedent", "list", "--active"}, nil, &stdout, &stderr, deps); code != protocol.ExitApproved {
		t.Fatalf("list --active text exit = %d, stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "[ORPHAN]") {
		t.Errorf("expected [ORPHAN] in text output:\n%s", stdout.String())
	}

	// --candidates only omits active orphan warning.
	stdout.Reset()
	stderr.Reset()
	if code := Execute(ctx, []string{"precedent", "list", "--candidates", "--json"}, nil, &stdout, &stderr, deps); code != protocol.ExitApproved {
		t.Fatalf("list --candidates --json exit = %d, stderr=%s", code, stderr.String())
	}
	var candEnv precedentListEnvelope
	if err := json.Unmarshal(stdout.Bytes(), &candEnv); err != nil {
		t.Fatalf("invalid candidates JSON: %v", err)
	}
	if len(candEnv.Precedents) != 0 || len(candEnv.Warnings) != 0 {
		t.Fatalf("expected no active precedents or warnings with --candidates, got %+v", candEnv)
	}
}

func TestPrecedentCLIErrorCases(t *testing.T) {
	ctx := t.Context()
	fix := testutil.NewRepoFixture(t)
	deps := Dependencies{WorkDir: fix.RepoDir, HomeDir: fix.HomeDir}

	cases := [][]string{
		{"precedent"},
		{"precedent", "bogus"},
		{"precedent", "list", "extra"},
		{"precedent", "accept"},
		{"precedent", "accept", "id1", "--kind", "invalid"},
		{"precedent", "accept", "missing-id"},
		{"precedent", "reject"},
		{"precedent", "reject", "missing-id"},
	}
	for _, args := range cases {
		var stdout, stderr bytes.Buffer
		if code := Execute(ctx, args, nil, &stdout, &stderr, deps); code != protocol.ExitRuntimeError {
			t.Errorf("%v exit = %d, want %d (stderr=%q)", args, code, protocol.ExitRuntimeError, stderr.String())
		}
	}

	var stdout, stderr bytes.Buffer
	if code := Execute(ctx, []string{"precedent", "--help"}, nil, &stdout, &stderr, deps); code != protocol.ExitApproved {
		t.Errorf("precedent --help exit = %d, want %d", code, protocol.ExitApproved)
	}
}
