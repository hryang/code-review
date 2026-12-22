package cli

import (
	"io"
	"time"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/reviewer"
	"github.com/hryang/code-review/internal/runner"
	"github.com/hryang/code-review/internal/verify"
)

func defaultOrchestrator(repoRoot string, deps *Dependencies, stderr io.Writer) (protocol.ReviewOrchestrator, error) {
	homeDir := ""
	noTelemetry := false
	var now func() time.Time
	var injectedRunner protocol.Runner

	if deps != nil {
		homeDir = deps.HomeDir
		noTelemetry = deps.NoTelemetry
		now = deps.Now
		injectedRunner = deps.Runner
	}

	cfg, err := config.Load(repoRoot, homeDir)
	if err != nil {
		return nil, err
	}

	factory := runner.NewByName
	if injectedRunner != nil {
		factory = func(string) (protocol.Runner, error) {
			return injectedRunner, nil
		}
	}

	return reviewer.NewOrchestrator(&reviewer.OrchestratorOptions{
		HomeDir:            homeDir,
		Config:             &cfg,
		RunnerFactory:      factory,
		VerificationRunner: verify.NewExecutor(),
		NoTelemetry:        noTelemetry,
		Stderr:             stderr,
		Now:                now,
	}), nil
}
