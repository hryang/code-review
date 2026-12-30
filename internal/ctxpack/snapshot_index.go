package ctxpack

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/hryang/code-review/internal/diffpack"
)

const indexedCallerFileFunc = "<file>"

// indexedCallerMatch is one precomputed non-declaration identifier match range
// inside a snapshot Go file. Building matches once per file keeps caller-site
// lookup linear across all changed symbols and shard compiles.
type indexedCallerMatch struct {
	funcName  string
	start     int
	end       int
	parentTag byte // 's' selector Sel, 'k' key-value key, 0 otherwise
}

type indexedSnapshotFile struct {
	path       string
	data       []byte
	lines      []string
	imports    map[string]bool
	parseOK    bool
	matches    map[string][]indexedCallerMatch
	readFailed bool
}

type snapshotIndex struct {
	src        fs.FS
	loaded     bool
	goFiles    []string
	modulePath string
	files      map[string]*indexedSnapshotFile

	filesRead    int
	bytesRead    int
	filesParsed  int
	symbolScans  int
	filesMatched int
	cacheHits    int

	callerCache map[string][]callerSite
}

func newSnapshotIndex(src fs.FS) *snapshotIndex {
	return &snapshotIndex{
		src:         src,
		files:       make(map[string]*indexedSnapshotFile),
		callerCache: make(map[string][]callerSite),
	}
}

func (idx *snapshotIndex) ensureLoaded() {
	if idx == nil || idx.loaded {
		return
	}
	idx.loaded = true
	if idx.src == nil {
		return
	}
	idx.goFiles, idx.modulePath = listSnapshotGoFiles(idx.src)
	idx.files = make(map[string]*indexedSnapshotFile, len(idx.goFiles))
}

func (idx *snapshotIndex) loadFile(filePath string) *indexedSnapshotFile {
	if file, ok := idx.files[filePath]; ok {
		return file
	}
	file := &indexedSnapshotFile{path: filePath}
	idx.files[filePath] = file
	data, err := readSnapshotFile(idx.src, filePath)
	idx.filesRead++
	if err != nil {
		file.readFailed = true
		return file
	}
	idx.bytesRead += len(data)
	file.data = data
	file.lines = splitSourceLines(string(data))
	idx.filesParsed++
	info, parseErr := parseSnapshotGoFile(filePath, data)
	if parseErr != nil {
		return file
	}
	file.parseOK = true
	file.imports = snapshotImports(info.File)
	file.matches = buildIndexedCallerMatches(info)
	return file
}

func parseSnapshotGoFile(filePath string, data []byte) (*goFileInfo, error) {
	fset := token.NewFileSet()
	astFile, err := parser.ParseFile(fset, filePath, data, parser.ParseComments)
	if err != nil {
		return nil, err
	}
	return &goFileInfo{Path: filePath, Src: data, Fset: fset, File: astFile}, nil
}

func snapshotImports(file *ast.File) map[string]bool {
	out := make(map[string]bool)
	if file == nil {
		return out
	}
	for _, imp := range file.Imports {
		val, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			continue
		}
		out[val] = true
	}
	return out
}

func snapshotFileImportsDefDir(file *indexedSnapshotFile, defDir, modulePath string) bool {
	if file == nil || !file.parseOK {
		return false
	}
	for imp := range file.imports {
		if importMatchesDefDir(imp, defDir, modulePath) {
			return true
		}
	}
	return false
}

func buildIndexedCallerMatches(info *goFileInfo) map[string][]indexedCallerMatch {
	out := make(map[string][]indexedCallerMatch)
	if info == nil || info.File == nil {
		return out
	}
	declPositions := collectDeclarationPositions(info.File)
	var stack []ast.Node
	ast.Inspect(info.File, func(n ast.Node) bool {
		if n == nil {
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
			return true
		}
		stack = append(stack, n)
		ident, ok := n.(*ast.Ident)
		if !ok {
			return true
		}
		if declPositions[ident.Pos()] {
			return true
		}
		parentTag := byte(0)
		if len(stack) >= 2 {
			switch p := stack[len(stack)-2].(type) {
			case *ast.SelectorExpr:
				if p.Sel == ident {
					parentTag = 's'
				}
			case *ast.KeyValueExpr:
				if p.Key == ident {
					parentTag = 'k'
				}
			}
		}
		match := indexedCallerMatch{
			funcName:  indexedCallerFileFunc,
			start:     1,
			end:       1,
			parentTag: parentTag,
		}
		match.funcName, match.start, match.end = callerMatchRange(info.Fset, stack)
		out[ident.Name] = append(out[ident.Name], match)
		return true
	})
	return out
}

func callerMatchRange(fset *token.FileSet, stack []ast.Node) (funcName string, start, end int) {
	ident, _ := stack[len(stack)-1].(*ast.Ident)
	line := fset.Position(ident.Pos()).Line
	start, end = max(1, line-8), line+8
	funcName = indexedCallerFileFunc
	funcStart, funcEnd := 0, 0
	compoundStart, compoundEnd := 0, 0
	for _, ancestor := range slices.Backward(stack) {
		switch node := ancestor.(type) {
		case *ast.FuncDecl:
			funcName = astFuncSymbol(node)
			funcStart = fset.Position(node.Pos()).Line
			funcEnd = fset.Position(node.End()).Line
		case *ast.FuncLit:
			if funcName == indexedCallerFileFunc {
				funcName = "<closure>"
			}
			if funcStart == 0 {
				funcStart = fset.Position(node.Pos()).Line
				funcEnd = fset.Position(node.End()).Line
			}
		case *ast.IfStmt, *ast.ForStmt, *ast.RangeStmt, *ast.SwitchStmt, *ast.TypeSwitchStmt, *ast.SelectStmt, *ast.CaseClause, *ast.CommClause:
			if compoundStart == 0 {
				compoundStart = fset.Position(node.Pos()).Line
				compoundEnd = fset.Position(node.End()).Line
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
	return funcName, start, end
}

func (idx *snapshotIndex) findCallerSites(ch *contractChange, states map[string]*sourceFileState) []callerSite {
	if idx == nil || ch == nil || strings.TrimSpace(ch.SearchName) == "" {
		return nil
	}
	idx.ensureLoaded()
	if len(idx.goFiles) == 0 {
		return nil
	}
	cacheKey := ch.DefDir + "\x00" + ch.SearchName + "\x00" + strconv.FormatBool(ch.IsMethod) + "\x00" + strconv.FormatBool(ch.IsField)
	base, cached := idx.callerCache[cacheKey]
	if cached {
		idx.cacheHits++
	} else {
		idx.symbolScans++
		base = idx.collectCallerSites(ch)
		idx.callerCache[cacheKey] = base
	}
	if len(base) == 0 {
		return nil
	}
	sites := make([]callerSite, len(base))
	copy(sites, base)
	for i := range sites {
		_, sites[i].InShard = states[sites[i].Path]
	}
	sortCallerSites(sites)
	return sites
}

func (idx *snapshotIndex) collectCallerSites(ch *contractChange) []callerSite {
	var sites []callerSite
	for _, filePath := range idx.goFiles {
		fileDir := path.Dir(filePath)
		file := idx.loadFile(filePath)
		if !isSamePackageDir(fileDir, ch.DefDir) && !snapshotFileImportsDefDir(file, ch.DefDir, idx.modulePath) {
			continue
		}
		if file == nil || !file.parseOK {
			continue
		}
		matches := file.matches[ch.SearchName]
		if len(matches) == 0 {
			continue
		}
		idx.filesMatched++
		type functionSlice struct {
			funcName string
			start    int
			end      int
		}
		byFunc := make(map[string]*functionSlice)
		for i := range matches {
			match := matches[i]
			if (ch.IsField || ch.IsMethod) && match.parentTag != 's' && match.parentTag != 'k' {
				continue
			}
			if existing, ok := byFunc[match.funcName]; ok {
				existing.start = min(existing.start, match.start)
				existing.end = max(existing.end, match.end)
				continue
			}
			byFunc[match.funcName] = &functionSlice{funcName: match.funcName, start: match.start, end: match.end}
		}
		if len(byFunc) == 0 {
			continue
		}
		for _, fsSlice := range byFunc {
			sites = append(sites, callerSite{
				Path:      filePath,
				PkgDir:    fileDir,
				Function:  fsSlice.funcName,
				StartLine: fsSlice.start,
				EndLine:   fsSlice.end,
				Body:      renderCallerSlice(file.lines, fsSlice.start, fsSlice.end),
				IsTest:    diffpack.IsTestCodePath(filePath),
				Dist:      packageDirDistance(fileDir, ch.DefDir),
				InShard:   false,
			})
		}
	}
	return sites
}

func sortCallerSites(sites []callerSite) {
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
}
