package reviewer

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
)

var exactLinterConfigs = map[string]bool{
	".golangci.yml":        true,
	".golangci.yaml":       true,
	".golangci.json":       true,
	".golangci.toml":       true,
	"golangci-lint.yml":    true,
	"golangci-lint.yaml":   true,
	"golangci-lint.toml":   true,
	"golangci-lint.json":   true,
	".editorconfig":        true,
	"biome.json":           true,
	"biome.jsonc":          true,
	"tsconfig.json":        true,
	"ruff.toml":            true,
	".ruff.toml":           true,
	pyprojectManifest:      true,
	"setup.cfg":            true,
	".flake8":              true,
	"rustfmt.toml":         true,
	".rustfmt.toml":        true,
	"clippy.toml":          true,
	".clippy.toml":         true,
	"prettier.config.js":   true,
	"prettier.config.mjs":  true,
	"prettier.config.cjs":  true,
	".prettierrc":          true,
	".prettierrc.js":       true,
	".prettierrc.cjs":      true,
	".prettierrc.json":     true,
	".prettierrc.yml":      true,
	".prettierrc.yaml":     true,
	"eslint.config.js":     true,
	"eslint.config.mjs":    true,
	"eslint.config.cjs":    true,
	"eslint.config.ts":     true,
	"eslint.config.mts":    true,
	"eslint.config.cts":    true,
	".eslintrc":            true,
	".eslintrc.js":         true,
	".eslintrc.cjs":        true,
	".eslintrc.json":       true,
	".eslintrc.yml":        true,
	".eslintrc.yaml":       true,
	".markdownlint.json":   true,
	".markdownlint.yml":    true,
	".markdownlint.yaml":   true,
	".stylelintrc":         true,
	".stylelintrc.json":    true,
	"shellcheckrc":         true,
	".shellcheckrc":        true,
	"revive.toml":          true,
	"checkstyle.xml":       true,
	"spotbugs-exclude.xml": true,
}

// DetectLinterConfigs scans repoRoot for recognized linter and formatter configuration files.
func DetectLinterConfigs(repoRoot string) []string {
	entries, err := os.ReadDir(filepath.Clean(repoRoot))
	if err != nil {
		return nil
	}
	found := make([]string, 0)
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		lower := strings.ToLower(name)
		if exactLinterConfigs[lower] ||
			strings.HasPrefix(lower, "eslint.config.") ||
			strings.HasPrefix(lower, ".eslintrc") ||
			strings.HasPrefix(lower, "prettier") ||
			strings.HasPrefix(lower, ".prettier") {
			found = append(found, name)
		}
	}
	slices.Sort(found)
	return found
}
