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

type findingAccessors[T any] struct {
	file      func(*T) string
	lenses    func(*T) []string
	setLenses func(*T, []string)
	lines     func(*T) (int, int)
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
	remainingLenses := make([][]string, len(items))
	for i := range items {
		remainingLenses[i] = slices.Clone(acc.lenses(&items[i]))
	}
	removed := make([]bool, len(items))
	for si := range suppressed {
		sup := &suppressed[si]
		lens, candidates := suppressionCandidates(items, acc, remainingLenses, removed, sup, exemptions)
		if lens == "" || (strings.TrimSpace(sup.File) == "" && len(candidates) > 1) {
			continue
		}
		for _, idx := range candidates {
			remainingLenses[idx] = slices.DeleteFunc(remainingLenses[idx], func(l string) bool {
				return l == lens
			})
			if len(remainingLenses[idx]) == 0 {
				removed[idx] = true
			}
		}
	}
	kept := make([]T, 0, len(items))
	for i := range items {
		if removed[i] {
			continue
		}
		if len(remainingLenses[i]) != len(acc.lenses(&items[i])) {
			acc.setLenses(&items[i], remainingLenses[i])
		}
		kept = append(kept, items[i])
	}
	return kept
}

func suppressionCandidates[T any](
	items []T,
	acc findingAccessors[T],
	remainingLenses [][]string,
	removed []bool,
	sup *protocol.SuppressedFinding,
	exemptions map[string]memory.Precedent,
) (lens string, candidates []int) {
	precedent, ok := exemptions[strings.TrimSpace(sup.PrecedentID)]
	lens = strings.TrimSpace(sup.Lens)
	if !ok || lens == "" {
		return "", nil
	}
	candidates = make([]int, 0)
	for i := range items {
		if removed[i] || len(remainingLenses[i]) == 0 {
			continue
		}
		file := acc.file(&items[i])
		startLine, endLine := acc.lines(&items[i])
		if !fileMatchesPrecedent(&precedent, file) || !suppressionAnchorMatches(sup, file, startLine, endLine) {
			continue
		}
		if slices.Contains(remainingLenses[i], lens) {
			candidates = append(candidates, i)
		}
	}
	return lens, candidates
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
			file:      func(f *protocol.LeadNewFinding) string { return f.File },
			lenses:    func(f *protocol.LeadNewFinding) []string { return f.Lenses },
			setLenses: func(f *protocol.LeadNewFinding, lenses []string) { f.Lenses = lenses },
			lines:     func(f *protocol.LeadNewFinding) (int, int) { return f.StartLine, f.EndLine },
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
			file:      func(f *protocol.LeadDeltaFinding) string { return f.File },
			lenses:    func(f *protocol.LeadDeltaFinding) []string { return f.Lenses },
			setLenses: func(f *protocol.LeadDeltaFinding, lenses []string) { f.Lenses = lenses },
			lines:     func(f *protocol.LeadDeltaFinding) (int, int) { return f.StartLine, f.EndLine },
		},
		out.SuppressedByPrecedent,
		exemptions,
	)
}
