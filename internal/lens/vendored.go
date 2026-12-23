// Package lens embeds the shell-stripped built-in SOTA Review Lens baseline,
// implements three-tier zero-network resolution (repo > external > vendored),
// materializes read-only asset directories, and runs static compatibility checks.
package lens

import (
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"path"
)

const (
	vendoredRootDir      = "vendored"
	vendoredManifestPath = "vendored/manifest.json"
	skillFileName        = "SKILL.md"
)

//go:embed all:vendored
var vendoredFS embed.FS

// Manifest describes the vendored upstream SOTA Review Lens snapshots embedded in cr.
type Manifest struct {
	SchemaVersion int             `json:"schema_version"`
	Lenses        []ManifestEntry `json:"lenses"`
}

// CompanionSkill holds an embedded or external companion principle SKILL.md body.
type CompanionSkill struct {
	Name    string
	Content string
}

// ManifestEntry records provenance metadata for a single vendored Review Lens.
type ManifestEntry struct {
	ID              string   `json:"id"`
	UpstreamRepo    string   `json:"upstream_repo"`
	CommitSHA       string   `json:"commit_sha"`
	License         string   `json:"license"`
	LicenseFile     string   `json:"license_file"`
	UpstreamPath    string   `json:"upstream_path"`
	AxisFocus       string   `json:"axis_focus"`
	CompanionAssets []string `json:"companion_assets"`
}

// LoadManifest parses the embedded vendored/manifest.json provenance file.
func LoadManifest() (Manifest, error) {
	data, err := vendoredFS.ReadFile(vendoredManifestPath)
	if err != nil {
		return Manifest{}, fmt.Errorf("read vendored manifest: %w", err)
	}
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return Manifest{}, fmt.Errorf("parse vendored manifest: %w", err)
	}
	return m, nil
}

// VendoredFS returns the embedded filesystem rooted at internal/lens/vendored.
func VendoredFS() (fs.FS, error) {
	sub, err := fs.Sub(vendoredFS, vendoredRootDir)
	if err != nil {
		return nil, fmt.Errorf("open embedded vendored fs: %w", err)
	}
	return sub, nil
}

// HasVendored reports whether a built-in vendored snapshot exists for lensID.
func HasVendored(lensID string) bool {
	if lensID == "" {
		return false
	}
	p := path.Join(vendoredRootDir, lensID, skillFileName)
	info, err := fs.Stat(vendoredFS, p)
	return err == nil && info != nil && !info.IsDir()
}

// VendoredSkillContent reads the embedded SKILL.md content for lensID.
func VendoredSkillContent(lensID string) (string, bool) {
	if lensID == "" {
		return "", false
	}
	p := path.Join(vendoredRootDir, lensID, skillFileName)
	data, err := vendoredFS.ReadFile(p)
	if err != nil {
		return "", false
	}
	return string(data), true
}

// VendoredCompanionSkills loads embedded companion SKILL.md files declared in
// manifest.json for lensID so callers can inline them without extra tool turns.
func VendoredCompanionSkills(lensID string) ([]CompanionSkill, error) {
	if lensID == "" {
		return nil, nil
	}
	manifest, err := LoadManifest()
	if err != nil {
		return nil, err
	}
	for i := range manifest.Lenses {
		entry := &manifest.Lenses[i]
		if entry.ID != lensID {
			continue
		}
		var skills []CompanionSkill
		for _, asset := range entry.CompanionAssets {
			cleanAsset := path.Clean(asset)
			if path.Base(cleanAsset) != skillFileName {
				continue
			}
			assetPath := path.Join(vendoredRootDir, lensID, cleanAsset)
			data, readErr := vendoredFS.ReadFile(assetPath)
			if readErr != nil {
				return nil, fmt.Errorf("read embedded companion skill %s: %w", assetPath, readErr)
			}
			name := path.Dir(cleanAsset)
			if name == "." {
				name = lensID
			}
			skills = append(skills, CompanionSkill{
				Name:    name,
				Content: string(data),
			})
		}
		return skills, nil
	}
	return nil, nil
}
