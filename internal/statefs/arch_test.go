package statefs

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// exemptPackages is the minimal explicit allowlist of internal packages that may
// still call raw os write/remove/mutate APIs. Every other internal package is
// discovered automatically and gated.
var exemptPackages = map[string]bool{
	"internal/statefs":  true,
	"internal/testutil": true,
	"internal/verify":   true,
	"internal/upgrade":  true,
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

func discoverInternalPackages(moduleRoot string) ([]string, error) {
	internalDir := filepath.Join(moduleRoot, "internal")
	entries, err := os.ReadDir(internalDir)
	if err != nil {
		return nil, fmt.Errorf("read internal dir %s: %w", internalDir, err)
	}
	packages := make([]string, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() || entry.Name() == "testdata" {
			continue
		}
		hasGo, checkErr := containsNonTestGoFile(filepath.Join(internalDir, entry.Name()))
		if checkErr != nil {
			return nil, checkErr
		}
		if hasGo {
			packages = append(packages, path.Join("internal", entry.Name()))
		}
	}
	slices.Sort(packages)
	return packages, nil
}

func containsNonTestGoFile(dir string) (bool, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, fmt.Errorf("read package dir %s: %w", dir, err)
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, "_test.go") {
			return true, nil
		}
	}
	return false, nil
}

func activeGatedPackages(moduleRoot string) ([]string, error) {
	discovered, err := discoverInternalPackages(moduleRoot)
	if err != nil {
		return nil, err
	}
	gated := make([]string, 0, len(discovered))
	for _, pkg := range discovered {
		if exemptPackages[pkg] {
			continue
		}
		gated = append(gated, pkg)
	}
	return gated, nil
}

func TestZeroRepoWriteASTGate(t *testing.T) {
	moduleRoot := filepath.Clean(filepath.Join("..", ".."))
	gatedPackages, err := activeGatedPackages(moduleRoot)
	if err != nil {
		t.Fatalf("discover gated packages: %v", err)
	}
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

func TestGatedPackageDiscoveryCoversNewPackages(t *testing.T) {
	moduleRoot := filepath.Clean(filepath.Join("..", ".."))
	discovered, err := discoverInternalPackages(moduleRoot)
	if err != nil {
		t.Fatalf("discover internal packages: %v", err)
	}
	if !slices.IsSorted(discovered) {
		t.Fatalf("discovered packages must be sorted deterministically: %v", discovered)
	}
	gated, err := activeGatedPackages(moduleRoot)
	if err != nil {
		t.Fatalf("discover gated packages: %v", err)
	}

	for _, pkg := range []string{
		"internal/ctxpack",
		"internal/replay",
		"internal/pricing",
		"internal/pathglob",
		"internal/skill",
	} {
		if !slices.Contains(discovered, pkg) {
			t.Errorf("package %s was not discovered under internal/", pkg)
		}
		if exemptPackages[pkg] {
			t.Errorf("package %s must not be exempt from the write gate", pkg)
		}
		if !slices.Contains(gated, pkg) {
			t.Errorf("package %s was discovered but not gated", pkg)
		}
	}

	wantExempt := []string{
		"internal/statefs",
		"internal/testutil",
		"internal/upgrade",
		"internal/verify",
	}
	gotExempt := make([]string, 0, len(exemptPackages))
	for pkg, exempt := range exemptPackages {
		if !exempt {
			continue
		}
		gotExempt = append(gotExempt, pkg)
	}
	slices.Sort(gotExempt)
	if !slices.Equal(gotExempt, wantExempt) {
		t.Fatalf("exemptPackages = %v, want minimal explicit list %v", gotExempt, wantExempt)
	}
	for _, pkg := range wantExempt {
		if slices.Contains(gated, pkg) {
			t.Errorf("exempt package %s must not be gated", pkg)
		}
	}
}

func TestDiscoverInternalPackagesSkipsTestdataAndTestOnlyDirs(t *testing.T) {
	moduleRoot := t.TempDir()
	write := func(rel string) {
		t.Helper()
		full := filepath.Join(moduleRoot, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatalf("mkdir for %s: %v", rel, err)
		}
		if err := os.WriteFile(full, []byte("package p\n"), 0o600); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
	write("internal/alpha/alpha.go")
	write("internal/testdata/data.go")
	write("internal/testdata/nested/nested.go")
	write("internal/onlytests/only_test.go")
	write("internal/cmd/main.go")

	discovered, err := discoverInternalPackages(moduleRoot)
	if err != nil {
		t.Fatalf("discoverInternalPackages: %v", err)
	}
	want := []string{"internal/alpha", "internal/cmd"}
	if !slices.Equal(discovered, want) {
		t.Fatalf("discovered = %v, want %v", discovered, want)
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
