package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/skill"
	"github.com/hryang/code-review/internal/testutil"
)

func TestSkillSetupCreatesStubAndOnlyExistingHostSymlink(t *testing.T) {
	fix := testutil.NewRepoFixture(t)
	geminiRoot := filepath.Join(fix.HomeDir, ".gemini", "config")
	if err := os.MkdirAll(geminiRoot, 0o750); err != nil {
		t.Fatalf("create .gemini/config: %v", err)
	}

	var stdout, stderr bytes.Buffer
	code := Execute(t.Context(), []string{"skill", "setup", "--json"}, nil, &stdout, &stderr, Dependencies{
		WorkDir: fix.RepoDir,
		HomeDir: fix.HomeDir,
	})
	if code != protocol.ExitApproved {
		t.Fatalf("skill setup exit = %d, want 0; stderr=%s", code, stderr.String())
	}

	var res skill.SetupResult
	if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
		t.Fatalf("decode setup json: %v\nraw: %s", err, stdout.String())
	}

	repoStub, err := os.ReadFile(filepath.Join("..", "..", "skills", "cr", "SKILL.md"))
	if err != nil {
		t.Fatalf("read repo skills/cr/SKILL.md: %v", err)
	}
	installedPath := filepath.Join(fix.HomeDir, ".agents", "skills", "cr", "SKILL.md")
	installedBytes, err := os.ReadFile(installedPath)
	if err != nil {
		t.Fatalf("read installed SKILL.md: %v", err)
	}
	if !bytes.Equal(installedBytes, repoStub) {
		t.Fatalf("installed SKILL.md does not match skills/cr/SKILL.md byte-for-byte")
	}

	geminiLink := filepath.Join(geminiRoot, "skills", "cr")
	linkTarget, err := os.Readlink(geminiLink)
	if err != nil {
		t.Fatalf("expected symlink at %s: %v", geminiLink, err)
	}
	wantTarget := filepath.Join(fix.HomeDir, ".agents", "skills", "cr")
	if filepath.Clean(linkTarget) != filepath.Clean(wantTarget) {
		t.Fatalf("symlink target = %q, want %q", linkTarget, wantTarget)
	}

	claudeDir := filepath.Join(fix.HomeDir, ".claude")
	if _, err := os.Lstat(claudeDir); !os.IsNotExist(err) {
		t.Fatalf("expected .claude not to be created, got err=%v", err)
	}
	if res.Name != skill.DefaultName || len(res.Symlinks) != 1 || res.Symlinks[0] != geminiLink {
		t.Fatalf("unexpected setup result: %+v", res)
	}
}

func TestSkillSetupCoexistsAndProtectsExistingThirdPartySkill(t *testing.T) {
	fix := testutil.NewRepoFixture(t)
	thirdPartyDir := filepath.Join(fix.HomeDir, ".agents", "skills", "code-review")
	if err := os.MkdirAll(thirdPartyDir, 0o750); err != nil {
		t.Fatalf("mkdir code-review: %v", err)
	}
	thirdPartyFile := filepath.Join(thirdPartyDir, "SKILL.md")
	thirdPartyContent := "---\nname: code-review\n---\n# Third-Party Skill\n"
	if err := os.WriteFile(thirdPartyFile, []byte(thirdPartyContent), 0o600); err != nil {
		t.Fatalf("write third-party SKILL.md: %v", err)
	}

	deps := Dependencies{WorkDir: fix.RepoDir, HomeDir: fix.HomeDir}

	// Default setup creates /cr and leaves /code-review untouched.
	var stdout, stderr bytes.Buffer
	if code := Execute(t.Context(), []string{"skill", "setup"}, nil, &stdout, &stderr, deps); code != protocol.ExitApproved {
		t.Fatalf("default skill setup exit = %d, want 0; stderr=%s", code, stderr.String())
	}
	gotThirdParty, err := os.ReadFile(thirdPartyFile)
	if err != nil {
		t.Fatalf("read third-party SKILL.md after default setup: %v", err)
	}
	if string(gotThirdParty) != thirdPartyContent {
		t.Fatalf("default setup modified third-party skill: got %q", string(gotThirdParty))
	}

	// Attempting to take over code-review without --force fails with exit 1.
	stdout.Reset()
	stderr.Reset()
	if code := Execute(t.Context(), []string{"skill", "setup", "--name", "code-review"}, nil, &stdout, &stderr, deps); code != protocol.ExitRuntimeError {
		t.Fatalf("setup --name code-review without --force exit = %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "--force") {
		t.Fatalf("expected --force hint in stderr, got %q", stderr.String())
	}
	gotThirdParty, err = os.ReadFile(thirdPartyFile)
	if err != nil || string(gotThirdParty) != thirdPartyContent {
		t.Fatalf("third-party skill should remain intact after rejected setup, err=%v content=%q", err, string(gotThirdParty))
	}

	// With --force, overwrite succeeds and records ownership marker.
	stdout.Reset()
	stderr.Reset()
	if code := Execute(t.Context(), []string{"skill", "setup", "--name", "code-review", "--force", "--json"}, nil, &stdout, &stderr, deps); code != protocol.ExitApproved {
		t.Fatalf("setup --name code-review --force exit = %d, want 0; stderr=%s", code, stderr.String())
	}
	var res skill.SetupResult
	if unmarshalErr := json.Unmarshal(stdout.Bytes(), &res); unmarshalErr != nil {
		t.Fatalf("decode forced setup json: %v", unmarshalErr)
	}
	if !res.Overwritten {
		t.Fatalf("expected overwritten=true in forced setup result")
	}
	overwrittenBytes, err := os.ReadFile(thirdPartyFile)
	if err != nil {
		t.Fatalf("read overwritten SKILL.md: %v", err)
	}
	if !strings.Contains(string(overwrittenBytes), skill.OwnershipMarker) {
		t.Fatalf("overwritten SKILL.md missing ownership marker:\n%s", string(overwrittenBytes))
	}
	if !strings.Contains(string(overwrittenBytes), "name: code-review\n") {
		t.Fatalf("overwritten SKILL.md missing aliased frontmatter name:\n%s", string(overwrittenBytes))
	}
}

func TestSkillRemoveCleansManagedStubAndPreservesSiblingThirdParty(t *testing.T) {
	fix := testutil.NewRepoFixture(t)
	geminiRoot := filepath.Join(fix.HomeDir, ".gemini", "config")
	if err := os.MkdirAll(geminiRoot, 0o750); err != nil {
		t.Fatalf("create .gemini/config: %v", err)
	}

	siblingDir := filepath.Join(fix.HomeDir, ".agents", "skills", "code-review")
	if err := os.MkdirAll(siblingDir, 0o750); err != nil {
		t.Fatalf("mkdir sibling: %v", err)
	}
	siblingFile := filepath.Join(siblingDir, "SKILL.md")
	if err := os.WriteFile(siblingFile, []byte("# Sibling\n"), 0o600); err != nil {
		t.Fatalf("write sibling: %v", err)
	}
	siblingLink := filepath.Join(geminiRoot, "skills", "code-review")
	if err := os.MkdirAll(filepath.Dir(siblingLink), 0o750); err != nil {
		t.Fatalf("mkdir host skills dir: %v", err)
	}
	if err := os.Symlink(siblingDir, siblingLink); err != nil {
		t.Fatalf("symlink sibling: %v", err)
	}

	deps := Dependencies{WorkDir: fix.RepoDir, HomeDir: fix.HomeDir}
	var stdout, stderr bytes.Buffer
	if code := Execute(t.Context(), []string{"skill", "setup"}, nil, &stdout, &stderr, deps); code != protocol.ExitApproved {
		t.Fatalf("setup exit = %d, want 0; stderr=%s", code, stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := Execute(t.Context(), []string{"skill", "remove", "--json"}, nil, &stdout, &stderr, deps); code != protocol.ExitApproved {
		t.Fatalf("remove exit = %d, want 0; stderr=%s", code, stderr.String())
	}
	var res skill.RemoveResult
	if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
		t.Fatalf("decode remove json: %v", err)
	}
	if !res.RemovedTarget || len(res.RemovedSymlinks) != 1 {
		t.Fatalf("unexpected remove result: %+v", res)
	}

	if _, err := os.Lstat(filepath.Join(fix.HomeDir, ".agents", "skills", "cr")); !os.IsNotExist(err) {
		t.Fatalf("expected cr stub dir removed, err=%v", err)
	}
	if _, err := os.Lstat(filepath.Join(geminiRoot, "skills", "cr")); !os.IsNotExist(err) {
		t.Fatalf("expected cr host symlink removed, err=%v", err)
	}
	if _, err := os.Stat(siblingFile); err != nil {
		t.Fatalf("expected sibling skill preserved, err=%v", err)
	}
	if _, err := os.Readlink(siblingLink); err != nil {
		t.Fatalf("expected sibling symlink preserved, err=%v", err)
	}

	// Refusing to remove an unmanaged third-party skill keeps it untouched.
	stdout.Reset()
	stderr.Reset()
	if code := Execute(t.Context(), []string{"skill", "remove", "--name", "code-review"}, nil, &stdout, &stderr, deps); code != protocol.ExitRuntimeError {
		t.Fatalf("remove unmanaged skill exit = %d, want 1", code)
	}
	if _, err := os.Stat(siblingFile); err != nil {
		t.Fatalf("unmanaged sibling skill should not be deleted, err=%v", err)
	}
}

func TestSkillRejectsInvalidArgsAndNames(t *testing.T) {
	fix := testutil.NewRepoFixture(t)
	deps := Dependencies{WorkDir: fix.RepoDir, HomeDir: fix.HomeDir}

	cases := [][]string{
		{"skill"},
		{"skill", "unknown"},
		{"skill", "setup", "extra"},
		{"skill", "remove", "extra"},
		{"skill", "setup", "--name", "../escape"},
		{"skill", "remove", "--name", "bad/name"},
	}

	for _, args := range cases {
		var stdout, stderr bytes.Buffer
		if code := Execute(t.Context(), args, nil, &stdout, &stderr, deps); code != protocol.ExitRuntimeError {
			t.Errorf("args %v exit = %d, want %d; stderr=%s", args, code, protocol.ExitRuntimeError, stderr.String())
		}
	}

	var stdout, stderr bytes.Buffer
	if code := Execute(t.Context(), []string{"skill", "--help"}, nil, &stdout, &stderr, deps); code != protocol.ExitApproved {
		t.Fatalf("skill --help exit = %d, want 0", code)
	}
}
