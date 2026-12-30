package lens

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"

	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/statefs"
)

// MaterializeAssets prepares read-only asset directories (ReadOnlyDirs) for a resolved lens.
// Vendored lenses are idempotently extracted under <cacheRoot>/<lens.ID>/.
// Repo and external lenses mount their existing directories directly without copying.
func MaterializeAssets(cacheRoot string, lens *ResolvedLens) ([]string, error) {
	if lens == nil {
		return nil, errors.New("resolved lens must not be nil")
	}

	switch lens.ResolvedSource {
	case protocol.LensResolvedNativeCmd:
		return nil, nil
	case protocol.LensResolvedRepo, protocol.LensResolvedExternal:
		return uniqueDirs(lens.ExternalDir, lens.CompanionDirs), nil
	case protocol.LensResolvedVendored:
		if cacheRoot == "" {
			return nil, fmt.Errorf("lens %q: cacheRoot must not be empty for vendored materialization", lens.ID)
		}
		targetDir, err := materializeVendoredDir(cacheRoot, lens)
		if err != nil {
			return nil, err
		}
		return []string{targetDir}, nil
	default:
		return nil, fmt.Errorf("lens %q: unsupported resolved_source %q", lens.ID, lens.ResolvedSource)
	}
}

func uniqueDirs(primary string, companions []string) []string {
	seen := make(map[string]bool, 1+len(companions))
	dirs := make([]string, 0, 1+len(companions))
	add := func(dir string) {
		if dir == "" {
			return
		}
		cleaned := filepath.Clean(dir)
		if !seen[cleaned] {
			seen[cleaned] = true
			dirs = append(dirs, cleaned)
		}
	}
	add(primary)
	for _, c := range companions {
		add(c)
	}
	return dirs
}

func materializeVendoredDir(cacheRoot string, lens *ResolvedLens) (string, error) {
	srcRoot := lens.VendoredSubdir
	if srcRoot == "" {
		srcRoot = path.Join(vendoredRootDir, lens.ID)
	}
	targetDir := filepath.Clean(filepath.Join(cacheRoot, lens.ID))
	if err := statefs.MkdirAllPath(targetDir, 0o750); err != nil {
		return "", fmt.Errorf("create vendored asset dir %s: %w", targetDir, err)
	}

	err := fs.WalkDir(vendoredFS, srcRoot, func(srcPath string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel := srcPath
		if srcPath == srcRoot {
			return nil
		}
		if len(srcPath) > len(srcRoot) {
			rel = srcPath[len(srcRoot)+1:]
		}
		dstPath := filepath.Join(targetDir, filepath.FromSlash(rel))
		if d.IsDir() {
			return statefs.MkdirAllPath(dstPath, 0o750)
		}
		data, err := vendoredFS.ReadFile(srcPath)
		if err != nil {
			return fmt.Errorf("read embedded %s: %w", srcPath, err)
		}
		return writeIfChanged(dstPath, data)
	})
	if err != nil {
		return "", fmt.Errorf("materialize vendored lens %q: %w", lens.ID, err)
	}
	return targetDir, nil
}

func writeIfChanged(dstPath string, data []byte) error {
	cleanPath := filepath.Clean(dstPath)
	existing, err := os.ReadFile(cleanPath)
	if err == nil && bytes.Equal(existing, data) {
		return nil
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read existing asset %s: %w", cleanPath, err)
	}
	if err := statefs.MkdirAllPath(filepath.Dir(cleanPath), 0o750); err != nil {
		return fmt.Errorf("create parent dir for %s: %w", cleanPath, err)
	}
	if err := statefs.WriteFilePath(cleanPath, data, 0o600); err != nil {
		return fmt.Errorf("write asset %s: %w", cleanPath, err)
	}
	return nil
}
