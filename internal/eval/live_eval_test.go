//go:build eval_suite

package eval_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/hryang/code-review/internal/eval"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/runner"
)

func TestLiveGoldenEvalSuite(t *testing.T) {
	runnerName := os.Getenv("CR_EVAL_RUNNER")
	if runnerName == "" {
		runnerName = "agy"
	}

	cases, err := eval.LoadCases(filepath.Join("..", "..", "testdata", "eval"))
	if err != nil {
		t.Fatalf("load eval cases: %v", err)
	}

	factory := func(_ *eval.Case, _ string) protocol.Runner {
		r, initErr := runner.NewByName(runnerName)
		if initErr != nil {
			t.Fatalf("init live runner %q: %v", runnerName, initErr)
		}
		return r
	}

	report := eval.RunSuite(t.Context(), cases, factory, eval.DefaultThresholds())
	t.Log("\n" + eval.FormatMarkdownReport(&report))

	if !report.Passed {
		t.Fatalf("live golden eval suite failed redline gates: %v", report.GateFailures)
	}
}
