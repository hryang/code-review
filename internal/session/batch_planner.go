package session

import (
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/depgraph"
)

const (
	overviewMaxBytes   = 4096
	batchStatusCurrent = "current_batch"
)

var (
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

// buildSourcePackageOrder delegates to depgraph.BuildGraph for Tarjan SCC
// condensation + Kahn bottom-up peel across ALL source packages without truncation.
func buildSourcePackageOrder(repoRoot string, srcDirSet map[string]bool, plan *BatchPlan) []string {
	g := depgraph.BuildGraph(repoRoot, srcDirSet)
	plan.PkgDeps = g.Deps
	plan.PkgRevDep = g.RevDeps
	plan.IsLeafPkg = g.IsLeaf
	return g.Ordered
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
	keep := selectOverviewKeepDirs(plan, stats, dirs)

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

func selectOverviewKeepDirs(plan *BatchPlan, stats map[string]overviewPkgStat, dirs []string) map[string]bool {
	keep := make(map[string]bool)
	hasCurrent := false
	for _, d := range dirs {
		if stats[d].status != batchStatusCurrent {
			continue
		}
		hasCurrent = true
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
	// In holistic_final (no current_batch), preserve directories participating in
	// multi-package dependency edges so topology survives >4 KiB overview folding.
	if !hasCurrent && plan != nil {
		for _, d := range dirs {
			if len(plan.PkgDeps[d]) > 0 || len(plan.PkgRevDep[d]) > 0 {
				keep[d] = true
			}
		}
	}
	return keep
}
