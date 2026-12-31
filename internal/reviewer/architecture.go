package reviewer

import (
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/hryang/code-review/internal/depgraph"
	"github.com/hryang/code-review/internal/diffpack"
	"github.com/hryang/code-review/internal/memory"
)

const (
	lensIDArchitecture         = "architecture"
	archSubstantialRewriteMin  = 80
	archTopologyMinPackages    = 3
	signalDesignDocChange      = "design_doc_change"
	signalTopologyOrManifest   = "topology_or_manifest_change"
	signalContractOrBoundary   = "contract_or_boundary_change"
	signalSubstantialRewrite   = "substantial_code_rewrite"
	archExplicitConfigFallback = "explicit_config"
)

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
	// Rust contracts, serialization, concurrency, and process boundaries.
	"pub trait ",
	"#[serde(",
	"derive(serialize",
	"derive(deserialize",
	"tokio::sync",
	"std::sync",
	"mutex<",
	"rwlock<",
	"command::new(",
	// Python protocols, schemas, CLI, concurrency, and process boundaries.
	"(protocol)",
	"(basemodel)",
	"@dataclass",
	"typeddict",
	"argparse.",
	"threading.lock",
	"threading.rlock",
	"asyncio.lock",
	"subprocess.",
	"fcntl.flock",
	// TypeScript / JavaScript contracts, concurrency, and process boundaries.
	"export type ",
	"z.object(",
	"child_process",
	"worker_threads",
	"atomics.",
	// JVM / C# / Swift contracts, serialization, concurrency, and process boundaries.
	"@jsonproperty",
	"[jsonproperty",
	"@serializable",
	"@serializedname",
	"synchronized",
	"reentrantlock",
	"readwritelock",
	"interlocked.",
	"processbuilder",
	"nslock",
}

// ExtractPackageImportSummary scans changed non-doc, non-test source directories
// across Go, TypeScript/JavaScript, Python, and Rust using the shared depgraph
// package, highlighting SCC cycles first within an 8 KiB UTF-8-safe budget and
// without any fixed package-count cap.
func ExtractPackageImportSummary(repoRoot string, files []DiffFileEntry) []string {
	if strings.TrimSpace(repoRoot) == "" || len(files) == 0 {
		return nil
	}
	var dirs []string
	for i := range files {
		norm := normalizeRepoPath(files[i].Path)
		if norm == "" || diffpack.ClassifyPath(norm, nil) != diffpack.TierT1Production || diffpack.IsDocPath(norm) {
			continue
		}
		dirs = append(dirs, path.Dir(norm))
	}
	return depgraph.SummarizeArchitectureImports(repoRoot, dirs, depgraph.MaxArchImportSummaryBytes)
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
	ContractFiles          []string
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
	extraChangedFiles ...string,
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
	contractFiles, docDiffs := scanArchitectureDiff(netDiff, docTargets)
	res.ContractFiles = contractFiles

	modifiedDesignDocs := detectModifiedDesignDocs(repoRoot, manifest.Files, specSet, adrSet, blueprintPath, docDiffs)
	res.ModifiedDesignDocs = modifiedDesignDocs

	if docs != nil {
		excludedSet := normalizePathSet(modifiedDesignDocs)
		for i := range manifest.Files {
			if norm := normalizeRepoPath(manifest.Files[i].Path); norm != "" {
				excludedSet[norm] = true
			}
		}
		for _, p := range extraChangedFiles {
			if norm := normalizeRepoPath(p); norm != "" {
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
	if len(contractFiles) > 0 {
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
		norm := normalizeRepoPath(files[i].Path)
		if norm == "" || !isDocFile(norm) || diffpack.IsTestFixtureDocPath(norm) || diffpack.IsExemptNarrativeDocPath(norm) {
			continue
		}
		if specSet[norm] || adrSet[norm] || diffpack.IsPathAuthoritativeDesignDoc(norm) || (blueprintPath != "" && norm == blueprintPath) {
			continue
		}
		if targets == nil {
			targets = make(map[string]bool)
		}
		targets[norm] = true
	}
	return targets
}

func isUnconditionalDesignDoc(norm, blueprintPath string, specSet, adrSet map[string]bool) bool {
	if specSet[norm] {
		return true
	}
	if diffpack.IsTestFixtureDocPath(norm) || diffpack.IsExemptNarrativeDocPath(norm) {
		return false
	}
	return adrSet[norm] || isADRPath(norm) || (blueprintPath != "" && norm == blueprintPath) || diffpack.IsPathAuthoritativeDesignDoc(norm)
}

func isModifiedDesignDocEntry(
	repoRoot string,
	f *DiffFileEntry,
	norm, blueprintPath string,
	specSet, adrSet map[string]bool,
	docDiffs map[string]string,
) bool {
	if isUnconditionalDesignDoc(norm, blueprintPath, specSet, adrSet) {
		return true
	}
	if diffpack.IsTestFixtureDocPath(norm) || diffpack.IsExemptNarrativeDocPath(norm) || !isDocFile(norm) {
		return false
	}
	var corpus strings.Builder
	if f.Status != "D" && repoRoot != "" {
		corpus.WriteString(readBoundedFile(filepath.Join(filepath.Clean(repoRoot), filepath.FromSlash(norm)), maxFrontmatterBuf))
		corpus.WriteByte('\n')
	}
	corpus.WriteString(docDiffs[norm])
	return diffpack.HasDesignDocMarkers(corpus.String())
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
		if isModifiedDesignDocEntry(repoRoot, f, norm, blueprintPath, specSet, adrSet, docDiffs) {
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
	if isIgnoredContractCommentLine(body) {
		return false
	}
	return activeContractExt || containsAny(strings.ToLower(body), contractBoundaryTokens...)
}

func isIgnoredContractCommentLine(body string) bool {
	if body == "" || body == "*" {
		return true
	}
	if strings.HasPrefix(body, "//") || strings.HasPrefix(body, "--") ||
		strings.HasPrefix(body, "/*") || strings.HasPrefix(body, "*/") || strings.HasPrefix(body, "* ") {
		return true
	}
	return strings.HasPrefix(body, "#") && !strings.HasPrefix(body, "#[") && !strings.HasPrefix(body, "#![")
}

func scanArchitectureDiff(netDiff string, docTargets map[string]bool) (contractFiles []string, docDiffs map[string]string) {
	if strings.TrimSpace(netDiff) == "" {
		return nil, nil
	}

	activeFile := ""
	activeContractExt := false
	activeIsDocOrTest := false
	activeCollectDoc := false
	inHunk := false
	contractSet := make(map[string]bool)
	var builders map[string]*strings.Builder

	for line := range strings.SplitSeq(netDiff, "\n") {
		if strings.HasPrefix(line, "diff --git ") {
			_, newP := diffpack.ParseGitDiffPaths(line)
			activeFile = newP
			activeContractExt = isContractFile(newP)
			activeIsDocOrTest = isDocFile(newP) || isTestFile(newP) || diffpack.IsTestFixtureDocPath(newP) || diffpack.IsLockfilePath(newP) || diffpack.IsNonDesignDocPath(newP)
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
		if !contractSet[activeFile] && !activeIsDocOrTest && isContractLineMatch(raw, activeContractExt) {
			contractSet[activeFile] = true
		}
	}

	return finalizeContractFiles(contractSet), finalizeDocDiffs(builders)
}

func finalizeContractFiles(set map[string]bool) []string {
	if len(set) == 0 {
		return nil
	}
	out := make([]string, 0, len(set))
	for p := range set {
		out = append(out, p)
	}
	slices.Sort(out)
	return out
}

func finalizeDocDiffs(builders map[string]*strings.Builder) map[string]string {
	if len(builders) == 0 {
		return nil
	}
	out := make(map[string]string, len(builders))
	for k, sb := range builders {
		out[k] = sb.String()
	}
	return out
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
		if diffpack.IsLockfilePath(norm) {
			continue
		}
		if IsDependencyManifest(norm) || extraTopologyManifests[strings.ToLower(path.Base(norm))] {
			return true
		}
		if isDocFile(norm) || isTestFile(norm) || diffpack.IsTestFixtureDocPath(norm) || diffpack.IsNonDesignDocPath(norm) {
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
		if isDocDomainPath(name) || isTestDomainPath(name) {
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
		name := entry.Name()
		if !isDocDomainPath(name) && !isTestDomainPath(name) {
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
		if norm == "" || isDocFile(norm) || isTestFile(norm) || diffpack.IsTestFixtureDocPath(norm) || diffpack.IsNonDesignDocPath(norm) || diffpack.IsLockfilePath(norm) {
			continue
		}
		total += f.AddedLines + f.DeletedLines
		if total >= archSubstantialRewriteMin {
			return true
		}
	}
	return false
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
	return diffpack.IsDocPath(relPath)
}

func isTestFile(relPath string) bool {
	return diffpack.IsTestCodePath(relPath)
}

func isContractFile(relPath string) bool {
	return diffpack.IsContractPath(relPath)
}
