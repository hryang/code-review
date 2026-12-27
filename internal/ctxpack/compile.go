package ctxpack

import (
	"fmt"
	"io/fs"
	"slices"
	"strconv"
	"strings"

	"github.com/hryang/code-review/internal/diffpack"
)

// Compile deterministically builds the budget-bounded Shard Context Pack for
// netDiff using src as the read-only snapshot filesystem.
func Compile(src fs.FS, netDiff string, budget int) Pack {
	return compileInternal(src, netDiff, budget, false)
}

// CompileDegraded is the single-file fallback used after shard splitting can no
// longer reduce a shard. It keeps hunk windows without requiring all floors to fit.
func CompileDegraded(src fs.FS, netDiff string, budget int) Pack {
	return compileInternal(src, netDiff, budget, true)
}

type renderedSelection struct {
	scopesFull   []bool
	callersShown []int
	includeDiff  bool
	omitScopes   bool
	diffContent  string
}

type upgradeUnit struct {
	key       string
	risk      int
	path      string
	symbol    string
	line      int
	scope     *scopeCandidate
	scopeIdx  int
	change    *contractChange
	changeIdx int
}

type compileState struct {
	files             []diffFile
	states            []*sourceFileState
	scopes            []*scopeCandidate
	generated         []generatedScopeSummary
	changes           []*contractChange
	readFailures      []*sourceFileState
	excludedLockPaths []string
	deletedPaths      []string
	excludedLocks     int
	deletedCount      int
	parseFallbacks    int
	readFallbacks     int
	diffContent       string
	budget            int
}

func compileInternal(src fs.FS, netDiff string, budget int, degrade bool) Pack {
	cs := buildCompileState(src, netDiff)
	if cs.budget = max(0, budget); cs.budget == 0 && strings.TrimSpace(cs.diffContent) != "" {
		return fallbackPack(cs, 0)
	}
	diffEff := diffpack.EffectivePromptBytes(renderDiffBlock(cs.diffContent))
	if diffEff > cs.budget {
		if !degrade && len(cs.states) > 1 {
			pack := Pack{NeedsSplit: true, Complete: false}
			pack.Usage = Usage{DiffBytes: diffEff, ParseFallbacks: cs.parseFallbacks, ReadFallbacks: cs.readFallbacks}
			return pack
		}
		return fallbackPack(cs, cs.budget)
	}
	sel := cs.initialSelection()
	if !degrade && diffpack.EffectivePromptBytes(cs.render(sel)) > cs.budget {
		pack := Pack{NeedsSplit: true, Complete: false}
		pack.Usage = cs.usage(sel, nil)
		return pack
	}
	if degrade {
		sel = cs.degradeSelection()
	} else {
		cs.allocateUpgrades(&sel)
	}
	return cs.finishPack(sel)
}

func (cs *compileState) initialSelection() renderedSelection {
	sel := renderedSelection{
		scopesFull:   make([]bool, len(cs.scopes)),
		callersShown: make([]int, len(cs.changes)),
		includeDiff:  true,
		diffContent:  cs.diffContent,
	}
	for i := range cs.changes {
		if cs.changes[i].Contract && len(cs.changes[i].Sites) > 0 {
			sel.callersShown[i] = 1
		}
	}
	return sel
}

type upgradeStep struct {
	scopeIdx  int
	changeIdx int
	risk      int
	level     int
	cost      int
	path      string
	line      int
	symbol    string
}

func (cs *compileState) allocateUpgrades(sel *renderedSelection) {
	for _, step := range cs.buildUpgradeSteps(*sel) {
		revert := applyUpgradeStep(*sel, &step)
		if diffpack.EffectivePromptBytes(cs.render(*sel)) <= cs.budget {
			continue
		}
		revert()
		return
	}
}

func (cs *compileState) buildUpgradeSteps(sel renderedSelection) []upgradeStep {
	units := cs.buildUpgradeUnits(sel)
	perUnit := make([][]upgradeStep, len(units))
	maxLevels := 0
	for i, unit := range units {
		var steps []upgradeStep
		if unit.scopeIdx >= 0 && unit.scope != nil && unit.scope.FullBody != "" && !scopeSelected(sel, unit.scopeIdx) {
			steps = append(steps, upgradeStep{
				scopeIdx:  unit.scopeIdx,
				changeIdx: -1,
				risk:      unit.risk,
				cost:      diffpack.EffectivePromptBytes(renderScopeBlock(unit.scope, true)),
				path:      unit.path,
				line:      unit.line,
				symbol:    unit.symbol,
			})
		}
		if unit.changeIdx >= 0 && unit.change != nil {
			shown := 0
			if unit.changeIdx < len(sel.callersShown) {
				shown = sel.callersShown[unit.changeIdx]
			}
			for ; shown < len(unit.change.Sites); shown++ {
				steps = append(steps, upgradeStep{
					scopeIdx:  -1,
					changeIdx: unit.changeIdx,
					risk:      unit.risk,
					cost:      diffpack.EffectivePromptBytes(unit.change.Sites[shown].Body),
					path:      unit.path,
					line:      unit.line,
					symbol:    unit.symbol,
				})
			}
		}
		perUnit[i] = steps
		maxLevels = max(maxLevels, len(steps))
	}
	out := make([]upgradeStep, 0, len(units)*maxLevels)
	for level := range maxLevels {
		for i := range perUnit {
			if level < len(perUnit[i]) {
				step := perUnit[i][level]
				step.level = level
				out = append(out, step)
			}
		}
	}
	slices.SortStableFunc(out, compareUpgradeStep)
	return out
}

func compareUpgradeStep(a, b upgradeStep) int { //nolint:gocritic // slices.SortStableFunc requires a value comparator
	if a.risk != b.risk {
		return a.risk - b.risk
	}
	if a.level != b.level {
		return a.level - b.level
	}
	if a.cost != b.cost {
		return a.cost - b.cost
	}
	if a.path != b.path {
		return strings.Compare(a.path, b.path)
	}
	if a.line != b.line {
		return a.line - b.line
	}
	return strings.Compare(a.symbol, b.symbol)
}

func applyUpgradeStep(sel renderedSelection, step *upgradeStep) func() {
	if step.scopeIdx >= 0 {
		idx := step.scopeIdx
		old := sel.scopesFull[idx]
		sel.scopesFull[idx] = true
		return func() { sel.scopesFull[idx] = old }
	}
	idx := step.changeIdx
	old := sel.callersShown[idx]
	sel.callersShown[idx] = old + 1
	return func() { sel.callersShown[idx] = old }
}

func (cs *compileState) degradeSelection() renderedSelection {
	sel := cs.initialSelection()
	for i := range sel.callersShown {
		sel.callersShown[i] = 0
	}
	if diffpack.EffectivePromptBytes(cs.render(sel)) <= cs.budget {
		return sel
	}
	sel.omitScopes = true
	if diffpack.EffectivePromptBytes(cs.render(sel)) <= cs.budget {
		return sel
	}
	sel.includeDiff = false
	sel.diffContent = ""
	return sel
}

func (cs *compileState) finishPack(sel renderedSelection) Pack {
	body := cs.render(sel)
	complete := cs.isComplete(sel)
	if complete {
		body = strings.Replace(body, `<cr_shard_context complete="false">`, `<cr_shard_context complete="true">`, 1)
	}
	pointers := cs.collectUnexpanded(sel)
	pack := Pack{
		Body:       body,
		Complete:   complete,
		Unexpanded: pointers,
	}
	pack.Usage = cs.usage(sel, pointers)
	return pack
}

func buildCompileState(src fs.FS, netDiff string) *compileState {
	cs := &compileState{files: parseDiffFiles(netDiff)}
	for i := range cs.files {
		f := &cs.files[i]
		if isLockfileFile(f) {
			cs.excludedLocks++
			cs.excludedLockPaths = append(cs.excludedLockPaths, f.Path)
			continue
		}
		st := cs.analyzeSourceFile(src, f)
		cs.states = append(cs.states, st)
	}
	var diffParts []string
	for i := range cs.states {
		st := cs.states[i]
		if st.diff.Status == "D" {
			cs.deletedCount++
			cs.deletedPaths = append(cs.deletedPaths, st.diff.Path)
			diffParts = append(diffParts, buildDeletedFileSkeleton(&st.diff))
			continue
		}
		diffParts = append(diffParts, st.diff.RawPatch)
	}
	cs.diffContent = strings.Join(diffParts, "")
	cs.changes = analyzeContractChanges(cs.states, src)
	cs.buildCandidates()
	slices.SortFunc(cs.scopes, func(a, b *scopeCandidate) int {
		if a.Path != b.Path {
			return strings.Compare(a.Path, b.Path)
		}
		if a.StartLine != b.StartLine {
			return a.StartLine - b.StartLine
		}
		return strings.Compare(a.Symbol, b.Symbol)
	})
	return cs
}

func (cs *compileState) analyzeSourceFile(src fs.FS, f *diffFile) *sourceFileState {
	st := &sourceFileState{diff: *f, isGo: strings.HasSuffix(f.Path, ".go")}
	if f.Status == "A" {
		return st
	}
	if f.Status == "D" {
		oldSrc := deletedGoSource(f)
		st.lines = splitSourceLines(oldSrc)
		if st.isGo {
			info, err := parseGoFile(f.Path, []byte(oldSrc))
			if err != nil {
				st.parseFailed = true
				cs.parseFallbacks++
			} else {
				st.goInfo = info
				st.generated = info.Generated
			}
		}
		return st
	}
	data, err := readSnapshotFile(src, f.Path)
	if err != nil {
		st.readFailed = true
		cs.readFallbacks++
		cs.readFailures = append(cs.readFailures, st)
		return st
	}
	st.lines = splitSourceLines(string(data))
	if st.isGo {
		info, err := parseGoFile(f.Path, data)
		if err != nil {
			st.parseFailed = true
			cs.parseFallbacks++
			return st
		}
		st.goInfo = info
		st.generated = info.Generated
	}
	return st
}

func readSnapshotFile(src fs.FS, relPath string) ([]byte, error) {
	if src == nil {
		return nil, fs.ErrNotExist
	}
	return fs.ReadFile(src, relPath)
}

func isLockfileFile(f *diffFile) bool {
	return diffpack.IsLockfilePath(f.Path) || f.Path == diffpack.NormalizeRepoPath("go.sum")
}

func (cs *compileState) buildCandidates() {
	for _, st := range cs.states {
		if st.readFailed {
			continue
		}
		switch {
		case st.diff.Status == "A":
			continue
		case st.diff.Status == "D":
			continue
		case st.generated:
			if st.goInfo != nil {
				cs.generated = append(cs.generated, buildGeneratedSummary(st))
			}
		case st.goInfo != nil:
			cs.scopes = append(cs.scopes, buildGoR0Candidates(st)...)
		default:
			cs.scopes = append(cs.scopes, buildFallbackWindowCandidate(st))
		}
	}
	for i := range cs.scopes {
		scope := cs.scopes[i]
		for _, ch := range cs.changes {
			if ch.Path != scope.Path {
				continue
			}
			if baseSymbol(ch.Symbol) != baseSymbol(scope.Symbol) {
				continue
			}
			if ch.Risk < scope.Risk {
				scope.Risk = ch.Risk
			}
			scope.Contract = scope.Contract || ch.Contract
			if ch.ChangeKind != "body" {
				scope.ChangeKind = ch.ChangeKind
			}
		}
	}
}

func baseSymbol(symbol string) string {
	if strings.HasPrefix(symbol, "(") {
		if _, after, ok := strings.Cut(symbol, ")."); ok {
			return after
		}
	}
	return symbol
}

func fallbackPack(cs *compileState, budget int) Pack {
	pointers := make([]Pointer, 0, 1+len(cs.excludedLockPaths)+len(cs.deletedPaths))
	pointers = append(pointers, Pointer{
		Kind:   "diff",
		Detail: "diff omitted because it exceeds budget; read snapshot_patch_path by line ranges",
		Count:  1,
	})
	for _, p := range cs.excludedLockPaths {
		pointers = append(pointers, Pointer{Kind: pointerKindFile, Path: p, Detail: "lockfile " + p + " not inlined; inspect snapshot_patch_path if needed", Count: 1})
	}
	for _, p := range cs.deletedPaths {
		pointers = append(pointers, Pointer{Kind: pointerKindFile, Path: p, Detail: "deleted file " + p + " shown as skeleton; full patch at snapshot_patch_path", Count: 1})
	}
	body := "<cr_shard_context complete=\"false\">\n<cr_diff omitted=\"budget\">\n</cr_diff>\n" + renderUnexpanded(pointers) + "</cr_shard_context>\n"
	if budget > 0 && diffpack.EffectivePromptBytes(body) > budget {
		body = "<cr_shard_context complete=\"false\">\n</cr_shard_context>\n"
	}
	usage := Usage{ParseFallbacks: cs.parseFallbacks, ReadFallbacks: cs.readFallbacks, Unexpanded: len(pointers), Folded: len(pointers)}
	return Pack{Body: body, Complete: false, Unexpanded: pointers, Usage: usage}
}

func (cs *compileState) render(sel renderedSelection) string {
	var b strings.Builder
	b.WriteString(`<cr_shard_context complete="false">` + "\n")
	if sel.includeDiff {
		b.WriteString(renderDiffBlock(sel.diffContent))
	}
	if !sel.omitScopes {
		for i, scope := range cs.scopes {
			b.WriteString(renderScopeBlock(scope, i < len(sel.scopesFull) && sel.scopesFull[i]))
		}
		for i := range cs.generated {
			b.WriteString(renderGeneratedBlock(&cs.generated[i]))
		}
	}
	for i, ch := range cs.changes {
		shown := 0
		if i < len(sel.callersShown) {
			shown = sel.callersShown[i]
		}
		if shown > 0 {
			b.WriteString(renderCallersBlock(ch, shown))
		}
	}
	pointers := cs.collectUnexpanded(sel)
	if len(pointers) > 0 {
		b.WriteString(renderUnexpanded(pointers))
	}
	b.WriteString("</cr_shard_context>\n")
	body := b.String()
	if sel.includeDiff && strings.TrimSpace(sel.diffContent) == "" {
		body = strings.Replace(body, "<cr_diff>\n</cr_diff>\n", "", 1)
	}
	return body
}

func renderDiffBlock(diffContent string) string {
	if diffContent == "" {
		return ""
	}
	var b strings.Builder
	b.WriteString("<cr_diff>\n")
	b.WriteString(diffContent)
	if !strings.HasSuffix(diffContent, "\n") {
		b.WriteByte('\n')
	}
	b.WriteString("</cr_diff>\n")
	return b.String()
}

func renderScopeBlock(scope *scopeCandidate, full bool) string {
	if full && scope.FullBody != "" {
		return fmt.Sprintf("<cr_scope path=%q symbol=%q lines=\"%d-%d\" form=\"full\">\n%s</cr_scope>\n",
			scope.Path, scope.Symbol, scope.StartLine, scope.EndLine, scope.FullBody)
	}
	form := scope.WindowForm
	if form == "" {
		form = formHunkWindow
	}
	var b strings.Builder
	fmt.Fprintf(&b, "<cr_scope path=%q symbol=%q lines=\"%d-%d\" full_lines=\"%d-%d\" form=%q>\n",
		scope.Path, scope.Symbol, scope.WindowStart, scope.WindowEnd, scope.StartLine, scope.EndLine, form)
	if scope.WindowBody != "" {
		b.WriteString(scope.WindowBody)
	}
	b.WriteString("</cr_scope>\n")
	return b.String()
}

func renderGeneratedBlock(summary *generatedScopeSummary) string {
	var b strings.Builder
	fmt.Fprintf(&b, "<cr_scope path=%q symbol=%q lines=\"%d-%d\" form=\"signature\">\n",
		summary.Path, summary.Symbol, summary.StartLine, summary.EndLine)
	b.WriteString(summary.Body)
	b.WriteString("</cr_scope>\n")
	return b.String()
}

func renderCallersBlock(ch *contractChange, shown int) string {
	if shown <= 0 {
		return ""
	}
	if shown > len(ch.Sites) {
		shown = len(ch.Sites)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "<cr_callers symbol=%q change=%q total_sites=\"%d\" shown=\"%d\">\n",
		ch.Symbol, ch.ChangeKind, len(ch.Sites), shown)
	for i := range shown {
		site := &ch.Sites[i]
		fmt.Fprintf(&b, "<site path=%q lines=\"%d-%d\" in=%q>\n%s</site>\n",
			site.Path, site.StartLine, site.EndLine, site.Function, site.Body)
	}
	b.WriteString("</cr_callers>\n")
	return b.String()
}

func renderUnexpanded(pointers []Pointer) string {
	var b strings.Builder
	b.WriteString("<cr_unexpanded>\n")
	for _, p := range pointers {
		detail := p.Detail
		if detail == "" {
			detail = p.Kind + " " + p.Path + " " + p.Symbol
		}
		fmt.Fprintf(&b, "- %s\n", detail)
	}
	b.WriteString("</cr_unexpanded>\n")
	return b.String()
}

func (cs *compileState) collectUnexpanded(sel renderedSelection) []Pointer {
	var pointers []Pointer
	if !sel.includeDiff && strings.TrimSpace(cs.diffContent) != "" {
		pointers = append(pointers, Pointer{
			Kind:   "diff",
			Detail: "diff omitted because it exceeds budget; read snapshot_patch_path by line ranges",
			Count:  1,
		})
	}
	for _, p := range cs.excludedLockPaths {
		pointers = append(pointers, Pointer{Kind: pointerKindFile, Path: p, Detail: "lockfile " + p + " not inlined; inspect snapshot_patch_path if needed", Count: 1})
	}
	for _, p := range cs.deletedPaths {
		pointers = append(pointers, Pointer{Kind: pointerKindFile, Path: p, Detail: "deleted file " + p + " shown as skeleton; full patch at snapshot_patch_path", Count: 1})
	}
	for i, scope := range cs.scopes {
		if i < len(sel.scopesFull) && sel.scopesFull[i] && scope.FullBody != "" {
			continue
		}
		detail := fmt.Sprintf("scope %s:%s shown as hunk ±40 lines; full range %d-%d", scope.Path, scope.Symbol, scope.StartLine, scope.EndLine)
		pointers = append(pointers, Pointer{
			Kind:   "scope",
			Path:   scope.Path,
			Symbol: scope.Symbol,
			Detail: detail,
			Count:  1,
		})
	}
	for i, ch := range cs.changes {
		shown := 0
		if i < len(sel.callersShown) {
			shown = sel.callersShown[i]
		}
		if shown < len(ch.Sites) {
			remaining := ch.Sites[shown:]
			summary := packagePointerForSites(ch.Symbol, remaining)
			pointers = append(pointers, Pointer{
				Kind:   "callers",
				Path:   ch.Path,
				Symbol: ch.Symbol,
				Detail: summary,
				Count:  len(remaining),
			})
		}
		if ch.IsMethod && len(ch.Sites) > 0 {
			pointers = append(pointers, Pointer{
				Kind:   "callers",
				Path:   ch.Path,
				Symbol: ch.Symbol,
				Detail: "callers of " + ch.Symbol + ": polymorphic: implementations not exhaustively resolved",
				Count:  1,
			})
		}
	}
	for _, st := range cs.readFailures {
		pointers = append(pointers, Pointer{
			Kind:   "file",
			Path:   st.diff.Path,
			Detail: fmt.Sprintf("file %s read failed; inspect snapshot_patch_path by line range", st.diff.Path),
			Count:  1,
		})
	}
	slices.SortFunc(pointers, func(a, b Pointer) int {
		if a.Kind != b.Kind {
			return strings.Compare(a.Kind, b.Kind)
		}
		if a.Path != b.Path {
			return strings.Compare(a.Path, b.Path)
		}
		if a.Symbol != b.Symbol {
			return strings.Compare(a.Symbol, b.Symbol)
		}
		return strings.Compare(a.Detail, b.Detail)
	})
	return pointers
}

func packagePointerForSites(symbol string, sites []callerSite) string {
	if len(sites) == 0 {
		return ""
	}
	counts := make(map[string]int)
	for _, site := range sites {
		counts[site.PkgDir]++
	}
	dirs := make([]string, 0, len(counts))
	for dir := range counts {
		dirs = append(dirs, dir)
	}
	slices.Sort(dirs)
	parts := make([]string, 0, len(dirs))
	for _, dir := range dirs {
		parts = append(parts, dir+": "+strconv.Itoa(counts[dir])+" sites")
	}
	return "callers of " + symbol + ": " + strconv.Itoa(len(sites)) + " sites not expanded; by package: " + strings.Join(parts, ", ")
}

func (cs *compileState) buildUpgradeUnits(sel renderedSelection) []*upgradeUnit {
	byKey := make(map[string]*upgradeUnit)
	for i := range cs.scopes {
		cs.addScopeUpgrade(byKey, sel, i)
	}
	for i := range cs.changes {
		cs.addChangeUpgrade(byKey, sel, i)
	}
	return sortedUpgradeUnits(byKey)
}

func (cs *compileState) addScopeUpgrade(byKey map[string]*upgradeUnit, sel renderedSelection, idx int) {
	scope := cs.scopes[idx]
	if scope.FullBody == "" || scopeSelected(sel, idx) {
		return
	}
	mergeUpgradeUnit(byKey, scope, idx, nil, -1)
}

func (cs *compileState) addChangeUpgrade(byKey map[string]*upgradeUnit, sel renderedSelection, idx int) {
	ch := cs.changes[idx]
	shown := 0
	if idx < len(sel.callersShown) {
		shown = sel.callersShown[idx]
	}
	if shown < len(ch.Sites) {
		mergeUpgradeUnit(byKey, nil, -1, ch, idx)
	}
}

func mergeUpgradeUnit(byKey map[string]*upgradeUnit, scope *scopeCandidate, scopeIdx int, change *contractChange, changeIdx int) {
	symbol := ""
	path := ""
	risk := 2
	line := 1
	if scope != nil {
		symbol = baseSymbol(scope.Symbol)
		path = scope.Path
		risk = scope.Risk
		line = scope.StartLine
	}
	if change != nil {
		if symbol == "" {
			symbol = baseSymbol(change.Symbol)
		}
		if path == "" {
			path = change.Path
		}
		risk = min(risk, change.Risk)
	}
	key := path + "::" + symbol
	unit := byKey[key]
	if unit == nil {
		unit = &upgradeUnit{key: key, risk: risk, path: path, symbol: symbol, line: line}
		byKey[key] = unit
	}
	if scope != nil && scopeIdx >= 0 && unit.scope == nil {
		unit.scope = scope
		unit.scopeIdx = scopeIdx
		unit.line = min(unit.line, scope.StartLine)
	}
	if changeIdx >= 0 && unit.change == nil {
		unit.change = change
		unit.changeIdx = changeIdx
	}
}

func sortedUpgradeUnits(byKey map[string]*upgradeUnit) []*upgradeUnit {
	units := make([]*upgradeUnit, 0, len(byKey))
	for _, unit := range byKey {
		units = append(units, unit)
	}
	slices.SortFunc(units, func(a, b *upgradeUnit) int {
		if a.risk != b.risk {
			return a.risk - b.risk
		}
		if a.path != b.path {
			return strings.Compare(a.path, b.path)
		}
		if a.line != b.line {
			return a.line - b.line
		}
		return strings.Compare(a.symbol, b.symbol)
	})
	return units
}

func scopeSelected(sel renderedSelection, idx int) bool {
	return idx >= 0 && idx < len(sel.scopesFull) && sel.scopesFull[idx]
}

func (cs *compileState) isComplete(sel renderedSelection) bool {
	if !sel.includeDiff || cs.excludedLocks > 0 || cs.deletedCount > 0 {
		return false
	}
	if cs.parseFallbacks > 0 || cs.readFallbacks > 0 {
		return false
	}
	for i := range cs.scopes {
		if cs.scopes[i].FullBody == "" || !scopeSelected(sel, i) {
			return false
		}
	}
	for i, ch := range cs.changes {
		if i >= len(sel.callersShown) || sel.callersShown[i] < len(ch.Sites) {
			return false
		}
		if ch.IsMethod {
			return false
		}
	}
	return true
}

func (cs *compileState) usage(sel renderedSelection, pointers []Pointer) Usage {
	usage := Usage{
		ParseFallbacks: cs.parseFallbacks,
		ReadFallbacks:  cs.readFallbacks,
	}
	if sel.includeDiff {
		usage.DiffBytes = diffpack.EffectivePromptBytes(renderDiffBlock(sel.diffContent))
	}
	for i, scope := range cs.scopes {
		if scopeSelected(sel, i) && scope.FullBody != "" {
			usage.R0Bytes += diffpack.EffectivePromptBytes(renderScopeBlock(scope, true))
		} else {
			usage.R0Bytes += diffpack.EffectivePromptBytes(renderScopeBlock(scope, false))
		}
	}
	for i := range cs.generated {
		usage.R0Bytes += diffpack.EffectivePromptBytes(renderGeneratedBlock(&cs.generated[i]))
	}
	for i, ch := range cs.changes {
		shown := 0
		if i < len(sel.callersShown) {
			shown = sel.callersShown[i]
		}
		if shown > 0 {
			usage.R1Bytes += diffpack.EffectivePromptBytes(renderCallersBlock(ch, shown))
		}
	}
	if pointers == nil {
		pointers = cs.collectUnexpanded(sel)
	}
	usage.Unexpanded = len(pointers)
	for i := range pointers {
		usage.Folded += max(1, pointers[i].Count)
	}
	return usage
}
