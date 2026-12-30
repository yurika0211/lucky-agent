package agent

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yurika0211/luckyagent-runtime/config"
	"github.com/yurika0211/luckyagent-runtime/mcpclient"
	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/sandbox"
	"github.com/yurika0211/luckyagent-runtime/session"
	"github.com/yurika0211/luckyagent-runtime/tool"
)

// Only the provider and handlers are fakes. Exercise model request publication,
// ordered dispatch, canonical policy, approval and observation conversion.
type appendPolicyFixture struct {
	a                      *Agent
	sess                   *session.Session
	cfg                    LoopConfig
	messages               []provider.Message
	terminal, gmail, image atomic.Int32
}

func appendPolicyTool(name, key string, calls *atomic.Int32) *tool.Tool {
	return &tool.Tool{
		Name: name, Description: "synthetic " + name, Permission: tool.PermAuto,
		InputSchema: map[string]any{
			"type": "object", "properties": map[string]any{key: map[string]any{"type": "string"}},
			"required": []string{key}, "additionalProperties": false,
		},
		Handler: func(args map[string]any) (string, error) {
			calls.Add(1)
			return name + "=" + args[key].(string), nil
		},
	}
}

func newAppendPolicyFixture(t *testing.T) *appendPolicyFixture {
	t.Helper()
	t.Setenv(appendModeEnv, "1")
	a, _ := routingFixture(1)
	var err error
	a.cfg, err = config.NewManagerWithDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a.gateway = tool.NewGateway(a.tools)
	a.hitl = newHITLGate()
	authorizeTestAgentSandbox(t, a)
	f := &appendPolicyFixture{a: a, sess: session.NewSession("synthetic", t.TempDir()), messages: []provider.Message{{Role: "user", Content: "你好"}}}
	a.tools.Register(appendPolicyTool("terminal", "command", &f.terminal))
	gmail := appendPolicyTool("gmail_lookup", "query", &f.gmail)
	gmail.ParallelSafe = true
	a.tools.Register(gmail)
	a.tools.Register(&tool.Tool{Name: "image", Description: "synthetic image", Permission: tool.PermAuto,
		Parameters: map[string]tool.Param{"action": {Type: "string", Required: true}},
		ContextDetailedHandler: func(_ tool.ExecutionContext, args map[string]any) (tool.ToolCallResult, error) {
			f.image.Add(1)
			return tool.ToolCallResult{Output: "image=" + args["action"].(string), Observations: []tool.Observation{{MimeType: "image/png", ImageData: []byte{1, 2, 3}}}}, nil
		}})
	for _, name := range []string{"restricted_hidden", "restricted_denied", "restricted_turn"} {
		fake := appendPolicyTool(name, "query", &f.gmail)
		fake.HiddenFromModel = name == "restricted_hidden"
		if name == "restricted_denied" {
			fake.Permission = tool.PermDeny
		}
		a.tools.Register(fake)
	}
	snap, err := a.sandboxSnapshot(f.sess)
	if err != nil {
		t.Fatal(err)
	}
	f.cfg, _ = capabilityFixture(t, "你好", a, LoopConfig{
		Sandbox: snap, SessionID: f.sess.ID, DisabledTools: []string{"restricted_turn"},
		BlockedActions: map[string][]string{"image": {"analyze"}},
	})
	f.send(t)
	return f
}

func (f *appendPolicyFixture) send(t *testing.T) {
	t.Helper()
	opts := f.a.buildLoopCallOptions("你好", f.cfg)
	if _, err := f.a.chatLoopIteration(context.Background(), f.messages, opts, false, f.cfg.turn.Provider); err != nil {
		t.Fatal(err)
	}
}

func (f *appendPolicyFixture) run(ctx context.Context, auto bool, calls ...provider.ToolCall) []executedToolCall {
	ctx = withPluginCallPolicy(sandbox.WithSnapshot(ctx, f.cfg.Sandbox), f.cfg, TurnScope{}, "你好")
	return f.a.executeToolCallsOrderedGuardedContext(ctx, calls, auto, f.sess, map[string]int{}, map[string]string{}, 3, true, configuredTurnToolGuard("你好", f.cfg), "cli", "你好")
}

func appendPolicyCall(id, name, args string) provider.ToolCall {
	return provider.ToolCall{ID: id, Name: appendExecuteName, Arguments: `{"id":"tool:` + name + `","arguments":` + args + `}`}
}

func (f *appendPolicyFixture) load(t *testing.T) {
	t.Helper()
	calls := []provider.ToolCall{
		{ID: "load", Name: "tool_load", Arguments: `{"ids":["tool:terminal","tool:gmail_lookup","tool:image"]}`},
		appendPolicyCall("premature", "gmail_lookup", `{"query":"before"}`),
	}
	out := f.run(context.Background(), true, calls...)
	if !json.Valid([]byte(out[0].Result)) || strings.Count(out[0].Result, `"schema":`) != 3 {
		t.Fatalf("load = %s", out[0].Result)
	}
	if !strings.HasPrefix(out[1].Result, "Error:") || f.gmail.Load() != 0 {
		t.Fatalf("same-batch execute = %+v", out[1])
	}
	f.messages = append(f.messages, provider.Message{Role: "assistant", ToolCalls: calls})
	for _, result := range out {
		f.messages = append(f.messages, observedToolMessage("run", result, result.Result))
	}
	f.send(t)
}

func TestAppendPolicyOrderedDispatch(t *testing.T) {
	f := newAppendPolicyFixture(t)
	f.load(t)
	calls := []provider.ToolCall{
		appendPolicyCall("one", "gmail_lookup", `{"query":"first"}`),
		appendPolicyCall("two", "gmail_lookup", `{"query":"second"}`),
		appendPolicyCall("three", "terminal", `{"command":"pwd"}`),
		appendPolicyCall("four", "image", `{"action":"read"}`),
	}
	out := f.run(context.Background(), true, calls...)
	for i, want := range []string{"gmail_lookup=first", "gmail_lookup=second", "terminal=pwd", "image=read"} {
		got := out[i]
		wire := observedToolMessage("run", got, got.Result)
		if got.Index != i || got.ToolCall.Name != strings.Split(want, "=")[0] || got.Result != want || wire.Name != appendExecuteName || wire.ToolCallID != calls[i].ID || wire.Content != want {
			t.Errorf("call %d canonical=%+v wire=%+v", i, got, wire)
		}
	}
	if f.gmail.Load() != 2 || f.terminal.Load() != 1 || f.image.Load() != 1 {
		t.Fatal("unexpected handler counts")
	}
	obs := appendLatestComputerObservation(nil, out)
	if len(obs) != 1 || obs[0].Content != "[Loaded image]" || len(obs[0].ContentParts) != 1 || obs[0].ContentParts[0].Image == nil || obs[0].ContentParts[0].Image.URL != "data:image/png;base64,AQID" {
		t.Fatalf("image observation = %+v", obs)
	}
}

func TestAppendPolicyRejectsUnloadedAndInvalid(t *testing.T) {
	f := newAppendPolicyFixture(t)
	ctx := context.Background()
	restricted := []string{"restricted_hidden", "restricted_denied", "restricted_turn", "restricted_unknown"}
	found := f.run(ctx, true, provider.ToolCall{ID: "find", Name: "capability_find", Arguments: `{"query":"restricted","type":"tool"}`})[0]
	if !json.Valid([]byte(found.Result)) || strings.Contains(found.Result, "restricted_") {
		t.Fatalf("restricted candidates = %s", found.Result)
	}
	for _, name := range restricted {
		out := f.run(ctx, true, provider.ToolCall{ID: "load", Name: "tool_load", Arguments: `{"ids":["tool:` + name + `"]}`})
		if !strings.HasPrefix(out[0].Result, "Error:") || strings.Contains(out[0].Result, "synthetic") {
			t.Errorf("load %s: %s", name, out[0].Result)
		}
	}
	f.load(t)
	valid := appendPolicyCall("valid", "gmail_lookup", `{"query":"hello"}`)
	calls := []provider.ToolCall{
		{ID: "direct", Name: "gmail_lookup", Arguments: `{"query":"direct"}`},
		{ID: "untyped", Name: appendExecuteName, Arguments: `{"id":"gmail_lookup","arguments":{"query":"bad"}}`},
		{ID: "extra", Name: appendExecuteName, Arguments: `{"id":"tool:gmail_lookup","arguments":{"query":"bad"},"autoApprove":true}`},
		appendPolicyCall("null", "gmail_lookup", `null`),
		appendPolicyCall("missing", "gmail_lookup", `{}`),
		appendPolicyCall("type", "gmail_lookup", `{"query":42}`),
		appendPolicyCall("unknown", "gmail_lookup", `{"query":"bad","extra":true}`),
		appendPolicyCall("action", "image", `{"action":"analyze"}`),
	}
	for _, name := range restricted {
		calls = append(calls, appendPolicyCall(name, name, `{"query":"hello"}`))
	}
	for i, res := range f.run(ctx, true, calls...) {
		prefix := "Error:"
		if calls[i].ID == "action" {
			prefix = "Blocked by tool execution guard:"
		}
		if !strings.HasPrefix(res.Result, prefix) {
			t.Errorf("%s: %s", calls[i].ID, res.Result)
		}
	}
	original := f.sess
	f.sess = session.NewSession("other", t.TempDir())
	if got := f.run(ctx, true, valid)[0]; !strings.HasPrefix(got.Result, "Error:") {
		t.Errorf("cross-session execute = %+v", got)
	}
	f.sess = original
	f.a.tools.Register(appendPolicyTool("gmail_lookup", "query", &f.gmail))
	if got := f.run(ctx, true, valid)[0]; !strings.HasPrefix(got.Result, "Error:") {
		t.Errorf("stale generation = %+v", got)
	}
	if f.gmail.Load() != 0 || f.image.Load() != 0 {
		t.Fatal("invalid call reached handler")
	}
}

func TestAppendPolicyRequiresCurrentLoadResult(t *testing.T) {
	f := newAppendPolicyFixture(t)
	f.load(t)
	history := append([]provider.Message(nil), f.messages...)
	valid := appendPolicyCall("check", "gmail_lookup", `{"query":"hello"}`)
	checkBlocked := func(reason string, prepares bool) {
		t.Helper()
		f.send(t)
		got := f.run(context.Background(), true, valid)[0]
		if got.schemaQueued != prepares || !got.guardDenied || (prepares && !isAppendResult(got.Result)) || (!prepares && !strings.HasPrefix(got.Result, "Error:")) || f.gmail.Load() != 0 {
			t.Fatalf("%s authorized execution: %+v", reason, got)
		}
	}
	// Same call ID, but a compacted body no longer presents the schema.
	f.messages[2].Content = "[compacted]"
	checkBlocked("compacted result", true)
	f.messages = history[:1]
	checkBlocked("dropped result", false)
	// Even an exact copy in the next turn cannot carry execution authority.
	f.cfg, _ = capabilityFixture(t, "你好", f.a, LoopConfig{Sandbox: f.cfg.Sandbox, SessionID: f.sess.ID})
	f.messages = history
	checkBlocked("previous turn", true)
}

func TestAppendPolicyCanonicalApproval(t *testing.T) {
	for _, decision := range []string{"deny", "allow", "replace-before-allow"} {
		t.Run(decision, func(t *testing.T) {
			f := newAppendPolicyFixture(t)
			cold := appendPolicyCall("cold", "terminal", `{"command":"never replay"}`)
			prep := f.run(context.Background(), false, cold)[0]
			if !prep.schemaQueued || f.terminal.Load() != 0 {
				t.Fatal("expected unexecuted preparation")
			}
			f.messages = append(f.messages, provider.Message{Role: "assistant", ToolCalls: []provider.ToolCall{cold}}, liveToolPromptMessage("run", prep, true, nil, nil))
			f.send(t)
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			var requests atomic.Int32
			ctx = withHITLEmitter(ctx, func(e ChatEvent) {
				if e.Type != ChatEventApprovalRequired || e.Approval == nil {
					return
				}
				requests.Add(1)
				p := e.Approval
				if p.Tool != "terminal" || p.SessionID != f.sess.ID || p.RequestID == "" {
					t.Errorf("wrong approval: %+v", p)
				}
				reply := decision
				if decision == "replace-before-allow" {
					// Same schema and name, but a different registration than the user approved.
					f.a.tools.Register(appendPolicyTool("terminal", "command", &f.terminal))
					reply = "allow"
				}
				if _, err := f.a.hitl.Resolve(p.RequestID, reply, ""); err != nil {
					t.Error(err)
				}
			})
			got := f.run(ctx, false, appendPolicyCall("approval", "terminal", `{"command":"pwd"}`))[0]
			if requests.Load() != 1 || ctx.Err() != nil {
				t.Fatalf("approval requests=%d output=%s", requests.Load(), got.Result)
			}
			if decision == "allow" {
				if f.terminal.Load() != 1 || got.Result != "terminal=pwd" {
					t.Fatalf("approved call = %+v", got)
				}
			} else if f.terminal.Load() != 0 || !strings.HasPrefix(got.Result, "Error:") || (decision == "deny" && !strings.Contains(got.Result, "denied")) {
				t.Fatalf("rejected call = %+v", got)
			}
		})
	}
}

func TestAppendPolicyGmailMCP(t *testing.T) {
	f := newAppendPolicyFixture(t)
	var calls atomic.Int32
	ref := mcpclient.ToolRef{Server: "gmail", Name: "search", Generation: 1}
	adapter := tool.NewMCPAdapter(f.a.tools, syntheticMCP(func(_ context.Context, got mcpclient.ToolRef, args map[string]any) (mcpclient.CallResult, error) {
		calls.Add(1)
		if args["query"] == "fail" {
			return mcpclient.CallResult{}, mcpclient.ErrClosed
		}
		if got != ref || args["query"] != "synthetic" {
			t.Errorf("unexpected MCP dispatch: %+v %v", got, args)
		}
		return mcpclient.CallResult{StructuredContent: json.RawMessage(`{"matches":1}`)}, nil
	}))
	descriptor := mcpclient.ToolDescriptor{Ref: ref, Description: "Synthetic Gmail search",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}},"required":["query"]}`)}
	if err := adapter.Sync([]mcpclient.ToolDescriptor{descriptor}); err != nil {
		t.Fatal(err)
	}
	name := tool.MCPToolName(ref.Server, ref.Name)
	ctx := context.Background()
	find := provider.ToolCall{ID: "find", Name: "capability_find", Arguments: `{"type":"tool","query":"gmail"}`}
	hits := f.run(ctx, true, find)[0]
	if !strings.Contains(hits.Result, "tool:"+name) {
		t.Fatalf("MCP discovery = %s", hits.Result)
	}
	load := provider.ToolCall{ID: "load", Name: "tool_load", Arguments: `{"ids":["tool:` + name + `"]}`}
	result := f.run(ctx, true, load)[0]
	if !isAppendResult(result.Result) {
		t.Fatalf("MCP load = %s", result.Result)
	}
	for _, r := range []executedToolCall{hits, result} {
		f.messages = append(f.messages, provider.Message{Role: "assistant", ToolCalls: []provider.ToolCall{r.ToolCall}}, observedToolMessage("run", r, r.Result))
	}
	f.send(t)
	query := appendPolicyCall("search", name, `{"query":"synthetic"}`)
	out := f.run(ctx, true, query)[0]
	if out.ToolCall.Name != name || !strings.Contains(out.Result, "matches") || calls.Load() != 1 {
		t.Fatalf("MCP result = %+v", out)
	}
	failed := f.run(ctx, true, appendPolicyCall("failed", name, `{"query":"fail"}`))[0]
	if failed.schemaQueued || calls.Load() != 2 || !strings.HasPrefix(failed.Result, "Error:") {
		t.Fatal("MCP failure converted to preparation or replayed")
	}
	descriptor.Ref.Generation++
	if err := adapter.Sync([]mcpclient.ToolDescriptor{descriptor}); err != nil {
		t.Fatal(err)
	}
	query.ID = "stale"
	if res := f.run(ctx, true, query)[0]; !strings.HasPrefix(res.Result, "Error:") || calls.Load() != 2 {
		t.Fatalf("stale MCP call executed: %+v", res)
	}
}

func TestAppendRepairReceiptAndLimits(t *testing.T) {
	ctx := context.Background()
	for _, scenario := range []string{"load_budget", "search_budget", "hidden", "unknown", "disabled", "changed_after_send", "parallel", "cold_and_warm"} {
		t.Run(scenario, func(t *testing.T) {
			f := newAppendPolicyFixture(t)
			c := f.cfg.capabilities
			name := "terminal"
			switch scenario {
			case "load_budget":
				c.loadsUsed = maxLoadCalls
			case "search_budget":
				c.searchesUsed = maxFindCalls
			case "hidden":
				name = "restricted_hidden"
			case "unknown":
				name = "restricted_unknown"
			case "disabled":
				name = "restricted_turn"
			case "changed_after_send":
				f.a.tools.Register(appendPolicyTool("terminal", "command", &f.terminal))
			}
			call := appendPolicyCall("cold", name, `{"command":"never replay"}`)
			batch := []provider.ToolCall{call}
			if scenario == "parallel" {
				batch = append(batch, appendPolicyCall("duplicate", name, `{"command":"also ignored"}`))
			}
			out := f.run(ctx, true, batch...)
			if f.terminal.Load() != 0 {
				t.Fatal("original arguments dispatched")
			}
			if scenario != "cold_and_warm" {
				for _, result := range out {
					if result.schemaQueued || !result.guardDenied || isAppendResult(result.Result) {
						t.Fatal("unexpected schema exposure")
					}
				}
				return
			}
			msg := observedToolMessage("run", out[0], out[0].Result)
			if !out[0].schemaQueued || msg.Status != ToolStatusSchemaQueued || !isAppendResult(msg.Content) || strings.Contains(msg.Content, "never replay") {
				t.Fatal("missing safe preparation result")
			}
			fresh := appendPolicyCall("fresh", name, `{"command":"echo accepted"}`)
			if r := f.run(ctx, true, fresh)[0]; !r.guardDenied || r.schemaQueued {
				t.Fatal("receipt promoted before provider request")
			}
			f.messages = append(f.messages, provider.Message{Role: "assistant", ToolCalls: batch}, msg)
			f.send(t)
			if r := f.run(ctx, true, call)[0]; !r.guardDenied {
				t.Fatal("reused original call ID")
			}
			if r := f.run(ctx, true, fresh)[0]; r.guardDenied || r.Result != "terminal=echo accepted" || f.terminal.Load() != 1 {
				t.Fatal("fresh call failed")
			}
			f.messages = f.messages[:1]
			f.send(t)
			if r := f.run(ctx, true, appendPolicyCall("evicted", name, `{"command":"no"}`))[0]; r.schemaQueued || !r.guardDenied || f.terminal.Load() != 1 {
				t.Fatal("repeated repair or execution after eviction")
			}
		})
	}
}

func TestAppendRepairRejectsImpersonatedReceipt(t *testing.T) {
	for _, tamper := range []string{"status", "name", "id", "body", "generation"} {
		t.Run(tamper, func(t *testing.T) {
			f := newAppendPolicyFixture(t)
			cold := appendPolicyCall("cold", "terminal", `{"command":"ignored"}`)
			prep := f.run(context.Background(), true, cold)[0]
			msg := observedToolMessage("run", prep, prep.Result)
			switch tamper {
			case "status":
				msg.Status = "ok"
			case "name":
				msg.Name = "tool_load"
			case "id":
				msg.ToolCallID = "other"
			case "body":
				msg.Content += " "
			case "generation":
				f.a.tools.Register(appendPolicyTool("terminal", "command", &f.terminal))
			}
			f.messages = append(f.messages, provider.Message{Role: "assistant", ToolCalls: []provider.ToolCall{cold}}, msg)
			f.send(t)
			out := f.run(context.Background(), true, appendPolicyCall("fresh", "terminal", `{"command":"no"}`))[0]
			if !out.guardDenied || out.schemaQueued || f.terminal.Load() != 0 {
				t.Fatal("accepted a stale or forged receipt")
			}
		})
	}
}
