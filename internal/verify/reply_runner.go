package verify

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/procgroup"
	"github.com/hryang/code-review/internal/reviewer"
)

const (
	devNullPath            = "/dev/null"
	seatbeltBinary         = "/usr/bin/sandbox-exec"
	maxReplyReportBytes    = 16 * 1024
	maxLayerOutputBytes    = 6 * 1024
	outputHeadBytes        = 2048
	outputTailBytes        = 32 * 1024
	partialLineMaxBytes    = 4096
	failDigestMaxBytes     = 128 * 1024
	failTruncationBoundary = "FAIL_TRUNCATION_BOUNDARY"
	layerChangedTests      = "changed_tests"
	layerExplicitTestCmd   = "explicit_test_cmd"
	runnerCargo            = "cargo"
	cargoManifestLower     = "cargo.toml"
	dirTest                = "test"
	dirTests               = "tests"
	failMarker             = "FAIL"
	replyCmdWaitDelay      = 2 * time.Second
	runnerPytest           = "pytest"
	testOutputFailed       = "FAILED"
)

var (
	rustInlineTestRE = regexp.MustCompile(`^\+\s*(?:#\[(?:tokio::|async_std::)?test\b|#\[cfg\(test\)\]|mod\s+tests\b)`)
	rustTestAttrRE   = regexp.MustCompile(`^\s*#\[(?:tokio::|async_std::)?test\b`)
	rustTestFnRE     = regexp.MustCompile(`^\s*(?:pub(?:\([^)]*\))?\s+)?(?:async\s+)?fn\s+([A-Za-z0-9_]+)\s*\(`)
	hunkHeaderRE     = regexp.MustCompile(`^@@ -\d+(?:,\d+)? \+(\d+)(?:,(\d+))? @@`)
	goFailHeaderRE   = regexp.MustCompile(`^---\s+FAIL:\s+(\S+)`)
	cargoFailLineRE  = regexp.MustCompile(`^test\s+(\S+)\s+\.{3}\s+FAILED$`)
	cargoBlockHdrRE  = regexp.MustCompile(`^----\s+(\S+)\s+stdout\s+----$`)
	goLogPrefixRE    = regexp.MustCompile(`^[A-Za-z0-9_./-]+\.go:\d+:`)
	hardFailMarkers  = []string{
		"[build failed]",
		"[setup failed]",
		"fatal error:",
		"runtime error:",
		"assertionerror",
		"syntaxerror:",
		"indentationerror:",
		"error[e",
	}
	infraLinePatterns = []*regexp.Regexp{
		regexp.MustCompile(`(?i)\b(?:socket|connect|bind|listen|dial|accept|open|stat|mkdir|unlink|remove|rename|chmod|fork/exec|sandbox_apply|sandbox-exec)\b[^"\n]*:\s*(?:operation not permitted|network is unreachable|no route to host|can't assign requested address)`),
		regexp.MustCompile(`(?i)(?:\[errno\s+(?:1|49|51|101|113)\]|os error\s+(?:1|49|51|101|113)\b)`),
		regexp.MustCompile(`(?i)(?:cannot connect to the docker daemon|is the docker daemon running|temporary failure in name resolution|nodename nor servname provided)`),
	}
	reservedIsolationKeys = map[string]bool{
		"HOME":                    true,
		"TMPDIR":                  true,
		"TEMP":                    true,
		"TMP":                     true,
		"USERPROFILE":             true,
		"LOCALAPPDATA":            true,
		"APPDATA":                 true,
		"XDG_CACHE_HOME":          true,
		"GOCACHE":                 true,
		"PYTHONDONTWRITEBYTECODE": true,
		"PYTHONPYCACHEPREFIX":     true,
		"CARGO_TARGET_DIR":        true,
		"NPM_CONFIG_CACHE":        true,
		"GOPROXY":                 true,
		"GOSUMDB":                 true,
		"CI":                      true,
		"CR_VERIFY_SANDBOX":       true,
	}
	canApplySeatbelt = sync.OnceValue(probeSeatbelt)
)

// DiffTouchesTests reports whether patch adds non-empty, non-comment content lines
// to any non-deleted test file (or adds inline Rust test markers in .rs files).
func DiffTouchesTests(patch string) bool {
	if strings.TrimSpace(patch) == "" {
		return false
	}
	var cur diffFileCursor
	for line := range strings.SplitSeq(patch, "\n") {
		if cur.step(line) {
			continue
		}
		if cur.deleted || cur.path == "" || !strings.HasPrefix(line, "+") {
			continue
		}
		added := line[1:]
		if isExtendedTestFile(cur.path) && !isCommentOnlyTestLine(cur.path, added) {
			return true
		}
		if strings.HasSuffix(strings.ToLower(cur.path), ".rs") && rustInlineTestRE.MatchString(line) {
			return true
		}
	}
	return false
}

func isCommentOnlyTestLine(normPath, content string) bool {
	trimmed := strings.TrimSpace(content)
	if trimmed == "" {
		return true
	}
	switch strings.ToLower(path.Ext(normPath)) {
	case extPython, ".rb", ".sh", ".bash", ".zsh":
		return strings.HasPrefix(trimmed, "#")
	default:
		// Do not treat "#" as a comment here because Rust attributes (#[test]) start with "#".
		return strings.HasPrefix(trimmed, "//") ||
			strings.HasPrefix(trimmed, "/*") ||
			strings.HasPrefix(trimmed, "*/") ||
			trimmed == "*" ||
			strings.HasPrefix(trimmed, "* ")
	}
}

func isExtendedTestFile(normPath string) bool {
	if normPath == "" {
		return false
	}
	lower := strings.ToLower(normPath)
	base := path.Base(lower)
	ext := path.Ext(base)
	switch ext {
	case ".md", ".txt", ".rst", ".adoc":
		return false
	}
	if isAnyTestFile(normPath) || strings.Contains(lower, "/test/") || strings.HasPrefix(lower, "test/") {
		return true
	}
	if ext == "" {
		return false
	}
	stem := strings.TrimSuffix(base, ext)
	return stem == dirTest ||
		stem == dirTests ||
		strings.HasPrefix(stem, "test_") ||
		strings.HasPrefix(stem, "tests_") ||
		strings.HasPrefix(stem, "test-") ||
		strings.HasSuffix(stem, "_test") ||
		strings.HasSuffix(stem, "_tests") ||
		strings.HasSuffix(stem, "-test") ||
		strings.HasSuffix(stem, "-tests") ||
		strings.HasSuffix(stem, ".test") ||
		strings.HasSuffix(stem, ".tests") ||
		strings.HasSuffix(stem, "_spec") ||
		strings.HasSuffix(stem, "-spec") ||
		strings.HasSuffix(stem, ".spec")
}

// RunReplyVerification materializes req.TreeSHA into /tmp/cr-verify-* and executes
// narrow deterministic tests (explicit test_cmd, or Layer 1 changed_tests + Layer 2
// impacted_packages) without running untrusted Author Agent shell strings.
func (*Executor) RunReplyVerification(ctx context.Context, req *reviewer.ReplyVerificationRequest) reviewer.ReplyVerificationOutcome {
	if req == nil || strings.TrimSpace(req.RepoRoot) == "" || strings.TrimSpace(req.TreeSHA) == "" {
		return reviewer.ReplyVerificationOutcome{Status: reviewer.ReplyVerifySkipped}
	}
	start := time.Now()
	if !hasCandidateReplyFiles(req) {
		return reviewer.ReplyVerificationOutcome{
			Status:   reviewer.ReplyVerifySkipped,
			Duration: time.Since(start),
		}
	}

	round := max(1, req.Round)
	tmpDir, cleanup, err := MaterializeTree(ctx, req.RepoRoot, req.SessionID, round, req.TreeSHA)
	if err != nil {
		return reviewer.ReplyVerificationOutcome{
			Status:         reviewer.ReplyVerifyEnvUnavailable,
			EnvUnavailable: true,
			Reason:         fmt.Sprintf("materialize verification sandbox: %v", err),
			Duration:       time.Since(start),
		}
	}
	defer cleanup()

	useSeatbelt := canApplySeatbelt()
	if !useSeatbelt {
		return reviewer.ReplyVerificationOutcome{
			Status:         reviewer.ReplyVerifyEnvUnavailable,
			EnvUnavailable: true,
			Reason:         "OS kernel sandbox unavailable; refusing unsandboxed verification test execution",
			Duration:       time.Since(start),
		}
	}

	layers, missingRunners := buildReplyTestLayers(tmpDir, req)
	if len(layers) == 0 {
		if len(missingRunners) > 0 {
			return missingRunnerOutcome(missingRunners, time.Since(start))
		}
		return reviewer.ReplyVerificationOutcome{
			Status:   reviewer.ReplyVerifySkipped,
			Duration: time.Since(start),
		}
	}

	timeout := req.Config.Timeout.Std()
	if timeout <= 0 {
		timeout = config.DefaultVerificationTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	env := buildIsolatedEnv(runCtx, tmpDir, req.Config.Env, layersNeedGoModCache(layers))
	results, anyHardFail, anyEnvUnavail, envReason := runReplyLayers(runCtx, tmpDir, env, useSeatbelt, layers)

	if len(missingRunners) > 0 {
		msg := missingRunnerMessage(missingRunners)
		results = append(results, missingRunnerLayer(missingRunners, msg))
		anyEnvUnavail = true
		if envReason == "" {
			envReason = msg
		}
	}

	status := reviewer.ReplyVerifyPassed
	switch {
	case anyHardFail:
		status = reviewer.ReplyVerifyFailed
	case anyEnvUnavail:
		status = reviewer.ReplyVerifyEnvUnavailable
	}
	passedScopes, failedScopes, unattributed := aggregateReplyScopes(results)
	if status == reviewer.ReplyVerifyEnvUnavailable {
		// Anti-false-green: static_readonly_fallback never participates in Round 2.
		// Without real kernel-sandbox test execution no scope may be marked passed.
		passedScopes = nil
	}
	out := reviewer.ReplyVerificationOutcome{
		Status:              status,
		HardFailure:         anyHardFail,
		EnvUnavailable:      !anyHardFail && anyEnvUnavail,
		Reason:              envReason,
		Duration:            time.Since(start),
		Layers:              results,
		PassedScopes:        passedScopes,
		FailedScopes:        failedScopes,
		UnattributedFailure: unattributed,
	}
	out.Report = FormatReplyVerificationBlock(&out)
	return out
}

func hasCandidateReplyFiles(req *reviewer.ReplyVerificationRequest) bool {
	if strings.TrimSpace(req.Config.TestCmd) != "" {
		return true
	}
	for _, scope := range req.TargetScopes {
		if strings.TrimSpace(scope) != "" {
			return true
		}
	}
	for _, f := range mergeUnique(req.ChangedFiles, req.FindingFiles) {
		lower := strings.ToLower(normalizeSlashPath(f))
		if strings.HasSuffix(lower, ".go") ||
			strings.HasSuffix(lower, ".py") ||
			strings.HasSuffix(lower, ".rs") ||
			path.Base(lower) == cargoManifestLower {
			return true
		}
	}
	return false
}

func missingRunnerMessage(missingRunners []string) string {
	return "required test runner(s) not found in PATH: " + strings.Join(missingRunners, ", ")
}

func missingRunnerLayer(missingRunners []string, msg string) reviewer.ReplyTestLayerResult {
	return reviewer.ReplyTestLayerResult{
		Layer:               "runner_lookup",
		Command:             strings.Join(missingRunners, ", "),
		ExitCode:            -1,
		EnvUnavailable:      true,
		Output:              msg,
		UnattributedFailure: false,
	}
}

func missingRunnerOutcome(missingRunners []string, dur time.Duration) reviewer.ReplyVerificationOutcome {
	msg := missingRunnerMessage(missingRunners)
	out := reviewer.ReplyVerificationOutcome{
		Status:         reviewer.ReplyVerifyEnvUnavailable,
		EnvUnavailable: true,
		Reason:         msg,
		Duration:       dur,
		Layers:         []reviewer.ReplyTestLayerResult{missingRunnerLayer(missingRunners, msg)},
	}
	out.Report = FormatReplyVerificationBlock(&out)
	return out
}

func contextCancelReason(ctxErr error, layer string) string {
	if errors.Is(ctxErr, context.Canceled) {
		if layer == "" {
			return "verification canceled"
		}
		return layer + " canceled"
	}
	if layer == "" {
		return "verification timeout budget exhausted"
	}
	return layer + " timed out"
}

func runReplyLayers(
	runCtx context.Context,
	tmpDir string,
	env []string,
	useSeatbelt bool,
	layers []replyTestSpec,
) (results []reviewer.ReplyTestLayerResult, anyHardFail, anyEnvUnavail bool, envReason string) {
	results = make([]reviewer.ReplyTestLayerResult, 0, len(layers))
	for i, spec := range layers {
		if i > 0 && runCtx.Err() != nil {
			anyEnvUnavail = true
			if envReason == "" {
				envReason = contextCancelReason(runCtx.Err(), "")
			}
			break
		}
		res := executeReplyTestCommand(runCtx, tmpDir, env, useSeatbelt, spec)
		results = append(results, res)
		if res.ExitCode == 0 {
			continue
		}
		if res.EnvUnavailable {
			anyEnvUnavail = true
			if envReason == "" {
				if runCtx.Err() != nil {
					envReason = contextCancelReason(runCtx.Err(), res.Layer)
				} else {
					envReason = res.Layer + " hit sandbox/infra constraint"
				}
			}
			continue
		}
		anyHardFail = true
	}
	return results, anyHardFail, anyEnvUnavail, envReason
}

func layersNeedGoModCache(layers []replyTestSpec) bool {
	for _, l := range layers {
		if l.bin == "go" || l.layer == layerExplicitTestCmd {
			return true
		}
	}
	return false
}

type replyTestSpec struct {
	layer string
	label string
	bin   string
	args  []string
}

func buildReplyTestLayers(tmpDir string, req *reviewer.ReplyVerificationRequest) (specs []replyTestSpec, missingRunners []string) {
	if cmd := strings.TrimSpace(req.Config.TestCmd); cmd != "" {
		if _, err := exec.LookPath("sh"); err != nil {
			return nil, []string{"sh"}
		}
		return []replyTestSpec{{layer: layerExplicitTestCmd, label: cmd, bin: "sh", args: []string{"-c", cmd}}}, nil
	}
	allChanged := mergeUnique(req.ChangedFiles, req.FindingFiles)
	targetFiles := make([]string, 0, len(req.TargetScopes))
	for _, scope := range req.TargetScopes {
		norm := normalizeSlashPath(scope)
		if norm != "" && path.Ext(norm) != "" {
			targetFiles = append(targetFiles, norm)
		}
	}
	allChanged = mergeUnique(allChanged, targetFiles)
	if goSpecs, missing := buildGoReplySpecs(tmpDir, allChanged, req.TestDiff, req.TargetScopes); len(goSpecs) > 0 {
		specs = append(specs, goSpecs...)
	} else if missing != "" {
		missingRunners = append(missingRunners, missing)
	}
	if pySpec, missing := buildPythonReplySpec(tmpDir, allChanged); pySpec != nil {
		specs = append(specs, *pySpec)
	} else if missing != "" {
		missingRunners = append(missingRunners, missing)
	}
	if rsSpecs, missing := buildRustReplySpecs(tmpDir, allChanged, req.TestDiff); len(rsSpecs) > 0 {
		specs = append(specs, rsSpecs...)
	} else if missing != "" {
		missingRunners = append(missingRunners, missing)
	}
	return specs, missingRunners
}

func buildGoReplySpecs(tmpDir string, allChanged []string, testDiff string, targetScopes []string) (specs []replyTestSpec, missingRunner string) {
	if !fileExists(filepath.Join(tmpDir, "go.mod")) {
		return nil, ""
	}
	useReadonlyMod := !dirExists(filepath.Join(tmpDir, "vendor"))
	l1 := buildGoChangedTestsSpec(tmpDir, testDiff, useReadonlyMod)
	l2 := buildGoImpactedPkgsSpec(tmpDir, allChanged, targetScopes, useReadonlyMod)
	if l1 == nil && l2 == nil {
		return nil, ""
	}
	if _, err := exec.LookPath("go"); err != nil {
		return nil, "go"
	}
	if l1 != nil {
		specs = append(specs, *l1)
	}
	if l2 != nil {
		specs = append(specs, *l2)
	}
	return specs, ""
}

func buildPythonReplySpec(tmpDir string, allChanged []string) (spec *replyTestSpec, missingRunner string) {
	seen := make(map[string]bool)
	var pyTests []string
	for _, f := range allChanged {
		norm := normalizeSlashPath(f)
		if !strings.HasSuffix(strings.ToLower(norm), ".py") {
			continue
		}
		for _, target := range findPythonTestTargets(tmpDir, norm) {
			if !seen[target] && fileExists(filepath.Join(tmpDir, filepath.FromSlash(target))) {
				seen[target] = true
				pyTests = append(pyTests, target)
			}
		}
	}
	if len(pyTests) == 0 {
		return nil, ""
	}
	if _, err := exec.LookPath(runnerPytest); err != nil {
		return nil, runnerPytest
	}
	slices.Sort(pyTests)
	cacheDir := filepath.Join(tmpDir, ".cr-pytest-cache")
	args := make([]string, 0, 3+len(pyTests))
	args = append(args, "-o", "cache_dir="+cacheDir, "-v")
	args = append(args, pyTests...)
	return &replyTestSpec{
		layer: layerChangedTests,
		label: "pytest " + strings.Join(args, " "),
		bin:   runnerPytest,
		args:  args,
	}, ""
}

func buildRustReplySpecs(tmpDir string, allChanged []string, testDiff string) (specs []replyTestSpec, missingRunner string) {
	if !fileExists(filepath.Join(tmpDir, "Cargo.toml")) {
		return nil, ""
	}
	crates, _ := findRustCratesForFiles(tmpDir, allChanged)
	if len(crates) == 0 {
		return nil, ""
	}
	if _, err := exec.LookPath(runnerCargo); err != nil {
		return nil, runnerCargo
	}
	specs = append(specs, buildRustChangedTestsSpecs(tmpDir, testDiff)...)
	args := make([]string, 0, 2+2*len(crates))
	args = append(args, dirTest)
	for _, crate := range crates {
		args = append(args, "-p", crate)
	}
	args = append(args, "--tests")
	specs = append(specs, replyTestSpec{
		layer: "impacted_packages",
		label: "cargo " + strings.Join(args, " "),
		bin:   runnerCargo,
		args:  args,
	})
	return specs, ""
}

func buildRustChangedTestsSpecs(tmpDir, testDiff string) []replyTestSpec {
	integrationByCrate, unitByCrate := extractRustChangedTests(tmpDir, testDiff)
	var specs []replyTestSpec

	intCrates := make([]string, 0, len(integrationByCrate))
	for c := range integrationByCrate {
		intCrates = append(intCrates, c)
	}
	slices.Sort(intCrates)
	for _, crate := range intCrates {
		stems := integrationByCrate[crate]
		slices.Sort(stems)
		for _, stem := range stems {
			args := []string{dirTest, "-p", crate, "--test", stem}
			specs = append(specs, replyTestSpec{
				layer: layerChangedTests,
				label: "cargo " + strings.Join(args, " "),
				bin:   runnerCargo,
				args:  args,
			})
		}
	}

	unitCrates := make([]string, 0, len(unitByCrate))
	for c := range unitByCrate {
		unitCrates = append(unitCrates, c)
	}
	slices.Sort(unitCrates)
	for _, crate := range unitCrates {
		fns := unitByCrate[crate]
		slices.Sort(fns)
		args := make([]string, 0, 6+len(fns))
		args = append(args, dirTest, "-p", crate, "--tests", "--")
		args = append(args, fns...)
		specs = append(specs, replyTestSpec{
			layer: layerChangedTests,
			label: "cargo " + strings.Join(args, " "),
			bin:   runnerCargo,
			args:  args,
		})
	}
	return specs
}

func extractRustChangedTests(tmpDir, testDiff string) (integrationByCrate, unitByCrate map[string][]string) {
	integrationByCrate = make(map[string][]string)
	unitByCrate = make(map[string][]string)
	intSeen := make(map[string]bool)
	unitSeen := make(map[string]bool)

	hunksByFile := parseChangedNewLineRanges(testDiff)
	files := make([]string, 0, len(hunksByFile))
	for f := range hunksByFile {
		if strings.HasSuffix(strings.ToLower(f), ".rs") {
			files = append(files, f)
		}
	}
	slices.Sort(files)

	for _, rel := range files {
		full := filepath.Join(tmpDir, filepath.FromSlash(rel))
		if !fileExists(full) {
			continue
		}
		crate := findRustCrateName(tmpDir, rel)
		if crate == "" {
			continue
		}
		if isRustIntegrationTestFile(rel) {
			stem := strings.TrimSuffix(path.Base(rel), path.Ext(rel))
			key := crate + "\x00" + stem
			if stem != "" && !intSeen[key] {
				intSeen[key] = true
				integrationByCrate[crate] = append(integrationByCrate[crate], stem)
			}
			continue
		}
		for _, fn := range findRustTestFnsInRanges(full, hunksByFile[rel]) {
			key := crate + "\x00" + fn
			if !unitSeen[key] {
				unitSeen[key] = true
				unitByCrate[crate] = append(unitByCrate[crate], fn)
			}
		}
	}
	return integrationByCrate, unitByCrate
}

func isRustIntegrationTestFile(normPath string) bool {
	lower := strings.ToLower(normPath)
	base := path.Base(lower)
	return strings.HasSuffix(base, ".rs") && base != "mod.rs" && path.Base(path.Dir(lower)) == dirTests
}

type rustTestSpan struct {
	name      string
	startLine int
	endLine   int
}

func findRustTestFnsInRanges(filePath string, ranges []lineSpan) []string {
	content := readBoundedText(filePath)
	if content == "" || len(ranges) == 0 {
		return nil
	}
	spans := parseRustTestSpans(strings.Split(content, "\n"))
	var out []string
	for _, s := range spans {
		if overlapsAnyRange(s.startLine, s.endLine, ranges) {
			out = append(out, s.name)
		}
	}
	return out
}

func parseRustTestSpans(lines []string) []rustTestSpan {
	var spans []rustTestSpan
	attrStart := -1
	attrDepth := 0
	for i := range lines {
		line := lines[i]
		if attrDepth > 0 {
			attrDepth += bracketDelta(line)
			continue
		}
		if rustTestAttrRE.MatchString(line) {
			if attrStart < 0 {
				attrStart = i + 1
			}
			if d := bracketDelta(line); d > 0 {
				attrDepth = d
			}
			continue
		}
		m := rustTestFnRE.FindStringSubmatch(line)
		if len(m) != 2 {
			if attrStart >= 0 && !isRustAttrInterlude(line) {
				attrStart = -1
			}
			continue
		}
		name := m[1]
		if attrStart < 0 && !strings.HasPrefix(name, "test_") {
			continue
		}
		startLine := i + 1
		if attrStart >= 0 {
			startLine = attrStart
			attrStart = -1
		}
		spans = append(spans, rustTestSpan{name: name, startLine: startLine, endLine: findBraceBlockEnd(lines, i)})
	}
	return spans
}

func isRustAttrInterlude(line string) bool {
	trimmed := strings.TrimSpace(line)
	return trimmed == "" ||
		strings.HasPrefix(trimmed, "#[") ||
		strings.HasPrefix(trimmed, "//") ||
		strings.HasPrefix(trimmed, "/*") ||
		strings.HasPrefix(trimmed, "*")
}

func bracketDelta(line string) int {
	delta := 0
	for i := 0; i < len(line); i++ {
		switch line[i] {
		case '[':
			delta++
		case ']':
			delta--
		case '"':
			i = skipDoubleQuoted(line, i)
		case '/':
			if i+1 < len(line) && line[i+1] == '/' {
				return delta
			}
		}
	}
	return delta
}

func overlapsAnyRange(startLine, endLine int, ranges []lineSpan) bool {
	for _, r := range ranges {
		if r.start <= endLine && r.end >= startLine {
			return true
		}
	}
	return false
}

type rustLexState struct {
	blockCommentDepth int
	rawStringHashes   int
	inRawString       bool
	inString          bool
}

func findBraceBlockEnd(lines []string, startIdx int) int {
	depth := 0
	opened := false
	var st rustLexState
	for i := startIdx; i < len(lines); i++ {
		line := lines[i]
		for j := 0; j < len(line); j++ {
			if next, handled := st.advance(line, j); handled {
				j = next
				continue
			}
			switch line[j] {
			case '{':
				depth++
				opened = true
			case '}':
				if opened {
					depth--
					if depth == 0 {
						return i + 1
					}
				}
			}
		}
	}
	return startIdx + 1
}

func (st *rustLexState) advance(line string, j int) (nextIdx int, handled bool) {
	if next, ok := st.advanceActive(line, j); ok {
		return next, true
	}
	if j+1 < len(line) && line[j] == '/' {
		if line[j+1] == '/' {
			return len(line), true
		}
		if line[j+1] == '*' {
			st.blockCommentDepth = 1
			return j + 1, true
		}
	}
	if line[j] == 'r' {
		if hashes, endIdx, ok := matchRawStringStart(line, j); ok {
			st.inRawString = true
			st.rawStringHashes = hashes
			return endIdx, true
		}
	}
	if line[j] == '"' {
		st.inString = true
		return j, true
	}
	if line[j] == '\'' {
		if endIdx, ok := skipRustCharLiteral(line, j); ok {
			return endIdx, true
		}
	}
	return j, false
}

func (st *rustLexState) advanceActive(line string, j int) (nextIdx int, handled bool) {
	if st.blockCommentDepth > 0 {
		if j+1 < len(line) && line[j] == '/' && line[j+1] == '*' {
			st.blockCommentDepth++
			return j + 1, true
		}
		if j+1 < len(line) && line[j] == '*' && line[j+1] == '/' {
			st.blockCommentDepth--
			return j + 1, true
		}
		return j, true
	}
	if st.inRawString {
		if line[j] == '"' && matchesRawStringEnd(line, j, st.rawStringHashes) {
			st.inRawString = false
			return j + st.rawStringHashes, true
		}
		return j, true
	}
	if st.inString {
		if line[j] == '\\' && j+1 < len(line) {
			return j + 1, true
		}
		if line[j] == '"' {
			st.inString = false
		}
		return j, true
	}
	return j, false
}

func matchRawStringStart(line string, idx int) (hashes, endIdx int, ok bool) {
	k := idx + 1
	for k < len(line) && line[k] == '#' {
		k++
	}
	if k < len(line) && line[k] == '"' {
		return k - idx - 1, k, true
	}
	return 0, idx, false
}

func matchesRawStringEnd(line string, quoteIdx, hashes int) bool {
	if quoteIdx+hashes >= len(line) {
		return false
	}
	for k := 1; k <= hashes; k++ {
		if line[quoteIdx+k] != '#' {
			return false
		}
	}
	return true
}

func skipRustCharLiteral(line string, idx int) (endIdx int, ok bool) {
	if idx+2 >= len(line) {
		return idx, false
	}
	if line[idx+1] == '\\' && idx+3 < len(line) && line[idx+3] == '\'' {
		return idx + 3, true
	}
	if line[idx+2] == '\'' {
		return idx + 2, true
	}
	return idx, false
}

func skipDoubleQuoted(line string, quoteIdx int) int {
	for j := quoteIdx + 1; j < len(line); j++ {
		if line[j] == '\\' && j+1 < len(line) {
			j++
			continue
		}
		if line[j] == '"' {
			return j
		}
	}
	return len(line)
}

func buildGoChangedTestsSpec(tmpDir, testDiff string, useReadonlyMod bool) *replyTestSpec {
	hunksByFile := parseChangedNewLineRanges(testDiff)
	var pkgs []string
	var tests []string
	pkgSeen := make(map[string]bool)
	testSeen := make(map[string]bool)
	fset := token.NewFileSet()

	files := make([]string, 0, len(hunksByFile))
	for f := range hunksByFile {
		if strings.HasSuffix(strings.ToLower(f), "_test.go") {
			files = append(files, f)
		}
	}
	slices.Sort(files)

	for _, rel := range files {
		full := filepath.Join(tmpDir, filepath.FromSlash(rel))
		if !fileExists(full) {
			continue
		}
		matched := findGoTestsInRanges(fset, full, hunksByFile[rel])
		if len(matched) == 0 {
			continue
		}
		pkg := goRelPkg(rel)
		if !pkgSeen[pkg] {
			pkgSeen[pkg] = true
			pkgs = append(pkgs, pkg)
		}
		for _, fn := range matched {
			if !testSeen[fn] {
				testSeen[fn] = true
				tests = append(tests, regexp.QuoteMeta(fn))
			}
		}
	}
	if len(pkgs) == 0 || len(tests) == 0 {
		return nil
	}
	slices.Sort(pkgs)
	slices.Sort(tests)
	runExpr := "^(" + strings.Join(tests, "|") + ")$"
	args := make([]string, 0, 5+len(pkgs))
	args = append(args, "test")
	if useReadonlyMod {
		args = append(args, "-mod=readonly")
	}
	args = append(args, "-count=1", "-run", runExpr)
	args = append(args, pkgs...)
	return &replyTestSpec{
		layer: layerChangedTests,
		label: "go " + strings.Join(args, " "),
		bin:   "go",
		args:  args,
	}
}

func buildGoImpactedPkgsSpec(tmpDir string, files, targetScopes []string, useReadonlyMod bool) *replyTestSpec {
	seen := make(map[string]bool)
	var pkgs []string
	addPkg := func(pkg string, requireTests bool) {
		if seen[pkg] {
			return
		}
		dir := filepath.Join(tmpDir, filepath.FromSlash(strings.TrimPrefix(pkg, "./")))
		if requireTests {
			if !dirContainsGoTests(dir) {
				return
			}
		} else if !dirContainsGoFiles(dir) {
			return
		}
		seen[pkg] = true
		pkgs = append(pkgs, pkg)
	}
	for _, f := range files {
		norm := normalizeSlashPath(f)
		if !strings.HasSuffix(strings.ToLower(norm), ".go") {
			continue
		}
		addPkg(goRelPkg(norm), true)
	}
	for _, rawScope := range targetScopes {
		scope := strings.TrimSpace(strings.TrimPrefix(normalizeSlashPath(rawScope), "./"))
		if scope == "" || scope == "unattributed" || scope == layerExplicitTestCmd || path.Ext(scope) != "" {
			continue
		}
		if scope == "." {
			addPkg(".", false)
			continue
		}
		addPkg("./"+scope, false)
	}
	if len(pkgs) == 0 {
		return nil
	}
	slices.Sort(pkgs)
	args := make([]string, 0, 3+len(pkgs))
	args = append(args, "test")
	if useReadonlyMod {
		args = append(args, "-mod=readonly")
	}
	args = append(args, "-count=1")
	args = append(args, pkgs...)
	return &replyTestSpec{
		layer: "impacted_packages",
		label: "go " + strings.Join(args, " "),
		bin:   "go",
		args:  args,
	}
}

func dirContainsGoFiles(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(strings.ToLower(e.Name()), ".go") {
			return true
		}
	}
	return false
}

func goRelPkg(normPath string) string {
	dir := path.Dir(normPath)
	if dir == "." || dir == "" {
		return "."
	}
	return "./" + dir
}

func dirContainsGoTests(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(strings.ToLower(e.Name()), "_test.go") {
			return true
		}
	}
	return false
}

type lineSpan struct {
	start int
	end   int
}

func parseChangedNewLineRanges(patch string) map[string][]lineSpan {
	out := make(map[string][]lineSpan)
	var cur diffFileCursor
	for line := range strings.SplitSeq(patch, "\n") {
		if cur.step(line) || cur.deleted || cur.path == "" || !strings.HasPrefix(line, "@@ ") {
			continue
		}
		m := hunkHeaderRE.FindStringSubmatch(line)
		if len(m) < 2 {
			continue
		}
		start, sErr := strconv.Atoi(m[1])
		if sErr != nil {
			continue
		}
		count := 1
		if len(m) >= 3 && m[2] != "" {
			parsed, cErr := strconv.Atoi(m[2])
			if cErr != nil || parsed <= 0 {
				continue
			}
			count = parsed
		}
		out[cur.path] = append(out[cur.path], lineSpan{start: start, end: start + count - 1})
	}
	return out
}

func findGoTestsInRanges(fset *token.FileSet, filePath string, ranges []lineSpan) []string {
	parsed, err := parser.ParseFile(fset, filePath, nil, 0)
	if err != nil {
		return nil
	}
	var out []string
	for _, decl := range parsed.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Recv != nil || fn.Name == nil {
			continue
		}
		name := fn.Name.Name
		if !strings.HasPrefix(name, "Test") || name == "TestMain" {
			continue
		}
		startLine := fset.Position(fn.Pos()).Line
		endLine := fset.Position(fn.End()).Line
		if overlapsAnyRange(startLine, endLine, ranges) {
			out = append(out, name)
		}
	}
	return out
}

func findRustCratesForFiles(tmpDir string, files []string) (crates []string, sawRust bool) {
	seen := make(map[string]bool)
	for _, f := range files {
		norm := normalizeSlashPath(f)
		lower := strings.ToLower(norm)
		if !strings.HasSuffix(lower, ".rs") && path.Base(lower) != cargoManifestLower {
			continue
		}
		sawRust = true
		crate := findRustCrateName(tmpDir, norm)
		if crate != "" && !seen[crate] {
			seen[crate] = true
			crates = append(crates, crate)
		}
	}
	slices.Sort(crates)
	return crates, sawRust
}

func findRustCrateName(tmpDir, normPath string) string {
	dir := path.Dir(normPath)
	if path.Base(strings.ToLower(normPath)) == cargoManifestLower {
		if content := readBoundedText(filepath.Join(tmpDir, filepath.FromSlash(normPath))); content != "" {
			return parseCargoCrateName(content)
		}
		return ""
	}
	for {
		cargoPath := filepath.Join(tmpDir, "Cargo.toml")
		if dir != "." && dir != "" {
			cargoPath = filepath.Join(tmpDir, filepath.FromSlash(dir), "Cargo.toml")
		}
		if content := readBoundedText(cargoPath); content != "" {
			if crate := parseCargoCrateName(content); crate != "" {
				return crate
			}
		}
		if dir == "." || dir == "" || dir == "/" {
			return ""
		}
		parent := path.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

func probeSeatbelt() bool {
	return probeSeatbeltResult().Available
}

func unlinkRepoDepSymlinks(tmpDir string) {
	for _, name := range localDependencyDirs {
		target := filepath.Join(tmpDir, name)
		info, err := os.Lstat(target)
		if err != nil {
			continue
		}
		if info.Mode()&os.ModeSymlink != 0 {
			_ = os.Remove(target)
		}
	}
}

func wrapWithSeatbelt(tmpDir, bin string, args []string) (wrappedBin string, wrappedArgs []string) {
	realTmp := filepath.Clean(tmpDir)
	if resolved, err := filepath.EvalSymlinks(realTmp); err == nil {
		realTmp = resolved
	}
	profile := fmt.Sprintf(
		`(version 1)(allow default)(deny network*)(deny file-write*)(allow file-write* (subpath %q) (subpath "/dev"))`,
		realTmp,
	)
	wrappedArgs = make([]string, 0, 4+len(args))
	wrappedArgs = append(wrappedArgs, "-p", profile, "--", bin)
	wrappedArgs = append(wrappedArgs, args...)
	return seatbeltBinary, wrappedArgs
}

func buildIsolatedEnv(ctx context.Context, tmpDir string, extra map[string]string, needsGoModCache bool) []string {
	homeDir := filepath.Join(tmpDir, ".cr-home")
	workTmp := filepath.Join(tmpDir, ".cr-tmp")
	xdgCache := filepath.Join(tmpDir, ".cr-xdg-cache")
	localAppData := filepath.Join(tmpDir, ".cr-localappdata")
	appData := filepath.Join(tmpDir, ".cr-appdata")
	goCache := filepath.Join(tmpDir, ".cr-gocache")
	pyCache := filepath.Join(tmpDir, ".cr-pycache")
	cargoTarget := filepath.Join(tmpDir, ".cr-cargo-target")
	npmCache := filepath.Join(tmpDir, ".cr-npm-cache")
	for _, dir := range []string{homeDir, workTmp, xdgCache, localAppData, appData, goCache, pyCache, cargoTarget, npmCache} {
		_ = os.MkdirAll(dir, 0o700)
	}

	skip := maps.Clone(reservedIsolationKeys)
	for k := range extra {
		if !reservedIsolationKeys[k] {
			skip[k] = true
		}
	}

	base := os.Environ()
	hasGoModCache := skip["GOMODCACHE"]
	out := make([]string, 0, len(base)+len(extra)+18)
	for _, kv := range base {
		k, _, ok := strings.Cut(kv, "=")
		if ok && skip[k] {
			continue
		}
		if ok && k == "GOMODCACHE" {
			hasGoModCache = true
		}
		out = append(out, kv)
	}
	out = append(out,
		"HOME="+homeDir,
		"TMPDIR="+workTmp,
		"TEMP="+workTmp,
		"TMP="+workTmp,
		"USERPROFILE="+homeDir,
		"LOCALAPPDATA="+localAppData,
		"APPDATA="+appData,
		"XDG_CACHE_HOME="+xdgCache,
		"GOCACHE="+goCache,
		"PYTHONDONTWRITEBYTECODE=1",
		"PYTHONPYCACHEPREFIX="+pyCache,
		"CARGO_TARGET_DIR="+cargoTarget,
		"NPM_CONFIG_CACHE="+npmCache,
		"GOPROXY=off",
		"GOSUMDB=off",
		"CI=1",
		"CR_VERIFY_SANDBOX=1",
	)
	if needsGoModCache && !hasGoModCache {
		if modCache := resolveHostGoEnv(ctx, "GOMODCACHE"); modCache != "" {
			out = append(out, "GOMODCACHE="+modCache)
		}
	}
	keys := make([]string, 0, len(extra))
	for k := range extra {
		if reservedIsolationKeys[k] {
			continue
		}
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		out = append(out, k+"="+extra[k])
	}
	return out
}

func resolveHostGoEnv(ctx context.Context, key string) string {
	cmd := exec.CommandContext(ctx, "go", "env", key)
	procgroup.Configure(cmd, replyCmdWaitDelay)
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

type headTailBuffer struct {
	mu                   sync.Mutex
	head                 []byte
	tail                 []byte
	headLimit            int
	tailLimit            int
	truncated            bool
	partialLine          []byte
	partialOverflow      bool
	overflowTail         []byte
	failDigest           []byte
	failDigestOverflow   bool
	inFailSection        bool
	sawHardFailMarker    bool
	goSawFailSincePkgEnd bool
}

func newHeadTailBuffer(headLimit, tailLimit int) *headTailBuffer {
	return &headTailBuffer{
		head:      make([]byte, 0, headLimit),
		tail:      make([]byte, 0, tailLimit),
		headLimit: headLimit,
		tailLimit: tailLimit,
	}
}

func (b *headTailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	total := len(p)
	b.streamLines(p)
	if rem := b.headLimit - len(b.head); rem > 0 {
		take := min(rem, len(p))
		b.head = append(b.head, p[:take]...)
		p = p[take:]
	}
	if len(p) == 0 {
		return total, nil
	}
	if len(p) >= b.tailLimit {
		b.truncated = true
		b.tail = append(b.tail[:0], p[len(p)-b.tailLimit:]...)
		return total, nil
	}
	if overflow := len(b.tail) + len(p) - b.tailLimit; overflow > 0 {
		b.truncated = true
		copy(b.tail, b.tail[overflow:])
		b.tail = b.tail[:len(b.tail)-overflow]
	}
	b.tail = append(b.tail, p...)
	return total, nil
}

func (b *headTailBuffer) streamLines(p []byte) {
	for len(p) > 0 {
		idx := slices.Index(p, '\n')
		if idx < 0 {
			b.appendPartial(p)
			return
		}
		b.appendPartial(p[:idx])
		b.flushPartial()
		p = p[idx+1:]
	}
}

func (b *headTailBuffer) appendPartial(chunk []byte) {
	rem := partialLineMaxBytes - len(b.partialLine)
	if rem > 0 {
		take := min(rem, len(chunk))
		b.partialLine = append(b.partialLine, chunk[:take]...)
		chunk = chunk[take:]
	}
	if len(chunk) == 0 {
		return
	}
	const tailKeep = 64
	if !b.partialOverflow {
		b.partialOverflow = true
		seedStart := max(0, len(b.partialLine)-tailKeep)
		b.overflowTail = append(b.overflowTail[:0], b.partialLine[seedStart:]...)
	}
	combined := make([]byte, 0, len(b.overflowTail)+len(chunk))
	combined = append(combined, b.overflowTail...)
	combined = append(combined, chunk...)
	if hasHardFailureMarker(string(combined)) {
		b.sawHardFailMarker = true
	}
	if len(combined) > tailKeep {
		combined = combined[len(combined)-tailKeep:]
	}
	b.overflowTail = append(b.overflowTail[:0], combined...)
}

func (b *headTailBuffer) flushPartial() {
	if len(b.partialLine) == 0 && !b.partialOverflow {
		return
	}
	line := string(b.partialLine)
	overflow := b.partialOverflow
	b.partialLine = b.partialLine[:0]
	b.overflowTail = b.overflowTail[:0]
	b.partialOverflow = false
	b.recordLine(line, overflow)
}

func (b *headTailBuffer) recordLine(raw string, lineOverflow bool) {
	if hasHardFailureMarker(raw) {
		b.sawHardFailMarker = true
	}
	trimmed := strings.TrimSpace(raw)
	leftTrim := strings.TrimLeft(raw, " \t")
	if b.recordSummaryBoundary(raw, trimmed, leftTrim, lineOverflow) {
		return
	}
	if b.inFailSection {
		if lineOverflow {
			b.failDigestOverflow = true
			return
		}
		if isGoBlockTerminator(raw, trimmed) {
			b.inFailSection = false
			b.appendFailDigest(raw)
			return
		}
		b.appendFailDigest(raw)
		return
	}
	if strings.HasPrefix(trimmed, "panic:") || strings.HasPrefix(trimmed, "panicked at") {
		if lineOverflow {
			b.failDigestOverflow = true
			return
		}
		b.appendFailDigest(raw)
	}
}

func (b *headTailBuffer) recordSummaryBoundary(raw, trimmed, leftTrim string, lineOverflow bool) bool {
	matched := true
	switch {
	case goFailHeaderRE.MatchString(leftTrim):
		b.inFailSection = true
		b.goSawFailSincePkgEnd = true
		b.appendFailDigest(raw)
	case strings.HasPrefix(raw, "FAIL\t"):
		b.inFailSection = false
		b.goSawFailSincePkgEnd = false
		b.appendFailDigest(raw)
	case strings.HasPrefix(raw, "ok  \t"), strings.HasPrefix(raw, "?   \t"):
		wasFail := b.inFailSection || b.goSawFailSincePkgEnd
		b.inFailSection = false
		b.goSawFailSincePkgEnd = false
		if wasFail {
			b.appendFailDigest(raw)
		}
	case trimmed == failMarker, trimmed == testOutputFailed:
		b.inFailSection = false
		b.appendFailDigest(raw)
	case strings.HasPrefix(trimmed, "FAILED "), strings.HasPrefix(trimmed, "ERROR "):
		b.appendFailDigest(raw)
	case cargoFailLineRE.MatchString(trimmed):
		b.appendFailDigest(raw)
	case cargoBlockHdrRE.MatchString(trimmed):
		b.inFailSection = true
		b.appendFailDigest(raw)
	case b.inFailSection && (trimmed == "failures:" || strings.HasPrefix(trimmed, "test result:")):
		b.inFailSection = false
		b.appendFailDigest(raw)
	default:
		matched = false
	}
	if matched && lineOverflow {
		b.failDigestOverflow = true
	}
	return matched
}

func (b *headTailBuffer) appendFailDigest(line string) {
	if b.failDigestOverflow {
		return
	}
	if len(b.failDigest)+len(line)+1 > failDigestMaxBytes {
		b.failDigestOverflow = true
		return
	}
	b.failDigest = append(b.failDigest, line...)
	b.failDigest = append(b.failDigest, '\n')
}

func (b *headTailBuffer) analysisString() string {
	if !b.truncated {
		return string(b.head) + string(b.tail)
	}
	return string(b.head) + "\n" + failTruncationBoundary + "\n" + string(b.tail)
}

func classifyBufferInfraFailure(buf *headTailBuffer) bool {
	if buf == nil {
		return false
	}
	buf.flushPartial()
	if buf.sawHardFailMarker {
		return false
	}
	if !buf.truncated {
		return classifyInfraFailure(buf.analysisString())
	}
	if buf.failDigestOverflow {
		return false
	}
	if len(buf.failDigest) > 0 {
		return classifyInfraFailure(string(buf.failDigest))
	}
	return classifyInfraFailure(buf.analysisString())
}

func (b *headTailBuffer) compactString(maxBytes int) string {
	if !b.truncated && len(b.head)+len(b.tail) <= maxBytes {
		return string(b.head) + string(b.tail)
	}
	const sep = "\n... [middle truncated] ...\n"
	if maxBytes <= len(sep)+16 {
		return truncateUTF8Verify(b.analysisString(), maxBytes)
	}
	headBudget := min(len(b.head), min(outputHeadBytes, (maxBytes-len(sep))/3))
	head := truncateUTF8Verify(string(b.head), headBudget)
	tailBudget := maxBytes - len(head) - len(sep)
	tail := truncateUTF8Suffix(string(b.tail), tailBudget)
	return head + sep + tail
}

func executeReplyTestCommand(
	ctx context.Context,
	tmpDir string,
	env []string,
	useSeatbelt bool,
	spec replyTestSpec,
) reviewer.ReplyTestLayerResult {
	bin, args := spec.bin, spec.args
	if useSeatbelt {
		bin, args = wrapWithSeatbelt(tmpDir, bin, args)
	}
	start := time.Now()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = tmpDir
	cmd.Env = env
	procgroup.Configure(cmd, replyCmdWaitDelay)

	buf := newHeadTailBuffer(outputHeadBytes, outputTailBytes)
	collector := newScopeCollector(tmpDir, spec.layer, spec.bin, spec.label)
	cmd.Stdout = io.MultiWriter(buf, collector)
	cmd.Stderr = io.MultiWriter(buf, collector)
	err := cmd.Run()
	dur := time.Since(start)
	compactOut := buf.compactString(maxLayerOutputBytes)
	exitCode := 0
	var infraHit bool
	if err != nil {
		if ee, ok := errors.AsType[*exec.ExitError](err); ok {
			exitCode = ee.ExitCode()
		} else {
			exitCode = -1
		}
		if len(buf.head) == 0 && len(buf.tail) == 0 {
			errText := err.Error()
			compactOut = truncateUTF8Verify(errText, maxLayerOutputBytes)
			infraHit = classifyInfraFailure(errText)
			collector.feedText(errText)
		} else {
			infraHit = classifyBufferInfraFailure(buf)
		}
	}
	timedOut := err != nil && (errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(ctx.Err(), context.Canceled))
	envUnavail := exitCode != 0 && (timedOut || infraHit)
	passedScopes, failedScopes, unattributed := collector.finish(exitCode, timedOut)
	return reviewer.ReplyTestLayerResult{
		Layer:               spec.layer,
		Command:             spec.label,
		ExitCode:            exitCode,
		EnvUnavailable:      envUnavail,
		Duration:            dur,
		Output:              compactOut,
		PassedScopes:        passedScopes,
		FailedScopes:        failedScopes,
		UnattributedFailure: unattributed,
	}
}

func classifyInfraFailure(output string) bool {
	if hasHardFailureMarker(output) {
		return false
	}
	if ok, handled := classifyGoInfraFailure(output); handled {
		return ok
	}
	if ok, handled := classifyPytestInfraFailure(output); handled {
		return ok
	}
	if ok, handled := classifyCargoInfraFailure(output); handled {
		return ok
	}
	for line := range strings.SplitSeq(output, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == failMarker || trimmed == testOutputFailed {
			return false
		}
	}
	return hasAnchoredInfraLine(output)
}

func hasHardFailureMarker(output string) bool {
	lower := strings.ToLower(output)
	for _, marker := range hardFailMarkers {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

type failBlock struct {
	name string
	body string
}

func classifyGoInfraFailure(output string) (isInfra, handled bool) {
	if !strings.Contains(output, "--- FAIL:") && !strings.Contains(output, "\nFAIL\t") && !strings.HasPrefix(output, "FAIL\t") {
		return false, false
	}
	segments, failedPkgs := splitGoPackageSegments(output)
	totalLeaves := 0
	for _, seg := range segments {
		leaves := extractGoLeafFailBlocks(seg.text)
		if seg.failed && len(leaves) == 0 {
			if panics := extractPanicLines(seg.text); len(panics) > 0 && allLinesAnchoredInfra(panics) {
				totalLeaves += len(panics)
				continue
			}
			return false, true
		}
		for _, leaf := range leaves {
			totalLeaves++
			if !hasAnchoredInfraLine(leaf.body) {
				return false, true
			}
		}
		if panics := extractPanicLines(seg.text); len(panics) > 0 && !allLinesAnchoredInfra(panics) {
			return false, true
		}
	}
	if failedPkgs == 0 && totalLeaves == 0 {
		return false, true
	}
	return totalLeaves > 0, true
}

func extractPanicLines(seg string) []string {
	var out []string
	for line := range strings.SplitSeq(seg, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "panic:") || strings.HasPrefix(trimmed, "panicked at") {
			out = append(out, trimmed)
		}
	}
	return out
}

func allLinesAnchoredInfra(lines []string) bool {
	for _, line := range lines {
		if !hasAnchoredInfraLine(line) {
			return false
		}
	}
	return len(lines) > 0
}

type goPkgSegment struct {
	text   string
	failed bool
}

func splitGoPackageSegments(output string) (segments []goPkgSegment, failedPkgs int) {
	var cur strings.Builder
	for line := range strings.SplitSeq(output, "\n") {
		switch {
		case strings.HasPrefix(line, "FAIL\t"):
			failedPkgs++
			segments = append(segments, goPkgSegment{text: cur.String(), failed: true})
			cur.Reset()
		case strings.HasPrefix(line, "ok  \t"), strings.HasPrefix(line, "?   \t"):
			segments = append(segments, goPkgSegment{text: cur.String(), failed: false})
			cur.Reset()
		default:
			cur.WriteString(line)
			cur.WriteByte('\n')
		}
	}
	if strings.TrimSpace(cur.String()) != "" {
		segments = append(segments, goPkgSegment{text: cur.String(), failed: false})
	}
	return segments, failedPkgs
}

func extractGoLeafFailBlocks(seg string) []failBlock {
	var all []failBlock
	var curName string
	var curBody strings.Builder
	inBlock := false
	flush := func() {
		if inBlock {
			all = append(all, failBlock{name: curName, body: curBody.String()})
			curBody.Reset()
			inBlock = false
		}
	}
	for line := range strings.SplitSeq(seg, "\n") {
		trimmed := strings.TrimLeft(line, " \t")
		if m := goFailHeaderRE.FindStringSubmatch(trimmed); len(m) == 2 {
			flush()
			curName = m[1]
			inBlock = true
			continue
		}
		if inBlock && isGoBlockTerminator(line, trimmed) {
			flush()
			continue
		}
		if inBlock {
			curBody.WriteString(line)
			curBody.WriteByte('\n')
		}
	}
	flush()
	if len(all) <= 1 {
		return all
	}
	leaves := make([]failBlock, 0, len(all))
	for i, blk := range all {
		if strings.TrimSpace(blk.body) == "" && hasChildFailBlock(all, i, blk.name+"/") {
			continue
		}
		leaves = append(leaves, blk)
	}
	return leaves
}

func isGoBlockTerminator(raw, trimmed string) bool {
	if strings.HasPrefix(trimmed, "--- PASS:") || strings.HasPrefix(trimmed, "--- SKIP:") || trimmed == failTruncationBoundary {
		return true
	}
	return raw == failMarker || raw == "PASS" || strings.HasPrefix(raw, "FAIL\t") ||
		strings.HasPrefix(raw, "ok  \t") || strings.HasPrefix(raw, "?   \t") || strings.HasPrefix(raw, "# ")
}

func hasChildFailBlock(blocks []failBlock, selfIdx int, prefix string) bool {
	for i, blk := range blocks {
		if i != selfIdx && strings.HasPrefix(blk.name, prefix) {
			return true
		}
	}
	return false
}

func classifyPytestInfraFailure(output string) (isInfra, handled bool) {
	var failLines []string
	for line := range strings.SplitSeq(output, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "FAILED ") || strings.HasPrefix(trimmed, "ERROR ") {
			failLines = append(failLines, trimmed)
		}
	}
	if len(failLines) == 0 {
		return false, false
	}
	for _, line := range failLines {
		if !hasAnchoredInfraLine(line) {
			return false, true
		}
	}
	return true, true
}

func classifyCargoInfraFailure(output string) (isInfra, handled bool) {
	var failedNames []string
	for line := range strings.SplitSeq(output, "\n") {
		if m := cargoFailLineRE.FindStringSubmatch(strings.TrimSpace(line)); len(m) == 2 {
			failedNames = append(failedNames, m[1])
		}
	}
	if len(failedNames) == 0 {
		return false, false
	}
	blocks := extractCargoFailBlocks(output)
	if len(blocks) < len(failedNames) {
		return false, true
	}
	for _, name := range failedNames {
		body, ok := blocks[name]
		if !ok || !hasAnchoredInfraLine(body) {
			return false, true
		}
	}
	return true, true
}

func extractCargoFailBlocks(output string) map[string]string {
	blocks := make(map[string]string)
	var curName string
	var curBody strings.Builder
	flush := func() {
		if curName != "" {
			blocks[curName] = curBody.String()
			curName = ""
			curBody.Reset()
		}
	}
	for line := range strings.SplitSeq(output, "\n") {
		trimmed := strings.TrimSpace(line)
		if m := cargoBlockHdrRE.FindStringSubmatch(trimmed); len(m) == 2 {
			flush()
			curName = m[1]
			continue
		}
		if curName != "" && (trimmed == "failures:" || strings.HasPrefix(trimmed, "test result:")) {
			flush()
			continue
		}
		if curName != "" {
			curBody.WriteString(line)
			curBody.WriteByte('\n')
		}
	}
	flush()
	return blocks
}

func hasAnchoredInfraLine(text string) bool {
	inExpectedBlock := false
	for line := range strings.SplitSeq(text, "\n") {
		trimmed := strings.TrimSpace(line)
		lowerTrim := strings.ToLower(trimmed)
		if inExpectedBlock {
			if !isActualSectionStart(line, lowerTrim) {
				continue
			}
			inExpectedBlock = false
		}
		if isStandaloneExpectedHeader(lowerTrim) {
			inExpectedBlock = true
			continue
		}
		lower := strings.ToLower(line)
		if strings.Contains(lower, "assert ") ||
			strings.Contains(lower, "!=") ||
			strings.Contains(lower, "==") {
			continue
		}
		scrubbed := stripInlineWantClause(line)
		for _, re := range infraLinePatterns {
			if re.MatchString(scrubbed) {
				return true
			}
		}
	}
	return false
}

func isStandaloneExpectedHeader(lowerTrim string) bool {
	for _, prefix := range []string{"expected:", "want:"} {
		rest, ok := strings.CutPrefix(lowerTrim, prefix)
		if !ok {
			continue
		}
		if !hasUnquotedWord(rest, "actual") && !hasUnquotedWord(rest, "got") {
			return true
		}
	}
	return false
}

func isActualSectionStart(raw, lowerTrim string) bool {
	for _, prefix := range []string{"actual:", "got:", "received:", "but got", "diff:"} {
		if strings.HasPrefix(lowerTrim, prefix) {
			return true
		}
	}
	return raw != "" && raw[0] != ' ' && raw[0] != '\t' && goLogPrefixRE.MatchString(raw)
}

func hasUnquotedWord(s, target string) bool {
	inDouble, inBacktick := false, false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if ch == '\\' && inDouble && i+1 < len(s) {
			i++
			continue
		}
		if ch == '"' && !inBacktick {
			inDouble = !inDouble
			continue
		}
		if ch == '`' && !inDouble {
			inBacktick = !inBacktick
			continue
		}
		if !inDouble && !inBacktick && matchesWordAt(s, i, target) {
			return true
		}
	}
	return false
}

type quoteState struct {
	inDouble   bool
	inBacktick bool
}

func (q *quoteState) step(line string, i int) (endIdx int, quoted bool) {
	ch := line[i]
	if ch == '\\' && q.inDouble && i+1 < len(line) {
		return i + 1, true
	}
	if ch == '"' && !q.inBacktick {
		q.inDouble = !q.inDouble
		return i, true
	}
	if ch == '`' && !q.inDouble {
		q.inBacktick = !q.inBacktick
		return i, true
	}
	return i, q.inDouble || q.inBacktick
}

func stripInlineWantClause(line string) string {
	var b strings.Builder
	b.Grow(len(line))
	lower := strings.ToLower(line)
	var q quoteState
	inWant := false
	for i := 0; i < len(line); i++ {
		next, quoted := q.step(line, i)
		if !inWant {
			if !quoted && (matchesWordAt(lower, i, "want") || matchesWordAt(lower, i, "expected")) {
				inWant = true
				continue
			}
			b.WriteString(line[i : next+1])
			i = next
			continue
		}
		if !quoted && line[i] == ';' {
			inWant = false
			b.WriteByte(';')
		}
		i = next
	}
	return b.String()
}

func matchesWordAt(s string, idx int, word string) bool {
	end := idx + len(word)
	if end > len(s) || s[idx:end] != word {
		return false
	}
	if idx > 0 && isIdentChar(s[idx-1]) {
		return false
	}
	if end < len(s) && isIdentChar(s[end]) {
		return false
	}
	return true
}

func isIdentChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

// FormatReplyVerificationBlock renders a <= 16 KiB UTF-8-safe <cr_empirical_test_run> block.
func FormatReplyVerificationBlock(out *reviewer.ReplyVerificationOutcome) string {
	if out == nil || len(out.Layers) == 0 {
		return ""
	}
	var b strings.Builder
	_, _ = fmt.Fprintf(&b, "<cr_empirical_test_run status=%q hard_failure=\"%t\" env_unavailable=\"%t\">\n",
		out.Status, out.HardFailure, out.EnvUnavailable)
	var ordered []int
	ordered = make([]int, 0, len(out.Layers))
	for i := range out.Layers {
		if out.Layers[i].ExitCode != 0 {
			ordered = append(ordered, i)
		}
	}
	for i := range out.Layers {
		if out.Layers[i].ExitCode == 0 {
			ordered = append(ordered, i)
		}
	}
	for _, idx := range ordered {
		l := &out.Layers[idx]
		_, _ = fmt.Fprintf(&b, "[layer=%s exit=%d env_unavailable=%t duration_ms=%d] $ %s\n%s",
			l.Layer, l.ExitCode, l.EnvUnavailable, l.Duration.Milliseconds(), l.Command, strings.TrimSpace(l.Output))
		b.WriteByte('\n')
	}
	b.WriteString("</cr_empirical_test_run>\n")
	if b.Len() <= maxReplyReportBytes {
		return b.String()
	}
	const closeSuffix = "\n... (truncated)\n</cr_empirical_test_run>\n"
	return truncateUTF8Verify(b.String(), maxReplyReportBytes-len(closeSuffix)) + closeSuffix
}

func truncateUTF8Verify(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func truncateUTF8Suffix(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	start := len(s) - maxBytes
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}

func fileExists(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info != nil && !info.IsDir()
}

func dirExists(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info != nil && info.IsDir()
}
