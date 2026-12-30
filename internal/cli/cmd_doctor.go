package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/hryang/code-review/internal/doctor"
	"github.com/hryang/code-review/internal/protocol"
)

func runDoctor(ctx context.Context, args []string, _ io.Reader, stdout, stderr io.Writer, deps *Dependencies) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {}
	probeRunners := fs.Bool("probe-runners", false, "run lightweight 30s read-only probes against configured runners")
	asJSON := fs.Bool("json", false, "output structured JSON")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printDoctorHelp(stdout)
			return protocol.ExitApproved
		}
		return protocol.ExitRuntimeError
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "doctor: unexpected arguments: %s\n", strings.Join(fs.Args(), " "))
		return protocol.ExitRuntimeError
	}

	repoRoot, err := repoRootFromDeps(deps)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "doctor: %v\n", err)
		return protocol.ExitRuntimeError
	}
	crHome, err := crHomeFromDeps(deps)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "doctor: %v\n", err)
		return protocol.ExitRuntimeError
	}

	var (
		homeDir       string
		configPath    string
		runnerFactory func(string) (protocol.Runner, error)
		sandboxProbe  any
	)
	if deps != nil {
		homeDir = deps.HomeDir
		configPath = deps.ConfigPath
		sandboxProbe = deps.SandboxProbe
		switch {
		case deps.RunnerFactory != nil:
			runnerFactory = deps.RunnerFactory
		case deps.Runner != nil:
			injected := deps.Runner
			runnerFactory = func(_ string) (protocol.Runner, error) {
				return injected, nil
			}
		}
	}

	report := doctor.Run(ctx, &doctor.Options{
		RepoRoot:      repoRoot,
		HomeDir:       homeDir,
		CRHome:        crHome,
		ConfigPath:    configPath,
		ProbeRunners:  *probeRunners,
		RunnerFactory: runnerFactory,
		SandboxProbe:  sandboxProbe,
	})

	if *asJSON {
		if encodeErr := writeJSON(stdout, &report); encodeErr != nil {
			_, _ = fmt.Fprintf(stderr, "doctor: %v\n", encodeErr)
			return protocol.ExitRuntimeError
		}
	} else {
		printDoctorText(stdout, &report)
	}

	if report.Summary.Errors > 0 {
		return protocol.ExitRuntimeError
	}
	return protocol.ExitApproved
}

func printDoctorText(w io.Writer, report *doctor.Report) {
	_, _ = fmt.Fprintf(w, "cr_home:        %s\n", report.CRHome)
	_, _ = fmt.Fprintf(w, "repo_state_dir: %s\n\n", report.RepoStateDir)

	for i := range report.Checks {
		c := &report.Checks[i]
		tag := "[OK]   "
		switch c.Status {
		case doctor.StatusWarn:
			tag = "[WARN] "
		case doctor.StatusError:
			tag = "[ERROR]"
		}
		_, _ = fmt.Fprintf(w, "%s %s/%s: %s\n", tag, c.Category, c.Name, c.Message)
		if c.Hint != "" {
			_, _ = fmt.Fprintf(w, "        hint: %s\n", c.Hint)
		}
	}

	_, _ = fmt.Fprintf(w, "\nSummary: %d ok, %d warning(s), %d error(s)\n",
		report.Summary.OK, report.Summary.Warnings, report.Summary.Errors)
}

func printDoctorHelp(w io.Writer) {
	_, _ = fmt.Fprintf(w, `Usage:
  cr doctor [--probe-runners] [--json]
`)
}
