package ctxpack

import (
	"go/ast"
	"path"
	"strings"

	"github.com/hryang/code-review/internal/diffpack"
)

func classifyFileCategory(relPath string, isGo bool) fileDependencyCategory {
	if isGo {
		return categoryASTSource
	}
	if isSelfContainedArtifact(relPath) {
		return categorySelfContained
	}
	return categoryNonASTSource
}

// isSelfContainedArtifact reports whether relPath is a documentation,
// configuration, or manifest artifact with no callable cross-file symbols.
func isSelfContainedArtifact(relPath string) bool {
	norm := diffpack.NormalizeRepoPath(relPath)
	if norm == "" || diffpack.IsLockfilePath(norm) {
		return false
	}
	if diffpack.IsManifestPath(norm) {
		return true
	}
	switch strings.ToLower(path.Ext(norm)) {
	case ".md", ".txt", ".rst", ".yaml", ".yml", ".json", ".toml":
		return true
	default:
		return false
	}
}

// computeAddedGoExternalRefs returns the set of newly added Go files whose
// exported declarations are referenced by a Go file outside the shard. Such
// files fail closed to Complete=false because the external reference is not
// inlined in the shard context pack.
func computeAddedGoExternalRefsWithIndex(idx *snapshotIndex, states []*sourceFileState) map[string]bool {
	if idx == nil || idx.src == nil {
		return nil
	}
	hasAddedGo := false
	for i := range states {
		st := states[i]
		if st.diff.Status == "A" && st.isGo && st.goInfo != nil && !st.readFailed && !st.generated {
			hasAddedGo = true
			break
		}
	}
	if !hasAddedGo {
		return nil
	}
	idx.ensureLoaded()
	if len(idx.goFiles) == 0 {
		return nil
	}
	inShard := statesByPath(states)
	refs := make(map[string]bool)
	for i := range states {
		st := states[i]
		if st.diff.Status != "A" || !st.isGo || st.goInfo == nil || st.readFailed || st.generated {
			continue
		}
		if addedGoFileExternallyReferenced(idx, st, inShard) {
			refs[st.diff.Path] = true
		}
	}
	if len(refs) == 0 {
		return nil
	}
	return refs
}

func addedGoFileExternallyReferenced(
	idx *snapshotIndex,
	st *sourceFileState,
	inShard map[string]*sourceFileState,
) bool {
	defDir := path.Dir(st.diff.Path)
	for i := range st.goInfo.Decls {
		decl := &st.goInfo.Decls[i]
		names := decl.Names
		if len(names) == 0 {
			names = []string{decl.Name}
		}
		for _, name := range names {
			if !ast.IsExported(name) {
				continue
			}
			ch := &contractChange{
				Path:       st.diff.Path,
				DefDir:     defDir,
				Symbol:     declSymbol(decl),
				SearchName: name,
				ChangeKind: SymbolChangeAdded,
				IsMethod:   decl.Kind == declKindMethod,
				Contract:   true,
			}
			for _, site := range idx.findCallerSites(ch, inShard) {
				if site.Path == st.diff.Path {
					continue
				}
				if _, ok := inShard[site.Path]; ok {
					continue
				}
				return true
			}
		}
	}
	return false
}
