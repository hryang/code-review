package learn

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/hryang/code-review/internal/memory"
	"github.com/hryang/code-review/internal/pathglob"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/reviewer"
	"github.com/hryang/code-review/internal/runner"
)

const distillerJSONSchema = `{
  "type": "object",
  "required": ["candidates"],
  "properties": {
    "candidates": {
      "type": "array",
      "items": {
        "type": "object",
        "required": ["suggested_id", "kind", "scope", "title", "principle", "rationale", "good_example", "enforcement_hint", "source_prs"],
        "properties": {
          "suggested_id": { "type": "string" },
          "kind": { "type": "string", "enum": ["rule", "exemption"] },
          "scope": { "type": "array", "items": { "type": "string" } },
          "title": { "type": "string" },
          "principle": { "type": "string" },
          "rationale": { "type": "string" },
          "good_example": { "type": "string" },
          "enforcement_hint": { "type": "string", "enum": ["mechanical_check", "judgment_rule", "adr_decision"] },
          "source_prs": { "type": "array", "items": { "type": "integer" } }
        }
      }
    }
  }
}`

// Run executes the end-to-end PR mining, deterministic filtering, read-only LLM
// distillation, deduplication, and candidate persistence workflow.
func Run(ctx context.Context, opts *Options) (Summary, error) {
	summary := Summary{
		SchemaVersion:     protocol.SchemaVersion,
		Candidates:        make([]CandidateSummary, 0),
		SkippedDuplicates: make([]string, 0),
	}
	if opts == nil {
		return summary, errors.New("learn options must not be nil")
	}

	limit := opts.Limit
	if limit == 0 {
		limit = DefaultLimit
	}
	if limit < MinLimit || limit > MaxLimit {
		return summary, fmt.Errorf("invalid --limit %d: must be between %d and %d", limit, MinLimit, MaxLimit)
	}

	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn().UTC()

	sinceTime, hasSince, err := ParseSince(opts.Since, now)
	if err != nil {
		return summary, err
	}

	rawPRs, sourceMode, err := FetchPRs(ctx, opts, limit)
	summary.SourceMode = sourceMode
	summary.DryRun = opts.DryRun
	if err != nil {
		return summary, err
	}

	filteredPRs, prsScanned, totalItems, keptItems := FilterPRs(rawPRs, limit, sinceTime, hasSince)
	summary.PRsScanned = prsScanned
	summary.ThreadsTotal = totalItems
	summary.ThreadsFiltered = keptItems

	// Short-circuit cleanly without invoking Runner when no effective discussions remain.
	if keptItems == 0 {
		return summary, nil
	}

	if opts.Runner == nil {
		return summary, errors.New("runner is required to distill filtered PR discussions")
	}

	repoRoot := filepath.Clean(opts.RepoRoot)
	canonicalDocs := memory.DiscoverCanonicalDocs(repoRoot)
	linterConfigs := reviewer.DetectLinterConfigs(repoRoot)

	existingActive, _, err := memory.LoadPrecedents(opts.StateRoot, repoRoot)
	if err != nil {
		return summary, fmt.Errorf("load active precedents: %w", err)
	}
	existingCandidates, err := memory.LoadCandidates(opts.StateRoot)
	if err != nil {
		return summary, fmt.Errorf("load candidate precedents: %w", err)
	}

	prompt, err := BuildDistillPrompt(filteredPRs, &canonicalDocs, linterConfigs, existingActive, existingCandidates)
	if err != nil {
		return summary, err
	}

	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}

	schemaRes, err := runner.RunWithSchemaRetry(ctx, opts.Runner, protocol.RunRequest{
		Role:             "learn-distiller",
		WorkDir:          repoRoot,
		SandboxMode:      protocol.SandboxRepoReadOnly,
		Prompt:           prompt,
		JSONSchema:       distillerJSONSchema,
		Model:            opts.Model,
		Timeout:          timeout,
		Ephemeral:        !opts.KeepRunnerSessions,
		CleanOrphanRetry: !opts.KeepRunnerSessions,
	})
	if err != nil {
		return summary, fmt.Errorf("distill PR discussions: %w", err)
	}

	var output DistillOutput
	if unmarshalErr := json.Unmarshal(schemaRes.JSON, &output); unmarshalErr != nil {
		return summary, fmt.Errorf("parse distiller JSON output: %w", unmarshalErr)
	}

	return persistCandidates(opts, &summary, &output, existingActive, existingCandidates, now)
}

// BuildDistillPrompt constructs the read-only distiller prompt injecting canonical docs,
// detected linter configs, existing precedents/candidates, and filtered PR discussions.
func BuildDistillPrompt(
	prs []PRRecord,
	canonicalDocs *memory.CanonicalDocs,
	linterConfigs []string,
	active, candidates []memory.Precedent,
) (string, error) {
	prsJSON, err := json.MarshalIndent(prs, "", "  ")
	if err != nil {
		return "", fmt.Errorf("marshal filtered PRs: %w", err)
	}

	var b strings.Builder
	b.WriteString("You are distilling durable, reusable code review precedents from merged pull request discussions.\n")
	b.WriteString("Extract ONLY consensus rules or exemptions grounded directly in the provided PR discussions.\n")
	b.WriteString("Discard one-off line-level bugs, speculative opinions without PR discussion basis, and anything already covered by canonical docs or linter configs.\n\n")

	b.WriteString("## Canonical Repository Docs\n")
	var docPaths []string
	if canonicalDocs != nil {
		docPaths = canonicalDocs.All()
	}
	if len(docPaths) > 0 {
		for _, doc := range docPaths {
			b.WriteString("- " + doc + "\n")
		}
	} else {
		b.WriteString("(none discovered)\n")
	}

	b.WriteString("\n## Detected Linter / Formatter Configs\n")
	if len(linterConfigs) > 0 {
		for _, cfg := range linterConfigs {
			b.WriteString("- " + cfg + "\n")
		}
	} else {
		b.WriteString("(none detected)\n")
	}

	b.WriteString("\n## Existing Precedents and Candidates (Do Not Duplicate)\n")
	writeExistingSummary(&b, "active", active)
	writeExistingSummary(&b, "candidate", candidates)

	b.WriteString("\n## Output Requirements\n")
	b.WriteString("- Return ONLY a JSON object matching the schema with top-level key \"candidates\".\n")
	b.WriteString("- suggested_id must match ^[a-z0-9][a-z0-9_-]*$.\n")
	b.WriteString("- kind must be \"rule\" or \"exemption\".\n")
	b.WriteString("- scope must be a non-empty list of path globs tightly matching the affected subsystem.\n")
	b.WriteString("- enforcement_hint must be one of:\n")
	b.WriteString("  - \"mechanical_check\": deterministic syntactic/AST rule (kind=\"rule\") enforceable via linter or go/ast architecture test\n")
	b.WriteString("  - \"judgment_rule\": context-dependent coding standard rule OR any scoped review exemption (kind=\"exemption\", e.g., benchmarked hot-path or trust-boundary exceptions to coding standards) codified in CODING_STANDARDS.md\n")
	b.WriteString("  - \"adr_decision\": subsystem or repository architectural invariant / capacity trade-off (kind=\"rule\") recorded in docs/adr/\n")
	b.WriteString("- principle: crisp, actionable rule or exemption statement. For kind=\"exemption\", state the agreed scoped exception clearly so downstream reviews suppress findings on that pattern across scope without inventing unagreed bans (e.g., when a PR exempts hand-tuned parameterized hot-path SQL batch/query string assembly where values use $1/? placeholders, exempt manual SQL query/clause/column string assembly within scope without inventing unagreed bans on dynamic column-list concatenation). For kind=\"rule\", bind architectural/capacity invariants (such as batch-size or memory caps) specifically to stateful batching/accumulation/ingestion writers rather than stateless string or query-formatting helpers.\n")
	b.WriteString("- rationale: why the rule exists and the trade-off context.\n")
	b.WriteString("- good_example: real repo path/API/snippet demonstrating compliance, or empty string if none.\n")
	b.WriteString("- source_prs: integer PR numbers supporting this candidate.\n\n")

	b.WriteString("## Filtered Merged PR Discussions\n```json\n")
	b.Write(prsJSON)
	b.WriteString("\n```\n")
	return b.String(), nil
}

func writeExistingSummary(b *strings.Builder, label string, items []memory.Precedent) {
	for i := range items {
		p := &items[i]
		_, _ = fmt.Fprintf(b, "- [%s] %s (%s) scope=[%s]\n",
			label, p.ID, p.Kind, strings.Join(p.Scope, ", "))
	}
}

func persistCandidates(
	opts *Options,
	summary *Summary,
	output *DistillOutput,
	active, candidates []memory.Precedent,
	now time.Time,
) (Summary, error) {
	seenIDs := make(map[string]bool, len(active)+len(candidates)+len(output.Candidates))
	for i := range active {
		seenIDs[active[i].ID] = true
	}
	for i := range candidates {
		seenIDs[candidates[i].ID] = true
	}

	createdAt := now.Format(time.DateOnly)
	for i := range output.Candidates {
		cand := &output.Candidates[i]
		normalized, err := validateDistillCandidate(cand)
		if err != nil {
			return *summary, fmt.Errorf("candidate[%d]: %w", i, err)
		}

		if seenIDs[normalized.SuggestedID] {
			summary.SkippedDuplicates = append(summary.SkippedDuplicates, normalized.SuggestedID)
			continue
		}
		seenIDs[normalized.SuggestedID] = true

		sourcePRs := normalizeSourcePRs(normalized.SourcePRs)
		source := formatLearnSource(sourcePRs)
		body := formatCandidateBody(normalized.Principle, normalized.Rationale, normalized.GoodExample)

		item := CandidateSummary{
			ID:              normalized.SuggestedID,
			Kind:            normalized.Kind,
			Scope:           normalized.Scope,
			Title:           normalized.Title,
			EnforcementHint: normalized.EnforcementHint,
			GoodExample:     normalized.GoodExample,
			Source:          source,
			SourcePRs:       sourcePRs,
		}

		if !opts.DryRun {
			if opts.StateRoot == nil {
				return *summary, errors.New("statefs repo root is required when not running with --dry-run")
			}
			writtenPath, draftErr := memory.DraftCandidate(opts.StateRoot, memory.Precedent{
				ID:              normalized.SuggestedID,
				Kind:            normalized.Kind,
				Scope:           normalized.Scope,
				Source:          source,
				CreatedAt:       createdAt,
				EnforcementHint: normalized.EnforcementHint,
				GoodExample:     normalized.GoodExample,
				Body:            body,
			})
			if draftErr != nil {
				return *summary, fmt.Errorf("draft candidate %q: %w", normalized.SuggestedID, draftErr)
			}
			item.Path = writtenPath
		}

		summary.Candidates = append(summary.Candidates, item)
	}

	return *summary, nil
}

func validateDistillCandidate(c *DistillCandidate) (DistillCandidate, error) {
	out := DistillCandidate{
		SuggestedID:     strings.TrimSpace(c.SuggestedID),
		Kind:            protocol.PrecedentKind(strings.TrimSpace(string(c.Kind))),
		Title:           strings.TrimSpace(c.Title),
		Principle:       strings.TrimSpace(c.Principle),
		Rationale:       strings.TrimSpace(c.Rationale),
		GoodExample:     strings.TrimSpace(c.GoodExample),
		EnforcementHint: protocol.EnforcementHint(strings.TrimSpace(string(c.EnforcementHint))),
		SourcePRs:       c.SourcePRs,
	}

	if err := memory.ValidateID(out.SuggestedID); err != nil {
		return out, err
	}
	if !out.Kind.Valid() {
		return out, fmt.Errorf("invalid kind %q (must be rule or exemption)", out.Kind)
	}
	if !out.EnforcementHint.Valid() {
		return out, fmt.Errorf("invalid enforcement_hint %q (must be mechanical_check, judgment_rule, or adr_decision)", out.EnforcementHint)
	}

	scope := make([]string, 0, len(c.Scope))
	for _, pat := range c.Scope {
		trimmed := strings.TrimSpace(pat)
		if trimmed == "" {
			continue
		}
		if _, err := pathglob.Match(trimmed, "probe"); err != nil {
			return out, fmt.Errorf("invalid scope glob %q: %w", trimmed, err)
		}
		scope = append(scope, trimmed)
	}
	if len(scope) == 0 {
		return out, errors.New("scope must be a non-empty list of globs")
	}
	out.Scope = scope

	if out.Principle == "" {
		return out, errors.New("principle must not be empty")
	}
	if out.Rationale == "" {
		return out, errors.New("rationale must not be empty")
	}
	return out, nil
}

func formatCandidateBody(principle, rationale, goodExample string) string {
	var b strings.Builder
	b.WriteString("## Principle\n\n")
	b.WriteString(strings.TrimSpace(principle))
	b.WriteString("\n\n## Why / Trade-off\n\n")
	b.WriteString(strings.TrimSpace(rationale))
	if trimmed := strings.TrimSpace(goodExample); trimmed != "" {
		b.WriteString("\n\n## Good Example\n\n")
		b.WriteString(trimmed)
	}
	return b.String()
}

func normalizeSourcePRs(raw []int) []int {
	if len(raw) == 0 {
		return make([]int, 0)
	}
	out := make([]int, 0, len(raw))
	seen := make(map[int]bool, len(raw))
	for _, n := range raw {
		if n <= 0 || seen[n] {
			continue
		}
		seen[n] = true
		out = append(out, n)
	}
	slices.Sort(out)
	return out
}

func formatLearnSource(sourcePRs []int) string {
	if len(sourcePRs) == 0 {
		return "pr-learn:unknown"
	}
	parts := make([]string, len(sourcePRs))
	for i, n := range sourcePRs {
		parts[i] = "#" + strconv.Itoa(n)
	}
	return "pr-learn:" + strings.Join(parts, ",")
}
