package verify

import (
	"bytes"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/hryang/code-review/internal/reviewer"
)

const maxScopeCollectorLineBytes = 64 * 1024

var (
	goTestSummaryLineRE   = regexp.MustCompile(`^(ok|FAIL|\?)[ \t]+(\S+)(.*)$`)
	pytestResultLineRE    = regexp.MustCompile(`^(.+?\.py)(?:::[^\s]+)?\s+(PASSED|FAILED|ERROR|XPASS|XFAIL|SKIPPED)\b`)
	pytestSummaryLineRE   = regexp.MustCompile(`^(PASSED|FAILED|ERROR)\s+(.+?\.py)(?:::|\s|$)`)
	cargoRunningFileRE    = regexp.MustCompile(`^Running\s+(?:unittests\s+)?(\S+\.rs)\s+\(`)
	cargoTestResultLineRE = regexp.MustCompile(`^test\s+(\S+)\s+\.{3}\s+(ok|FAILED|ignored)`)
	jsPassFailLineRE      = regexp.MustCompile(`^(PASS|FAIL)\s+(\S+\.(?:[cm]?[jt]sx?))(?:\s|$)`)
)

// scopeCollector parses the untruncated raw test output stream line by line so
// structured PassedScopes / FailedScopes survive head/tail prompt truncation.
// Go summaries, pytest verbose/summary lines, and cargo Running/test lines are
// structured; unrecognized non-Go output stays fail-closed with no scopes.
type scopeCollector struct {
	mu           sync.Mutex
	tmpDir       string
	modulePath   string
	layer        string
	kind         string
	isGo         bool
	cargoFile    string
	pending      []byte
	passed       map[string]bool
	failed       map[string]bool
	buildOrSetup bool
	sourceScopes map[string][]string
}

func newScopeCollector(tmpDir, layer, bin, label string) *scopeCollector {
	isGo := bin == "go" || (layer == layerExplicitTestCmd && strings.Contains(label, "go test"))
	kind := "generic"
	switch {
	case isGo:
		kind = "go"
	case bin == runnerPytest || (layer == layerExplicitTestCmd && strings.Contains(label, runnerPytest)):
		kind = runnerPytest
	case bin == runnerCargo || (layer == layerExplicitTestCmd && strings.Contains(label, "cargo test")):
		kind = "cargo"
	case bin == "jest" || bin == "vitest" || strings.Contains(label, "jest") || strings.Contains(label, "vitest") || strings.Contains(label, "npm test") || strings.Contains(label, "pnpm test") || strings.Contains(label, "yarn test"):
		kind = "js"
	}
	return &scopeCollector{
		tmpDir:       tmpDir,
		modulePath:   readGoModulePath(tmpDir),
		layer:        layer,
		kind:         kind,
		isGo:         isGo,
		passed:       make(map[string]bool),
		failed:       make(map[string]bool),
		sourceScopes: make(map[string][]string),
	}
}

func readGoModulePath(tmpDir string) string {
	data, err := os.ReadFile(filepath.Join(tmpDir, "go.mod"))
	if err != nil {
		return ""
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		fields := strings.Fields(strings.TrimSpace(line))
		if len(fields) >= 2 && fields[0] == "module" {
			return strings.Trim(fields[1], `"'`)
		}
	}
	return ""
}

func (c *scopeCollector) Write(p []byte) (int, error) {
	total := len(p)
	c.mu.Lock()
	defer c.mu.Unlock()
	for len(p) > 0 {
		idx := bytes.IndexByte(p, '\n')
		if idx < 0 {
			c.appendPending(p)
			break
		}
		chunk := p[:idx]
		if len(c.pending) > 0 {
			c.appendPending(chunk)
			c.consumeLine(string(c.pending))
			c.pending = c.pending[:0]
		} else {
			c.consumeLine(string(chunk))
		}
		p = p[idx+1:]
	}
	return total, nil
}

func (c *scopeCollector) appendPending(chunk []byte) {
	rem := maxScopeCollectorLineBytes - len(c.pending)
	if rem <= 0 {
		return
	}
	c.pending = append(c.pending, chunk[:min(rem, len(chunk))]...)
}

func (c *scopeCollector) consumeLine(raw string) {
	line := strings.TrimRight(raw, "\r")
	if c.kind == "go" && (strings.Contains(line, "[build failed]") || strings.Contains(line, "[setup failed]")) {
		c.buildOrSetup = true
	}
	switch c.kind {
	case "go":
		c.consumeGoLine(line)
	case runnerPytest:
		c.consumePytestLine(line)
	case "cargo":
		c.consumeCargoLine(line)
	case "js":
		c.consumeJSLine(line)
	}
}

func (c *scopeCollector) consumeJSLine(line string) {
	m := jsPassFailLineRE.FindStringSubmatch(strings.TrimSpace(line))
	if len(m) != 3 {
		return
	}
	target := c.passed
	if m[1] == "FAIL" {
		target = c.failed
	}
	for _, scope := range c.scopesForTestFile(m[2]) {
		target[scope] = true
	}
}

func (c *scopeCollector) consumeGoLine(line string) {
	m := goTestSummaryLineRE.FindStringSubmatch(line)
	if m == nil {
		return
	}
	scope := normalizeGoScope(m[2], c.modulePath)
	if scope == "" {
		return
	}
	switch m[1] {
	case "ok", "?":
		c.passed[scope] = true
	case "FAIL":
		c.failed[scope] = true
	}
}

func (c *scopeCollector) consumePytestLine(line string) {
	trimmed := strings.TrimSpace(line)
	if m := pytestResultLineRE.FindStringSubmatch(trimmed); len(m) == 3 {
		c.recordPytestScopes(m[1], m[2])
		return
	}
	if m := pytestSummaryLineRE.FindStringSubmatch(trimmed); len(m) == 3 {
		c.recordPytestScopes(m[2], m[1])
	}
}

func (c *scopeCollector) recordPytestScopes(testPath, status string) {
	target := c.passed
	switch status {
	case testOutputFailed, "ERROR":
		target = c.failed
	case "PASSED", "XPASS", "XFAIL":
	default:
		return
	}
	for _, scope := range c.scopesForTestFile(testPath) {
		target[scope] = true
	}
}

func (c *scopeCollector) consumeCargoLine(line string) {
	trimmed := strings.TrimSpace(line)
	if m := cargoRunningFileRE.FindStringSubmatch(trimmed); len(m) == 2 {
		c.cargoFile = normalizeSlashPath(m[1])
		return
	}
	m := cargoTestResultLineRE.FindStringSubmatch(trimmed)
	if len(m) != 3 || c.cargoFile == "" {
		return
	}
	scope := scopeDirForPath(c.cargoFile)
	if scope == "" {
		return
	}
	switch m[2] {
	case "ok":
		c.passed[scope] = true
	case testOutputFailed:
		c.failed[scope] = true
	}
}

func (c *scopeCollector) scopesForTestFile(rawPath string) []string {
	norm := normalizeSlashPath(rawPath)
	if norm == "" {
		return nil
	}
	seen := make(map[string]bool)
	out := make([]string, 0, 3)
	add := func(scope string) {
		scope = normalizeSlashPath(scope)
		if scope == "" || seen[scope] {
			return
		}
		seen[scope] = true
		out = append(out, scope)
	}
	add(scopeDirForPath(norm))
	if strings.HasPrefix(norm, "tests/") {
		add("tests")
	}
	for _, sourceScope := range c.lookupSourceScopes(norm) {
		add(sourceScope)
	}
	return out
}

func scopeDirForPath(normPath string) string {
	norm := normalizeSlashPath(normPath)
	if norm == "" {
		return ""
	}
	dir := path.Dir(norm)
	if dir == "" || dir == "." || dir == "/" {
		return "."
	}
	return dir
}

// lookupSourceScopes maps a conventional test file path to matching production
// source directories inside the materialized snapshot tree. This lets non-Go
// target-file scopes be satisfied when tests live under tests/ or __tests__/.
func (c *scopeCollector) lookupSourceScopes(testPath string) []string {
	if c == nil || strings.TrimSpace(c.tmpDir) == "" {
		return nil
	}
	if c.sourceScopes == nil {
		c.sourceScopes = make(map[string][]string)
	}
	if cached, ok := c.sourceScopes[testPath]; ok {
		return cached
	}
	base := path.Base(testPath)
	sourceBase := inferSourceBasename(base)
	if sourceBase == "" || sourceBase == base {
		return nil
	}
	var out []string
	seen := make(map[string]bool)
	_ = filepath.WalkDir(c.tmpDir, func(full string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d == nil || d.IsDir() {
			return nil
		}
		if d.Name() != sourceBase {
			return nil
		}
		rel, relErr := filepath.Rel(c.tmpDir, full)
		if relErr != nil {
			return relErr
		}
		normRel := normalizeSlashPath(filepath.ToSlash(rel))
		if normRel == testPath || strings.Contains(normRel, ".cr-") {
			return nil
		}
		if scope := scopeDirForPath(normRel); scope != "" && !seen[scope] {
			seen[scope] = true
			out = append(out, scope)
		}
		return nil
	})
	slices.Sort(out)
	c.sourceScopes[testPath] = out
	return out
}

func inferSourceBasename(testBase string) string {
	lower := strings.ToLower(testBase)
	ext := path.Ext(lower)
	stem := strings.TrimSuffix(testBase, path.Ext(testBase))
	if isJSLikeExtension(ext) {
		for _, marker := range []string{".test", ".spec"} {
			if strings.HasSuffix(lower, marker+ext) {
				return stem[:len(stem)-len(marker)] + path.Ext(testBase)
			}
		}
		return ""
	}
	switch ext {
	case extPython:
		if strings.HasPrefix(lower, "test_") {
			return testBase[len("test_"):]
		}
		if strings.HasSuffix(lower, "_test.py") {
			return testBase[:len(testBase)-len("_test.py")] + ".py"
		}
	case ".rs":
		if strings.HasPrefix(lower, "test_") {
			return testBase[len("test_"):]
		}
	}
	return ""
}

func (c *scopeCollector) feedText(text string) {
	if strings.TrimSpace(text) == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for line := range strings.SplitSeq(text, "\n") {
		c.consumeLine(line)
	}
}

func (c *scopeCollector) finish(exitCode int, timedOut bool) (passed, failed []string, unattributed bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.pending) > 0 {
		c.consumeLine(string(c.pending))
		c.pending = c.pending[:0]
	}
	passed = sortedScopeSet(c.passed)
	failed = sortedScopeSet(c.failed)
	switch {
	case c.layer == layerExplicitTestCmd:
		unattributed = exitCode != 0 || timedOut || c.buildOrSetup || len(c.failed) > 0
	case c.isGo:
		unattributed = c.buildOrSetup || timedOut ||
			(exitCode != 0 && len(c.failed) == 0)
	default:
		unattributed = c.buildOrSetup || timedOut ||
			(exitCode != 0 && len(c.failed) == 0)
	}
	return passed, failed, unattributed
}

func sortedScopeSet(set map[string]bool) []string {
	if len(set) == 0 {
		return nil
	}
	out := make([]string, 0, len(set))
	for scope := range set {
		out = append(out, scope)
	}
	slices.Sort(out)
	return out
}

func normalizeGoScope(raw, modulePath string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if trimmed == modulePath {
		return "."
	}
	if modulePath != "" && strings.HasPrefix(trimmed, modulePath+"/") {
		trimmed = strings.TrimPrefix(trimmed, modulePath+"/")
	}
	trimmed = strings.TrimPrefix(trimmed, "./")
	cleaned := path.Clean(trimmed)
	if cleaned == "." || cleaned == "" || cleaned == "/" {
		return "."
	}
	return strings.TrimPrefix(cleaned, "./")
}

func aggregateReplyScopes(layers []reviewer.ReplyTestLayerResult) (passed, failed []string, unattributed bool) {
	passedSet := make(map[string]bool)
	failedSet := make(map[string]bool)
	for i := range layers {
		layer := &layers[i]
		for _, scope := range layer.PassedScopes {
			if scope = strings.TrimSpace(scope); scope != "" {
				passedSet[scope] = true
			}
		}
		for _, scope := range layer.FailedScopes {
			if scope = strings.TrimSpace(scope); scope != "" {
				failedSet[scope] = true
			}
		}
		if layer.UnattributedFailure {
			unattributed = true
		}
	}
	for scope := range failedSet {
		delete(passedSet, scope)
	}
	return sortedScopeSet(passedSet), sortedScopeSet(failedSet), unattributed
}
