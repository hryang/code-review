package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/hryang/code-review/internal/protocol"
)

type guideExitCode struct {
	Code    int    `json:"code"`
	Name    string `json:"name"`
	Meaning string `json:"meaning"`
}

type guideCommand struct {
	Name    string `json:"name"`
	Usage   string `json:"usage"`
	Summary string `json:"summary"`
}

type guideEnvelope struct {
	SchemaVersion      int                   `json:"schema_version"`
	Version            string                `json:"version"`
	ExitCodes          []guideExitCode       `json:"exit_codes"`
	Commands           []guideCommand        `json:"commands"`
	WorkflowLoop       []string              `json:"workflow_loop"`
	ReplySchemaExample protocol.ReplyPayload `json:"reply_schema_example"`
}

func buildGuideEnvelope() guideEnvelope {
	return guideEnvelope{
		SchemaVersion: protocol.SchemaVersion,
		Version:       Version,
		ExitCodes: []guideExitCode{
			{
				Code:    protocol.ExitApproved,
				Name:    "APPROVED",
				Meaning: "Review Session approved (0 open blocking Findings), empty diff shortcut, or read-only/admin command succeeded.",
			},
			{
				Code:    protocol.ExitChangesRequested,
				Name:    "CHANGES_REQUESTED",
				Meaning: "Review Session is ACTIVE with open or partial blocking Findings; fix/verify or submit an evidence-backed Rebuttal and run cr reply.",
			},
			{
				Code:    protocol.ExitEscalated,
				Name:    "ESCALATED",
				Meaning: "Escalation triggered; stop the automatic loop immediately and ask a human to run cr resolve.",
			},
			{
				Code:    protocol.ExitRuntimeError,
				Name:    "RUNTIME_ERROR",
				Meaning: "Argument/payload validation error, lock conflict, missing external lens, all active lenses failed, or Lead Reviewer schema failure.",
			},
		},
		Commands: []guideCommand{
			{Name: "guide", Usage: "cr guide [--json]", Summary: "Print the current binary protocol, exit codes, and payload schema."},
			{Name: "skill", Usage: "cr skill setup|remove [flags]", Summary: "Manage the thin version-decoupled /cr host skill stub."},
			{Name: "start", Usage: "cr start [--base <ref>] [--spec <path>] [--tier base|plus] [--no-exec-verify] [--no-cache] [--json]", Summary: "Snapshot the workspace non-destructively and run the v2 Compile->Hunt->Falsify Round 1 review."},
			{Name: "bench", Usage: "cr bench [--repo <path>] [--base <ref>] [--tier base|plus] [--instruction <file>] [--exec-verify] [--blind] [--hermetic]", Summary: "Run a single-pass Validation Bench review and emit {\"comments\": [...]} strictly to stdout."},
			{Name: "bench suite", Usage: "cr bench suite --data-dir <dir> [--preset distributed-12|distributed-54|all] [--tasks ...] [--repos ...] [--max-files N] [--limit N] [--tier base|plus] [--runner <name>] [--model <model>] [--concurrency N] [--hermetic] [--blind] [--exec-verify] [--grader-cmd <cmd>] [--grader-runner <name>] [--grader-model <model>] [--judge-precision] [--max-cost-usd 5.0] [--reserve-per-pr-usd X] [--json] [--out <dir>] [--keep-snapshots]", Summary: "Run the Validation Bench preset suite with blind snapshots, hermetic sandbox, scoring, optional judge, and budget circuit breaker."},
			{Name: evalCommandName, Usage: "cr eval [--dir <path>] [--subset <subset>] [--case <id|id,id,...>] [--runner <name>] [--baseline <report.json>] [--min-recall <float>] [--allow-known-failures <id,id,...>] [--json]", Summary: "Run offline golden evaluation cases (--case accepts comma-separated IDs with trim/dedup and unknown-ID rejection)."},
			{Name: "status", Usage: "cr status [<session-id>] [--json]", Summary: "Inspect the active or specified Review Session and its Findings."},
			{Name: "reply", Usage: "cr reply <session-id> --input <file|-> [--json]", Summary: "Submit structured Author Agent responses for Round 2..N incremental review."},
			{Name: "resolve", Usage: "cr resolve <session-id> --action uphold|overrule|exempt [--json]", Summary: "Human arbitration command for an escalated Review Session."},
			{Name: "learn", Usage: "cr learn [flags] | cr learn list|accept|reject|rm [args]", Summary: "Mine merged PR discussions into candidate drafts, or list, accept, reject, and remove staged Precedents under CR_HOME."},
			{Name: "precedent", Usage: "cr precedent list|accept|reject|rm [args]", Summary: "Hidden compatibility alias for `cr learn` lifecycle subcommands."},
			{Name: "lens", Usage: "cr lens list [--json]", Summary: "List configured Review Lenses, resolved sources, and compatibility warnings."},
			{Name: "stats", Usage: "cr stats [--since <dur>] [--lens <id>] [--last <n>] [--session <id>] [--top <n>] [--json]", Summary: "Summarize local Review Session telemetry and attribution metrics."},
		},
		WorkflowLoop: []string{
			"1. Run `cr guide --json` (or `cr guide`) when starting to align with the installed binary contract.",
			"2. Run `cr start --json` on a focused vertical slice (e.g., per ticket/module) to snapshot the workspace (real .git/index and HEAD are never modified) and start Round 1.",
			"3. Exit code 0 means APPROVED (or empty diff); stop and summarize.",
			"4. Exit code 10 means CHANGES_REQUESTED; address every open/partial blocking Finding (advisory Findings never block; if you also choose to adopt high-value advisory Findings, fold them into the same fix batch before running cr reply rather than starting a recursive new cr start session on cleanup edits).",
			"5. For action=fix, follow each Finding's authoritative verification_level set by Lead Reviewer (requires_verification = verification_level != 'none'): 'new_regression_test' -> add or extend a regression test covering the exact bug trigger (prefer merging into existing table-driven/invariant suites) and run it (unmodified old tests do NOT prove the fix; provide verification.unverified_reason only if genuinely untestable); 'existing_checks' -> run existing tests/lint/build and report verification.command + output_summary without adding bloat tests; 'none' -> no runtime test execution required. Note: cr reply also executes narrow changed tests and impacted packages inside an ephemeral /tmp sandbox.",
			"6. Prefer an evidence-backed Rebuttal (action='rebut') over blind compliance when a blocking Finding conflicts with an unchanged ADR, an authoritative repo document, an effective Spec trade-off, or rests on an objective factual misreading (e.g. wrong file/line or ignored explicit rationale). Cite exact file:line/section evidence in non-empty evidence_refs and state the conflict or factual misreading in summary; never submit action='fix' changes that silently break an already-declared design trade-off.",
			"6a. For a genuine non-dominated route fork where multiple valid designs remain and no repo authority or Spec dictates one, submit action='escalate' for human `cr resolve` instead of guessing or blindly complying.",
			"7. Pipe the ReplyPayload JSON into `cr reply <session-id> --input - --json` and repeat based on the returned exit code.",
			"8. Exit code 20 means ESCALATED; halt immediately and hand the session ID to a human for `cr resolve`.",
			"9. Note on unpromoted_precedents warnings: Author Agents code strictly against Git-tracked canonical docs (CODING_STANDARDS.md, GLOSSARY.md, docs/adr/) and linters, NOT local staging precedents under CR_HOME. Humans promote or clear staged precedents with `cr learn accept|reject|rm`.",
		},
		ReplySchemaExample: protocol.ReplyPayload{
			Responses: []protocol.FindingResponse{
				{
					FindingID: "F-001",
					Action:    protocol.ReplyActionFix,
					Summary:   "Protected shared map accesses with sync.RWMutex.",
					Verification: &protocol.VerificationEvidence{
						Command:          "go test -race ./pkg/store",
						OutputSummary:    "PASS ok pkg/store 0.41s",
						UnverifiedReason: "",
					},
					EvidenceRefs: []string{},
				},
			},
		},
	}
}

func runGuide(_ context.Context, args []string, _ io.Reader, stdout, stderr io.Writer, _ *Dependencies) int {
	fs := flag.NewFlagSet("guide", flag.ContinueOnError)
	fs.SetOutput(stderr)
	asJSON := fs.Bool("json", false, "output structured JSON protocol guide")
	if err := fs.Parse(args); err != nil {
		return protocol.ExitRuntimeError
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "guide: unexpected arguments: %s\n", strings.Join(fs.Args(), " "))
		return protocol.ExitRuntimeError
	}

	env := buildGuideEnvelope()
	if *asJSON {
		if err := writeJSON(stdout, env); err != nil {
			_, _ = fmt.Fprintf(stderr, "guide: %v\n", err)
			return protocol.ExitRuntimeError
		}
		return protocol.ExitApproved
	}

	printGuideText(stdout, &env)
	return protocol.ExitApproved
}

func printGuideText(w io.Writer, env *guideEnvelope) {
	_, _ = fmt.Fprintf(w, "cr protocol guide (version %s, schema v%d)\n\n", env.Version, env.SchemaVersion)

	_, _ = fmt.Fprintf(w, "Exit Codes:\n")
	for _, ec := range env.ExitCodes {
		_, _ = fmt.Fprintf(w, "  %-2d %-18s %s\n", ec.Code, ec.Name, ec.Meaning)
	}

	_, _ = fmt.Fprintf(w, "\nCommands:\n")
	for _, cmd := range env.Commands {
		_, _ = fmt.Fprintf(w, "  %-10s %s\n             %s\n", cmd.Name, cmd.Usage, cmd.Summary)
	}

	_, _ = fmt.Fprintf(w, "\nAuthor Agent Workflow Loop:\n")
	for _, step := range env.WorkflowLoop {
		_, _ = fmt.Fprintf(w, "  %s\n", step)
	}

	_, _ = fmt.Fprintf(w, "\ncr reply Payload Example:\n")
	_ = writeJSON(w, env.ReplySchemaExample)
}
