package reviewer

import (
	"fmt"
	"slices"
	"strings"

	"github.com/hryang/code-review/internal/memory"
	"github.com/hryang/code-review/internal/protocol"
)

func exemptionPrecedents(precedents []memory.Precedent) []memory.Precedent {
	out := make([]memory.Precedent, 0)
	for i := range precedents {
		if precedents[i].Kind == protocol.PrecedentKindExemption {
			out = append(out, precedents[i])
		}
	}
	return out
}

func exemptionMap(precedents []memory.Precedent) map[string]memory.Precedent {
	exemptions := exemptionPrecedents(precedents)
	out := make(map[string]memory.Precedent, len(exemptions))
	for i := range exemptions {
		out[exemptions[i].ID] = exemptions[i]
	}
	return out
}

func writeExemptionPrecedentEnforcement(b *strings.Builder, precedents []memory.Precedent, findingField string) {
	exemptions := exemptionPrecedents(precedents)
	if len(exemptions) == 0 {
		return
	}
	b.WriteString("\n[EXEMPTION PRECEDENT ENFORCEMENT — MANDATORY]\n")
	b.WriteString("- Active exemption Precedents are binding authority over Review Lens findings. For every finding whose file matches an exemption precedent scope and whose concern is covered by its body:\n")
	_, _ = fmt.Fprintf(b, "  - REMOVE it from %s;\n", findingField)
	b.WriteString("  - Append a suppressed_by_precedent entry with the exact precedent_id, lens, reason, and the finding's file/start_line/end_line when known.\n")
	b.WriteString("- NEVER leave the same issue in both findings and suppressed_by_precedent.\n")
	writePrecedentsSection(b, exemptions, "")
}

func clustersHaveExemptionPrecedents(clusters []CandidateCluster) bool {
	for i := range clusters {
		for j := range clusters[i].MatchedPrecedents {
			if clusters[i].MatchedPrecedents[j].Kind == protocol.PrecedentKindExemption {
				return true
			}
		}
	}
	return false
}

func writeClusterExemptionEnforcement(b *strings.Builder) {
	b.WriteString("\n[EXEMPTION PRECEDENT ENFORCEMENT — MANDATORY]\n")
	b.WriteString("- Active exemption Precedents bound in a cluster's <matched_precedents> (exemptions=\"<id>\") hold supreme authority over all lens candidates in that cluster.\n")
	b.WriteString("- Suppress even when a lens (correctness, security, standards, architecture) frames the exempted pattern under a stricter or broader label (e.g., unvalidated path/arbitrary file read on an exempted CLI os.ReadFile path, or SQL string/column concatenation on an exempted hot-path SQL builder), unless a candidate proves a separate defect on unexempted logic outside the exemption's stated concern.\n")
	b.WriteString("- For every cluster covered by its bound exemption Precedent: OMIT the issue from new_findings AND append a suppressed_by_precedent entry (precedent_id, lens, reason, file, start_line, end_line). Apply exemptions ONLY to clusters binding them in <matched_precedents>; never suppress unbound clusters.\n")
	b.WriteString("- When a cluster binds a hot-path SQL string-assembly exemption (where value parameters use $1/? placeholders), it suppresses manual SQL query/column/clause string concatenation findings (including SELECT/INSERT ... + cols + ... VALUES ($1)) from standards, correctness, and security within that scope.\n")
	b.WriteString("- When a cluster binds a local-CLI trust-boundary exemption on cmd/**, it suppresses os.ReadFile / unvalidated file-path / path-traversal findings within that scope.\n")
}

type findingAccessors[T any] struct {
	file   func(*T) string
	lenses func(*T) []string
	lines  func(*T) (int, int)
}

func filterExplicitlySuppressed[T any](
	items []T,
	acc findingAccessors[T],
	suppressed []protocol.SuppressedFinding,
	exemptions map[string]memory.Precedent,
) []T {
	if len(items) == 0 || len(suppressed) == 0 || len(exemptions) == 0 {
		return items
	}
	removed := make([]bool, len(items))
	for si := range suppressed {
		sup := &suppressed[si]
		precedent, ok := exemptions[strings.TrimSpace(sup.PrecedentID)]
		if !ok || precedent.Kind != protocol.PrecedentKindExemption {
			continue
		}
		candidates := suppressionCandidates(items, acc, removed, sup, &precedent)
		if len(candidates) == 0 {
			continue
		}
		if strings.TrimSpace(sup.File) == "" && len(candidates) > 1 {
			continue
		}
		for _, idx := range candidates {
			removed[idx] = true
		}
	}
	kept := make([]T, 0, len(items))
	for i := range items {
		if removed[i] {
			continue
		}
		kept = append(kept, items[i])
	}
	return kept
}

func suppressionCandidates[T any](
	items []T,
	acc findingAccessors[T],
	removed []bool,
	sup *protocol.SuppressedFinding,
	precedent *memory.Precedent,
) []int {
	if sup == nil || precedent == nil {
		return nil
	}
	lens := strings.TrimSpace(sup.Lens)
	candidates := make([]int, 0)
	for i := range items {
		if removed[i] {
			continue
		}
		file := acc.file(&items[i])
		startLine, endLine := acc.lines(&items[i])
		if !fileMatchesPrecedent(precedent, file) || !suppressionAnchorMatches(sup, file, startLine, endLine) {
			continue
		}
		if lens != "" && !slices.Contains(acc.lenses(&items[i]), lens) {
			continue
		}
		windowStart, windowEnd, hasWindow, matched := exemptionWindowForFile(precedent, file)
		if !matched {
			continue
		}
		if hasWindow && !findingWithinLineWindow(startLine, endLine, windowStart, windowEnd) {
			continue
		}
		candidates = append(candidates, i)
	}
	return candidates
}

func findingWithinLineWindow(findingStart, findingEnd, windowStart, windowEnd int) bool {
	if findingStart <= 0 && findingEnd <= 0 {
		return false
	}
	fStart, fEnd := findingStart, findingEnd
	if fStart <= 0 {
		fStart = fEnd
	}
	if fEnd <= 0 || fEnd < fStart {
		fEnd = fStart
	}
	wStart, wEnd := windowStart, windowEnd
	if wStart <= 0 {
		wStart = wEnd
	}
	if wEnd <= 0 || wEnd < wStart {
		wEnd = wStart
	}
	return fStart >= wStart && fEnd <= wEnd
}

func fileMatchesPrecedent(precedent *memory.Precedent, file string) bool {
	if precedent == nil || strings.TrimSpace(file) == "" {
		return false
	}
	return len(memory.MatchPrecedents([]memory.Precedent{*precedent}, []string{file})) > 0
}

func suppressionAnchorMatches(sup *protocol.SuppressedFinding, file string, findingStart, findingEnd int) bool {
	if sup == nil {
		return false
	}
	if strings.TrimSpace(sup.File) != "" && normalizeRepoPath(sup.File) != normalizeRepoPath(file) {
		return false
	}
	if sup.StartLine <= 0 && sup.EndLine <= 0 {
		return true
	}
	if findingStart <= 0 && findingEnd <= 0 {
		return true
	}
	supStart, supEnd := sup.StartLine, sup.EndLine
	if supStart <= 0 {
		supStart = supEnd
	}
	if supEnd <= 0 || supEnd < supStart {
		supEnd = supStart
	}
	fStart, fEnd := findingStart, findingEnd
	if fStart <= 0 {
		fStart = fEnd
	}
	if fEnd <= 0 || fEnd < fStart {
		fEnd = fStart
	}
	return fStart <= supEnd && fEnd >= supStart
}

func applyRound1PrecedentSuppressions(out *protocol.LeadRound1Output, precedents []memory.Precedent) {
	if out == nil || len(out.NewFindings) == 0 || len(out.SuppressedByPrecedent) == 0 {
		return
	}
	exemptions := exemptionMap(precedents)
	out.NewFindings = filterExplicitlySuppressed(
		out.NewFindings,
		findingAccessors[protocol.LeadNewFinding]{
			file:   func(f *protocol.LeadNewFinding) string { return f.File },
			lenses: func(f *protocol.LeadNewFinding) []string { return f.Lenses },
			lines:  func(f *protocol.LeadNewFinding) (int, int) { return f.StartLine, f.EndLine },
		},
		out.SuppressedByPrecedent,
		exemptions,
	)
}

func applyRound2PrecedentSuppressions(out *protocol.LeadRound2Output, precedents []memory.Precedent) {
	if out == nil || len(out.DeltaNewFindings) == 0 || len(out.SuppressedByPrecedent) == 0 {
		return
	}
	exemptions := exemptionMap(precedents)
	out.DeltaNewFindings = filterExplicitlySuppressed(
		out.DeltaNewFindings,
		findingAccessors[protocol.LeadDeltaFinding]{
			file:   func(f *protocol.LeadDeltaFinding) string { return f.File },
			lenses: func(f *protocol.LeadDeltaFinding) []string { return f.Lenses },
			lines:  func(f *protocol.LeadDeltaFinding) (int, int) { return f.StartLine, f.EndLine },
		},
		out.SuppressedByPrecedent,
		exemptions,
	)
}
