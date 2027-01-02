package lens

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/pathglob"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/runner"
)

const (
	globalLensesSubdir = "lenses"
	agentsSkillsSubdir = ".agents/skills"
	claudeSkillsSubdir = ".claude/skills"
	qoderSkillsSubdir  = ".qoder/skills"
)

var canonicalLensOrder = []string{
	"spec",
	"standards",
	config.LensIDArchitecture,
	"correctness",
	"simplification",
	"verification",
	"security",
}

var companionSkillMap = map[string][]string{
	"ponytail-review":         {"ponytail"},
	"interrogate":             {"principle-prove-it-works"},
	config.LensIDArchitecture: {"principle-four-plane-falsification"},
}

// ResolvedLens represents a single Review Lens after three-tier resolution,
// companion directory discovery, and compatibility linting.
type ResolvedLens struct {
	ID                    string
	Enabled               bool
	Always                bool
	Paths                 []string
	ResolvedSource        protocol.LensResolvedSource
	OriginPath            string
	Runner                string
	Model                 string
	Tier                  string
	ModelExplicit         bool
	ConfigModelExplicit   bool
	HasExplicitOverride   bool
	HeavyHost             bool
	AbsorbedLenses        []string
	ZeroTool              bool
	SandboxMode           protocol.SandboxMode
	Timeout               time.Duration
	AxisFocus             string
	Command               []string
	SkillContent          string
	VendoredSubdir        string
	ExternalDir           string
	CompanionDirs         []string
	CompanionSkills       []CompanionSkill
	CompatibilityWarnings []protocol.CompatibilityWarning
}

// ResolveAll resolves all configured Review Lenses and custom <CR_HOME>/lenses/*.md
// definitions using zero-network resolution: built-in vendored baseline by default
// (unless <CR_HOME>/lenses/<id>.md exists), with orthogonal skill and command overrides.
func ResolveAll(repoRoot, homeDir, crHome string, cfg *config.Config) ([]ResolvedLens, error) {
	if cfg == nil {
		return nil, errors.New("config must not be nil")
	}

	globalLensFiles, err := discoverGlobalLensFiles(crHome)
	if err != nil {
		return nil, err
	}

	ids := orderedLensIDs(cfg.Lenses, globalLensFiles)
	resolved := make([]ResolvedLens, 0, len(ids))

	for _, id := range ids {
		lensCfg, hasCfg := cfg.Lenses[id]
		if !hasCfg {
			runnerName, modelName, configExplicit := fallbackLensModelRouting(cfg, id)
			lensCfg = config.LensConfig{
				Enabled:             true,
				Always:              true,
				SandboxMode:         protocol.SandboxRepoReadOnly,
				Runner:              runnerName,
				Model:               modelName,
				ConfigModelExplicit: configExplicit,
			}
		}

		globalFile := globalLensFiles[id]
		item, err := resolveOne(id, repoRoot, homeDir, &lensCfg, globalFile)
		if err != nil {
			return nil, err
		}
		if err := validateHeavyResolvedLens(&item); err != nil {
			return nil, err
		}
		resolved = append(resolved, item)
	}

	return resolved, nil
}

func fallbackLensModelRouting(cfg *config.Config, id string) (runnerName, modelName string, configModelExplicit bool) {
	tier := cfg.Models.Light
	if id == config.LensIDArchitecture {
		tier = cfg.Models.Heavy
	}
	runnerName = strings.TrimSpace(tier.Runner)
	if runnerName == "" {
		runnerName = config.DefaultRunner
	}
	modelName = tier.Model
	if strings.TrimSpace(modelName) == "" && config.CanonicalRunnerName(runnerName) == config.CanonicalRunnerName(config.DefaultRunner) {
		modelName = config.DefaultLensModelForID(id)
	}
	return runnerName, modelName, tier.ModelExplicit
}

func validateHeavyResolvedLens(item *ResolvedLens) error {
	if item == nil || !item.Enabled || len(item.Command) > 0 {
		return nil
	}
	if config.LensTier(item.ID, item.Tier) != "heavy" {
		return nil
	}
	window := runner.ResolveModelContextWindow(item.Runner, item.Model)
	if window < runner.ContextWindow64K {
		return fmt.Errorf("lens %q resolves to model %q with context window %d tokens (< 64k); heavy roles require at least %d tokens", item.ID, item.Model, window, runner.ContextWindow64K)
	}
	return nil
}

// ToListEnvelope converts resolved lenses into the cr lens list --json wire payload.
func ToListEnvelope(lenses []ResolvedLens) protocol.LensListEnvelope {
	items := make([]protocol.LensListItem, 0, len(lenses))
	for i := range lenses {
		l := &lenses[i]
		paths := l.Paths
		if paths == nil {
			paths = make([]string, 0)
		} else {
			paths = slices.Clone(paths)
		}
		warns := l.CompatibilityWarnings
		if warns == nil {
			warns = make([]protocol.CompatibilityWarning, 0)
		} else {
			warns = slices.Clone(warns)
		}
		items = append(items, protocol.LensListItem{
			ID:                    l.ID,
			Enabled:               l.Enabled,
			Always:                l.Always,
			Paths:                 paths,
			ResolvedSource:        l.ResolvedSource,
			OriginPath:            l.OriginPath,
			Runner:                l.Runner,
			Model:                 l.Model,
			SandboxMode:           l.SandboxMode,
			AxisFocus:             l.AxisFocus,
			CompatibilityWarnings: warns,
		})
	}
	return protocol.LensListEnvelope{
		SchemaVersion: protocol.SchemaVersion,
		Lenses:        items,
	}
}

// ShouldActivate reports whether lens should run for the given changed file paths.
func ShouldActivate(lens *ResolvedLens, changedFiles []string) bool {
	if lens == nil || !lens.Enabled {
		return false
	}
	if lens.Always || len(lens.Paths) == 0 {
		return true
	}
	for _, file := range changedFiles {
		for _, pattern := range lens.Paths {
			matched, err := pathglob.Match(pattern, file)
			if err == nil && matched {
				return true
			}
		}
	}
	return false
}

func discoverGlobalLensFiles(crHome string) (map[string]string, error) {
	result := make(map[string]string)
	if strings.TrimSpace(crHome) == "" {
		return result, nil
	}

	dir := filepath.Clean(filepath.Join(crHome, globalLensesSubdir))
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return result, nil
		}
		return nil, fmt.Errorf("read %s: %w", dir, err)
	}

	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".md" {
			continue
		}
		id := strings.TrimSuffix(entry.Name(), ".md")
		if id == "" {
			continue
		}
		result[id] = filepath.Join(dir, entry.Name())
	}
	return result, nil
}

func orderedLensIDs(cfgLenses map[string]config.LensConfig, repoFiles map[string]string) []string {
	seen := make(map[string]bool, len(cfgLenses)+len(repoFiles))
	ids := make([]string, 0, len(cfgLenses)+len(repoFiles))

	for _, id := range canonicalLensOrder {
		_, inCfg := cfgLenses[id]
		_, inRepo := repoFiles[id]
		if inCfg || inRepo {
			seen[id] = true
			ids = append(ids, id)
		}
	}

	var extras []string
	for id := range cfgLenses {
		if !seen[id] {
			seen[id] = true
			extras = append(extras, id)
		}
	}
	for id := range repoFiles {
		if !seen[id] {
			seen[id] = true
			extras = append(extras, id)
		}
	}
	sort.Strings(extras)
	return append(ids, extras...)
}

func resolveOne(id, repoRoot, homeDir string, lensCfg *config.LensConfig, globalFile string) (ResolvedLens, error) {
	item := newBaseResolvedLens(id, lensCfg)
	skillSpec := strings.TrimSpace(lensCfg.Skill)
	hasCmd := len(lensCfg.Command) > 0

	switch {
	// Quadrant 1: standalone native command (no skill).
	case hasCmd && skillSpec == "":
		item.ResolvedSource = protocol.LensResolvedNativeCmd
		item.Command = slices.Clone(lensCfg.Command)
		item.OriginPath = strings.Join(lensCfg.Command, " ")
		return item, nil

	// Quadrant 2: custom command executing an explicit external skill.
	case hasCmd && skillSpec != "":
		ext, err := resolveExternalSkill(&item, repoRoot, homeDir, skillSpec)
		if err != nil {
			return ResolvedLens{}, err
		}
		ext.ResolvedSource = protocol.LensResolvedNativeCmd
		ext.Command = slices.Clone(lensCfg.Command)
		ext.OriginPath = fmt.Sprintf("%s (skill=%s)", strings.Join(lensCfg.Command, " "), ext.OriginPath)
		return ext, nil

	// Quadrant 3: built-in runner executing an explicit external skill.
	case skillSpec != "":
		return resolveExternalSkill(&item, repoRoot, homeDir, skillSpec)

	// Quadrant 4: default (cr-specific <CR_HOME>/lenses/<id>.md, else built-in vendored baseline).
	default:
		if globalFile != "" {
			return resolveGlobalMarkdown(&item, globalFile, repoRoot, homeDir)
		}
		if HasVendored(id) {
			return resolveVendored(&item)
		}
		return ResolvedLens{}, fmt.Errorf("lens %q has no built-in vendored baseline; configure \"skill:\" or \"command:\" in config.yaml, or create <CR_HOME>/lenses/%s.md", id, id)
	}
}

func newBaseResolvedLens(id string, lensCfg *config.LensConfig) ResolvedLens {
	sandbox := lensCfg.SandboxMode
	if sandbox == "" {
		sandbox = protocol.SandboxRepoReadOnly
	}
	paths := make([]string, 0)
	if len(lensCfg.Paths) > 0 {
		paths = slices.Clone(lensCfg.Paths)
	}
	return ResolvedLens{
		ID:                    id,
		Enabled:               lensCfg.Enabled,
		Always:                lensCfg.Always,
		Paths:                 paths,
		Runner:                lensCfg.Runner,
		Model:                 lensCfg.Model,
		Tier:                  lensCfg.Tier,
		ModelExplicit:         lensCfg.ModelExplicit,
		ConfigModelExplicit:   lensCfg.ModelExplicit || lensCfg.ConfigModelExplicit,
		HasExplicitOverride:   lensCfg.RunnerExplicit || lensCfg.ModelExplicit || lensCfg.TierExplicit || strings.TrimSpace(lensCfg.Tier) != "" || strings.TrimSpace(lensCfg.Skill) != "" || len(lensCfg.Command) > 0,
		SandboxMode:           sandbox,
		Timeout:               lensCfg.Timeout.Std(),
		AxisFocus:             lensCfg.AxisFocus,
		CompatibilityWarnings: make([]protocol.CompatibilityWarning, 0),
	}
}

func resolveVendored(item *ResolvedLens) (ResolvedLens, error) {
	content, ok := VendoredSkillContent(item.ID)
	if !ok {
		return ResolvedLens{}, fmt.Errorf("lens %q: no built-in vendored baseline available", item.ID)
	}
	res := *item
	res.ResolvedSource = protocol.LensResolvedVendored
	res.OriginPath = "vendored://" + item.ID
	res.VendoredSubdir = vendoredRootDir + "/" + item.ID
	res.SkillContent = content
	companions, err := VendoredCompanionSkills(item.ID)
	if err != nil {
		return ResolvedLens{}, fmt.Errorf("lens %q: %w", item.ID, err)
	}
	res.CompanionSkills = companions
	res.CompatibilityWarnings = CheckCompatibility(content)
	return res, nil
}

func resolveGlobalMarkdown(item *ResolvedLens, globalFile, repoRoot, homeDir string) (ResolvedLens, error) {
	cleanPath := filepath.Clean(globalFile)
	data, err := os.ReadFile(cleanPath)
	if err != nil {
		return ResolvedLens{}, fmt.Errorf("lens %q: read %s: %w", item.ID, cleanPath, err)
	}

	fm, body, err := parseFrontmatter(string(data))
	if err != nil {
		return ResolvedLens{}, fmt.Errorf("lens %q: %w", item.ID, err)
	}

	applyFrontmatter(item, &fm)
	item.ResolvedSource = protocol.LensResolvedExternal
	item.OriginPath = cleanPath
	item.ExternalDir = filepath.Dir(cleanPath)

	if strings.TrimSpace(fm.Skill) != "" {
		return resolveExternalSkill(item, repoRoot, homeDir, strings.TrimSpace(fm.Skill))
	}

	item.SkillContent = body
	item.CompatibilityWarnings = CheckCompatibility(body)
	return *item, nil
}

func applyFrontmatter(item *ResolvedLens, fm *Frontmatter) {
	if fm.Enabled != nil {
		item.Enabled = *fm.Enabled
	}
	if fm.Always != nil {
		item.Always = *fm.Always
	} else if fm.Paths != nil {
		item.Always = len(fm.Paths) == 0
	}
	if fm.Paths != nil {
		item.Paths = slices.Clone(fm.Paths)
	}
	if fm.AxisFocus != "" {
		item.AxisFocus = fm.AxisFocus
	}
	if fm.SandboxMode != "" {
		item.SandboxMode = fm.SandboxMode
	}
	var runnerPtr *string
	if fm.Runner != "" {
		runnerPtr = &fm.Runner
	}
	prevRunner := item.Runner
	hasCmd := len(item.Command) > 0
	item.Model = config.ReconcileRunnerModel(config.ModelPatchInput{
		PrevRunner: prevRunner,
		PrevModel:  item.Model,
		NewRunner:  runnerPtr,
		NewModel:   fm.Model,
		DefaultFor: config.DefaultLensModelForID(item.ID),
		HadCommand: hasCmd,
		HasCommand: hasCmd,
	})
	if fm.Model != nil {
		item.ModelExplicit = true
	} else if runnerPtr != nil && config.CanonicalRunnerName(*runnerPtr) != config.CanonicalRunnerName(prevRunner) {
		item.ModelExplicit = false
	}
	if fm.Runner != "" {
		item.Runner = fm.Runner
	}
}

type skillSearchRoot struct {
	baseDir string
	subdir  string
	source  protocol.LensResolvedSource
}

func resolveExternalSkill(item *ResolvedLens, repoRoot, homeDir, skillSpec string) (ResolvedLens, error) {
	if isSkillPathSpec(skillSpec) {
		return resolveExternalSkillPath(item, repoRoot, skillSpec)
	}
	roots := []skillSearchRoot{
		{baseDir: repoRoot, subdir: agentsSkillsSubdir, source: protocol.LensResolvedRepo},
		{baseDir: repoRoot, subdir: claudeSkillsSubdir, source: protocol.LensResolvedRepo},
		{baseDir: repoRoot, subdir: qoderSkillsSubdir, source: protocol.LensResolvedRepo},
		{baseDir: homeDir, subdir: agentsSkillsSubdir, source: protocol.LensResolvedExternal},
		{baseDir: homeDir, subdir: claudeSkillsSubdir, source: protocol.LensResolvedExternal},
		{baseDir: homeDir, subdir: qoderSkillsSubdir, source: protocol.LensResolvedExternal},
	}
	for _, root := range roots {
		if root.baseDir == "" {
			continue
		}
		found, ok, err := trySkillDir(item, filepath.Join(root.baseDir, root.subdir, skillSpec), skillSpec, root.source)
		if err != nil {
			return ResolvedLens{}, err
		}
		if ok {
			return found, nil
		}
	}
	return ResolvedLens{}, missingExternalSkillError(item.ID, skillSpec)
}

func isSkillPathSpec(spec string) bool {
	return strings.ContainsAny(spec, `/\`) || strings.HasSuffix(strings.ToLower(spec), ".md")
}

func resolveExternalSkillPath(item *ResolvedLens, repoRoot, skillSpec string) (ResolvedLens, error) {
	target := filepath.Clean(skillSpec)
	if !filepath.IsAbs(target) && repoRoot != "" {
		target = filepath.Join(repoRoot, target)
	}
	info, err := os.Stat(target)
	if err != nil {
		return ResolvedLens{}, fmt.Errorf("lens %q: configured skill path %q not found: %w (remove \"skill:\" from config.yaml to use the built-in vendored baseline)", item.ID, skillSpec, err)
	}
	skillPath := target
	externalDir := filepath.Dir(target)
	if info.IsDir() {
		externalDir = target
		skillPath = filepath.Join(target, skillFileName)
	}
	data, readErr := os.ReadFile(skillPath)
	if readErr != nil {
		return ResolvedLens{}, fmt.Errorf("lens %q: read configured skill %s: %w", item.ID, skillPath, readErr)
	}
	resolvedSource := protocol.LensResolvedExternal
	if repoRoot != "" && isWithinDir(repoRoot, skillPath) {
		resolvedSource = protocol.LensResolvedRepo
	}
	content := string(data)
	res := *item
	res.ResolvedSource = resolvedSource
	res.OriginPath = skillPath
	res.ExternalDir = externalDir
	if err := attachExternalCompanions(&res, externalDir, filepath.Base(externalDir)); err != nil {
		return ResolvedLens{}, err
	}
	res.SkillContent = content
	res.CompatibilityWarnings = CheckCompatibility(content)
	return res, nil
}

func isWithinDir(baseDir, targetPath string) bool {
	rel, err := filepath.Rel(filepath.Clean(baseDir), filepath.Clean(targetPath))
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func trySkillDir(item *ResolvedLens, skillDir, skillName string, resolvedSource protocol.LensResolvedSource) (ResolvedLens, bool, error) {
	cleanDir := filepath.Clean(skillDir)
	skillPath := filepath.Join(cleanDir, skillFileName)
	data, err := os.ReadFile(skillPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ResolvedLens{}, false, nil
		}
		return ResolvedLens{}, false, fmt.Errorf("lens %q: read %s: %w", item.ID, skillPath, err)
	}

	content := string(data)
	res := *item
	res.ResolvedSource = resolvedSource
	res.OriginPath = skillPath
	res.ExternalDir = cleanDir
	if err := attachExternalCompanions(&res, cleanDir, skillName); err != nil {
		return ResolvedLens{}, false, err
	}
	res.SkillContent = content
	res.CompatibilityWarnings = CheckCompatibility(content)
	return res, true, nil
}

func attachExternalCompanions(res *ResolvedLens, skillDir, skillName string) error {
	res.CompanionDirs = detectCompanionDirs(skillDir, skillName)
	companions, err := loadExternalCompanionSkills(res.CompanionDirs)
	if err != nil {
		return fmt.Errorf("lens %q: %w", res.ID, err)
	}
	res.CompanionSkills = companions
	return nil
}

func detectCompanionDirs(skillDir, skillName string) []string {
	companions := companionSkillMap[skillName]
	if len(companions) == 0 {
		return nil
	}

	parent := filepath.Dir(skillDir)
	var found []string
	for _, comp := range companions {
		candidate := filepath.Join(parent, comp)
		info, err := os.Stat(candidate)
		if err == nil && info.IsDir() {
			found = append(found, candidate)
		}
	}
	return found
}

func loadExternalCompanionSkills(companionDirs []string) ([]CompanionSkill, error) {
	if len(companionDirs) == 0 {
		return nil, nil
	}
	var skills []CompanionSkill
	for _, dir := range companionDirs {
		skillPath := filepath.Clean(filepath.Join(dir, skillFileName))
		data, err := os.ReadFile(skillPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("read companion skill %s: %w", skillPath, err)
		}
		skills = append(skills, CompanionSkill{
			Name:    filepath.Base(dir),
			Content: string(data),
		})
	}
	return skills, nil
}

func missingExternalSkillError(id, skillName string) error {
	return fmt.Errorf("lens %q: configured skill %q was not found in .agents/skills/%s/SKILL.md, .claude/skills/%s/SKILL.md, .qoder/skills/%s/SKILL.md, ~/.agents/skills/%s/SKILL.md, ~/.claude/skills/%s/SKILL.md, or ~/.qoder/skills/%s/SKILL.md (install via npx skills add or remove \"skill:\" from config.yaml to use the built-in vendored baseline)",
		id, skillName, skillName, skillName, skillName, skillName, skillName, skillName)
}
