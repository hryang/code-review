package reviewer

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/hryang/code-review/internal/diffpack"
	"github.com/hryang/code-review/internal/lens"
	"github.com/hryang/code-review/internal/memory"
	"github.com/hryang/code-review/internal/protocol"
)

type sharedCandidateText struct {
	id   string
	text string
}

// renderLeadCandidateCluster renders one CandidateCluster deterministically and
// compresses duplicate candidate text only when a single extreme cluster would
// exceed the Lead batch budget. Clusters are never split or dropped.
func renderLeadCandidateCluster(cluster *CandidateCluster) string {
	return renderLeadCandidateClusterBudget(cluster, "", leadClusterBudgetBytes)
}

func renderLeadCandidateClusterBudget(cluster *CandidateCluster, r0Ref string, budget int) string {
	if cluster == nil {
		return ""
	}
	if budget <= 0 {
		budget = leadClusterBudgetBytes
	}
	basic := renderLeadCandidateClusterBasicWithRef(cluster, r0Ref)
	if diffpack.EffectivePromptBytes(basic) <= budget {
		return basic
	}
	fullCompressed := renderLeadCandidateClusterCompressedWithRef(cluster, -1, r0Ref)
	if diffpack.EffectivePromptBytes(fullCompressed) <= budget {
		return fullCompressed
	}
	return fitCompressedClusterToBudgetWithRef(cluster, r0Ref, budget)
}

func fitCompressedClusterToBudget(cluster *CandidateCluster) string {
	return fitCompressedClusterToBudgetWithRef(cluster, "", leadClusterBudgetBytes)
}

func fitCompressedClusterToBudgetWithRef(cluster *CandidateCluster, r0Ref string, budget int) string {
	if budget <= 0 {
		budget = leadClusterBudgetBytes
	}
	hi := maxSharedCandidateTextEff(cluster)
	best := renderLeadCandidateClusterCompressedWithRef(cluster, 0, r0Ref)
	if diffpack.EffectivePromptBytes(best) > budget {
		return best
	}
	lo := 1
	for lo <= hi {
		mid := (lo + hi) / 2
		candidate := renderLeadCandidateClusterCompressedWithRef(cluster, mid, r0Ref)
		if diffpack.EffectivePromptBytes(candidate) <= budget {
			best = candidate
			lo = mid + 1
			continue
		}
		hi = mid - 1
	}
	return best
}

func maxSharedCandidateTextEff(cluster *CandidateCluster) int {
	maxEff := 0
	for i := range cluster.Candidates {
		for _, text := range []string{cluster.Candidates[i].Claim, cluster.Candidates[i].Evidence} {
			compressed := compressRepeatedLines(strings.TrimSpace(text))
			if eff := diffpack.EffectivePromptBytes(compressed); eff > maxEff {
				maxEff = eff
			}
		}
	}
	return maxEff
}

func renderLeadCandidateClusterBasicWithRef(cluster *CandidateCluster, r0Ref string) string {
	var b strings.Builder
	writeClusterHeader(&b, cluster, false, r0Ref)
	writeClusterPrecedents(&b, cluster.MatchedPrecedents)
	for i := range cluster.Candidates {
		cand := &cluster.Candidates[i]
		writeCandidateOpenTag(&b, cand)
		if strings.TrimSpace(cand.Claim) != "" {
			_, _ = fmt.Fprintf(&b, "claim: %s\n", cand.Claim)
		}
		if strings.TrimSpace(cand.Evidence) != "" {
			b.WriteString("<evidence>\n")
			b.WriteString(cand.Evidence)
			if !strings.HasSuffix(cand.Evidence, "\n") {
				b.WriteByte('\n')
			}
			b.WriteString("</evidence>\n")
		}
		writeCandidateOptionalFields(&b, cand)
		b.WriteString("</candidate>\n")
	}
	writeClusterFooter(&b)
	return b.String()
}

func renderLeadCandidateClusterCompressed(cluster *CandidateCluster, maxBodyEff int) string {
	return renderLeadCandidateClusterCompressedWithRef(cluster, maxBodyEff, "")
}

func renderLeadCandidateClusterCompressedWithRef(cluster *CandidateCluster, maxBodyEff int, r0Ref string) string {
	claims, evidences, claimRefs, evidenceRefs := collectSharedCandidateText(cluster)
	var b strings.Builder
	writeClusterHeader(&b, cluster, true, r0Ref)
	writeClusterPrecedents(&b, cluster.MatchedPrecedents)
	for i := range claims {
		writeSharedCandidateText(&b, "shared_claim", &claims[i], maxBodyEff)
	}
	for i := range evidences {
		writeSharedCandidateText(&b, "shared_candidate_evidence", &evidences[i], maxBodyEff)
	}
	for i := range cluster.Candidates {
		cand := &cluster.Candidates[i]
		writeCandidateOpenTag(&b, cand)
		writeCandidateSharedRefs(&b, claimRefs[i], evidenceRefs[i])
		writeCandidateOptionalFields(&b, cand)
		b.WriteString("</candidate>\n")
	}
	writeClusterFooter(&b)
	return b.String()
}

func collectSharedCandidateText(
	cluster *CandidateCluster,
) (claims, evidences []sharedCandidateText, claimRefs, evidenceRefs []string) {
	claimIndex := make(map[string]string)
	evidenceIndex := make(map[string]string)
	claimRefs = make([]string, len(cluster.Candidates))
	evidenceRefs = make([]string, len(cluster.Candidates))
	for i := range cluster.Candidates {
		cand := &cluster.Candidates[i]
		claimText := compressRepeatedLines(strings.TrimSpace(cand.Claim))
		if claimText != "" {
			id, ok := claimIndex[claimText]
			if !ok {
				id = fmt.Sprintf("cl-%03d", len(claims)+1)
				claimIndex[claimText] = id
				claims = append(claims, sharedCandidateText{id: id, text: claimText})
			}
			claimRefs[i] = id
		}
		evidenceText := compressRepeatedLines(strings.TrimSpace(cand.Evidence))
		if evidenceText != "" {
			id, ok := evidenceIndex[evidenceText]
			if !ok {
				id = fmt.Sprintf("ev-%03d", len(evidences)+1)
				evidenceIndex[evidenceText] = id
				evidences = append(evidences, sharedCandidateText{id: id, text: evidenceText})
			}
			evidenceRefs[i] = id
		}
	}
	return claims, evidences, claimRefs, evidenceRefs
}

func writeSharedCandidateText(b *strings.Builder, tag string, item *sharedCandidateText, maxBodyEff int) {
	_, _ = fmt.Fprintf(b, "<%s id=%q>\n", tag, item.id)
	body := item.text
	if maxBodyEff >= 0 {
		body = capPromptText(body, maxBodyEff)
	}
	if body != "" {
		b.WriteString(body)
		if !strings.HasSuffix(body, "\n") {
			b.WriteByte('\n')
		}
	}
	_, _ = fmt.Fprintf(b, "</%s>\n", tag)
}

func compressRepeatedLines(text string) string {
	if text == "" {
		return ""
	}
	lines := strings.Split(text, "\n")
	var b strings.Builder
	for i := 0; i < len(lines); {
		j := i + 1
		for j < len(lines) && strings.TrimSpace(lines[j]) == strings.TrimSpace(lines[i]) {
			j++
		}
		count := j - i
		if count >= 3 && strings.TrimSpace(lines[i]) != "" {
			_, _ = fmt.Fprintf(&b, "%s [repeated x%d]\n", lines[i], count)
		} else {
			for k := i; k < j; k++ {
				b.WriteString(lines[k])
				if k < j-1 || j < len(lines) {
					b.WriteByte('\n')
				}
			}
		}
		i = j
	}
	return strings.TrimRight(b.String(), "\n")
}

func writeClusterHeader(b *strings.Builder, cluster *CandidateCluster, compressed bool, r0Ref string) {
	_, _ = fmt.Fprintf(b, "<candidate_cluster id=%q primary_package=%q requires_heavy=%q compressed=%q",
		cluster.ClusterID, cluster.PrimaryPackage, boolString(cluster.RequiresHeavy), boolString(compressed))
	if strings.TrimSpace(r0Ref) != "" {
		_, _ = fmt.Fprintf(b, " r0_refs=%q", r0Ref)
	}
	if ids := clusterExemptionIDs(cluster.MatchedPrecedents); len(ids) > 0 {
		_, _ = fmt.Fprintf(b, " exemptions=%q", strings.Join(ids, ","))
	}
	b.WriteString(">\n")
}

func clusterExemptionIDs(precedents []memory.Precedent) []string {
	ids := make([]string, 0)
	for i := range precedents {
		if precedents[i].Kind == protocol.PrecedentKindExemption && strings.TrimSpace(precedents[i].ID) != "" {
			ids = append(ids, precedents[i].ID)
		}
	}
	return ids
}

func writeClusterFooter(b *strings.Builder) {
	b.WriteString("</candidate_cluster>\n")
}

func writeClusterPrecedents(b *strings.Builder, precedents []memory.Precedent) {
	if len(precedents) == 0 {
		return
	}
	b.WriteString("<matched_precedents>\n")
	for i := range precedents {
		p := &precedents[i]
		_, _ = fmt.Fprintf(b, "- id: %s | kind: %s | scope: [%s]\n",
			p.ID, p.Kind, strings.Join(p.Scope, ", "))
		if strings.TrimSpace(p.Body) != "" {
			b.WriteString("  body: ")
			b.WriteString(strings.Join(strings.Fields(p.Body), " "))
			b.WriteByte('\n')
		}
	}
	b.WriteString("</matched_precedents>\n")
}

func writeCandidateOpenTag(b *strings.Builder, cand *RawCandidate) {
	_, _ = fmt.Fprintf(b,
		"<candidate id=%q lens=%q tier=%q source=%q severity_hint=%q anchor=%q symbol=%q unverified_retry=%q citation_unverified=%q>\n",
		cand.CandidateID,
		cand.LensID,
		cand.LensTier,
		string(cand.Source),
		string(cand.SeverityHint),
		candidateAnchorText(cand),
		cand.Symbol,
		boolString(cand.UnverifiedRetry),
		boolString(cand.CitationUnverified),
	)
}

func writeCandidateSharedRefs(b *strings.Builder, claimRef, evidenceRef string) {
	if claimRef != "" {
		_, _ = fmt.Fprintf(b, "claim_ref: %s\n", claimRef)
	}
	if evidenceRef != "" {
		_, _ = fmt.Fprintf(b, "evidence_ref: %s\n", evidenceRef)
	}
}

func writeCandidateOptionalFields(b *strings.Builder, cand *RawCandidate) {
	if strings.TrimSpace(cand.RuleOrSpecRef) != "" {
		_, _ = fmt.Fprintf(b, "rule_or_spec_ref: %s\n", cand.RuleOrSpecRef)
	}
	if strings.TrimSpace(cand.BoundaryCrossed) != "" {
		_, _ = fmt.Fprintf(b, "boundary_crossed: %s\n", cand.BoundaryCrossed)
	}
}

func candidateAnchorText(cand *RawCandidate) string {
	if cand == nil || cand.File == "" {
		return "module-level"
	}
	anchor := cand.File
	switch {
	case cand.StartLine > 0 && cand.EndLine > cand.StartLine:
		anchor = fmt.Sprintf("%s:%d-%d", cand.File, cand.StartLine, cand.EndLine)
	case cand.StartLine > 0:
		anchor = fmt.Sprintf("%s:%d", cand.File, cand.StartLine)
	case cand.EndLine > 0:
		anchor = fmt.Sprintf("%s:%d", cand.File, cand.EndLine)
	}
	return anchor
}

func boolString(value bool) string {
	if value {
		return "true"
	}
	return "false"
}

// RenderLeadCandidateClusters renders one batch of clusters in deterministic
// order for the Round 1 Lead Reviewer prompt. <shared_evidence> is emitted as a
// top-level sibling of <candidate_clusters>, with clusters referencing R0 via
// readable id@path:start-end foreign keys.
func RenderLeadCandidateClusters(clusters []CandidateCluster, batchIndex, batchTotal int) string {
	return renderLeadCandidateClustersWithCap(clusters, batchIndex, batchTotal, leadBatchMaxEffectiveBytes)
}

// renderLeadCandidateClustersFull renders clusters with full (untrimmed) R0 and
// candidate evidence subject only to the per-cluster extreme budget.
func renderLeadCandidateClustersFull(clusters []CandidateCluster, batchIndex, batchTotal int) string {
	if len(clusters) == 0 {
		return ""
	}
	catalog := newLeadSharedR0Catalog()
	refs := make([]string, len(clusters))
	for i := range clusters {
		refs[i] = catalog.addClusterR0(&clusters[i])
	}
	return renderLeadCandidateClustersBlock(clusters, refs, catalog.entries, batchIndex, batchTotal, leadClusterBudgetBytes)
}

func renderLeadCandidateClustersBlock(
	clusters []CandidateCluster,
	refs []string,
	shared []LeadSharedR0Slice,
	batchIndex, batchTotal, clusterBudget int,
) string {
	var b strings.Builder
	if len(shared) > 0 {
		b.WriteString(renderSharedEvidenceBlock(shared))
	} else {
		b.WriteString("<shared_evidence>\n</shared_evidence>\n")
	}
	_, _ = fmt.Fprintf(&b, "<candidate_clusters batch=%q total=%q>\n",
		strconv.Itoa(batchIndex), strconv.Itoa(batchTotal))
	for i := range clusters {
		b.WriteString(renderLeadCandidateClusterBudget(&clusters[i], refs[i], clusterBudget))
	}
	b.WriteString("</candidate_clusters>")
	return b.String()
}

func renderLeadCandidateClustersWithCap(
	clusters []CandidateCluster,
	batchIndex, batchTotal, maxEff int,
) string {
	if len(clusters) == 0 {
		return ""
	}
	if maxEff <= 0 {
		maxEff = leadBatchMaxEffectiveBytes
	}
	catalog := newLeadSharedR0Catalog()
	refs := make([]string, len(clusters))
	for i := range clusters {
		refs[i] = catalog.addClusterR0(&clusters[i])
	}
	entries := catalog.entries
	render := func(shared []LeadSharedR0Slice, clusterBudget int) string {
		return renderLeadCandidateClustersBlock(clusters, refs, shared, batchIndex, batchTotal, clusterBudget)
	}
	full := render(entries, leadClusterBudgetBytes)
	if diffpack.EffectivePromptBytes(full) <= maxEff {
		return full
	}
	lo, hi := 0, leadClusterBudgetBytes
	best := render(entries, 0)
	if diffpack.EffectivePromptBytes(best) > maxEff {
		trimmed := fitSharedR0EntriesToBudget(entries, maxEff/2)
		best = render(trimmed, 0)
		if diffpack.EffectivePromptBytes(best) <= maxEff {
			return best
		}
		// Keep headers and references; drop shared bodies that cannot fit.
		emptied := make([]LeadSharedR0Slice, len(entries))
		copy(emptied, entries)
		for i := range emptied {
			emptied[i].Body = ""
			emptied[i].Truncated = true
		}
		entries = emptied
		best = render(entries, 0)
		if diffpack.EffectivePromptBytes(best) > maxEff {
			// Headers alone exceed the budget: never silently return an
			// over-cap payload.
			return capPromptText(best, maxEff)
		}
		return best
	}
	for lo <= hi {
		mid := (lo + hi) / 2
		candidate := render(entries, mid)
		if diffpack.EffectivePromptBytes(candidate) <= maxEff {
			best = candidate
			lo = mid + 1
			continue
		}
		hi = mid - 1
	}
	return best
}

// writeCandidateOutputContract guides mounted built-in lenses to emit compact
// structured Markdown while external SKILL.md and native command lenses remain
// untouched and are normalized by the Go-side extractor.
func writeCandidateOutputContract(b *strings.Builder, l *lens.ResolvedLens) {
	if !isBuiltInCandidateLens(l) {
		return
	}
	b.WriteString("\n[CANDIDATE OUTPUT CONTRACT — COMPACT STRUCTURED MARKDOWN]\n")
	b.WriteString("- Prefer one compact Markdown list entry per root cause (never combine (A)(B) into one entry):\n")
	b.WriteString("  `- [blocking|advisory] path/to/file:start-end | <short title> | Evidence: <quoted code or trigger trace> | Rule: <rule/spec/precedent ref or -> | Boundary: <boundary crossed or ->`\n")
	b.WriteString("- A Markdown heading or list item may instead carry `path:line` with evidence on its continuation lines; Go-side normalization accepts both forms.\n")
	b.WriteString("- External mounted `SKILL.md` and native command lenses keep their native free-form Markdown; Go extracts Markdown headings, list items, and `path:line` anchors without changing their source files.\n")
	b.WriteString("- A merged primary review may prefix a finding with one optional primary dimension tag `[correctness]`, `[security]`, `[spec]`, or `[architecture]`; omit it to default to the lens id.\n")
	b.WriteString("- Never silently omit a substantive finding without a file location: place it in a paragraph under a heading so it becomes a module-level fallback candidate.\n")
}

func isBuiltInCandidateLens(l *lens.ResolvedLens) bool {
	if l == nil {
		return false
	}
	if l.ResolvedSource == protocol.LensResolvedVendored {
		return true
	}
	if l.ResolvedSource != "" {
		return false
	}
	switch l.ID {
	case lensIDSpec, lensIDStandards, lensIDCorrectness, lensIDSimplification, lensIDSecurity, lensIDArchitecture, lensIDVerification:
		return true
	default:
		return false
	}
}
