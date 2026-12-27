package eval

import (
	"context"
	"sync"

	"github.com/hryang/code-review/internal/protocol"
)

type evalUsageTracker struct {
	mu       sync.Mutex
	input    int64
	hasInput bool
	turns    int
	hasTurns bool
	cost     float64
	hasCost  bool
}

func (t *evalUsageTracker) observe(tokens protocol.TokenUsage) {
	if t == nil {
		return
	}
	input := tokens.InputTokens
	if input == 0 {
		input = tokens.UncachedInputTokens + tokens.CacheWriteTokens + tokens.CachedInputTokens
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if input > 0 || tokens.InputTokens > 0 {
		t.input += input
		t.hasInput = true
	}
	if tokens.NumTurns > 0 {
		t.turns += tokens.NumTurns
		t.hasTurns = true
	}
	if tokens.CostUSD != 0 || tokens.CostAccuracy != "" {
		t.cost += tokens.CostUSD
		t.hasCost = true
	}
}

func (t *evalUsageTracker) apply(res *CaseResult) {
	if t == nil || res == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.hasInput {
		v := t.input
		res.InputTokens = &v
	}
	if t.hasTurns {
		v := t.turns
		res.NumTurns = &v
	}
	if t.hasCost {
		v := t.cost
		res.CostUSD = &v
	}
}

type evalUsageRunner struct {
	inner   protocol.Runner
	tracker *evalUsageTracker
}

//nolint:gocritic // matches protocol.Runner interface signature
func (r *evalUsageRunner) Run(ctx context.Context, req protocol.RunRequest) (protocol.RunResult, error) {
	res, err := r.inner.Run(ctx, req)
	r.tracker.observe(res.Tokens)
	return res, err
}

func (r *evalUsageRunner) CleanConversations(ctx context.Context, ids []string) error {
	if cleaner, ok := r.inner.(protocol.ConversationCleaner); ok {
		return cleaner.CleanConversations(ctx, ids)
	}
	return nil
}

func trackEvalRunnerFactory(factory RunnerFactory, tracker *evalUsageTracker) RunnerFactory {
	if factory == nil {
		return nil
	}
	return func(c *Case, variant string) protocol.Runner {
		runner := factory(c, variant)
		if runner == nil {
			return nil
		}
		return &evalUsageRunner{inner: runner, tracker: tracker}
	}
}
