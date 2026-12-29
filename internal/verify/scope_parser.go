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

var goTestSummaryLineRE = regexp.MustCompile(`^(ok|FAIL|\?)[ \t]+(\S+)(.*)$`)

// scopeCollector parses the untruncated raw test output stream line by line so
// structured PassedScopes / FailedScopes survive head/tail prompt truncation.
type scopeCollector struct {
	mu           sync.Mutex
	modulePath   string
	layer        string
	isGo         bool
	pending      []byte
	passed       map[string]bool
	failed       map[string]bool
	buildOrSetup bool
}

func newScopeCollector(tmpDir, layer, bin, label string) *scopeCollector {
	isGo := bin == "go" || (layer == layerExplicitTestCmd && strings.Contains(label, "go test"))
	return &scopeCollector{
		modulePath: readGoModulePath(tmpDir),
		layer:      layer,
		isGo:       isGo,
		passed:     make(map[string]bool),
		failed:     make(map[string]bool),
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
	if c.isGo && (strings.Contains(line, "[build failed]") || strings.Contains(line, "[setup failed]")) {
		c.buildOrSetup = true
	}
	if !c.isGo {
		return
	}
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
		if exitCode != 0 || timedOut {
			unattributed = true
		}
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
