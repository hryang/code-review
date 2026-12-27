package skill

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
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

func TestSetupAndRemoveQoderHostLifecycle(t *testing.T) {
	if len(supportedHosts) != 3 || !slices.Contains(supportedHosts, ".qoder") {
		t.Fatalf("supportedHosts = %v, want 3 entries including .qoder", supportedHosts)
	}

	// Without ~/.qoder, Setup skips .qoder and does not create it.
	emptyHome := t.TempDir()
	res, err := Setup(SetupOptions{HomeDir: emptyHome})
	if err != nil {
		t.Fatalf("Setup(emptyHome) error = %v", err)
	}
	wantQoderSkipped := filepath.Join(emptyHome, ".qoder")
	if !slices.Contains(res.SkippedHosts, wantQoderSkipped) {
		t.Fatalf("SkippedHosts = %v, want %s", res.SkippedHosts, wantQoderSkipped)
	}
	if _, statErr := os.Lstat(wantQoderSkipped); !os.IsNotExist(statErr) {
		t.Fatalf("expected %s not to be created, got err=%v", wantQoderSkipped, statErr)
	}

	// With ~/.qoder, Setup links ~/.qoder/skills/cr -> ~/.agents/skills/cr.
	home := t.TempDir()
	qoderRoot := filepath.Join(home, ".qoder")
	if mkdirErr := os.MkdirAll(qoderRoot, 0o750); mkdirErr != nil {
		t.Fatalf("mkdir .qoder: %v", mkdirErr)
	}
	res, err = Setup(SetupOptions{HomeDir: home})
	if err != nil {
		t.Fatalf("Setup(qoder home) error = %v", err)
	}
	qoderLink := filepath.Join(qoderRoot, "skills", DefaultName)
	wantTarget := filepath.Join(home, ".agents", "skills", DefaultName)
	if !slices.Equal(res.Symlinks, []string{qoderLink}) {
		t.Fatalf("Symlinks = %v, want [%s]", res.Symlinks, qoderLink)
	}
	gotTarget, err := os.Readlink(qoderLink)
	if err != nil {
		t.Fatalf("readlink %s: %v", qoderLink, err)
	}
	if filepath.Clean(gotTarget) != filepath.Clean(wantTarget) {
		t.Fatalf("symlink target = %q, want %q", gotTarget, wantTarget)
	}

	// Conflict with a user-owned non-symlink directory fails without Force.
	conflictDir := filepath.Join(qoderRoot, "skills", "team-cr")
	if mkdirErr := os.MkdirAll(conflictDir, 0o750); mkdirErr != nil {
		t.Fatalf("mkdir conflictDir: %v", mkdirErr)
	}
	conflictFile := filepath.Join(conflictDir, "SKILL.md")
	if writeErr := os.WriteFile(conflictFile, []byte("# User Qoder Skill\n"), 0o600); writeErr != nil {
		t.Fatalf("write conflictFile: %v", writeErr)
	}
	if _, setupErr := Setup(SetupOptions{HomeDir: home, Name: "team-cr"}); setupErr == nil {
		t.Fatalf("expected conflict error when ~/.qoder/skills/team-cr is a non-symlink dir")
	}
	if _, statErr := os.Stat(conflictFile); statErr != nil {
		t.Fatalf("conflict file should remain intact: %v", statErr)
	}

	// Remove deletes managed symlink at ~/.qoder/skills/cr.
	rmRes, err := Remove(RemoveOptions{HomeDir: home})
	if err != nil {
		t.Fatalf("Remove() error = %v", err)
	}
	if !rmRes.RemovedTarget || !slices.Equal(rmRes.RemovedSymlinks, []string{qoderLink}) {
		t.Fatalf("unexpected Remove result: %+v", rmRes)
	}
	if _, statErr := os.Lstat(qoderLink); !os.IsNotExist(statErr) {
		t.Fatalf("expected %s removed, err=%v", qoderLink, statErr)
	}

	// Remove skips a non-symlink user directory at ~/.qoder/skills/cr.
	userDir := filepath.Join(qoderRoot, "skills", DefaultName)
	if mkdirErr := os.MkdirAll(userDir, 0o750); mkdirErr != nil {
		t.Fatalf("mkdir userDir: %v", mkdirErr)
	}
	userFile := filepath.Join(userDir, "SKILL.md")
	if writeErr := os.WriteFile(userFile, []byte("# Keep Me\n"), 0o600); writeErr != nil {
		t.Fatalf("write userFile: %v", writeErr)
	}
	rmRes, err = Remove(RemoveOptions{HomeDir: home})
	if err != nil {
		t.Fatalf("Remove(with user dir) error = %v", err)
	}
	if !slices.Contains(rmRes.SkippedPaths, userDir) {
		t.Fatalf("SkippedPaths = %v, want %s", rmRes.SkippedPaths, userDir)
	}
	if _, statErr := os.Stat(userFile); statErr != nil {
		t.Fatalf("user dir file should remain intact: %v", statErr)
	}
}
