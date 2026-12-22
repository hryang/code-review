package testutil

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/hryang/code-review/internal/protocol"
)

func TestRepoFixtureSnapshotAndUntouched(t *testing.T) {
	f := NewRepoFixture(t)
	snap := f.SnapshotRealGitState()
	if !snap.IndexExists || snap.IndexSHA256 == "" {
		t.Fatalf("expected index snapshot to be populated: %+v", snap)
	}
	if !snap.HeadExists || len(snap.HeadSHA) != 40 {
		t.Fatalf("expected 40-char HEAD SHA, got %+v", snap)
	}

	// Unstaged write must not disturb .git/index or HEAD.
	f.WriteFile("scratch.txt", []byte("unstaged content\n"))
	f.AssertGitIndexAndHeadUntouched()
	f.AssertGitIndexAndHeadUntouched(snap)

	f.AddBranch("feat/demo")
	f.WriteFile("feat.go", []byte("package feat\n"))
	f.CommitAll("add feat")
	after := f.SnapshotRealGitState()
	if after.HeadSHA == snap.HeadSHA {
		t.Fatalf("expected HEAD SHA to advance after commit")
	}
	if after.IndexSHA256 == snap.IndexSHA256 {
		t.Fatalf("expected .git/index SHA-256 to change after commit")
	}

	f.RemoveFile("scratch.txt")
	f.AssertGitIndexAndHeadUntouched(after)
}

func TestScriptedRunnerMatchingAndConcurrency(t *testing.T) {
	runner := NewScriptedRunner()
	expectedErr := errors.New("boom")

	runner.OnRoleCall("lead_reviewer", 0, ScriptedResponse{
		Result: protocol.RunResult{Output: "first"},
	})
	runner.OnRoleCall("lead_reviewer", 1, ScriptedResponse{
		Err: expectedErr,
	})
	runner.OnRole("spec", ScriptedResponse{
		Result: protocol.RunResult{Output: "spec ok"},
	})

	ctx := t.Context()
	dirs := []string{"/readonly/a"}
	res0, err := runner.Run(ctx, protocol.RunRequest{Role: "lead_reviewer", ReadOnlyDirs: dirs})
	if err != nil || res0.Output != "first" {
		t.Fatalf("call 0 got (%q, %v), want (first, nil)", res0.Output, err)
	}
	// Mutating caller slice must not mutate recorded request snapshot.
	dirs[0] = "/mutated"

	if _, err := runner.Run(ctx, protocol.RunRequest{Role: "lead_reviewer"}); !errors.Is(err, expectedErr) {
		t.Fatalf("call 1 error = %v, want %v", err, expectedErr)
	}

	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() {
			res, runErr := runner.Run(ctx, protocol.RunRequest{Role: "spec", Prompt: "check"})
			if runErr != nil || res.Output != "spec ok" {
				t.Errorf("concurrent spec call failed: (%q, %v)", res.Output, runErr)
			}
		})
	}
	wg.Wait()

	if got := runner.CallCount("spec"); got != 12 {
		t.Fatalf("spec CallCount = %d, want 12", got)
	}
	if got := len(runner.Requests()); got != 14 {
		t.Fatalf("total Requests = %d, want 14", got)
	}
	leadReqs := runner.RequestsForRole("lead_reviewer")
	if len(leadReqs) != 2 || leadReqs[0].ReadOnlyDirs[0] != "/readonly/a" {
		t.Fatalf("recorded lead request was not isolated: %+v", leadReqs)
	}
}

func TestScriptedRunnerDelayHonorsContextCancel(t *testing.T) {
	runner := NewScriptedRunner()
	runner.OnRole("verification", ScriptedResponse{
		Delay:  5 * time.Second,
		Result: protocol.RunResult{Output: "late"},
	})

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()

	_, err := runner.Run(ctx, protocol.RunRequest{Role: "verification"})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got err=%v, want context.DeadlineExceeded", err)
	}
}
