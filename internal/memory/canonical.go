// Package memory discovers canonical repository documentation and manages
// scoped Precedents and human-gated candidate drafts under CR_HOME statefs.
package memory

import (
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// CanonicalDocs lists repository-relative paths of discovered canonical docs.
// Missing files are silently omitted and never cause an error.
type CanonicalDocs struct {
	Glossary              string   `json:"glossary,omitempty"`
	CodingStandards       string   `json:"coding_standards,omitempty"`
	Contributing          string   `json:"contributing,omitempty"`
	Agents                string   `json:"agents,omitempty"`
	Claude                string   `json:"claude,omitempty"`
	ADRs                  []string `json:"adrs,omitempty"`
	Readme                string   `json:"readme,omitempty"`
	ArchitectureBlueprint string   `json:"architecture_blueprint,omitempty"`
	ScopedInstructions    []string `json:"scoped_instructions,omitempty"`
}

// HasExplicitStandards reports whether the repository declares at least one
// explicit standards/governance document. README, CONTRIBUTING, and the
// architecture blueprint are intentionally excluded.
func (d *CanonicalDocs) HasExplicitStandards() bool {
	if d == nil {
		return false
	}
	return d.CodingStandards != "" || d.Agents != "" || d.Claude != "" || d.Glossary != "" || len(d.ADRs) > 0 || len(d.ScopedInstructions) > 0
}

// All returns all discovered canonical document paths in priority order.
func (d *CanonicalDocs) All() []string {
	var paths []string
	for _, p := range []string{
		d.Glossary,
		d.CodingStandards,
		d.Contributing,
		d.Agents,
		d.Claude,
		d.ArchitectureBlueprint,
	} {
		if p != "" {
			paths = append(paths, p)
		}
	}
	paths = append(paths, d.ADRs...)
	if d.Readme != "" {
		paths = append(paths, d.Readme)
	}
	return paths
}

// DiscoverCanonicalDocs silently probes repoRoot for known canonical governance
// documents (GLOSSARY.md, CODING_STANDARDS.md, CONTRIBUTING.md, AGENTS.md,
// CLAUDE.md, docs/adr/*.md, README.md, and docs/architecture-blueprint.md).
func DiscoverCanonicalDocs(repoRoot string) CanonicalDocs {
	var docs CanonicalDocs
	if strings.TrimSpace(repoRoot) == "" {
		return docs
	}

	root := filepath.Clean(repoRoot)
	docs.Glossary = existingFileRel(root, "GLOSSARY.md")
	docs.CodingStandards = existingFileRel(root, "CODING_STANDARDS.md")
	docs.Contributing = existingFileRel(root, "CONTRIBUTING.md")
	docs.Agents = existingFileRel(root, "AGENTS.md")
	docs.Claude = existingFileRel(root, "CLAUDE.md")
	docs.Readme = existingFileRel(root, "README.md")
	docs.ArchitectureBlueprint = existingFileRel(root, "docs/architecture-blueprint.md")
	docs.ADRs = discoverADRs(root)

	return docs
}

func existingFileRel(repoRoot, relPath string) string {
	fullPath := filepath.Clean(filepath.Join(repoRoot, filepath.FromSlash(relPath)))
	info, err := os.Stat(fullPath)
	if err != nil || info.IsDir() {
		return ""
	}
	return relPath
}

func discoverADRs(repoRoot string) []string {
	adrDir := filepath.Clean(filepath.Join(repoRoot, "docs", "adr"))
	entries, err := os.ReadDir(adrDir)
	if err != nil {
		return nil
	}

	var adrs []string
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasSuffix(name, ".md") {
			continue
		}
		adrs = append(adrs, "docs/adr/"+name)
	}
	slices.Sort(adrs)
	return adrs
}

var (
	scopedInstructionNames = []string{"AGENTS.override.md", "AGENTS.md", "CLAUDE.md"}
	ignoredScopedDirs      = map[string]bool{
		"testdata":     true,
		"fixtures":     true,
		"__fixtures__": true,
		"mocks":        true,
		"__mocks__":    true,
		"vendor":       true,
		"node_modules": true,
	}
)

// DiscoverScopedInstructions probes ancestor directories of changedFiles
// (excluding the repository root and test/fixture/vendor subtrees) for
// AGENTS.override.md, AGENTS.md, and CLAUDE.md, ordered deepest-first with
// AGENTS.override.md before AGENTS.md before CLAUDE.md within each directory.
func DiscoverScopedInstructions(src fs.FS, repoRoot string, changedFiles []string) []string {
	if len(changedFiles) == 0 {
		return nil
	}
	dirSet := make(map[string]bool)
	for _, raw := range changedFiles {
		norm := path.Clean(strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/"))
		norm = strings.TrimPrefix(norm, "./")
		norm = strings.TrimPrefix(norm, "/")
		if norm == "" || norm == "." || strings.HasPrefix(norm, "../") {
			continue
		}
		dir := path.Dir(norm)
		for dir != "." && dir != "/" && dir != "" {
			if !hasIgnoredScopedSegment(dir) {
				dirSet[dir] = true
			}
			next := path.Dir(dir)
			if next == dir {
				break
			}
			dir = next
		}
	}
	dirs := make([]string, 0, len(dirSet))
	for dir := range dirSet {
		dirs = append(dirs, dir)
	}
	slices.SortFunc(dirs, func(a, b string) int {
		da := strings.Count(a, "/")
		db := strings.Count(b, "/")
		if da != db {
			return db - da
		}
		return strings.Compare(a, b)
	})

	var found []string
	for _, dir := range dirs {
		for _, name := range scopedInstructionNames {
			rel := path.Join(dir, name)
			if scopedFileExists(src, repoRoot, rel) {
				found = append(found, rel)
			}
		}
	}
	return found
}

func hasIgnoredScopedSegment(dir string) bool {
	for seg := range strings.SplitSeq(dir, "/") {
		if ignoredScopedDirs[strings.ToLower(seg)] {
			return true
		}
	}
	return false
}

func scopedFileExists(src fs.FS, repoRoot, rel string) bool {
	if src != nil {
		info, err := fs.Stat(src, rel)
		return err == nil && info != nil && !info.IsDir()
	}
	if strings.TrimSpace(repoRoot) == "" {
		return false
	}
	return existingFileRel(filepath.Clean(repoRoot), rel) != ""
}
