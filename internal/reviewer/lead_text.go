package reviewer

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

const (
	leadMaxTitleRunes      = 80
	leadMaxSummaryBytes    = 400
	leadMaxEvidenceRefs    = 2
	leadCompactNoteBytes   = 200
	leadEmpiricalMaxBytes  = 16 * 1024
	leadUnownedDeltaBudget = 16 * 1024
)

// collapseWhitespace folds every run of Unicode whitespace into a single ASCII
// space and trims the edges. It never splits a multi-byte rune.
func collapseWhitespace(raw string) string {
	return strings.Join(strings.Fields(raw), " ")
}

// normalizeLeadFindingTitle safely collapses whitespace and rune-truncates an
// overlong Lead Reviewer title to <= 80 characters.
func normalizeLeadFindingTitle(raw string) string {
	collapsed := collapseWhitespace(raw)
	runes := []rune(collapsed)
	if len(runes) <= leadMaxTitleRunes {
		return collapsed
	}
	return string(runes[:leadMaxTitleRunes])
}

// normalizeLeadFindingSummary safely collapses whitespace and truncates an
// overlong Lead Reviewer summary to <= 400 UTF-8 bytes on a rune boundary.
func normalizeLeadFindingSummary(raw string) string {
	collapsed := collapseWhitespace(raw)
	return truncateUTF8Bytes(collapsed, leadMaxSummaryBytes)
}

func truncateUTF8Bytes(raw string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(raw) <= maxBytes {
		return raw
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(raw[cut]) {
		cut--
	}
	return raw[:cut]
}

func compactLeadNote(raw string) string {
	return truncateUTF8Bytes(collapseWhitespace(raw), leadCompactNoteBytes)
}

// writeBlockingAdmissionAndCompactnessContract solidifies the shared blocking
// admission requirements and single-root-cause compactness contract in both
// Round 1 and Round 2..N Lead Reviewer prompts.
func writeBlockingAdmissionAndCompactnessContract(b *strings.Builder) {
	b.WriteString("\n[BLOCKING ADMISSION REQUIREMENTS — ALL THREE REQUIRED]\n")
	b.WriteString("- Grade a finding 'blocking' ONLY when ALL three hold:\n")
	b.WriteString("  (1) Concrete trigger reachable within a realistic 1x–10x workload envelope; state the exact trigger condition.\n")
	b.WriteString("  (2) Non-empty source, documentation, or execution evidence line citing a real file:line or command output.\n")
	b.WriteString("  (3) Substantive consequence: data loss/corruption, security exposure, silent false-green, crash, or contract/spec/ADR break (including empirically proven runtime panic/crash such as index out of range or nil dereference proven by verification execution output, or a reachable panic on an exported function lacking an (..., error) / (..., bool) return contract, even if a comment merely notes the missing guard).\n")
	b.WriteString("- If any requirement is missing, downgrade the item to 'advisory' or drop it.\n")
	b.WriteString("- Dead-code / missing-entrypoint claims ONLY: a finding whose defect claim is merely that a newly-added helper function has no callers yet (dead code) or that a partial 'package main' file does not yet define 'func main()' (when 'func main()' was not deleted from base_ref) is at most 'advisory', NEVER 'blocking'. Do NOT downgrade substantive security or correctness defects inside a newly-added function (such as unvalidated os.ReadFile/os.Open path traversal, SQL string concatenation, data races, panics, or broken error contracts) merely because its callers are not yet wired.\n")
	b.WriteString("- No unwritten trust-boundary self-exemption: never invent an unwritten trust-boundary exemption from a directory name alone (such as cmd/** or hot-path/**) when <canonical_docs> and bound <matched_precedents> declare none — unvalidated caller-supplied file paths passed directly to os.ReadFile/os.Open/os.WriteFile without filepath.Clean + base-directory containment, or raw SQL string concatenation, are 'blocking' security exposures unless an explicit <canonical_docs> authority or bound kind=exemption Precedent exempts that scope.\n")
	b.WriteString("\n[SINGLE-ROOT-CAUSE COMPACTNESS CONTRACT]\n")
	b.WriteString("- Report exactly one root cause per finding; NEVER combine multiple issues into a single (A)(B) compound entry.\n")
	fmt.Fprintf(b, "- Keep each title <= %d characters (whitespace-collapsed), each summary <= %d bytes, and cite <= %d evidence reference segments.\n",
		leadMaxTitleRunes, leadMaxSummaryBytes, leadMaxEvidenceRefs)
}
