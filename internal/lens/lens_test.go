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

	wantIDs := []string{"spec", "standards", "architecture", "correctness", "simplification", "verification", "security"}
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

func TestVendoredSimplificationDeShelledSingleResponsibility(t *testing.T) {
	simplification, ok := VendoredSkillContent("simplification")
	if !ok {
		t.Fatal("missing vendored simplification SKILL.md")
	}
	ponytailBytes, err := vendoredFS.ReadFile("vendored/simplification/ponytail/SKILL.md")
	if err != nil {
		t.Fatalf("missing vendored simplification/ponytail/SKILL.md: %v", err)
	}
	ponytail := string(ponytailBytes)

	removedFromSimplification := []string{
		"Out of Scope",
		"Spec",
		"Read the companion ponytail/SKILL.md",
		"Before you write",
		"callers of every changed function",
		"Check whether a signature",
		"breaks callers outside the diff",
	}
	for _, needle := range removedFromSimplification {
		if strings.Contains(simplification, needle) {
			t.Errorf("vendored simplification SKILL.md must strip %q (upstream sync regression)", needle)
		}
	}
	removedFromPonytail := []string{
		"Out of Scope",
		"Spec",
		"Before you write",
		"The smallest complete change",
		"grep every caller",
	}
	for _, needle := range removedFromPonytail {
		if strings.Contains(ponytail, needle) {
			t.Errorf("vendored ponytail SKILL.md must strip %q (upstream sync regression)", needle)
		}
	}

	retainedSimplification := []string{
		"Never cut:",
		"shortcut:",
		"Lazy, Not Sloppy",
		"Delete-and-Simplify",
		"<cr_shard_context>",
		"<cr_global_header>",
		"Dead-code guardrail",
		"exported symbol",
		"<cr_callers>",
		"<cr_unexpanded>",
		"unused dead code",
	}
	for _, needle := range retainedSimplification {
		if !strings.Contains(simplification, needle) {
			t.Errorf("vendored simplification SKILL.md missing retained contract %q", needle)
		}
	}
	retainedPonytail := []string{"Never cut:", "shortcut:"}
	for _, needle := range retainedPonytail {
		if !strings.Contains(ponytail, needle) {
			t.Errorf("vendored ponytail SKILL.md missing retained protection %q", needle)
		}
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

func TestDefaultVendoredIsolationAndOrthogonalResolution(t *testing.T) {
	repoRoot := t.TempDir()
	homeDir := t.TempDir()
	crHome := t.TempDir()

	// Populate system ~/.agents/skills/ and repo .agents/skills/ with matching upstream names.
	// With default config (no skill:), built-in lenses MUST stay locked to vendored with 0 warnings.
	writeTestFile(t, filepath.Join(homeDir, ".agents", "skills", "code-review", "SKILL.md"),
		"---\nname: code-review\n---\nAsk the user and spawn parallel sub-agents.\n")
	writeTestFile(t, filepath.Join(homeDir, ".agents", "skills", "interrogate", "SKILL.md"),
		"---\nname: interrogate\n---\nSpawn each adversary as a general-purpose subagent.\n")
	writeTestFile(t, filepath.Join(homeDir, ".agents", "skills", "principle-prove-it-works", "SKILL.md"),
		"---\nname: principle-prove-it-works\n---\nProve it.\n")
	writeTestFile(t, filepath.Join(homeDir, ".agents", "skills", "review", "SKILL.md"),
		"---\nname: review\n---\nRun ~/.claude/skills/gstack/bin/gstack-diff-scope and AskUserQuestion or AUTO-FIX.\n")
	writeTestFile(t, filepath.Join(repoRoot, ".agents", "skills", "ponytail-review", "SKILL.md"),
		"---\nname: ponytail-review\n---\nProject lean review.\n")
	writeTestFile(t, filepath.Join(repoRoot, ".agents", "skills", "ponytail", "SKILL.md"),
		"---\nname: ponytail\n---\nCompanion ponytail.\n")

	// First verify default isolation ignores ~/.agents/skills/ and repo .agents/skills/.
	defaultCfg := config.Default()
	defaultLenses, err := ResolveAll(repoRoot, homeDir, t.TempDir(), &defaultCfg)
	if err != nil {
		t.Fatalf("ResolveAll(default) error = %v", err)
	}
	for _, l := range defaultLenses {
		if l.ResolvedSource != protocol.LensResolvedVendored {
			t.Errorf("default lens %q source = %q, want vendored", l.ID, l.ResolvedSource)
		}
		if len(l.CompatibilityWarnings) != 0 {
			t.Errorf("default lens %q unexpected compatibility warnings: %+v", l.ID, l.CompatibilityWarnings)
		}
	}

	// Custom <CR_HOME>/lenses/*.md overrides default vendored when skill:/command: unset.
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

	// Custom direct path skill file.
	customSkillPath := filepath.Join(repoRoot, "custom-skills", "direct-sec.md")
	writeTestFile(t, customSkillPath, "# Direct security skill\nCheck SSRF.\n")

	cfg := config.Default()
	// Quadrant 3: runner + explicit skill (home + companion, repo + companion, direct path).
	verCfg := cfg.Lenses["verification"]
	verCfg.Skill = "interrogate"
	cfg.Lenses["verification"] = verCfg

	corrCfg := cfg.Lenses["correctness"]
	corrCfg.Skill = "review"
	cfg.Lenses["correctness"] = corrCfg

	simpCfg := cfg.Lenses["simplification"]
	simpCfg.Skill = "ponytail-review"
	cfg.Lenses["simplification"] = simpCfg

	secCfg := cfg.Lenses["security"]
	secCfg.Skill = "custom-skills/direct-sec.md"
	cfg.Lenses["security"] = secCfg

	// Quadrant 1: standalone native command (no skill).
	cfg.Lenses["native_codex"] = config.LensConfig{
		Enabled: true,
		Always:  true,
		Command: []string{"codex", "review"},
	}

	// Quadrant 2: custom command + explicit skill (orthogonal composition).
	cfg.Lenses["custom_cmd_skill"] = config.LensConfig{
		Enabled: true,
		Always:  true,
		Command: []string{"custom-cli", "-p"},
		Skill:   "review",
	}

	lenses, err := ResolveAll(repoRoot, homeDir, crHome, &cfg)
	if err != nil {
		t.Fatalf("ResolveAll() error = %v", err)
	}
	byID := indexByID(lenses)

	// spec & standards stay vendored.
	if got := byID["spec"].ResolvedSource; got != protocol.LensResolvedVendored {
		t.Errorf("spec source = %q, want vendored", got)
	}
	if got := byID["standards"].ResolvedSource; got != protocol.LensResolvedVendored {
		t.Errorf("standards source = %q, want vendored", got)
	}

	// security uses direct relative path inside repo.
	sec := byID["security"]
	if sec.ResolvedSource != protocol.LensResolvedRepo || !strings.Contains(sec.SkillContent, "Check SSRF") {
		t.Errorf("security direct path = (%q, %q), want repo direct-sec.md", sec.ResolvedSource, sec.OriginPath)
	}

	// verification hits explicit external + detects companion principle-prove-it-works.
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

	// Quadrant 1: standalone native command lens.
	native := byID["native_codex"]
	if native.ResolvedSource != protocol.LensResolvedNativeCmd {
		t.Errorf("native_codex source = %q, want native_cmd", native.ResolvedSource)
	}
	if !slices.Equal(native.Command, []string{"codex", "review"}) || native.SkillContent != "" {
		t.Errorf("native_codex unexpected command/skill: cmd=%v skill=%q", native.Command, native.SkillContent)
	}

	// Quadrant 2: custom command + explicit skill.
	combo := byID["custom_cmd_skill"]
	if combo.ResolvedSource != protocol.LensResolvedNativeCmd {
		t.Errorf("custom_cmd_skill source = %q, want native_cmd", combo.ResolvedSource)
	}
	if !slices.Equal(combo.Command, []string{"custom-cli", "-p"}) {
		t.Errorf("custom_cmd_skill command = %v, want [custom-cli -p]", combo.Command)
	}
	if !strings.Contains(combo.SkillContent, "gstack-diff-scope") || combo.ExternalDir == "" {
		t.Errorf("custom_cmd_skill missing loaded skill content/dir: dir=%q content=%q", combo.ExternalDir, combo.SkillContent)
	}
	if len(combo.CompatibilityWarnings) == 0 {
		t.Errorf("custom_cmd_skill expected compatibility warnings from external skill")
	}
}

func TestExplicitSkillOverridesGlobalAndMissingErrors(t *testing.T) {
	repoRoot := t.TempDir()
	homeDir := t.TempDir()
	crHome := t.TempDir()

	// Both <CR_HOME>/lenses/correctness.md and explicit skill exist -> explicit skill wins.
	writeTestFile(t, filepath.Join(crHome, "lenses", "correctness.md"), "---\nname: correctness\n---\nGlobal fallback.\n")
	writeTestFile(t, filepath.Join(homeDir, ".agents", "skills", "review", "SKILL.md"),
		"---\nname: review\n---\nExplicit external skill.\n")

	cfg := config.Default()
	corrCfg := cfg.Lenses["correctness"]
	corrCfg.Skill = "review"
	cfg.Lenses["correctness"] = corrCfg

	lenses, err := ResolveAll(repoRoot, homeDir, crHome, &cfg)
	if err != nil {
		t.Fatalf("ResolveAll() error = %v", err)
	}
	corr := indexByID(lenses)["correctness"]
	if corr.ResolvedSource != protocol.LensResolvedExternal || !strings.Contains(corr.SkillContent, "Explicit external skill") {
		t.Errorf("expected explicit skill to override global lens, got source=%q content=%q", corr.ResolvedSource, corr.SkillContent)
	}

	// Configured missing skill returns actionable error.
	secCfg := cfg.Lenses["security"]
	secCfg.Skill = "does-not-exist"
	cfg.Lenses["security"] = secCfg

	_, err = ResolveAll(repoRoot, homeDir, crHome, &cfg)
	if err == nil {
		t.Fatalf("expected error when configured skill is missing")
	}
	if !strings.Contains(err.Error(), "npx skills add") {
		t.Errorf("expected install hint in error, got %q", err.Error())
	}

	// Configured missing skill path returns error.
	secCfg.Skill = "missing/custom.md"
	cfg.Lenses["security"] = secCfg
	if _, pathErr := ResolveAll(repoRoot, homeDir, crHome, &cfg); pathErr == nil {
		t.Fatalf("expected error when configured skill path is missing")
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

func TestVendoredArchitectureSingleSourceParity(t *testing.T) {
	vfs, err := VendoredFS()
	if err != nil {
		t.Fatalf("VendoredFS() error = %v", err)
	}
	embeddedRaw, err := vfs.Open("architecture/principle-four-plane-falsification/SKILL.md")
	if err != nil {
		t.Fatalf("open embedded principle-four-plane-falsification/SKILL.md: %v", err)
	}
	defer func() { _ = embeddedRaw.Close() }()

	stat, err := embeddedRaw.Stat()
	if err != nil || stat.Size() == 0 {
		t.Fatalf("embedded principle-four-plane-falsification/SKILL.md must be non-empty: stat=%v err=%v", stat, err)
	}
	compBytes, err := vendoredFS.ReadFile("vendored/architecture/principle-four-plane-falsification/SKILL.md")
	if err != nil {
		t.Fatalf("read embedded companion: %v", err)
	}
	_, body, err := parseFrontmatter(string(compBytes))
	if err != nil {
		t.Fatalf("parseFrontmatter: %v", err)
	}
	canonicalBytes, err := os.ReadFile(filepath.Join("..", "..", "docs", "agents", "architecture-falsification.md"))
	if err != nil {
		t.Fatalf("read canonical docs/agents/architecture-falsification.md: %v", err)
	}
	if strings.TrimLeft(body, "\r\n") != string(canonicalBytes) {
		t.Fatalf("vendored architecture companion body drifted from docs/agents/architecture-falsification.md")
	}
}

func TestResolveAllPopulatesCompanionSkillsRegression(t *testing.T) {
	cfg := config.Default()
	lenses, err := ResolveAll(t.TempDir(), t.TempDir(), t.TempDir(), &cfg)
	if err != nil {
		t.Fatalf("ResolveAll() error = %v", err)
	}
	byID := indexByID(lenses)

	wantCompanions := map[string]string{
		"architecture":   "principle-four-plane-falsification",
		"verification":   "principle-prove-it-works",
		"simplification": "ponytail",
	}
	for lensID, wantName := range wantCompanions {
		l := byID[lensID]
		if len(l.CompanionSkills) != 1 || l.CompanionSkills[0].Name != wantName || strings.TrimSpace(l.CompanionSkills[0].Content) == "" {
			t.Errorf("lens %q CompanionSkills = %+v, want single non-empty %q", lensID, l.CompanionSkills, wantName)
		}
	}
	if len(byID["correctness"].CompanionSkills) != 0 {
		t.Errorf("correctness CompanionSkills = %+v, want empty (checklist.md must not be auto-inlined)", byID["correctness"].CompanionSkills)
	}

	// External skill resolution must also populate CompanionSkills from CompanionDirs.
	repoRoot := t.TempDir()
	extSkill := filepath.Join(repoRoot, ".agents", "skills", "architecture", "SKILL.md")
	extComp := filepath.Join(repoRoot, ".agents", "skills", "principle-four-plane-falsification", "SKILL.md")
	writeTestFile(t, extSkill, "# External Arch\n")
	writeTestFile(t, extComp, "# External Four Plane Principle\n")

	cfgExt := config.Default()
	ac := cfgExt.Lenses["architecture"]
	ac.Skill = "architecture"
	cfgExt.Lenses["architecture"] = ac
	extLenses, err := ResolveAll(repoRoot, t.TempDir(), t.TempDir(), &cfgExt)
	if err != nil {
		t.Fatalf("ResolveAll(external) error = %v", err)
	}
	extArch := indexByID(extLenses)["architecture"]
	if len(extArch.CompanionSkills) != 1 || extArch.CompanionSkills[0].Name != "principle-four-plane-falsification" ||
		!strings.Contains(extArch.CompanionSkills[0].Content, "External Four Plane Principle") {
		t.Fatalf("external CompanionSkills = %+v, want loaded companion body", extArch.CompanionSkills)
	}
}

func TestGlobalMarkdownRunnerAwareModelDefaults(t *testing.T) {
	repoRoot := t.TempDir()
	homeDir := t.TempDir()
	crHome := t.TempDir()

	writeTestFile(t, filepath.Join(crHome, "lenses", "default_agy.md"), "# Default Agy Lens\nCheck invariants.\n")
	writeTestFile(t, filepath.Join(crHome, "lenses", "codex_no_model.md"), "---\nrunner: codex\n---\n# Codex Lens\n")
	writeTestFile(t, filepath.Join(crHome, "lenses", "spec.md"), "---\nrunner: codex\n---\n# Codex Spec Override\n")
	writeTestFile(t, filepath.Join(crHome, "lenses", "opt_out.md"), "---\nmodel: \"\"\n---\n# Standalone Opt Out\n")
	writeTestFile(t, filepath.Join(crHome, "lenses", "standards.md"), "---\nmodel: \"\"\n---\n# Standards Opt Out\n")
	writeTestFile(t, filepath.Join(crHome, "lenses", "correctness.md"), "---\nrunner: agy\nmodel: \"\"\n---\n# Correctness Agy Opt Out\n")
	writeTestFile(t, filepath.Join(crHome, "lenses", "architecture.md"), "---\nrunner: agy\n---\n# Architecture Agy Default\n")

	cfg := config.Default()
	corr := cfg.Lenses["correctness"]
	corr.Runner = "codex"
	corr.Model = "o3"
	cfg.Lenses["correctness"] = corr
	arch := cfg.Lenses["architecture"]
	arch.Runner = "codex"
	arch.Model = "o3"
	cfg.Lenses["architecture"] = arch

	lenses, err := ResolveAll(repoRoot, homeDir, crHome, &cfg)
	if err != nil {
		t.Fatalf("ResolveAll() error = %v", err)
	}
	byID := indexByID(lenses)

	if got := byID["default_agy"]; got.Runner != config.DefaultRunner || got.Model != config.DefaultLensModel {
		t.Errorf("default_agy runner/model = %q/%q, want %q/%q", got.Runner, got.Model, config.DefaultRunner, config.DefaultLensModel)
	}
	if got := byID["codex_no_model"]; got.Runner != "codex" || got.Model != "" {
		t.Errorf("codex_no_model runner/model = %q/%q, want codex/\"\"", got.Runner, got.Model)
	}
	if got := byID["spec"]; got.Runner != "codex" || got.Model != "" {
		t.Errorf("spec override runner/model = %q/%q, want codex/\"\"", got.Runner, got.Model)
	}
	if got := byID["opt_out"]; got.Runner != config.DefaultRunner || got.Model != "" {
		t.Errorf("opt_out runner/model = %q/%q, want %q/\"\"", got.Runner, got.Model, config.DefaultRunner)
	}
	if got := byID["standards"]; got.Runner != config.DefaultRunner || got.Model != "" {
		t.Errorf("standards opt-out runner/model = %q/%q, want %q/\"\"", got.Runner, got.Model, config.DefaultRunner)
	}
	if got := byID["correctness"]; got.Runner != config.DefaultRunner || got.Model != "" {
		t.Errorf("correctness codex->agy opt-out runner/model = %q/%q, want %q/\"\"", got.Runner, got.Model, config.DefaultRunner)
	}
	if got := byID["architecture"]; got.Runner != config.DefaultRunner || got.Model != config.DefaultArchitectureModel {
		t.Errorf("architecture codex->agy default runner/model = %q/%q, want %q/%q", got.Runner, got.Model, config.DefaultRunner, config.DefaultArchitectureModel)
	}

	// Switching runner to agy on a native command lens with omitted model must keep Model empty.
	cmdItem := ResolvedLens{
		ID:      "native_cmd",
		Runner:  "codex",
		Model:   "",
		Command: []string{"codex", "review"},
	}
	applyFrontmatter(&cmdItem, &Frontmatter{Runner: config.DefaultRunner})
	if cmdItem.Runner != config.DefaultRunner || cmdItem.Model != "" {
		t.Errorf("native_cmd after runner:agy frontmatter = %q/%q, want %q/\"\"", cmdItem.Runner, cmdItem.Model, config.DefaultRunner)
	}
}

func TestQoderSkillsDiscoveryPrecedenceAndCompanions(t *testing.T) {
	// Precedence: repo .agents/skills > repo .qoder/skills > home .agents/skills > home .qoder/skills.
	repoRoot := t.TempDir()
	homeDir := t.TempDir()
	crHome := t.TempDir()

	// Helper to configure correctness lens with a single skill name.
	resolveCorrectness := func(skillName string) ResolvedLens {
		t.Helper()
		cfg := config.Default()
		c := cfg.Lenses["correctness"]
		c.Skill = skillName
		cfg.Lenses["correctness"] = c
		lenses, err := ResolveAll(repoRoot, homeDir, crHome, &cfg)
		if err != nil {
			t.Fatalf("ResolveAll(skill=%q) error = %v", skillName, err)
		}
		return indexByID(lenses)["correctness"]
	}

	const skillName = "custom-qoder-review"
	// Tier 4: home .qoder/skills
	tier4 := filepath.Join(homeDir, ".qoder", "skills", skillName, "SKILL.md")
	writeTestFile(t, tier4, "# Tier 4 home qoder\n")
	if got := resolveCorrectness(skillName); got.ResolvedSource != protocol.LensResolvedExternal || got.OriginPath != tier4 {
		t.Fatalf("tier 4 got (%q, %q), want (external, %q)", got.ResolvedSource, got.OriginPath, tier4)
	}

	// Tier 3: home .agents/skills overrides home .qoder/skills
	tier3 := filepath.Join(homeDir, ".agents", "skills", skillName, "SKILL.md")
	writeTestFile(t, tier3, "# Tier 3 home agents\n")
	if got := resolveCorrectness(skillName); got.ResolvedSource != protocol.LensResolvedExternal || got.OriginPath != tier3 {
		t.Fatalf("tier 3 got (%q, %q), want (external, %q)", got.ResolvedSource, got.OriginPath, tier3)
	}

	// Tier 2: repo .qoder/skills overrides home .agents/skills and home .qoder/skills
	tier2 := filepath.Join(repoRoot, ".qoder", "skills", skillName, "SKILL.md")
	writeTestFile(t, tier2, "# Tier 2 repo qoder\n")
	if got := resolveCorrectness(skillName); got.ResolvedSource != protocol.LensResolvedRepo || got.OriginPath != tier2 {
		t.Fatalf("tier 2 got (%q, %q), want (repo, %q)", got.ResolvedSource, got.OriginPath, tier2)
	}

	// Tier 1: repo .agents/skills overrides all lower tiers
	tier1 := filepath.Join(repoRoot, ".agents", "skills", skillName, "SKILL.md")
	writeTestFile(t, tier1, "# Tier 1 repo agents\n")
	if got := resolveCorrectness(skillName); got.ResolvedSource != protocol.LensResolvedRepo || got.OriginPath != tier1 {
		t.Fatalf("tier 1 got (%q, %q), want (repo, %q)", got.ResolvedSource, got.OriginPath, tier1)
	}

	// Companion skill loading from repo .qoder/skills/ and home .qoder/skills/.
	repoQoderInterrogate := filepath.Join(repoRoot, ".qoder", "skills", "interrogate", "SKILL.md")
	repoQoderCompanion := filepath.Join(repoRoot, ".qoder", "skills", "principle-prove-it-works", "SKILL.md")
	writeTestFile(t, repoQoderInterrogate, "# Repo Qoder Interrogate\nSpawn each adversary as a general-purpose subagent.\n")
	writeTestFile(t, repoQoderCompanion, "# Repo Qoder Prove It\n")

	homeQoderPonytailReview := filepath.Join(homeDir, ".qoder", "skills", "ponytail-review", "SKILL.md")
	homeQoderPonytail := filepath.Join(homeDir, ".qoder", "skills", "ponytail", "SKILL.md")
	writeTestFile(t, homeQoderPonytailReview, "# Home Qoder Ponytail Review\n")
	writeTestFile(t, homeQoderPonytail, "# Home Qoder Ponytail\n")

	cfg := config.Default()
	ver := cfg.Lenses["verification"]
	ver.Skill = "interrogate"
	cfg.Lenses["verification"] = ver
	simp := cfg.Lenses["simplification"]
	simp.Skill = "ponytail-review"
	cfg.Lenses["simplification"] = simp

	lenses, err := ResolveAll(repoRoot, homeDir, crHome, &cfg)
	if err != nil {
		t.Fatalf("ResolveAll(qoder companions) error = %v", err)
	}
	byID := indexByID(lenses)

	gotVer := byID["verification"]
	if gotVer.ResolvedSource != protocol.LensResolvedRepo || gotVer.OriginPath != repoQoderInterrogate {
		t.Errorf("verification got (%q, %q), want (repo, %q)", gotVer.ResolvedSource, gotVer.OriginPath, repoQoderInterrogate)
	}
	wantVerCompDir := filepath.Dir(repoQoderCompanion)
	if !slices.Contains(gotVer.CompanionDirs, wantVerCompDir) {
		t.Errorf("verification CompanionDirs = %v, want %s", gotVer.CompanionDirs, wantVerCompDir)
	}
	if len(gotVer.CompanionSkills) != 1 || gotVer.CompanionSkills[0].Name != "principle-prove-it-works" ||
		!strings.Contains(gotVer.CompanionSkills[0].Content, "Repo Qoder Prove It") {
		t.Errorf("verification CompanionSkills = %+v, want repo qoder companion", gotVer.CompanionSkills)
	}
	if !hasWarningCode(gotVer.CompatibilityWarnings, CompatNestedSubagentSpawn) {
		t.Errorf("verification warnings = %+v, want %s", gotVer.CompatibilityWarnings, CompatNestedSubagentSpawn)
	}
	verDirs, err := MaterializeAssets(t.TempDir(), &gotVer)
	if err != nil || len(verDirs) != 2 {
		t.Errorf("MaterializeAssets(repo qoder verification) = (%v, %v), want 2 dirs", verDirs, err)
	}

	gotSimp := byID["simplification"]
	if gotSimp.ResolvedSource != protocol.LensResolvedExternal || gotSimp.OriginPath != homeQoderPonytailReview {
		t.Errorf("simplification got (%q, %q), want (external, %q)", gotSimp.ResolvedSource, gotSimp.OriginPath, homeQoderPonytailReview)
	}
	wantSimpCompDir := filepath.Dir(homeQoderPonytail)
	if !slices.Contains(gotSimp.CompanionDirs, wantSimpCompDir) {
		t.Errorf("simplification CompanionDirs = %v, want %s", gotSimp.CompanionDirs, wantSimpCompDir)
	}
	if len(gotSimp.CompanionSkills) != 1 || gotSimp.CompanionSkills[0].Name != "ponytail" ||
		!strings.Contains(gotSimp.CompanionSkills[0].Content, "Home Qoder Ponytail") {
		t.Errorf("simplification CompanionSkills = %+v, want home qoder companion", gotSimp.CompanionSkills)
	}

	// Missing skill error must list all four candidate paths in precedence order.
	missingCfg := config.Default()
	mc := missingCfg.Lenses["security"]
	mc.Skill = "missing-qoder-skill"
	missingCfg.Lenses["security"] = mc
	_, err = ResolveAll(repoRoot, homeDir, crHome, &missingCfg)
	if err == nil {
		t.Fatalf("expected error for missing skill")
	}
	errMsg := err.Error()
	wantPaths := []string{
		".agents/skills/missing-qoder-skill/SKILL.md",
		".qoder/skills/missing-qoder-skill/SKILL.md",
		"~/.agents/skills/missing-qoder-skill/SKILL.md",
		"~/.qoder/skills/missing-qoder-skill/SKILL.md",
	}
	prevIdx := -1
	for _, p := range wantPaths {
		idx := strings.Index(errMsg, p)
		if idx < 0 {
			t.Errorf("missing skill error %q lacks path %q", errMsg, p)
			continue
		}
		if idx <= prevIdx {
			t.Errorf("missing skill error %q paths out of order at %q", errMsg, p)
		}
		prevIdx = idx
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
