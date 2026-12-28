package ctxpack

import (
	"fmt"
	"go/ast"
	"go/token"
	"io/fs"
	"slices"
	"strconv"
	"strings"

	"github.com/hryang/code-review/internal/diffpack"
)

// Risk priority values for changed exported symbols and fields. Lower values
// sort first in the wave-level index.
const (
	// SymbolRiskDeleted marks removed exported symbols.
	SymbolRiskDeleted = 0
	// SymbolRiskContract marks signature, error-contract, and struct-field changes.
	SymbolRiskContract = 1
	// SymbolRiskOther marks body-only, added, and other exported modifications.
	SymbolRiskOther = 2
)

// Change kind labels used by ChangedSymbol.
const (
	// SymbolChangeDeleted marks a removed exported declaration.
	SymbolChangeDeleted = "deleted"
	// SymbolChangeSignature marks a declaration signature or value declaration change.
	SymbolChangeSignature = "signature"
	// SymbolChangeErrorContract marks a body change that alters returned error semantics.
	SymbolChangeErrorContract = "error_contract"
	// SymbolChangeField marks an exported struct field change.
	SymbolChangeField = "field"
	// SymbolChangeBody marks a non-contract body or other exported declaration modification.
	SymbolChangeBody = "body"
	// SymbolChangeAdded marks an exported declaration in a newly added file.
	SymbolChangeAdded = "added"
)

// ChangedSymbol is one deterministic single-line entry in the wave-level
// changed exported symbol and field index.
type ChangedSymbol struct {
	Path      string
	Line      int
	Symbol    string
	Name      string
	Kind      string
	Receiver  string
	Change    string
	Risk      int
	Exported  bool
	Signature string
}

// SingleLine renders the entry without trailing newline.
func (s *ChangedSymbol) SingleLine() string {
	if s == nil {
		return ""
	}
	return fmt.Sprintf("%s:%d %s [%s]", s.Path, s.Line, s.Symbol, s.Change)
}

// ChangedSymbolIndex builds the deterministic wave-level index of changed
// exported Go symbols and struct fields ordered by risk priority
// (deleted > signature/error-contract/field > other), then path, line, and symbol.
func ChangedSymbolIndex(src fs.FS, netDiff string) []ChangedSymbol {
	files := parseDiffFiles(netDiff)
	out := make([]ChangedSymbol, 0)
	for i := range files {
		f := &files[i]
		if !strings.HasSuffix(f.Path, ".go") {
			continue
		}
		out = append(out, changedSymbolsForFile(src, f)...)
	}
	sortChangedSymbols(out)
	return dedupeChangedSymbols(out)
}

// RenderChangedSymbolIndex renders entries as deterministic single-line bullets.
// A positive budget caps both effective prompt bytes and raw bytes; entries are
// kept in sorted risk order and a trailing omitted count is included when it fits.
// A non-positive budget renders every entry. The returned count is omitted entries.
func RenderChangedSymbolIndex(entries []ChangedSymbol, budget int) (body string, omitted int) {
	sorted := slices.Clone(entries)
	sortChangedSymbols(sorted)
	lines := make([]string, len(sorted))
	var full strings.Builder
	for i := range sorted {
		line := "- " + sorted[i].SingleLine() + "\n"
		lines[i] = line
		full.WriteString(line)
	}
	rendered := full.String()
	if budget <= 0 || fitsPromptBudget(rendered, budget) {
		return rendered, 0
	}
	return truncateSymbolIndexLines(lines, budget)
}

func truncateSymbolIndexLines(lines []string, budget int) (body string, omitted int) {
	omitMarker := func(count int) string {
		return fmt.Sprintf("- ... (%d more changed symbols omitted)\n", count)
	}
	reserve := omitMarker(len(lines))
	reserveEff, reserveRaw := diffpack.EffectivePromptBytes(reserve), len(reserve)
	usedEff, usedRaw := 0, 0
	kept := make([]string, 0, len(lines))
	for _, line := range lines {
		eff, raw := diffpack.EffectivePromptBytes(line), len(line)
		if usedEff+eff+reserveEff > budget || usedRaw+raw+reserveRaw > budget {
			break
		}
		kept = append(kept, line)
		usedEff += eff
		usedRaw += raw
	}
	omitted = len(lines) - len(kept)
	var b strings.Builder
	for _, line := range kept {
		b.WriteString(line)
	}
	if omitted > 0 {
		marker := omitMarker(omitted)
		if usedEff+diffpack.EffectivePromptBytes(marker) <= budget && usedRaw+len(marker) <= budget {
			b.WriteString(marker)
		}
	}
	return b.String(), omitted
}

func changedSymbolsForFile(src fs.FS, f *diffFile) []ChangedSymbol {
	switch f.Status {
	case "D":
		return deletedFileChangedSymbols(f)
	case "A":
		data, err := readSnapshotFile(src, f.Path)
		if err != nil {
			return nil
		}
		info, err := parseGoFile(f.Path, data)
		if err != nil {
			return nil
		}
		return addedFileChangedSymbols(f.Path, info)
	default:
		data, err := readSnapshotFile(src, f.Path)
		if err != nil {
			return nil
		}
		info, err := parseGoFile(f.Path, data)
		if err != nil {
			return nil
		}
		return modifiedFileChangedSymbols(f, info, data)
	}
}

func deletedFileChangedSymbols(f *diffFile) []ChangedSymbol {
	oldSrc := deletedGoSource(f)
	info, err := parseGoFile(f.Path, []byte(oldSrc))
	if err != nil {
		return nil
	}
	var out []ChangedSymbol
	seen := make(map[string]bool)
	for i := range info.Decls {
		decl := &info.Decls[i]
		if !decl.Exported {
			continue
		}
		symbol := declSymbol(decl)
		if seen[symbol] {
			continue
		}
		seen[symbol] = true
		out = append(out, changedSymbolFromDecl(f.Path, decl, SymbolChangeDeleted, SymbolRiskDeleted))
	}
	return out
}

func addedFileChangedSymbols(relPath string, info *goFileInfo) []ChangedSymbol {
	var out []ChangedSymbol
	seen := make(map[string]bool)
	for i := range info.Decls {
		decl := &info.Decls[i]
		if !decl.Exported {
			continue
		}
		symbol := declSymbol(decl)
		if seen[symbol] {
			continue
		}
		seen[symbol] = true
		out = append(out, changedSymbolFromDecl(relPath, decl, SymbolChangeAdded, SymbolRiskOther))
	}
	return out
}

func modifiedFileChangedSymbols(f *diffFile, info *goFileInfo, data []byte) []ChangedSymbol {
	st := &sourceFileState{
		diff:   *f,
		goInfo: info,
		lines:  splitSourceLines(string(data)),
		isGo:   true,
	}
	changes := modifiedFileContractChanges(st)
	fieldLines := exportedFieldLineIndex(info)
	deletedLines := deletedExportedLineIndex(f.Hunks)
	out := make([]ChangedSymbol, 0, len(changes))
	for _, ch := range changes {
		out = append(out, changedSymbolFromContractChange(f, info, ch, fieldLines, deletedLines))
	}
	for i := range info.Decls {
		decl := &info.Decls[i]
		if !decl.Exported || declCoveredByChanges(decl, changes) {
			continue
		}
		if len(hunksTouchingDecl(f.Hunks, decl.StartLine, decl.EndLine)) == 0 {
			continue
		}
		out = append(out, changedSymbolFromDecl(f.Path, decl, SymbolChangeBody, SymbolRiskOther))
	}
	return out
}

func changedSymbolFromDecl(relPath string, decl *goDeclInfo, change string, risk int) ChangedSymbol {
	return ChangedSymbol{
		Path:      relPath,
		Line:      max(1, decl.StartLine),
		Symbol:    declSymbol(decl),
		Name:      decl.Name,
		Kind:      decl.Kind,
		Receiver:  decl.Receiver,
		Change:    change,
		Risk:      risk,
		Exported:  decl.Exported,
		Signature: decl.Signature,
	}
}

func changedSymbolFromContractChange(
	f *diffFile,
	info *goFileInfo,
	ch *contractChange,
	fieldLines map[string]map[string]int,
	deletedLines map[string]deletedLineInfo,
) ChangedSymbol {
	if ch.IsField {
		return changedFieldSymbol(f, info, ch, fieldLines)
	}
	if ch.ChangeKind == SymbolChangeDeleted {
		return changedDeletedSymbol(f.Path, ch, deletedLines)
	}
	decl := findDeclBySymbol(info, ch.Symbol, ch.SearchName)
	if decl != nil {
		entry := changedSymbolFromDecl(f.Path, decl, ch.ChangeKind, ch.Risk)
		entry.Symbol = ch.Symbol
		if ch.SearchName != "" {
			entry.Name = ch.SearchName
		}
		return entry
	}
	return ChangedSymbol{
		Path:     f.Path,
		Line:     1,
		Symbol:   ch.Symbol,
		Name:     ch.SearchName,
		Kind:     fallbackDeclKind(ch),
		Change:   ch.ChangeKind,
		Risk:     ch.Risk,
		Exported: true,
	}
}

func changedFieldSymbol(
	f *diffFile,
	info *goFileInfo,
	ch *contractChange,
	fieldLines map[string]map[string]int,
) ChangedSymbol {
	typeName, fieldName, _ := strings.Cut(ch.Symbol, ".")
	line := fieldLine(fieldLines, typeName, fieldName)
	if line == 0 {
		line = hunkFieldLine(f.Hunks, fieldName)
	}
	signature := ""
	if decl := findDeclByName(info, typeName); decl != nil {
		if line == 0 {
			line = decl.StartLine
		}
		signature = decl.Signature
	}
	return ChangedSymbol{
		Path:      f.Path,
		Line:      max(1, line),
		Symbol:    ch.Symbol,
		Name:      fieldName,
		Kind:      declKindType,
		Change:    ch.ChangeKind,
		Risk:      ch.Risk,
		Exported:  true,
		Signature: signature,
	}
}

func changedDeletedSymbol(
	relPath string,
	ch *contractChange,
	deletedLines map[string]deletedLineInfo,
) ChangedSymbol {
	lineInfo, ok := deletedLines[ch.Symbol]
	if !ok {
		lineInfo = deletedLines[ch.SearchName]
	}
	kind := lineInfo.Kind
	if kind == "" {
		if ch.IsMethod {
			kind = declKindMethod
		} else {
			kind = fallbackDeclKind(ch)
		}
	}
	receiver := ""
	if ch.IsMethod {
		receiver = methodReceiverFromSymbol(ch.Symbol)
	}
	return ChangedSymbol{
		Path:     relPath,
		Line:     max(1, lineInfo.Line),
		Symbol:   ch.Symbol,
		Name:     ch.SearchName,
		Kind:     kind,
		Receiver: receiver,
		Change:   ch.ChangeKind,
		Risk:     ch.Risk,
		Exported: true,
	}
}

func fallbackDeclKind(ch *contractChange) string {
	switch {
	case ch.IsMethod:
		return declKindMethod
	case ch.IsField:
		return declKindType
	default:
		return declKindFunc
	}
}

func methodReceiverFromSymbol(symbol string) string {
	if !strings.HasPrefix(symbol, "(") {
		return ""
	}
	receiver, _, ok := strings.Cut(strings.TrimPrefix(symbol, "("), ").")
	if !ok {
		return ""
	}
	return receiver
}

func declCoveredByChanges(decl *goDeclInfo, changes []*contractChange) bool {
	symbol := declSymbol(decl)
	for _, ch := range changes {
		if ch.Symbol == symbol {
			return true
		}
		if decl.Kind == declKindType && strings.HasPrefix(ch.Symbol, decl.Name+".") {
			return true
		}
	}
	return false
}

func findDeclBySymbol(info *goFileInfo, symbol, searchName string) *goDeclInfo {
	if info == nil {
		return nil
	}
	for i := range info.Decls {
		decl := &info.Decls[i]
		if declSymbol(decl) == symbol {
			return decl
		}
	}
	return findDeclByName(info, searchName)
}

func findDeclByName(info *goFileInfo, name string) *goDeclInfo {
	if info == nil || name == "" {
		return nil
	}
	for i := range info.Decls {
		decl := &info.Decls[i]
		if decl.Name == name {
			return decl
		}
	}
	return nil
}

type deletedLineInfo struct {
	Line int
	Kind string
}

func deletedExportedLineIndex(hunks []diffHunk) map[string]deletedLineInfo {
	out := make(map[string]deletedLineInfo)
	for _, h := range hunks {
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
				info := deletedLineInfo{
					Line: line.OldLine,
					Kind: deletedDeclKind(trimmed, group, sym.IsMethod),
				}
				recordDeletedLine(out, sym.Symbol, info)
				recordDeletedLine(out, sym.Name, info)
			}
			group = updateDeletedGroup(group, trimmed)
		}
	}
	return out
}

func recordDeletedLine(out map[string]deletedLineInfo, key string, info deletedLineInfo) {
	if key == "" {
		return
	}
	if _, exists := out[key]; !exists {
		out[key] = info
	}
}

func deletedDeclKind(trimmed, group string, isMethod bool) string {
	switch {
	case isMethod:
		return declKindMethod
	case strings.HasPrefix(trimmed, "func "):
		return declKindFunc
	case strings.HasPrefix(trimmed, "type "), group == declKindType:
		return declKindType
	case strings.HasPrefix(trimmed, "var "), group == declKindVar:
		return declKindVar
	case strings.HasPrefix(trimmed, "const "), group == declKindConst:
		return declKindConst
	default:
		return ""
	}
}

func exportedFieldLineIndex(info *goFileInfo) map[string]map[string]int {
	out := make(map[string]map[string]int)
	if info == nil || info.File == nil {
		return out
	}
	for _, decl := range info.File.Decls {
		genDecl, ok := decl.(*ast.GenDecl)
		if !ok || genDecl.Tok != token.TYPE {
			continue
		}
		for _, spec := range genDecl.Specs {
			typeSpec, ok := spec.(*ast.TypeSpec)
			if !ok {
				continue
			}
			structType, ok := typeSpec.Type.(*ast.StructType)
			if !ok || structType.Fields == nil {
				continue
			}
			fields := collectStructFieldLines(info.Fset, structType)
			if len(fields) > 0 {
				out[typeSpec.Name.Name] = fields
			}
		}
	}
	return out
}

func collectStructFieldLines(fset *token.FileSet, structType *ast.StructType) map[string]int {
	fields := make(map[string]int)
	if structType == nil || structType.Fields == nil {
		return fields
	}
	for _, field := range structType.Fields.List {
		line := fset.Position(field.Pos()).Line
		if len(field.Names) == 0 {
			if name := embeddedFieldName(field.Type); name != "" {
				fields[name] = line
			}
			continue
		}
		for _, name := range field.Names {
			fields[name.Name] = line
		}
	}
	return fields
}

func fieldLine(fieldLines map[string]map[string]int, typeName, fieldName string) int {
	fields, ok := fieldLines[typeName]
	if !ok {
		return 0
	}
	return fields[fieldName]
}

func hunkFieldLine(hunks []diffHunk, fieldName string) int {
	for _, h := range hunks {
		for _, line := range h.Lines {
			if line.Kind != '-' && line.Kind != '+' {
				continue
			}
			if !slices.Contains(structFieldsInLine(line.Text), fieldName) {
				continue
			}
			if line.Kind == '-' {
				return line.OldLine
			}
			return line.NewLine
		}
	}
	return 0
}

func sortChangedSymbols(entries []ChangedSymbol) {
	if len(entries) == 0 {
		return
	}
	order := make([]int, len(entries))
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(left, right int) int {
		return compareChangedSymbols(&entries[left], &entries[right])
	})
	sorted := make([]ChangedSymbol, len(entries))
	for i, idx := range order {
		sorted[i] = entries[idx]
	}
	copy(entries, sorted)
}

func compareChangedSymbols(a, b *ChangedSymbol) int {
	if a.Risk != b.Risk {
		return a.Risk - b.Risk
	}
	if a.Path != b.Path {
		return strings.Compare(a.Path, b.Path)
	}
	if a.Line != b.Line {
		return a.Line - b.Line
	}
	if a.Symbol != b.Symbol {
		return strings.Compare(a.Symbol, b.Symbol)
	}
	return strings.Compare(a.Change, b.Change)
}

func dedupeChangedSymbols(entries []ChangedSymbol) []ChangedSymbol {
	out := make([]ChangedSymbol, 0, len(entries))
	seen := make(map[string]bool, len(entries))
	for i := range entries {
		entry := &entries[i]
		key := entry.Path + "|" + entry.Symbol + "|" + entry.Change + "|" + strconv.Itoa(entry.Line)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, *entry)
	}
	return out
}

// SymbolRef identifies the enclosing Go declaration for a source location.
type SymbolRef struct {
	Path      string
	Line      int
	Symbol    string
	Name      string
	Kind      string
	Receiver  string
	Exported  bool
	StartLine int
	EndLine   int
	Signature string
}

// LookupSymbol returns the Go function, method, type, or value declaration
// enclosing relPath:line. Non-Go files, unreadable files, unparseable Go files,
// and lines outside declarations return ok=false without error.
func LookupSymbol(src fs.FS, relPath string, line int) (SymbolRef, bool) {
	path := diffpack.NormalizeRepoPath(relPath)
	if path == "" || line <= 0 || !strings.HasSuffix(path, ".go") {
		return SymbolRef{}, false
	}
	data, err := readSnapshotFile(src, path)
	if err != nil {
		return SymbolRef{}, false
	}
	info, err := parseGoFile(path, data)
	if err != nil {
		return SymbolRef{}, false
	}
	decl := info.findContainingDecl(line)
	if decl == nil {
		return SymbolRef{}, false
	}
	return SymbolRef{
		Path:      path,
		Line:      line,
		Symbol:    declSymbol(decl),
		Name:      decl.Name,
		Kind:      decl.Kind,
		Receiver:  decl.Receiver,
		Exported:  decl.Exported,
		StartLine: decl.StartLine,
		EndLine:   decl.EndLine,
		Signature: decl.Signature,
	}, true
}

// LookupSymbolAt parses a "path:line" or "path:start..end" anchor and returns
// the enclosing declaration for its start line.
func LookupSymbolAt(src fs.FS, location string) (SymbolRef, bool) {
	anchor, ok := ParseFileRange(location)
	if !ok {
		return SymbolRef{}, false
	}
	return LookupSymbol(src, anchor.Path, anchor.StartLine)
}

func fitsPromptBudget(s string, budget int) bool {
	if budget <= 0 {
		return false
	}
	return diffpack.EffectivePromptBytes(s) <= budget && len(s) <= budget
}
