package bench

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/reviewer"
	"github.com/hryang/code-review/internal/runner"
	"github.com/hryang/code-review/internal/statefs"
	"github.com/hryang/code-review/internal/verify"
)

// SandboxLauncher wraps a binary invocation with a host kernel sandbox.
type SandboxLauncher func(profile, binary string, args []string) (string, []string, error)

// RuntimeDeps carries test-only CLI dependency overrides.
type RuntimeDeps struct {
	Orchestrator       protocol.ReviewOrchestrator
	VerificationRunner reviewer.VerificationExecutor
	Runner             protocol.Runner
	RunnerFactory      func(name string) (protocol.Runner, error)
	SandboxProbe       any
	SandboxLauncher    SandboxLauncher
	ProxyUpstreamDial  func(network, addr string) (net.Conn, error)
}

type egressProxy struct {
	listener  net.Listener
	allow     map[string]bool
	dial      func(network, addr string) (net.Conn, error)
	contacted map[string]bool
	mu        sync.Mutex
	blocked   atomic.Int64
	closed    atomic.Bool
}

var hardBlockedHostSuffixes = []string{"github.com", "githubusercontent.com", "google.com", "bing.com", "duckduckgo.com"}

func isHardBlockedHost(host string) bool {
	for _, suffix := range hardBlockedHostSuffixes {
		if host == suffix || strings.HasSuffix(host, "."+suffix) {
			return true
		}
	}
	return false
}

func normalizeHostPort(raw, defaultPort string) (string, error) {
	value := strings.TrimSpace(raw)
	if value == "" || strings.Contains(value, "@") || strings.ContainsAny(value, "/\\") {
		return "", fmt.Errorf("invalid proxy target %q", raw)
	}
	host, port, err := net.SplitHostPort(value)
	if err != nil {
		host = strings.Trim(value, "[]")
		port = defaultPort
	}
	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if host == "" || strings.Contains(host, ":") || net.ParseIP(host) != nil {
		return "", fmt.Errorf("invalid proxy host %q", raw)
	}
	if port == "" {
		port = defaultPort
	}
	if _, convErr := strconv.Atoi(port); convErr != nil {
		return "", fmt.Errorf("invalid proxy port %q", raw)
	}
	return host + ":" + port, nil
}

func startEgressProxy(ctx context.Context, allow map[string]bool, dialFn func(network, addr string) (net.Conn, error)) (*egressProxy, error) {
	lc := net.ListenConfig{}
	ln, err := lc.Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("listen egress proxy: %w", err)
	}
	if dialFn == nil {
		dialer := &net.Dialer{Timeout: 30 * time.Second}
		dialFn = func(network, addr string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, addr)
		}
	}
	proxy := &egressProxy{
		listener:  ln,
		allow:     allow,
		dial:      dialFn,
		contacted: map[string]bool{},
	}
	go proxy.serve()
	return proxy, nil
}

func (p *egressProxy) addr() string { return p.listener.Addr().String() }

func (p *egressProxy) close() {
	if p.closed.Swap(true) {
		return
	}
	_ = p.listener.Close()
}

func (p *egressProxy) serve() {
	for {
		conn, err := p.listener.Accept()
		if err != nil {
			return
		}
		go p.handle(conn)
	}
}

func (p *egressProxy) handle(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	reader := bufio.NewReader(conn)
	req, err := http.ReadRequest(reader)
	if err != nil {
		return
	}
	if req.Method == http.MethodConnect {
		p.handleConnect(conn, req)
		return
	}
	p.deny(conn)
}

func (p *egressProxy) handleConnect(conn net.Conn, req *http.Request) {
	target := strings.TrimSpace(req.RequestURI)
	if target == "" || target == req.Host {
		target = req.Host
	}
	normalized, err := normalizeHostPort(target, "443")
	if err != nil || !p.allowed(normalized) {
		p.deny(conn)
		return
	}
	upstream, dialErr := p.dial("tcp", normalized)
	if dialErr != nil {
		_, _ = io.WriteString(conn, "HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\n\r\n")
		return
	}
	p.recordContact(normalized)
	defer func() { _ = upstream.Close() }()
	if _, err := io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	done := make(chan struct{}, 2)
	go func() {
		_, _ = io.Copy(upstream, conn)
		done <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(conn, upstream)
		done <- struct{}{}
	}()
	<-done
}

func (p *egressProxy) allowed(normalized string) bool {
	host, _, _ := strings.Cut(normalized, ":")
	if isHardBlockedHost(host) {
		return false
	}
	return p.allow[normalized]
}

func (p *egressProxy) recordContact(normalized string) {
	p.mu.Lock()
	p.contacted[normalized] = true
	p.mu.Unlock()
}

func (p *egressProxy) deny(conn net.Conn) {
	p.blocked.Add(1)
	_, _ = io.WriteString(conn, "HTTP/1.1 403 Forbidden\r\nContent-Length: 0\r\n\r\n")
}

func (p *egressProxy) audit() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	hosts := make([]string, 0, len(p.contacted))
	for host := range p.contacted {
		hosts = append(hosts, host)
	}
	slices.Sort(hosts)
	return hosts
}

func (p *egressProxy) blockedCount() int64 { return p.blocked.Load() }

type hermeticRuntime struct {
	mode         string
	proxy        *egressProxy
	homeDir      string
	codexHome    string
	settingsPath string
	envBase      []string
	overrides    map[string]string
	wrapper      runner.ExecWrapper
	needsClaude  bool
	needsCodex   bool
	cleanupHome  func()
}

func collectEffectiveRunnerNames(cfg *config.Config, graderActive, judgeActive bool, graderRunner string) ([]string, error) {
	var names []string
	add := func(name string) {
		if trimmed := strings.TrimSpace(name); trimmed != "" {
			names = append(names, trimmed)
		}
	}
	add(cfg.LeadReviewer.Runner)
	add(cfg.Models.Heavy.Runner)
	add(cfg.Models.Light.Runner)
	for i := range cfg.Models.Plus {
		add(cfg.Models.Plus[i].Runner)
	}
	if graderActive || judgeActive {
		add(graderRunner)
	}
	if len(names) == 0 {
		return nil, errors.New("no effective runner configured")
	}
	slices.Sort(names)
	return slices.Compact(names), nil
}

//nolint:gocognit,gocyclo // hermetic preflight is a linear validation sequence
func newHermeticRuntime(
	ctx context.Context,
	cfg *config.Config,
	graderActive, judgeActive bool,
	graderRunner string,
	deps *RuntimeDeps,
	crHome string,
	homeDir string,
) (*hermeticRuntime, error) {
	names, err := collectEffectiveRunnerNames(cfg, graderActive, judgeActive, graderRunner)
	if err != nil {
		return nil, err
	}
	h := &hermeticRuntime{overrides: map[string]string{}}
	for _, rawName := range names {
		name := config.CanonicalRunnerName(rawName)
		switch name {
		case runner.RunnerNameClaude:
			h.needsClaude = true
		case runner.DefaultCodexBinary:
			h.needsCodex = true
		default:
			return nil, fmt.Errorf("runner %q cannot be proven free of server-side search/tools under --hermetic; use claude, codex, or --hermetic=false", rawName)
		}
	}
	probe := verify.RunSandboxProbe(probeRaw(deps))
	if !probe.Available || strings.TrimSpace(probe.Reason) != "" {
		reason := strings.TrimSpace(probe.Reason)
		if reason == "" {
			reason = "host kernel sandbox unavailable"
		}
		return nil, fmt.Errorf("--hermetic requires a host kernel sandbox (macOS Seatbelt): %s", reason)
	}
	switch probe.Mechanism {
	case seatbeltMechanism:
		h.mode = seatbeltMechanism
	case "injected":
		h.mode = "injected"
	default:
		return nil, fmt.Errorf("--hermetic does not support sandbox mechanism %q in v0.1 (macOS Seatbelt only; use --hermetic=false)", probe.Mechanism)
	}
	isoHome, err := statefs.NewTempDir("cr-bench-home-*")
	if err != nil {
		return nil, fmt.Errorf("create isolated home: %w", err)
	}
	h.homeDir = isoHome
	h.cleanupHome = func() { _ = statefs.RemoveTempDir(isoHome) }
	cleanupOnErr := true
	defer func() {
		if cleanupOnErr {
			h.cleanupHome()
		}
	}()
	hostHome := strings.TrimSpace(homeDir)
	if hostHome == "" {
		if resolved, homeErr := os.UserHomeDir(); homeErr == nil {
			hostHome = resolved
		}
	}
	apiKey, apiKeyErr := resolveClaudeHermeticKey(cfg, hostHome, isoHome, h)
	if h.needsClaude && apiKeyErr != nil {
		return nil, apiKeyErr
	}
	if h.needsCodex {
		if err := h.prepareCodexHome(hostHome); err != nil {
			return nil, err
		}
	}
	if h.needsClaude && apiKey != "" {
		h.overrides["ANTHROPIC_API_KEY"] = apiKey
	}
	if h.needsClaude {
		if baseURL := strings.TrimSpace(cfg.Runners.Claude.Env["ANTHROPIC_BASE_URL"]); baseURL != "" {
			h.overrides["ANTHROPIC_BASE_URL"] = baseURL
		}
	}
	if h.needsCodex {
		h.overrides["CODEX_HOME"] = h.codexHome
	}
	allow, allowErr := deriveEgressAllowlist(cfg, h.needsClaude, h.needsCodex)
	if allowErr != nil {
		return nil, allowErr
	}
	proxy, proxyErr := startEgressProxy(ctx, allow, proxyDialer(deps))
	if proxyErr != nil {
		return nil, proxyErr
	}
	h.proxy = proxy
	proxyURL := "http://" + proxy.addr()
	for _, key := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy"} {
		h.overrides[key] = proxyURL
	}
	h.overrides["NO_PROXY"] = ""
	h.overrides["no_proxy"] = ""
	h.envBase = buildHermeticBaseEnv(isoHome)
	if h.mode == "seatbelt" {
		h.wrapper = h.buildSeatbeltWrapper(hostHome, crHome, launcherFromDeps(deps))
	}
	cleanupOnErr = false
	return h, nil
}

func buildHermeticBaseEnv(isoHome string) []string {
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + isoHome,
		"TMPDIR=" + os.TempDir(),
		"LANG=C",
		"TERM=" + os.Getenv("TERM"),
		"CI=1",
	}
	for _, key := range []string{
		"USER", "LC_ALL", "SSL_CERT_FILE", "SSL_CERT_DIR", "NODE_EXTRA_CA_CERTS", "REQUESTS_CA_BUNDLE",
	} {
		if value, ok := os.LookupEnv(key); ok && value != "" {
			env = append(env, key+"="+value)
		}
	}
	return env
}

func resolveClaudeHermeticKey(cfg *config.Config, hostHome, isoHome string, h *hermeticRuntime) (string, error) {
	if envName := strings.TrimSpace(cfg.Runners.Claude.APIKeyEnv); envName != "" {
		if value := strings.TrimSpace(os.Getenv(envName)); value != "" {
			return value, nil
		}
		return "", fmt.Errorf("runners.claude.api_key_env %q is unset or empty under --hermetic", envName)
	}
	if value := strings.TrimSpace(os.Getenv("ANTHROPIC_API_KEY")); value != "" {
		return value, nil
	}
	settingsPath := strings.TrimSpace(cfg.Runners.Claude.Settings)
	if settingsPath == "" {
		settingsPath = filepath.Join(hostHome, ".claude", "settings.json")
	} else if trimmed, ok := strings.CutPrefix(settingsPath, "~/"); ok {
		settingsPath = filepath.Join(hostHome, trimmed)
	}
	data, err := os.ReadFile(filepath.Clean(settingsPath))
	if err != nil {
		return "", errors.New("--hermetic claude requires ANTHROPIC_API_KEY, runners.claude.api_key_env, or apiKeyHelper settings; set --hermetic=false to use OAuth subscription auth")
	}
	var parsed struct {
		APIKeyHelper string `json:"apiKeyHelper"` //nolint:tagliatelle // Claude settings JSON uses camelCase
	}
	if jsonErr := json.Unmarshal(data, &parsed); jsonErr != nil || strings.TrimSpace(parsed.APIKeyHelper) == "" {
		return "", errors.New("--hermetic claude requires ANTHROPIC_API_KEY, runners.claude.api_key_env, or apiKeyHelper settings; set --hermetic=false to use OAuth subscription auth")
	}
	if mkErr := statefs.MkdirAllPath(isoHome, 0o700); mkErr != nil {
		return "", mkErr
	}
	settingsMap := map[string]any{}
	if unmarshalErr := json.Unmarshal(data, &settingsMap); unmarshalErr != nil {
		return "", unmarshalErr
	}
	if err := stageAPIKeyHelper(parsed.APIKeyHelper, hostHome, isoHome, settingsMap); err != nil {
		return "", err
	}
	stagedData, marshalErr := json.Marshal(settingsMap)
	if marshalErr != nil {
		return "", marshalErr
	}
	staged := filepath.Join(isoHome, "claude-settings.json")
	if writeErr := statefs.WriteFileAtomicPath(staged, stagedData, 0o600); writeErr != nil {
		return "", writeErr
	}
	h.settingsPath = staged
	return "", nil
}

func (h *hermeticRuntime) prepareCodexHome(hostHome string) error {
	source := filepath.Join(hostHome, ".codex", "auth.json")
	data, err := os.ReadFile(filepath.Clean(source))
	if err != nil {
		return fmt.Errorf("--hermetic codex requires %s (run codex login) or use --hermetic=false", source)
	}
	codexHome := filepath.Join(h.homeDir, "codex")
	if mkErr := statefs.MkdirAllPath(codexHome, 0o700); mkErr != nil {
		return mkErr
	}
	if writeErr := statefs.WriteFileAtomicPath(filepath.Join(codexHome, "auth.json"), data, 0o600); writeErr != nil {
		return writeErr
	}
	h.codexHome = codexHome
	return nil
}

func deriveEgressAllowlist(cfg *config.Config, needsClaude, needsCodex bool) (map[string]bool, error) {
	allow := map[string]bool{}
	if needsClaude {
		allow["api.anthropic.com:443"] = true
	}
	if needsCodex {
		allow["api.openai.com:443"] = true
		allow["chatgpt.com:443"] = true
		allow["auth.openai.com:443"] = true
	}
	if rawBase := strings.TrimSpace(cfg.Runners.Claude.Env["ANTHROPIC_BASE_URL"]); rawBase != "" {
		parsed, err := url.Parse(rawBase)
		if err != nil || parsed.Scheme != "https" || parsed.Host == "" {
			return nil, fmt.Errorf("invalid hermetic ANTHROPIC_BASE_URL %q: only https endpoints are supported", rawBase)
		}
		normalized, normErr := normalizeHostPort(parsed.Host, "443")
		if normErr != nil {
			return nil, fmt.Errorf("invalid hermetic ANTHROPIC_BASE_URL %q: %w", rawBase, normErr)
		}
		allow[normalized] = true
	}
	return allow, nil
}

func (h *hermeticRuntime) buildSeatbeltWrapper(hostHome, crHome string, launcher SandboxLauncher) runner.ExecWrapper {
	baseProfile := h.seatbeltProfile(hostHome, crHome)
	if launcher == nil {
		launcher = func(profileText, binary string, args []string) (string, []string, error) {
			wrapped := append([]string{"-p", profileText, "--", binary}, args...)
			return "/usr/bin/sandbox-exec", wrapped, nil
		}
	}
	return func(binary string, args []string) (string, []string) {
		profile := baseProfile
		if resolved, pathErr := exec.LookPath(binary); pathErr == nil {
			if realPath, evalErr := filepath.EvalSymlinks(resolved); evalErr == nil {
				dir := filepath.Dir(realPath)
				profile += fmt.Sprintf("(allow file-read* (subpath %q))\n", dir)
				profile += fmt.Sprintf("(allow file-read* (subpath %q))\n", filepath.Dir(dir))
				binary = realPath
			} else {
				binary = resolved
			}
		}
		wrappedBin, wrappedArgs, err := launcher(profile, binary, args)
		if err != nil {
			return "/usr/bin/false", nil
		}
		return wrappedBin, wrappedArgs
	}
}

func (h *hermeticRuntime) seatbeltProfile(hostHome, crHome string) string {
	port := "0"
	if _, portPart, err := net.SplitHostPort(h.proxy.addr()); err == nil {
		port = portPart
	}
	var b strings.Builder
	b.WriteString("(version 1)\n(deny default)\n")
	b.WriteString("(allow process*)\n(allow signal)\n(allow sysctl-read)\n(allow mach-lookup)\n")
	b.WriteString("(deny network*)\n")
	fmt.Fprintf(&b, "(allow network-outbound (remote ip %q))\n", "localhost:"+port)
	fmt.Fprintf(&b, "; proxy 127.0.0.1:%s\n", port)
	roots := []string{
		"/usr", "/bin", "/sbin", "/System", "/Library", "/private/var", "/private/tmp", "/tmp", "/dev",
		"/private/etc", "/opt", "/opt/homebrew", "/usr/local", os.TempDir(),
		h.homeDir, h.codexHome, filepath.Join(crHome, "bench", "snapshots"),
	}
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if strings.TrimSpace(dir) == "" {
			continue
		}
		canonical := canonicalSeatbeltPath(dir)
		roots = append(roots, canonical)
		if parent := filepath.Dir(canonical); parent != "/" && parent != "." && parent != canonical {
			roots = append(roots, parent)
		}
	}
	for _, rooted := range roots {
		if rooted == "" {
			continue
		}
		fmt.Fprintf(&b, "(allow file-read* (subpath %q))\n", canonicalSeatbeltPath(rooted))
	}
	b.WriteString("(deny file-write*)\n")
	for _, writable := range []string{h.homeDir, h.codexHome, os.TempDir(), "/private/tmp", "/tmp", "/dev/null"} {
		if writable != "" {
			canonical := canonicalSeatbeltPath(writable)
			fmt.Fprintf(&b, "(allow file-write* (literal %q))\n", canonical)
			fmt.Fprintf(&b, "(allow file-write* (subpath %q))\n", canonical)
		}
	}
	if hostHome != "" {
		for _, sensitive := range []string{".ssh", ".aws", ".config/gh", ".claude.json", ".codex"} {
			fmt.Fprintf(&b, "(deny file-read* (subpath %q))\n", filepath.Join(hostHome, sensitive))
		}
	}
	return b.String()
}

func (h *hermeticRuntime) runnerHermetic(runnerName string) *runner.HermeticOptions {
	overrides := make(map[string]string, len(h.overrides))
	for key, value := range h.overrides {
		switch key {
		case "ANTHROPIC_API_KEY", "ANTHROPIC_BASE_URL":
			if runnerName != runner.RunnerNameClaude {
				continue
			}
		case "CODEX_HOME":
			if runnerName != runner.DefaultCodexBinary {
				continue
			}
		}
		overrides[key] = value
	}
	overrides["HOME"] = h.homeDir
	return &runner.HermeticOptions{Env: slices.Clone(h.envBase), EnvOverrides: overrides, Wrapper: h.wrapper}
}

func (h *hermeticRuntime) audit() Audit {
	audit := Audit{ContactedHosts: []string{}, BlockedEgressScope: scopeProxyObserved}
	if h.proxy != nil {
		audit.ContactedHosts = h.proxy.audit()
		audit.BlockedEgressAttempts = h.proxy.blockedCount()
	}
	return audit
}

func (h *hermeticRuntime) close() {
	if h.proxy != nil {
		h.proxy.close()
	}
	if h.cleanupHome != nil {
		h.cleanupHome()
	}
}

func newBenchRunnerFactory(cfg *config.Config, h *hermeticRuntime, deps *RuntimeDeps) func(name string) (protocol.Runner, error) {
	var mu sync.Mutex
	cache := map[string]protocol.Runner{}
	return func(name string) (protocol.Runner, error) {
		canonical := config.CanonicalRunnerName(name)
		if h != nil {
			switch canonical {
			case runner.RunnerNameClaude, runner.DefaultCodexBinary:
			default:
				return nil, fmt.Errorf("hermetic runner factory rejected runner %q", name)
			}
		}
		if deps != nil && deps.Runner != nil {
			return deps.Runner, nil
		}
		if deps != nil && deps.RunnerFactory != nil {
			return deps.RunnerFactory(name)
		}
		mu.Lock()
		defer mu.Unlock()
		if existing, ok := cache[canonical]; ok {
			return existing, nil
		}
		var created protocol.Runner
		switch canonical {
		case runner.RunnerNameClaude:
			opts := cfg.Runners.Claude.ClaudeOptions()
			if h != nil {
				opts.Bare = true
				opts.Settings = h.settingsPath
				opts.Hermetic = h.runnerHermetic(canonical)
			}
			created = runner.NewClaudeRunnerWithOptions("", opts)
		case runner.DefaultCodexBinary:
			if h != nil {
				created = runner.NewCodexRunnerWithOptions("", h.runnerHermetic(canonical))
			} else {
				created = runner.NewCodexRunner("")
			}
		default:
			existing, err := runner.NewByName(name)
			if err != nil {
				return nil, err
			}
			created = existing
		}
		cache[canonical] = created
		return created, nil
	}
}

func probeRaw(deps *RuntimeDeps) any {
	if deps == nil {
		return nil
	}
	return deps.SandboxProbe
}

func proxyDialer(deps *RuntimeDeps) func(network, addr string) (net.Conn, error) {
	if deps == nil {
		return nil
	}
	return deps.ProxyUpstreamDial
}

func launcherFromDeps(deps *RuntimeDeps) SandboxLauncher {
	if deps == nil {
		return nil
	}
	return deps.SandboxLauncher
}

func stageAPIKeyHelper(helperCmd, hostHome, isoHome string, settingsMap map[string]any) error {
	helperFields := strings.Fields(strings.TrimSpace(helperCmd))
	if len(helperFields) == 0 {
		return nil
	}
	helperPath := strings.Trim(helperFields[0], `"'`)
	if trimmed, ok := strings.CutPrefix(helperPath, "~/"); ok {
		helperPath = filepath.Join(hostHome, trimmed)
	}
	helperBytes, readErr := os.ReadFile(filepath.Clean(helperPath))
	if readErr != nil {
		return nil //nolint:nilerr // helper command may reference a non-file executable already on PATH
	}
	stagedHelper := filepath.Join(isoHome, "api-key-helper.sh")
	if writeErr := statefs.WriteFileAtomicPath(stagedHelper, helperBytes, 0o700); writeErr != nil {
		return writeErr
	}
	rewritten := make([]string, 0, len(helperFields))
	rewritten = append(rewritten, stagedHelper)
	rewritten = append(rewritten, helperFields[1:]...)
	settingsMap["apiKeyHelper"] = strings.Join(rewritten, " ")
	return nil
}

func canonicalSeatbeltPath(path string) string {
	clean := filepath.Clean(path)
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		return resolved
	}
	// Resolve the longest existing ancestor when the leaf does not exist yet.
	parent := clean
	for parent != "" && parent != filepath.Dir(parent) {
		parent = filepath.Dir(parent)
		if resolved, err := filepath.EvalSymlinks(parent); err == nil {
			rel, relErr := filepath.Rel(parent, clean)
			if relErr == nil {
				return filepath.Join(resolved, rel)
			}
		}
	}
	return clean
}
