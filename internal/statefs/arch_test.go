package statefs

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

var gatedPackages = []string{
	"internal/cli",
	"internal/config",
	"internal/eval",
	"internal/learn",
	"internal/memory",
	"internal/reviewer",
	"internal/session",
	"internal/telemetry",
}

var forbiddenOSFuncs = map[string]bool{
	"WriteFile":  true,
	"Create":     true,
	"CreateTemp": true,
	"Mkdir":      true,
	"MkdirAll":   true,
	"Rename":     true,
	"Remove":     true,
	"RemoveAll":  true,
}

func TestZeroRepoWriteASTGate(t *testing.T) {
	moduleRoot := filepath.Clean(filepath.Join("..", ".."))
	fset := token.NewFileSet()

	var violations []string
	for _, pkgRel := range gatedPackages {
		pkgDir := filepath.Join(moduleRoot, filepath.FromSlash(pkgRel))
		entries, err := os.ReadDir(pkgDir)
		if err != nil {
			t.Fatalf("read package dir %s: %v", pkgRel, err)
		}
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
				continue
			}
			fullPath := filepath.Join(pkgDir, entry.Name())
			file, err := parser.ParseFile(fset, fullPath, nil, 0)
			if err != nil {
				t.Fatalf("parse %s: %v", fullPath, err)
			}
			osAliases := findOSImportAliases(file)
			if len(osAliases) == 0 {
				continue
			}
			ast.Inspect(file, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				ident, ok := sel.X.(*ast.Ident)
				if !ok || !osAliases[ident.Name] {
					return true
				}
				if forbiddenOSFuncs[sel.Sel.Name] {
					pos := fset.Position(call.Pos())
					violations = append(violations, pos.String()+": forbidden direct call "+ident.Name+"."+sel.Sel.Name)
				}
				return true
			})
		}
	}

	if len(violations) > 0 {
		t.Fatalf("zero-repo-write AST gate violated:\n  %s", strings.Join(violations, "\n  "))
	}
}

func findOSImportAliases(file *ast.File) map[string]bool {
	aliases := make(map[string]bool)
	for _, imp := range file.Imports {
		importPath, err := strconv.Unquote(imp.Path.Value)
		if err != nil || importPath != "os" {
			continue
		}
		if imp.Name == nil {
			aliases["os"] = true
			continue
		}
		if imp.Name.Name != "_" && imp.Name.Name != "." {
			aliases[imp.Name.Name] = true
		}
	}
	return aliases
}
