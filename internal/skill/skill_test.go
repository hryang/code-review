package skill

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStubMatchesRepoSkillFile(t *testing.T) {
	repoStubPath := filepath.Join("..", "..", "skills", "cr", "SKILL.md")
	got, err := os.ReadFile(repoStubPath)
	if err != nil {
		t.Fatalf("read %s: %v", repoStubPath, err)
	}
	if !bytes.Equal(got, []byte(StubContent)) {
		t.Fatalf("internal/skill.StubContent drifted from skills/cr/SKILL.md\nwant:\n%s\ngot:\n%s", string(got), StubContent)
	}
	if !strings.Contains(StubContent, OwnershipMarker) {
		t.Fatalf("StubContent missing ownership marker %q", OwnershipMarker)
	}
	if !strings.Contains(StubContent, "cr guide") {
		t.Fatalf("StubContent missing cr guide pre-flight instruction")
	}
}

func TestValidateName(t *testing.T) {
	valid := []string{"cr", "code-review", "my_cr.v2", "a1"}
	for _, name := range valid {
		if err := ValidateName(name); err != nil {
			t.Errorf("ValidateName(%q) unexpected error: %v", name, err)
		}
	}

	invalid := []string{"", ".", "..", "../cr", "a/b", `a\b`, "-flag", ".hidden", "has space"}
	for _, name := range invalid {
		if err := ValidateName(name); err == nil {
			t.Errorf("ValidateName(%q) expected error, got nil", name)
		}
	}
}

func TestStubContentForName(t *testing.T) {
	if got := StubContentForName(""); got != StubContent {
		t.Fatalf("StubContentForName(\"\") should equal StubContent")
	}
	if got := StubContentForName(DefaultName); got != StubContent {
		t.Fatalf("StubContentForName(%q) should equal StubContent", DefaultName)
	}
	aliased := StubContentForName("team-cr")
	if !strings.Contains(aliased, "name: team-cr\n") {
		t.Fatalf("aliased stub missing updated frontmatter name:\n%s", aliased)
	}
	if !strings.Contains(aliased, OwnershipMarker) {
		t.Fatalf("aliased stub missing ownership marker")
	}
}
