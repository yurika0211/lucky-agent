package agent

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/yurika0211/luckyagent-runtime/logger"
	"github.com/yurika0211/luckyagent-runtime/mcpclient"
	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/tool"
)

var (
	errMCPUnknown     = errors.New("MCP outcome unknown. Do not repeat this operation. Verify the result independently or ask the user.")
	errMCPUnavailable = errors.New("MCP operation not executed. Use available capabilities or report the gap.")
	errMCPFailed      = errors.New("MCP operation reported a failure.")
	mcpTraceSequence  atomic.Uint64
)

// A turn shares this state across requests, parallel calls and catalog swaps.
// A stable wire name survives a server generation change. We do not store
// arguments, results or user/session identifiers. The current MCP descriptor
// has no trusted idempotency contract, so even a changed payload cannot
// safely establish that a second invocation is a different operation.
type mcpRecovery struct {
	mu                        sync.Mutex
	traces                    map[string]*mcpTrace
	legacyCatalog, legacySent map[string]*tool.Tool
}

type mcpTrace struct {
	id            uint64
	busy, unknown bool
}

func (r *mcpRecovery) trace(name string, registered *tool.Tool) *mcpTrace {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if t := r.traces[name]; t != nil {
		return t
	}
	if registered == nil || registered.Category != tool.CatMCP {
		return nil
	}
	if r.traces == nil {
		r.traces = make(map[string]*mcpTrace)
	}
	t := &mcpTrace{id: mcpTraceSequence.Add(1)}
	r.traces[name] = t
	return t
}

// Only locally selected enums cross the logging boundary.
func (t *mcpTrace) record(stage, reason, outcome string) {
	if t != nil {
		logger.Info("mcp recovery", "trace", t.id, "stage", stage, "reason", reason, "outcome", outcome)
	}
}

// Legacy turns reuse the schemas built at the start of the turn. Do not
// resolve those names against a replacement when the next request is sent.
func (r *mcpRecovery) pinLegacyCatalog(reg *tool.Registry) {
	if r == nil || reg == nil {
		return
	}
	catalog := make(map[string]*tool.Tool)
	for _, t := range reg.ListByCategory(tool.CatMCP) {
		catalog[tool.ToOpenAIName(t.Name)] = t
	}
	r.mu.Lock()
	r.legacyCatalog = catalog
	r.mu.Unlock()
}

func (r *mcpRecovery) recordLegacy(opts provider.CallOptions) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	sent := make(map[string]*tool.Tool)
	for _, schema := range opts.Tools {
		name := functionToolNameFromSchema(schema)
		if t := r.legacyCatalog[name]; t != nil {
			sent[name] = t
		}
	}
	for name, t := range r.traces {
		reason := "not_selected"
		if sent[name] != nil {
			reason = "selected"
		}
		t.record("selection", reason, "not_executed")
	}
	r.legacySent = sent
}

func (r *mcpRecovery) unresolved(name string) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.traces[name] != nil && r.traces[name].unknown
}

func (r *mcpRecovery) inFlight(name string) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.traces[name] != nil && r.traces[name].busy
}

type mcpAttempt struct {
	turn                 *mcpRecovery
	trace                *mcpTrace
	cap                  *capabilityTurn
	original             *tool.Tool
	dispatched, finished bool
}

func (a *Agent) reserveMCP(ctx context.Context, name string) (*mcpAttempt, error) {
	if a.tools == nil {
		return nil, nil
	}
	original, ok := a.tools.Get(name)
	if !ok || original.Category != tool.CatMCP {
		return nil, nil
	}
	policy, _ := pluginPolicyFromContext(ctx)
	r := &mcpRecovery{}
	if turn := policy.Config.turn; turn != nil && turn.Provider.mcp != nil {
		r = turn.Provider.mcp
	}
	wire := tool.ToOpenAIName(original.Name)
	t := r.trace(wire, original)
	r.mu.Lock()
	defer r.mu.Unlock()
	switch {
	case t.unknown:
		t.record("call", "replay_blocked", "not_executed")
		return nil, errMCPUnknown
	case t.busy:
		t.record("call", "in_flight", "not_executed")
		return nil, errMCPUnavailable
	case r.legacyCatalog != nil && r.legacyCatalog[wire] != original:
		t.record("call", "changed", "not_executed")
		return nil, errMCPUnavailable
	case r.legacySent != nil && r.legacySent[wire] != original:
		t.record("call", "not_selected", "not_executed")
		return nil, errMCPUnavailable
	}
	t.busy = true
	return &mcpAttempt{turn: r, trace: t, cap: policy.Config.capabilities, original: original}, nil
}

// Called after approval. An approval for the old schema cannot transfer to
// a replacement. The runtime additionally validates the exact MCP ToolRef.
func (m *mcpAttempt) validate(ctx context.Context, a *Agent) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	name := m.original.Name
	if current, ok := a.tools.Get(name); !ok || current != m.original || !modelToolVisible(a.tools, name) {
		return errMCPUnavailable
	}
	if m.cap != nil && m.cap.appended {
		if turn, _ := ctx.Value(appendGuardKey{}).(*capabilityTurn); turn != m.cap {
			return errMCPUnavailable
		}
	} else if m.cap != nil {
		if _, blocked := m.cap.checkCall(a, name); blocked {
			return errMCPUnavailable
		}
	}
	return nil
}

func (m *mcpAttempt) release() {
	m.turn.mu.Lock()
	defer m.turn.mu.Unlock()
	if m.finished {
		return
	}
	m.trace.busy = false
	if m.dispatched {
		m.trace.unknown = true
		m.trace.record("call", "interrupted", "unknown")
	} else {
		m.trace.record("call", "before_dispatch", "not_executed")
	}
}

func (m *mcpAttempt) finish(ctx context.Context, result *tool.GatewayResult, err error) error {
	m.turn.mu.Lock()
	defer m.turn.mu.Unlock()
	m.finished = true
	t := m.trace
	t.busy = false
	if result == nil || errors.Is(err, mcpclient.ErrClosed) || errors.Is(err, mcpclient.ErrStaleTool) {
		t.record("call", "unavailable", "not_executed")
		return errMCPUnavailable
	}
	if failed, _ := result.Metadata["mcp_is_error"].(bool); failed {
		t.record("call", "remote_error", "failed")
		return errMCPFailed
	}
	if err == nil {
		t.record("call", "response", "completed")
		return nil
	}
	// Transport, decode and cancellation failures can all follow a remote
	// write. Keep cancellation semantics for durable operations without
	// propagating raw transport errors to the model.
	t.unknown = true
	reason := "unknown"
	var cause error
	switch {
	case ctx.Err() != nil:
		reason = "parent_done"
		cause = ctx.Err()
	case errors.Is(err, context.DeadlineExceeded):
		reason = "timeout"
		cause = context.DeadlineExceeded
	case errors.Is(err, context.Canceled):
		reason = "canceled"
		cause = context.Canceled
	}
	t.record("call", reason, "unknown")
	if cause != nil {
		return fmt.Errorf("%w: %w", errMCPUnknown, cause)
	}
	return errMCPUnknown
}
