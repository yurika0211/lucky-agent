package agent

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/tool"
)

func routingFixture(n int) (*Agent, *requestCaptureProvider) {
	a := requestBudgetAgent(190000)
	p := &requestCaptureProvider{}
	a.provider, a.tools = p, tool.NewRegistry()
	for i := 0; i < n-1; i++ {
		a.tools.Register(&tool.Tool{Name: fmt.Sprintf("fixture_%03d", i), Enabled: true, Description: strings.Repeat("unrelated schema ", 31)})
	}
	a.tools.Register(&tool.Tool{Name: "subagent", Enabled: true, Description: strings.Repeat("native delegation ", 85)})
	return a, p
}

func TestDelegationSelection(t *testing.T) {
	a, _ := routingFixture(2)
	for _, input := range []string{"开个 subagent 写总结", "派一个子 Agent 去做", "调用 subagent", "请启动一个子代理去检查", "Spawn a sub-agent to review", "不要解释。开个subagent写总结"} {
		if got := a.extractRequiredToolNames(input); !slices.Equal(got, []string{"subagent"}) {
			t.Errorf("%q required %v", input, got)
		}
	}
	for _, input := range []string{"不要开个 subagent 写总结", "别派一个子 Agent", "不要使用 subagent", "如何调用 subagent？", "可以开个 subagent 吗？", "介绍一下怎么用 subagent", "Do not spawn a subagent", "How do I use subagent?", "使用 subagent_status", "开个 subagent 是什么意思", "查看子代理任务列表", "你好"} {
		if got := a.extractRequiredToolNames(input); len(got) != 0 {
			t.Errorf("%q required %v", input, got)
		}
	}
}

func TestDelegationRejectsUnrequestedExecution(t *testing.T) {
	for _, input := range []string{"不要开个 subagent", "如何调用 subagent？", "subagent 是什么？"} {
		guard := configuredTurnToolGuard(input, LoopConfig{})
		if _, blocked := guard.blockMessage(provider.ToolCall{Name: "subagent", Arguments: `{"action":"delegate"}`}); !blocked {
			t.Errorf("unexpected delegation for %q", input)
		}
	}
	a, p := routingFixture(2)
	input := "派一个子 Agent 去做"
	native, _ := a.tools.Get("subagent")
	native.HiddenFromModel = true
	if _, err := a.streamLoopIteration(context.Background(), []provider.Message{{Role: "user", Content: input}}, a.buildLoopCallOptions(input, LoopConfig{}), false, a.providerSnapshotForTurn(input)); err == nil || p.messages != nil {
		t.Fatalf("hidden delegation dispatched: %v", err)
	}
}

func TestRequiredNativeToolSurvives399(t *testing.T) {
	a, p := routingFixture(399)
	input := "开个 subagent 写总结"
	msgs := []provider.Message{{Role: "user", Content: input}}
	full := a.buildLoopCallOptions("你好", LoopConfig{})
	if len(full.Tools) != 399 {
		t.Fatal(len(full.Tools))
	}
	snap := a.providerSnapshotForTurn(input)
	if !slices.Contains(snap.requiredTools, "subagent") {
		t.Fatal("native request not pinned")
	}
	// The latest message can be a continuation after compression.
	msgs[0].Content = "继续"
	if _, err := a.chatLoopIteration(context.Background(), msgs, full, false, snap); err != nil {
		t.Fatal(err)
	}
	if !toolNamesIn(p.opts.Tools)["subagent"] || len(p.opts.Tools) >= 399 {
		t.Fatalf("native missing or no trim: %d", len(p.opts.Tools))
	}
	t.Logf("full=%d (%d tokens), sent=%d (%d tokens)", len(full.Tools), estimateToolSchemas(a.contextEst, full.Tools), len(p.opts.Tools), estimateToolSchemas(a.contextEst, p.opts.Tools))
}

func TestNativeUnavailableAndFallback(t *testing.T) {
	for _, cfg := range []LoopConfig{{DisabledTools: []string{"subagent"}}, {RestrictTools: true, AllowedTools: []string{"terminal"}}} {
		a, p := routingFixture(1)
		a.tools.Register(&tool.Tool{Name: "terminal", Enabled: true})
		input := "开个 subagent 写总结"
		opts := a.buildLoopCallOptions(input, cfg)
		_, err := a.chatLoopIteration(context.Background(), []provider.Message{{Role: "user", Content: input}}, opts, false, a.providerSnapshotForTurn(input))
		if err == nil || !strings.Contains(err.Error(), "subagent") || p.messages != nil {
			t.Fatalf("err=%v dispatched=%t", err, p.messages != nil)
		}
		guard := configuredTurnToolGuard(input, cfg)
		for _, args := range []string{`{"command":"codex exec task"}`, `{"command":"npx @anthropic-ai/claude-code -p task"}`} {
			if _, blocked := guard.blockMessage(provider.ToolCall{Name: "terminal", Arguments: args}); !blocked {
				t.Errorf("fallback allowed: %s", args)
			}
		}
	}
}
