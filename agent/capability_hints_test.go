package agent

import (
	"context"
	"slices"
	"testing"

	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/tool"
)

func hintFixture(t *testing.T) *Agent {
	t.Helper()
	t.Setenv(appendModeEnv, "0")
	a, _ := routingFixture(2)
	for _, name := range []string{"terminal", presentUIToolName, "memory"} {
		a.tools.Register(&tool.Tool{Name: name, Category: tool.CatBuiltin, Description: "Synthetic action", Handler: func(map[string]any) (string, error) { t.Error("selection executed a handler"); return "", nil }})
	}
	return a
}

func TestCapabilityNativeHintsAndOrder(t *testing.T) {
	a := hintFixture(t)
	input := "请检查本机，查一下我的偏好并做成交互卡片"
	cfg, opts := capabilityFixture(t, input, a, LoopConfig{})
	c := cfg.capabilities
	names := toolNamesFromSchemas(opts.Tools)
	for _, n := range []string{"memory", "terminal", presentUIToolName} {
		if !slices.Contains(names, n) {
			t.Fatalf("missing %s: %v", n, names)
		}
	}
	if c.loadsUsed != 0 || len(c.loaded) != 0 || len(c.pending) != 0 {
		t.Fatal("hints consumed loads")
	}
	c.recordSent(opts)
	_, err := c.load(c.index(a), "tool", capabilityArgs{IDs: []string{"tool:fixture_000"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	next := toolNamesFromSchemas(c.route(a, opts, c.index(a)).Tools)
	if len(next) != len(names)+1 || !slices.Equal(next[:len(names)], names) {
		t.Fatalf("order %v -> %v", names, next)
	}
	// New loads remain subject to the same-response barrier.
	if _, blocked := c.checkCall(a, "fixture_000"); !blocked {
		t.Fatal("new load ran in same batch")
	}
}

func TestCapabilityContinuationBoundaries(t *testing.T) {
	msgs := []provider.Message{
		{Role: "user", Content: "earlier"},
		{Role: "assistant", RunID: "r", ToolCalls: []provider.ToolCall{{ID: "old", Name: "memory"}}},
		{Role: "tool", RunID: "r", ToolCallID: "old", Name: "memory", Status: "ok"},
		{Role: "assistant", RunID: "r", Content: "complete"},
		{Role: "user", Content: "继续"},
	}
	for _, tc := range []struct {
		name   string
		mutate func([]provider.Message)
		want   bool
	}{
		{"matched", nil, true},
		{"other-run", func(m []provider.Message) { m[1].RunID = "other" }, false},
		{"unpaired", func(m []provider.Message) { m[2].ToolCallID = "other" }, false},
		{"queued", func(m []provider.Message) { m[2].Status = ToolStatusSchemaQueued }, false},
		{"failed", func(m []provider.Message) { m[2].Status = "error" }, false},
		{"old-turn", func(m []provider.Message) { m[3].Role = "user" }, false},
		{"new-subject", func(m []provider.Message) { m[4].Content = "你好" }, false},
		{"unverified", func(m []provider.Message) { m[2].Status = "" }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := hintFixture(t)
			m := slices.Clone(msgs)
			if tc.mutate != nil {
				tc.mutate(m)
			}
			cfg, base := capabilityFixture(t, m[4].Content, a, LoopConfig{SessionID: "fixture"})
			opts, err := a.prepareTurnCallOptions(m, base, false, cfg.turn.Provider)
			if err != nil {
				t.Fatal(err)
			}
			if toolNamesIn(opts.Tools)["memory"] != tc.want {
				t.Fatalf("got %v", toolNamesFromSchemas(opts.Tools))
			}
			if !tc.want {
				return
			}
			c := cfg.capabilities
			c.recordSent(opts)
			a.tools.Register(&tool.Tool{Name: "memory", Category: tool.CatBuiltin, Description: "changed"})
			if _, blocked := c.checkCall(a, "memory"); !blocked {
				t.Fatal("stale call")
			}
			if toolNamesIn(c.route(a, opts, c.index(a)).Tools)["memory"] {
				t.Fatal("reused previous generation")
			}
		})
	}
	t.Run("soft-budget", func(t *testing.T) {
		a := hintFixture(t)
		t.Setenv("LH_TOOL_SCHEMA_LIMIT", "2")
		cfg, base := capabilityFixture(t, "继续", a, LoopConfig{SessionID: "fixture"})
		opts, err := a.prepareTurnCallOptions(msgs, base, false, cfg.turn.Provider)
		if err != nil {
			t.Fatal(err)
		}
		_, opts, err = a.prepareDispatch(msgs, opts, cfg.turn.Provider)
		if err != nil || toolNamesIn(opts.Tools)["memory"] {
			t.Fatalf("soft hint bypassed budget: %v %v", toolNamesFromSchemas(opts.Tools), err)
		}
	})
}

func TestCapabilityHintsRespectPolicyAndAppend(t *testing.T) {
	a := hintFixture(t)
	input := "请检查本机，查一下我的偏好并做成交互卡片"
	for _, tc := range []LoopConfig{{DisabledTools: []string{"memory", "terminal", presentUIToolName}}, {RestrictTools: true, AllowedTools: []string{"capability_find", "tool_load"}}} {
		_, opts := capabilityFixture(t, input, a, tc)
		for _, n := range []string{"memory", "terminal", presentUIToolName} {
			if toolNamesIn(opts.Tools)[n] {
				t.Fatal("exposed", n)
			}
		}
	}
	t.Setenv(appendModeEnv, "1")
	cfg, opts := capabilityFixture(t, input, a, LoopConfig{})
	if !cfg.capabilities.appended || !toolNamesIn(opts.Tools)[appendExecuteName] || len(opts.Tools) != 5 {
		t.Fatal("append leaked dynamic tools", toolNamesFromSchemas(opts.Tools))
	}
}

func TestSchemaQueuedReceiptIsGuardOnly(t *testing.T) {
	a := hintFixture(t)
	cfg, opts := capabilityFixture(t, "请完成综合任务", a, LoopConfig{})
	cfg.capabilities.recordSent(opts)
	call := provider.ToolCall{ID: "blocked", Name: "terminal", Arguments: "{}"}
	guard := &toolExecutionGuard{capabilities: cfg.capabilities}
	results := a.executeToolCallsOrderedGuardedContext(context.Background(), []provider.ToolCall{call}, false, nil, nil, nil, 0, false, guard)
	if len(results) != 1 || !results[0].schemaQueued {
		t.Fatal("expected guard receipt")
	}
	for _, tc := range []struct {
		result executedToolCall
		status string
	}{
		{results[0], ToolStatusSchemaQueued},
		{executedToolCall{ToolCall: call, Result: schemaQueuedResult, Metadata: map[string]any{"status": ToolStatusSchemaQueued}}, "error"},
		{executedToolCall{ToolCall: call, Result: "policy denied", guardDenied: true}, "error"},
		{executedToolCall{ToolCall: provider.ToolCall{Name: "terminal", ID: "fresh"}, Result: "success"}, "ok"},
	} {
		msg := observedToolMessage("fixture", tc.result, tc.result.Result)
		if msg.Status != tc.status || msg.ToolCallID != tc.result.ToolCall.ID {
			t.Fatal("history receipt", msg.Status)
		}
		events := make(chan ChatEvent, 3)
		emitObservedToolResult(events, "ws", tc.result)
		e := <-events
		if e.ToolStatus != tc.status || e.ToolCallID != msg.ToolCallID || e.Result != msg.Content {
			t.Fatalf("stream mismatch: %s", e.ToolStatus)
		}
	}
}
