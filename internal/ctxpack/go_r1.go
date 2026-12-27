package ctxpack

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/hryang/code-review/internal/diffpack"
)

var (
	deletedDeclLinePattern = regexp.MustCompile(`^func\s+(?:\(([^)]*)\)\s*)?([A-Z]\w*)(?:\[[^\]]*\])?\s*\(|^type\s+([A-Z]\w*)\b|^var\s+([A-Z]\w*)\b|^const\s+([A-Z]\w*)\b`)
	structFieldLinePattern = regexp.MustCompile(`^\s*([A-Z]\w*)\s+`)
	typeDeclNamePattern    = regexp.MustCompile(`^([A-Z]\w*)\b`)
	valueDeclNamePattern   = regexp.MustCompile(`^([A-Z]\w*)\b`)
)

type contractChange struct {
	Path       string
	DefDir     string
	Symbol     string
	SearchName string
	ChangeKind string
	IsMethod   bool
	Contract   bool
	IsField    bool
	Risk       int
	Sites      []callerSite
}

type callerSite struct {
	Path      string
	PkgDir    string
	Function  string
	StartLine int
	EndLine   int
	Body      string
	InShard   bool
	IsTest    bool
	Dist      int
}

func analyzeContractChanges(states []*sourceFileState, src fs.FS) []*contractChange {
	changes := collectContractChangeMap(states)
	filePaths, modulePath := listSnapshotGoFiles(src)
	allStates := statesByPath(states)
	out := attachCallerSites(src, filePaths, modulePath, changes, allStates)
	slices.SortFunc(out, compareContractChange)
	return out
}

func collectContractChangeMap(states []*sourceFileState) map[string]*contractChange {
	changes := make(map[string]*contractChange)
	for _, st := range states {
		if st == nil || st.readFailed {
			continue
		}
		if st.diff.Status == "D" {
			for _, ch := range deletedFileContractChanges(st) {
				addContractChange(changes, ch)
			}
			continue
		}
		if st.diff.Status == "A" || st.goInfo == nil || st.generated {
			continue
		}
		for _, ch := range modifiedFileContractChanges(st) {
			addContractChange(changes, ch)
		}
	}
	return changes
}

func addContractChange(changes map[string]*contractChange, ch *contractChange) {
	if ch == nil || ch.Symbol == "" {
		return
	}
	key := ch.Path + "::" + ch.Symbol
	existing, ok := changes[key]
	if !ok {
		changes[key] = ch
		return
	}
	if ch.Risk < existing.Risk {
		existing.Risk = ch.Risk
		existing.ChangeKind = ch.ChangeKind
		existing.Contract = existing.Contract || ch.Contract
	}
	if ch.Contract {
		existing.Contract = true
	}
}

func attachCallerSites(
	src fs.FS,
	filePaths []string,
	modulePath string,
	changes map[string]*contractChange,
	allStates map[string]*sourceFileState,
) []*contractChange {
	out := make([]*contractChange, 0, len(changes))
	for _, ch := range changes {
		ch.DefDir = path.Dir(ch.Path)
		if ch.Sites == nil {
			ch.Sites = findCallerSites(src, filePaths, modulePath, ch, allStates)
		}
		if len(ch.Sites) == 0 {
			continue
		}
		out = append(out, ch)
	}
	return out
}

func compareContractChange(a, b *contractChange) int {
	if a.Risk != b.Risk {
		return a.Risk - b.Risk
	}
	if a.Path != b.Path {
		return strings.Compare(a.Path, b.Path)
	}
	return strings.Compare(a.Symbol, b.Symbol)
}

func statesByPath(states []*sourceFileState) map[string]*sourceFileState {
	out := make(map[string]*sourceFileState, len(states))
	for _, st := range states {
		if st != nil {
			out[st.diff.Path] = st
		}
	}
	return out
}

func deletedFileContractChanges(st *sourceFileState) []*contractChange {
	if st.goInfo == nil {
		return nil
	}
	var out []*contractChange
	seen := make(map[string]bool)
	for i := range st.goInfo.Decls {
		decl := &st.goInfo.Decls[i]
		if !decl.Exported || seen[decl.Name] {
			continue
		}
		seen[decl.Name] = true
		out = append(out, &contractChange{
			Path:       st.diff.Path,
			Symbol:     declSymbol(decl),
			SearchName: decl.Name,
			ChangeKind: "deleted",
			IsMethod:   decl.Kind == declKindMethod,
			Contract:   true,
			Risk:       0,
		})
	}
	return out
}

func modifiedFileContractChanges(st *sourceFileState) []*contractChange {
	var out []*contractChange
	newExported := make(map[string]bool)
	for i := range st.goInfo.Decls {
		decl := &st.goInfo.Decls[i]
		if decl.Exported {
			newExported[decl.Name] = true
		}
	}
	for i := range st.goInfo.Decls {
		decl := &st.goInfo.Decls[i]
		if !decl.Exported {
			continue
		}
		out = append(out, declContractChanges(st, decl)...)
	}
	out = append(out, deletedContractChanges(st, newExported)...)
	return out
}

func declContractChanges(st *sourceFileState, decl *goDeclInfo) []*contractChange {
	hunks := hunksTouchingDecl(st.diff.Hunks, decl.StartLine, decl.EndLine)
	if len(hunks) == 0 {
		return nil
	}
	if decl.Kind == declKindVar || decl.Kind == declKindConst {
		return valueDeclContractChanges(st.diff.Path, decl)
	}
	if decl.Kind == declKindType && len(decl.Fields) > 0 {
		if fields := changedStructFields(hunks, decl); len(fields) > 0 {
			out := make([]*contractChange, 0, len(fields))
			for _, field := range fields {
				out = append(out, &contractChange{
					Path:       st.diff.Path,
					Symbol:     decl.Name + "." + field,
					SearchName: field,
					ChangeKind: "field",
					Contract:   true,
					IsField:    true,
					Risk:       1,
				})
			}
			return out
		}
	}
	sigChanged := hunksIntersectSignature(st, hunks, decl)
	if decl.Kind == declKindType {
		sigChanged = hunksTouchTypeHeader(hunks, decl)
		if !sigChanged {
			return nil
		}
	}
	switch {
	case sigChanged:
		return []*contractChange{newContractChange(st.diff.Path, decl, "signature", true, 1)}
	case decl.ErrorReturn && hunksChangeErrorContract(st, hunks, decl):
		return []*contractChange{newContractChange(st.diff.Path, decl, "error_contract", true, 1)}
	case decl.Kind == declKindFunc || decl.Kind == declKindMethod:
		return []*contractChange{newContractChange(st.diff.Path, decl, "body", false, 2)}
	default:
		return nil
	}
}

func valueDeclContractChanges(relPath string, decl *goDeclInfo) []*contractChange {
	names := decl.Names
	if len(names) == 0 {
		names = []string{decl.Name}
	}
	var out []*contractChange
	for _, name := range names {
		if !ast.IsExported(name) {
			continue
		}
		out = append(out, &contractChange{
			Path:       relPath,
			Symbol:     name,
			SearchName: name,
			ChangeKind: "signature",
			Contract:   true,
			Risk:       1,
		})
	}
	return out
}

func deletedContractChanges(st *sourceFileState, newExported map[string]bool) []*contractChange {
	var out []*contractChange
	for _, sym := range deletedExportedSymbols(st) {
		if newExported[sym.Name] {
			continue
		}
		out = append(out, &contractChange{
			Path:       st.diff.Path,
			Symbol:     sym.Symbol,
			SearchName: sym.Name,
			ChangeKind: "deleted",
			IsMethod:   sym.IsMethod,
			Contract:   true,
			Risk:       0,
		})
	}
	return out
}

func newContractChange(relPath string, decl *goDeclInfo, kind string, contract bool, risk int) *contractChange {
	return &contractChange{
		Path:       relPath,
		Symbol:     declSymbol(decl),
		SearchName: decl.Name,
		ChangeKind: kind,
		IsMethod:   decl.Kind == declKindMethod,
		Contract:   contract,
		Risk:       risk,
	}
}

func hunksTouchingDecl(hunks []diffHunk, start, end int) []diffHunk {
	var out []diffHunk
	for _, h := range hunks {
		for _, line := range h.Lines {
			if line.Kind == 0 {
				continue
			}
			if lineInDeclRange(line, start, end) {
				out = append(out, h)
				break
			}
		}
	}
	return out
}

func lineInDeclRange(line hunkLine, start, end int) bool {
	switch line.Kind {
	case '+':
		return line.NewLine >= start && line.NewLine <= end
	case '-':
		return line.OldLine >= start && line.OldLine <= end
	default:
		return false
	}
}

func hunksIntersectSignature(st *sourceFileState, hunks []diffHunk, decl *goDeclInfo) bool {
	singleLine := (decl.Kind == declKindFunc || decl.Kind == declKindMethod) &&
		decl.SigStartLine == decl.EndLine
	if singleLine {
		return singleLineSignatureChanged(st, hunks, decl)
	}
	for _, h := range hunks {
		for _, line := range h.Lines {
			if line.Kind == '+' && line.NewLine >= decl.SigStartLine && line.NewLine <= decl.SigEndLine {
				return true
			}
			if line.Kind == '-' && line.OldLine >= decl.SigStartLine && line.OldLine <= decl.SigEndLine {
				return true
			}
		}
	}
	return false
}

func singleLineSignatureChanged(st *sourceFileState, hunks []diffHunk, decl *goDeclInfo) bool {
	newHeader := ""
	if st != nil && decl.StartLine >= 1 && decl.StartLine <= len(st.lines) {
		newHeader = signatureHeader(st.lines[decl.StartLine-1])
	}
	sawChanged := false
	changedSig := false
	for _, h := range hunks {
		for _, line := range h.Lines {
			if !lineInDeclRange(line, decl.StartLine, decl.EndLine) {
				continue
			}
			sawChanged = true
			if (line.Kind == '-' && signatureHeader(line.Text) != newHeader) ||
				(line.Kind == '+' && signatureHeader(line.Text) != newHeader) {
				changedSig = true
			}
		}
	}
	return sawChanged && changedSig
}

func signatureHeader(text string) string {
	if idx := strings.IndexByte(text, '{'); idx >= 0 {
		text = text[:idx]
	}
	return strings.Join(strings.Fields(text), " ")
}

func hunksTouchTypeHeader(hunks []diffHunk, decl *goDeclInfo) bool {
	for _, h := range hunks {
		for _, line := range h.Lines {
			if line.Kind == 0 || !lineInDeclRange(line, decl.StartLine, decl.EndLine) {
				continue
			}
			if strings.HasPrefix(strings.TrimSpace(line.Text), "type ") {
				return true
			}
		}
	}
	return false
}

func hunksChangeErrorContract(st *sourceFileState, hunks []diffHunk, decl *goDeclInfo) bool {
	_ = st
	for _, h := range hunks {
		for _, line := range h.Lines {
			if line.Kind == 0 || !lineInDeclRange(line, decl.StartLine, decl.EndLine) {
				continue
			}
			text := line.Text
			if strings.Contains(text, "return") || strings.Contains(text, "error") || strings.Contains(text, "Error") {
				return true
			}
		}
	}
	return false
}

func changedStructFields(hunks []diffHunk, decl *goDeclInfo) []string {
	seen := make(map[string]bool)
	for _, h := range hunks {
		for _, line := range h.Lines {
			if line.Kind != '+' && line.Kind != '-' {
				continue
			}
			for _, field := range structFieldsInLine(line.Text) {
				if !ast.IsExported(field) {
					continue
				}
				if _, ok := decl.Fields[field]; ok || line.Kind == '-' {
					seen[field] = true
				}
			}
		}
	}
	fields := make([]string, 0, len(seen))
	for field := range seen {
		fields = append(fields, field)
	}
	slices.Sort(fields)
	return fields
}

func structFieldsInLine(text string) []string {
	var fields []string
	if m := structFieldLinePattern.FindStringSubmatch(text); len(m) == 2 {
		fields = append(fields, m[1])
	}
	for rest := range strings.SplitSeq(text, "{") {
		for part := range strings.SplitSeq(rest, ";") {
			part = strings.TrimSpace(part)
			if idx := strings.Index(part, "}"); idx >= 0 {
				part = part[:idx]
			}
			if m := structFieldLinePattern.FindStringSubmatch(part); len(m) == 2 && !slices.Contains(fields, m[1]) {
				fields = append(fields, m[1])
			}
		}
	}
	return fields
}

type deletedSymbol struct {
	Name     string
	Symbol   string
	IsMethod bool
}

func deletedExportedSymbols(st *sourceFileState) []deletedSymbol {
	seen := make(map[string]deletedSymbol)
	for _, h := range st.diff.Hunks {
		group := ""
		for _, line := range h.Lines {
			trimmed := strings.TrimSpace(line.Text)
			if trimmed == "" {
				continue
			}
			if line.Kind == ' ' {
				group = updateDeletedGroup(group, trimmed)
				continue
			}
			if line.Kind != '-' {
				continue
			}
			for _, sym := range parseDeletedLine(trimmed, group) {
				if sym.Name != "" {
					seen[sym.Name] = sym
				}
			}
			group = updateDeletedGroup(group, trimmed)
		}
	}
	out := make([]deletedSymbol, 0, len(seen))
	for _, sym := range seen {
		out = append(out, sym)
	}
	slices.SortFunc(out, func(a, b deletedSymbol) int { return strings.Compare(a.Name, b.Name) })
	return out
}

func updateDeletedGroup(group, trimmed string) string {
	if trimmed == ")" {
		return ""
	}
	for _, kind := range []string{"var", "const", "type"} {
		if trimmed == kind+" (" || trimmed == kind+"(" {
			return kind
		}
	}
	return group
}

func parseDeletedLine(trimmed, group string) []deletedSymbol {
	if m := deletedDeclLinePattern.FindStringSubmatch(trimmed); len(m) == 6 {
		var sym deletedSymbol
		switch {
		case m[2] != "":
			sym.Name = m[2]
			if strings.TrimSpace(m[1]) != "" {
				sym.IsMethod = true
				sym.Symbol = "(" + receiverTypeFromText(m[1]) + ")." + m[2]
			} else {
				sym.Symbol = m[2]
			}
		case m[3] != "":
			sym.Name, sym.Symbol = m[3], m[3]
		case m[4] != "":
			sym.Name, sym.Symbol = m[4], m[4]
		case m[5] != "":
			sym.Name, sym.Symbol = m[5], m[5]
		}
		if sym.Name != "" {
			return []deletedSymbol{sym}
		}
	}
	switch group {
	case "type":
		if m := typeDeclNamePattern.FindStringSubmatch(trimmed); len(m) == 2 && ast.IsExported(m[1]) {
			return []deletedSymbol{{Name: m[1], Symbol: m[1]}}
		}
	case "var", "const":
		left := trimmed
		if idx := strings.Index(left, "="); idx >= 0 {
			left = left[:idx]
		}
		var out []deletedSymbol
		for part := range strings.SplitSeq(left, ",") {
			part = strings.TrimSpace(part)
			if m := valueDeclNamePattern.FindStringSubmatch(part); len(m) == 2 && ast.IsExported(m[1]) {
				out = append(out, deletedSymbol{Name: m[1], Symbol: m[1]})
			}
		}
		return out
	}
	return nil
}

func receiverTypeFromText(raw string) string {
	fields := strings.Fields(strings.TrimSpace(raw))
	if len(fields) == 0 {
		return ""
	}
	return strings.TrimSpace(fields[len(fields)-1])
}

func listSnapshotGoFiles(src fs.FS) (goFiles []string, modulePath string) {
	if src == nil {
		return nil, ""
	}
	modulePath = readModulePath(src)
	_ = fs.WalkDir(src, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d == nil {
			return nil //nolint:nilerr // skip unreadable snapshot entries while collecting Go files
		}
		if d.IsDir() {
			return nil
		}
		if strings.HasSuffix(p, ".go") {
			goFiles = append(goFiles, p)
		}
		return nil
	})
	slices.Sort(goFiles)
	return goFiles, modulePath
}

func readModulePath(src fs.FS) string {
	data, err := fs.ReadFile(src, "go.mod")
	if err != nil {
		return ""
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "module" {
			return strings.Trim(fields[1], `"`)
		}
	}
	return ""
}

func findCallerSites(
	src fs.FS,
	goFiles []string,
	modulePath string,
	ch *contractChange,
	states map[string]*sourceFileState,
) []callerSite {
	var sites []callerSite
	for _, filePath := range goFiles {
		data, err := fs.ReadFile(src, filePath)
		if err != nil {
			continue
		}
		if !strings.Contains(string(data), ch.SearchName) {
			continue
		}
		fileDir := path.Dir(filePath)
		if !isSamePackageDir(fileDir, ch.DefDir) && !fileImportsDefDir(data, ch.DefDir, modulePath) {
			continue
		}
		sites = append(sites, collectCallerSitesInFile(filePath, fileDir, data, ch, states)...)
	}
	slices.SortFunc(sites, func(a, b callerSite) int {
		if a.InShard != b.InShard {
			if a.InShard {
				return 1
			}
			return -1
		}
		if a.IsTest != b.IsTest {
			if a.IsTest {
				return 1
			}
			return -1
		}
		if a.Dist != b.Dist {
			return a.Dist - b.Dist
		}
		if a.Path != b.Path {
			return strings.Compare(a.Path, b.Path)
		}
		if a.StartLine != b.StartLine {
			return a.StartLine - b.StartLine
		}
		return strings.Compare(a.Function, b.Function)
	})
	return sites
}

func isSamePackageDir(a, b string) bool {
	return path.Clean(a) == path.Clean(b)
}

func fileImportsDefDir(data []byte, defDir, modulePath string) bool {
	fset := token.NewFileSet()
	file, err := parserParseFile(fset, "", data)
	if err != nil {
		return false
	}
	for _, imp := range file.Imports {
		val, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			continue
		}
		if importMatchesDefDir(val, defDir, modulePath) {
			return true
		}
	}
	return false
}

func importMatchesDefDir(imp, defDir, modulePath string) bool {
	defDir = path.Clean(defDir)
	if defDir == "." {
		return modulePath != "" && imp == modulePath
	}
	if modulePath != "" && imp == modulePath+"/"+defDir {
		return true
	}
	return imp == defDir || strings.HasSuffix(imp, "/"+defDir)
}

func collectCallerSitesInFile(
	filePath, fileDir string,
	data []byte,
	ch *contractChange,
	states map[string]*sourceFileState,
) []callerSite {
	fset := token.NewFileSet()
	file, err := parserParseFile(fset, filePath, data)
	if err != nil {
		return nil
	}
	lines := splitSourceLines(string(data))
	declPositions := collectDeclarationPositions(file)
	type functionSlice struct {
		funcName string
		start    int
		end      int
	}
	byFunc := make(map[string]*functionSlice)
	visitor := &callerVisitor{
		fset:          fset,
		searchName:    ch.SearchName,
		declPositions: declPositions,
		fieldOnly:     ch.IsField,
		methodOnly:    ch.IsMethod,
	}
	ast.Walk(visitor, file)
	for _, match := range visitor.matches {
		key := match.funcName
		if existing, ok := byFunc[key]; ok {
			existing.start = min(existing.start, match.start)
			existing.end = max(existing.end, match.end)
			continue
		}
		byFunc[key] = &functionSlice{funcName: match.funcName, start: match.start, end: match.end}
	}
	if len(byFunc) == 0 {
		return nil
	}
	inShard := states[filePath] != nil
	sites := make([]callerSite, 0, len(byFunc))
	for _, fsSlice := range byFunc {
		sites = append(sites, callerSite{
			Path:      filePath,
			PkgDir:    fileDir,
			Function:  fsSlice.funcName,
			StartLine: fsSlice.start,
			EndLine:   fsSlice.end,
			Body:      renderCallerSlice(lines, fsSlice.start, fsSlice.end),
			InShard:   inShard,
			IsTest:    diffpack.IsTestCodePath(filePath),
			Dist:      packageDirDistance(fileDir, ch.DefDir),
		})
	}
	return sites
}

func parserParseFile(fset *token.FileSet, filename string, data []byte) (*ast.File, error) {
	return parser.ParseFile(fset, filename, data, parser.ParseComments)
}

func collectDeclarationPositions(file *ast.File) map[token.Pos]bool {
	positions := make(map[token.Pos]bool)
	ast.Inspect(file, func(n ast.Node) bool {
		recordDeclarationNode(n, positions)
		return true
	})
	return positions
}

func recordDeclarationNode(n ast.Node, positions map[token.Pos]bool) {
	switch node := n.(type) {
	case *ast.FuncDecl:
		if node.Name != nil {
			positions[node.Name.Pos()] = true
		}
		collectRecvDeclPositions(node.Recv, positions)
	case *ast.FuncLit:
		if node.Type != nil {
			collectFieldDeclPositions(node.Type.Params, positions)
			collectFieldDeclPositions(node.Type.Results, positions)
		}
	case *ast.TypeSpec:
		positions[node.Name.Pos()] = true
	case *ast.ValueSpec:
		for _, name := range node.Names {
			positions[name.Pos()] = true
		}
	case *ast.Field:
		for _, name := range node.Names {
			positions[name.Pos()] = true
		}
	case *ast.AssignStmt:
		recordDefineIdents(node.Tok, node.Lhs, positions)
	case *ast.RangeStmt:
		recordDefineIdents(node.Tok, []ast.Expr{node.Key, node.Value}, positions)
	case *ast.LabeledStmt:
		if node.Label != nil {
			positions[node.Label.Pos()] = true
		}
	}
}

func recordDefineIdents(tok token.Token, exprs []ast.Expr, positions map[token.Pos]bool) {
	if tok != token.DEFINE {
		return
	}
	for _, expr := range exprs {
		if ident, ok := expr.(*ast.Ident); ok {
			positions[ident.Pos()] = true
		}
	}
}

func collectRecvDeclPositions(fl *ast.FieldList, positions map[token.Pos]bool) {
	if fl == nil {
		return
	}
	for _, f := range fl.List {
		if f.Type != nil {
			collectDeclIdents(f.Type, positions)
		}
	}
}

func collectFieldDeclPositions(fl *ast.FieldList, positions map[token.Pos]bool) {
	if fl == nil {
		return
	}
	for _, f := range fl.List {
		for _, name := range f.Names {
			positions[name.Pos()] = true
		}
	}
}

func collectDeclIdents(expr ast.Expr, positions map[token.Pos]bool) {
	ast.Inspect(expr, func(n ast.Node) bool {
		if ident, ok := n.(*ast.Ident); ok {
			positions[ident.Pos()] = true
			return false
		}
		return true
	})
}

func astFuncSymbol(node *ast.FuncDecl) string {
	if node == nil || node.Name == nil {
		return ""
	}
	recv := receiverTypeName(node.Recv)
	if recv != "" {
		return "(" + recv + ")." + node.Name.Name
	}
	return node.Name.Name
}

type callerMatch struct {
	funcName string
	start    int
	end      int
}

type callerVisitor struct {
	fset          *token.FileSet
	searchName    string
	declPositions map[token.Pos]bool
	fieldOnly     bool
	methodOnly    bool
	stack         []ast.Node
	matches       []callerMatch
}

func (v *callerVisitor) Visit(n ast.Node) ast.Visitor {
	if n == nil {
		if len(v.stack) > 0 {
			v.stack = v.stack[:len(v.stack)-1]
		}
		return nil
	}
	v.stack = append(v.stack, n)
	if ident, ok := n.(*ast.Ident); ok {
		if ident.Name == v.searchName && !v.declPositions[ident.Pos()] && v.acceptIdent(ident) {
			v.recordMatch(ident)
		}
	}
	return v
}

func (v *callerVisitor) acceptIdent(ident *ast.Ident) bool {
	if !v.fieldOnly && !v.methodOnly {
		return true
	}
	if len(v.stack) < 2 {
		return false
	}
	parent := v.stack[len(v.stack)-2]
	switch p := parent.(type) {
	case *ast.SelectorExpr:
		return p.Sel == ident
	case *ast.KeyValueExpr:
		return p.Key == ident
	default:
		return false
	}
}

func (v *callerVisitor) recordMatch(ident *ast.Ident) {
	line := v.fset.Position(ident.Pos()).Line
	start, end := max(1, line-8), line+8
	funcName := "<file>"
	funcStart, funcEnd := 0, 0
	compoundStart, compoundEnd := 0, 0
	for _, ancestor := range slices.Backward(v.stack) {
		switch node := ancestor.(type) {
		case *ast.FuncDecl:
			funcName = astFuncSymbol(node)
			funcStart = v.fset.Position(node.Pos()).Line
			funcEnd = v.fset.Position(node.End()).Line
		case *ast.FuncLit:
			if funcName == "<file>" {
				funcName = "<closure>"
			}
			if funcStart == 0 {
				funcStart = v.fset.Position(node.Pos()).Line
				funcEnd = v.fset.Position(node.End()).Line
			}
		case *ast.IfStmt, *ast.ForStmt, *ast.RangeStmt, *ast.SwitchStmt, *ast.TypeSwitchStmt, *ast.SelectStmt, *ast.CaseClause, *ast.CommClause:
			if compoundStart == 0 {
				compoundStart = v.fset.Position(node.Pos()).Line
				compoundEnd = v.fset.Position(node.End()).Line
			}
		}
	}
	if compoundStart > 0 {
		start, end = compoundStart, compoundEnd
	}
	if funcStart > 0 {
		start = max(start, funcStart)
		end = min(end, funcEnd)
	}
	start = max(1, start)
	if end < start {
		end = start
	}
	v.matches = append(v.matches, callerMatch{funcName: funcName, start: start, end: end})
}

func renderCallerSlice(lines []string, start, end int) string {
	if start < 1 {
		start = 1
	}
	if end > len(lines) {
		end = len(lines)
	}
	if end < start {
		end = start
	}
	var b strings.Builder
	for n := start; n <= end; n++ {
		text := ""
		if n-1 >= 0 && n-1 < len(lines) {
			text = lines[n-1]
		}
		b.WriteString(formatLineNumber(n, 0, text))
	}
	return b.String()
}

func packageDirDistance(a, b string) int {
	if a == b || a == "." || b == "." {
		return 0
	}
	as := strings.Split(path.Clean(a), "/")
	bs := strings.Split(path.Clean(b), "/")
	common := 0
	for common < len(as) && common < len(bs) && as[common] == bs[common] {
		common++
	}
	return len(as) + len(bs) - 2*common
}
