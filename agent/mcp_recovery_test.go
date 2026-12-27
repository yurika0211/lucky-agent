package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/yurika0211/luckyagent-tools/autonomy"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yurika0211/luckyagent-runtime/config"
	"github.com/yurika0211/luckyagent-runtime/mcpclient"
	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/session"
	"github.com/yurika0211/luckyagent-runtime/tool"
)

type syntheticMCP func(context.Context, mcpclient.ToolRef, map[string]any) (mcpclient.CallResult, error)

func (s syntheticMCP) CallTool(ctx context.Context, ref mcpclient.ToolRef, args map[string]any) (mcpclient.CallResult, error) {
	return s(ctx, ref, args)
}

func syntheticCatalog(generation uint64) []mcpclient.ToolDescriptor {
	var list []mcpclient.ToolDescriptor
	for _, name := range []string{"apply", "inspect"} {
		list = append(list, mcpclient.ToolDescriptor{Ref: mcpclient.ToolRef{Server: "fixture", Name: name, Generation: generation}, Description: "Synthetic " + name, InputSchema: json.RawMessage(`{"type":"object","properties":{"value":{"type":"string"}}}`)})
	}
	return list
}

func TestMCPRecoveryRunLoop(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprint(enabled), func(t *testing.T) {
			t.Setenv(capabilityRoutingEnv, fmt.Sprint(enabled))
			t.Setenv(toolIntentGatingEnv, "off")
			a, p := routingFixture(1)
			var err error
			a.cfg, err = config.NewManagerWithDir(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			a.gateway = tool.NewGateway(a.tools)
			authorizeTestAgentSandbox(t, a)
			write, inspect := tool.MCPToolName("fixture", "apply"), tool.MCPToolName("fixture", "inspect")
			var attempts, effects, reads atomic.Int32
			release, completed := make(chan struct{}), make(chan struct{})
			defer func() {
				select {
				case <-release:
				default:
					close(release)
				}
			}()
			adapter := tool.NewMCPAdapter(a.tools, syntheticMCP(func(ctx context.Context, ref mcpclient.ToolRef, args map[string]any) (mcpclient.CallResult, error) {
				if ref.Name == "inspect" {
					reads.Add(1)
					return mcpclient.CallResult{StructuredContent: json.RawMessage(`{"verified":true}`)}, nil
				}
				if attempts.Add(1) == 1 {
					go func() { <-release; effects.Add(1); close(completed) }()
					return mcpclient.CallResult{}, fmt.Errorf("marker-server: %w", context.DeadlineExceeded)
				}
				effects.Add(1)
				return mcpclient.CallResult{}, nil
			}))
			if err := adapter.Sync(syntheticCatalog(1)); err != nil {
				t.Fatal(err)
			}
			step := 0
			firstFeedback := ""
			p.chat = func(messages []provider.Message, opts provider.CallOptions) (*provider.Response, error) {
				if len(opts.Tools) == 0 && step == 0 {
					return &provider.Response{Content: `{"profile":"tool_task","confidence":0.95}`}, nil
				}
				step++
				if step == 2 {
					firstFeedback = messages[len(messages)-1].Content
					close(release)
					<-completed
				}
				if step > 3 {
					return &provider.Response{Content: "verified through inspection", FinishReason: "stop"}, nil
				}
				name := write
				if step == 3 {
					name = inspect
				}
				if !toolNamesIn(opts.Tools)[name] {
					return nil, fmt.Errorf("round %d lacks required schema", step)
				}
				return &provider.Response{ToolCalls: []provider.ToolCall{{ID: fmt.Sprintf("op-%d", step), Name: name, Arguments: `{"value":"marker-input"}`}}}, nil
			}
			cfg := phase1LoopConfig("native")
			cfg.AutoApprove = true
			cfg.MaxIterations = 10
			cfg.ToolOnlyIterationLimit = 8
			_, err = a.RunLoop(context.Background(), "请使用 "+write+" 和 "+inspect, cfg)
			if err != nil {
				t.Fatal(err)
			}
			if attempts.Load() != 1 || effects.Load() != 1 || reads.Load() != 1 {
				t.Fatalf("calls=%d effects=%d reads=%d", attempts.Load(), effects.Load(), reads.Load())
			}
			if strings.Contains(firstFeedback, "marker-server") || !strings.Contains(firstFeedback, "unknown") {
				t.Fatalf("unsafe failure feedback %q", firstFeedback)
			}
		})
	}
}

func TestMCPRecoveryCatalog(t *testing.T) {
	a, p := routingFixture(1)
	a.gateway = tool.NewGateway(a.tools)
	writes, reads := 0, 0
	adapter := tool.NewMCPAdapter(a.tools, syntheticMCP(func(_ context.Context, ref mcpclient.ToolRef, _ map[string]any) (mcpclient.CallResult, error) {
		if ref.Name == "apply" {
			writes++
			return mcpclient.CallResult{}, context.DeadlineExceeded
		}
		reads++
		return mcpclient.CallResult{StructuredContent: json.RawMessage(`{"count":1}`)}, nil
	}))
	if err := adapter.Sync(syntheticCatalog(1)); err != nil {
		t.Fatal(err)
	}
	write, inspect := tool.MCPToolName("fixture", "apply"), tool.MCPToolName("fixture", "inspect")
	cfg, base := capabilityFixture(t, "你好", a, LoopConfig{})
	c := cfg.capabilities
	ctx := withPluginCallPolicy(context.Background(), cfg, TurnScope{}, "synthetic")
	send := func() {
		t.Helper()
		if _, err := a.chatLoopIteration(ctx, nil, base, false, cfg.turn.Provider); err != nil {
			t.Fatal(err)
		}
	}
	call := func(name string) error {
		_, err := a.executeToolWithSessionDetailedContext(ctx, name, `{"value":"changed"}`, true, nil)
		return err
	}
	find := func(name string) {
		t.Helper()
		limit := 1
		if _, err := c.find(ctx, a, c.index(a), capabilityArgs{Query: name, Kind: "tool", Limit: &limit}); err != nil {
			t.Fatal(err)
		}
	}
	load := func(name string) error {
		_, err := c.load(c.index(a), "tool", capabilityArgs{IDs: []string{"tool:" + name}}, nil)
		return err
	}
	send()
	find(write)
	if err := load(write); err != nil {
		t.Fatal(err)
	}
	if err := call(write); err == nil || writes != 0 {
		t.Fatal("queued schema executed")
	}
	send()
	if !toolNamesIn(p.opts.Tools)[write] {
		t.Fatal("write was never selected")
	}
	if err := call(write); !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, errMCPUnknown) {
		t.Fatal(err)
	}
	trace := c.mcp.trace(write, nil)
	if trace == nil || !trace.unknown || trace.id == 0 {
		t.Fatal("missing correlation")
	}
	// Simulate a schema being pruned at the final request boundary.
	c.recordSent(provider.CallOptions{})
	if msg, blocked := c.checkCall(a, write); !blocked || !strings.Contains(msg, "unknown") || strings.Contains(msg, "capability_find") {
		t.Fatal("trimmed schema allowed")
	}
	if err := load(write); err != nil {
		t.Fatal(err)
	}
	send()
	if err := call(write); !errors.Is(err, errMCPUnknown) {
		t.Fatal("load cleared uncertain outcome", err)
	}
	find(inspect)
	if err := load(inspect); err != nil {
		t.Fatal(err)
	}
	send()
	bad := syntheticCatalog(2)
	bad[0].InputSchema = json.RawMessage("invalid")
	if err := adapter.Sync(bad); err == nil {
		t.Fatal("bad candidate accepted")
	}
	if err := call(inspect); err != nil || reads != 1 {
		t.Fatal("rollback lost old generation", err)
	}
	if err := adapter.Sync(syntheticCatalog(2)); err != nil {
		t.Fatal(err)
	}
	if _, blocked := c.checkCall(a, inspect); !blocked {
		t.Fatal("stale request accepted")
	}
	if err := load(inspect); err == nil {
		t.Fatal("stale discovery accepted")
	}
	if _, err := c.load(c.index(a), "skill", capabilityArgs{IDs: []string{"tool:" + inspect}}, nil); err == nil {
		t.Fatal("wrong loader accepted")
	}
	send()
	for _, name := range []string{write, inspect} {
		find(name)
		if err := load(name); err != nil {
			t.Fatal(err)
		}
	}
	if err := call(inspect); err == nil || reads != 1 {
		t.Fatal("not sent yet")
	}
	send()
	if err := call(write); !errors.Is(err, errMCPUnknown) || writes != 1 || trace != c.mcp.trace(write, nil) {
		t.Fatal("replayed across generation", err)
	}
	if err := call(inspect); err != nil || reads != 2 {
		t.Fatal("authorized inspection blocked", err)
	}
	if err := a.tools.Disable(inspect); err != nil {
		t.Fatal(err)
	}
	if err := load(inspect); err == nil || strings.Contains(err.Error(), inspect) {
		t.Fatal("revocation not hidden")
	}
	if _, ok := c.index(a)["tool:"+inspect]; ok {
		t.Fatal("revoked tool listed")
	}
	if err := call(inspect); err == nil || reads != 2 {
		t.Fatal("revoked call admitted")
	}
	for c.loadsUsed < maxLoadCalls {
		if err := load(write); err != nil {
			t.Fatal(err)
		}
	}
	if err := load(write); err == nil {
		t.Fatal("load budget ignored")
	}
	if _, err := c.find(ctx, a, c.index(a), capabilityArgs{Query: "new"}); err == nil {
		t.Fatal("find loop after load exhaustion")
	}
	send()
	names := toolNamesIn(p.opts.Tools)
	if names["capability_find"] || names["tool_load"] || names[inspect] {
		t.Fatal("exhausted loaders or revoked capability offered")
	}
}

func TestMCPRecoveryParentAndClassification(t *testing.T) {
	a, _ := routingFixture(1)
	a.gateway = tool.NewGateway(a.tools)
	entered, resume := make(chan struct{}), make(chan struct{})
	var attempts atomic.Int32
	adapter := tool.NewMCPAdapter(a.tools, syntheticMCP(func(ctx context.Context, ref mcpclient.ToolRef, _ map[string]any) (mcpclient.CallResult, error) {
		switch attempts.Add(1) {
		case 1:
			return mcpclient.CallResult{}, mcpclient.ErrStaleTool
		case 2:
			return mcpclient.CallResult{IsError: true, StructuredContent: json.RawMessage(`{"error":"marker-private"}`)}, nil
		case 3:
			close(entered)
			<-resume
			return mcpclient.CallResult{}, fmt.Errorf("marker-private: %w", ctx.Err())
		default:
			return mcpclient.CallResult{}, nil
		}
	}))
	if err := adapter.Sync(syntheticCatalog(1)); err != nil {
		t.Fatal(err)
	}
	name := tool.MCPToolName("fixture", "apply")
	cfg, base := capabilityFixture(t, "请使用 "+name, a, LoopConfig{})
	if _, err := a.chatLoopIteration(context.Background(), nil, base, false, cfg.turn.Provider); err != nil {
		t.Fatal(err)
	}
	ctx := withPluginCallPolicy(context.Background(), cfg, TurnScope{}, "synthetic")
	call := func(ctx context.Context) error {
		_, err := a.executeToolWithSessionDetailedContext(ctx, name, "{}", true, nil)
		return err
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := call(canceled); !errors.Is(err, context.Canceled) || attempts.Load() != 0 {
		t.Fatal("canceled before dispatch", err)
	}
	if err := call(ctx); !errors.Is(err, errMCPUnavailable) {
		t.Fatal("stale was not identified", err)
	}
	if err := call(ctx); !errors.Is(err, errMCPFailed) || strings.Contains(err.Error(), "marker") {
		t.Fatal("remote error misclassified", err)
	}
	parent, stop := context.WithCancel(ctx)
	defer stop()
	result := make(chan error, 1)
	go func() { result <- call(parent) }()
	select {
	case <-entered:
	case err := <-result:
		t.Fatal("not dispatched", err)
	case <-time.After(4 * time.Second):
		t.Fatal("dispatch timeout")
	}
	stop()
	duplicate := call(ctx)
	close(resume)
	if !errors.Is(duplicate, errMCPUnavailable) {
		t.Fatal("concurrent duplicate", duplicate)
	}
	if err := <-result; !errors.Is(err, context.Canceled) || !errors.Is(err, errMCPUnknown) || strings.Contains(err.Error(), "marker") {
		t.Fatal("lost cancellation", err)
	}
	if err := call(ctx); !errors.Is(err, errMCPUnknown) || attempts.Load() != 3 {
		t.Fatal("replayed after cancellation", err)
	}
	fresh, base := capabilityFixture(t, "请使用 "+name, a, LoopConfig{})
	if _, err := a.chatLoopIteration(context.Background(), nil, base, false, fresh.turn.Provider); err != nil {
		t.Fatal(err)
	}
	if err := call(withPluginCallPolicy(context.Background(), fresh, TurnScope{}, "new request")); err != nil || attempts.Load() != 4 {
		t.Fatal("cross-turn state", err)
	}
	calls := []provider.ToolCall{{Name: name, Arguments: `{"value":"marker"}`}}
	if strings.Contains(formatToolCallsForLog(calls), "marker") || toolCallNamesForLog(calls)[0] != "mcp" {
		t.Fatal("MCP details exposed")
	}
}

func TestMCPRecoveryDurableReplay(t *testing.T) {
	cp := pendingCheckpoint()
	name := tool.MCPToolName("fixture", "apply")
	cp.Pending[0].Call.Name = name
	cp.Messages[1].ToolCalls[0].Name = name
	a, sess, q, task, cfg := durableHarness(t, cp)
	t.Cleanup(func() {
		if err := a.sessions.Close(); err != nil {
			t.Error(err)
		}
	})
	effects := 0
	adapter := tool.NewMCPAdapter(a.tools, syntheticMCP(func(context.Context, mcpclient.ToolRef, map[string]any) (mcpclient.CallResult, error) {
		effects++
		return mcpclient.CallResult{}, errors.New("marker-disconnected")
	}))
	if err := adapter.Sync(syntheticCatalog(1)); err != nil {
		t.Fatal(err)
	}
	run := func() {
		t.Helper()
		_, err := a.RunLoopWithSession(context.Background(), sess, "perform requested operation", cfg)
		if !errors.Is(err, autonomy.ErrBlocked) || strings.Contains(err.Error(), "marker") || effects != 1 {
			t.Fatalf("effects=%d err=%v", effects, err)
		}
		got, _ := q.Get(task.ID)
		if len(got.Operations) != 1 || got.Operations[0].State != "started" {
			t.Fatal("unknown marked completed")
		}
	}
	run()
	q = resumeDurableQueue(t, q, &cfg)
	if err := adapter.Sync(syntheticCatalog(2)); err != nil {
		t.Fatal(err)
	}
	run()
}

func TestMCPRecoveryStream(t *testing.T) {
	for _, mode := range []string{"native", "simulated"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv(capabilityRoutingEnv, "true")
			a, _ := routingFixture(1)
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
			name := tool.MCPToolName("fixture", "apply")
			var attempts atomic.Int32
			adapter := tool.NewMCPAdapter(a.tools, syntheticMCP(func(context.Context, mcpclient.ToolRef, map[string]any) (mcpclient.CallResult, error) {
				attempts.Add(1)
				return mcpclient.CallResult{}, context.DeadlineExceeded
			}))
			if err := adapter.Sync(syntheticCatalog(1)); err != nil {
				t.Fatal(err)
			}
			probe.script = func(_ int, messages []provider.Message) (*provider.Response, error) {
				n := 0
				for _, m := range messages {
					if m.Role == "tool" {
						if !strings.Contains(m.Content, "unknown") {
							return nil, errors.New("missing uncertainty notice")
						}
						n++
					}
				}
				if n >= 2 {
					return &provider.Response{Content: "outcome unconfirmed", FinishReason: "stop"}, nil
				}
				return &provider.Response{ToolCalls: []provider.ToolCall{{ID: fmt.Sprintf("op-%d", n), Name: name, Arguments: "{}"}}}, nil
			}
			cfg := phase1LoopConfig(mode)
			cfg.MaxIterations = 6
			cfg.AutoApprove = true
			events, err := a.ChatWithSessionStreamForSession(context.Background(), session.NewSession("synthetic", t.TempDir()), TextUserTurnInput("请使用 "+name), cfg)
			if err != nil {
				t.Fatal(err)
			}
			var done string
			for ev := range events {
				switch ev.Type {
				case ChatEventError:
					t.Fatal(ev.Err)
				case ChatEventDone:
					done = ev.Content
				}
			}
			if done != "outcome unconfirmed" || attempts.Load() != 1 {
				t.Fatalf("response %q, attempts %d", done, attempts.Load())
			}
		})
	}
}

func TestMCPRecoveryLegacyStaleSchema(t *testing.T) {
	t.Setenv(capabilityRoutingEnv, "false")
	t.Setenv(toolIntentGatingEnv, "off")
	a, p := routingFixture(1)
	a.gateway = tool.NewGateway(a.tools)
	var n int
	adapter := tool.NewMCPAdapter(a.tools, syntheticMCP(func(context.Context, mcpclient.ToolRef, map[string]any) (mcpclient.CallResult, error) {
		n++
		return mcpclient.CallResult{}, nil
	}))
	if err := adapter.Sync(syntheticCatalog(1)); err != nil {
		t.Fatal(err)
	}
	name := tool.MCPToolName("fixture", "inspect")
	cfg := LoopConfig{turn: &TurnContext{Provider: a.providerSnapshotForTurn(name)}}
	a.applyIntentToolGating(&cfg, name)
	base := a.buildLoopCallOptions(name, cfg)
	ctx := withPluginCallPolicy(context.Background(), cfg, TurnScope{}, name)
	send := func() {
		if _, err := a.chatLoopIteration(ctx, nil, base, false, cfg.turn.Provider); err != nil {
			t.Fatal(err)
		}
		if !toolNamesIn(p.opts.Tools)[name] {
			t.Fatal("no schema")
		}
	}
	send()
	if err := adapter.Sync(syntheticCatalog(2)); err != nil {
		t.Fatal(err)
	}
	// The legacy loop reuses its original schemas for later model calls.
	send()
	if _, err := a.executeToolWithSessionDetailedContext(ctx, name, "{}", true, nil); !errors.Is(err, errMCPUnavailable) || n != 0 {
		t.Fatalf("rebound a stale schema: calls=%d err=%v", n, err)
	}
}
