package reviewer

import (
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/hryang/code-review/internal/diffpack"
)

// SecurityDomain is one of the closed security signal domains.
type SecurityDomain string

const (
	SecurityDomainAuthSession             SecurityDomain = "auth_session"
	SecurityDomainWebHTTPHeadersCORS      SecurityDomain = "web_http_headers_cors"
	SecurityDomainInjectionSQLExec        SecurityDomain = "injection_sql_exec"
	SecurityDomainFilesystemPathTraversal SecurityDomain = "filesystem_path_traversal"
	SecurityDomainTLSCryptoSecrets        SecurityDomain = "tls_crypto_secrets" //nolint:gosec // domain name, not a credential
	SecurityDomainDependencySupplyChainCI SecurityDomain = "dependency_supply_chain_ci"
)

// SecuritySignalResult reports whether a review contains security-sensitive
// changes and the closed set of matched security domains.
type SecuritySignalResult struct {
	Active  bool             `json:"active"`
	Domains []SecurityDomain `json:"domains,omitempty"`
}

// HasDomain reports whether d was matched.
func (r SecuritySignalResult) HasDomain(d SecurityDomain) bool {
	return slices.Contains(r.Domains, d)
}

var (
	securityAuthLineRE = regexp.MustCompile(`(?i)\b(?:auth(?:entication|orization)?|session|permission|permissions|role|roles|login|logout|password|guard|middleware|authorize|authenticate)\b`)
	securityHTTPLineRE = regexp.MustCompile(`(?i)(?:\bhttp\.(?:header|request|responsewriter|handle|handlefunc|listenandserve|client|newrequest|redirect|servemux)\b|\bheaders?\b|\bcors\b|access-control-|\bredirect(?:s|ed)?\b|\bcookie(?:s)?\b|\bhttponly\b|\bsamesite\b)`)
	securitySQLExecRE  = regexp.MustCompile(`(?i)(?:\bsql\.(?:query|exec|open)\b|\bdb\.(?:query|exec|prepare)\b|\bquery\s*\(|\bexec\.command\b|\bos/exec\b|\bsubprocess\b|\bsystem\s*\(|\bshell\b|\bsql\s+injection\b|\bcommand\s*\(|\bexec\s*\()`)
	securityFileIOR    = regexp.MustCompile(`(?i)(?:\bos\.(?:open|openfile|readfile|writefile|create|remove|removeall|rename)\b|\bioutil\.readfile\b|\bhttp\.servefile\b|\bfilepath\.join\b|\bfilepath\.clean\b|\barchive/zip\b|\bzip\.openreader\b)`)
	securityTLSLineRE  = regexp.MustCompile(`(?i)(?:\btls\.(?:config|server|client|dial|listen|loadx509|loadkeypair)\b|\bcrypto/[a-z0-9_/]+\b|\binsecureskipverify\b|\bcertificate\b|\bprivate[_ -]?key\b|\bsecret(?:s)?\b|\bhmac\b|\baes\b|\bencrypt(?:ed|ion)?\b|\bdecrypt(?:ed|ion)?\b)`)
	securityDepLineRE  = regexp.MustCompile(`(?i)(?:\breplace\b|\brequire(?:s|d)?\b|\binsecure\b|\bpostinstall\b|\bpreinstall\b|\bpull_request_target\b|\bcurl\b|\bwget\b|\bpip\s+install\b|\bnpm\s+install\b|\bgo\s+get\b|\bdockerfile\b|\bfrom\s+\S+|\badd\s+\S+|\brun\s+\S+|\bsecrets?\.[A-Za-z0-9_]+|\bGITHUB_TOKEN\b|\bAPI_KEY\b)`)

	manifestSecurityPathBasenames = map[string]bool{
		"go.mod": true, "package.json": true, "cargo.toml": true, pyprojectManifest: true,
		"pom.xml": true, "build.gradle": true, "build.gradle.kts": true, "setup.py": true,
		"requirements.txt": true, "dockerfile": true, "containerfile": true,
	}
)

// AnalyzeSecuritySignals is the pure Go deterministic security signal
// classifier. It intentionally rejects bare "path", "http.Status..." and
// "config" substrings, filters comment/document lines, and inspects both
// additions and deletions (removed guards).
func AnalyzeSecuritySignals(netDiff string, changedFiles []string) SecuritySignalResult {
	found := make(map[SecurityDomain]bool)
	add := func(d SecurityDomain) {
		if d != "" {
			found[d] = true
		}
	}

	for _, raw := range changedFiles {
		lower := strings.ToLower(diffpack.NormalizeRepoPath(raw))
		if lower == "" || diffpack.IsDocPath(lower) {
			continue
		}
		for _, d := range securitySignalDomainsForPath(lower) {
			add(d)
		}
	}

	for _, sl := range diffpack.SplitUnifiedDiff(netDiff, nil) {
		p := strings.ToLower(diffpack.NormalizeRepoPath(sl.Path))
		if p == "" {
			continue
		}
		if diffpack.IsDocPath(p) {
			continue
		}
		for _, d := range securitySignalDomainsForPath(p) {
			add(d)
		}
		scanSecurityDiffPatch(p, sl.RawPatch, add)
	}

	domains := orderedSecurityDomains(found)
	return SecuritySignalResult{Active: len(domains) > 0, Domains: domains}
}

func orderedSecurityDomains(found map[SecurityDomain]bool) []SecurityDomain {
	order := []SecurityDomain{
		SecurityDomainAuthSession,
		SecurityDomainWebHTTPHeadersCORS,
		SecurityDomainInjectionSQLExec,
		SecurityDomainFilesystemPathTraversal,
		SecurityDomainTLSCryptoSecrets,
		SecurityDomainDependencySupplyChainCI,
	}
	out := make([]SecurityDomain, 0, len(found))
	for _, d := range order {
		if found[d] {
			out = append(out, d)
		}
	}
	return out
}

func securitySignalDomainsForPath(lower string) []SecurityDomain {
	base := path.Base(lower)
	segs := strings.Split(path.Dir(lower), "/")
	out := make([]SecurityDomain, 0)
	hasSeg := func(names ...string) bool {
		for _, seg := range segs {
			if slices.Contains(names, seg) {
				return true
			}
		}
		return false
	}
	if hasSeg("auth") || base == "auth.go" || strings.HasPrefix(base, "auth_") {
		out = append(out, SecurityDomainAuthSession)
	}
	if hasSeg("sql") {
		out = append(out, SecurityDomainInjectionSQLExec)
	}
	if hasSeg("api", "router", "middleware", "server", "handlers") || strings.HasPrefix(base, "handler") {
		out = append(out, SecurityDomainWebHTTPHeadersCORS)
	}
	if manifestSecurityPathBasenames[base] || strings.HasPrefix(base, "requirements") && strings.HasSuffix(base, ".txt") {
		out = append(out, SecurityDomainDependencySupplyChainCI)
	}
	if strings.HasPrefix(lower, ".github/workflows/") || strings.HasPrefix(lower, ".gitlab/") || base == gitlabCIPath || base == "jenkinsfile" {
		out = append(out, SecurityDomainDependencySupplyChainCI)
	}
	return out
}

//nolint:gocognit,gocyclo // closed six-domain signal scanner
func scanSecurityDiffPatch(filePath, rawPatch string, add func(SecurityDomain)) {
	for line := range strings.SplitSeq(rawPatch, "\n") {
		if strings.HasPrefix(line, "+++") || strings.HasPrefix(line, "---") || strings.HasPrefix(line, "@@") || strings.HasPrefix(line, "diff --git") {
			continue
		}
		if len(line) < 2 {
			continue
		}
		op := line[0]
		if op != '+' && op != '-' {
			continue
		}
		body := strings.TrimSpace(line[1:])
		if body == "" || isSecurityCommentLine(body) {
			continue
		}
		deleted := op == '-'
		if securityAuthLineRE.MatchString(body) {
			add(SecurityDomainAuthSession)
		}
		if securityHTTPLineRE.MatchString(body) {
			add(SecurityDomainWebHTTPHeadersCORS)
		}
		if securitySQLExecRE.MatchString(body) {
			add(SecurityDomainInjectionSQLExec)
		}
		if securityFileIOR.MatchString(body) {
			add(SecurityDomainFilesystemPathTraversal)
		}
		if securityTLSLineRE.MatchString(body) {
			add(SecurityDomainTLSCryptoSecrets)
		}
		if isDependencyOrCIPath(filePath) && securityDepLineRE.MatchString(body) {
			if !deleted || strings.Contains(strings.ToLower(filePath), "workflow") || strings.Contains(strings.ToLower(body), "require") || strings.Contains(strings.ToLower(body), "replace") || strings.Contains(strings.ToLower(body), "insecure") {
				add(SecurityDomainDependencySupplyChainCI)
			}
		}
		if deleted && (strings.Contains(strings.ToLower(body), "token") || strings.Contains(strings.ToLower(body), "auth") || strings.Contains(strings.ToLower(body), "tls") || strings.Contains(strings.ToLower(body), "permission")) {
			if strings.Contains(strings.ToLower(body), "token") || strings.Contains(strings.ToLower(body), "tls") {
				add(SecurityDomainTLSCryptoSecrets)
			}
			if strings.Contains(strings.ToLower(body), "auth") || strings.Contains(strings.ToLower(body), "permission") {
				add(SecurityDomainAuthSession)
			}
		}
	}
}

func isDependencyOrCIPath(lowerPath string) bool {
	base := path.Base(lowerPath)
	if manifestSecurityPathBasenames[base] || strings.HasPrefix(base, "requirements") && strings.HasSuffix(base, ".txt") {
		return true
	}
	return strings.HasPrefix(lowerPath, ".github/workflows/") ||
		strings.HasPrefix(lowerPath, ".gitlab/") ||
		base == gitlabCIPath || base == "jenkinsfile"
}

func isSecurityCommentLine(body string) bool {
	trimmed := strings.TrimSpace(body)
	if trimmed == "" {
		return true
	}
	for _, prefix := range []string{"//", "#", "/*", "*", "<!--", "--"} {
		if strings.HasPrefix(trimmed, prefix) {
			return true
		}
	}
	return false
}

func securityDomainNames(result SecuritySignalResult) []string {
	if !result.Active || len(result.Domains) == 0 {
		return nil
	}
	out := make([]string, 0, len(result.Domains))
	for _, d := range result.Domains {
		out = append(out, string(d))
	}
	return out
}
