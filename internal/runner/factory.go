package runner

import (
	"sync"

	"github.com/hryang/code-review/internal/protocol"
)

// NewFactory returns a concurrency-safe runner factory that caches one Runner
// instance per canonical runner name. The claude runner uses claudeOptions;
// other runners use NewByName defaults. Sharing the instance preserves
// per-runner concurrency semaphores across repeated orchestrator calls.
func NewFactory(claudeOptions ClaudeOptions) func(name string) (protocol.Runner, error) {
	var mu sync.Mutex
	cache := make(map[string]protocol.Runner)
	return func(name string) (protocol.Runner, error) {
		canonical := CanonicalName(name)
		mu.Lock()
		defer mu.Unlock()
		if existing, ok := cache[canonical]; ok {
			return existing, nil
		}
		var (
			r   protocol.Runner
			err error
		)
		if canonical == RunnerNameClaude {
			r = NewClaudeRunnerWithOptions("", claudeOptions)
		} else {
			r, err = NewByName(name)
		}
		if err != nil {
			return nil, err
		}
		cache[canonical] = r
		return r, nil
	}
}
