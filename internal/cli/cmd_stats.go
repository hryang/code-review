package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/statefs"
	"github.com/hryang/code-review/internal/telemetry"
)

type statsLensJSON struct {
	Lens                string   `json:"lens"`
	BlockingTotal       int      `json:"blocking_total"`
	Fixed               int      `json:"fixed"`
	UpheldThenFixed     int      `json:"upheld_then_fixed"`
	RebuttalAccepted    int      `json:"rebuttal_accepted"`
	Overruled           int      `json:"overruled"`
	Exempted            int      `json:"exempted"`
	PrecisionAtBlocking *float64 `json:"precision_at_blocking"`
}

type statsJSONEnvelope struct {
	SchemaVersion int                       `json:"schema_version"`
	Window        protocol.StatsWindow      `json:"window"`
	Warnings      []protocol.Warning        `json:"warnings"`
	Sessions      protocol.StatsSessions    `json:"sessions"`
	Latency       protocol.StatsLatency     `json:"latency"`
	Lenses        []statsLensJSON           `json:"lenses"`
	Precedents    []protocol.PrecedentStats `json:"precedents"`
}

func runStats(ctx context.Context, args []string, _ io.Reader, stdout, stderr io.Writer, deps *Dependencies) int {
	fs := flag.NewFlagSet("stats", flag.ContinueOnError)
	fs.SetOutput(stderr)
	since := fs.String("since", "", "filter window start (duration like 7d, 24h or date YYYY-MM-DD)")
	lens := fs.String("lens", "", "filter latency and signal-to-noise metrics to a single Review Lens ID")
	last := fs.Int("last", 0, "limit aggregation to the last N sessions")
	asJSON := fs.Bool("json", false, "output structured JSON report")
	if err := fs.Parse(args); err != nil {
		return protocol.ExitRuntimeError
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "stats: unexpected arguments: %s\n", strings.Join(fs.Args(), " "))
		return protocol.ExitRuntimeError
	}

	repoRoot, err := repoRootFromDeps(deps)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "stats: %v\n", err)
		return protocol.ExitRuntimeError
	}

	opts := telemetry.StatsOptions{
		Since: *since,
		Lens:  *lens,
		Last:  *last,
	}
	if deps != nil && deps.Now != nil {
		opts.Now = deps.Now
	}

	crHome, err := crHomeFromDeps(deps)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "stats: %v\n", err)
		return protocol.ExitRuntimeError
	}
	layout, err := statefs.ResolveLayout(ctx, crHome, repoRoot)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "stats: %v\n", err)
		return protocol.ExitRuntimeError
	}
	stateRoot, openErr := statefs.OpenRepoRootReadOnly(layout)
	if openErr != nil && !errors.Is(openErr, os.ErrNotExist) {
		_, _ = fmt.Fprintf(stderr, "stats: %v\n", openErr)
		return protocol.ExitRuntimeError
	}
	if stateRoot != nil {
		defer func() { _ = stateRoot.Close() }()
	}

	env, err := telemetry.Aggregate(stateRoot, opts)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "stats: %v\n", err)
		return protocol.ExitRuntimeError
	}

	if *asJSON {
		if err := writeJSON(stdout, toStatsJSONEnvelope(&env)); err != nil {
			_, _ = fmt.Fprintf(stderr, "stats: %v\n", err)
			return protocol.ExitRuntimeError
		}
		return protocol.ExitApproved
	}

	printStatsText(stdout, &env)
	return protocol.ExitApproved
}

func toStatsJSONEnvelope(env *protocol.StatsEnvelope) statsJSONEnvelope {
	lenses := make([]statsLensJSON, len(env.Lenses))
	for i, l := range env.Lenses {
		var precision *float64
		if telemetry.PrecisionDenominator(l) > 0 {
			val := l.PrecisionAtBlocking
			precision = &val
		}
		lenses[i] = statsLensJSON{
			Lens:                l.Lens,
			BlockingTotal:       l.BlockingTotal,
			Fixed:               l.Fixed,
			UpheldThenFixed:     l.UpheldThenFixed,
			RebuttalAccepted:    l.RebuttalAccepted,
			Overruled:           l.Overruled,
			Exempted:            l.Exempted,
			PrecisionAtBlocking: precision,
		}
	}
	return statsJSONEnvelope{
		SchemaVersion: env.SchemaVersion,
		Window:        env.Window,
		Warnings:      env.Warnings,
		Sessions:      env.Sessions,
		Latency:       env.Latency,
		Lenses:        lenses,
		Precedents:    env.Precedents,
	}
}

func printStatsText(w io.Writer, env *protocol.StatsEnvelope) {
	isEmpty := env.Sessions.Total == 0 &&
		len(env.Latency.ByRole) == 0 &&
		len(env.Lenses) == 0 &&
		len(env.Precedents) == 0

	if isEmpty {
		_, _ = fmt.Fprintln(w, "No telemetry data recorded yet.")
		printStatsWarnings(w, env.Warnings)
		return
	}

	_, _ = fmt.Fprintln(w, "Session & Convergence")
	_, _ = fmt.Fprintf(w, "  Total: %d  Approved: %d  Escalated: %d  Aborted: %d  Avg Rounds: %.2f  P95 Rounds: %.0f\n",
		env.Sessions.Total,
		env.Sessions.Approved,
		env.Sessions.Escalated,
		env.Sessions.Aborted,
		env.Sessions.AvgRounds,
		env.Sessions.P95Rounds,
	)

	_, _ = fmt.Fprintln(w, "\nLatency & Tokens")
	_, _ = fmt.Fprintf(w, "  Snapshot P50: %dms  Context Compile P50: %dms\n",
		env.Latency.SnapshotP50Ms,
		env.Latency.ContextCompileP50Ms,
	)
	_, _ = fmt.Fprintf(w, "  Total Cost: $%.4f  Exact: $%.4f  Estimated: $%.4f\n",
		env.Latency.TotalCostUSD,
		env.Latency.ExactCostUSD,
		env.Latency.EstimatedCostUSD,
	)
	if len(env.Latency.ByRole) == 0 {
		_, _ = fmt.Fprintln(w, "  (no role invocations recorded)")
	} else {
		printRoleLatencyTable(w, env.Latency.ByRole)
	}

	_, _ = fmt.Fprintln(w, "\nPer-Lens Signal-to-Noise")
	if len(env.Lenses) == 0 {
		_, _ = fmt.Fprintln(w, "  (no blocking findings recorded)")
	} else {
		_, _ = fmt.Fprintf(w, "  %-18s %5s %6s %7s %6s %6s %6s %10s\n",
			"LENS", "BLK", "FIXED", "UPHELD", "REBUT", "OVRRUL", "EXEMPT", "PRECISION")
		for _, l := range env.Lenses {
			prec := "N/A"
			if telemetry.PrecisionDenominator(l) > 0 {
				prec = fmt.Sprintf("%.1f%%", l.PrecisionAtBlocking*100)
			}
			_, _ = fmt.Fprintf(w, "  %-18s %5d %6d %7d %6d %6d %6d %10s\n",
				l.Lens,
				l.BlockingTotal,
				l.Fixed,
				l.UpheldThenFixed,
				l.RebuttalAccepted,
				l.Overruled,
				l.Exempted,
				prec,
			)
		}
	}

	_, _ = fmt.Fprintln(w, "\nPrecedent Health")
	if len(env.Precedents) == 0 {
		_, _ = fmt.Fprintln(w, "  (no precedents found)")
	} else {
		for _, p := range env.Precedents {
			flagText := ""
			if p.ZeroHit {
				flagText = " [zero-hit]"
			}
			kind := string(p.Kind)
			if kind == "" {
				kind = "removed"
			}
			_, _ = fmt.Fprintf(w, "  %-28s %-10s hits=%d%s\n", p.ID, kind, p.Hits, flagText)
		}
	}

	printStatsWarnings(w, env.Warnings)
}

func printRoleLatencyTable(w io.Writer, roles []protocol.RoleLatency) {
	_, _ = fmt.Fprintf(w, "  %-22s %5s %5s %8s %8s %7s %7s %7s %8s %10s %9s %8s %18s\n",
		"ROLE", "RUNS", "SKIP", "P50(ms)", "P95(ms)", "TO%", "ENV%", "RETRY%", "IN_TOK", "UNCACHE_IN", "CACHE_TOK", "OUT_TOK", "COST($)")
	for i := range roles {
		r := &roles[i]
		costText := fmt.Sprintf("%.4f", r.CostUSD)
		if r.CostAccuracy != "" {
			costText += "(" + string(r.CostAccuracy) + ")"
		}
		_, _ = fmt.Fprintf(w, "  %-22s %5d %5d %8d %8d %6.1f%% %6.1f%% %6.1f%% %8d %10d %9d %8d %18s\n",
			r.Role,
			r.Runs,
			r.Skipped,
			r.P50Ms,
			r.P95Ms,
			r.TimeoutRate*100,
			r.EnvUnavailableRate*100,
			r.SchemaRetryRate*100,
			r.InputTokens,
			r.UncachedInputTokens,
			r.CachedTokens,
			r.OutputTokens,
			costText,
		)
	}
}

func printStatsWarnings(w io.Writer, warnings []protocol.Warning) {
	if len(warnings) == 0 {
		return
	}
	_, _ = fmt.Fprintln(w, "\nWarnings")
	for _, warn := range warnings {
		_, _ = fmt.Fprintf(w, "  [%s] %s\n", warn.Code, warn.Message)
	}
}
