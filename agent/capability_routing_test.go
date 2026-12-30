package agent

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	plugins "github.com/yurika0211/luckyagent-plugins"
	"github.com/yurika0211/luckyagent-runtime/config"
	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/tool"
)

func capabilityFixture(t *testing.T, input string, a *Agent, cfg LoopConfig) (LoopConfig, provider.CallOptions) {
	t.Helper()
	t.Setenv(capabilityRoutingEnv, "true")
	cfg.turn = &TurnContext{Provider: a.providerSnapshotForTurn(input), Session: cfg.SessionID}
	a.applyIntentToolGating(&cfg, input)
	if cfg.capabilities == nil {
		t.Fatal("capability routing unavailable")
	}
	return cfg, a.buildLoopCallOptions(input, cfg)
}

func TestCapabilityTurnBudget(t *testing.T) {
	for _, input := range []string{"你好", "开个 subagent 写总结", "派一个子 Agent 去做", "调用 subagent", "请使用 fixture_001 和 fixture_002"} {
		a, p := routingFixture(399)
		messages := []provider.Message{{Role: "user", Content: input}}
		t.Setenv(capabilityRoutingEnv, "false")
		baseline := a.buildLoopCallOptions("你好", LoopConfig{})
		if _, err := a.chatLoopIteration(context.Background(), messages, baseline, false, a.providerSnapshotForTurn(input)); err != nil {
			t.Fatal(err)
		}
		before := estimateToolSchemas(a.contextEst, p.opts.Tools)
		beforeN := len(p.opts.Tools)
		t.Setenv("LH_TOOL_SCHEMA_LIMIT", "2")
		t.Setenv("LH_TOOL_SCHEMA_TOKENS", "300")
		t.Setenv(toolIntentGatingEnv, "on")
		cfg, opts := capabilityFixture(t, input, a, LoopConfig{})
		if len(cfg.DisabledTools) != 0 {
			t.Fatal("relevance wrote to denylist")
		}
		stream, err := a.streamLoopIteration(context.Background(), messages, opts, false, cfg.turn.Provider)
		if err != nil {
			t.Fatal(err)
		}
		for range stream {
		}
		names := toolNamesIn(p.opts.Tools)
		for _, name := range cfg.turn.Provider.requiredTools {
			if !names[name] {
				t.Fatalf("required %s missing", name)
			}
		}
		if !names["capability_find"] || !names["tool_load"] {
			t.Fatal("missing discovery")
		}
		after := estimateToolSchemas(a.contextEst, p.opts.Tools)
		t.Logf("%s baseline=%d/%d routed=%d/%d", input, beforeN, before, len(names), after)
		if input == "你好" && (len(names) != 2 || after*10 > before) || after*2 > before {
			t.Fatal("insufficient reduction")
		}
	}
}

func TestCapabilityDynamicLoop(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprint(enabled), func(t *testing.T) {
			t.Setenv(capabilityRoutingEnv, fmt.Sprint(enabled))
			t.Setenv(toolIntentGatingEnv, "off")
			a, p := routingFixture(396)
			var err error
			a.cfg, err = config.NewManagerWithDir(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			a.gateway = tool.NewGateway(a.tools)
			authorizeTestAgentSandbox(t, a)
			var executed []string
			tools := []string{"mail_lookup", "attachment_read", "drive_upload"}
			for i, name := range tools {
				a.tools.Register(&tool.Tool{Name: name, Description: "Synthetic operation", Parameters: map[string]tool.Param{"item": {Type: "string", Required: true}}, Handler: func(args map[string]any) (string, error) {
					if args["item"] != fmt.Sprint(i) {
						return "", fmt.Errorf("bad item")
					}
					executed = append(executed, name)
					return fmt.Sprintf("done %d", i), nil
				}})
			}
			type step struct{ name, args, expect string }
			var script []step
			for i, name := range tools {
				if enabled && i > 0 {
					script = append(script, step{"capability_find", fmt.Sprintf(`{"query":%q,"type":"tool","limit":1}`, name), "tool:" + name}, step{"tool_load", fmt.Sprintf(`{"ids":["tool:%s"]}`, name), "queued"})
				}
				script = append(script, step{name, fmt.Sprintf(`{"item":"%d"}`, i), fmt.Sprintf("done %d", i)})
			}
			count, total, schemas, classifications := 0, 0, 0, 0
			p.chat = func(messages []provider.Message, opts provider.CallOptions) (*provider.Response, error) {
				if len(opts.Tools) == 0 && count == 0 {
					classifications++
					total += estimateProviderRequest(a.contextEst, messages, nil)
					return &provider.Response{Content: `{"profile":"tool_task","confidence":0.95}`}, nil
				}
				names := toolNamesIn(opts.Tools)
				if count == 0 && enabled && (names["drive_upload"] || names["attachment_read"]) {
					return nil, fmt.Errorf("unrelated first-round schema")
				}
				total += estimateProviderRequest(a.contextEst, messages, opts.Tools)
				schemas += estimateToolSchemas(a.contextEst, opts.Tools)
				if count > 0 && !strings.Contains(messages[len(messages)-1].Content, script[count-1].expect) {
					return nil, fmt.Errorf("missing expected result %s, got %q", script[count-1].expect, messages[len(messages)-1].Content)
				}
				if count == len(script) {
					count++
					return &provider.Response{Content: "synthetic flow complete", FinishReason: "stop"}, nil
				}
				next := script[count]
				count++
				if !names[next.name] {
					return nil, fmt.Errorf("round %d missing %s (%d schemas)", count, next.name, len(names))
				}
				return &provider.Response{ToolCalls: []provider.ToolCall{{ID: fmt.Sprintf("fixture_%d", count), Name: next.name, Arguments: next.args}}}, nil
			}
			cfg := phase1LoopConfig("native")
			cfg.MaxIterations = 16
			cfg.ToolOnlyIterationLimit = 14
			start := time.Now()
			result, err := a.RunLoop(context.Background(), "mail_lookup 然后读取附件并上传", cfg)
			if err != nil {
				t.Fatal(err)
			}
			if classifications > 1 {
				t.Fatal("additional classification call")
			}
			if !slices.Equal(executed, tools) || result.Response != "synthetic flow complete" {
				t.Fatalf("execution=%v result=%s", executed, result.Response)
			}
			t.Logf("routed=%v requests=%d calls=%d executed=%d total_tokens=%d schema_tokens=%d elapsed=%s", enabled, count+classifications, len(result.ToolCalls), len(executed), total, schemas, time.Since(start))
		})
	}
}

func TestCapabilityPermissionsAndReload(t *testing.T) {
	a, p := routingFixture(2)
	a.tools.Register(&tool.Tool{Name: "hidden", HiddenFromModel: true})
	a.tools.Register(&tool.Tool{Name: "denied", Permission: tool.PermDeny})
	a.tools.Register(&tool.Tool{Name: "blocked"})
	a.tools.Register(&tool.Tool{Name: "disabled"})
	if err := a.tools.Disable("disabled"); err != nil {
		t.Fatal(err)
	}
	cfg, opts := capabilityFixture(t, "你好", a, LoopConfig{DisabledTools: []string{"blocked"}})
	c := cfg.capabilities
	idx := c.index(a)
	for _, name := range []string{"hidden", "denied", "blocked", "disabled"} {
		if _, ok := idx["tool:"+name]; ok {
			t.Errorf("exposed %s", name)
		}
		if _, err := c.load(idx, "tool", capabilityArgs{IDs: []string{"tool:" + name}}, nil); err == nil {
			t.Errorf("loaded %s", name)
		}
	}
	if _, err := c.find(context.Background(), a, idx, capabilityArgs{Query: "fixture"}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.find(context.Background(), a, idx, capabilityArgs{Query: "fixture"}); err == nil {
		t.Fatal("duplicate")
	}
	for i := 2; i < maxFindCalls; i++ {
		if _, err := c.find(context.Background(), a, idx, capabilityArgs{Query: fmt.Sprintf("empty%d", i)}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.find(context.Background(), a, idx, capabilityArgs{Query: "more"}); err == nil {
		t.Fatal("find limit")
	}
	args := capabilityArgs{IDs: []string{"tool:fixture_000", "tool:fixture_000"}}
	if _, err := c.load(idx, "tool", args, nil); err != nil {
		t.Fatal(err)
	}
	if len(c.pending) != 1 {
		t.Fatal("duplicate load")
	}
	if _, blocked := c.checkCall(a, "fixture_000"); !blocked {
		t.Fatal("used a pending load")
	}
	if _, err := a.chatLoopIteration(context.Background(), nil, opts, false, cfg.turn.Provider); err != nil {
		t.Fatal(err)
	}
	if !toolNamesIn(p.opts.Tools)["fixture_000"] {
		t.Fatal("missing next round")
	}
	if _, blocked := c.checkCall(a, "fixture_000"); blocked {
		t.Fatal("loaded call rejected")
	}
	a.tools.Register(&tool.Tool{Name: "fixture_000", Description: "new version"})
	if _, blocked := c.checkCall(a, "fixture_000"); !blocked {
		t.Fatal("stale version executed")
	}
	if _, err := c.load(c.index(a), "tool", args, nil); err == nil {
		t.Fatal("stale discovery survived replacement")
	}
	if _, err := a.chatLoopIteration(context.Background(), nil, opts, false, cfg.turn.Provider); err != nil {
		t.Fatal(err)
	}
	if toolNamesIn(p.opts.Tools)["fixture_000"] {
		t.Fatal("stale schema")
	}
	child, _ := capabilityFixture(t, "你好", a, LoopConfig{RestrictTools: true, AllowedTools: []string{"capability_find", "tool_load", "fixture_000"}})
	if _, ok := child.capabilities.index(a)["tool:subagent"]; ok {
		t.Fatal("child gained delegation")
	}
	if len(child.capabilities.loaded) != 0 {
		t.Fatal("cross-turn state")
	}
}

func TestCapabilitySkillAndPlugin(t *testing.T) {
	for _, mode := range []string{"false", "true"} {
		t.Run("append="+mode, func(t *testing.T) {
			t.Setenv(appendModeEnv, mode)
			testCapabilitySkillAndPlugin(t)
		})
	}
}

func testCapabilitySkillAndPlugin(t *testing.T) {
	a, p := routingFixture(1)
	a.gateway = tool.NewGateway(a.tools)
	var reads int
	a.tools.Register(&tool.Tool{Name: "skill_read", Handler: func(args map[string]any) (string, error) {
		if args["name"] != "demo" || args["detail"] != "full" || args["action"] != "read" {
			return "", fmt.Errorf("unexpected read")
		}
		reads++
		return "private fixture skill body", nil
	}})
	a.tools.Register(&tool.Tool{Name: "plugin_info"})
	a.tools.Register(&tool.Tool{Name: "demo"})
	a.tools.Register(&tool.Tool{Name: "plugin_demo_task_run", Source: "demo:task", Category: pluginCategory})
	a.skills = []*tool.SkillInfo{{Name: "demo", Available: true, Summary: "simple summary"}, {Name: "off"}}
	g := newPluginRuntime()
	g.bundles = []*plugins.Bundle{{Manifest: plugins.Manifest{Name: "demo", Version: "1"}}, {Manifest: plugins.Manifest{Name: "untrusted"}}}
	g.trusted["demo"] = true
	a.plugins = g
	cfg, opts := capabilityFixture(t, "你好", a, LoopConfig{})
	if _, err := a.chatLoopIteration(context.Background(), nil, opts, false, cfg.turn.Provider); err != nil {
		t.Fatal(err)
	}
	for _, name := range capabilityOperations {
		if !toolNamesIn(p.opts.Tools)[name] {
			t.Fatal(name)
		}
	}
	policy := pluginCallPolicy{Config: cfg}
	run := func(name, args string) string {
		out, err := a.runCapability(context.Background(), policy, name, args, true, nil, "cli")
		if err != nil {
			t.Fatal(err)
		}
		return out.Output
	}
	found := run("capability_find", `{"query":"demo"}`)
	for _, id := range []string{"plugin:demo", "tool:demo", "skill:demo"} {
		if !strings.Contains(found, id) {
			t.Fatal(found)
		}
	}
	if strings.Contains(found, "parameters") || strings.Contains(found, "private fixture") || reads != 0 {
		t.Fatal("discovery expanded content")
	}
	plugin := run("plugin_load", `{"ids":["plugin:demo"],"capability_scope":"tool"}`)
	if !strings.Contains(plugin, "tool:plugin_demo_task_run") || strings.Contains(plugin, "parameters") {
		t.Fatal(plugin)
	}
	if !strings.Contains(run("skill_load", `{"ids":["skill:demo"]}`), "private fixture") {
		t.Fatal("skill not read")
	}
	if !strings.Contains(run("skill_load", `{"ids":["skill:demo"]}`), "already loaded") || reads != 1 {
		t.Fatal("duplicate read")
	}
	for _, id := range []string{"plugin:untrusted", "skill:off"} {
		if _, ok := cfg.capabilities.index(a)[id]; ok {
			t.Fatalf("unexpected %s", id)
		}
	}
	firstDigest := appendSchemaDigest(p.opts.Tools)
	a.plugins = newPluginRuntime()
	if cfg.capabilities.appended {
		if _, err := a.chatLoopIteration(context.Background(), nil, opts, false, cfg.turn.Provider); err != nil {
			t.Fatal(err)
		}
		if digest := appendSchemaDigest(p.opts.Tools); digest == "" || digest != firstDigest {
			t.Fatal("skill/plugin churn changed provider schemas")
		}
	}
	if _, err := a.runCapability(context.Background(), policy, "plugin_load", `{"ids":["plugin:demo"]}`, true, nil, "cli"); err == nil {
		t.Fatal("unloaded plugin still visible")
	}
}
