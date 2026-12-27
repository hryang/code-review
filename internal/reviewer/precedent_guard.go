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

func writeExemptionPrecedentEnforcement(b *strings.Builder, precedents []memory.Precedent, findingField string) {
	exemptions := exemptionPrecedents(precedents)
	if len(exemptions) == 0 {
		return
	}
	b.WriteString("\n[EXEMPTION PRECEDENT ENFORCEMENT — MANDATORY]\n")
	b.WriteString("- Active exemption Precedents are binding authority over Review Lens findings. For every finding whose file matches an exemption precedent scope and whose concern is covered by its body:\n")
	_, _ = fmt.Fprintf(b, "  - REMOVE it from %s;\n", findingField)
	b.WriteString("  - Append a suppressed_by_precedent entry with the exact precedent_id, lens, and reason.\n")
	b.WriteString("- NEVER leave the same issue in both findings and suppressed_by_precedent.\n")
	writePrecedentsSection(b, exemptions, "")
}

func explicitlySuppressedByExemption(
	file string,
	lenses []string,
	suppressed []protocol.SuppressedFinding,
	exemptions map[string]memory.Precedent,
) bool {
	if strings.TrimSpace(file) == "" || len(suppressed) == 0 || len(exemptions) == 0 {
		return false
	}
	for i := range suppressed {
		sup := &suppressed[i]
		p, ok := exemptions[strings.TrimSpace(sup.PrecedentID)]
		if !ok {
			continue
		}
		if !lensOverlapsSuppression(lenses, sup.Lens) {
			continue
		}
		if len(memory.MatchPrecedents([]memory.Precedent{p}, []string{file})) > 0 {
			return true
		}
	}
	return false
}

func lensOverlapsSuppression(findingLenses []string, suppressedLens string) bool {
	lens := strings.TrimSpace(suppressedLens)
	if lens == "" || len(findingLenses) == 0 {
		return true
	}
	return slices.Contains(findingLenses, lens)
}

func exemptionMap(precedents []memory.Precedent) map[string]memory.Precedent {
	out := make(map[string]memory.Precedent)
	for i := range precedents {
		if precedents[i].Kind == protocol.PrecedentKindExemption {
			out[precedents[i].ID] = precedents[i]
		}
	}
	return out
}

func applyRound1PrecedentSuppressions(out *protocol.LeadRound1Output, precedents []memory.Precedent) {
	if out == nil || len(out.NewFindings) == 0 || len(out.SuppressedByPrecedent) == 0 {
		return
	}
	exemptions := exemptionMap(precedents)
	if len(exemptions) == 0 {
		return
	}
	kept := make([]protocol.LeadNewFinding, 0, len(out.NewFindings))
	for i := range out.NewFindings {
		f := &out.NewFindings[i]
		if explicitlySuppressedByExemption(f.File, f.Lenses, out.SuppressedByPrecedent, exemptions) {
			continue
		}
		kept = append(kept, *f)
	}
	out.NewFindings = kept
}

func applyRound2PrecedentSuppressions(out *protocol.LeadRound2Output, precedents []memory.Precedent) {
	if out == nil || len(out.DeltaNewFindings) == 0 || len(out.SuppressedByPrecedent) == 0 {
		return
	}
	exemptions := exemptionMap(precedents)
	if len(exemptions) == 0 {
		return
	}
	kept := make([]protocol.LeadDeltaFinding, 0, len(out.DeltaNewFindings))
	for i := range out.DeltaNewFindings {
		f := &out.DeltaNewFindings[i]
		if explicitlySuppressedByExemption(f.File, f.Lenses, out.SuppressedByPrecedent, exemptions) {
			continue
		}
		kept = append(kept, *f)
	}
	out.DeltaNewFindings = kept
}
