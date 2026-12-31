package runner

import (
	"regexp"
	"strings"
)

const (
	contextWindow4K  = 4096
	contextWindow8K  = 8192
	contextWindow16K = 16384
	contextWindow32K = 32768
	// ContextWindow64K is the minimum context window required for heavy roles.
	ContextWindow64K  = 65536
	contextWindow128K = 131072
	contextWindow200K = 200000
	contextWindow1M   = 1000000
)

var (
	smallContextWindowPattern = regexp.MustCompile(`(?i)(?:^|[-_/:])(4|8|16|32)k(?:$|[-_/:.])`)
	contextWindow64KPattern   = regexp.MustCompile(`(?i)(?:^|[-_/:])64k(?:$|[-_/:.])`)
)

// ResolveModelContextWindow returns the built-in context window (in tokens) for
// model configured under runnerName. It performs no network calls and makes no
// configuration lookups; unknown private models conservatively fall back to 128k.
func ResolveModelContextWindow(_, model string) int {
	normalized := strings.ToLower(strings.TrimSpace(model))
	if normalized == "" {
		return contextWindow128K
	}
	longContext := strings.HasSuffix(normalized, "[1m]")
	if longContext {
		normalized = strings.TrimSuffix(normalized, "[1m]")
	}

	if match := smallContextWindowPattern.FindStringSubmatch(normalized); len(match) == 2 {
		switch match[1] {
		case "4":
			return contextWindow4K
		case "8":
			return contextWindow8K
		case "16":
			return contextWindow16K
		case "32":
			return contextWindow32K
		}
	}
	if contextWindow64KPattern.MatchString(normalized) {
		return ContextWindow64K
	}
	if longContext {
		return contextWindow1M
	}

	switch normalized {
	case "opus", "sonnet", "haiku", "opusplan":
		return contextWindow200K
	}
	switch {
	case strings.HasPrefix(normalized, "gpt-3.5"):
		return contextWindow16K
	case strings.HasPrefix(normalized, "gpt-4-0613"):
		return contextWindow8K
	case strings.HasPrefix(normalized, "gemini-"):
		return contextWindow1M
	case strings.HasPrefix(normalized, "deepseek-"):
		return contextWindow128K
	case strings.HasPrefix(normalized, "claude-"),
		strings.HasPrefix(normalized, "gpt-4.1"),
		strings.HasPrefix(normalized, "gpt-5"),
		strings.HasPrefix(normalized, "gpt-6"),
		strings.HasPrefix(normalized, "o3"),
		strings.HasPrefix(normalized, "o4"):
		return contextWindow200K
	}
	return contextWindow128K
}
