package runner

import (
	"maps"
	"slices"
	"strings"
)

// ExecWrapper wraps a runner binary invocation with a host kernel sandbox.
type ExecWrapper func(binary string, args []string) (string, []string)

// HermeticOptions configures hermetic environment isolation and sandbox wrapping
// for Runner subprocesses. Env is a pre-filtered allowlisted environment.
type HermeticOptions struct {
	Env          []string
	EnvOverrides map[string]string
	Wrapper      ExecWrapper
}

func mergeEnv(base []string, extra map[string]string) []string {
	merged := make(map[string]string, len(base)+len(extra))
	for _, entry := range base {
		key, value, ok := strings.Cut(entry, "=")
		if ok {
			merged[key] = value
		}
	}
	maps.Copy(merged, extra)
	keys := slices.Sorted(maps.Keys(merged))
	out := make([]string, 0, len(keys))
	for _, key := range keys {
		out = append(out, key+"="+merged[key])
	}
	return out
}
