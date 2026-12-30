package agent

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yurika0211/luckyagent-runtime/config"
	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/tool"
)

// Script the real loop and provider dispatch boundary. The intentionally
// invalid first batch must not be replayed, including a duplicate in one batch.
func TestCapabilityAutomaticRecoveryRunLoop(t *testing.T) {
	t.Setenv(capabilityRoutingEnv, "true")
	t.Setenv(toolIntentGatingEnv, "off")
	t.Setenv("LH_TOOL_SCHEMA_LIMIT", "2")
	a, p := routingFixture(396)
	var err error
	a.cfg, err = config.NewManagerWithDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a.gateway = tool.NewGateway(a.tools)
	authorizeTestAgentSandbox(t, a)
	var terminal, image atomic.Int32
	a.tools.Register(&tool.Tool{Name: "terminal", Description: "Synthetic terminal", Parameters: map[string]tool.Param{"command": {Type: "string", Required: true}}, Handler: func(args map[string]any) (string, error) {
		terminal.Add(1)
		if args["command"] != "printf regenerated" {
			return "", fmt.Errorf("original terminal arguments executed")
		}
		return "terminal regenerated", nil
	}})
	a.tools.Register(&tool.Tool{Name: "image", Description: "Synthetic image", Parameters: map[string]tool.Param{"action": {Type: "string", Required: true}}, Handler: func(args map[string]any) (string, error) {
		image.Add(1)
		if args["action"] != "analyze" {
			return "", fmt.Errorf("original image arguments executed")
		}
		return "image regenerated", nil
	}})
	step, classifications := 0, 0
	var firstOrder, repairedOrder []string
	before, after := 0, 0
	p.chat = func(messages []provider.Message, opts provider.CallOptions) (*provider.Response, error) {
		if len(opts.Tools) == 0 && step == 0 {
			classifications++
			return &provider.Response{Content: `{"profile":"tool_task","confidence":0.95}`}, nil
		}
		step++
		names := toolNamesFromSchemas(opts.Tools)
		switch step {
		case 1:
			firstOrder = slices.Clone(names)
			before = estimateToolSchemas(a.contextEst, opts.Tools)
			if len(names) != 2 || toolNamesIn(opts.Tools)["terminal"] || toolNamesIn(opts.Tools)["image"] {
				return nil, fmt.Errorf("unexpected first catalog: %v", names)
			}
			return &provider.Response{ToolCalls: []provider.ToolCall{
				{ID: "bad-terminal", Name: "terminal", Arguments: `{"command":"UNEXECUTED"}`},
				{ID: "bad-terminal-duplicate", Name: "terminal", Arguments: `{"command":"UNEXECUTED_AGAIN"}`},
				{ID: "bad-image", Name: "image", Arguments: `{"action":"UNEXECUTED"}`},
			}}, nil
		case 2:
			if terminal.Load() != 0 || image.Load() != 0 {
				return nil, fmt.Errorf("original tool batch executed")
			}
			for _, m := range messages[len(messages)-3:] {
				if m.Role != "tool" || !strings.Contains(m.Content, `"code":"tool_schema_queued"`) || !strings.Contains(m.Content, `"executed":false`) || m.Status != ToolStatusSchemaQueued {
					return nil, fmt.Errorf("bad repair result: %+v", m)
				}
			}
			repairedOrder = slices.Clone(names)
			after = estimateToolSchemas(a.contextEst, opts.Tools)
			if len(names) != 4 || !toolNamesIn(opts.Tools)["terminal"] || !toolNamesIn(opts.Tools)["image"] || !slices.Equal(names[:len(firstOrder)], firstOrder) {
				return nil, fmt.Errorf("repair schema order: %v -> %v", firstOrder, names)
			}
			return &provider.Response{ToolCalls: []provider.ToolCall{
				{ID: "new-terminal", Name: "terminal", Arguments: `{"command":"printf regenerated"}`},
				{ID: "new-image", Name: "image", Arguments: `{"action":"analyze"}`},
			}}, nil
		case 3:
			if terminal.Load() != 1 || image.Load() != 1 {
				return nil, fmt.Errorf("regenerated call counts terminal=%d image=%d", terminal.Load(), image.Load())
			}
			if !slices.Equal(names, repairedOrder) {
				return nil, fmt.Errorf("schema shuffled after pending cleared: %v -> %v", repairedOrder, names)
			}
			return &provider.Response{Content: "synthetic recovery complete", FinishReason: "stop"}, nil
		default:
			return nil, fmt.Errorf("unexpected extra provider request")
		}
	}
	cfg := phase1LoopConfig("native")
	cfg.MaxIterations = 8
	cfg.ToolOnlyIterationLimit = 6
	result, err := a.RunLoop(context.Background(), "请完成综合任务", cfg)
	if err != nil {
		t.Fatal(err)
	}
	if result.Response != "synthetic recovery complete" || step != 3 || classifications > 1 || terminal.Load() != 1 || image.Load() != 1 {
		t.Fatalf("did not recover: %s steps=%d classify=%d calls=%d/%d", result.Response, step, classifications, terminal.Load(), image.Load())
	}
	full := estimateToolSchemas(a.contextEst, a.buildLoopCallOptions("你好", LoopConfig{}).Tools)
	t.Logf("provider requests=%d classifications=%d original calls executed=0 regenerated calls=2 schema tokens before=%d after=%d full=%d", step, classifications, before, after, full)
}

func TestCapabilityAutomaticRecoveryFailClosed(t *testing.T) {
	t.Setenv("LH_TOOL_SCHEMA_LIMIT", "2")
	a, p := routingFixture(10)
	a.tools.Register(&tool.Tool{Name: "hidden", HiddenFromModel: true})
	a.tools.Register(&tool.Tool{Name: "denied", Permission: tool.PermDeny})
	a.tools.Register(&tool.Tool{Name: "disabled"})
	if err := a.tools.Disable("disabled"); err != nil {
		t.Fatal(err)
	}
	a.tools.Register(&tool.Tool{Name: "role_blocked"})
	a.tools.Register(&tool.Tool{Name: "untrusted", Category: pluginCategory, Source: "untrusted:script"})
	a.tools.Register(&tool.Tool{Name: "same.name"})
	a.tools.Register(&tool.Tool{Name: "same_name"})
	a.tools.Register(&tool.Tool{Name: "stale"})
	a.tools.Register(&tool.Tool{Name: "alias.name"})
	a.tools.Register(&tool.Tool{Name: "inflight", Category: tool.CatMCP})
	a.tools.Register(&tool.Tool{Name: "unknown_result", Category: tool.CatMCP})
	cfg, base := capabilityFixture(t, "你好", a, LoopConfig{SessionID: "owner", DisabledTools: []string{"role_blocked"}})
	c := cfg.capabilities
	send := func() {
		t.Helper()
		if _, err := a.chatLoopIteration(context.Background(), nil, base, false, cfg.turn.Provider); err != nil {
			t.Fatal(err)
		}
	}
	send()
	a.tools.Register(&tool.Tool{Name: "stale", Description: "replacement"})
	a.tools.Register(&tool.Tool{Name: "new_after_dispatch"})
	for _, name := range []string{"inflight", "unknown_result"} {
		registered, _ := a.tools.Get(name)
		trace := c.mcp.trace(name, registered)
		c.mcp.mu.Lock()
		if name == "inflight" {
			trace.busy = true
		} else {
			trace.unknown = true
		}
		c.mcp.mu.Unlock()
	}
	generic, _ := c.checkCall(a, "nonexistent", "nonexistent")
	for _, name := range []string{"nonexistent", "hidden", "denied", "disabled", "role_blocked", "untrusted", "same_name", "stale", "new_after_dispatch", "inflight", "alias.name", "fixture_000 ", "tool:fixture_000"} {
		msg, blocked := c.checkCall(a, a.canonicalToolName(name), name)
		if !blocked || msg != generic {
			t.Errorf("%s: blocked=%v %q, expected generic", name, blocked, msg)
		}
	}
	msg, blocked := c.checkCall(a, "unknown_result", "unknown_result")
	if !blocked || msg != errMCPUnknown.Error() {
		t.Fatal("uncertain MCP outcome was requeued", msg)
	}
	if c.loadsUsed != 0 || len(c.pending) != 0 || len(c.recovered) != 0 {
		t.Fatal("ineligible call changed loader state")
	}
	guard := configuredTurnToolGuard("你好", cfg)
	if msg, blocked := a.modelCallBlocked(guard, provider.ToolCall{Name: "fixture_000"}, "other", "fixture_000"); !blocked || msg != generic {
		t.Fatal("other session recovered")
	}
	c.recordSent(provider.CallOptions{})
	if msg, blocked := c.checkCall(a, "fixture_000", "fixture_000"); !blocked || msg != generic {
		t.Fatal("empty/synthesis request recovered")
	}
	send()
	// Losing its generation after being explicitly discovered cannot
	// automatically rebind even across a new provider request.
	if _, err := c.find(context.Background(), a, c.index(a), capabilityArgs{Query: "stale", Kind: "tool"}); err != nil {
		t.Fatal(err)
	}
	a.tools.Register(&tool.Tool{Name: "stale", Description: "another generation"})
	send()
	if msg, blocked := c.checkCall(a, "stale", "stale"); !blocked || msg != generic {
		t.Fatal("stale discovered generation recovered")
	}
	if len(c.pending) != 0 {
		t.Fatal("unexpected pending load")
	}
	for i := 0; i < maxAutomaticToolRecoveries; i++ {
		name := fmt.Sprintf("fixture_%03d", i)
		for twice := 0; twice < 2; twice++ {
			if msg, blocked := c.checkCall(a, name, name); !blocked || msg != schemaQueuedResult {
				t.Fatal(name, msg, blocked)
			}
		}
	}
	if c.loadsUsed != maxAutomaticToolRecoveries || len(c.pending) != maxAutomaticToolRecoveries {
		t.Fatal("duplicate/batch limit", c.loadsUsed, c.pending)
	}
	extra := fmt.Sprintf("fixture_%03d", maxAutomaticToolRecoveries)
	if msg, blocked := c.checkCall(a, extra, extra); !blocked || msg != generic {
		t.Fatal("automatic limit exceeded")
	}
	send()
	if len(c.pending) != 0 {
		t.Fatal("pending load not consumed after dispatch")
	}
	for i := 0; i < maxAutomaticToolRecoveries; i++ {
		name := fmt.Sprintf("fixture_%03d", i)
		if !toolNamesIn(p.opts.Tools)[name] {
			t.Fatal("queued schema absent", name)
		}
		if _, blocked := c.checkCall(a, name); blocked {
			t.Fatal("fresh real call blocked", name)
		}
	}
	// A repaired definition can never endlessly requeue in the same turn.
	c.recordSent(provider.CallOptions{Tools: []map[string]any{capabilitySchema("capability_find"), capabilitySchema("tool_load")}})
	if msg, blocked := c.checkCall(a, "fixture_000", "fixture_000"); !blocked || msg != generic {
		t.Fatal("recovery repeated", msg)
	}
	next, _ := capabilityFixture(t, "你好", a, LoopConfig{SessionID: "other"})
	if len(next.capabilities.loaded) != 0 || len(next.capabilities.recovered) != 0 {
		t.Fatal("recovery leaked across turns")
	}
}

func TestCapabilityAutomaticRecoveryApproval(t *testing.T) {
	t.Setenv(capabilityRoutingEnv, "true")
	t.Setenv(toolIntentGatingEnv, "off")
	t.Setenv("LH_TOOL_SCHEMA_LIMIT", "2")
	a, p := routingFixture(5)
	var err error
	a.cfg, err = config.NewManagerWithDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a.gateway = tool.NewGateway(a.tools)
	a.hitl = newHITLGate()
	authorizeTestAgentSandbox(t, a)
	var executed atomic.Int32
	a.tools.Register(&tool.Tool{Name: "terminal", Permission: tool.PermApprove, Parameters: map[string]tool.Param{"command": {Type: "string", Required: true}}, Handler: func(map[string]any) (string, error) { executed.Add(1); return "must not run", nil }})
	step := 0
	p.chat = func(messages []provider.Message, opts provider.CallOptions) (*provider.Response, error) {
		if len(opts.Tools) == 0 && step == 0 {
			return &provider.Response{Content: `{"profile":"tool_task","confidence":0.95}`}, nil
		}
		step++
		switch step {
		case 1:
			if toolNamesIn(opts.Tools)["terminal"] {
				return nil, fmt.Errorf("terminal preloaded")
			}
			return &provider.Response{ToolCalls: []provider.ToolCall{{ID: "before", Name: "terminal", Arguments: `{"command":"UNEXECUTED"}`}}}, nil
		case 2:
			if len(a.hitl.list()) != 0 || executed.Load() != 0 || !strings.Contains(messages[len(messages)-1].Content, "tool_schema_queued") || !toolNamesIn(opts.Tools)["terminal"] {
				return nil, fmt.Errorf("repair requested approval or executed prematurely")
			}
			return &provider.Response{ToolCalls: []provider.ToolCall{{ID: "after", Name: "terminal", Arguments: `{"command":"printf regenerated"}`}}}, nil
		default:
			if executed.Load() != 0 || !strings.Contains(strings.ToLower(messages[len(messages)-1].Content), "deni") {
				return nil, fmt.Errorf("denial did not prevent execution: %s", messages[len(messages)-1].Content)
			}
			return &provider.Response{Content: "denied safely", FinishReason: "stop"}, nil
		}
	}
	cfg := phase1LoopConfig("native")
	cfg.AutoApprove = false
	cfg.MaxIterations = 8
	cfg.ToolOnlyIterationLimit = 6
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := a.RunLoop(ctx, "请完成综合任务", cfg); done <- err }()
	deadline := time.Now().Add(5 * time.Second)
	for len(a.hitl.list()) == 0 && time.Now().Before(deadline) {
		select {
		case err := <-done:
			t.Fatalf("finished before requesting approval: %v", err)
		default:
		}
		time.Sleep(10 * time.Millisecond)
	}
	pending := a.hitl.list()
	if len(pending) != 1 || executed.Load() != 0 {
		t.Fatalf("missing fresh call approval: %+v", pending)
	}
	if _, err := a.hitl.Resolve(pending[0].ID, "deny", ""); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if executed.Load() != 0 {
		t.Fatal("denied operation executed")
	}
}
