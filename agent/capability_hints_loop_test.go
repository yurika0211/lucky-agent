package agent

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/yurika0211/luckyagent-runtime/config"
	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/tool"
)

// Check the model boundary after schema budgeting, with synthetic handlers only.
func TestBuiltinHintsSaveOneProviderTurn(t *testing.T) {
	t.Setenv(capabilityRoutingEnv, "true")
	t.Setenv(appendModeEnv, "false")
	t.Setenv(toolIntentGatingEnv, "off")
	t.Setenv("LH_TOOL_SCHEMA_LIMIT", "5")
	for _, tc := range []struct {
		name, input string
		want        int
	}{
		{"hinted", "请检查本机，查一下我的偏好并做成交互卡片", 2},
		{"recover", "请完成综合任务", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, p := routingFixture(20)
			cfg, err := config.NewManagerWithDir(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			a.cfg, a.gateway = cfg, tool.NewGateway(a.tools)
			authorizeTestAgentSandbox(t, a)
			names := []string{"terminal", "present_ui", "memory"}
			keys := []string{"command", "payload", "query"}
			var counts [3]atomic.Int32
			for i, n := range names {
				params := map[string]tool.Param{keys[i]: {Type: "string", Required: true}}
				if n == "memory" {
					params["action"] = tool.Param{Type: "string", Required: true}
				}
				a.tools.Register(&tool.Tool{Name: n, Category: tool.CatBuiltin, Permission: tool.PermAuto, Description: "Synthetic " + n, Parameters: params,
					Handler: func(args map[string]any) (string, error) {
						counts[i].Add(1)
						if args[keys[i]] != "fresh" {
							t.Errorf("stale %s arguments reached handler", n)
						}
						return "fixture-ok", nil
					}})
			}
			turns := 0
			p.chat = func(msgs []provider.Message, opts provider.CallOptions) (*provider.Response, error) {
				if len(opts.Tools) == 0 {
					return &provider.Response{Content: `{"profile":"tool_task","confidence":0.95}`}, nil
				}
				turns++
				if turns >= tc.want {
					return &provider.Response{Content: "done", FinishReason: "stop"}, nil
				}
				visible := toolNamesIn(opts.Tools)
				ready := turns == tc.want-1
				if turns == 2 {
					if len(msgs) < 3 {
						return nil, fmt.Errorf("missing recovery receipts")
					}
					for _, m := range msgs[len(msgs)-3:] {
						if m.Role != "tool" || m.Status != ToolStatusSchemaQueued || !strings.Contains(m.Content, `"executed":false`) {
							return nil, fmt.Errorf("unexpected recovery receipt %s", m.Status)
						}
					}
				}
				var calls []provider.ToolCall
				for i, n := range names {
					if visible[n] != ready || counts[i].Load() != 0 {
						return nil, fmt.Errorf("turn %d: %s visibility=%v calls=%d", turns, n, visible[n], counts[i].Load())
					}
					marker := "stale"
					if visible[n] {
						marker = "fresh"
					}
					args := fmt.Sprintf(`{"%s":"%s"}`, keys[i], marker)
					if n == "memory" {
						args = fmt.Sprintf(`{"action":"search","query":"%s"}`, marker)
					}
					calls = append(calls, provider.ToolCall{ID: marker + "-" + n, Name: n, Arguments: args})
				}
				return &provider.Response{ToolCalls: calls}, nil
			}
			loop := phase1LoopConfig("native")
			loop.MaxIterations, loop.ToolOnlyIterationLimit = 5, 4
			result, err := a.RunLoop(context.Background(), tc.input, loop)
			if err != nil || result == nil || result.Response != "done" || turns != tc.want {
				t.Fatalf("turns=%d want=%d err=%v", turns, tc.want, err)
			}
			for i, n := range names {
				if counts[i].Load() != 1 {
					t.Errorf("executed %s %d times", n, counts[i].Load())
				}
			}
		})
	}
}
