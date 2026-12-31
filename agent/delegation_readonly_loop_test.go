package agent

import (
	"context"
	"testing"

	"github.com/yurika0211/luckyagent-runtime/config"
	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/tool"
)

func TestDelegationReadOnlyProductSearchThroughLoop(t *testing.T) {
	a, p := routingFixture(2)
	mgr, err := config.NewManagerWithDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a.cfg = mgr
	a.gateway = tool.NewGateway(a.tools)
	authorizeTestAgentSandbox(t, a)
	const command = "git log --grep=codex"
	calls := 0
	a.tools.Register(&tool.Tool{Name: "terminal", Enabled: true, Permission: tool.PermAuto, Handler: func(args map[string]any) (string, error) {
		if args["command"] != command {
			t.Fatalf("unexpected command %v", args["command"])
		}
		calls++
		return "synthetic-log-result", nil
	}})
	p.chat = func(messages []provider.Message, opts provider.CallOptions) (*provider.Response, error) {
		if len(opts.Tools) == 0 {
			return &provider.Response{Content: `{"profile":"tool_task","confidence":0.95}`}, nil
		}
		for _, msg := range messages {
			if msg.Role == "tool" {
				return &provider.Response{Content: "finished", FinishReason: "stop"}, nil
			}
		}
		return &provider.Response{ToolCalls: []provider.ToolCall{{ID: "literal-query", Name: "terminal", Arguments: `{"command":"git log --grep=codex"}`}}}, nil
	}
	cfg := phase1LoopConfig("native")
	cfg.MaxIterations = 4
	result, err := a.RunLoop(context.Background(), "开个 subagent 写总结，先用 terminal 检索 git 日志。", cfg)
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 || len(result.ToolCalls) != 1 || result.ToolCalls[0].Result != "synthetic-log-result" || result.Response != "finished" {
		t.Fatalf("terminal calls=%d recorded=%+v", calls, result.ToolCalls)
	}
}
