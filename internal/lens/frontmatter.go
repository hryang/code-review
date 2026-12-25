package lens

import (
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/hryang/code-review/internal/protocol"
)

// Frontmatter captures YAML metadata supported in <CR_HOME>/lenses/*.md files.
type Frontmatter struct {
	Name        string               `yaml:"name"`
	Paths       []string             `yaml:"paths"`
	Enabled     *bool                `yaml:"enabled"`
	Always      *bool                `yaml:"always"`
	Skill       string               `yaml:"skill"`
	AxisFocus   string               `yaml:"axis_focus"`
	SandboxMode protocol.SandboxMode `yaml:"sandbox_mode"`
	Runner      string               `yaml:"runner"`
	Model       *string              `yaml:"model"`
}

func parseFrontmatter(content string) (Frontmatter, string, error) {
	normalized := strings.ReplaceAll(content, "\r\n", "\n")
	if !strings.HasPrefix(normalized, "---\n") {
		return Frontmatter{}, content, nil
	}

	rest := normalized[len("---\n"):]
	endIdx := strings.Index(rest, "\n---\n")
	bodyOffset := len("\n---\n")
	if endIdx == -1 {
		if strings.HasSuffix(rest, "\n---") {
			endIdx = len(rest) - len("\n---")
			bodyOffset = len("\n---")
		} else {
			return Frontmatter{}, content, nil
		}
	}

	yamlPart := rest[:endIdx]
	body := rest[endIdx+bodyOffset:]

	var fm Frontmatter
	if strings.TrimSpace(yamlPart) != "" {
		if err := yaml.Unmarshal([]byte(yamlPart), &fm); err != nil {
			return Frontmatter{}, "", fmt.Errorf("parse lens frontmatter: %w", err)
		}
	}

	if fm.SandboxMode != "" && !fm.SandboxMode.Valid() {
		return Frontmatter{}, "", fmt.Errorf("invalid sandbox_mode %q in lens frontmatter", fm.SandboxMode)
	}

	return fm, body, nil
}
