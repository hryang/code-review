package ctxpack

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"path"
	"strings"
)

type goFileInfo struct {
	Path      string
	Src       []byte
	Lines     []string
	Fset      *token.FileSet
	File      *ast.File
	Decls     []goDeclInfo
	Generated bool
}

type goDeclInfo struct {
	Name         string
	Names        []string
	Kind         string
	Receiver     string
	Exported     bool
	StartLine    int
	EndLine      int
	SigStartLine int
	SigEndLine   int
	Signature    string
	ErrorReturn  bool
	Fields       map[string]string // exported struct field name -> tag
}

func parseGoFile(relPath string, src []byte) (*goFileInfo, error) {
	fset := token.NewFileSet()
	astFile, err := parser.ParseFile(fset, relPath, src, parser.ParseComments)
	if err != nil {
		return nil, err
	}
	info := &goFileInfo{
		Path:      relPath,
		Src:       src,
		Lines:     splitSourceLines(string(src)),
		Fset:      fset,
		File:      astFile,
		Generated: isGeneratedGoFile(relPath, src),
	}
	for _, decl := range astFile.Decls {
		info.Decls = append(info.Decls, collectDeclInfos(fset, decl)...)
	}
	return info, nil
}

func splitSourceLines(src string) []string {
	if src == "" {
		return nil
	}
	trimmed := strings.TrimSuffix(src, "\n")
	return strings.Split(trimmed, "\n")
}

func collectDeclInfos(fset *token.FileSet, decl ast.Decl) []goDeclInfo {
	switch d := decl.(type) {
	case *ast.FuncDecl:
		return []goDeclInfo{funcDeclInfo(fset, d)}
	case *ast.GenDecl:
		return genDeclInfos(fset, d)
	default:
		return nil
	}
}

func funcDeclInfo(fset *token.FileSet, d *ast.FuncDecl) goDeclInfo {
	start := fset.Position(d.Pos()).Line
	end := fset.Position(d.End()).Line
	sigEnd := end
	if d.Body != nil {
		sigEnd = fset.Position(d.Body.Lbrace).Line
	}
	if sigEnd < start {
		sigEnd = start
	}
	recv := receiverTypeName(d.Recv)
	info := goDeclInfo{
		Name:         d.Name.Name,
		Kind:         declKindFunc,
		Receiver:     recv,
		Exported:     ast.IsExported(d.Name.Name),
		StartLine:    start,
		EndLine:      end,
		SigStartLine: start,
		SigEndLine:   sigEnd,
		Signature:    printNode(fset, &ast.FuncDecl{Name: d.Name, Type: d.Type}),
		ErrorReturn:  funcReturnsError(d.Type),
	}
	if recv != "" {
		info.Kind = declKindMethod
	}
	return info
}

func genDeclInfos(fset *token.FileSet, d *ast.GenDecl) []goDeclInfo {
	if d.Tok == token.VAR || d.Tok == token.CONST {
		var names []string
		exported := false
		for _, spec := range d.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for _, n := range vs.Names {
				names = append(names, n.Name)
				if ast.IsExported(n.Name) {
					exported = true
				}
			}
		}
		if len(names) == 0 {
			return nil
		}
		kind := declKindVar
		if d.Tok == token.CONST {
			kind = declKindConst
		}
		start := fset.Position(d.Pos()).Line
		end := fset.Position(d.End()).Line
		return []goDeclInfo{{
			Name:         strings.Join(names, ","),
			Names:        names,
			Kind:         kind,
			Exported:     exported,
			StartLine:    start,
			EndLine:      end,
			SigStartLine: start,
			SigEndLine:   end,
			Signature:    printNode(fset, d),
		}}
	}
	out := make([]goDeclInfo, 0, len(d.Specs))
	for _, spec := range d.Specs {
		ts, ok := spec.(*ast.TypeSpec)
		if !ok {
			continue
		}
		start := fset.Position(ts.Pos()).Line
		end := fset.Position(ts.End()).Line
		if d.Lparen.IsValid() {
			start = fset.Position(d.Pos()).Line
			end = fset.Position(d.End()).Line
		}
		out = append(out, goDeclInfo{
			Name:         ts.Name.Name,
			Names:        []string{ts.Name.Name},
			Kind:         declKindType,
			Exported:     ast.IsExported(ts.Name.Name),
			StartLine:    start,
			EndLine:      end,
			SigStartLine: start,
			SigEndLine:   end,
			Signature:    printNode(fset, &ast.TypeSpec{Name: ts.Name, Type: ts.Type}),
			Fields:       collectStructFields(ts.Type),
		})
	}
	return out
}

func collectStructFields(expr ast.Expr) map[string]string {
	st, ok := expr.(*ast.StructType)
	if !ok || st.Fields == nil {
		return nil
	}
	fields := make(map[string]string)
	for _, f := range st.Fields.List {
		tag := ""
		if f.Tag != nil {
			tag = f.Tag.Value
		}
		if len(f.Names) == 0 {
			if name := embeddedFieldName(f.Type); ast.IsExported(name) {
				fields[name] = tag
			}
			continue
		}
		for _, n := range f.Names {
			if ast.IsExported(n.Name) {
				fields[n.Name] = tag
			}
		}
	}
	return fields
}

func embeddedFieldName(expr ast.Expr) string {
	switch t := expr.(type) {
	case *ast.Ident:
		return t.Name
	case *ast.StarExpr:
		return embeddedFieldName(t.X)
	case *ast.SelectorExpr:
		return t.Sel.Name
	default:
		return ""
	}
}

func receiverTypeName(fl *ast.FieldList) string {
	if fl == nil || len(fl.List) == 0 {
		return ""
	}
	return exprTypeName(fl.List[0].Type)
}

func exprTypeName(expr ast.Expr) string {
	switch t := expr.(type) {
	case *ast.Ident:
		return t.Name
	case *ast.StarExpr:
		return "*" + exprTypeName(t.X)
	case *ast.IndexExpr:
		return exprTypeName(t.X)
	case *ast.IndexListExpr:
		return exprTypeName(t.X)
	case *ast.SelectorExpr:
		return exprTypeName(t.X) + "." + t.Sel.Name
	default:
		return ""
	}
}

func funcReturnsError(ft *ast.FuncType) bool {
	if ft == nil || ft.Results == nil {
		return false
	}
	for _, field := range ft.Results.List {
		if ident, ok := field.Type.(*ast.Ident); ok && ident.Name == "error" {
			return true
		}
	}
	return false
}

func printNode(fset *token.FileSet, node any) string {
	var b bytes.Buffer
	if err := printer.Fprint(&b, fset, node); err != nil {
		return ""
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

func isGeneratedGoFile(relPath string, src []byte) bool {
	base := strings.ToLower(path.Base(relPath))
	if strings.HasSuffix(base, ".pb.go") ||
		strings.HasSuffix(base, "_gen.go") ||
		strings.HasPrefix(base, "zz_generated") ||
		strings.HasPrefix(base, "mock_") {
		return true
	}
	head := string(src)
	if len(head) > 2048 {
		head = head[:2048]
	}
	return (strings.Contains(head, "Code generated") && strings.Contains(head, "DO NOT EDIT")) ||
		(strings.Contains(head, "DO NOT EDIT") && strings.Contains(head, "Code generated"))
}

func (f *goFileInfo) findContainingDecl(line int) *goDeclInfo {
	if f == nil {
		return nil
	}
	var best *goDeclInfo
	for i := range f.Decls {
		d := &f.Decls[i]
		if line < d.StartLine || line > d.EndLine {
			continue
		}
		if best == nil || (d.EndLine-d.StartLine) < (best.EndLine-best.StartLine) {
			best = d
		}
	}
	return best
}

func formatLineNumber(line int, marker byte, text string) string {
	if marker == 0 {
		return fmt.Sprintf("%4d   %s\n", line, text)
	}
	return fmt.Sprintf("%4d %c %s\n", line, marker, text)
}
