package ctxpack

import (
	"fmt"
	"path"
	"strings"
)

const hunkWindowRadius = 40

func buildGoR0Candidates(st *sourceFileState) []*scopeCandidate {
	if st == nil || st.goInfo == nil || st.generated {
		return nil
	}
	seen := make(map[string]bool)
	var out []*scopeCandidate
	for _, hunk := range st.diff.Hunks {
		lines := affectedNewLines(hunk)
		for _, line := range lines {
			decl := st.goInfo.findContainingDecl(line)
			if decl == nil {
				continue
			}
			key := fmt.Sprintf("%d:%d:%s", decl.StartLine, decl.EndLine, decl.Name)
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, makeGoScopeCandidate(st, decl))
		}
	}
	return out
}

func affectedNewLines(h diffHunk) []int {
	var lines []int
	for _, line := range h.Lines {
		if line.Kind == '+' {
			lines = append(lines, line.NewLine)
		}
	}
	if len(lines) == 0 {
		line := h.NewStart
		if line <= 0 {
			line = 1
		}
		lines = append(lines, line)
	}
	return lines
}

func makeGoScopeCandidate(st *sourceFileState, decl *goDeclInfo) *scopeCandidate {
	winStart, winEnd := scopeWindow(st.diff.Hunks, decl.StartLine, decl.EndLine)
	return &scopeCandidate{
		Path:        st.diff.Path,
		Symbol:      declSymbol(decl),
		Risk:        2,
		StartLine:   decl.StartLine,
		EndLine:     decl.EndLine,
		WindowStart: winStart,
		WindowEnd:   winEnd,
		FullBody:    renderMarkedRange(st.lines, st.diff.Hunks, decl.StartLine, decl.EndLine),
		WindowBody:  renderMarkedRange(st.lines, st.diff.Hunks, winStart, winEnd),
		WindowForm:  formHunkWindow,
	}
}

func declSymbol(decl *goDeclInfo) string {
	if decl == nil {
		return ""
	}
	if decl.Receiver != "" {
		return "(" + decl.Receiver + ")." + decl.Name
	}
	return decl.Name
}

func scopeWindow(hunks []diffHunk, start, end int) (winStartResult, winEndResult int) {
	winStart, winEnd := 0, 0
	matched := false
	for _, h := range hunks {
		hs, he := hunkNewRange(h)
		if he < start || hs > end {
			continue
		}
		s := max(start, hs-hunkWindowRadius)
		e := min(end, he+hunkWindowRadius)
		if !matched {
			winStart, winEnd = s, e
			matched = true
			continue
		}
		winStart = min(winStart, s)
		winEnd = max(winEnd, e)
	}
	if !matched {
		return start, end
	}
	if winStart < 1 {
		winStart = 1
	}
	if winEnd < winStart {
		winEnd = winStart
	}
	return winStart, winEnd
}

func hunkNewRange(h diffHunk) (startLine, endLine int) {
	if h.NewCount <= 0 {
		line := max(1, h.NewStart)
		return line, line
	}
	start := max(1, h.NewStart)
	return start, start + h.NewCount - 1
}

func renderMarkedRange(lines []string, hunks []diffHunk, start, end int) string {
	deletedAt := make(map[int][]hunkLine)
	addedAt := make(map[int]string)
	for _, h := range hunks {
		cursor := max(1, h.NewStart)
		for _, hl := range h.Lines {
			switch hl.Kind {
			case ' ':
				cursor = hl.NewLine + 1
			case '+':
				addedAt[hl.NewLine] = hl.Text
				cursor = hl.NewLine + 1
			case '-':
				deletedAt[cursor] = append(deletedAt[cursor], hl)
			}
		}
	}
	start = max(1, start)
	var b strings.Builder
	for n := start; n <= end; n++ {
		for _, del := range deletedAt[n] {
			_, _ = fmt.Fprintf(&b, "%4d - %s\n", del.OldLine, del.Text)
		}
		text := ""
		if n-1 >= 0 && n-1 < len(lines) {
			text = lines[n-1]
		}
		if _, added := addedAt[n]; added {
			_, _ = fmt.Fprintf(&b, "%4d + %s\n", n, text)
		} else {
			_, _ = fmt.Fprintf(&b, "%4d   %s\n", n, text)
		}
	}
	return b.String()
}

func buildGeneratedSummary(st *sourceFileState) generatedScopeSummary {
	summary := generatedScopeSummary{
		Path:      st.diff.Path,
		Symbol:    "generated",
		StartLine: 1,
		EndLine:   max(1, len(st.lines)),
	}
	var b strings.Builder
	for i := range st.goInfo.Decls {
		decl := &st.goInfo.Decls[i]
		if decl.Signature == "" {
			continue
		}
		fmt.Fprintf(&b, "<signature>%s</signature>\n", decl.Signature)
	}
	if b.Len() == 0 {
		b.WriteString("<signature>// signature summary unavailable</signature>\n")
	}
	summary.Body = b.String()
	return summary
}

func buildFallbackWindowCandidate(st *sourceFileState) *scopeCandidate {
	if st == nil {
		return nil
	}
	start, end := 1, max(1, len(st.lines))
	winStart, winEnd := scopeWindow(st.diff.Hunks, start, end)
	if len(st.lines) == 0 {
		winStart, winEnd = 1, 1
	}
	return &scopeCandidate{
		Path:        st.diff.Path,
		Symbol:      path.Base(st.diff.Path),
		Risk:        2,
		StartLine:   start,
		EndLine:     end,
		WindowStart: winStart,
		WindowEnd:   winEnd,
		FullBody:    "",
		WindowBody:  renderMarkedRange(st.lines, st.diff.Hunks, winStart, winEnd),
		WindowForm:  formHunkWindow,
	}
}
