package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/yurika0211/luckyagent-runtime/config"
	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/session"
	"github.com/yurika0211/luckyagent-runtime/tool"
)

func TestAppendOptInAndNativeFallback(t *testing.T) {
	for _, tc := range []struct {
		name, input                          string
		enabled, collision, restricted, want bool
	}{
		{"off", "你好", false, false, false, false},
		{"on", "你好", true, false, false, true},
		{"native delegation", "开个 subagent 写总结", true, false, false, false},
		{"forced native", "请使用 fixture_000", true, false, false, false},
		{"collision", "你好", true, true, false, false},
		{"policy", "你好", true, false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _ := routingFixture(3)
			t.Setenv(appendModeEnv, fmt.Sprint(tc.enabled))
			if tc.collision {
				a.tools.Register(&tool.Tool{Name: appendExecuteName, Description: "ordinary registered tool"})
			}
			cfg, opts := capabilityFixture(t, tc.input, a, LoopConfig{RestrictTools: tc.restricted, AllowedTools: []string{"capability_find", "tool_load"}})
			if cfg.capabilities.appended != tc.want || toolNamesIn(opts.Tools)[appendExecuteName] != tc.want {
				t.Fatalf("append=%t, tools=%v", cfg.capabilities.appended, toolNamesIn(opts.Tools))
			}
			if tc.collision {
				if _, exists := cfg.capabilities.index(a)["tool:"+appendExecuteName]; !exists || cfg.capabilities.isOperation(appendExecuteName) {
					t.Fatal("registered tool shadowed by disabled experiment")
				}
			}
		})
	}
}

func TestAppendLoadBudgetAndReplay(t *testing.T) {
	f := newAppendPolicyFixture(t)
	f.a.tools.Register(&tool.Tool{Name: "large", Description: strings.Repeat("synthetic ", 1900)})
	f.a.tools.Register(&tool.Tool{Name: "oversized", Description: strings.Repeat("x", maxAppendBatchBytes)})
	load := func(id, args string) executedToolCall {
		return f.run(context.Background(), true, provider.ToolCall{ID: id, Name: "tool_load", Arguments: args})[0]
	}
	failed := load("too-large", `{"ids":["tool:large","tool:oversized"]}`)
	if !strings.Contains(failed.Result, "too large") || len(f.cfg.capabilities.loaded) != 0 {
		t.Fatal("oversized load not atomic")
	}
	exec := load("batch", `{"ids":["tool:large","tool:large"]}`)
	if !isAppendResult(exec.Result) || strings.Count(exec.Result, `"schema":`) != 1 {
		t.Fatalf("invalid batch bytes=%d", len(exec.Result))
	}
	msg := liveToolPromptMessage("run", exec, true, nil, nil)
	f.messages = append(f.messages, provider.Message{Role: "assistant", ToolCalls: []provider.ToolCall{exec.ToolCall}}, msg)
	projected := f.a.projectToolEvidence(f.messages)
	if last := projected[len(projected)-1].Content; last != exec.Result || !json.Valid([]byte(last)) {
		t.Fatal("schema was split into fragments")
	}
	f.send(t)
	again := load("repeat", `{"ids":["tool:large"]}`)
	if !strings.Contains(again.Result, "already loaded") || strings.Contains(again.Result, "synthetic") {
		t.Fatal("duplicate load retransmitted schema")
	}
	replay := newContextPlanner(f.a, defaultContextBuildOptions()).projectHistoryMessage(msg)
	if strings.Contains(replay.Content, "synthetic") || !strings.Contains(replay.Content, "tool_load") {
		t.Fatalf("stale schema in replay, length=%d", len(replay.Content))
	}
	f.messages = f.messages[:1]
	f.send(t)
	if _, ok := f.cfg.capabilities.appendTarget(f.a, "tool:large", f.sess.ID); ok {
		t.Fatal("evicted load still executable")
	}
	reloaded := load("new", `{"ids":["tool:large"]}`)
	if !isAppendResult(reloaded.Result) {
		t.Fatal("cannot reload after eviction")
	}
	if err := f.a.tools.Disable("large"); err != nil {
		t.Fatal(err)
	}
	history := []provider.Message{liveToolPromptMessage("run", reloaded, true, nil, nil)}
	filtered := f.cfg.capabilities.filterAppendHistory(f.a, history)
	if filtered[0].Content != appendOmitted || history[0].Content != reloaded.Result {
		t.Fatal("withdrawn schema leaked, or durable history mutated")
	}
}

func TestAppendStreamRoundTrip(t *testing.T) {
	for _, mode := range []string{"native", "simulated"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv(capabilityRoutingEnv, "1")
			t.Setenv(appendModeEnv, "1")
			t.Setenv("LH_CAPABILITY_CACHE_DIAGNOSTICS", "1")
			a, _ := routingFixture(2)
			var err error
			a.cfg, err = config.NewManagerWithDir(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if err := a.cfg.Set("stream_mode", mode); err != nil {
				t.Fatal(err)
			}
			a.gateway = tool.NewGateway(a.tools)
			authorizeTestAgentSandbox(t, a)
			probe := &phase1ProbeProvider{}
			a.provider = probe
			a.tools.Register(&tool.Tool{Name: "fixture_000", Handler: func(args map[string]any) (string, error) { return "fixture done", nil }})
			probe.script = func(_ int, messages []provider.Message) (*provider.Response, error) {
				prompt := false
				next := provider.ToolCall{ID: "batch", Name: "tool_load", Arguments: `{"ids":["tool:fixture_000"]}`}
				for _, m := range messages {
					if m.Role == "system" && strings.Contains(m.Content, appendExecuteName) {
						prompt = true
					}
					if m.Role != "tool" {
						continue
					}
					if m.ToolCallID == "execute" && m.Name == appendExecuteName && strings.Contains(m.Content, "fixture done") {
						return &provider.Response{Content: "completed", FinishReason: "stop"}, nil
					}
					if !isAppendResult(m.Content) {
						return nil, fmt.Errorf("unexpected tool result %s (bytes=%d)", m.Name, len(m.Content))
					}
					next = appendPolicyCall("execute", "fixture_000", "{}")
				}
				if !prompt {
					return nil, fmt.Errorf("missing append prompt")
				}
				return &provider.Response{ToolCalls: []provider.ToolCall{next}}, nil
			}
			cfg := phase1LoopConfig(mode)
			cfg.MaxIterations = 5
			events, err := a.ChatWithSessionStreamForSession(context.Background(), session.NewSession("test", t.TempDir()), TextUserTurnInput("你好"), cfg)
			if err != nil {
				t.Fatal(err)
			}
			var calls, results []string
			var final string
			for ev := range events {
				switch ev.Type {
				case ChatEventToolCall:
					calls = append(calls, ev.Name)
				case ChatEventToolResult:
					results = append(results, ev.Name)
				case ChatEventDone:
					final = ev.Content
				case ChatEventError:
					t.Error(ev.Err)
				}
			}
			if final != "completed" || strings.Join(calls, ",") != "tool_load,fixture_000" || strings.Join(results, ",") != "tool_load,fixture_000" {
				t.Fatalf("final=%q calls=%v results=%v", final, calls, results)
			}
		})
	}
}
