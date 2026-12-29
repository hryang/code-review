package reviewer

import (
	"fmt"
	"strings"

	"github.com/hryang/code-review/internal/diffpack"
)

// leadSharedR0Catalog assigns deterministic shared_evidence IDs to R0 excerpts
// and reuses an existing slice when it is byte-identical or overlaps the same
// file range. It is created fresh for every emitted batch and snapshot.
type leadSharedR0Catalog struct {
	entries []LeadSharedR0Slice
	byBody  map[string]int
}

func newLeadSharedR0Catalog() *leadSharedR0Catalog {
	return &leadSharedR0Catalog{byBody: make(map[string]int)}
}

func (c *leadSharedR0Catalog) add(body, filePath string, start, end int, form string, truncated bool) string {
	if c == nil || strings.TrimSpace(body) == "" {
		return ""
	}
	filePath = diffpack.NormalizeRepoPath(filePath)
	if start <= 0 {
		start = 1
	}
	if end < start {
		end = start
	}
	key := body
	if idx, ok := c.byBody[key]; ok {
		return c.entries[idx].Ref()
	}
	for i := range c.entries {
		existing := &c.entries[i]
		if existing.Path != filePath {
			continue
		}
		if start <= existing.EndLine && end >= existing.StartLine {
			c.byBody[key] = i
			return existing.Ref()
		}
	}
	entry := LeadSharedR0Slice{
		ID:        fmt.Sprintf("r0_%d", len(c.entries)+1),
		Path:      filePath,
		Lines:     sharedLineSpanText(start, end),
		StartLine: start,
		EndLine:   end,
		Form:      form,
		Truncated: truncated,
		Body:      body,
		Effective: diffpack.EffectivePromptBytes(body),
	}
	c.entries = append(c.entries, entry)
	c.byBody[key] = len(c.entries) - 1
	return entry.Ref()
}

func (c *leadSharedR0Catalog) addClusterR0(cluster *CandidateCluster) string {
	if c == nil || cluster == nil || strings.TrimSpace(cluster.CodeSnippetR0) == "" {
		return ""
	}
	filePath := normalizeRepoPath(cluster.R0Path)
	start, end := cluster.R0StartLine, cluster.R0EndLine
	if filePath == "" && len(cluster.Candidates) > 0 {
		filePath = normalizeRepoPath(cluster.Candidates[0].File)
	}
	if start <= 0 && len(cluster.Candidates) > 0 {
		start, end = cluster.Candidates[0].StartLine, cluster.Candidates[0].EndLine
	}
	if start <= 0 {
		start, end = 1, 1
	}
	if end < start {
		end = start
	}
	return c.add(cluster.CodeSnippetR0, filePath, start, end, cluster.R0Form, cluster.R0Truncated)
}

func renderSharedEvidenceBlock(entries []LeadSharedR0Slice) string {
	if len(entries) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("<shared_evidence>\n")
	for i := range entries {
		entry := &entries[i]
		_, _ = fmt.Fprintf(&b, "<r0_slice id=%q path=%q lines=%q", entry.ID, entry.Path, entry.Lines)
		if strings.TrimSpace(entry.Form) != "" {
			_, _ = fmt.Fprintf(&b, " form=%q", entry.Form)
		}
		if entry.Truncated {
			b.WriteString(" truncated=\"true\"")
		}
		b.WriteString(">\n")
		b.WriteString(entry.Body)
		if !strings.HasSuffix(entry.Body, "\n") {
			b.WriteByte('\n')
		}
		b.WriteString("</r0_slice>\n")
	}
	b.WriteString("</shared_evidence>\n")
	return b.String()
}

// fitSharedR0EntriesToBudget trims R0 bodies only as a last resort so a single
// extreme batch still obeys the <=64 KiB effective hard cap.
func fitSharedR0EntriesToBudget(entries []LeadSharedR0Slice, budget int) []LeadSharedR0Slice {
	if len(entries) == 0 || budget <= 0 {
		return entries
	}
	if diffpack.EffectivePromptBytes(renderSharedEvidenceBlock(entries)) <= budget {
		return entries
	}
	out := make([]LeadSharedR0Slice, len(entries))
	copy(out, entries)
	wrapperEff := diffpack.EffectivePromptBytes("<shared_evidence>\n</shared_evidence>\n")
	perEntryOverhead := 96
	remaining := max(budget-wrapperEff-len(out)*perEntryOverhead, 0)
	share := max(remaining/len(out), 0)
	for i := range out {
		body := capPromptText(out[i].Body, share)
		if body == "" {
			out[i].Body = ""
			out[i].Truncated = true
			continue
		}
		if body != out[i].Body {
			out[i].Body = body
			out[i].Truncated = true
		}
		out[i].Effective = diffpack.EffectivePromptBytes(out[i].Body)
	}
	return out
}
