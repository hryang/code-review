package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/hryang/code-review/internal/protocol"
)

type versionEnvelope struct {
	SchemaVersion int    `json:"schema_version"`
	Version       string `json:"version"`
	Commit        string `json:"commit"`
	BuildDate     string `json:"build_date"`
}

func runVersion(_ context.Context, args []string, _ io.Reader, stdout, stderr io.Writer, _ *Dependencies) int {
	fs := flag.NewFlagSet("version", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {}
	asJSON := fs.Bool("json", false, "output structured JSON version metadata")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printVersionHelp(stdout)
			return protocol.ExitApproved
		}
		return protocol.ExitRuntimeError
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "version: unexpected arguments: %s\n", strings.Join(fs.Args(), " "))
		return protocol.ExitRuntimeError
	}

	if *asJSON {
		env := versionEnvelope{
			SchemaVersion: protocol.SchemaVersion,
			Version:       Version,
			Commit:        Commit,
			BuildDate:     BuildDate,
		}
		if err := writeJSON(stdout, env); err != nil {
			_, _ = fmt.Fprintf(stderr, "version: %v\n", err)
			return protocol.ExitRuntimeError
		}
		return protocol.ExitApproved
	}

	_, _ = fmt.Fprintf(stdout, "cr %s (schema v%d)\n", Version, protocol.SchemaVersion)
	return protocol.ExitApproved
}

func printVersionHelp(w io.Writer) {
	_, _ = fmt.Fprintf(w, `Usage:
  cr version [--json]
`)
}
