// Package skill installs and removes the thin, version-decoupled /cr host skill stub.
package skill

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	skillFileName = "SKILL.md"
	agentsRelRoot = ".agents/skills"
)

var (
	validNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	supportedHosts   = []string{
		".gemini/config",
		".claude",
		".qoder",
	}
)

// SetupOptions configures installation of the thin /cr SKILL.md stub.
type SetupOptions struct {
	HomeDir string
	Name    string
	Force   bool
}

// SetupResult reports the paths created or updated by Setup.
type SetupResult struct {
	Name         string   `json:"name"`
	TargetDir    string   `json:"target_dir"`
	SkillPath    string   `json:"skill_path"`
	Symlinks     []string `json:"symlinks"`
	SkippedHosts []string `json:"skipped_hosts"`
	Overwritten  bool     `json:"overwritten"`
}

// RemoveOptions configures removal of a cr-managed SKILL.md stub and its symlinks.
type RemoveOptions struct {
	HomeDir string
	Name    string
}

// RemoveResult reports the paths removed or skipped by Remove.
type RemoveResult struct {
	Name            string   `json:"name"`
	TargetDir       string   `json:"target_dir"`
	RemovedTarget   bool     `json:"removed_target"`
	RemovedSymlinks []string `json:"removed_symlinks"`
	SkippedPaths    []string `json:"skipped_paths"`
}

// ValidateName verifies that a skill alias is safe for use as a single path segment.
func ValidateName(name string) error {
	if name == "" || name == "." || name == ".." {
		return fmt.Errorf("invalid skill name %q: must be a non-empty directory name", name)
	}
	if strings.ContainsAny(name, `/\`) || filepath.Base(name) != name {
		return fmt.Errorf("invalid skill name %q: must not contain path separators", name)
	}
	if !validNamePattern.MatchString(name) {
		return fmt.Errorf("invalid skill name %q: must start with an alphanumeric character and contain only letters, digits, '.', '_', or '-'", name)
	}
	return nil
}

// Setup writes <HomeDir>/.agents/skills/<name>/SKILL.md and creates symlinks under
// existing supported host config roots (<hostRoot>/skills/<name>).
func Setup(opts SetupOptions) (SetupResult, error) {
	homeDir, name, err := normalizeInputs(opts.HomeDir, opts.Name)
	if err != nil {
		return SetupResult{}, err
	}

	targetDir := filepath.Clean(filepath.Join(homeDir, filepath.FromSlash(agentsRelRoot), name))
	skillPath := filepath.Join(targetDir, skillFileName)

	overwritten, err := checkTargetConflict(targetDir, opts.Force)
	if err != nil {
		return SetupResult{}, err
	}

	activeHosts, skippedHosts, hostOverwritten, err := inspectHostRoots(homeDir, name, targetDir, opts.Force)
	if err != nil {
		return SetupResult{}, err
	}
	overwritten = overwritten || hostOverwritten

	if writeErr := writeManagedStub(targetDir, skillPath, StubContentForName(name)); writeErr != nil {
		return SetupResult{}, writeErr
	}

	symlinks, err := ensureHostSymlinks(activeHosts, name, targetDir, opts.Force)
	if err != nil {
		return SetupResult{}, err
	}

	return SetupResult{
		Name:         name,
		TargetDir:    targetDir,
		SkillPath:    skillPath,
		Symlinks:     symlinks,
		SkippedHosts: skippedHosts,
		Overwritten:  overwritten,
	}, nil
}

// Remove deletes only a cr-managed stub directory and symlinks pointing to it.
func Remove(opts RemoveOptions) (RemoveResult, error) {
	homeDir, name, err := normalizeInputs(opts.HomeDir, opts.Name)
	if err != nil {
		return RemoveResult{}, err
	}

	targetDir := filepath.Clean(filepath.Join(homeDir, filepath.FromSlash(agentsRelRoot), name))
	targetManaged, err := checkRemovableTarget(targetDir)
	if err != nil {
		return RemoveResult{}, err
	}

	removedSymlinks, skippedPaths, err := removeHostSymlinks(homeDir, name, targetDir)
	if err != nil {
		return RemoveResult{}, err
	}

	removedTarget := false
	if targetManaged {
		skillPath := filepath.Join(targetDir, skillFileName)
		if err := os.Remove(skillPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return RemoveResult{}, fmt.Errorf("remove managed skill file %s: %w", skillPath, err)
		}
		if err := os.Remove(targetDir); err != nil && !errors.Is(err, os.ErrNotExist) {
			// Leave directory intact if unrelated user files exist inside it.
			skippedPaths = append(skippedPaths, targetDir)
		}
		removedTarget = true
	}

	return RemoveResult{
		Name:            name,
		TargetDir:       targetDir,
		RemovedTarget:   removedTarget,
		RemovedSymlinks: removedSymlinks,
		SkippedPaths:    skippedPaths,
	}, nil
}

func normalizeInputs(homeDir, rawName string) (cleanHome, name string, err error) {
	if strings.TrimSpace(homeDir) == "" {
		return "", "", errors.New("home directory is required")
	}
	name = rawName
	if name == "" {
		name = DefaultName
	}
	if validateErr := ValidateName(name); validateErr != nil {
		return "", "", validateErr
	}
	return filepath.Clean(homeDir), name, nil
}

func checkTargetConflict(targetDir string, force bool) (bool, error) {
	info, err := os.Lstat(targetDir)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect target skill path %s: %w", targetDir, err)
	}

	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		if !force {
			return false, fmt.Errorf("refusing to overwrite existing non-cr skill at %s (pass --force to overwrite)", targetDir)
		}
		return true, nil
	}

	managed, err := hasOwnershipMarker(filepath.Join(targetDir, skillFileName))
	if err != nil {
		return false, err
	}
	if managed {
		return false, nil
	}
	if !force {
		return false, fmt.Errorf("refusing to overwrite existing non-cr skill at %s (pass --force to overwrite)", targetDir)
	}
	return true, nil
}

func inspectHostRoots(homeDir, name, targetDir string, force bool) (active, skipped []string, overwritten bool, err error) {
	active = make([]string, 0, len(supportedHosts))
	skipped = make([]string, 0, len(supportedHosts))

	for _, relRoot := range supportedHosts {
		hostRoot := filepath.Join(homeDir, filepath.FromSlash(relRoot))
		info, statErr := os.Stat(hostRoot)
		if errors.Is(statErr, os.ErrNotExist) || (statErr == nil && !info.IsDir()) {
			skipped = append(skipped, hostRoot)
			continue
		}
		if statErr != nil {
			return nil, nil, false, fmt.Errorf("inspect host config root %s: %w", hostRoot, statErr)
		}

		linkPath := filepath.Join(hostRoot, "skills", name)
		linkOverwritten, conflictErr := checkHostLinkConflict(linkPath, targetDir, force)
		if conflictErr != nil {
			return nil, nil, false, conflictErr
		}
		overwritten = overwritten || linkOverwritten
		active = append(active, hostRoot)
	}

	return active, skipped, overwritten, nil
}

func checkHostLinkConflict(linkPath, targetDir string, force bool) (bool, error) {
	info, err := os.Lstat(linkPath)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect host skill path %s: %w", linkPath, err)
	}

	if info.Mode()&os.ModeSymlink != 0 {
		pointsToTarget, linkErr := symlinkMatchesTarget(linkPath, targetDir)
		if linkErr != nil {
			return false, linkErr
		}
		if pointsToTarget {
			return false, nil
		}
	}

	if !force {
		return false, fmt.Errorf("refusing to overwrite existing host skill at %s (pass --force to overwrite)", linkPath)
	}
	return true, nil
}

func writeManagedStub(targetDir, skillPath, content string) error {
	if info, err := os.Lstat(targetDir); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			if rmErr := os.Remove(targetDir); rmErr != nil {
				return fmt.Errorf("remove conflicting skill path %s: %w", targetDir, rmErr)
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect target skill path %s: %w", targetDir, err)
	}

	if err := os.MkdirAll(targetDir, 0o750); err != nil {
		return fmt.Errorf("create skill directory %s: %w", targetDir, err)
	}

	tmp, err := os.CreateTemp(targetDir, ".SKILL.md.tmp-*")
	if err != nil {
		return fmt.Errorf("create temp skill file: %w", err)
	}
	tmpPath := tmp.Name()
	success := false
	defer func() {
		if !success {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.WriteString(content); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp skill file: %w", err)
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp skill file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp skill file: %w", err)
	}
	if err := os.Rename(tmpPath, skillPath); err != nil {
		return fmt.Errorf("install skill file %s: %w", skillPath, err)
	}
	success = true
	return nil
}

func ensureHostSymlinks(activeHosts []string, name, targetDir string, force bool) ([]string, error) {
	symlinks := make([]string, 0, len(activeHosts))

	for _, hostRoot := range activeHosts {
		skillsDir := filepath.Join(hostRoot, "skills")
		if err := os.MkdirAll(skillsDir, 0o750); err != nil {
			return nil, fmt.Errorf("create host skills directory %s: %w", skillsDir, err)
		}

		linkPath := filepath.Join(skillsDir, name)
		alreadyLinked, prepErr := prepareHostLink(linkPath, targetDir, force)
		if prepErr != nil {
			return nil, prepErr
		}
		if alreadyLinked {
			symlinks = append(symlinks, linkPath)
			continue
		}

		if err := os.Symlink(targetDir, linkPath); err != nil {
			return nil, fmt.Errorf("create symlink %s -> %s: %w", linkPath, targetDir, err)
		}
		symlinks = append(symlinks, linkPath)
	}

	return symlinks, nil
}

func prepareHostLink(linkPath, targetDir string, force bool) (alreadyLinked bool, err error) {
	info, err := os.Lstat(linkPath)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect host skill path %s: %w", linkPath, err)
	}

	if info.Mode()&os.ModeSymlink != 0 {
		matches, linkErr := symlinkMatchesTarget(linkPath, targetDir)
		if linkErr != nil {
			return false, linkErr
		}
		if matches {
			return true, nil
		}
	}

	if !force {
		return false, fmt.Errorf("refusing to overwrite existing host skill at %s (pass --force to overwrite)", linkPath)
	}
	if rmErr := os.RemoveAll(linkPath); rmErr != nil {
		return false, fmt.Errorf("remove conflicting host skill %s: %w", linkPath, rmErr)
	}
	return false, nil
}

func checkRemovableTarget(targetDir string) (bool, error) {
	info, err := os.Lstat(targetDir)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect target skill path %s: %w", targetDir, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return false, fmt.Errorf("refusing to remove non-cr skill at %s", targetDir)
	}

	managed, err := hasOwnershipMarker(filepath.Join(targetDir, skillFileName))
	if err != nil {
		return false, err
	}
	if !managed {
		return false, fmt.Errorf("refusing to remove non-cr skill at %s", targetDir)
	}
	return true, nil
}

func removeHostSymlinks(homeDir, name, targetDir string) (removed, skipped []string, err error) {
	removed = make([]string, 0, len(supportedHosts))
	skipped = make([]string, 0, len(supportedHosts))

	for _, relRoot := range supportedHosts {
		linkPath := filepath.Join(homeDir, filepath.FromSlash(relRoot), "skills", name)
		info, lstatErr := os.Lstat(linkPath)
		if errors.Is(lstatErr, os.ErrNotExist) {
			continue
		}
		if lstatErr != nil {
			return nil, nil, fmt.Errorf("inspect host skill path %s: %w", linkPath, lstatErr)
		}
		if info.Mode()&os.ModeSymlink == 0 {
			skipped = append(skipped, linkPath)
			continue
		}

		matches, linkErr := symlinkMatchesTarget(linkPath, targetDir)
		if linkErr != nil {
			return nil, nil, linkErr
		}
		if !matches {
			skipped = append(skipped, linkPath)
			continue
		}

		if rmErr := os.Remove(linkPath); rmErr != nil {
			return nil, nil, fmt.Errorf("remove host symlink %s: %w", linkPath, rmErr)
		}
		removed = append(removed, linkPath)
	}

	return removed, skipped, nil
}

func hasOwnershipMarker(skillPath string) (bool, error) {
	data, err := os.ReadFile(filepath.Clean(skillPath))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read skill file %s: %w", skillPath, err)
	}
	return strings.Contains(string(data), OwnershipMarker), nil
}

func symlinkMatchesTarget(linkPath, targetDir string) (bool, error) {
	linkTarget, err := os.Readlink(linkPath)
	if err != nil {
		return false, fmt.Errorf("read symlink %s: %w", linkPath, err)
	}
	resolved := linkTarget
	if !filepath.IsAbs(resolved) {
		resolved = filepath.Join(filepath.Dir(linkPath), resolved)
	}
	return filepath.Clean(resolved) == filepath.Clean(targetDir), nil
}
