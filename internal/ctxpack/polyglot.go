package ctxpack

import (
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"strings"

	"github.com/hryang/code-review/internal/diffpack"
)

const (
	polyglotMaxScopeLines = 160
	polyglotFallbackPad   = 25
	extRB                 = ".rb"
	extSQL                = ".sql"
)

var (
	polyglotExts = map[string]bool{
		".rs":    true,
		".py":    true,
		".ts":    true,
		".tsx":   true,
		".js":    true,
		".jsx":   true,
		".java":  true,
		".kt":    true,
		".c":     true,
		".cc":    true,
		".cpp":   true,
		".h":     true,
		".hpp":   true,
		".cs":    true,
		".php":   true,
		extRB:    true,
		extSQL:   true,
		".proto": true,
	}

	rustDeclRE   = regexp.MustCompile(`^\s*(?:pub(?:\([^)]*\))?\s+)?(?:async\s+|unsafe\s+|const\s+)?(?:fn|impl|struct|enum|trait)\s+([A-Za-z_][A-Za-z0-9_]*)`)
	pythonDeclRE = regexp.MustCompile(`^(\s*)(?:async\s+)?(?:def|class)\s+([A-Za-z_][A-Za-z0-9_]*)`)
	jsTSDeclRE   = regexp.MustCompile(`^\s*(?:export\s+(?:default\s+)?)?(?:async\s+)?(?:function\*?\s+|class\s+|interface\s+|type\s+)([A-Za-z_$][A-Za-z0-9_$]*)`)
	jsMethodRE   = regexp.MustCompile(`^\s*(?:public\s+|private\s+|protected\s+|static\s+|async\s+|readonly\s+)*([A-Za-z_$][A-Za-z0-9_$]*)\s*\([^)]*\)\s*(?::\s*[^{]+)?\{`)
	cLikeDeclRE  = regexp.MustCompile(`^\s*(?:[A-Za-z_][\w:<>,\s*&\[\]]*\s+)?(?:[A-Za-z_][\w:<>,]*::)*([A-Za-z_][A-Za-z0-9_]*)\s*\([^;]*\)\s*(?:const\s*)?(?:noexcept\s*)?(?:override\s*)?(?:throws\s+[^{]+)?\{`)
	sqlDeclRE    = regexp.MustCompile(`(?i)^\s*CREATE\s+(?:OR\s+REPLACE\s+)?(?:TEMP(?:ORARY)?\s+)?(?:TABLE|VIEW|FUNCTION|PROCEDURE|TRIGGER|INDEX)\s+(?:IF\s+NOT\s+EXISTS\s+)?([A-Za-z_][A-Za-z0-9_."']*)`)
	protoDeclRE  = regexp.MustCompile(`^\s*(?:message|service|rpc|enum)\s+([A-Za-z_][A-Za-z0-9_]*)`)
	rubyDeclRE   = regexp.MustCompile(`^\s*(?:def|class|module)\s+([A-Za-z_][A-Za-z0-9_.:!?]*)`)
	phpDeclRE    = regexp.MustCompile(`^\s*(?:(?:public|private|protected|static|abstract|final)\s+)*(?:function|class|interface|trait)\s+([A-Za-z_][A-Za-z0-9_]*)`)
	javaClassRE  = regexp.MustCompile(`^\s*(?:(?:public|private|protected|static|final|abstract|sealed|data|open)\s+)*(?:class|interface|record|enum|fun)\s+([A-Za-z_][A-Za-z0-9_]*)`)
)

// PolyglotScope represents a lexically extracted enclosing scope in a non-Go file.
type PolyglotScope struct {
	Symbol    string
	StartLine int
	EndLine   int
	Bounded   bool
}

// IsPolyglotSource reports whether relPath has an extension supported by the
// pure-Go lexical scope extractor.
func IsPolyglotSource(relPath string) bool {
	return polyglotExts[strings.ToLower(path.Ext(relPath))]
}

// FindPolyglotEnclosingScope locates the enclosing function, method, class, or
// top-level block containing [hunkStart, hunkEnd] (1-based). If the scope is
// larger than polyglotMaxScopeLines or braces are unbalanced, it returns a
// bounded ±polyglotFallbackPad window with Bounded=false.
func FindPolyglotEnclosingScope(ext string, lines []string, hunkStart, hunkEnd int) PolyglotScope {
	if len(lines) == 0 {
		return PolyglotScope{StartLine: 1, EndLine: 1, Bounded: false}
	}
	hs := max(1, min(hunkStart, len(lines)))
	he := max(hs, min(hunkEnd, len(lines)))
	normExt := strings.ToLower(ext)

	if normExt == ".py" {
		if scope, ok := findPythonScope(lines, hs, he); ok {
			return scope
		}
		return fallbackPolyglotScope(lines, hs, he)
	}
	if scope, ok := findBraceOrBlockScope(normExt, lines, hs, he); ok {
		return scope
	}
	return fallbackPolyglotScope(lines, hs, he)
}

func fallbackPolyglotScope(lines []string, hs, he int) PolyglotScope {
	return PolyglotScope{
		StartLine: max(1, hs-polyglotFallbackPad),
		EndLine:   min(len(lines), he+polyglotFallbackPad),
		Bounded:   false,
	}
}

func findPythonScope(lines []string, hs, he int) (PolyglotScope, bool) {
	headerIdx := -1
	symbol := ""
	baseIndent := 0
	for i := hs - 1; i >= 0; i-- {
		m := pythonDeclRE.FindStringSubmatch(lines[i])
		if len(m) != 3 {
			continue
		}
		indent := leadingIndentWidth(m[1])
		endLine := scanPythonBlockEnd(lines, i, indent)
		if endLine < he {
			continue
		}
		headerIdx = i
		symbol = m[2]
		baseIndent = indent
		break
	}
	if headerIdx < 0 {
		return PolyglotScope{}, false
	}
	endLine := scanPythonBlockEnd(lines, headerIdx, baseIndent)
	if endLine-headerIdx+1 > polyglotMaxScopeLines {
		return PolyglotScope{
			Symbol:    symbol,
			StartLine: max(headerIdx+1, hs-polyglotFallbackPad),
			EndLine:   min(endLine, he+polyglotFallbackPad),
			Bounded:   false,
		}, true
	}
	return PolyglotScope{
		Symbol:    symbol,
		StartLine: headerIdx + 1,
		EndLine:   endLine,
		Bounded:   true,
	}, true
}

func leadingIndentWidth(ws string) int {
	width := 0
	for i := range len(ws) {
		if ws[i] == '\t' {
			width += 4
		} else {
			width++
		}
	}
	return width
}

func scanPythonBlockEnd(lines []string, headerIdx, baseIndent int) int {
	end := headerIdx + 1
	for i := headerIdx + 1; i < len(lines); i++ {
		trimmed := strings.TrimSpace(lines[i])
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		indent := leadingIndentWidth(lines[i][:len(lines[i])-len(strings.TrimLeft(lines[i], " \t"))])
		if indent <= baseIndent {
			break
		}
		end = i + 1
	}
	return end
}

func findBraceOrBlockScope(ext string, lines []string, hs, he int) (PolyglotScope, bool) {
	for i := hs - 1; i >= 0; i-- {
		symbol, ok := matchPolyglotHeader(ext, lines[i])
		if !ok {
			continue
		}
		endIdx, closed := scanBlockEnd(ext, lines, i)
		if !closed || endIdx+1 < he {
			continue
		}
		span := endIdx - i + 1
		if span > polyglotMaxScopeLines {
			return PolyglotScope{
				Symbol:    symbol,
				StartLine: max(i+1, hs-polyglotFallbackPad),
				EndLine:   min(endIdx+1, he+polyglotFallbackPad),
				Bounded:   false,
			}, true
		}
		return PolyglotScope{
			Symbol:    symbol,
			StartLine: i + 1,
			EndLine:   endIdx + 1,
			Bounded:   true,
		}, true
	}
	return PolyglotScope{}, false
}

func matchPolyglotHeader(ext, line string) (string, bool) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || strings.HasPrefix(trimmed, "//") || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, "*") {
		return "", false
	}
	reList := regexesForExt(ext)
	for _, re := range reList {
		m := re.FindStringSubmatch(line)
		if len(m) >= 2 && m[1] != "" && !isControlKeyword(m[1]) {
			return m[1], true
		}
	}
	return "", false
}

func regexesForExt(ext string) []*regexp.Regexp {
	switch ext {
	case ".rs":
		return []*regexp.Regexp{rustDeclRE}
	case ".ts", ".tsx", ".js", ".jsx":
		return []*regexp.Regexp{jsTSDeclRE, jsMethodRE}
	case ".java", ".kt", ".cs":
		return []*regexp.Regexp{javaClassRE, cLikeDeclRE}
	case ".c", ".cc", ".cpp", ".h", ".hpp":
		return []*regexp.Regexp{cLikeDeclRE}
	case extSQL:
		return []*regexp.Regexp{sqlDeclRE}
	case ".proto":
		return []*regexp.Regexp{protoDeclRE}
	case extRB:
		return []*regexp.Regexp{rubyDeclRE}
	case ".php":
		return []*regexp.Regexp{phpDeclRE}
	default:
		return nil
	}
}

func isControlKeyword(tok string) bool {
	switch tok {
	case "if", "else", "for", "while", "switch", "match", "catch", "return", "defer", "do", "try", "synchronized":
		return true
	default:
		return false
	}
}

func scanBlockEnd(ext string, lines []string, startIdx int) (endIdx int, closed bool) {
	switch ext {
	case extSQL:
		return scanSQLBlockEnd(lines, startIdx)
	case extRB:
		return scanRubyBlockEnd(lines, startIdx)
	default:
		return scanBraceBlockEnd(lines, startIdx)
	}
}

func scanSQLBlockEnd(lines []string, startIdx int) (endIdx int, closed bool) {
	for i := startIdx; i < len(lines); i++ {
		if strings.Contains(lines[i], ";") {
			return i, true
		}
	}
	return len(lines) - 1, false
}

func scanRubyBlockEnd(lines []string, startIdx int) (endIdx int, closed bool) {
	depth := 0
	for i := startIdx; i < len(lines); i++ {
		t := strings.TrimSpace(lines[i])
		if strings.HasPrefix(t, "def ") || strings.HasPrefix(t, "class ") || strings.HasPrefix(t, "module ") ||
			strings.HasPrefix(t, "if ") || strings.HasPrefix(t, "do") {
			depth++
		}
		if t == "end" || strings.HasPrefix(t, "end ") {
			depth--
			if depth <= 0 {
				return i, true
			}
		}
	}
	return len(lines) - 1, false
}

func scanBraceBlockEnd(lines []string, startIdx int) (endIdx int, closed bool) {
	depth := 0
	sawOpen := false
	for i := startIdx; i < len(lines); i++ {
		opens, closes := countBracesOutsideStrings(lines[i])
		if opens > 0 {
			sawOpen = true
		}
		depth += opens - closes
		if sawOpen && depth <= 0 {
			return i, true
		}
	}
	return len(lines) - 1, false
}

func countBracesOutsideStrings(line string) (opens, closes int) {
	var quote byte
	escaped := false
	for i := range len(line) {
		ch := line[i]
		if quote != 0 {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == quote {
				quote = 0
			}
			continue
		}
		if ch == '/' && i+1 < len(line) && line[i+1] == '/' {
			break
		}
		if ch == '"' || ch == '\'' || ch == '`' {
			quote = ch
			continue
		}
		switch ch {
		case '{':
			opens++
		case '}':
			closes++
		}
	}
	return opens, closes
}

// CompileLCUPack compiles a v2 Logical Change Unit context pack with:
//   - real polyglot enclosing-function scopes for non-Go source files;
//   - explicit readonly_reference="true" annotations on untouched R0/R1 context
//     so downstream hunters distinguish diff-introduced changes from pre-existing code.
func CompileLCUPack(src fs.FS, netDiff string, budget int) Pack {
	return NewCompiler(src).CompileLCU(netDiff, budget)
}

// CompileLCU compiles a v2 Logical Change Unit pack using this Compiler's cached
// snapshot index and read cache.
func (c *Compiler) CompileLCU(netDiff string, budget int) Pack {
	if c == nil {
		c = NewCompiler(nil)
	}
	c.stats.CompileCalls++
	cs := buildCompileStateWithCompiler(c, netDiff, budget)
	if cs.budget = max(0, budget); cs.budget == 0 && strings.TrimSpace(cs.diffContent) != "" {
		return fallbackPack(cs, 0)
	}
	cs.upgradePolyglotScopes()
	pack := finishLCUCompileState(cs)
	pack.Body = annotateReadonlyReferenceBlocks(pack.Body)
	return pack
}

func (cs *compileState) upgradePolyglotScopes() {
	var upgraded []*scopeCandidate
	for _, st := range cs.states {
		if st.readFailed || st.diff.Status == "D" || st.generated || st.isGo || !IsPolyglotSource(st.diff.Path) {
			continue
		}
		ext := strings.ToLower(path.Ext(st.diff.Path))
		seen := make(map[string]bool)
		var fileScopes []*scopeCandidate
		for _, h := range st.diff.Hunks {
			changed := affectedNewLines(h)
			hs, he := changed[0], changed[len(changed)-1]
			sc := FindPolyglotEnclosingScope(ext, st.lines, hs, he)
			if !sc.Bounded && sc.Symbol == "" {
				continue
			}
			key := fmt.Sprintf("%d:%d:%s", sc.StartLine, sc.EndLine, sc.Symbol)
			if seen[key] {
				continue
			}
			seen[key] = true
			sym := sc.Symbol
			if sym == "" {
				sym = path.Base(st.diff.Path)
			}
			cand := &scopeCandidate{
				Path:        st.diff.Path,
				Symbol:      sym,
				Risk:        2,
				StartLine:   sc.StartLine,
				EndLine:     sc.EndLine,
				WindowStart: sc.StartLine,
				WindowEnd:   sc.EndLine,
				Windows:     []scopeWindowRange{{Start: sc.StartLine, End: sc.EndLine}},
				FullBody:    renderMarkedRange(st.lines, st.diff.Hunks, sc.StartLine, sc.EndLine),
				WindowBody:  renderMarkedRange(st.lines, st.diff.Hunks, sc.StartLine, sc.EndLine),
				WindowForm:  "polyglot_scope",
			}
			fileScopes = append(fileScopes, cand)
		}
		if len(fileScopes) == 0 {
			continue
		}
		// Replace the coarse whole-file fallback scope for this path.
		filtered := cs.scopes[:0]
		for _, existing := range cs.scopes {
			if existing.Path != st.diff.Path {
				filtered = append(filtered, existing)
			}
		}
		cs.scopes = filtered
		upgraded = append(upgraded, fileScopes...)
	}
	cs.scopes = append(cs.scopes, upgraded...)
}

func finishLCUCompileState(cs *compileState) Pack {
	diffEff := diffpack.EffectivePromptBytes(renderDiffBlock(cs.diffContent))
	if diffEff > cs.budget {
		if len(cs.states) > 1 {
			return Pack{
				NeedsSplit: true,
				Complete:   false,
				Usage:      Usage{DiffBytes: diffEff, ParseFallbacks: cs.parseFallbacks, ReadFallbacks: cs.readFallbacks},
			}
		}
		return fallbackPack(cs, cs.budget)
	}
	sel := cs.initialSelection()
	if diffpack.EffectivePromptBytes(cs.render(sel)) > cs.budget {
		if len(cs.states) > 1 {
			return Pack{
				NeedsSplit: true,
				Complete:   false,
				Usage:      cs.usage(sel, nil),
			}
		}
		degraded := cs.finishPack(cs.degradeSelection())
		degraded.NeedsSplit = true
		return degraded
	}
	cs.allocateUpgrades(&sel)
	return cs.finishPack(sel)
}

func annotateReadonlyReferenceBlocks(body string) string {
	body = strings.ReplaceAll(body, `<cr_scope `, `<cr_scope readonly_reference="true" `)
	body = strings.ReplaceAll(body, `<cr_callers `, `<cr_callers readonly_reference="true" `)
	return body
}
