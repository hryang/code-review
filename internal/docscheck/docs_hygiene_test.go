package docscheck

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
)

// Docs hygiene rules enforced by this file:
//
//  1. Relative Markdown links [text](target) in docs/**/*.md must point to an
//     existing file or directory. Fenced code blocks are ignored; external URLs
//     (http://, https://, mailto:, any absolute scheme), pure fragments, and
//     angle-bracket destinations are handled. Paths with #fragments resolve
//     relative to the source file's directory.
//  2. Code fences (``` or ~~~, including longer runs) must be balanced.
//  3. Local session IDs (sess_YYYYMMDD_N) may appear only in the explicit
//     protocol-example whitelist below, keyed by exact file and exact ID.
//  4. Concrete local machine paths (.cr/repos/<slug>-<hash8>, /Users/<name>/,
//     /home/<name>/) and the agent-specific literal code-review-b667d1bb must
//     not appear in docs; generic placeholders such as <key> or <hash8> are fine.
//  5. Spec Implementation Decisions sections must not reference internal .go
//     file paths; use package or directory references instead.

const docsDirName = "docs"

// allowedSessionExamples permits only synthetic protocol-example session IDs in
// the files that document the protocol. Any other ID, or any ID in another file,
// fails the check.
var allowedSessionExamples = map[string]map[string]bool{
	"docs/architecture-blueprint.md": {
		"sess_20261222_01": true,
	},
	"docs/protocol-and-config-schema.md": {
		"sess_20261222_01": true,
	},
	"docs/specs/10-tracked-batch-review-for-large-diffs/spec.md": {
		"sess_20261223_01": true,
	},
}

var (
	fenceLineRE           = regexp.MustCompile("^ {0,3}(`{3,}|~{3,})(.*)$")
	markdownLinkRE        = regexp.MustCompile(`\[[^\]\n]*\]\(([^)\n]+)\)`)
	urlSchemeRE           = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*:`)
	sessionIDRE           = regexp.MustCompile(`\bsess_\d{8}_\d+\b`)
	specPathRE            = regexp.MustCompile(`^docs/specs/[^/]+/spec\.md$`)
	internalGoPathRE      = regexp.MustCompile(`internal/[\w./-]+\.go`)
	forbiddenLocalPathREs = []struct {
		description string
		re          *regexp.Regexp
	}{
		{
			description: "concrete local repo-state path",
			re:          regexp.MustCompile(`\.cr/repos/[A-Za-z0-9._-]+-[0-9a-f]{8}\b`),
		},
		{
			description: "absolute local home path",
			re:          regexp.MustCompile(`/(?:Users|home)/[A-Za-z0-9._-]+/`),
		},
		{
			description: "agent-specific repo literal",
			re:          regexp.MustCompile(`code-review-b667d1bb`),
		},
	}
)

type docFile struct {
	rel  string // slash-separated path relative to the repository root
	abs  string
	text string
}

func moduleRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repository root: %v", err)
	}
	return root
}

var (
	docsOnce      sync.Once
	cachedDocs    []docFile
	errCachedDocs error
)

func loadDocs(t *testing.T) []docFile {
	t.Helper()
	docsOnce.Do(func() {
		cachedDocs, errCachedDocs = readDocs()
	})
	if errCachedDocs != nil {
		t.Fatalf("load docs: %v", errCachedDocs)
	}
	return cachedDocs
}

func readDocs() ([]docFile, error) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		return nil, fmt.Errorf("resolve repository root: %w", err)
	}
	var paths []string
	err = filepath.WalkDir(filepath.Join(root, docsDirName), func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".md") {
			return nil
		}
		paths = append(paths, path)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("walk docs directory: %w", err)
	}
	sort.Strings(paths)
	files := make([]docFile, 0, len(paths))
	for _, path := range paths {
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			return nil, fmt.Errorf("read %s: %w", path, readErr)
		}
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return nil, fmt.Errorf("relative path for %s: %w", path, relErr)
		}
		files = append(files, docFile{
			rel:  filepath.ToSlash(rel),
			abs:  path,
			text: string(data),
		})
	}
	return files, nil
}

func lineNumber(text string, offset int) int {
	return strings.Count(text[:offset], "\n") + 1
}

func reportViolations(t *testing.T, heading string, violations []string) {
	t.Helper()
	if len(violations) > 0 {
		t.Fatalf("%s:\n  %s", heading, strings.Join(violations, "\n  "))
	}
}

// parseFenceLine recognizes a line starting with up to three spaces followed by
// a run of at least three backticks or tildes. The returned marker is the fence
// run and info is the remaining text on the line.
func parseFenceLine(line string) (marker, info string, ok bool) {
	match := fenceLineRE.FindStringSubmatch(line)
	if match == nil {
		return "", "", false
	}
	return match[1], match[2], true
}

// stripFencedBlocks returns the input lines with fenced code block contents
// (including fence markers) omitted, plus any unbalanced-fence problems.
func stripFencedBlocks(lines []string) (stripped, problems []string) {
	stripped = make([]string, len(lines))
	var openChar byte
	openLen := 0
	openLine := 0

	for i, line := range lines {
		marker, info, ok := parseFenceLine(line)
		if openLen > 0 {
			if ok && marker[0] == openChar && len(marker) >= openLen && strings.TrimSpace(info) == "" {
				openChar = 0
				openLen = 0
			}
			continue
		}
		if !ok {
			stripped[i] = line
			continue
		}
		// A backtick fence's info string cannot contain a backtick; such a line
		// is inline code, not a fence opener.
		if marker[0] == '`' && strings.Contains(info, "`") {
			stripped[i] = line
			continue
		}
		openChar = marker[0]
		openLen = len(marker)
		openLine = i + 1
	}

	if openLen > 0 {
		problems = append(problems, fmt.Sprintf("line %d: unclosed %c fence opened with %d characters", openLine, openChar, openLen))
	}
	return stripped, problems
}

// normalizeLinkTarget extracts the destination from the inside of a Markdown
// link, supporting <angle bracket> targets and optional titles.
func normalizeLinkTarget(raw string) string {
	raw = strings.TrimSpace(raw)
	if strings.HasPrefix(raw, "<") {
		if end := strings.IndexByte(raw, '>'); end >= 0 {
			return strings.TrimSpace(raw[1:end])
		}
	}
	if idx := strings.IndexAny(raw, " \t"); idx >= 0 {
		raw = raw[:idx]
	}
	return raw
}

func skipLinkTarget(target string) bool {
	return target == "" ||
		strings.HasPrefix(target, "#") ||
		strings.HasPrefix(target, "//") ||
		urlSchemeRE.MatchString(target)
}

func TestDocsRelativeMarkdownLinksResolve(t *testing.T) {
	root := moduleRoot(t)
	var violations []string

	for _, file := range loadDocs(t) {
		lines, _ := stripFencedBlocks(strings.Split(file.text, "\n"))
		for i, line := range lines {
			for _, match := range markdownLinkRE.FindAllStringSubmatch(line, -1) {
				target := normalizeLinkTarget(match[1])
				if skipLinkTarget(target) {
					continue
				}
				targetPath, _, _ := strings.Cut(target, "#")
				if targetPath == "" {
					continue
				}
				resolved := filepath.Join(filepath.Dir(file.abs), filepath.FromSlash(targetPath))
				if _, err := os.Stat(resolved); err != nil {
					relResolved, relErr := filepath.Rel(root, resolved)
					if relErr != nil {
						relResolved = resolved
					}
					violations = append(violations, fmt.Sprintf(
						"%s:%d: relative link %q does not resolve to an existing file or directory (%s)",
						file.rel, i+1, target, filepath.ToSlash(relResolved),
					))
				}
			}
		}
	}

	reportViolations(t, "broken relative Markdown links in docs", violations)
}

func TestDocsCodeFencesBalanced(t *testing.T) {
	var violations []string
	for _, file := range loadDocs(t) {
		_, problems := stripFencedBlocks(strings.Split(file.text, "\n"))
		for _, problem := range problems {
			violations = append(violations, file.rel+": "+problem)
		}
	}
	reportViolations(t, "unbalanced Markdown code fences in docs", violations)
}

func TestDocsSessionIDsWhitelisted(t *testing.T) {
	var violations []string
	for _, file := range loadDocs(t) {
		allowed := allowedSessionExamples[file.rel]
		for _, loc := range sessionIDRE.FindAllStringIndex(file.text, -1) {
			id := file.text[loc[0]:loc[1]]
			if allowed[id] {
				continue
			}
			violations = append(violations, fmt.Sprintf(
				"%s:%d: local session ID %q is not an allowed protocol example",
				file.rel, lineNumber(file.text, loc[0]), id,
			))
		}
	}
	reportViolations(t, "non-whitelisted local session IDs in docs", violations)
}

func TestDocsNoLocalRepoStatePaths(t *testing.T) {
	var violations []string
	for _, file := range loadDocs(t) {
		for _, pattern := range forbiddenLocalPathREs {
			for _, loc := range pattern.re.FindAllStringIndex(file.text, -1) {
				violations = append(violations, fmt.Sprintf(
					"%s:%d: %s %q is forbidden in docs; use a generic placeholder",
					file.rel, lineNumber(file.text, loc[0]), pattern.description, file.text[loc[0]:loc[1]],
				))
			}
		}
	}
	reportViolations(t, "concrete local paths or agent-specific literals in docs", violations)
}

func TestSpecImplementationDecisionsHaveNoGoFilePaths(t *testing.T) {
	var violations []string
	for _, file := range loadDocs(t) {
		if !specPathRE.MatchString(file.rel) {
			continue
		}
		inSection := false
		for i, line := range strings.Split(file.text, "\n") {
			if strings.HasPrefix(line, "# ") || strings.HasPrefix(line, "## ") {
				inSection = strings.TrimSpace(line) == "## Implementation Decisions"
				continue
			}
			if !inSection {
				continue
			}
			for _, match := range internalGoPathRE.FindAllString(line, -1) {
				violations = append(violations, fmt.Sprintf(
					"%s:%d: Implementation Decisions references Go file path %q; use a package or directory reference instead",
					file.rel, i+1, match,
				))
			}
		}
	}
	reportViolations(t, "internal Go file paths in spec Implementation Decisions", violations)
}
