package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/upgrade"
)

// configureUpgradeOptions is an optional test seam to inject offline server,
// platform, and target path overrides while exercising the real upgrade.Run path.
var configureUpgradeOptions func(*upgrade.Options)

func runUpgrade(ctx context.Context, args []string, _ io.Reader, stdout, stderr io.Writer, _ *Dependencies) int {
	fs := flag.NewFlagSet("upgrade", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {}
	checkOnly := fs.Bool("check", false, "check whether a newer release is available without downloading")
	targetVersion := fs.String("version", "", "target release version (e.g. v1.2.3)")
	force := fs.Bool("force", false, "reinstall even if current version matches target version")
	repo := fs.String("repo", upgrade.DefaultRepo, "GitHub repository (<owner/name>)")
	asJSON := fs.Bool("json", false, "output structured JSON result")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printUpgradeHelp(stdout)
			return protocol.ExitApproved
		}
		return protocol.ExitRuntimeError
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "upgrade: unexpected arguments: %s\n", strings.Join(fs.Args(), " "))
		return protocol.ExitRuntimeError
	}

	opts := upgrade.Options{
		Repo:           *repo,
		CurrentVersion: Version,
		TargetVersion:  *targetVersion,
		CheckOnly:      *checkOnly,
		Force:          *force,
	}
	if configureUpgradeOptions != nil {
		configureUpgradeOptions(&opts)
	}

	res, err := upgrade.Run(ctx, opts)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "upgrade: %v\n", err)
		return protocol.ExitRuntimeError
	}

	if *asJSON {
		if err := writeJSON(stdout, res); err != nil {
			_, _ = fmt.Fprintf(stderr, "upgrade: %v\n", err)
			return protocol.ExitRuntimeError
		}
		return protocol.ExitApproved
	}

	printUpgradeText(stdout, &res, *checkOnly)
	return protocol.ExitApproved
}

func printUpgradeText(w io.Writer, res *upgrade.Result, checkOnly bool) {
	switch {
	case res.Upgraded:
		_, _ = fmt.Fprintf(w, "Upgraded cr %s -> %s\n", res.CurrentVersion, res.LatestVersion)
		_, _ = fmt.Fprintf(w, "Target: %s\n", res.TargetPath)
		_, _ = fmt.Fprintf(w, "Asset:  %s\n", res.AssetName)
		_, _ = fmt.Fprintf(w, "SHA256: %s\n", res.SHA256)
	case checkOnly && res.UpdateAvailable:
		_, _ = fmt.Fprintf(w, "Update available: %s -> %s (%s)\n", res.CurrentVersion, res.LatestVersion, res.AssetName)
		_, _ = fmt.Fprintln(w, "Run 'cr upgrade' to install.")
	default:
		_, _ = fmt.Fprintf(w, "cr is already up to date (%s, latest %s).\n", res.CurrentVersion, res.LatestVersion)
	}
}

func printUpgradeHelp(w io.Writer) {
	_, _ = fmt.Fprintf(w, `Usage:
  cr upgrade [--check] [--version <vX.Y.Z>] [--force] [--repo <owner/name>] [--json]
`)
}
