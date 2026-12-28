package replay

import "regexp"

const redactedValue = "[REDACTED]"

var (
	privateKeyBlockRE = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`)
	bearerTokenRE     = regexp.MustCompile(`(?i)\bbearer\s+[A-Za-z0-9._~+/-]{8,}=*`)
	authHeaderRE      = regexp.MustCompile(`(?i)\b(authorization["']?\s*[:=]\s*["']?)(?:[a-z][a-z0-9._-]*\s+[A-Za-z0-9._~+/-]+=*|[A-Za-z0-9._~+/-]{8,}=*)`)
	knownSecretRE     = regexp.MustCompile(`\b(?:sk-(?:ant-)?[A-Za-z0-9_-]{8,}|gh[pousr]_[A-Za-z0-9]{8,}|github_pat_[A-Za-z0-9_]{16,}|xox[baprs]-[A-Za-z0-9-]{8,}|AKIA[0-9A-Z]{16}|AIza[0-9A-Za-z_-]{20,})\b`)
	secretAssignRE    = regexp.MustCompile(`(?i)\b([A-Za-z0-9_-]*(?:api[_-]?key|secret|token|password|passwd|credential|private[_-]?key))\b(["']?)(\s*[:=]\s*)(["']?)([^\s"',;]{6,})`)
)

// Redact strips credential-like values from captured prompts and reports while
// preserving repository source content needed for zero-token offline replay.
func Redact(raw string) string {
	if raw == "" {
		return raw
	}
	out := privateKeyBlockRE.ReplaceAllString(raw, "[REDACTED_PRIVATE_KEY]")
	out = authHeaderRE.ReplaceAllString(out, "${1}"+redactedValue)
	out = bearerTokenRE.ReplaceAllString(out, "Bearer "+redactedValue)
	out = knownSecretRE.ReplaceAllString(out, redactedValue)
	out = secretAssignRE.ReplaceAllString(out, "${1}${2}${3}${4}"+redactedValue)
	return out
}
