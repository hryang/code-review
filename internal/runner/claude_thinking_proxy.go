package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/hryang/code-review/internal/protocol"
)

const (
	thinkingProxyReadHeaderTimeout = 30 * time.Second
	thinkingProxyShutdownTimeout   = 5 * time.Second
	defaultClaudeSettingsRel       = ".claude/settings.json"
)

type thinkingProxyConfig struct {
	upstreamURL        *url.URL
	settingsHasBaseURL bool
	settingsPath       string
}

func (r *ClaudeRunner) startThinkingProxy(ctx context.Context, req *protocol.RunRequest) (proxyURL string, settingsHasBaseURL bool, settingsSource string, cleanup func()) {
	noop := func() {}
	if r.Options.Hermetic != nil {
		return "", false, "", noop
	}
	if !shouldStartThinkingProxy(req) {
		return "", false, "", noop
	}
	cfg := resolveThinkingProxyConfig(&r.Options)
	if cfg.upstreamURL == nil {
		return "", false, "", noop
	}

	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		// Fail open in outer no-network sandboxes that forbid loopback bind.
		return "", false, "", noop
	}
	srv := &http.Server{
		Handler:           newThinkingProxyHandler(cfg.upstreamURL, req.Effort, http.DefaultTransport),
		ReadHeaderTimeout: thinkingProxyReadHeaderTimeout,
	}
	go func() {
		_ = srv.Serve(ln)
	}()
	cleanup = func() {
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), thinkingProxyShutdownTimeout)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}
	return "http://" + ln.Addr().String(), cfg.settingsHasBaseURL, cfg.settingsPath, cleanup
}

func shouldStartThinkingProxy(req *protocol.RunRequest) bool {
	if req == nil {
		return false
	}
	if req.Effort != protocol.ReasoningEffortNone && req.Effort != protocol.ReasoningEffortMedium {
		return false
	}
	lowerModel := strings.ToLower(strings.TrimSpace(req.Model))
	if strings.HasPrefix(lowerModel, "claude-") || lowerModel == "sonnet" || lowerModel == "opus" || lowerModel == "haiku" {
		return false
	}
	if req.Effort == protocol.ReasoningEffortNone && strings.Contains(lowerModel, "reasoner") {
		return false
	}
	return true
}

func resolveThinkingProxyConfig(opts *ClaudeOptions) thinkingProxyConfig {
	var cfg thinkingProxyConfig
	settingsPath := resolveEffectiveClaudeSettingsPath(opts)
	settingsBaseURL := readSettingsAnthropicBaseURL(settingsPath)
	if settingsBaseURL != "" {
		cfg.settingsHasBaseURL = true
		cfg.settingsPath = settingsPath
	}

	var rawUpstream string
	if opts != nil {
		rawUpstream = strings.TrimSpace(opts.Env["ANTHROPIC_BASE_URL"])
	}
	if rawUpstream == "" {
		rawUpstream = strings.TrimSpace(os.Getenv("ANTHROPIC_BASE_URL"))
	}
	if rawUpstream == "" {
		rawUpstream = settingsBaseURL
	}
	if rawUpstream == "" {
		return cfg
	}
	parsed, err := url.Parse(rawUpstream)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return cfg
	}
	cfg.upstreamURL = parsed
	return cfg
}

func resolveEffectiveClaudeSettingsPath(opts *ClaudeOptions) string {
	if opts != nil {
		if configured := strings.TrimSpace(opts.Settings); configured != "" {
			return expandUserPath(configured)
		}
		if opts.Bare {
			return ""
		}
	}
	if os.Getenv("GO_WANT_HELPER_PROCESS") != "" {
		return ""
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return ""
	}
	return filepath.Join(home, filepath.FromSlash(defaultClaudeSettingsRel))
}

func readSettingsAnthropicBaseURL(settingsPath string) string {
	if strings.TrimSpace(settingsPath) == "" {
		return ""
	}
	data, err := os.ReadFile(settingsPath)
	if err != nil {
		return ""
	}
	var parsed struct {
		Env map[string]string `json:"env"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil {
		return ""
	}
	return strings.TrimSpace(parsed.Env["ANTHROPIC_BASE_URL"])
}

func joinProxyURLPath(basePath, reqPath string) string {
	cleanBase := strings.TrimRight(basePath, "/")
	if cleanBase == "" || cleanBase == "/" {
		if reqPath == "" {
			return "/"
		}
		return reqPath
	}
	if reqPath == cleanBase || strings.HasPrefix(reqPath, cleanBase+"/") {
		return reqPath
	}
	if reqPath == "" {
		return cleanBase
	}
	if strings.HasPrefix(reqPath, "/") {
		return cleanBase + reqPath
	}
	return cleanBase + "/" + reqPath
}

func isMessagesPOST(req *http.Request) bool {
	if req == nil || req.Method != http.MethodPost {
		return false
	}
	return strings.HasSuffix(strings.TrimRight(req.URL.Path, "/"), "/messages")
}

func injectThinkingEffortBody(orig []byte, effort protocol.ReasoningEffort) (modified []byte, alreadyConfigured, ok bool) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(orig, &obj); err != nil || obj == nil {
		return nil, false, false
	}
	switch effort {
	case protocol.ReasoningEffortNone:
		alreadyConfigured = applyThinkingNone(obj)
	case protocol.ReasoningEffortMedium:
		alreadyConfigured = applyThinkingMedium(obj)
	default:
		return nil, false, false
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return nil, alreadyConfigured, false
	}
	return out, alreadyConfigured, true
}

func readThinkingType(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var thinking struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(raw, &thinking) != nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(thinking.Type))
}

func applyThinkingNone(obj map[string]json.RawMessage) bool {
	alreadyDisabled := readThinkingType(obj["thinking"]) == valueDisabled
	obj["thinking"] = json.RawMessage(`{"type":"disabled"}`)
	stripOutputConfigEffort(obj)
	return alreadyDisabled
}

func stripOutputConfigEffort(obj map[string]json.RawMessage) {
	rawCfg, exists := obj["output_config"]
	if !exists {
		return
	}
	var outCfg map[string]json.RawMessage
	if err := json.Unmarshal(rawCfg, &outCfg); err != nil || outCfg == nil {
		delete(obj, "output_config")
		return
	}
	delete(outCfg, "effort")
	if len(outCfg) == 0 {
		delete(obj, "output_config")
		return
	}
	if encoded, err := json.Marshal(outCfg); err == nil {
		obj["output_config"] = encoded
	}
}

func applyThinkingMedium(obj map[string]json.RawMessage) bool {
	thinkingEnabled := readThinkingType(obj["thinking"]) == valueEnabled
	obj["thinking"] = json.RawMessage(`{"type":"enabled"}`)
	effortMedium := setOutputConfigEffort(obj, string(protocol.ReasoningEffortMedium))
	return thinkingEnabled && effortMedium
}

func setOutputConfigEffort(obj map[string]json.RawMessage, effort string) bool {
	var outCfg map[string]json.RawMessage
	if rawCfg, exists := obj["output_config"]; exists {
		_ = json.Unmarshal(rawCfg, &outCfg)
	}
	if outCfg == nil {
		outCfg = make(map[string]json.RawMessage, 1)
	}
	alreadySet := false
	if rawEffort, exists := outCfg["effort"]; exists {
		var current string
		if json.Unmarshal(rawEffort, &current) == nil && strings.EqualFold(strings.TrimSpace(current), effort) {
			alreadySet = true
		}
	}
	if encodedEffort, err := json.Marshal(effort); err == nil {
		outCfg["effort"] = encodedEffort
	}
	if encodedCfg, err := json.Marshal(outCfg); err == nil {
		obj["output_config"] = encodedCfg
	}
	return alreadySet
}

func isThinkingOrEffortBadRequest(errBody []byte) bool {
	lower := strings.ToLower(string(errBody))
	return strings.Contains(lower, "thinking") ||
		strings.Contains(lower, "output_config") ||
		strings.Contains(lower, "effort")
}

func newThinkingProxyHandler(target *url.URL, effort protocol.ReasoningEffort, transport http.RoundTripper) http.Handler {
	if transport == nil {
		transport = http.DefaultTransport
	}
	rp := &httputil.ReverseProxy{
		Transport:     transport,
		FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			rewriteProxyURL(pr.Out, target, pr.In.URL)
		},
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isMessagesPOST(r) || r.Body == nil {
			rp.ServeHTTP(w, r)
			return
		}
		handleThinkingMessagesPOST(w, r, target, effort, transport, rp)
	})
}

func handleThinkingMessagesPOST(w http.ResponseWriter, r *http.Request, target *url.URL, effort protocol.ReasoningEffort, transport http.RoundTripper, rp *httputil.ReverseProxy) {
	origBody, err := io.ReadAll(r.Body)
	_ = r.Body.Close()
	if err != nil {
		http.Error(w, "read request body failed", http.StatusBadRequest)
		return
	}
	modBody, alreadyConfigured, ok := injectThinkingEffortBody(origBody, effort)
	if !ok {
		r.Body = io.NopCloser(bytes.NewReader(origBody))
		r.ContentLength = int64(len(origBody))
		r.Header.Set("Content-Length", strconv.Itoa(len(origBody)))
		rp.ServeHTTP(w, r)
		return
	}

	outReq := buildClonedProxyRequest(r, target, modBody)
	resp, rtErr := transport.RoundTrip(outReq)
	if rtErr != nil {
		http.Error(w, rtErr.Error(), http.StatusBadGateway)
		return
	}
	defer func() { _ = resp.Body.Close() }()

	if !alreadyConfigured && resp.StatusCode == http.StatusBadRequest {
		errBody, _ := io.ReadAll(resp.Body)
		if isThinkingOrEffortBadRequest(errBody) {
			retryReq := buildClonedProxyRequest(r, target, origBody)
			retryResp, retryErr := transport.RoundTrip(retryReq)
			if retryErr != nil {
				http.Error(w, retryErr.Error(), http.StatusBadGateway)
				return
			}
			defer func() { _ = retryResp.Body.Close() }()
			copyStreamingResponse(w, retryResp)
			return
		}
		copyHeader(w.Header(), resp.Header)
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(errBody)
		return
	}

	copyStreamingResponse(w, resp)
}

func rewriteProxyURL(outReq *http.Request, target, inURL *url.URL) {
	outReq.URL = cloneURL(inURL)
	outReq.URL.Scheme = target.Scheme
	outReq.URL.Host = target.Host
	outReq.URL.Path = joinProxyURLPath(target.Path, inURL.Path)
	outReq.URL.RawPath = ""
	outReq.Host = target.Host
	switch {
	case target.RawQuery != "" && outReq.URL.RawQuery != "":
		outReq.URL.RawQuery = target.RawQuery + "&" + outReq.URL.RawQuery
	case target.RawQuery != "":
		outReq.URL.RawQuery = target.RawQuery
	}
}

func buildClonedProxyRequest(r *http.Request, target *url.URL, body []byte) *http.Request {
	outReq := r.Clone(r.Context())
	rewriteProxyURL(outReq, target, r.URL)
	outReq.RequestURI = ""
	outReq.Body = io.NopCloser(bytes.NewReader(body))
	outReq.ContentLength = int64(len(body))
	outReq.Header = r.Header.Clone()
	outReq.Header.Set("Content-Length", strconv.Itoa(len(body)))
	outReq.Header.Del("Accept-Encoding")
	return outReq
}

func cloneURL(u *url.URL) *url.URL {
	if u == nil {
		return &url.URL{}
	}
	copied := *u
	return &copied
}

func copyHeader(dst, src http.Header) {
	for k, vals := range src {
		for _, v := range vals {
			dst.Add(k, v)
		}
	}
}

func copyStreamingResponse(w http.ResponseWriter, resp *http.Response) {
	copyHeader(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	flusher, canFlush := w.(http.Flusher)
	buf := make([]byte, 32*1024)
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			_, _ = w.Write(buf[:n])
			if canFlush {
				flusher.Flush()
			}
		}
		if err != nil {
			return
		}
	}
}
