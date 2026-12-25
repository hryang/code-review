// Package depgraph provides unified multi-language intra-repo package import
// scanning, Tarjan SCC cycle detection, Kahn bottom-up topological ordering,
// and byte-budgeted architecture import summaries.
package depgraph

import (
	"encoding/json"
	"fmt"
	"go/parser"
	"go/token"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// MaxArchImportSummaryBytes is the default 8 KiB budget for architecture package_imports.
const MaxArchImportSummaryBytes = 8192

var (
	jsImportPattern  = regexp.MustCompile(`(?m)(?:(?:import|export)\s+(?:[^'"]*from\s+)?['"]([^'"]+)['"]|require\(\s*['"]([^'"]+)['"]\s*\)|import\(\s*['"]([^'"]+)['"]\s*\))`)
	pyRelImpPattern  = regexp.MustCompile(`(?m)^from\s+(\.+[a-zA-Z0-9_.]*)\s+import\b`)
	pyAbsImpPattern  = regexp.MustCompile(`(?m)^(?:from\s+([a-zA-Z_][a-zA-Z0-9_.]*)\s+import|import\s+([a-zA-Z_][a-zA-Z0-9_.]*))`)
	rustCratePattern = regexp.MustCompile(`(?m)\buse\s+crate::([a-zA-Z0-9_]+)`)

	boundaryStdlibImports = map[string]bool{
		"os/exec": true,
		"unsafe":  true,
		"syscall": true,
	}
)

// Graph captures intra-repo package dependencies, SCC condensation, and Kahn ordering.
type Graph struct {
	Dirs      []string
	Deps      map[string][]string
	RevDeps   map[string][]string
	InDegree  map[string]int
	OutDegree map[string]int
	IsLeaf    map[string]bool
	SCCs      [][]string
	Ordered   []string
}

type tsAliasEntry struct {
	pattern  string
	prefix   string
	target   string
	wildcard bool
}

type tsAliasConfig struct {
	entries []tsAliasEntry
}

type repoScanner struct {
	fsRoot    *os.Root
	fset      *token.FileSet
	modPath   string
	tsAliases tsAliasConfig
	known     map[string]bool
}

func newRepoScanner(repoRoot string, known map[string]bool) *repoScanner {
	s := &repoScanner{
		fset:  token.NewFileSet(),
		known: known,
	}
	if strings.TrimSpace(repoRoot) == "" {
		return s
	}
	root, err := os.OpenRoot(filepath.Clean(repoRoot))
	if err != nil {
		return s
	}
	s.fsRoot = root
	s.modPath = s.readGoModName()
	s.tsAliases = s.readTSPathAliases()
	return s
}

func (s *repoScanner) close() {
	if s.fsRoot != nil {
		_ = s.fsRoot.Close()
		s.fsRoot = nil
	}
}

func (s *repoScanner) readFile(rel string) ([]byte, error) {
	if s.fsRoot == nil {
		return nil, os.ErrNotExist
	}
	clean, ok := normSafeRelPath(rel)
	if !ok {
		return nil, os.ErrNotExist
	}
	f, err := s.fsRoot.Open(filepath.FromSlash(clean))
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return io.ReadAll(f)
}

func (s *repoScanner) readDir(relDir string) ([]os.DirEntry, error) {
	if s.fsRoot == nil {
		return nil, os.ErrNotExist
	}
	clean, ok := normSafeRelDir(relDir)
	if !ok {
		return nil, os.ErrNotExist
	}
	f, err := s.fsRoot.Open(filepath.FromSlash(clean))
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return f.ReadDir(-1)
}

func (s *repoScanner) dirExists(relDir string) bool {
	if s.fsRoot == nil {
		return false
	}
	clean, ok := normSafeRelDir(relDir)
	if !ok || clean == "." {
		return false
	}
	info, err := s.fsRoot.Stat(filepath.FromSlash(clean))
	return err == nil && info != nil && info.IsDir()
}

func (s *repoScanner) fileExists(relPath string) bool {
	if s.fsRoot == nil {
		return false
	}
	clean, ok := normSafeRelPath(relPath)
	if !ok {
		return false
	}
	info, err := s.fsRoot.Stat(filepath.FromSlash(clean))
	return err == nil && info != nil && !info.IsDir()
}

// BuildGraph scans intra-repo package edges strictly within dirSet across Go,
// TypeScript/JavaScript, Python, and Rust, then runs Tarjan SCC condensation and
// Kahn bottom-up topological ordering without any truncation cap.
func BuildGraph(repoRoot string, dirSet map[string]bool) Graph {
	g := Graph{
		Deps:      make(map[string][]string),
		RevDeps:   make(map[string][]string),
		InDegree:  make(map[string]int),
		OutDegree: make(map[string]int),
		IsLeaf:    make(map[string]bool),
	}
	if len(dirSet) == 0 {
		return g
	}

	raw := make([]string, 0, len(dirSet))
	for d := range dirSet {
		raw = append(raw, d)
	}
	dirs, normSet := normalizeUniqueDirs(raw)
	if len(dirs) == 0 {
		return g
	}
	g.Dirs = dirs

	scanner := newRepoScanner(repoRoot, normSet)
	defer scanner.close()

	for _, dir := range dirs {
		_, rawDeps := scanner.scanDir(dir)
		g.Deps[dir] = rawDeps
		g.OutDegree[dir] = len(rawDeps)
		for _, dep := range rawDeps {
			g.RevDeps[dep] = append(g.RevDeps[dep], dir)
			g.InDegree[dep]++
		}
	}
	for dep := range g.RevDeps {
		slices.Sort(g.RevDeps[dep])
	}
	for _, dir := range dirs {
		if g.InDegree[dir] > 0 && g.OutDegree[dir] == 0 {
			g.IsLeaf[dir] = true
		}
	}

	g.SCCs = TarjanSCC(dirs, g.Deps)
	g.Ordered = kahnBottomUpOrder(g.SCCs, g.Deps, g.InDegree)
	return g
}

// TarjanSCC computes strongly connected components for a directed adjacency graph.
func TarjanSCC(nodes []string, adj map[string][]string) [][]string {
	index := 0
	indices := make(map[string]int, len(nodes))
	lowlink := make(map[string]int, len(nodes))
	onStack := make(map[string]bool, len(nodes))
	var stack []string
	sccs := make([][]string, 0)

	var strongConnect func(v string)
	strongConnect = func(v string) {
		indices[v] = index
		lowlink[v] = index
		index++
		stack = append(stack, v)
		onStack[v] = true

		for _, w := range adj[v] {
			if _, visited := indices[w]; !visited {
				strongConnect(w)
				if lowlink[w] < lowlink[v] {
					lowlink[v] = lowlink[w]
				}
			} else if onStack[w] && indices[w] < lowlink[v] {
				lowlink[v] = indices[w]
			}
		}

		if lowlink[v] == indices[v] {
			var comp []string
			for {
				w := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				onStack[w] = false
				comp = append(comp, w)
				if w == v {
					break
				}
			}
			sccs = append(sccs, comp)
		}
	}

	for _, n := range nodes {
		if _, visited := indices[n]; !visited {
			strongConnect(n)
		}
	}
	return sccs
}

// SummarizeArchitectureImports scans changedSourceDirs across Go, TS/JS, Python,
// and Rust, highlights cross-package SCC cycles first, then intra-change edges
// and boundary stdlib imports, within maxBytes (UTF-8 safe, zero package-count cap).
// Unsupported languages produce zero entries and zero errors.
func SummarizeArchitectureImports(repoRoot string, changedSourceDirs []string, maxBytes int) []string {
	if strings.TrimSpace(repoRoot) == "" || len(changedSourceDirs) == 0 {
		return nil
	}
	if maxBytes <= 0 {
		maxBytes = MaxArchImportSummaryBytes
	}
	dirs, dirSet := normalizeUniqueDirs(changedSourceDirs)
	if len(dirs) == 0 {
		return nil
	}

	scanner := newRepoScanner(repoRoot, dirSet)
	defer scanner.close()

	displayByDir := make(map[string][]string, len(dirs))
	adj := make(map[string][]string, len(dirs))
	hasIntraEdge := make(map[string]bool, len(dirs))

	for _, relDir := range dirs {
		displays, edges := scanner.scanDir(relDir)
		if len(displays) > 0 {
			displayByDir[relDir] = displays
		}
		if len(edges) > 0 {
			adj[relDir] = edges
			hasIntraEdge[relDir] = true
		}
	}

	cycleLines := formatCycleLines(TarjanSCC(dirs, adj))
	intraLines, otherLines := formatEdgeLines(dirs, displayByDir, hasIntraEdge)

	all := make([]string, 0, len(cycleLines)+len(intraLines)+len(otherLines))
	all = append(all, cycleLines...)
	all = append(all, intraLines...)
	all = append(all, otherLines...)
	if len(all) == 0 {
		return nil
	}
	return fitLinesWithinByteBudget(all, maxBytes)
}

func normalizeUniqueDirs(raw []string) (sorted []string, set map[string]bool) {
	set = make(map[string]bool, len(raw))
	for _, d := range raw {
		norm, ok := normSafeRelDir(d)
		if !ok {
			continue
		}
		set[norm] = true
	}
	return sortedKeys(set), set
}

func formatCycleLines(sccs [][]string) []string {
	var lines []string
	for _, comp := range sccs {
		if len(comp) <= 1 {
			continue
		}
		sorted := slices.Clone(comp)
		slices.Sort(sorted)
		lines = append(lines, "[cycle] "+strings.Join(sorted, " <-> "))
	}
	slices.Sort(lines)
	return lines
}

func formatEdgeLines(dirs []string, displayByDir map[string][]string, hasIntraEdge map[string]bool) (intraLines, otherLines []string) {
	for _, relDir := range dirs {
		targets := displayByDir[relDir]
		if len(targets) == 0 {
			continue
		}
		line := relDir + " -> [" + strings.Join(targets, ", ") + "]"
		if hasIntraEdge[relDir] {
			intraLines = append(intraLines, line)
		} else {
			otherLines = append(otherLines, line)
		}
	}
	return intraLines, otherLines
}

func fitLinesWithinByteBudget(lines []string, maxBytes int) []string {
	total := 0
	for i, line := range lines {
		if i > 0 {
			total++
		}
		total += len(line)
	}
	if total <= maxBytes {
		return lines
	}

	reserve := len(fmt.Sprintf("\n... (%d more package import entry(ies) omitted; budget=%dB)", len(lines), maxBytes))
	out := make([]string, 0, len(lines)+1)
	used := 0
	omitted := 0
	firstSkipped := ""
	for _, line := range lines {
		sep := 0
		if len(out) > 0 {
			sep = 1
		}
		if used+sep+len(line)+reserve <= maxBytes {
			used += sep + len(line)
			out = append(out, line)
			continue
		}
		if firstSkipped == "" {
			firstSkipped = line
		}
		omitted++
	}
	if omitted == 0 {
		return out
	}
	return finalizeBudgetOmission(out, lines, firstSkipped, omitted, used, maxBytes)
}

func finalizeBudgetOmission(out, lines []string, firstSkipped string, omitted, used, maxBytes int) []string {
	if len(out) == 0 {
		res, rem := fitOversizedFirstLine(lines, omitted, maxBytes)
		if rem > 0 {
			res = append(res, fmt.Sprintf("... (%d more package import entry(ies) omitted; budget=%dB)", rem, maxBytes))
		}
		return res
	}
	if firstSkipped != "" {
		nextOmitted := omitted - 1
		reserveAfter := 0
		if nextOmitted > 0 {
			reserveAfter = 1 + len(fmt.Sprintf("... (%d more package import entry(ies) omitted; budget=%dB)", nextOmitted, maxBytes))
		}
		avail := maxBytes - used - 1 - reserveAfter
		if avail > 96 {
			out = append(out, truncateUTF8Bytes(firstSkipped, avail-3)+"...")
			omitted = nextOmitted
		}
	}
	if omitted > 0 {
		out = append(out, fmt.Sprintf("... (%d more package import entry(ies) omitted; budget=%dB)", omitted, maxBytes))
	}
	return out
}

func fitOversizedFirstLine(lines []string, omitted, maxBytes int) (out []string, remaining int) {
	if len(lines) == 1 {
		if maxBytes > 3 {
			return []string{truncateUTF8Bytes(lines[0], maxBytes-3) + "..."}, 0
		}
		return []string{truncateUTF8Bytes(lines[0], maxBytes)}, 0
	}
	marker := fmt.Sprintf("... (%d more package import entry(ies) omitted; budget=%dB)", omitted-1, maxBytes)
	if maxBytes <= len(marker)+16 {
		return []string{truncateUTF8Bytes(lines[0], maxBytes)}, 0
	}
	avail := maxBytes - len(marker) - 1
	return []string{truncateUTF8Bytes(lines[0], avail-3) + "..."}, omitted - 1
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func kahnBottomUpOrder(sccs [][]string, deps map[string][]string, inDegree map[string]int) []string {
	sccOf := make(map[string]int)
	for id, comp := range sccs {
		for _, d := range comp {
			sccOf[d] = id
		}
	}

	sccDeps := make([]map[int]bool, len(sccs))
	sccRev := make([][]int, len(sccs))
	sccIn := make([]int, len(sccs))
	sccName := make([]string, len(sccs))
	for id, comp := range sccs {
		slices.Sort(comp)
		sccName[id] = comp[0]
		sccDeps[id] = make(map[int]bool)
		for _, d := range comp {
			sccIn[id] += inDegree[d]
		}
	}
	remOut, ready := buildCondensedDAG(sccs, deps, sccOf, sccDeps, sccRev)
	ordered := make([]string, 0, len(sccOf))
	for len(ready) > 0 {
		// Tie-breaker strictly among ready SCCs (remaining_out_degree == 0): (in_degree DESC, dir ASC).
		slices.SortFunc(ready, func(a, b int) int {
			if sccIn[a] != sccIn[b] {
				return sccIn[b] - sccIn[a]
			}
			return strings.Compare(sccName[a], sccName[b])
		})
		cur := ready[0]
		ready = ready[1:]
		ordered = append(ordered, sccs[cur]...)
		for _, parent := range sccRev[cur] {
			remOut[parent]--
			if remOut[parent] == 0 {
				ready = append(ready, parent)
			}
		}
	}
	return ordered
}

func buildCondensedDAG(sccs [][]string, deps map[string][]string, sccOf map[string]int, sccDeps []map[int]bool, sccRev [][]int) (remOut, ready []int) {
	for id, comp := range sccs {
		for _, d := range comp {
			for _, target := range deps[d] {
				tid := sccOf[target]
				if tid != id && !sccDeps[id][tid] {
					sccDeps[id][tid] = true
					sccRev[tid] = append(sccRev[tid], id)
				}
			}
		}
	}
	remOut = make([]int, len(sccs))
	ready = make([]int, 0, len(sccs))
	for id := range sccs {
		remOut[id] = len(sccDeps[id])
		if remOut[id] == 0 {
			ready = append(ready, id)
		}
	}
	return remOut, ready
}

type dirScanSink struct {
	relDir      string
	known       map[string]bool
	seenDisplay map[string]bool
	seenEdge    map[string]bool
}

func newDirScanSink(relDir string, known map[string]bool) *dirScanSink {
	return &dirScanSink{
		relDir:      relDir,
		known:       known,
		seenDisplay: make(map[string]bool),
		seenEdge:    make(map[string]bool),
	}
}

func (k *dirScanSink) addDisplay(target string) {
	if target != "" {
		k.seenDisplay[target] = true
	}
}

func (k *dirScanSink) addTarget(cand string) {
	norm, ok := normSafeRelDir(cand)
	if !ok || norm == k.relDir {
		return
	}
	k.seenDisplay[norm] = true
	if k.known[norm] {
		k.seenEdge[norm] = true
	}
}

func (s *repoScanner) scanDir(relDir string) (displays, edges []string) {
	entries, err := s.readDir(relDir)
	if err != nil {
		return nil, nil
	}

	sink := newDirScanSink(relDir, s.known)
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		lower := strings.ToLower(name)
		if isTestSourceName(lower) {
			continue
		}
		relFile := path.Join(relDir, name)
		switch {
		case strings.HasSuffix(lower, ".go"):
			s.scanGoFile(relFile, sink)
		case isJSExt(lower):
			s.scanJSFile(relFile, sink)
		case strings.HasSuffix(lower, ".py"):
			s.scanPyFile(relFile, sink)
		case strings.HasSuffix(lower, ".rs"):
			s.scanRustFile(relFile, sink)
		}
	}

	return sortedKeys(sink.seenDisplay), sortedKeys(sink.seenEdge)
}

func (s *repoScanner) scanGoFile(relFile string, sink *dirScanSink) {
	data, err := s.readFile(relFile)
	if err != nil {
		return
	}
	parsed, err := parser.ParseFile(s.fset, relFile, data, parser.ImportsOnly)
	if err != nil {
		return
	}
	for _, imp := range parsed.Imports {
		val, unqErr := strconv.Unquote(imp.Path.Value)
		if unqErr != nil || val == "" {
			continue
		}
		isIntra := s.modPath != "" && (val == s.modPath || strings.HasPrefix(val, s.modPath+"/"))
		if !isIntra {
			if boundaryStdlibImports[val] {
				sink.addDisplay(val)
			}
			continue
		}
		after, ok := strings.CutPrefix(val, s.modPath+"/")
		if !ok {
			continue
		}
		if norm, okNorm := normSafeRelDir(after); okNorm && norm != sink.relDir {
			sink.addDisplay(val)
			if s.known[norm] {
				sink.seenEdge[norm] = true
			}
		}
	}
}

func (s *repoScanner) scanJSFile(relFile string, sink *dirScanSink) {
	data, err := s.readFile(relFile)
	if err != nil {
		return
	}
	cleaned := string(stripCommentsPreservingStrings(data, true, false))
	resolve := func(cand string) {
		norm, ok := normSafeRelDir(cand)
		if !ok {
			return
		}
		target := norm
		if !s.known[target] && !s.dirExists(target) {
			parent, okParent := normSafeRelDir(path.Dir(norm))
			if okParent && (s.known[parent] || s.dirExists(parent)) {
				target = parent
			} else {
				return
			}
		}
		sink.addTarget(target)
	}
	for _, spec := range extractJSSpecifiers(cleaned) {
		if strings.HasPrefix(spec, ".") {
			resolve(path.Join(sink.relDir, spec))
			continue
		}
		if target, ok := resolveTSAlias(spec, s.tsAliases); ok {
			resolve(target)
		}
	}
}

func (s *repoScanner) scanPyFile(relFile string, sink *dirScanSink) {
	data, err := s.readFile(relFile)
	if err != nil {
		return
	}
	text := string(data)
	resolveDirect := func(cand string) bool {
		norm, ok := normSafeRelDir(cand)
		if !ok {
			return false
		}
		if s.known[norm] || s.dirExists(norm) {
			sink.addTarget(norm)
			return true
		}
		return false
	}
	for _, m := range pyRelImpPattern.FindAllStringSubmatch(text, -1) {
		target := resolvePyRelativeTarget(m[1], sink.relDir)
		if resolveDirect(target) {
			continue
		}
		if s.fileExists(target + ".py") {
			resolveDirect(path.Dir(target))
		}
	}
	for _, m := range pyAbsImpPattern.FindAllStringSubmatch(text, -1) {
		mod := m[1]
		if mod == "" {
			mod = m[2]
		}
		if mod == "" {
			continue
		}
		asPath := strings.ReplaceAll(mod, ".", "/")
		if resolveDirect(asPath) {
			continue
		}
		if s.fileExists(asPath + ".py") {
			resolveDirect(path.Dir(asPath))
		}
	}
}

func (s *repoScanner) scanRustFile(relFile string, sink *dirScanSink) {
	data, err := s.readFile(relFile)
	if err != nil {
		return
	}
	cleaned := string(stripCommentsPreservingStrings(data, false, false))
	crateRoot := s.findRustCrateRoot(sink.relDir)
	for _, m := range rustCratePattern.FindAllStringSubmatch(cleaned, -1) {
		mod := m[1]
		candidates := []string{
			path.Join(crateRoot, "src", mod),
			path.Join(crateRoot, mod),
		}
		if crateRoot == "." {
			candidates = []string{path.Join("src", mod), mod}
		}
		matched := false
		for _, cand := range candidates {
			norm, ok := normSafeRelDir(cand)
			if !ok {
				continue
			}
			if s.known[norm] || s.dirExists(norm) {
				sink.addTarget(norm)
				matched = true
				break
			}
		}
		if matched {
			continue
		}
		for _, cand := range candidates {
			norm, ok := normSafeRelDir(cand)
			if !ok {
				continue
			}
			if s.fileExists(norm + ".rs") {
				sink.addTarget(path.Dir(norm))
				break
			}
		}
	}
}

func (s *repoScanner) findRustCrateRoot(relDir string) string {
	cur := relDir
	for {
		cargoPath := "Cargo.toml"
		if cur != "." && cur != "" {
			cargoPath = path.Join(cur, "Cargo.toml")
		}
		if s.fileExists(cargoPath) {
			if cur == "" {
				return "."
			}
			return cur
		}
		if cur == "" || cur == "." {
			return "."
		}
		next := path.Dir(cur)
		if next == cur {
			return "."
		}
		cur = next
	}
}

func extractJSSpecifiers(src string) []string {
	matches := jsImportPattern.FindAllStringSubmatch(src, -1)
	if len(matches) == 0 {
		return nil
	}
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		spec := m[1]
		if spec == "" {
			spec = m[2]
		}
		if spec == "" && len(m) > 3 {
			spec = m[3]
		}
		if spec != "" {
			out = append(out, spec)
		}
	}
	return out
}

func resolveTSAlias(spec string, cfg tsAliasConfig) (string, bool) {
	bestLen := -1
	bestPrefix := ""
	bestTarget := ""
	for _, e := range cfg.entries {
		if !e.wildcard {
			if spec == e.pattern {
				return e.target, true
			}
			continue
		}
		if strings.HasPrefix(spec, e.prefix) && (len(e.prefix) > bestLen || (len(e.prefix) == bestLen && e.prefix < bestPrefix)) {
			bestLen = len(e.prefix)
			bestPrefix = e.prefix
			bestTarget = e.target
		}
	}
	if bestLen >= 0 {
		rest := strings.TrimPrefix(spec, bestPrefix)
		if bestTarget == "." {
			return rest, true
		}
		return path.Join(bestTarget, rest), true
	}
	if after, ok := strings.CutPrefix(spec, "@/"); ok {
		return path.Join("src", after), true
	}
	if after, ok := strings.CutPrefix(spec, "~/"); ok {
		return path.Join("src", after), true
	}
	return "", false
}

func (s *repoScanner) readTSPathAliases() tsAliasConfig {
	data, err := s.readFile("tsconfig.json")
	if err != nil {
		return tsAliasConfig{}
	}
	var raw map[string]any
	if err := json.Unmarshal(stripCommentsPreservingStrings(data, false, true), &raw); err != nil {
		return tsAliasConfig{}
	}
	co, ok := raw["compilerOptions"].(map[string]any)
	if !ok {
		return tsAliasConfig{}
	}
	baseURL := ""
	if rawBase, okBase := co["baseUrl"].(string); okBase {
		if cleaned, okClean := normSafeRelDir(rawBase); okClean {
			baseURL = cleaned
		}
	}
	pathsMap, ok := co["paths"].(map[string]any)
	if !ok {
		return tsAliasConfig{}
	}
	entries := make([]tsAliasEntry, 0, len(pathsMap))
	for k, v := range pathsMap {
		arr, okArr := v.([]any)
		if !okArr || len(arr) == 0 {
			continue
		}
		first, okStr := arr[0].(string)
		if !okStr {
			continue
		}
		wildcard := strings.HasSuffix(k, "*")
		prefix := strings.TrimSuffix(k, "*")
		if prefix == "" {
			continue
		}
		rawTarget := strings.TrimSuffix(first, "*")
		joined := rawTarget
		if baseURL != "" && !strings.HasPrefix(rawTarget, "/") {
			joined = path.Join(baseURL, rawTarget)
		}
		if joined == "" {
			joined = "."
		}
		target, okTarget := normSafeRelDir(joined)
		if !okTarget {
			continue
		}
		entries = append(entries, tsAliasEntry{
			pattern:  k,
			prefix:   prefix,
			target:   target,
			wildcard: wildcard,
		})
	}
	return tsAliasConfig{entries: entries}
}

// stripCommentsPreservingStrings strips // and /* ... */ comments outside string literals
// in a single pass. When stripTrailingCommas is true (JSONC), commas immediately preceding
// '}' or ']' outside strings are also dropped in the same pass.
func stripCommentsPreservingStrings(src []byte, allowSingleAndBacktick, stripTrailingCommas bool) []byte {
	out := make([]byte, 0, len(src))
	var quote byte
	for i := 0; i < len(src); i++ {
		if quote != 0 {
			out, i, quote = consumeStringByte(out, src, i, quote)
			continue
		}
		c := src[i]
		if c == '"' || (allowSingleAndBacktick && (c == '\'' || c == '`')) {
			quote = c
			out = append(out, c)
			continue
		}
		if next, skipped := skipComment(src, i); skipped {
			if src[i+1] == '/' && next < len(src) {
				out = append(out, '\n')
			}
			i = next
			continue
		}
		if stripTrailingCommas && (c == '}' || c == ']') {
			out = trimTrailingComma(out)
		}
		out = append(out, c)
	}
	return out
}

func consumeStringByte(out, src []byte, i int, quote byte) (res []byte, nextIdx int, activeQuote byte) {
	c := src[i]
	out = append(out, c)
	if c == '\\' && i+1 < len(src) {
		return append(out, src[i+1]), i + 1, quote
	}
	if c == quote {
		return out, i, 0
	}
	return out, i, quote
}

func skipComment(src []byte, i int) (nextIdx int, skipped bool) {
	if src[i] != '/' || i+1 >= len(src) {
		return i, false
	}
	if src[i+1] == '/' {
		for i < len(src) && src[i] != '\n' {
			i++
		}
		return i, true
	}
	if src[i+1] == '*' {
		i += 2
		for i+1 < len(src) && (src[i] != '*' || src[i+1] != '/') {
			i++
		}
		return i + 1, true
	}
	return i, false
}

func trimTrailingComma(out []byte) []byte {
	j := len(out) - 1
	for j >= 0 && (out[j] == ' ' || out[j] == '\t' || out[j] == '\r' || out[j] == '\n') {
		j--
	}
	if j >= 0 && out[j] == ',' {
		return append(out[:j], out[j+1:]...)
	}
	return out
}

func resolvePyRelativeTarget(spec, relDir string) string {
	dots := 0
	for dots < len(spec) && spec[dots] == '.' {
		dots++
	}
	base := relDir
	for range dots - 1 {
		base = path.Dir(base)
	}
	rest := strings.ReplaceAll(strings.TrimPrefix(spec, strings.Repeat(".", dots)), ".", "/")
	if rest != "" {
		return path.Join(base, rest)
	}
	return base
}

func (s *repoScanner) readGoModName() string {
	data, err := s.readFile("go.mod")
	if err != nil {
		return ""
	}
	inModuleBlock := false
	for line := range strings.SplitSeq(string(data), "\n") {
		code, _, _ := strings.Cut(line, "//")
		fields := strings.Fields(code)
		if len(fields) == 0 {
			continue
		}
		if inModuleBlock {
			if fields[0] == ")" {
				inModuleBlock = false
				continue
			}
			return unquoteGoModToken(fields[0])
		}
		if fields[0] != "module" {
			continue
		}
		if len(fields) >= 2 && fields[1] == "(" {
			inModuleBlock = true
			continue
		}
		if len(fields) >= 2 {
			return unquoteGoModToken(fields[1])
		}
	}
	return ""
}

func unquoteGoModToken(tok string) string {
	if strings.HasPrefix(tok, "\"") || strings.HasPrefix(tok, "`") {
		if unq, err := strconv.Unquote(tok); err == nil {
			return unq
		}
	}
	return tok
}

func isJSExt(lower string) bool {
	return strings.HasSuffix(lower, ".ts") ||
		strings.HasSuffix(lower, ".tsx") ||
		strings.HasSuffix(lower, ".js") ||
		strings.HasSuffix(lower, ".jsx")
}

func isTestSourceName(lower string) bool {
	return strings.HasSuffix(lower, "_test.go") ||
		strings.HasSuffix(lower, "_test.rs") ||
		strings.HasSuffix(lower, "_test.py") ||
		strings.HasPrefix(lower, "test_") && strings.HasSuffix(lower, ".py") ||
		strings.Contains(lower, ".test.") ||
		strings.Contains(lower, ".spec.")
}

func normSafeRelDir(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false
	}
	slashed := strings.ReplaceAll(trimmed, `\`, "/")
	if strings.HasPrefix(slashed, "/") {
		return "", false
	}
	cleaned := path.Clean(slashed)
	cleaned = strings.TrimPrefix(cleaned, "./")
	if cleaned == "" || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", false
	}
	return cleaned, true
}

func normSafeRelPath(raw string) (string, bool) {
	return normSafeRelDir(raw)
}

func sortedKeys(m map[string]bool) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
