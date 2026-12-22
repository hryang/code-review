package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/skill"
)

func runSkill(_ context.Context, args []string, _ io.Reader, stdout, stderr io.Writer, deps *Dependencies) int {
	if len(args) == 0 {
		printSkillUsage(stderr)
		return protocol.ExitRuntimeError
	}

	sub := args[0]
	subArgs := args[1:]

	switch sub {
	case "-h", flagHelp, cmdHelp:
		printSkillUsage(stdout)
		return protocol.ExitApproved
	case "setup":
		return runSkillSetup(subArgs, stdout, stderr, deps)
	case "remove":
		return runSkillRemove(subArgs, stdout, stderr, deps)
	default:
		_, _ = fmt.Fprintf(stderr, "skill: unknown subcommand %q (expected setup or remove)\n", sub)
		return protocol.ExitRuntimeError
	}
}

func runSkillSetup(args []string, stdout, stderr io.Writer, deps *Dependencies) int {
	fs := flag.NewFlagSet("skill setup", flag.ContinueOnError)
	fs.SetOutput(stderr)
	name := fs.String("name", skill.DefaultName, "skill alias to install under ~/.agents/skills/<name>")
	force := fs.Bool("force", false, "overwrite an existing non-cr skill with the same name")
	asJSON := fs.Bool("json", false, "output structured JSON result")
	if err := fs.Parse(args); err != nil {
		return protocol.ExitRuntimeError
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "skill setup: unexpected arguments: %s\n", strings.Join(fs.Args(), " "))
		return protocol.ExitRuntimeError
	}

	homeDir, err := homeDirFromDeps(deps)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "skill setup: %v\n", err)
		return protocol.ExitRuntimeError
	}

	res, err := skill.Setup(skill.SetupOptions{
		HomeDir: homeDir,
		Name:    *name,
		Force:   *force,
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "skill setup: %v\n", err)
		return protocol.ExitRuntimeError
	}

	if *asJSON {
		if err := writeJSON(stdout, res); err != nil {
			_, _ = fmt.Fprintf(stderr, "skill setup: %v\n", err)
			return protocol.ExitRuntimeError
		}
		return protocol.ExitApproved
	}

	_, _ = fmt.Fprintf(stdout, "Installed skill %q at %s\n", res.Name, res.SkillPath)
	for _, link := range res.Symlinks {
		_, _ = fmt.Fprintf(stdout, "Linked host skill: %s\n", link)
	}
	return protocol.ExitApproved
}

func runSkillRemove(args []string, stdout, stderr io.Writer, deps *Dependencies) int {
	fs := flag.NewFlagSet("skill remove", flag.ContinueOnError)
	fs.SetOutput(stderr)
	name := fs.String("name", skill.DefaultName, "skill alias to remove from ~/.agents/skills/<name>")
	asJSON := fs.Bool("json", false, "output structured JSON result")
	if err := fs.Parse(args); err != nil {
		return protocol.ExitRuntimeError
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "skill remove: unexpected arguments: %s\n", strings.Join(fs.Args(), " "))
		return protocol.ExitRuntimeError
	}

	homeDir, err := homeDirFromDeps(deps)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "skill remove: %v\n", err)
		return protocol.ExitRuntimeError
	}

	res, err := skill.Remove(skill.RemoveOptions{
		HomeDir: homeDir,
		Name:    *name,
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "skill remove: %v\n", err)
		return protocol.ExitRuntimeError
	}

	if *asJSON {
		if err := writeJSON(stdout, res); err != nil {
			_, _ = fmt.Fprintf(stderr, "skill remove: %v\n", err)
			return protocol.ExitRuntimeError
		}
		return protocol.ExitApproved
	}

	if res.RemovedTarget {
		_, _ = fmt.Fprintf(stdout, "Removed skill %q from %s\n", res.Name, res.TargetDir)
	} else {
		_, _ = fmt.Fprintf(stdout, "Skill %q was not installed at %s\n", res.Name, res.TargetDir)
	}
	for _, link := range res.RemovedSymlinks {
		_, _ = fmt.Fprintf(stdout, "Removed host symlink: %s\n", link)
	}
	return protocol.ExitApproved
}

func homeDirFromDeps(deps *Dependencies) (string, error) {
	if deps != nil && deps.HomeDir != "" {
		return deps.HomeDir, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return home, nil
}

func printSkillUsage(w io.Writer) {
	_, _ = fmt.Fprintf(w, `Usage:
  cr skill setup [--name <alias>] [--force] [--json]
  cr skill remove [--name <alias>] [--json]
`)
}
