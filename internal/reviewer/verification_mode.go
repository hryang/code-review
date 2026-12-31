package reviewer

import "strings"

// StaticReadOnlyFallbackPrefix marks a Round 1 verification report produced
// without executing probes. Lead Reviewer must treat it as static code leads
// only and never as empirical runtime proof.
const StaticReadOnlyFallbackPrefix = "[STATIC READ-ONLY FALSIFICATION — NO PROBE EXECUTED]"

// FrameStaticReadOnlyReport enforces the non-empirical framing: it prepends the
// static fallback marker and strips/neutralizes any `VERIFICATION_STATUS: pass`
// authoritative runtime pass status lines.
func FrameStaticReadOnlyReport(report string) string {
	// Strip authoritative runtime pass lines regardless of leading Markdown
	// decoration, whitespace, backticks, or casing.
	var lines []string
	for line := range strings.SplitSeq(report, "\n") {
		probe := strings.ToLower(strings.TrimSpace(line))
		probe = strings.TrimLeft(probe, ">*- ")
		probe = strings.Trim(probe, "`")
		probe = strings.TrimSpace(probe)
		if rest, ok := strings.CutPrefix(probe, "verification_status:"); ok {
			val := strings.TrimSpace(rest)
			val = strings.TrimLeft(val, "`")
			if strings.HasPrefix(val, "pass") {
				continue
			}
		}
		lines = append(lines, line)
	}
	body := strings.TrimSpace(strings.Join(lines, "\n"))
	if strings.HasPrefix(body, StaticReadOnlyFallbackPrefix) {
		return body + "\n"
	}
	if body == "" {
		return StaticReadOnlyFallbackPrefix + "\n"
	}
	return StaticReadOnlyFallbackPrefix + "\n" + body + "\n"
}
