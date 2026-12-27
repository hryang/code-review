package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/learn"
	"github.com/hryang/code-review/internal/memory"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/testutil"
)

func TestRunLearnMineListAcceptRejectRmAndZeroRepoWrite(t *testing.T) {
	ctx := t.Context()
	fix := testutil.NewRepoFixture(t)
	fix.WriteFile("pkg/api/handler.go", []byte("package api\n"))
	fix.CommitAll("add api handler")
	snap := fix.SnapshotRealGitState()

	prs := []learn.PRRecord{
		{
			Number:       101,
			Title:        "Validate request timeouts",
			Body:         "Add explicit timeout validation on public HTTP handlers.",
			MergedAt:     "2026-12-19T12:00:00Z",
			ChangedFiles: []string{"pkg/api/handler.go"},
			Reviews: []learn.PRReview{
				{Author: "alice", State: "CHANGES_REQUESTED", Body: "Always reject zero or negative timeouts at the HTTP handler boundary before calling services."},
			},
		},
	}
	inputPath := filepath.Join(t.TempDir(), "prs.json")
	rawPRs, err := json.Marshal(prs)
	if err != nil {
		t.Fatalf("marshal prs: %v", err)
	}
	if writeErr := os.WriteFile(inputPath, rawPRs, 0o600); writeErr != nil {
		t.Fatalf("write prs.json: %v", writeErr)
	}

	distillJSON, err := json.Marshal(learn.DistillOutput{
		Candidates: []learn.DistillCandidate{
			{
				SuggestedID:     "api-timeout-check",
				Kind:            protocol.PrecedentKindRule,
				Scope:           []string{"pkg/api/**"},
				Title:           "Reject non-positive timeouts",
				Principle:       "Reject zero or negative timeout values at the handler boundary.",
				Rationale:       "Prevents accidental unbounded requests in downstream services.",
				GoodExample:     "pkg/api/handler.go",
				EnforcementHint: protocol.EnforcementMechanicalCheck,
				SourcePRs:       []int{101},
			},
			{
				SuggestedID:     "drop-candidate",
				Kind:            protocol.PrecedentKindExemption,
				Scope:           []string{"pkg/api/**"},
				Title:           "Draft to reject",
				Principle:       "Temporary draft to exercise reject path.",
				Rationale:       "Test-only candidate.",
				EnforcementHint: protocol.EnforcementJudgmentRule,
				SourcePRs:       []int{101},
			},
		},
	})
	if err != nil {
		t.Fatalf("marshal distill output: %v", err)
	}

	sr := testutil.NewScriptedRunner()
	sr.OnRole("learn-distiller", testutil.ScriptedResponse{
		Result: protocol.RunResult{JSON: distillJSON},
	})

	deps := Dependencies{
		WorkDir: fix.RepoDir,
		HomeDir: fix.HomeDir,
		CRHome:  fix.CRHome,
		Runner:  sr,
		Now:     func() time.Time { return time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC) },
	}

	// 1. Mine with --dry-run writes nothing.
	var stdout, stderr bytes.Buffer
	code := runLearn(ctx, []string{"--input", inputPath, "--dry-run", "--json"}, nil, &stdout, &stderr, &deps)
	if code != protocol.ExitApproved {
		t.Fatalf("learn --dry-run exit=%d stderr=%s", code, stderr.String())
	}
	var drySum learn.Summary
	if decErr := json.Unmarshal(stdout.Bytes(), &drySum); decErr != nil {
		t.Fatalf("decode dry-run summary: %v\nraw: %s", decErr, stdout.String())
	}
	if !drySum.DryRun || len(drySum.Candidates) != 2 {
		t.Fatalf("unexpected dry-run summary: %+v", drySum)
	}
	if _, statErr := os.Stat(filepath.Join(fix.RepoStateDir(), "candidates", "api-timeout-check.md")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("dry-run unexpectedly wrote candidate: %v", statErr)
	}

	// 2. Mine live writes to candidates/ only.
	stdout.Reset()
	stderr.Reset()
	code = runLearn(ctx, []string{"--input", inputPath, "--json"}, nil, &stdout, &stderr, &deps)
	if code != protocol.ExitApproved {
		t.Fatalf("learn exit=%d stderr=%s", code, stderr.String())
	}
	var liveSum learn.Summary
	if decErr := json.Unmarshal(stdout.Bytes(), &liveSum); decErr != nil {
		t.Fatalf("decode live summary: %v", decErr)
	}
	if liveSum.SourceMode != learn.SourceModeInputFile || len(liveSum.Candidates) != 2 {
		t.Fatalf("unexpected live summary: %+v", liveSum)
	}

	// 3. list --json includes repo_state_dir.
	stdout.Reset()
	stderr.Reset()
	code = runLearn(ctx, []string{"list", "--json"}, nil, &stdout, &stderr, &deps)
	if code != protocol.ExitApproved {
		t.Fatalf("learn list exit=%d stderr=%s", code, stderr.String())
	}
	var listEnv learnListEnvelope
	if decErr := json.Unmarshal(stdout.Bytes(), &listEnv); decErr != nil {
		t.Fatalf("decode list env: %v", decErr)
	}
	if listEnv.RepoStateDir != fix.RepoStateDir() {
		t.Errorf("repo_state_dir = %q, want %q", listEnv.RepoStateDir, fix.RepoStateDir())
	}
	if len(listEnv.Candidates) != 2 || len(listEnv.Precedents) != 0 {
		t.Fatalf("unexpected list counts: %+v", listEnv)
	}

	// 4. accept api-timeout-check with --json emits promotion_hint for repo-wide later; here scoped works.
	stdout.Reset()
	stderr.Reset()
	code = runLearn(ctx, []string{"accept", "api-timeout-check", "--json"}, nil, &stdout, &stderr, &deps)
	if code != protocol.ExitApproved {
		t.Fatalf("learn accept exit=%d stderr=%s", code, stderr.String())
	}

	// 5. reject drop-candidate.
	stdout.Reset()
	stderr.Reset()
	code = runLearn(ctx, []string{"reject", "drop-candidate", "--json"}, nil, &stdout, &stderr, &deps)
	if code != protocol.ExitApproved {
		t.Fatalf("learn reject exit=%d stderr=%s", code, stderr.String())
	}

	// 6. rm --dry-run previews without deleting; rm <id> deletes.
	stdout.Reset()
	stderr.Reset()
	code = runLearn(ctx, []string{"rm", "api-timeout-check", "--dry-run", "--json"}, nil, &stdout, &stderr, &deps)
	if code != protocol.ExitApproved {
		t.Fatalf("learn rm --dry-run exit=%d stderr=%s", code, stderr.String())
	}
	var rmDry learnRemoveEnvelope
	if decErr := json.Unmarshal(stdout.Bytes(), &rmDry); decErr != nil {
		t.Fatalf("decode rm dry env: %v", decErr)
	}
	if !rmDry.DryRun || len(rmDry.RemovedIDs) != 1 || rmDry.RemovedIDs[0] != "api-timeout-check" {
		t.Fatalf("unexpected rm dry env: %+v", rmDry)
	}
	if _, statErr := os.Stat(filepath.Join(fix.RepoStateDir(), "precedents", "api-timeout-check.md")); statErr != nil {
		t.Fatalf("rm --dry-run deleted file: %v", statErr)
	}

	stdout.Reset()
	stderr.Reset()
	code = runLearn(ctx, []string{"rm", "api-timeout-check", "--json"}, nil, &stdout, &stderr, &deps)
	if code != protocol.ExitApproved {
		t.Fatalf("learn rm exit=%d stderr=%s", code, stderr.String())
	}
	if _, statErr := os.Stat(filepath.Join(fix.RepoStateDir(), "precedents", "api-timeout-check.md")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected api-timeout-check.md removed, stat err=%v", statErr)
	}

	fix.AssertWorkspaceUntouched(snap)
}

func TestRunLearnRemoveModesAndErrors(t *testing.T) {
	ctx := t.Context()
	fix := testutil.NewRepoFixture(t)
	fix.WriteFile("keep/a.go", []byte("package keep\n"))
	fix.CommitAll("add keep")

	fix.WritePrecedent(memory.Precedent{
		ID:        "active-keep",
		Kind:      protocol.PrecedentKindRule,
		Scope:     []string{"keep/**"},
		Source:    "manual",
		CreatedAt: "2026-12-22",
	})
	fix.WritePrecedent(memory.Precedent{
		ID:        "active-orphan",
		Kind:      protocol.PrecedentKindExemption,
		Scope:     []string{"deleted-dir/**"},
		Source:    "manual",
		CreatedAt: "2026-12-22",
	})

	deps := Dependencies{
		WorkDir: fix.RepoDir,
		HomeDir: fix.HomeDir,
		CRHome:  fix.CRHome,
	}

	// Mutually exclusive / missing target errors, plus rejecting removed --from-prs flag.
	for _, args := range [][]string{
		{"rm"},
		{"rm", "active-keep", "--all"},
		{"rm", "--orphans", "--all"},
		{"rm", "a", "b"},
		{"--from-prs"},
		{"bogus"},
	} {
		var stdout, stderr bytes.Buffer
		if code := runLearn(ctx, args, nil, &stdout, &stderr, &deps); code != protocol.ExitRuntimeError {
			t.Errorf("runLearn(%v) exit=%d, want %d (stderr=%q)", args, code, protocol.ExitRuntimeError, stderr.String())
		}
	}

	// rm --orphans removes only active-orphan.
	var stdout, stderr bytes.Buffer
	if code := runLearn(ctx, []string{"rm", "--orphans", "--json"}, nil, &stdout, &stderr, &deps); code != protocol.ExitApproved {
		t.Fatalf("rm --orphans exit=%d stderr=%s", code, stderr.String())
	}
	var rmOrphans learnRemoveEnvelope
	if err := json.Unmarshal(stdout.Bytes(), &rmOrphans); err != nil {
		t.Fatalf("decode rm orphans: %v", err)
	}
	if len(rmOrphans.RemovedIDs) != 1 || rmOrphans.RemovedIDs[0] != "active-orphan" {
		t.Fatalf("unexpected orphan removal: %+v", rmOrphans)
	}

	// rm --all removes remaining active-keep.
	stdout.Reset()
	stderr.Reset()
	if code := runLearn(ctx, []string{"rm", "--all", "--json"}, nil, &stdout, &stderr, &deps); code != protocol.ExitApproved {
		t.Fatalf("rm --all exit=%d stderr=%s", code, stderr.String())
	}
	var rmAll learnRemoveEnvelope
	if err := json.Unmarshal(stdout.Bytes(), &rmAll); err != nil {
		t.Fatalf("decode rm all: %v", err)
	}
	if len(rmAll.RemovedIDs) != 1 || rmAll.RemovedIDs[0] != "active-keep" {
		t.Fatalf("unexpected --all removal: %+v", rmAll)
	}

	// --help exits 0 and prints usage.
	stdout.Reset()
	stderr.Reset()
	if code := runLearn(ctx, []string{"--help"}, nil, &stdout, &stderr, &deps); code != protocol.ExitApproved {
		t.Fatalf("learn --help exit=%d, want 0", code)
	}
	if !strings.Contains(stdout.String(), "cr learn rm") {
		t.Errorf("learn --help missing rm usage:\n%s", stdout.String())
	}
	if !strings.Contains(stdout.String(), "agy|codex|qoder") {
		t.Errorf("learn --help missing qoder runner option:\n%s", stdout.String())
	}
}

func TestResolveLearnRunnerModelDefaults(t *testing.T) {
	sr := testutil.NewScriptedRunner()
	deps := &Dependencies{Runner: sr}

	tests := []struct {
		name           string
		cfg            config.Config
		runnerOverride string
		modelOverride  string
		wantModel      string
	}{
		{
			name:      "default config uses built-in agy lead model",
			cfg:       config.Default(),
			wantModel: config.DefaultLeadModel,
		},
		{
			name:           "runner override to codex without model clears agy default",
			cfg:            config.Default(),
			runnerOverride: "codex",
			wantModel:      "",
		},
		{
			name:           "runner override to qoder without model clears agy default",
			cfg:            config.Default(),
			runnerOverride: "qoder",
			wantModel:      "",
		},
		{
			name:           "runner override to qodercli without model clears agy default",
			cfg:            config.Default(),
			runnerOverride: "qodercli",
			wantModel:      "",
		},
		{
			name: "qoder config overridden to qodercli alias preserves explicit model",
			cfg: func() config.Config {
				c := config.Default()
				c.LeadReviewer.Runner = "qoder"
				c.LeadReviewer.Model = "qoder-custom"
				return c
			}(),
			runnerOverride: "qodercli",
			wantModel:      "qoder-custom",
		},
		{
			name: "codex config overridden to agy uses built-in agy lead model",
			cfg: func() config.Config {
				c := config.Default()
				c.LeadReviewer.Runner = "codex"
				c.LeadReviewer.Model = "o3"
				return c
			}(),
			runnerOverride: "agy",
			wantModel:      config.DefaultLeadModel,
		},
		{
			name: "explicit empty lead model on agy is preserved",
			cfg: func() config.Config {
				c := config.Default()
				c.LeadReviewer.Model = ""
				return c
			}(),
			wantModel: "",
		},
		{
			name:           "explicit model override always wins",
			cfg:            config.Default(),
			runnerOverride: "codex",
			modelOverride:  "o3-mini",
			wantModel:      "o3-mini",
		},
		{
			name:      "zero-value config resolves built-in agy lead model",
			cfg:       config.Config{},
			wantModel: config.DefaultLeadModel,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := tc.cfg
			_, gotModel, err := resolveLearnRunner(deps, &cfg, tc.runnerOverride, tc.modelOverride)
			if err != nil {
				t.Fatalf("resolveLearnRunner() error = %v", err)
			}
			if gotModel != tc.wantModel {
				t.Fatalf("model = %q, want %q", gotModel, tc.wantModel)
			}
		})
	}

	t.Run("nil config resolves built-in agy lead model", func(t *testing.T) {
		_, gotModel, err := resolveLearnRunner(deps, nil, "", "")
		if err != nil {
			t.Fatalf("resolveLearnRunner(nil) error = %v", err)
		}
		if gotModel != config.DefaultLeadModel {
			t.Fatalf("model = %q, want %q", gotModel, config.DefaultLeadModel)
		}
	})
}

func TestRunLearnQoderEndToEnd(t *testing.T) {
	fix := testutil.NewRepoFixture(t)
	fix.WriteFile("pkg/api/handler.go", []byte("package api\n"))
	fix.CommitAll("add api handler")
	snap := fix.SnapshotRealGitState()

	prs := []learn.PRRecord{
		{
			Number:       202,
			Title:        "Validate request context",
			Body:         "Check context cancellation before external calls.",
			MergedAt:     "2026-12-20T12:00:00Z",
			ChangedFiles: []string{"pkg/api/handler.go"},
			Reviews: []learn.PRReview{
				{Author: "bob", State: "CHANGES_REQUESTED", Body: "Always pass request context to downstream clients to avoid leaked goroutines."},
			},
		},
	}
	inputPath := filepath.Join(t.TempDir(), "prs.json")
	rawPRs, err := json.Marshal(prs)
	if err != nil {
		t.Fatalf("marshal prs: %v", err)
	}
	if writeErr := os.WriteFile(inputPath, rawPRs, 0o600); writeErr != nil {
		t.Fatalf("write prs.json: %v", writeErr)
	}

	binDir := t.TempDir()
	logFile := filepath.Join(t.TempDir(), "learn-qoder.log")
	fakeQoder := filepath.Join(binDir, "qodercli")
	script := "#!/bin/sh\nset -eu\ncat >/dev/null\nprintf '%s\\n' \"$*\" >> " + logFile + "\n" +
		`case "$*" in
  *"--no-session-persistence"*) ;;
  *) echo "missing --no-session-persistence" >&2; exit 2 ;;
esac
case "$*" in
  *"--strict-mcp-config"*) ;;
  *) echo "missing --strict-mcp-config" >&2; exit 3 ;;
esac
printf '%s\n' '{"is_error":false,"result":"{\"candidates\":[{\"suggested_id\":\"api-pass-context\",\"kind\":\"rule\",\"scope\":[\"pkg/api/**\"],\"title\":\"Pass request context\",\"principle\":\"Pass r.Context() to downstream calls.\",\"rationale\":\"Avoids leaked goroutines.\",\"good_example\":\"pkg/api/handler.go\",\"enforcement_hint\":\"judgment_rule\",\"source_prs\":[202]}]}"}'
`
	if writeErr := os.WriteFile(fakeQoder, []byte(script), 0o700); writeErr != nil { //nolint:gosec // G306: fake qodercli executable for test
		t.Fatalf("write fake qodercli: %v", writeErr)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	var stdout, stderr bytes.Buffer
	code := Execute(t.Context(), []string{"learn", "--runner", "qoder", "--input", inputPath, "--json"}, nil, &stdout, &stderr, Dependencies{
		WorkDir: fix.RepoDir,
		HomeDir: fix.HomeDir,
		CRHome:  fix.CRHome,
		Now:     func() time.Time { return time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC) },
	})
	if code != protocol.ExitApproved {
		t.Fatalf("learn --runner qoder exit=%d stderr=%s stdout=%s", code, stderr.String(), stdout.String())
	}

	var sum learn.Summary
	if decErr := json.Unmarshal(stdout.Bytes(), &sum); decErr != nil {
		t.Fatalf("decode summary: %v\nraw=%s", decErr, stdout.String())
	}
	if len(sum.Candidates) != 1 || sum.Candidates[0].ID != "api-pass-context" {
		t.Fatalf("unexpected candidates: %+v", sum.Candidates)
	}

	rawLog, readErr := os.ReadFile(filepath.Clean(logFile))
	if readErr != nil {
		t.Fatalf("read log: %v", readErr)
	}
	if strings.Contains(string(rawLog), "gemini-") {
		t.Fatalf("expected agy default model cleared for qoder, log=%s", string(rawLog))
	}
	fix.AssertWorkspaceUntouched(snap)
}
