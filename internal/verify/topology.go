package verify

import (
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/hryang/code-review/internal/config"
)

const (
	maxTopologyDocBytes = 32 * 1024
	maxExplicitCmds     = 8
)

var (
	goTestFuncRE     = regexp.MustCompile(`^\+\s*func\s+(Test\w+|Benchmark\w+|Fuzz\w+|Example\w+)\s*\(`)
	jsTestFuncRE     = regexp.MustCompile(`^\+\s*(?:it|test)(?:\.(?:only|skip|each))?\s*\(\s*['"` + "`" + `]([^'"` + "`" + `]+)['"` + "`" + `]`)
	pyTestFuncRE     = regexp.MustCompile(`^\+\s*(?:async\s+)?def\s+(test_\w+)\s*\(`)
	cargoCrateNameRE = regexp.MustCompile(`(?m)^\s*name\s*=\s*"([^"]+)"`)
	buildTagsRE      = regexp.MustCompile(`-tags[= ]+([^\s"']+)`)
	testCmdTokenRE   = regexp.MustCompile(`(?:go\s+test|pytest|cargo\s+test|(?:npm|pnpm|yarn)\s+(?:run\s+)?test|make\s+test)`)
)

// TestTopology holds pre-compiled narrow-scope test instructions and behavioral
// contracts injected into the empirical verification Review Lens.
type TestTopology struct {
	ExplicitCommands []string
	ImpactedTargets  []string
	ChangedTests     []string
	LanguageHints    []string
	Contracts        []string
}

// CompileTopology builds a narrow-scope TestTopology from repository metadata,
// optional VerificationConfig, changed files, unified diff, and active contracts.
// It never defaults to repo-wide test invocations such as `go test ./...`.
func CompileTopology(
	repoRoot string,
	cfg *config.VerificationConfig,
	changedFiles []string,
	netDiff string,
	specPaths []string,
	rulePrecedents []string,
) TestTopology {
	root := filepath.Clean(repoRoot)
	var topo TestTopology

	topo.ExplicitCommands, topo.LanguageHints = discoverExplicitCommandsAndHints(root, cfg, changedFiles)
	topo.ImpactedTargets = mapImpactedTargets(root, changedFiles)
	topo.ChangedTests = extractChangedTests(netDiff)
	topo.Contracts = mergeUnique(specPaths, rulePrecedents)

	return topo
}

// FormatTopologyBlock renders topo as a clean <cr_test_topology> XML block.
func FormatTopologyBlock(t *TestTopology) string {
	if t == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString("<cr_test_topology>\n")

	wroteAny := false
	writeSection := func(name string, items []string) {
		if len(items) == 0 {
			return
		}
		wroteAny = true
		_, _ = fmt.Fprintf(&b, "%s:\n", name)
		for _, item := range items {
			_, _ = fmt.Fprintf(&b, "  - %s\n", item)
		}
	}

	writeSection("explicit_commands", t.ExplicitCommands)
	writeSection("impacted_targets", t.ImpactedTargets)
	writeSection("changed_tests", t.ChangedTests)
	writeSection("language_hints", t.LanguageHints)
	writeSection("contracts", t.Contracts)

	if !wroteAny {
		b.WriteString("(no test targets inferred from diff)\n")
	}
	b.WriteString("</cr_test_topology>")
	return b.String()
}

func discoverExplicitCommandsAndHints(repoRoot string, cfg *config.VerificationConfig, changedFiles []string) (cmds, hints []string) {
	addCmd := func(raw string) {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || len(cmds) >= maxExplicitCmds || slices.Contains(cmds, trimmed) {
			return
		}
		cmds = append(cmds, trimmed)
	}
	addHint := func(raw string) {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || slices.Contains(hints, trimmed) {
			return
		}
		hints = append(hints, trimmed)
	}

	if cfg != nil && strings.TrimSpace(cfg.TestCmd) != "" {
		addCmd(cfg.TestCmd)
	} else {
		scanMakefile(repoRoot, addCmd, addHint)
		scanPackageJSON(repoRoot, addCmd, addHint)
		scanDocHints(repoRoot, "AGENTS.md", addCmd, addHint)
		scanDocHints(repoRoot, "CODING_STANDARDS.md", addCmd, addHint)
		scanWorkflowHints(repoRoot, addCmd, addHint)
	}

	collectEcosystemHints(changedFiles, addHint)
	return cmds, hints
}

func scanMakefile(repoRoot string, addCmd, addHint func(string)) {
	content := readBoundedText(filepath.Join(repoRoot, "Makefile"))
	if content == "" {
		return
	}
	inTestTarget := false
	for line := range strings.SplitSeq(content, "\n") {
		if strings.HasPrefix(line, "test:") || strings.HasPrefix(line, "test ") {
			inTestTarget = true
			continue
		}
		if !inTestTarget {
			continue
		}
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if !strings.HasPrefix(line, "\t") {
			inTestTarget = false
			continue
		}
		recipe := strings.TrimLeft(strings.TrimSpace(line), "@-")
		recipe = strings.TrimRight(recipe, "\\")
		recipe = strings.TrimSpace(recipe)
		if testCmdTokenRE.MatchString(recipe) {
			addCmd(recipe)
			extractFlagHints(recipe, addHint)
		}
	}
}

func scanPackageJSON(repoRoot string, addCmd, addHint func(string)) {
	content := readBoundedText(filepath.Join(repoRoot, "package.json"))
	if content == "" {
		return
	}
	var pkg struct {
		Scripts map[string]string `json:"scripts"`
	}
	if err := json.Unmarshal([]byte(content), &pkg); err != nil {
		return
	}
	testScript := strings.TrimSpace(pkg.Scripts["test"])
	if testScript == "" || strings.Contains(testScript, "no test specified") {
		return
	}
	addCmd("npm test (" + testScript + ")")
	addHint("node/js test script detected in package.json")
}

func scanDocHints(repoRoot, fileName string, addCmd, addHint func(string)) {
	content := readBoundedText(filepath.Join(repoRoot, fileName))
	if content == "" {
		return
	}
	for line := range strings.SplitSeq(content, "\n") {
		if !testCmdTokenRE.MatchString(line) {
			continue
		}
		for _, segment := range extractBacktickSegments(line) {
			trimmed := strings.TrimSpace(segment)
			if testCmdTokenRE.MatchString(trimmed) && len(trimmed) <= 120 {
				addCmd(trimmed)
				extractFlagHints(trimmed, addHint)
			}
		}
		extractFlagHints(line, addHint)
	}
}

func scanWorkflowHints(repoRoot string, addCmd, addHint func(string)) {
	workflowDir := filepath.Join(repoRoot, ".github", "workflows")
	entries, err := os.ReadDir(workflowDir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		lower := strings.ToLower(entry.Name())
		if !strings.HasSuffix(lower, ".yml") && !strings.HasSuffix(lower, ".yaml") {
			continue
		}
		content := readBoundedText(filepath.Join(workflowDir, entry.Name()))
		for line := range strings.SplitSeq(content, "\n") {
			trimmed := strings.TrimSpace(line)
			if !strings.HasPrefix(trimmed, "run:") && !strings.HasPrefix(trimmed, "- run:") {
				continue
			}
			_, cmdPart, _ := strings.Cut(trimmed, "run:")
			cmdPart = strings.Trim(strings.TrimSpace(cmdPart), `"'`)
			if testCmdTokenRE.MatchString(cmdPart) && len(cmdPart) <= 120 {
				addCmd(cmdPart)
				extractFlagHints(cmdPart, addHint)
			}
		}
	}
}

func extractBacktickSegments(line string) []string {
	var out []string
	rest := line
	for {
		_, after, ok := strings.Cut(rest, "`")
		if !ok {
			return out
		}
		seg, remaining, ok := strings.Cut(after, "`")
		if !ok {
			return out
		}
		out = append(out, seg)
		rest = remaining
	}
}

func extractFlagHints(text string, addHint func(string)) {
	if strings.Contains(text, "-race") {
		addHint("Go race detector flag (-race) recommended")
	}
	if match := buildTagsRE.FindStringSubmatch(text); len(match) == 2 {
		addHint("Go build tags detected: -tags=" + match[1])
	}
}

func collectEcosystemHints(changedFiles []string, addHint func(string)) {
	for _, raw := range changedFiles {
		lower := strings.ToLower(normalizeSlashPath(raw))
		switch {
		case strings.HasSuffix(lower, ".go"):
			addHint("Go: run narrow package tests with `go test ./<pkg>`")
		case isJSTestOrSource(lower):
			addHint("JS/TS: run only matching sibling/mirror *.test.* or *.spec.* files")
		case strings.HasSuffix(lower, ".py"):
			addHint("Python: run only matching test_*.py / *_test.py with pytest")
		case strings.HasSuffix(lower, ".rs"):
			addHint("Rust: run narrow crate unit tests with `cargo test -p <crate> --lib`")
		}
	}
}

func mapImpactedTargets(repoRoot string, changedFiles []string) []string {
	seen := make(map[string]bool)
	targets := make([]string, 0)
	add := func(target string) {
		if target == "" || seen[target] {
			return
		}
		seen[target] = true
		targets = append(targets, target)
	}

	for _, raw := range changedFiles {
		norm := normalizeSlashPath(raw)
		if norm == "" {
			continue
		}
		lower := strings.ToLower(norm)
		switch {
		case strings.HasSuffix(lower, ".go"):
			add(goPackageTarget(norm))
		case isJSTestOrSource(lower):
			for _, t := range findJSTestTargets(repoRoot, norm) {
				add(t)
			}
		case strings.HasSuffix(lower, ".py"):
			for _, t := range findPythonTestTargets(repoRoot, norm) {
				add(t)
			}
		case strings.HasSuffix(lower, ".rs"):
			add(findRustTestTarget(repoRoot, norm))
		}
	}
	slices.Sort(targets)
	return targets
}

func goPackageTarget(normPath string) string {
	dir := path.Dir(normPath)
	if dir == "." || dir == "" {
		return "go test ."
	}
	return "go test ./" + dir
}

var jsSourceExtensions = []string{".ts", ".tsx", ".js", ".jsx", ".mjs", ".cjs"}

func isJSLikeExtension(ext string) bool {
	return slices.Contains(jsSourceExtensions, strings.ToLower(ext))
}

func findJSTestTargets(repoRoot, normPath string) []string {
	if isJSTestFile(normPath) {
		return []string{normPath}
	}
	dir := path.Dir(normPath)
	base := path.Base(normPath)
	ext := path.Ext(base)
	stem := strings.TrimSuffix(base, ext)

	exts := jsSourceExtensions
	var candidates []string
	for _, candidateExt := range exts {
		for _, kind := range []string{".test", ".spec"} {
			name := stem + kind + candidateExt
			candidates = append(candidates,
				path.Join(dir, name),
				path.Join(dir, "__tests__", name),
			)
			trimmed := strings.TrimPrefix(dir, "src/")
			if trimmed == dir && dir == "src" {
				trimmed = ""
			}
			for _, mirror := range []string{"test", "tests", "__tests__"} {
				candidates = append(candidates, path.Join(mirror, trimmed, name))
			}
		}
	}
	return existingFiles(repoRoot, candidates)
}

func findPythonTestTargets(repoRoot, normPath string) []string {
	if isPythonTestFile(normPath) {
		return []string{normPath}
	}
	dir := path.Dir(normPath)
	base := path.Base(normPath)
	stem := strings.TrimSuffix(base, ".py")
	trimmed := strings.TrimPrefix(dir, "src/")
	if trimmed == dir && dir == "src" {
		trimmed = ""
	}

	candidates := []string{
		path.Join(dir, "test_"+base),
		path.Join(dir, stem+"_test.py"),
		path.Join("tests", "test_"+base),
		path.Join("tests", stem+"_test.py"),
		path.Join("tests", trimmed, "test_"+base),
		path.Join("tests", trimmed, stem+"_test.py"),
	}
	return existingFiles(repoRoot, candidates)
}

func findRustTestTarget(repoRoot, normPath string) string {
	dir := path.Dir(normPath)
	for {
		var cargoPath string
		if dir == "." || dir == "" {
			cargoPath = filepath.Join(repoRoot, "Cargo.toml")
		} else {
			cargoPath = filepath.Join(repoRoot, filepath.FromSlash(dir), "Cargo.toml")
		}
		if content := readBoundedText(cargoPath); content != "" {
			if crate := parseCargoCrateName(content); crate != "" {
				return fmt.Sprintf("cargo test -p %s --lib", crate)
			}
		}
		if dir == "." || dir == "" || dir == "/" {
			break
		}
		parent := path.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return normPath
}

func parseCargoCrateName(content string) string {
	inPackage := false
	for line := range strings.SplitSeq(content, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			inPackage = trimmed == "[package]"
			continue
		}
		if inPackage {
			if m := cargoCrateNameRE.FindStringSubmatch(line); len(m) == 2 {
				return m[1]
			}
		}
	}
	return ""
}

func extractChangedTests(netDiff string) []string {
	var out []string
	seen := make(map[string]bool)
	add := func(entry string) {
		if entry == "" || seen[entry] {
			return
		}
		seen[entry] = true
		out = append(out, entry)
	}

	var cur diffFileCursor
	currentFile := ""
	currentFileIsTest := false
	currentFileHasNamed := false

	flushFile := func() {
		if currentFile != "" && currentFileIsTest && !currentFileHasNamed {
			add(currentFile)
		}
	}

	for line := range strings.SplitSeq(netDiff, "\n") {
		if cur.step(line) {
			if strings.HasPrefix(line, "diff --git ") {
				flushFile()
				currentFileHasNamed = false
			}
			currentFile = cur.path
			currentFileIsTest = !cur.deleted && isAnyTestFile(currentFile)
			continue
		}
		if currentFileIsTest && strings.HasPrefix(line, "+") && !strings.HasPrefix(line, "+++") {
			if fn := matchAddedTestFunc(currentFile, line); fn != "" {
				add(currentFile + ": " + fn)
				currentFileHasNamed = true
			}
		}
	}
	flushFile()
	return out
}

type diffFileCursor struct {
	path    string
	deleted bool
	inHunk  bool
}

func (c *diffFileCursor) step(line string) bool {
	switch {
	case strings.HasPrefix(line, "diff --git "):
		c.path = parseDiffTargetPath(line)
		c.deleted = false
		c.inHunk = false
		return true
	case !c.inHunk && strings.HasPrefix(line, "--- "):
		return true
	case !c.inHunk && strings.HasPrefix(line, "+++ "):
		raw := strings.TrimSpace(strings.TrimPrefix(line, "+++ "))
		if raw == devNullPath {
			c.path = ""
			c.deleted = true
		} else {
			c.path = normalizeSlashPath(strings.TrimPrefix(raw, "b/"))
			c.deleted = false
		}
		return true
	case strings.HasPrefix(line, "@@ "):
		c.inHunk = true
		return false
	default:
		return false
	}
}

func matchAddedTestFunc(filePath, addedLine string) string {
	lower := strings.ToLower(filePath)
	switch {
	case strings.HasSuffix(lower, "_test.go"):
		if m := goTestFuncRE.FindStringSubmatch(addedLine); len(m) == 2 {
			return m[1]
		}
	case isJSTestOrSource(lower):
		if m := jsTestFuncRE.FindStringSubmatch(addedLine); len(m) == 2 {
			return m[1]
		}
	case strings.HasSuffix(lower, ".py"):
		if m := pyTestFuncRE.FindStringSubmatch(addedLine); len(m) == 2 {
			return m[1]
		}
	}
	return ""
}

func parseDiffTargetPath(line string) string {
	rest := strings.TrimPrefix(line, "diff --git ")
	oldPart, newPart, ok := strings.Cut(rest, " b/")
	if !ok {
		return ""
	}
	if newPath := normalizeSlashPath(newPart); newPath != "" {
		return newPath
	}
	return normalizeSlashPath(strings.TrimPrefix(oldPart, "a/"))
}

func isJSTestOrSource(lower string) bool {
	for _, ext := range jsSourceExtensions {
		if strings.HasSuffix(lower, ext) {
			return true
		}
	}
	return false
}

func isJSTestFile(normPath string) bool {
	lower := strings.ToLower(normPath)
	return strings.Contains(lower, ".test.") || strings.Contains(lower, ".spec.")
}

func isPythonTestFile(normPath string) bool {
	base := strings.ToLower(path.Base(normPath))
	return strings.HasPrefix(base, "test_") || strings.HasSuffix(base, "_test.py")
}

func isAnyTestFile(normPath string) bool {
	lower := strings.ToLower(normPath)
	return strings.HasSuffix(lower, "_test.go") ||
		isJSTestFile(lower) ||
		isPythonTestFile(lower) ||
		strings.Contains(lower, "/__tests__/") ||
		strings.HasPrefix(lower, "__tests__/") ||
		strings.Contains(lower, "/tests/") ||
		strings.HasPrefix(lower, "tests/")
}

func existingFiles(repoRoot string, candidates []string) []string {
	seen := make(map[string]bool, len(candidates))
	var out []string
	for _, cand := range candidates {
		norm := normalizeSlashPath(cand)
		if norm == "" || seen[norm] {
			continue
		}
		seen[norm] = true
		info, err := os.Stat(filepath.Join(repoRoot, filepath.FromSlash(norm)))
		if err == nil && !info.IsDir() {
			out = append(out, norm)
		}
	}
	return out
}

func mergeUnique(groups ...[]string) []string {
	seen := make(map[string]bool)
	var out []string
	for _, group := range groups {
		for _, raw := range group {
			trimmed := strings.TrimSpace(raw)
			if trimmed == "" || seen[trimmed] {
				continue
			}
			seen[trimmed] = true
			out = append(out, trimmed)
		}
	}
	return out
}

func normalizeSlashPath(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	cleaned := path.Clean(strings.ReplaceAll(trimmed, "\\", "/"))
	cleaned = strings.TrimPrefix(cleaned, "./")
	if cleaned == "." || cleaned == "" {
		return ""
	}
	return cleaned
}

func readBoundedText(fullPath string) string {
	f, err := os.Open(filepath.Clean(fullPath))
	if err != nil {
		return ""
	}
	defer func() {
		_ = f.Close()
	}()
	buf := make([]byte, maxTopologyDocBytes)
	n, _ := f.Read(buf)
	if n == 0 {
		return ""
	}
	return string(buf[:n])
}
