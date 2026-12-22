package testutil

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/hryang/code-review/internal/protocol"
)

// ScriptedResponse defines a deterministic Runner outcome, including optional delay or error.
type ScriptedResponse struct {
	Result protocol.RunResult
	Err    error
	Delay  time.Duration
}

// ScriptedFunc dynamically produces a ScriptedResponse for a given invocation.
type ScriptedFunc func(ctx context.Context, req protocol.RunRequest, callIndex int) (protocol.RunResult, error)

type roleCallKey struct {
	role      string
	callIndex int
}

// ScriptedRunner is a thread-safe deterministic implementation of protocol.Runner
// that records full copies of all received requests for assertion.
type ScriptedRunner struct {
	mu          sync.Mutex
	byRoleCall  map[roleCallKey]ScriptedResponse
	byRole      map[string]ScriptedResponse
	byRoleFunc  map[string]ScriptedFunc
	callCounts  map[string]int
	requests    []protocol.RunRequest
	defaultResp *ScriptedResponse
}

// NewScriptedRunner creates an empty ScriptedRunner ready for rule registration.
func NewScriptedRunner() *ScriptedRunner {
	return &ScriptedRunner{
		byRoleCall: make(map[roleCallKey]ScriptedResponse),
		byRole:     make(map[string]ScriptedResponse),
		byRoleFunc: make(map[string]ScriptedFunc),
		callCounts: make(map[string]int),
	}
}

// OnRoleCall registers a response for a specific role and zero-based call index.
func (r *ScriptedRunner) OnRoleCall(role string, callIndex int, resp ScriptedResponse) { //nolint:gocritic // value literal API for concise test setup
	r.mu.Lock()
	defer r.mu.Unlock()
	r.byRoleCall[roleCallKey{role: role, callIndex: callIndex}] = cloneResponse(&resp)
}

// OnRole registers a response used whenever no specific (role, callIndex) matches.
func (r *ScriptedRunner) OnRole(role string, resp ScriptedResponse) { //nolint:gocritic // value literal API for concise test setup
	r.mu.Lock()
	defer r.mu.Unlock()
	r.byRole[role] = cloneResponse(&resp)
}

// OnRoleFunc registers a dynamic callback for a specific role.
func (r *ScriptedRunner) OnRoleFunc(role string, fn ScriptedFunc) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.byRoleFunc[role] = fn
}

// SetDefault registers a response used when no role-specific rule matches.
func (r *ScriptedRunner) SetDefault(resp ScriptedResponse) { //nolint:gocritic // value literal API for concise test setup
	r.mu.Lock()
	defer r.mu.Unlock()
	copied := cloneResponse(&resp)
	r.defaultResp = &copied
}

// Run satisfies protocol.Runner by recording a deep copy of req and returning the matched response.
func (r *ScriptedRunner) Run(ctx context.Context, req protocol.RunRequest) (protocol.RunResult, error) { //nolint:gocritic // implements protocol.Runner interface signature
	r.mu.Lock()
	idx := r.callCounts[req.Role]
	r.callCounts[req.Role] = idx + 1
	r.requests = append(r.requests, cloneRequest(&req))

	resp, hasResp := r.byRoleCall[roleCallKey{role: req.Role, callIndex: idx}]
	fn, hasFn := r.byRoleFunc[req.Role]
	if !hasResp {
		resp, hasResp = r.byRole[req.Role]
	}
	if !hasResp && !hasFn && r.defaultResp != nil {
		resp = *r.defaultResp
		hasResp = true
	}
	r.mu.Unlock()

	if hasFn && !hasResp {
		return fn(ctx, cloneRequest(&req), idx)
	}
	if !hasResp {
		return protocol.RunResult{}, fmt.Errorf("scripted runner: no response configured for role %q call %d", req.Role, idx)
	}

	if resp.Delay > 0 {
		timer := time.NewTimer(resp.Delay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return protocol.RunResult{}, ctx.Err()
		case <-timer.C:
		}
	}

	if resp.Err != nil {
		return cloneResult(&resp.Result), resp.Err
	}
	return cloneResult(&resp.Result), nil
}

// Requests returns a deep-copied slice of all RunRequests received so far.
func (r *ScriptedRunner) Requests() []protocol.RunRequest {
	r.mu.Lock()
	defer r.mu.Unlock()

	out := make([]protocol.RunRequest, len(r.requests))
	for i := range r.requests {
		out[i] = cloneRequest(&r.requests[i])
	}
	return out
}

// RequestsForRole returns deep-copied RunRequests received for the given role.
func (r *ScriptedRunner) RequestsForRole(role string) []protocol.RunRequest {
	r.mu.Lock()
	defer r.mu.Unlock()

	var out []protocol.RunRequest
	for i := range r.requests {
		if r.requests[i].Role == role {
			out = append(out, cloneRequest(&r.requests[i]))
		}
	}
	return out
}

// CallCount returns the number of invocations received for the given role.
func (r *ScriptedRunner) CallCount(role string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.callCounts[role]
}

func cloneRequest(req *protocol.RunRequest) protocol.RunRequest {
	copied := *req
	if req.ReadOnlyDirs != nil {
		copied.ReadOnlyDirs = append([]string{}, req.ReadOnlyDirs...)
	}
	return copied
}

func cloneResult(res *protocol.RunResult) protocol.RunResult {
	copied := *res
	if res.JSON != nil {
		copied.JSON = append([]byte{}, res.JSON...)
	}
	return copied
}

func cloneResponse(resp *ScriptedResponse) ScriptedResponse {
	return ScriptedResponse{
		Result: cloneResult(&resp.Result),
		Err:    resp.Err,
		Delay:  resp.Delay,
	}
}
