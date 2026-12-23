package reviewer

import (
	"fmt"
	"go/parser"
	"go/token"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/hryang/code-review/internal/memory"
)

const (
	lensIDArchitecture         = "architecture"
	archSubstantialRewriteMin  = 80
	archDocLargeDeltaMin       = 25
	archTopologyMinPackages    = 3
	archMaxImportPackageDirs   = 20
	archGoModReadLimit         = 4 * 1024
	signalDesignDocChange      = "design_doc_change"
	signalTopologyOrManifest   = "topology_or_manifest_change"
	signalContractOrBoundary   = "contract_or_boundary_change"
	signalSubstantialRewrite   = "substantial_code_rewrite"
	archExplicitConfigFallback = "explicit_config"
)

var designDocMarkers = []string{
	"problem statement",
	"considered options",
	"out of scope",
	"implementation decisions",
	"## decision",
	"### decision",
	"invariant",
	"schema",
	"adr-",
	"```mermaid",
	"status: accepted",
	"status: proposed",
}

var governanceDocBasenames = map[string]bool{
	"coding_standards.md": true,
	"glossary.md":         true,
	"contributing.md":     true,
	"agents.md":           true,
	"claude.md":           true,
}

var extraTopologyManifests = map[string]bool{
	"dockerfile":          true,
	"docker-compose.yml":  true,
	"docker-compose.yaml": true,
	"makefile":            true,
	"cmakelists.txt":      true,
	"build.bazel":         true,
	"workspace":           true,
	"turbo.json":          true,
	"pnpm-workspace.yaml": true,
	"go.work":             true,
}

var contractExts = map[string]bool{
	".proto":   true,
	".sql":     true,
	".graphql": true,
	".gql":     true,
}

// All tokens MUST remain lowercase because scanArchitectureDiff matches against strings.ToLower(body).
var contractBoundaryTokens = []string{
	"interface ",
	"interface{",
	"message ",
	"service ",
	"rpc ",
	"create table",
	"alter table",
	"drop table",
	"`json:",
	` json:"`,
	"`yaml:",
	` yaml:"`,
	"`db:",
	"`toml:",
	"`protobuf:",
	"flag.newflagset",
	"cobra.command",
	"sync.",
	".lock(",
	".rlock(",
	"atomic.",
	"setpgid",
	"os.openroot",
	"os.root",
	"os.rename",
	"flock",
}

var boundaryStdlibImports = map[string]bool{
	"os/exec": true,
	"unsafe":  true,
	"syscall": true,
}

// ArchitectureAnalysis holds deterministic, layout-agnostic activation signals
// and structural context compiled in <5ms with zero LLM calls.
type ArchitectureAnalysis struct {
	Active                 bool
	Signals                []string
	ModifiedDesignDocs     []string
	UnchangedADRs          []string
	UnchangedCanonicalDocs []string
	PackageImports         []string
}

// ShouldActivateArchitecture reports whether the built-in architecture Review Lens
// should activate for the current diff and returns the deterministic signal names.
func ShouldActivateArchitecture(
	repoRoot, netDiff string,
	manifest *DiffManifest,
	resolvedSpecPaths []string,
) (active bool, signals []string) {
	analysis := AnalyzeArchitecture(repoRoot, netDiff, manifest, resolvedSpecPaths, nil)
	return analysis.Active, analysis.Signals
}

// AnalyzeArchitecture evaluates the four Spec 11 structural activation signals,
// separates modified design/governance docs from unchanged binding ADRs and
// canonical docs, and builds a lightweight intra-module import summary for Go packages.
func AnalyzeArchitecture(
	repoRoot, netDiff string,
	manifest *DiffManifest,
	resolvedSpecPaths []string,
	docs *memory.CanonicalDocs,
) ArchitectureAnalysis {
	var res ArchitectureAnalysis
	if manifest == nil {
		return res
	}

	specSet := normalizePathSet(resolvedSpecPaths)
	adrSet := make(map[string]bool)
	blueprintPath := ""
	if docs != nil {
		adrSet = normalizePathSet(docs.ADRs)
		blueprintPath = normalizeRepoPath(docs.ArchitectureBlueprint)
	}

	// Identify non-excluded small doc files that need diff hunk inspection for design markers.
	docTargets := collectMarkerDocCandidates(manifest.Files, specSet, adrSet, blueprintPath)
	hasContract, docDiffs := scanArchitectureDiff(netDiff, docTargets)

	modifiedDesignDocs := detectModifiedDesignDocs(repoRoot, manifest.Files, specSet, adrSet, blueprintPath, docDiffs)
	res.ModifiedDesignDocs = modifiedDesignDocs

	if docs != nil {
		excludedSet := normalizePathSet(modifiedDesignDocs)
		for i := range manifest.Files {
			if norm := normalizeRepoPath(manifest.Files[i].Path); norm != "" {
				excludedSet[norm] = true
			}
		}
		res.UnchangedADRs = filterOutPaths(docs.ADRs, excludedSet)
		res.UnchangedCanonicalDocs = filterOutPaths(docs.All(), excludedSet)
	}

	if len(modifiedDesignDocs) > 0 {
		res.Signals = append(res.Signals, signalDesignDocChange)
	}
	if hasTopologyOrManifestChange(repoRoot, manifest.Files) {
		res.Signals = append(res.Signals, signalTopologyOrManifest)
	}
	if hasContract {
		res.Signals = append(res.Signals, signalContractOrBoundary)
	}
	if hasSubstantialCodeRewrite(manifest.Files) {
		res.Signals = append(res.Signals, signalSubstantialRewrite)
	}

	res.Active = len(res.Signals) > 0
	res.PackageImports = ExtractPackageImportSummary(repoRoot, manifest.Files)
	return res
}

func collectMarkerDocCandidates(
	files []DiffFileEntry,
	specSet, adrSet map[string]bool,
	blueprintPath string,
) map[string]bool {
	var targets map[string]bool
	for i := range files {
		f := &files[i]
		norm := normalizeRepoPath(f.Path)
		if norm == "" || !isDocFile(norm) {
			continue
		}
		base := strings.ToLower(path.Base(norm))
		if base == changelogBasename || strings.HasPrefix(base, "license") || base == readmeBasename {
			continue
		}
		if specSet[norm] || adrSet[norm] || isADRPath(norm) || (blueprintPath != "" && norm == blueprintPath) || governanceDocBasenames[base] {
			continue
		}
		if f.AddedLines+f.DeletedLines >= archDocLargeDeltaMin {
			continue
		}
		if targets == nil {
			targets = make(map[string]bool)
		}
		targets[norm] = true
	}
	return targets
}

func isExcludedNonDesignDoc(base string) bool {
	return base == changelogBasename || strings.HasPrefix(base, "license")
}

func isUnconditionalDesignDoc(norm, base, blueprintPath string, specSet, adrSet map[string]bool) bool {
	if specSet[norm] {
		return true
	}
	if isExcludedNonDesignDoc(base) {
		return false
	}
	return adrSet[norm] || isADRPath(norm) || (blueprintPath != "" && norm == blueprintPath) || governanceDocBasenames[base]
}

func isModifiedDesignDocEntry(
	repoRoot string,
	f *DiffFileEntry,
	norm, base, blueprintPath string,
	specSet, adrSet map[string]bool,
	docDiffs map[string]string,
) bool {
	if isUnconditionalDesignDoc(norm, base, blueprintPath, specSet, adrSet) {
		return true
	}
	if isExcludedNonDesignDoc(base) || !isDocFile(norm) {
		return false
	}
	delta := f.AddedLines + f.DeletedLines
	if delta >= archDocLargeDeltaMin {
		return true
	}
	if base == readmeBasename {
		return false
	}
	var corpus strings.Builder
	if f.Status != "D" && repoRoot != "" {
		corpus.WriteString(readBoundedFile(filepath.Join(filepath.Clean(repoRoot), filepath.FromSlash(norm)), maxFrontmatterBuf))
		corpus.WriteByte('\n')
	}
	corpus.WriteString(docDiffs[norm])
	return containsAny(strings.ToLower(corpus.String()), designDocMarkers...)
}

func detectModifiedDesignDocs(
	repoRoot string,
	files []DiffFileEntry,
	specSet, adrSet map[string]bool,
	blueprintPath string,
	docDiffs map[string]string,
) []string {
	var modified []string
	for i := range files {
		f := &files[i]
		norm := normalizeRepoPath(f.Path)
		if norm == "" {
			continue
		}
		if isModifiedDesignDocEntry(repoRoot, f, norm, strings.ToLower(path.Base(norm)), blueprintPath, specSet, adrSet, docDiffs) {
			modified = append(modified, norm)
		}
	}
	slices.Sort(modified)
	return slices.Compact(modified)
}

func appendDocDiffLine(builders map[string]*strings.Builder, file, raw string) map[string]*strings.Builder {
	if builders == nil {
		builders = make(map[string]*strings.Builder)
	}
	sb := builders[file]
	if sb == nil {
		sb = &strings.Builder{}
		builders[file] = sb
	}
	sb.WriteString(raw)
	sb.WriteByte('\n')
	return builders
}

func isContractLineMatch(raw string, activeContractExt bool) bool {
	body := strings.TrimSpace(raw)
	if body == "" || strings.HasPrefix(body, "//") || strings.HasPrefix(body, "#") {
		return false
	}
	return activeContractExt || containsAny(strings.ToLower(body), contractBoundaryTokens...)
}

func scanArchitectureDiff(netDiff string, docTargets map[string]bool) (hasContract bool, docDiffs map[string]string) {
	if strings.TrimSpace(netDiff) == "" {
		return false, nil
	}

	activeFile := ""
	activeContractExt := false
	activeIsDocOrTest := false
	activeCollectDoc := false
	inHunk := false
	var builders map[string]*strings.Builder

	for line := range strings.SplitSeq(netDiff, "\n") {
		if strings.HasPrefix(line, "diff --git ") {
			_, newP := parseGitDiffPaths(line)
			activeFile = newP
			activeContractExt = isContractFile(newP)
			activeIsDocOrTest = isDocFile(newP) || isTestFile(newP)
			activeCollectDoc = docTargets[newP]
			inHunk = false
			continue
		}
		if strings.HasPrefix(line, "@@ ") {
			inHunk = true
			continue
		}
		if !inHunk || activeFile == "" || strings.HasPrefix(line, "+++ ") || strings.HasPrefix(line, "--- ") {
			continue
		}
		if !strings.HasPrefix(line, "+") && !strings.HasPrefix(line, "-") {
			continue
		}
		raw := line[1:]
		if activeCollectDoc {
			builders = appendDocDiffLine(builders, activeFile, raw)
		}
		if !hasContract && !activeIsDocOrTest && isContractLineMatch(raw, activeContractExt) {
			hasContract = true
		}
	}

	if len(builders) > 0 {
		docDiffs = make(map[string]string, len(builders))
		for k, sb := range builders {
			docDiffs[k] = sb.String()
		}
	}
	return hasContract, docDiffs
}

func recordDirChange(f *DiffFileEntry, norm, dir string, addedByDir map[string]map[string]bool, deletedDirs map[string]bool) bool {
	if f.Status == "R" && f.OldPath != "" {
		return path.Dir(normalizeRepoPath(f.OldPath)) != dir
	}
	if dir == "." {
		return false
	}
	switch f.Status {
	case "A":
		if addedByDir[dir] == nil {
			addedByDir[dir] = make(map[string]bool)
		}
		addedByDir[dir][path.Base(norm)] = true
	case "D":
		deletedDirs[dir] = true
	}
	return false
}

func hasTopologyOrManifestChange(repoRoot string, files []DiffFileEntry) bool {
	pkgDirs := make(map[string]bool)
	addedByDir := make(map[string]map[string]bool)
	deletedDirs := make(map[string]bool)

	for i := range files {
		f := &files[i]
		norm := normalizeRepoPath(f.Path)
		if norm == "" {
			continue
		}
		if IsDependencyManifest(norm) || extraTopologyManifests[strings.ToLower(path.Base(norm))] {
			return true
		}
		if isDocFile(norm) || isTestFile(norm) {
			continue
		}
		dir := path.Dir(norm)
		if recordDirChange(f, norm, dir, addedByDir, deletedDirs) {
			return true
		}
		pkgDirs[dir] = true
		if len(pkgDirs) >= archTopologyMinPackages {
			return true
		}
	}

	return hasAddedOrDeletedSourceDir(repoRoot, addedByDir, deletedDirs)
}

func hasAddedOrDeletedSourceDir(repoRoot string, addedByDir map[string]map[string]bool, deletedDirs map[string]bool) bool {
	if repoRoot == "" {
		return false
	}
	cleanRoot := filepath.Clean(repoRoot)
	for dir, added := range addedByDir {
		if isBrandNewSourceDir(filepath.Join(cleanRoot, filepath.FromSlash(dir)), added) {
			return true
		}
	}
	for dir := range deletedDirs {
		if isEmptyOrRemovedSourceDir(filepath.Join(cleanRoot, filepath.FromSlash(dir))) {
			return true
		}
	}
	return false
}

func isBrandNewSourceDir(fullDir string, addedFiles map[string]bool) bool {
	entries, err := os.ReadDir(fullDir)
	if err != nil {
		return false
	}
	sourceCount := 0
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		lower := strings.ToLower(name)
		if isDocDomainPath(lower) || isTestDomainPath(lower) {
			continue
		}
		sourceCount++
		if !addedFiles[name] {
			return false
		}
	}
	return sourceCount > 0
}

func isEmptyOrRemovedSourceDir(fullDir string) bool {
	entries, err := os.ReadDir(fullDir)
	if err != nil {
		return os.IsNotExist(err)
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		lower := strings.ToLower(entry.Name())
		if !isDocDomainPath(lower) && !isTestDomainPath(lower) {
			return false
		}
	}
	return true
}

func hasSubstantialCodeRewrite(files []DiffFileEntry) bool {
	total := 0
	for i := range files {
		f := &files[i]
		norm := normalizeRepoPath(f.Path)
		if norm == "" || isDocFile(norm) || isTestFile(norm) {
			continue
		}
		total += f.AddedLines + f.DeletedLines
		if total >= archSubstantialRewriteMin {
			return true
		}
	}
	return false
}

// ExtractPackageImportSummary parses imports for changed Go packages (non-test files)
// and returns deterministic "<pkgDir> -> [imp1, imp2, ...]" summaries prioritizing
// intra-module edges and key boundary stdlib imports, with an explicit omission
// notice when more than archMaxImportPackageDirs packages changed.
func ExtractPackageImportSummary(repoRoot string, files []DiffFileEntry) []string {
	if strings.TrimSpace(repoRoot) == "" || len(files) == 0 {
		return nil
	}
	cleanRoot := filepath.Clean(repoRoot)
	modulePath := readGoModulePath(cleanRoot)

	pkgSet := make(map[string]bool)
	for i := range files {
		norm := normalizeRepoPath(files[i].Path)
		if !strings.HasSuffix(strings.ToLower(norm), ".go") || isTestFile(norm) {
			continue
		}
		pkgSet[path.Dir(norm)] = true
	}
	if len(pkgSet) == 0 {
		return nil
	}

	pkgDirs := make([]string, 0, len(pkgSet))
	for dir := range pkgSet {
		pkgDirs = append(pkgDirs, dir)
	}
	slices.Sort(pkgDirs)

	omitted := 0
	if len(pkgDirs) > archMaxImportPackageDirs {
		omitted = len(pkgDirs) - archMaxImportPackageDirs
		pkgDirs = pkgDirs[:archMaxImportPackageDirs]
	}

	fset := token.NewFileSet()
	out := make([]string, 0, len(pkgDirs)+1)
	for _, relDir := range pkgDirs {
		fullDir := filepath.Join(cleanRoot, filepath.FromSlash(relDir))
		imports := scanGoPackageImports(fset, fullDir, modulePath)
		if len(imports) == 0 {
			continue
		}
		out = append(out, relDir+" -> ["+strings.Join(imports, ", ")+"]")
	}
	if omitted > 0 {
		out = append(out, fmt.Sprintf("... (%d more changed Go package(s) omitted; cap=%d)", omitted, archMaxImportPackageDirs))
	}
	return out
}

func scanGoPackageImports(fset *token.FileSet, fullDir, modulePath string) []string {
	entries, err := os.ReadDir(fullDir)
	if err != nil {
		return nil
	}
	seen := make(map[string]bool)
	var imports []string
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		filePath := filepath.Join(fullDir, name)
		parsed, parseErr := parser.ParseFile(fset, filePath, nil, parser.ImportsOnly)
		if parseErr != nil {
			continue
		}
		for _, imp := range parsed.Imports {
			impPath, unqErr := strconv.Unquote(imp.Path.Value)
			if unqErr != nil || impPath == "" {
				continue
			}
			isIntra := modulePath != "" && (impPath == modulePath || strings.HasPrefix(impPath, modulePath+"/"))
			if !isIntra && !boundaryStdlibImports[impPath] {
				continue
			}
			if !seen[impPath] {
				seen[impPath] = true
				imports = append(imports, impPath)
			}
		}
	}
	slices.Sort(imports)
	return imports
}

func readGoModulePath(repoRoot string) string {
	content := readBoundedFile(filepath.Join(repoRoot, "go.mod"), archGoModReadLimit)
	for line := range strings.SplitSeq(content, "\n") {
		trimmed := strings.TrimSpace(line)
		if after, ok := strings.CutPrefix(trimmed, "module "); ok {
			return strings.TrimSpace(after)
		}
	}
	return ""
}

func normalizePathSet(paths []string) map[string]bool {
	set := make(map[string]bool, len(paths))
	for _, p := range paths {
		if norm := normalizeRepoPath(p); norm != "" {
			set[norm] = true
		}
	}
	return set
}

func filterOutPaths(paths []string, excluded map[string]bool) []string {
	if len(paths) == 0 {
		return nil
	}
	var out []string
	for _, p := range paths {
		norm := normalizeRepoPath(p)
		if norm != "" && !excluded[norm] {
			out = append(out, norm)
		}
	}
	return out
}

func isADRPath(norm string) bool {
	lower := strings.ToLower(norm)
	if !strings.HasSuffix(lower, ".md") {
		return false
	}
	return strings.HasPrefix(lower, "docs/adr/") ||
		strings.HasPrefix(lower, "adr/") ||
		strings.HasPrefix(lower, "docs/adrs/") ||
		strings.HasPrefix(lower, "adrs/") ||
		strings.Contains(lower, "/adr/") ||
		strings.Contains(lower, "/adrs/")
}

func isDocFile(relPath string) bool {
	return isDocDomainPath(strings.ToLower(normalizeRepoPath(relPath)))
}

func isTestFile(relPath string) bool {
	return isTestDomainPath(strings.ToLower(normalizeRepoPath(relPath)))
}

func isContractFile(relPath string) bool {
	lower := strings.ToLower(normalizeRepoPath(relPath))
	if contractExts[path.Ext(lower)] {
		return true
	}
	base := path.Base(lower)
	return strings.Contains(base, "openapi") || strings.Contains(base, "swagger")
}
