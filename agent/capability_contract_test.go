package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yurika0211/luckyagent-runtime/config"
	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/session"
	"github.com/yurika0211/luckyagent-runtime/tool"
)

func TestCapabilityHotReloadLoaderAvailability(t *testing.T) {
	a, p := routingFixture(2)
	cfg, base := capabilityFixture(t, "你好", a, LoopConfig{})
	send := func(want bool) {
		if _, err := a.chatLoopIteration(context.Background(), nil, base, false, cfg.turn.Provider); err != nil {
			t.Fatal(err)
		}
		if toolNamesIn(p.opts.Tools)["skill_load"] != want {
			t.Fatalf("skill loader expected=%v", want)
		}
	}
	send(false)
	a.tools.Register(&tool.Tool{Name: "skill_read"})
	a.skills = []*tool.SkillInfo{{Name: "example", Available: true}}
	send(true)
	if err := a.tools.Disable("skill_read"); err != nil {
		t.Fatal(err)
	}
	send(false)
}

func TestCapabilityStreamLoad(t *testing.T) {
	for _, mode := range []string{"native", "simulated"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv(capabilityRoutingEnv, "true")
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
			a.tools.Register(&tool.Tool{Name: "fixture_000", Handler: func(args map[string]any) (string, error) { return "loaded operation complete", nil }})
			probe.script = func(_ int, messages []provider.Message) (*provider.Response, error) {
				name, args := "tool_load", `{"ids":["tool:fixture_000"]}`
				for _, msg := range messages {
					if msg.Role != "tool" {
						continue
					}
					if strings.Contains(msg.Content, "loaded operation complete") {
						return &provider.Response{Content: "stream complete", FinishReason: "stop"}, nil
					}
					if strings.Contains(msg.Content, "queued") {
						name, args = "fixture_000", "{}"
					} else {
						return nil, fmt.Errorf("failed stream load: %s", msg.Content)
					}
				}
				return &provider.Response{ToolCalls: []provider.ToolCall{{ID: "id_" + name, Name: name, Arguments: args}}}, nil
			}
			cfg := phase1LoopConfig(mode)
			cfg.MaxIterations = 5
			events, err := a.ChatWithSessionStreamForSession(context.Background(), session.NewSession("synthetic", t.TempDir()), TextUserTurnInput("你好"), cfg)
			if err != nil {
				t.Fatal(err)
			}
			done := ""
			for event := range events {
				if event.Type == ChatEventError {
					t.Fatal(event.Err)
				}
				if event.Type == ChatEventDone {
					done = event.Content
				}
			}
			if done != "stream complete" {
				t.Fatalf("unexpected answer: %q", done)
			}
		})
	}
}

func TestCapabilityNativeDelegationLoop(t *testing.T) {
	for _, input := range []string{"开个 subagent 写总结", "派一个子 Agent 去做", "调用 subagent"} {
		t.Run(input, func(t *testing.T) {
			t.Setenv(capabilityRoutingEnv, "true")
			a, p := routingFixture(399)
			var err error
			a.cfg, err = config.NewManagerWithDir(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			a.gateway = tool.NewGateway(a.tools)
			authorizeTestAgentSandbox(t, a)
			called, rounds := 0, 0
			native, _ := a.tools.Get("subagent")
			native.Handler = func(args map[string]any) (string, error) {
				if args["action"] != "delegate" || args["task"] != "summary" {
					return "", fmt.Errorf("unexpected arguments")
				}
				called++
				return "summary ready", nil
			}
			p.chat = func(messages []provider.Message, opts provider.CallOptions) (*provider.Response, error) {
				if len(opts.Tools) == 0 && rounds == 0 {
					return &provider.Response{Content: `{"profile":"tool_task","confidence":0.95}`}, nil
				}
				rounds++
				if rounds == 1 {
					if !toolNamesIn(opts.Tools)["subagent"] {
						return nil, fmt.Errorf("missing native delegation")
					}
					return &provider.Response{ToolCalls: []provider.ToolCall{{ID: "native", Name: "subagent", Arguments: `{"action":"delegate","task":"summary"}`}}}, nil
				}
				return &provider.Response{Content: "summary complete", FinishReason: "stop"}, nil
			}
			cfg := phase1LoopConfig("native")
			cfg.MaxIterations = 4
			result, err := a.RunLoop(context.Background(), input, cfg)
			if err != nil {
				t.Fatal(err)
			}
			if called != 1 || len(result.ToolCalls) != 1 || result.Response != "summary complete" {
				t.Fatalf("native=%d calls=%d", called, len(result.ToolCalls))
			}
		})
	}
}

func TestCapabilityCountTokenLimitsAndAliases(t *testing.T) {
	a, p := routingFixture(45)
	a.tools.Register(&tool.Tool{Name: "demo.echo", InputSchema: map[string]any{"type": "object", "required": []string{"foo"}, "properties": map[string]any{"foo": map[string]any{"type": "string"}}}})
	for _, tt := range []struct {
		count, tokens string
		want          int
	}{{"", "", 20}, {"5", "", 5}, {"10", "450", 3}} {
		t.Setenv("LH_TOOL_SCHEMA_LIMIT", tt.count)
		t.Setenv("LH_TOOL_SCHEMA_TOKENS", tt.tokens)
		cfg, opts := capabilityFixture(t, "fixture", a, LoopConfig{})
		if _, err := a.chatLoopIteration(context.Background(), nil, opts, false, cfg.turn.Provider); err != nil {
			t.Fatal(err)
		}
		if len(p.opts.Tools) != tt.want {
			t.Fatalf("limits=%+v got %d", tt, len(p.opts.Tools))
		}
	}
	cfg, opts := capabilityFixture(t, "调用 demo.echo", a, LoopConfig{})
	if _, err := a.chatLoopIteration(context.Background(), nil, opts, false, cfg.turn.Provider); err != nil {
		t.Fatal(err)
	}
	details := filterFunctionToolsByName(p.opts.Tools, "demo_echo")
	if len(details) != 1 || !strings.Contains(fmt.Sprint(details), "foo") {
		t.Fatal("full schema did not survive")
	}
	cfg.turn.Provider.budget.limit = 50
	if _, err := a.chatLoopIteration(context.Background(), nil, opts, false, cfg.turn.Provider); err == nil {
		t.Fatal("hard input budget bypassed")
	}
}

func TestCapabilitySkillLoadHonorsGuard(t *testing.T) {
	a, _ := routingFixture(1)
	a.skills = []*tool.SkillInfo{{Name: "review", Available: true}}
	a.tools.Register(&tool.Tool{Name: "skill_read", Handler: func(args map[string]any) (string, error) { t.Fatal("blocked skill_read executed"); return "", nil }})
	cfg, opts := capabilityFixture(t, "你好", a, LoopConfig{BlockedActions: map[string][]string{"skill_read": {"read"}}})
	if _, err := a.chatLoopIteration(context.Background(), nil, opts, false, cfg.turn.Provider); err != nil {
		t.Fatal(err)
	}
	out, err := a.runCapability(context.Background(), pluginCallPolicy{Config: cfg}, "skill_load", `{"ids":["skill:review"]}`, true, nil, "cli")
	if err == nil && !strings.Contains(out.Output, "denied") {
		t.Fatal("skill load bypassed action restriction")
	}
	if len(cfg.capabilities.loaded) != 0 {
		t.Fatal("rejected skill remains loaded")
	}
}

func TestCapabilityRealSkillRead(t *testing.T) {
	a, _ := routingFixture(1)
	var err error
	a.cfg, err = config.NewManagerWithDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a.gateway = tool.NewGateway(a.tools)
	dir := t.TempDir()
	skillDir := filepath.Join(dir, "review")
	if err := os.Mkdir(skillDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: review\ndescription: demo\n---\n# Review\nreal fixture body\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := a.LoadSkills(dir); err != nil {
		t.Fatal(err)
	}
	cfg, opts := capabilityFixture(t, "你好", a, LoopConfig{})
	if _, err := a.chatLoopIteration(context.Background(), nil, opts, false, cfg.turn.Provider); err != nil {
		t.Fatal(err)
	}
	out, err := a.runCapability(context.Background(), pluginCallPolicy{Config: cfg}, "skill_load", `{"ids":["skill:review"]}`, true, nil, "cli")
	if err != nil || !strings.Contains(out.Output, "real fixture body") {
		t.Fatalf("skill content=%s err=%v", out.Output, err)
	}
	if err := a.SkillRegistry().Disable("review"); err != nil {
		t.Fatal(err)
	}
	if _, ok := cfg.capabilities.index(a)["skill:review"]; ok {
		t.Fatal("disabled skill visible")
	}
}
