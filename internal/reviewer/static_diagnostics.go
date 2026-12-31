package reviewer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/hryang/code-review/internal/diffpack"
	"github.com/hryang/code-review/internal/procgroup"
	"github.com/hryang/code-review/internal/statefs"
)

const (
	// StaticDiagnosticsTimeout bounds the optional zero-token local static
	// diagnostics prelude. Missing tools and timeouts degrade silently.
	StaticDiagnosticsTimeout = 15 * time.Second
	StaticDiagnosticsMaxEff  = 4 * 1024
	envOff                   = "off"
)

var staticDiagnosticLineRE = regexp.MustCompile(`^([^\s:][^:]*\.go):(\d+)(?::(\d+))?:\s*(.+)$`)

// StaticDiagnostics is the bounded, read-only local static-check prelude
// injected into the merged primary Round 1 Lead Reviewer prompt.
type StaticDiagnostics struct {
	Block  string
	Digest string
}

// CollectStaticDiagnostics probes a Go repository with `go vet`, redirecting
// temp/cache environment variables to a disposable directory so the reviewed
// repository is never written, filters warnings to changed files only, and
// returns a <= 4 KiB effective block. Missing go/go.mod or a timeout returns
// the zero value silently.
//
//nolint:gocognit,gocyclo // setup, bounded execution, and filtering kept in one seam
func CollectStaticDiagnostics(ctx context.Context, repoRoot string, changedFiles []string) StaticDiagnostics {
	cleanRoot := filepath.Clean(strings.TrimSpace(repoRoot))
	if cleanRoot == "" || cleanRoot == "." && strings.TrimSpace(repoRoot) == "" {
		return StaticDiagnostics{}
	}
	info, err := os.Stat(filepath.Join(cleanRoot, "go.mod"))
	if err != nil || info.IsDir() {
		return StaticDiagnostics{}
	}
	changed := make(map[string]bool, len(changedFiles))
	pkgDirs := make(map[string]bool)
	for _, raw := range changedFiles {
		norm := normalizeRepoPath(raw)
		if norm == "" || !strings.HasSuffix(strings.ToLower(norm), ".go") {
			continue
		}
		changed[norm] = true
		dir := path.Dir(norm)
		if dir == "." {
			pkgDirs["."] = true
		} else {
			pkgDirs["./"+dir] = true
		}
	}
	if len(changed) == 0 || len(pkgDirs) == 0 {
		return StaticDiagnostics{}
	}
	args := make([]string, 0, 1+len(pkgDirs))
	args = append(args, "vet")
	args = append(args, sortedStringSet(pkgDirs)...)

	tmpRoot, err := statefs.TempDir("cr-static-diag-*")
	if err != nil {
		return StaticDiagnostics{}
	}
	defer func() { _ = statefs.RemoveTempDir(tmpRoot) }()

	vetCtx, cancel := context.WithTimeout(ctx, StaticDiagnosticsTimeout)
	defer cancel()
	cmd := exec.CommandContext(vetCtx, "go", args...)
	cmd.Dir = cleanRoot
	cmd.Env = staticDiagnosticsEnv(tmpRoot)
	procgroup.Configure(cmd, 500*time.Millisecond)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	runErr := cmd.Run()
	if vetCtx.Err() != nil || errors.Is(runErr, exec.ErrNotFound) {
		return StaticDiagnostics{}
	}
	if out.Len() == 0 {
		return StaticDiagnostics{}
	}

	seen := make(map[string]bool)
	var lines []string
	for rawLine := range strings.SplitSeq(out.String(), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		m := staticDiagnosticLineRE.FindStringSubmatch(line)
		if len(m) < 5 {
			continue
		}
		warnPath := filepath.ToSlash(strings.TrimPrefix(m[1], "./"))
		if filepath.IsAbs(warnPath) {
			if rel, relErr := filepath.Rel(cleanRoot, warnPath); relErr == nil {
				warnPath = filepath.ToSlash(rel)
			}
		}
		if !changed[warnPath] || seen[line] {
			continue
		}
		seen[line] = true
		lines = append(lines, line)
	}
	if len(lines) == 0 {
		return StaticDiagnostics{}
	}
	slices.Sort(lines)
	block := renderStaticDiagnosticsBlock(lines)
	if block == "" {
		return StaticDiagnostics{}
	}
	sum := sha256.Sum256([]byte(block))
	return StaticDiagnostics{Block: block, Digest: hex.EncodeToString(sum[:])}
}

func renderStaticDiagnosticsBlock(lines []string) string {
	const openTag = "<cr_static_diagnostics tool=\"go vet\">\n"
	const closeTag = "</cr_static_diagnostics>\n"
	selected := make([]string, 0, len(lines))
	for _, line := range lines {
		trial := append(slices.Clone(selected), line)
		body := openTag + strings.Join(trial, "\n") + "\n" + closeTag
		if diffpack.EffectivePromptBytes(body) <= StaticDiagnosticsMaxEff {
			selected = trial
			continue
		}
		if len(selected) == 0 {
			remaining := StaticDiagnosticsMaxEff - diffpack.EffectivePromptBytes(openTag+closeTag+"\n")
			cut, _ := diffpack.CutDualCapLineAndUTF8Safe(line, max(1, remaining), 4*StaticDiagnosticsMaxEff)
			if strings.TrimSpace(cut) != "" {
				selected = append(selected, strings.TrimSpace(cut))
			}
		}
		break
	}
	if len(selected) == 0 {
		return ""
	}
	return openTag + strings.Join(selected, "\n") + "\n" + closeTag
}

func staticDiagnosticsEnv(tmpRoot string) []string {
	gocache := strings.TrimSpace(os.Getenv("GOCACHE"))
	if gocache == "" {
		if userCache, err := os.UserCacheDir(); err == nil && strings.TrimSpace(userCache) != "" {
			gocache = filepath.Join(userCache, "cr-static-diagnostics-gocache")
		} else {
			gocache = tmpRoot
		}
	}
	overrides := map[string]string{
		"TMPDIR":      tmpRoot,
		"TEMP":        tmpRoot,
		"TMP":         tmpRoot,
		"GOCACHE":     gocache,
		"GOTMPDIR":    tmpRoot,
		"GOFLAGS":     "-mod=readonly",
		"GOWORK":      envOff,
		"GOPROXY":     envOff,
		"GOSUMDB":     envOff,
		"GOTELEMETRY": envOff,
	}
	env := make([]string, 0, len(os.Environ())+len(overrides))
	for _, kv := range os.Environ() {
		key, _, _ := strings.Cut(kv, "=")
		if _, replaced := overrides[key]; replaced {
			continue
		}
		env = append(env, kv)
	}
	keys := make([]string, 0, len(overrides))
	for k := range overrides {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		env = append(env, fmt.Sprintf("%s=%s", k, overrides[k]))
	}
	return env
}

func sortedStringSet(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
