package cli

import (
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/reviewer"
	"github.com/hryang/code-review/internal/verify"
)

func defaultOrchestrator(_ string, deps *Dependencies, stderr io.Writer) (protocol.ReviewOrchestrator, error) {
	homeDir := ""
	configPath := ""
	noTelemetry := false
	var now func() time.Time
	var injectedRunner protocol.Runner
	var injectedFactory func(name string) (protocol.Runner, error)
	var verificationRunner reviewer.VerificationExecutor

	if deps != nil {
		homeDir = deps.HomeDir
		configPath = deps.ConfigPath
		noTelemetry = deps.NoTelemetry
		now = deps.Now
		injectedRunner = deps.Runner
		injectedFactory = deps.RunnerFactory
		verificationRunner = deps.VerificationRunner
	}

	crHome, err := crHomeFromDeps(deps)
	if err != nil {
		return nil, err
	}

	cfg, err := config.Load(config.LoadOptions{CRHome: crHome, ConfigPath: configPath})
	if err != nil {
		return nil, err
	}
	if errs := cfg.Validate(); len(errs) > 0 {
		return nil, fmt.Errorf("invalid configuration: %s", strings.Join(errs, "; "))
	}

	var factory func(string) (protocol.Runner, error)
	switch {
	case injectedRunner != nil:
		factory = func(string) (protocol.Runner, error) {
			return injectedRunner, nil
		}
	case injectedFactory != nil:
		factory = injectedFactory
	}

	if verificationRunner == nil {
		verificationRunner = verify.NewExecutor()
	}

	return reviewer.NewOrchestrator(&reviewer.OrchestratorOptions{
		HomeDir:            homeDir,
		CRHome:             crHome,
		ConfigPath:         configPath,
		Config:             &cfg,
		RunnerFactory:      factory,
		VerificationRunner: verificationRunner,
		NoTelemetry:        noTelemetry,
		Stderr:             stderr,
		Now:                now,
	}), nil
}
