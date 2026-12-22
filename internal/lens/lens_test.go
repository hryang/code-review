package lens

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/protocol"
)

var sha40Pattern = regexp.MustCompile(`^[0-9a-f]{40}$`)

func TestVendoredBaselineIntegrity(t *testing.T) {
	manifest, err := LoadManifest()
	if err != nil {
		t.Fatalf("LoadManifest() error = %v", err)
	}
	if manifest.SchemaVersion != 1 {
		t.Fatalf("manifest.SchemaVersion = %d, want 1", manifest.SchemaVersion)
	}

	wantIDs := []string{"spec", "standards", "correctness", "simplification", "verification", "security"}
	if len(manifest.Lenses) != len(wantIDs) {
		t.Fatalf("len(manifest.Lenses) = %d, want %d", len(manifest.Lenses), len(wantIDs))
	}

	seen := make(map[string]ManifestEntry, len(manifest.Lenses))
	for _, entry := range manifest.Lenses {
		seen[entry.ID] = entry
		if !sha40Pattern.MatchString(entry.CommitSHA) {
			t.Errorf("lens %q commit_sha %q is not a 40-char lowercase hex SHA", entry.ID, entry.CommitSHA)
		}
		if entry.UpstreamRepo == "" || entry.License == "" || entry.UpstreamPath == "" {
			t.Errorf("lens %q has incomplete manifest metadata: %+v", entry.ID, entry)
		}
		if !HasVendored(entry.ID) {
			t.Errorf("HasVendored(%q) = false, want true", entry.ID)
		}

		content, ok := VendoredSkillContent(entry.ID)
		if !ok || strings.TrimSpace(content) == "" {
			t.Errorf("VendoredSkillContent(%q) returned empty or missing content", entry.ID)
		}

		warns := CheckCompatibility(content)
		if len(warns) != 0 {
			t.Errorf("vendored lens %q produced unexpected compatibility warnings: %+v", entry.ID, warns)
		}

		licensePath := filepath.Join("vendored", entry.ID, entry.LicenseFile)
		licenseBytes, readErr := vendoredFS.ReadFile(filepath.ToSlash(licensePath))
		if readErr != nil || len(licenseBytes) == 0 {
			t.Errorf("vendored lens %q missing license file %s: %v", entry.ID, licensePath, readErr)
		}
	}

	for _, id := range wantIDs {
		if _, ok := seen[id]; !ok {
			t.Errorf("manifest missing built-in lens %q", id)
		}
	}

	// Verify key retained SOTA criteria and stripped shells.
	standards, _ := VendoredSkillContent("standards")
	for _, smell := range []string{
		"Mysterious Name",
		"Duplicated Code",
		"Feature Envy",
		"Data Clumps",
		"Primitive Obsession",
		"Repeated Switches",
		"Shotgun Surgery",
		"Divergent Change",
		"Speculative Generality",
		"Message Chains",
		"Middle Man",
		"Refused Bequest",
	} {
		if !strings.Contains(standards, smell) {
			t.Errorf("vendored standards SKILL.md missing Fowler smell %q", smell)
		}
	}

	simplification, _ := VendoredSkillContent("simplification")
	if strings.Contains(strings.ToLower(simplification), "ultra") {
		t.Errorf("vendored simplification SKILL.md should strip ultra tier")
	}
	ponytailBytes, err := vendoredFS.ReadFile("vendored/simplification/ponytail/SKILL.md")
	if err != nil {
		t.Fatalf("missing vendored simplification/ponytail/SKILL.md: %v", err)
	}
	if strings.Contains(strings.ToLower(string(ponytailBytes)), "ultra") {
		t.Errorf("vendored simplification/ponytail/SKILL.md should strip ultra tier")
	}
	if !strings.Contains(string(ponytailBytes), "Never cut:") {
		t.Errorf("vendored simplification/ponytail/SKILL.md missing protection rules")
	}

	verification, _ := VendoredSkillContent("verification")
	if !strings.Contains(verification, "Only findings proven by a real run survive") {
		t.Errorf("vendored verification SKILL.md missing empirical proof rule")
	}
	proveBytes, err := vendoredFS.ReadFile("vendored/verification/principle-prove-it-works/SKILL.md")
	if err != nil {
		t.Fatalf("missing vendored verification/principle-prove-it-works/SKILL.md: %v", err)
	}
	if !strings.Contains(string(proveBytes), "Proxies") {
		t.Errorf("vendored principle-prove-it-works/SKILL.md missing anti-proxy rule")
	}
}

func TestMaterializeVendoredAssets(t *testing.T) {
	cfg := config.Default()
	lenses, err := ResolveAll(t.TempDir(), t.TempDir(), t.TempDir(), &cfg)
	if err != nil {
		t.Fatalf("ResolveAll() error = %v", err)
	}

	cacheRoot := t.TempDir()
	byID := indexByID(lenses)

	// correctness -> checklist.md
	correctness := byID["correctness"]
	dirs, err := MaterializeAssets(cacheRoot, &correctness)
	if err != nil || len(dirs) != 1 {
		t.Fatalf("MaterializeAssets(correctness) = (%v, %v), want 1 dir", dirs, err)
	}
	if _, statErr := os.Stat(filepath.Join(dirs[0], "checklist.md")); statErr != nil {
		t.Errorf("expected materialized checklist.md: %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(dirs[0], "LICENSE")); statErr != nil {
		t.Errorf("expected materialized LICENSE: %v", statErr)
	}

	// Idempotent second call
	dirs2, err := MaterializeAssets(cacheRoot, &correctness)
	if err != nil || !slices.Equal(dirs, dirs2) {
		t.Fatalf("second MaterializeAssets(correctness) = (%v, %v), want %v", dirs2, err, dirs)
	}

	// security -> references/**, languages/**, infrastructure/**
	security := byID["security"]
	secDirs, err := MaterializeAssets(cacheRoot, &security)
	if err != nil || len(secDirs) != 1 {
		t.Fatalf("MaterializeAssets(security) = (%v, %v), want 1 dir", secDirs, err)
	}
	for _, rel := range []string{
		"LICENSE",
		"LICENSE-REFERENCES",
		"references/injection.md",
		"references/authorization.md",
		"references/supply-chain.md",
		"languages/python.md",
		"languages/javascript.md",
		"infrastructure/docker.md",
	} {
		if _, statErr := os.Stat(filepath.Join(secDirs[0], filepath.FromSlash(rel))); statErr != nil {
			t.Errorf("expected materialized security asset %s: %v", rel, statErr)
		}
	}

	// verification -> principle-prove-it-works/SKILL.md
	verification := byID["verification"]
	verDirs, err := MaterializeAssets(cacheRoot, &verification)
	if err != nil || len(verDirs) != 1 {
		t.Fatalf("MaterializeAssets(verification) = (%v, %v), want 1 dir", verDirs, err)
	}
	if _, statErr := os.Stat(filepath.Join(verDirs[0], "principle-prove-it-works", "SKILL.md")); statErr != nil {
		t.Errorf("expected materialized principle-prove-it-works/SKILL.md: %v", statErr)
	}

	// simplification -> ponytail/SKILL.md
	simplification := byID["simplification"]
	simpDirs, err := MaterializeAssets(cacheRoot, &simplification)
	if err != nil || len(simpDirs) != 1 {
		t.Fatalf("MaterializeAssets(simplification) = (%v, %v), want 1 dir", simpDirs, err)
	}
	if _, err := os.Stat(filepath.Join(simpDirs[0], "ponytail", "SKILL.md")); err != nil {
		t.Errorf("expected materialized ponytail/SKILL.md: %v", err)
	}
}

func TestThreeTierResolutionAndCompanions(t *testing.T) {
	repoRoot := t.TempDir()
	homeDir := t.TempDir()
	crHome := t.TempDir()

	// Tier 2: external skills in ~/.agents/skills/ including companion dir.
	writeTestFile(t, filepath.Join(homeDir, ".agents", "skills", "interrogate", "SKILL.md"),
		"---\nname: interrogate\n---\nSpawn each adversary as a general-purpose subagent.\n")
	writeTestFile(t, filepath.Join(homeDir, ".agents", "skills", "principle-prove-it-works", "SKILL.md"),
		"---\nname: principle-prove-it-works\n---\nProve it.\n")
	writeTestFile(t, filepath.Join(homeDir, ".agents", "skills", "review", "SKILL.md"),
		"---\nname: review\n---\nRun ~/.claude/skills/gstack/bin/gstack-diff-scope and AskUserQuestion or AUTO-FIX.\n")

	// Tier 1b: repo-level .agents/skills/ overrides ~/.agents/skills/.
	writeTestFile(t, filepath.Join(repoRoot, ".agents", "skills", "ponytail-review", "SKILL.md"),
		"---\nname: ponytail-review\n---\nProject lean review.\n")
	writeTestFile(t, filepath.Join(repoRoot, ".agents", "skills", "ponytail", "SKILL.md"),
		"---\nname: ponytail\n---\nCompanion ponytail.\n")

	// Tier 1a: custom <CR_HOME>/lenses/*.md with frontmatter.
	writeTestFile(t, filepath.Join(crHome, "lenses", "payments.md"), `---
name: payments
paths:
  - "internal/payments/**"
runner: codex
model: o3
sandbox_mode: repo-read-only
---
Verify idempotency keys on every charge mutation.
`)

	cfg := config.Default()
	// Native command lens.
	cfg.Lenses["native_codex"] = config.LensConfig{
		Enabled: true,
		Always:  true,
		Command: []string{"codex", "review"},
	}

	lenses, err := ResolveAll(repoRoot, homeDir, crHome, &cfg)
	if err != nil {
		t.Fatalf("ResolveAll() error = %v", err)
	}
	byID := indexByID(lenses)

	// spec & standards fall back to vendored.
	if got := byID["spec"].ResolvedSource; got != protocol.LensResolvedVendored {
		t.Errorf("spec source = %q, want vendored", got)
	}
	if got := byID["security"].ResolvedSource; got != protocol.LensResolvedVendored {
		t.Errorf("security source = %q, want vendored", got)
	}

	// verification hits external + detects companion principle-prove-it-works.
	ver := byID["verification"]
	if ver.ResolvedSource != protocol.LensResolvedExternal {
		t.Errorf("verification source = %q, want external", ver.ResolvedSource)
	}
	wantComp := filepath.Join(homeDir, ".agents", "skills", "principle-prove-it-works")
	if !slices.Contains(ver.CompanionDirs, wantComp) {
		t.Errorf("verification CompanionDirs = %v, want %s", ver.CompanionDirs, wantComp)
	}
	if !hasWarningCode(ver.CompatibilityWarnings, CompatNestedSubagentSpawn) {
		t.Errorf("verification warnings = %+v, want %s", ver.CompatibilityWarnings, CompatNestedSubagentSpawn)
	}

	verDirs, err := MaterializeAssets(t.TempDir(), &ver)
	if err != nil {
		t.Fatalf("MaterializeAssets(external verification) error = %v", err)
	}
	if len(verDirs) != 2 {
		t.Errorf("external verification ReadOnlyDirs = %v, want 2 dirs (primary + companion)", verDirs)
	}

	// correctness hits external and emits 3 compatibility warnings.
	corr := byID["correctness"]
	for _, code := range []string{CompatHardcodedScriptCall, CompatInteractivePromptTool, CompatInPlaceFileEdit} {
		if !hasWarningCode(corr.CompatibilityWarnings, code) {
			t.Errorf("correctness warnings = %+v, want %s", corr.CompatibilityWarnings, code)
		}
	}

	// simplification hits repo .agents/skills/ + companion ponytail.
	simp := byID["simplification"]
	if simp.ResolvedSource != protocol.LensResolvedRepo {
		t.Errorf("simplification source = %q, want repo", simp.ResolvedSource)
	}
	wantPonytail := filepath.Join(repoRoot, ".agents", "skills", "ponytail")
	if !slices.Contains(simp.CompanionDirs, wantPonytail) {
		t.Errorf("simplification CompanionDirs = %v, want %s", simp.CompanionDirs, wantPonytail)
	}

	// Custom <CR_HOME>/lenses/payments.md
	pay := byID["payments"]
	if pay.ResolvedSource != protocol.LensResolvedExternal {
		t.Errorf("payments source = %q, want external", pay.ResolvedSource)
	}
	if pay.Always {
		t.Errorf("payments Always = true, want false when paths are set")
	}
	if pay.Runner != "codex" || pay.Model != "o3" {
		t.Errorf("payments runner/model = %s/%s, want codex/o3", pay.Runner, pay.Model)
	}

	// Native command lens
	native := byID["native_codex"]
	if native.ResolvedSource != protocol.LensResolvedNativeCmd {
		t.Errorf("native_codex source = %q, want native_cmd", native.ResolvedSource)
	}
	if !slices.Equal(native.Command, []string{"codex", "review"}) {
		t.Errorf("native_codex command = %v, want [codex review]", native.Command)
	}
}

func TestSourceVendoredLockbackAndExternalMissing(t *testing.T) {
	repoRoot := t.TempDir()
	homeDir := t.TempDir()

	// Put external review skill in HOME.
	writeTestFile(t, filepath.Join(homeDir, ".agents", "skills", "review", "SKILL.md"),
		"---\nname: review\n---\nAUTO-FIX everything and AskUserQuestion.\n")

	// Lock correctness back to vendored.
	cfg := config.Default()
	corrCfg := cfg.Lenses["correctness"]
	corrCfg.Source = protocol.LensSourceVendored
	cfg.Lenses["correctness"] = corrCfg

	lenses, err := ResolveAll(repoRoot, homeDir, t.TempDir(), &cfg)
	if err != nil {
		t.Fatalf("ResolveAll() error = %v", err)
	}
	corr := indexByID(lenses)["correctness"]
	if corr.ResolvedSource != protocol.LensResolvedVendored {
		t.Errorf("correctness source = %q, want vendored", corr.ResolvedSource)
	}
	if len(corr.CompatibilityWarnings) != 0 {
		t.Errorf("correctness warnings = %+v, want empty", corr.CompatibilityWarnings)
	}

	// Require external skill that does not exist.
	secCfg := cfg.Lenses["security"]
	secCfg.Source = protocol.LensSourceExternal
	cfg.Lenses["security"] = secCfg

	_, err = ResolveAll(repoRoot, homeDir, t.TempDir(), &cfg)
	if err == nil {
		t.Fatalf("expected error when source: external skill is missing")
	}
	if !strings.Contains(err.Error(), "npx skills add") {
		t.Errorf("expected install hint in error, got %q", err.Error())
	}
}

func TestShouldActivate(t *testing.T) {
	cfg := config.Default()
	lenses, err := ResolveAll(t.TempDir(), t.TempDir(), t.TempDir(), &cfg)
	if err != nil {
		t.Fatalf("ResolveAll() error = %v", err)
	}
	byID := indexByID(lenses)

	sec := byID["security"]
	if ShouldActivate(&sec, []string{"README.md", "internal/ui/table.go"}) {
		t.Errorf("security should not activate on unrelated files")
	}
	for _, sensitive := range []string{
		"internal/auth/jwt.go",
		"pkg/sql/query.go",
		"server/api/handler.go",
		"go.mod",
		"package.json",
		"Cargo.toml",
	} {
		if !ShouldActivate(&sec, []string{sensitive}) {
			t.Errorf("security should activate on %q", sensitive)
		}
	}

	spec := byID["spec"]
	if !ShouldActivate(&spec, []string{"README.md"}) {
		t.Errorf("always-on spec lens should activate")
	}
	spec.Enabled = false
	if ShouldActivate(&spec, []string{"README.md"}) {
		t.Errorf("disabled lens should not activate")
	}
}

func indexByID(lenses []ResolvedLens) map[string]ResolvedLens {
	out := make(map[string]ResolvedLens, len(lenses))
	for i := range lenses {
		out[lenses[i].ID] = lenses[i]
	}
	return out
}

func hasWarningCode(warns []protocol.CompatibilityWarning, code string) bool {
	for _, w := range warns {
		if w.Code == code {
			return true
		}
	}
	return false
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}
