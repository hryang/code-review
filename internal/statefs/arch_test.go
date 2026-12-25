package statefs

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

var gatedPackages = []string{
	"internal/cli",
	"internal/config",
	"internal/depgraph",
	"internal/diffpack",
	"internal/doctor",
	"internal/eval",
	"internal/learn",
	"internal/memory",
	"internal/procgroup",
	"internal/protocol",
	"internal/reviewer",
	"internal/session",
	"internal/telemetry",
	"internal/timewindow",
}

var forbiddenOSFuncs = map[string]bool{
	"WriteFile":  true,
	"Create":     true,
	"CreateTemp": true,
	"OpenFile":   true,
	"Mkdir":      true,
	"MkdirAll":   true,
	"MkdirTemp":  true,
	"Rename":     true,
	"Remove":     true,
	"RemoveAll":  true,
	"Truncate":   true,
	"Chmod":      true,
	"Chown":      true,
	"Lchown":     true,
	"Chtimes":    true,
	"Symlink":    true,
	"Link":       true,
}

func TestZeroRepoWriteASTGate(t *testing.T) {
	moduleRoot := filepath.Clean(filepath.Join("..", ".."))
	fset := token.NewFileSet()

	var violations []string
	for _, pkgRel := range gatedPackages {
		pkgDir := filepath.Join(moduleRoot, filepath.FromSlash(pkgRel))
		err := filepath.WalkDir(pkgDir, func(fullPath string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() {
				if d.Name() == "testdata" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
				return nil
			}
			file, parseErr := parser.ParseFile(fset, fullPath, nil, 0)
			if parseErr != nil {
				t.Fatalf("parse %s: %v", fullPath, parseErr)
			}
			osAliases := findOSImportAliases(file)
			if len(osAliases) == 0 {
				return nil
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
			return nil
		})
		if err != nil {
			t.Fatalf("walk package dir %s: %v", pkgRel, err)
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
