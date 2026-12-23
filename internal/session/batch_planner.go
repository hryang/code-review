package session

import (
	"encoding/json"
	"fmt"
	"go/parser"
	"go/token"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/hryang/code-review/internal/config"
)

const (
	overviewMaxBytes   = 4096
	batchStatusCurrent = "current_batch"
)

var (
	jsImportPattern   = regexp.MustCompile(`(?m)(?:(?:import|export)\s+(?:[^'"]*from\s+)?['"]([^'"]+)['"]|require\(\s*['"]([^'"]+)['"]\s*\)|import\(\s*['"]([^'"]+)['"]\s*\))`)
	pyRelImpPattern   = regexp.MustCompile(`(?m)^from\s+(\.+[a-zA-Z0-9_.]*)\s+import\b`)
	rustCratePattern  = regexp.MustCompile(`(?m)\buse\s+crate::([a-zA-Z0-9_]+)`)
	tier0DocBasenames = map[string]bool{
		"glossary.md":         true,
		"coding_standards.md": true,
		"contributing.md":     true,
		"agents.md":           true,
		"claude.md":           true,
	}
	tierKRootConfigs = map[string]bool{
		"makefile":            true,
		"go.mod":              true,
		"go.sum":              true,
		"go.work":             true,
		"package.json":        true,
		"package-lock.json":   true,
		"pnpm-lock.yaml":      true,
		"yarn.lock":           true,
		"cargo.toml":          true,
		"cargo.lock":          true,
		"pyproject.toml":      true,
		"poetry.lock":         true,
		"uv.lock":             true,
		"dockerfile":          true,
		"docker-compose.yml":  true,
		"docker-compose.yaml": true,
		"turbo.json":          true,
		"pnpm-workspace.yaml": true,
	}
)

// PlannedBatch holds one ordered batch of cohesive units scheduled for package_batch review.
type PlannedBatch struct {
	Files []PendingFile
	Lines int
}

// BatchPlan captures the full bottom-up Kahn-sorted batch plan and package graph metadata.
type BatchPlan struct {
	Batches   []PlannedBatch
	PkgTier   map[string]int
	IsLeafPkg map[string]bool
	PkgDeps   map[string][]string
	PkgRevDep map[string][]string
}

type cohesiveUnit struct {
	key   string
	dir   string
	tier  int
	files []PendingFile
	lines int
}

// PlanBatches groups pending files into cohesive implementation+test units, sorts
// source packages bottom-up using Tarjan SCC condensation + Kahn topological peel
// (zero truncation cap), and greedily packs batches within cfg thresholds.
func PlanBatches(repoRoot string, pending []PendingFile, cfg config.SessionConfig) BatchPlan {
	plan := BatchPlan{
		PkgTier:   make(map[string]int),
		IsLeafPkg: make(map[string]bool),
		PkgDeps:   make(map[string][]string),
		PkgRevDep: make(map[string][]string),
	}
	if len(pending) == 0 {
		return plan
	}

	units := buildCohesiveUnits(pending)
	srcDirSet := make(map[string]bool)
	for i := range units {
		if units[i].tier == 1 {
			srcDirSet[units[i].dir] = true
		}
	}

	orderedDirs := buildSourcePackageOrder(repoRoot, srcDirSet, &plan)
	dirOrderIdx := make(map[string]int, len(orderedDirs))
	for i, d := range orderedDirs {
		dirOrderIdx[d] = i
		plan.PkgTier[d] = 1
	}

	for i := range units {
		u := &units[i]
		if u.tier != 0 && u.tier != 2 {
			continue
		}
		// On mixed-tier dirs (e.g. '.' with AGENTS.md + Makefile), keep lower tier (0 beats 2).
		if prev, exists := plan.PkgTier[u.dir]; !exists || u.tier < prev {
			plan.PkgTier[u.dir] = u.tier
		}
	}

	slices.SortFunc(units, func(a, b cohesiveUnit) int {
		if a.tier != b.tier {
			return a.tier - b.tier
		}
		if a.tier == 1 {
			if dirOrderIdx[a.dir] != dirOrderIdx[b.dir] {
				return dirOrderIdx[a.dir] - dirOrderIdx[b.dir]
			}
		}
		if a.dir != b.dir {
			return strings.Compare(a.dir, b.dir)
		}
		return strings.Compare(a.key, b.key)
	})

	maxFiles := max(1, cfg.BatchMaxFiles)
	maxLines := max(1, cfg.BatchMaxLines)
	plan.Batches = packCohesiveUnits(units, maxFiles, maxLines)
	return plan
}

func buildCohesiveUnits(pending []PendingFile) []cohesiveUnit {
	groups := make(map[string]*cohesiveUnit)
	for i := range pending {
		pf := pending[i]
		dir := path.Dir(pf.Path)
		stem := cohesiveStem(pf.Path)
		key := dir + "::" + stem
		tier := classifyPathTier(pf.Path)
		u := groups[key]
		if u == nil {
			u = &cohesiveUnit{
				key:  key,
				dir:  dir,
				tier: tier,
			}
			groups[key] = u
		} else if tier < u.tier {
			u.tier = tier
		}
		u.files = append(u.files, pf)
		u.lines += pf.Lines
	}

	out := make([]cohesiveUnit, 0, len(groups))
	for _, u := range groups {
		slices.SortFunc(u.files, func(a, b PendingFile) int {
			return strings.Compare(a.Path, b.Path)
		})
		out = append(out, *u)
	}
	return out
}

func packCohesiveUnits(units []cohesiveUnit, maxFiles, maxLines int) []PlannedBatch {
	var batches []PlannedBatch
	var cur PlannedBatch
	for i := range units {
		u := &units[i]
		wouldExceed := len(cur.Files) > 0 && (len(cur.Files)+len(u.files) > maxFiles || cur.Lines+u.lines > maxLines)
		if wouldExceed {
			batches = append(batches, cur)
			cur = PlannedBatch{}
		}
		cur.Files = append(cur.Files, u.files...)
		cur.Lines += u.lines
	}
	if len(cur.Files) > 0 {
		batches = append(batches, cur)
	}
	return batches
}

func cohesiveStem(relPath string) string {
	base := strings.ToLower(path.Base(relPath))
	switch {
	case strings.HasSuffix(base, "_test.go"):
		return strings.TrimSuffix(base, "_test.go")
	case strings.HasSuffix(base, "_test.rs"):
		return strings.TrimSuffix(base, "_test.rs")
	case strings.HasPrefix(base, "test_") && strings.HasSuffix(base, ".py"):
		return strings.TrimSuffix(strings.TrimPrefix(base, "test_"), ".py")
	case strings.HasSuffix(base, ".test.ts"), strings.HasSuffix(base, ".spec.ts"):
		return base[:len(base)-len(".test.ts")]
	case strings.HasSuffix(base, ".test.tsx"), strings.HasSuffix(base, ".spec.tsx"):
		return base[:len(base)-len(".test.tsx")]
	case strings.HasSuffix(base, ".test.js"), strings.HasSuffix(base, ".spec.js"):
		return base[:len(base)-len(".test.js")]
	case strings.HasSuffix(base, ".test.jsx"), strings.HasSuffix(base, ".spec.jsx"):
		return base[:len(base)-len(".test.jsx")]
	default:
		ext := path.Ext(base)
		return strings.TrimSuffix(base, ext)
	}
}

func classifyPathTier(relPath string) int {
	norm := strings.TrimPrefix(path.Clean(strings.ReplaceAll(relPath, `\`, "/")), "./")
	lower := strings.ToLower(norm)
	base := path.Base(lower)
	dir := path.Dir(lower)

	if tier0DocBasenames[base] ||
		strings.HasPrefix(lower, "docs/adr/") ||
		strings.HasPrefix(lower, "docs/specs/") ||
		strings.HasPrefix(lower, "docs/agents/") ||
		strings.HasPrefix(lower, "rfcs/") ||
		strings.HasPrefix(lower, "design/") ||
		lower == "docs/architecture-blueprint.md" {
		return 0
	}
	if strings.HasPrefix(lower, "cmd/") ||
		strings.HasPrefix(lower, "internal/cli/") ||
		strings.HasPrefix(lower, ".github/") ||
		tierKRootConfigs[base] ||
		(dir == "." && (strings.HasPrefix(base, ".") || strings.HasSuffix(base, ".yml") || strings.HasSuffix(base, ".yaml") || strings.HasSuffix(base, ".toml") || strings.HasSuffix(base, ".json"))) {
		return 2
	}
	return 1
}

// buildSourcePackageOrder executes Tarjan SCC condensation + Kahn bottom-up peel
// across ALL source packages without any truncation cap.
func buildSourcePackageOrder(repoRoot string, srcDirSet map[string]bool, plan *BatchPlan) []string {
	if len(srcDirSet) == 0 {
		return nil
	}
	dirs := make([]string, 0, len(srcDirSet))
	for d := range srcDirSet {
		dirs = append(dirs, d)
	}
	slices.Sort(dirs)

	modPath := readGoModName(repoRoot)
	tsAliases := readTSPathAliases(repoRoot)
	deps := make(map[string][]string, len(dirs))
	revDeps := make(map[string][]string, len(dirs))
	inDegree := make(map[string]int, len(dirs))
	outDegree := make(map[string]int, len(dirs))

	for _, dir := range dirs {
		rawDeps := scanDirIntraRepoDeps(repoRoot, dir, modPath, tsAliases, srcDirSet)
		deps[dir] = rawDeps
		outDegree[dir] = len(rawDeps)
		for _, dep := range rawDeps {
			revDeps[dep] = append(revDeps[dep], dir)
			inDegree[dep]++
		}
	}
	for dep := range revDeps {
		slices.Sort(revDeps[dep])
	}
	plan.PkgDeps = deps
	plan.PkgRevDep = revDeps

	for _, dir := range dirs {
		if inDegree[dir] > 0 && outDegree[dir] == 0 {
			plan.IsLeafPkg[dir] = true
		}
	}

	sccs := tarjanSCC(dirs, deps)
	return kahnBottomUpOrder(sccs, deps, inDegree)
}

func kahnBottomUpOrder(sccs [][]string, deps map[string][]string, inDegree map[string]int) []string {
	sccOf := make(map[string]int)
	for id, comp := range sccs {
		for _, d := range comp {
			sccOf[d] = id
		}
	}

	// Build condensed DAG: remOut[sccA] = count of distinct SCCs that sccA depends on (not yet emitted).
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

func tarjanSCC(nodes []string, adj map[string][]string) [][]string {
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

func scanDirIntraRepoDeps(repoRoot, relDir, modPath string, tsAliases map[string]string, known map[string]bool) []string {
	if strings.TrimSpace(repoRoot) == "" {
		return nil
	}
	fullDir := filepath.Join(filepath.Clean(repoRoot), filepath.FromSlash(relDir))
	entries, err := os.ReadDir(fullDir)
	if err != nil {
		return nil
	}

	fset := token.NewFileSet()
	seen := make(map[string]bool)
	add := func(target string) {
		norm := strings.TrimPrefix(path.Clean(target), "./")
		if norm != relDir && known[norm] && !seen[norm] {
			seen[norm] = true
		}
	}

	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		lower := strings.ToLower(name)
		filePath := filepath.Join(fullDir, name)
		switch {
		case strings.HasSuffix(lower, ".go") && !strings.HasSuffix(lower, "_test.go"):
			scanGoImports(fset, filePath, modPath, add)
		case strings.HasSuffix(lower, ".ts") || strings.HasSuffix(lower, ".tsx") || strings.HasSuffix(lower, ".js") || strings.HasSuffix(lower, ".jsx"):
			scanJSImports(filePath, relDir, tsAliases, known, add)
		case strings.HasSuffix(lower, ".py"):
			scanPyImports(filePath, relDir, add)
		case strings.HasSuffix(lower, ".rs"):
			scanRustImports(filePath, known, add)
		}
	}

	deps := make([]string, 0, len(seen))
	for d := range seen {
		deps = append(deps, d)
	}
	slices.Sort(deps)
	return deps
}

func scanGoImports(fset *token.FileSet, filePath, modPath string, add func(string)) {
	if modPath == "" {
		return
	}
	parsed, err := parser.ParseFile(fset, filePath, nil, parser.ImportsOnly)
	if err != nil {
		return
	}
	for _, imp := range parsed.Imports {
		val, unqErr := strconv.Unquote(imp.Path.Value)
		if unqErr != nil {
			continue
		}
		if after, ok := strings.CutPrefix(val, modPath+"/"); ok {
			add(after)
		}
	}
}

func scanJSImports(filePath, relDir string, tsAliases map[string]string, known map[string]bool, add func(string)) {
	data, err := os.ReadFile(filepath.Clean(filePath))
	if err != nil {
		return
	}
	addCand := func(cand string) {
		norm := strings.TrimPrefix(path.Clean(cand), "./")
		if known[norm] {
			add(norm)
		} else {
			add(path.Dir(norm))
		}
	}
	for _, m := range jsImportPattern.FindAllStringSubmatch(string(data), -1) {
		spec := m[1]
		if spec == "" {
			spec = m[2]
		}
		if spec == "" && len(m) > 3 {
			spec = m[3]
		}
		if spec == "" {
			continue
		}
		if strings.HasPrefix(spec, ".") {
			addCand(path.Join(relDir, spec))
			continue
		}
		if target, ok := resolveTSAlias(spec, tsAliases); ok {
			addCand(target)
		}
	}
}

func resolveTSAlias(spec string, aliases map[string]string) (string, bool) {
	bestPrefix := ""
	bestTarget := ""
	for prefix, target := range aliases {
		if strings.HasPrefix(spec, prefix) && (len(prefix) > len(bestPrefix) || (len(prefix) == len(bestPrefix) && prefix < bestPrefix)) {
			bestPrefix = prefix
			bestTarget = target
		}
	}
	if bestPrefix != "" {
		return path.Join(bestTarget, strings.TrimPrefix(spec, bestPrefix)), true
	}
	if after, ok := strings.CutPrefix(spec, "@/"); ok {
		return path.Join("src", after), true
	}
	if after, ok := strings.CutPrefix(spec, "~/"); ok {
		return path.Join("src", after), true
	}
	return "", false
}

func readTSPathAliases(repoRoot string) map[string]string {
	if strings.TrimSpace(repoRoot) == "" {
		return nil
	}
	data, err := os.ReadFile(filepath.Clean(filepath.Join(repoRoot, "tsconfig.json")))
	if err != nil {
		return nil
	}
	var raw map[string]any
	if err := json.Unmarshal(stripJSONC(data), &raw); err != nil {
		return nil
	}
	co, ok := raw["compilerOptions"].(map[string]any)
	if !ok {
		return nil
	}
	pathsMap, ok := co["paths"].(map[string]any)
	if !ok {
		return nil
	}
	out := make(map[string]string, len(pathsMap))
	for k, v := range pathsMap {
		arr, ok := v.([]any)
		if !ok || len(arr) == 0 {
			continue
		}
		first, ok := arr[0].(string)
		if !ok {
			continue
		}
		prefix := strings.TrimSuffix(k, "*")
		target := strings.TrimPrefix(strings.TrimSuffix(first, "*"), "./")
		if prefix != "" && target != "" {
			out[prefix] = target
		}
	}
	return out
}

func stripJSONC(src []byte) []byte {
	var out []byte
	inStr := false
	for i := 0; i < len(src); i++ {
		if inStr {
			out, i, inStr = consumeJSONStringByte(out, src, i)
			continue
		}
		if src[i] == '"' {
			inStr = true
			out = append(out, src[i])
			continue
		}
		if next, skipped := skipJSONComment(src, i); skipped {
			if src[i+1] == '/' && next < len(src) {
				out = append(out, '\n')
			}
			i = next
			continue
		}
		out = append(out, src[i])
	}
	return stripTrailingCommas(out)
}

func consumeJSONStringByte(out, src []byte, i int) (res []byte, nextIdx int, stillInStr bool) {
	c := src[i]
	out = append(out, c)
	if c == '\\' && i+1 < len(src) {
		return append(out, src[i+1]), i + 1, true
	}
	return out, i, c != '"'
}

func skipJSONComment(src []byte, i int) (nextIdx int, skipped bool) {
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

func stripTrailingCommas(src []byte) []byte {
	out := make([]byte, 0, len(src))
	inStr := false
	for i := 0; i < len(src); i++ {
		c := src[i]
		if inStr {
			out = append(out, c)
			if c == '\\' && i+1 < len(src) {
				i++
				out = append(out, src[i])
			} else if c == '"' {
				inStr = false
			}
			continue
		}
		if c == '"' {
			inStr = true
			out = append(out, c)
			continue
		}
		if c == ',' {
			j := i + 1
			for j < len(src) && (src[j] == ' ' || src[j] == '\t' || src[j] == '\r' || src[j] == '\n') {
				j++
			}
			if j < len(src) && (src[j] == '}' || src[j] == ']') {
				continue
			}
		}
		out = append(out, c)
	}
	return out
}

func scanPyImports(filePath, relDir string, add func(string)) {
	data, err := os.ReadFile(filepath.Clean(filePath))
	if err != nil {
		return
	}
	for _, m := range pyRelImpPattern.FindAllStringSubmatch(string(data), -1) {
		dots := 0
		for dots < len(m[1]) && m[1][dots] == '.' {
			dots++
		}
		base := relDir
		for range dots - 1 {
			base = path.Dir(base)
		}
		rest := strings.ReplaceAll(strings.TrimPrefix(m[1], strings.Repeat(".", dots)), ".", "/")
		if rest != "" {
			add(path.Join(base, rest))
		} else {
			add(base)
		}
	}
}

func scanRustImports(filePath string, known map[string]bool, add func(string)) {
	data, err := os.ReadFile(filepath.Clean(filePath))
	if err != nil {
		return
	}
	for _, m := range rustCratePattern.FindAllStringSubmatch(string(data), -1) {
		mod := m[1]
		for k := range known {
			if path.Base(k) == mod {
				add(k)
			}
		}
	}
}

func readGoModName(repoRoot string) string {
	data, err := os.ReadFile(filepath.Clean(filepath.Join(repoRoot, "go.mod")))
	if err != nil {
		return ""
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		trimmed := strings.TrimSpace(line)
		if after, ok := strings.CutPrefix(trimmed, "module "); ok {
			return strings.TrimSpace(after)
		}
	}
	return ""
}

// FormatGlobalChangeOverview renders a <= 4,096-byte package-level bird's-eye view.
// When exceeding 4 KiB, it preserves current_batch packages and direct DAG neighbors
// verbatim while folding distant packages by top-level directory summary lines.
type overviewPkgStat struct {
	dir     string
	status  string
	files   int
	added   int
	deleted int
}

func (s overviewPkgStat) formatLine() string {
	if s.added == 0 && s.deleted == 0 {
		return fmt.Sprintf("- [%s] %s (%d files)", s.status, s.dir, s.files)
	}
	return fmt.Sprintf("- [%s] %s (%d files, +%d/-%d)", s.status, s.dir, s.files, s.added, s.deleted)
}

func FormatGlobalChangeOverview(
	plan *BatchPlan,
	curBatchFiles map[string]bool,
	cleanPaths map[string]bool,
	pendingByPath map[string]PendingFile,
) string {
	stats, dirs := collectOverviewPkgStats(curBatchFiles, cleanPaths, pendingByPath)

	var full strings.Builder
	full.WriteString("<cr_global_change_overview>\n")
	for _, d := range dirs {
		full.WriteString(stats[d].formatLine())
		full.WriteByte('\n')
	}
	full.WriteString("</cr_global_change_overview>\n")
	if full.Len() <= overviewMaxBytes {
		return full.String()
	}
	return foldGlobalOverview(plan, stats, dirs)
}

func collectOverviewPkgStats(curBatchFiles, cleanPaths map[string]bool, pendingByPath map[string]PendingFile) (stats map[string]overviewPkgStat, dirs []string) {
	stats = make(map[string]overviewPkgStat)
	update := func(dir string, fn func(*overviewPkgStat)) {
		s, ok := stats[dir]
		if !ok {
			s = overviewPkgStat{dir: dir, status: "approved"}
		}
		fn(&s)
		stats[dir] = s
	}
	for p := range cleanPaths {
		update(path.Dir(p), func(s *overviewPkgStat) { s.files++ })
	}
	for p := range pendingByPath {
		pf := pendingByPath[p]
		update(path.Dir(p), func(s *overviewPkgStat) {
			s.files++
			s.added += pf.Diff.TotalAdded
			s.deleted += pf.Diff.TotalDeleted
			if curBatchFiles[p] {
				s.status = batchStatusCurrent
			} else if s.status != batchStatusCurrent {
				s.status = "pending"
			}
		})
	}
	dirs = make([]string, 0, len(stats))
	for d := range stats {
		dirs = append(dirs, d)
	}
	slices.Sort(dirs)
	return stats, dirs
}

// BuildFullPackageGraph builds intra-repo dependency edges across all given paths
// (both approved and pending) so overview folding preserves direct approved neighbors.
func BuildFullPackageGraph(repoRoot string, cleanPaths map[string]bool, pendingByPath map[string]PendingFile) BatchPlan {
	dirSet := make(map[string]bool, len(cleanPaths)+len(pendingByPath))
	for p := range cleanPaths {
		if classifyPathTier(p) == 1 {
			dirSet[path.Dir(p)] = true
		}
	}
	for p := range pendingByPath {
		if classifyPathTier(p) == 1 {
			dirSet[path.Dir(p)] = true
		}
	}
	plan := BatchPlan{
		PkgTier:   make(map[string]int),
		IsLeafPkg: make(map[string]bool),
		PkgDeps:   make(map[string][]string),
		PkgRevDep: make(map[string][]string),
	}
	buildSourcePackageOrder(repoRoot, dirSet, &plan)
	return plan
}

func foldGlobalOverview(plan *BatchPlan, stats map[string]overviewPkgStat, dirs []string) string {
	keep := make(map[string]bool)
	for _, d := range dirs {
		if stats[d].status != batchStatusCurrent {
			continue
		}
		keep[d] = true
		if plan == nil {
			continue
		}
		for _, dep := range plan.PkgDeps[d] {
			keep[dep] = true
		}
		for _, rev := range plan.PkgRevDep[d] {
			keep[rev] = true
		}
	}

	const closeTag = "</cr_global_change_overview>\n"
	type foldBucket struct {
		top    string
		status string
		pkgs   int
		files  int
	}
	folded := make(map[string]foldBucket)
	keptLines := make([]string, 0, len(keep))
	for _, d := range dirs {
		s := stats[d]
		if keep[d] {
			keptLines = append(keptLines, s.formatLine()+"\n")
			continue
		}
		top := groupPrefixForDir(d)
		if top == "." {
			top = d
		}
		key := s.status + "::" + top
		fb, ok := folded[key]
		if !ok {
			fb = foldBucket{top: top, status: s.status}
		}
		fb.pkgs++
		fb.files += s.files
		folded[key] = fb
	}

	var b strings.Builder
	b.WriteString("<cr_global_change_overview>\n")
	keptOmitted := 0
	for _, line := range keptLines {
		if b.Len()+len(line)+len(closeTag)+len("... (999 more packages omitted)\n") > overviewMaxBytes {
			keptOmitted++
			continue
		}
		b.WriteString(line)
	}
	if keptOmitted > 0 {
		_, _ = fmt.Fprintf(&b, "... (%d more packages omitted)\n", keptOmitted)
	}
	foldKeys := make([]string, 0, len(folded))
	for k := range folded {
		foldKeys = append(foldKeys, k)
	}
	slices.Sort(foldKeys)
	const omitReserve = len("... (999 more directory buckets omitted)\n")
	foldOmitted := 0
	for i, k := range foldKeys {
		fb := folded[k]
		line := fmt.Sprintf("- [%s] %s/* (%d packages, %d files)\n", fb.status, fb.top, fb.pkgs, fb.files)
		if b.Len()+len(line)+len(closeTag)+omitReserve > overviewMaxBytes {
			foldOmitted = len(foldKeys) - i
			break
		}
		b.WriteString(line)
	}
	if foldOmitted > 0 {
		_, _ = fmt.Fprintf(&b, "... (%d more directory buckets omitted)\n", foldOmitted)
	}
	b.WriteString(closeTag)
	return b.String()
}
