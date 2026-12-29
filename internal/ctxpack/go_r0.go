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
	if len(lines) > 0 {
		return lines
	}
	for _, line := range h.Lines {
		if line.Kind == ' ' && line.NewLine > 0 {
			lines = append(lines, line.NewLine)
		}
	}
	if len(lines) == 0 {
		lines = append(lines, max(1, h.NewStart))
	}
	return lines
}

func makeGoScopeCandidate(st *sourceFileState, decl *goDeclInfo) *scopeCandidate {
	windows := scopeWindows(st.diff.Hunks, decl.StartLine, decl.EndLine)
	first, last := windows[0].Start, windows[len(windows)-1].End
	return &scopeCandidate{
		Path:        st.diff.Path,
		Symbol:      declSymbol(decl),
		Risk:        2,
		StartLine:   decl.StartLine,
		EndLine:     decl.EndLine,
		WindowStart: first,
		WindowEnd:   last,
		Windows:     windows,
		FullBody:    renderMarkedRange(st.lines, st.diff.Hunks, decl.StartLine, decl.EndLine),
		WindowBody:  renderWindows(st.lines, st.diff.Hunks, windows),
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

func scopeWindows(hunks []diffHunk, start, end int) []scopeWindowRange {
	var windows []scopeWindowRange
	for _, h := range hunks {
		hs, he := hunkNewRange(h)
		if he < start || hs > end {
			continue
		}
		s := max(start, hs-hunkWindowRadius)
		e := min(end, he+hunkWindowRadius)
		windows = appendMergedWindow(windows, scopeWindowRange{Start: s, End: e})
	}
	if len(windows) == 0 {
		return []scopeWindowRange{{Start: max(1, start), End: max(start, end)}}
	}
	return windows
}

func appendMergedWindow(windows []scopeWindowRange, next scopeWindowRange) []scopeWindowRange {
	if len(windows) == 0 {
		return append(windows, next)
	}
	last := &windows[len(windows)-1]
	if next.Start <= last.End+1 {
		last.End = max(last.End, next.End)
		return windows
	}
	return append(windows, next)
}

func renderWindows(lines []string, hunks []diffHunk, windows []scopeWindowRange) string {
	return renderWindowsWith(windows, func(start, end int) string {
		return renderMarkedRange(lines, hunks, start, end)
	})
}

func renderWindowsWith(windows []scopeWindowRange, render func(start, end int) string) string {
	if len(windows) == 0 {
		return ""
	}
	if len(windows) == 1 {
		return render(windows[0].Start, windows[0].End)
	}
	var b strings.Builder
	for i, w := range windows {
		if i > 0 {
			gapStart := windows[i-1].End + 1
			gapEnd := w.Start - 1
			if gapEnd >= gapStart {
				fmt.Fprintf(&b, "... (lines %d-%d omitted) ...\n", gapStart, gapEnd)
			}
		}
		b.WriteString(render(w.Start, w.End))
	}
	return b.String()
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

func buildFallbackWindowCandidates(st *sourceFileState, budget int) []*scopeCandidate {
	if st == nil {
		return nil
	}
	start, end := 1, max(1, len(st.lines))
	if len(st.lines) == 0 {
		start, end = 1, 1
	}
	windows := scopeWindows(st.diff.Hunks, start, end)
	if len(st.lines) == 0 || len(windows) == 0 {
		windows = []scopeWindowRange{{Start: start, End: end}}
	}
	candidate := &scopeCandidate{
		Path:        st.diff.Path,
		Symbol:      path.Base(st.diff.Path),
		Risk:        2,
		StartLine:   start,
		EndLine:     end,
		WindowStart: windows[0].Start,
		WindowEnd:   windows[len(windows)-1].End,
		Windows:     windows,
		WindowBody:  renderWindows(st.lines, st.diff.Hunks, windows),
		WindowForm:  formHunkWindow,
	}
	if len(st.lines) > 0 && st.category != categoryASTSource {
		fullBody := renderMarkedRange(st.lines, st.diff.Hunks, start, end)
		candidate.FullBody = fullBody
		if budget > 0 && !fitsPromptBudget(renderScopeBlock(candidate, true), budget) {
			candidate.FullBody = ""
		}
	}
	return []*scopeCandidate{candidate}
}

func buildAddedGoScopeCandidate(st *sourceFileState, budget int) *scopeCandidate {
	if st == nil {
		return nil
	}
	start, end := 1, max(1, len(st.lines))
	if len(st.lines) == 0 {
		start, end = 1, 1
	}
	symbol := path.Base(st.diff.Path)
	if st.goInfo != nil && st.goInfo.File != nil && st.goInfo.File.Name != nil {
		symbol = st.goInfo.File.Name.Name
	}
	candidate := &scopeCandidate{
		Path:        st.diff.Path,
		Symbol:      symbol,
		Risk:        2,
		StartLine:   start,
		EndLine:     end,
		WindowStart: start,
		WindowEnd:   end,
		Windows:     []scopeWindowRange{{Start: start, End: end}},
		WindowForm:  formHunkWindow,
	}
	if len(st.lines) > 0 {
		fullBody := renderMarkedRange(st.lines, st.diff.Hunks, start, end)
		candidate.WindowBody = fullBody
		candidate.FullBody = fullBody
		if budget > 0 && !fitsPromptBudget(renderScopeBlock(candidate, true), budget) {
			candidate.FullBody = ""
		}
	}
	return candidate
}
