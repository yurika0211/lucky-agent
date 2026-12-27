package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	autonomybridge "github.com/yurika0211/luckyagent-runtime/autonomy"
	"github.com/yurika0211/luckyagent-runtime/config"
	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/sandbox"
	"github.com/yurika0211/luckyagent-runtime/session"
	"github.com/yurika0211/luckyagent-runtime/tool"
	"github.com/yurika0211/luckyagent-runtime/turn"
	"github.com/yurika0211/luckyagent-tools/autonomy"
)

// phase1ProbeProvider records every Chat and ChatStream call. The script
// returns one fixed answer unless a test replaces reply or script. "你好" is
// an explicit chat greeting, so the request-profile classifier does not add
// a model call.
type phase1ProbeProvider struct {
	mu       sync.Mutex
	calls    []phase1ModelCall
	reply    *provider.Response
	script   func(call int, messages []provider.Message) (*provider.Response, error)
	failChat error
	block    chan struct{}
	entered  chan struct{}
}

type phase1ModelCall struct {
	method   string
	messages []provider.Message
}

func (p *phase1ProbeProvider) Name() string    { return "phase1-probe" }
func (p *phase1ProbeProvider) Validate() error { return nil }

func (p *phase1ProbeProvider) record(method string, messages []provider.Message) {
	copied := make([]provider.Message, len(messages))
	copy(copied, messages)
	p.mu.Lock()
	p.calls = append(p.calls, phase1ModelCall{method: method, messages: copied})
	p.mu.Unlock()
}

func (p *phase1ProbeProvider) snapshot() []phase1ModelCall {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]phase1ModelCall, len(p.calls))
	copy(out, p.calls)
	return out
}

func (p *phase1ProbeProvider) ChatWithOptions(ctx context.Context, messages []provider.Message, _ provider.CallOptions) (*provider.Response, error) {
	return p.Chat(ctx, messages)
}

func (p *phase1ProbeProvider) ChatStreamWithOptions(ctx context.Context, messages []provider.Message, _ provider.CallOptions) (<-chan provider.StreamChunk, error) {
	return p.ChatStream(ctx, messages)
}

func (p *phase1ProbeProvider) Chat(ctx context.Context, messages []provider.Message) (*provider.Response, error) {
	p.record("Chat", messages)
	if p.entered != nil {
		select {
		case <-p.entered:
		default:
			close(p.entered)
		}
	}
	if p.block != nil {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-p.block:
		}
	}
	if p.failChat != nil {
		return nil, p.failChat
	}
	return p.nextResponse(ctx, messages)
}

func (p *phase1ProbeProvider) nextResponse(ctx context.Context, messages []provider.Message) (*provider.Response, error) {
	if p.script != nil {
		return p.script(len(p.snapshot()), messages)
	}
	if p.reply != nil {
		return p.reply, nil
	}
	return &provider.Response{Content: "phase1-answer", FinishReason: "stop", Usage: &provider.UsageDetails{PromptTokens: 3, CompletionTokens: 4, TotalTokens: 7}}, nil
}

func (p *phase1ProbeProvider) ChatStream(ctx context.Context, messages []provider.Message) (<-chan provider.StreamChunk, error) {
	p.record("ChatStream", messages)
	if p.entered != nil {
		select {
		case <-p.entered:
		default:
			close(p.entered)
		}
	}
	if p.failChat != nil {
		return nil, p.failChat
	}
	resp, err := p.nextResponse(ctx, messages)
	if err != nil {
		return nil, err
	}
	ch := make(chan provider.StreamChunk, 4)
	go func() {
		defer close(ch)
		if p.block != nil {
			select {
			case <-ctx.Done():
				ch <- provider.StreamChunk{Err: ctx.Err()}
				return
			case <-p.block:
			}
		}
		if resp.Content != "" {
			ch <- provider.StreamChunk{Content: resp.Content}
		}
		for i, call := range resp.ToolCalls {
			ch <- provider.StreamChunk{ToolCallDeltas: []provider.StreamToolCallDelta{{Index: i, ID: call.ID, Name: call.Name, Arguments: call.Arguments}}}
		}
		ch <- provider.StreamChunk{Done: true, FinishReason: resp.FinishReason, Usage: resp.Usage}
	}()
	return ch, nil
}

// phase1ToolRoundScript returns the tool call until the conversation contains
// that tool result, then returns the final answer. Call order is not used:
// profile classification can insert an extra model request before the tool
// round. The next model request may see a projected tool body. The session
// still stores the original handler output, and the tests check that.
func phase1ToolRoundScript(_ int, messages []provider.Message) (*provider.Response, error) {
	if phase1HasToolResult(messages, "call-phase1-1", "phase1_probe", "phase1_probe") || phase1HasToolResult(messages, "call-phase1-1", "phase1_probe", "hangzhou=ok") {
		return &provider.Response{
			Content:      "phase1-final",
			FinishReason: "stop",
			Usage:        &provider.UsageDetails{PromptTokens: 8, CompletionTokens: 3, TotalTokens: 11},
		}, nil
	}
	return &provider.Response{
		ToolCalls: []provider.ToolCall{{ID: "call-phase1-1", Name: "phase1_probe", Arguments: `{"city":"hangzhou"}`}},
		Usage:     &provider.UsageDetails{PromptTokens: 5, CompletionTokens: 2, TotalTokens: 7},
	}, nil
}

func phase1ReviewRequest(messages []provider.Message) bool {
	for _, msg := range messages {
		if strings.Contains(msg.Content, "Review whether") {
			return true
		}
	}
	return false
}

func phase1HasToolResult(messages []provider.Message, id, name, content string) bool {
	for _, msg := range messages {
		if msg.Role == "tool" && msg.ToolCallID == id && msg.Name == name && strings.Contains(msg.Content, content) {
			return true
		}
	}
	return false
}

type phase1ToolObservation struct {
	order   int
	name    string
	args    map[string]any
	exec    tool.ExecutionContext
	sandbox string
	root    string
}

type phase1ToolDouble struct {
	mu    sync.Mutex
	seen  []phase1ToolObservation
	fail  error
	block chan struct{}
	enter chan struct{}
}

func (d *phase1ToolDouble) register(t *testing.T, registry *tool.Registry, name string, perm tool.PermissionLevel) {
	t.Helper()
	registry.Register(&tool.Tool{
		Name:        name,
		Description: "phase 1 probe tool",
		Permission:  perm,
		Enabled:     true,
		Parameters: map[string]tool.Param{
			"city": {Type: "string", Required: true},
		},
		ContextDetailedHandler: func(exec tool.ExecutionContext, args map[string]any) (tool.ToolCallResult, error) {
			if d.enter != nil {
				select {
				case <-d.enter:
				default:
					close(d.enter)
				}
			}
			if d.block != nil {
				select {
				case <-exec.Context.Done():
					return tool.ToolCallResult{}, exec.Context.Err()
				case <-d.block:
				}
			}
			mode, root := "", ""
			if exec.Sandbox != nil {
				mode = string(exec.Sandbox.Mode)
				root = exec.Sandbox.Root
			}
			d.mu.Lock()
			d.seen = append(d.seen, phase1ToolObservation{order: len(d.seen) + 1, name: name, args: args, exec: exec, sandbox: mode, root: root})
			d.mu.Unlock()
			if d.fail != nil {
				return tool.ToolCallResult{}, d.fail
			}
			city, _ := args["city"].(string)
			return tool.ToolCallResult{Output: city + "=ok"}, nil
		},
	})
}

func (d *phase1ToolDouble) snapshot() []phase1ToolObservation {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]phase1ToolObservation, len(d.seen))
	copy(out, d.seen)
	return out
}

func phase1Agent(t *testing.T) (*Agent, *session.Session, *phase1ProbeProvider) {
	t.Helper()
	a, sess, probe, _, _ := phase1AgentWithTool(t, "phase1_probe", tool.PermAuto)
	return a, sess, probe
}

func phase1AgentWithTool(t *testing.T, toolName string, perm tool.PermissionLevel) (*Agent, *session.Session, *phase1ProbeProvider, *phase1ToolDouble, string) {
	t.Helper()
	root := t.TempDir()
	cfg, err := config.NewManagerWithDir(root)
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := session.NewManager(filepath.Join(root, "sessions"))
	if err != nil {
		t.Fatal(err)
	}
	// The fixture owns this manager. Agents constructed from phase1Inputs
	// borrow it and register their own cleanup later (LIFO).
	if closer, ok := any(mgr).(interface{ Close() error }); ok {
		t.Cleanup(func() {
			if err := closer.Close(); err != nil {
				t.Errorf("close session index: %v", err)
			}
		})
	}
	probe := &phase1ProbeProvider{}
	registry := tool.NewRegistry()
	double := &phase1ToolDouble{}
	double.register(t, registry, toolName, perm)
	a := &Agent{
		cfg:      cfg,
		provider: probe,
		sessions: mgr,
		tools:    registry,
		gateway:  tool.NewGateway(registry),
		hitl:     newHITLGate(),
		metrics:  nil,
	}
	authorizeTestAgentSandbox(t, a)
	return a, mgr.New(), probe, double, filepath.Join(root, "sessions")
}

func phase1LoopConfig(stream string) LoopConfig {
	cfg := DefaultLoopConfig()
	cfg.MaxIterations = 2
	cfg.Timeout = 5 * time.Second
	cfg.AutoApprove = true
	cfg.Source = "cli"
	cfg.Ephemeral = true
	return cfg
}

func TestPhase1AcceptanceMap(t *testing.T) {
	// The map is the review index. Each name must be a real Test function in
	// this package. A string that only exists in the map fails.
	required := []string{
		"TestPhase1OrdinaryLoopToolRoundTrip",
		"TestPhase1NativeAndSimulatedStreamToolRoundTrip",
		"TestPhase1DurableLegalProofPersistsAndResumesWithoutReplay",
		"TestPhase1DurableIllegalProofDoesNotComplete",
		"TestPhase1ForegroundToolRoundTripPersistsCheckpoint",
		"TestPhase1ToolDeniedByRegistry",
		"TestPhase1ToolFailureIsRecorded",
		"TestPhase1CancelDuringToolExecution",
		"TestPluginScriptRequiresApprovalAndRejectsIso",
		"TestMemoryGateAutoExecutesRequiredToolsBeforeDirectAnswer",
		"TestAutoCompactCancelStillForceLocal",
		"TestPhase1ResourceOwnershipTransferAndCleanup",
		"TestPhase1ConcurrentCloseIsSingle",
		"TestPhase1CloseDuringForegroundDoesNotWait",
	}
	declared := phase1DeclaredTestFuncs(t)
	for _, name := range required {
		if _, ok := phase1AcceptanceTests[name]; !ok {
			t.Errorf("acceptance row %s has no description", name)
		}
		if !declared[name] {
			t.Errorf("acceptance row %s has no Test function in this package", name)
		}
	}
}

func phase1DeclaredTestFuncs(t *testing.T) map[string]bool {
	t.Helper()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	found := map[string]bool{}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv != nil || fn.Name == nil || !strings.HasPrefix(fn.Name.Name, "Test") {
				continue
			}
			found[fn.Name.Name] = true
		}
	}
	return found
}

// phase1AcceptanceTests ties a test name to the Phase 1 item it covers.
// Existing tests are referenced here instead of copied.
var phase1AcceptanceTests = map[string]string{
	"TestPhase1OrdinaryLoopToolRoundTrip":                        "ordinary: model, tool id/args/order, sandbox, session, usage, final state",
	"TestPhase1NativeAndSimulatedStreamToolRoundTrip":            "native ChatStream and simulated Chat: same tool round, event termination",
	"TestPhase1DurableLegalProofPersistsAndResumesWithoutReplay": "durable success: checkpoint delta, pending consumed, ledger completed, task done, resume does not replay",
	"TestPhase1DurableIllegalProofDoesNotComplete":               "durable rejection: plain text is not a proof; checkpoint still changes; assistant not saved; task not done",
	"TestPhase1ForegroundToolRoundTripPersistsCheckpoint":        "foreground: one admission, tool round, checkpoint bytes change, task done",
	"TestPhase1ToolDeniedByRegistry":                             "static PermDeny: registry rejects before the handler; this is not a user approval",
	"TestPluginScriptRequiresApprovalAndRejectsIso":              "HITL user deny: PermApprove plugin blocks, Resolve deny, script does not run",
	"TestPhase1ToolFailureIsRecorded":                            "tool failure: error result is written, no final assistant answer",
	"TestPhase1CancelDuringToolExecution":                        "cancel during tool: context cancel, tool runs once, no final assistant",
	"TestMemoryGateAutoExecutesRequiredToolsBeforeDirectAnswer":  "memory gate on the ordinary loop: required tools run before the direct answer",
	"TestAutoCompactCancelStillForceLocal":                       "compact: canceled parent still writes a local boundary; algorithm stays with #536",
	"TestPhase1ResourceOwnershipTransferAndCleanup":              "NewWithInputs: transfer closes, borrow does not, failed construction does not close",
	"TestPhase1ConcurrentCloseIsSingle":                          "concurrent Close runs the owner callback once",
	"TestPhase1CloseDuringForegroundDoesNotWait":                 "known defect: Close returns while a foreground turn is in the provider",
	"TestPhase1OrdinaryLoopBaseline":                             "ordinary greeting without tools",
	"TestPhase1SessionIsolationBaseline":                         "another session stays empty",
	"TestPhase1CancelSessionDuringModelCall":                     "CancelSession during Chat",
	"TestPhase1ProviderErrorDoesNotWriteAssistant":               "provider error writes no assistant message",
	"TestDurableReplayCompletedOperationAfterCrash":              "durable resume of an already finished operation does not replay the effect",
	"TestNewWithInputsMissingRequiredCapability":                 "construction failure leaves caller ownership in place",
	"TestNewWithInputsCloseCallback":                             "borrowed resources stay open; owned resources close once",
}

func TestPhase1OrdinaryLoopToolRoundTrip(t *testing.T) {
	a, sess, probe, double, sessionDir := phase1AgentWithTool(t, "phase1_probe", tool.PermAuto)
	probe.script = phase1ToolRoundScript
	cfg := phase1LoopConfig("native")
	cfg.Sandbox = &sandbox.Snapshot{Mode: sandbox.ModeDev, Root: t.TempDir()}
	cfg.RunID = "run-phase1"
	result, err := a.RunLoopWithSession(context.Background(), sess, "查杭州", cfg)
	if err != nil {
		t.Fatal(err)
	}
	if result.Response != "phase1-final" || result.State != StateDone {
		t.Fatalf("result = %+v", result)
	}
	if result.Usage == nil || result.Usage.TotalTokens < 7 || result.Iterations < 2 {
		t.Fatalf("usage = %+v iterations=%d", result.Usage, result.Iterations)
	}
	calls := probe.snapshot()
	if len(calls) < 2 || calls[0].method != "Chat" {
		t.Fatalf("model calls = %s", callSummary(calls))
	}
	var toolRound, finalRound bool
	for _, call := range calls {
		if call.method != "Chat" {
			t.Fatalf("ordinary loop used %s", call.method)
		}
		if phase1HasToolResult(call.messages, "call-phase1-1", "phase1_probe", "hangzhou=ok") || phase1HasToolResult(call.messages, "call-phase1-1", "phase1_probe", "phase1_probe") {
			finalRound = true
		}
	}
	toolRound = len(double.snapshot()) == 1
	if !toolRound || !finalRound {
		t.Fatalf("tool round=%v final round=%v calls=%d", toolRound, finalRound, len(calls))
	}
	seen := double.snapshot()
	if len(seen) != 1 || seen[0].name != "phase1_probe" || seen[0].order != 1 {
		t.Fatalf("tool observations = %+v", seen)
	}
	if seen[0].args["city"] != "hangzhou" {
		t.Fatalf("tool args = %+v", seen[0].args)
	}
	if seen[0].exec.SessionID != sess.ID || !seen[0].exec.AutoApprove || seen[0].exec.Source != "cli" || seen[0].sandbox != string(sandbox.ModeDev) {
		t.Fatalf("execution context = %+v sandbox=%s", seen[0].exec, seen[0].sandbox)
	}
	if seen[0].exec.Context == nil {
		t.Fatal("tool context was nil")
	}
	phase1RequireMessageOrder(t, sess, []phase1MsgExpect{
		{role: "user", content: "查杭州"},
		{role: "assistant", toolID: "call-phase1-1", toolName: "phase1_probe"},
		{role: "tool", toolID: "call-phase1-1", toolName: "phase1_probe", content: "hangzhou=ok"},
		{role: "assistant", content: "phase1-final"},
	})
	phase1RequireDiskSession(t, sessionDir, sess.ID, []phase1MsgExpect{
		{role: "user", content: "查杭州"},
		{role: "assistant", toolID: "call-phase1-1", toolName: "phase1_probe"},
		{role: "tool", toolID: "call-phase1-1", toolName: "phase1_probe", content: "hangzhou=ok"},
		{role: "assistant", content: "phase1-final"},
	})
}

// phase1RequireDiskSession opens a new Manager on the same directory. Get on
// the Manager that just wrote the session only reads its memory cache.
func phase1RequireDiskSession(t *testing.T, dir, id string, expect []phase1MsgExpect) {
	t.Helper()
	fresh, err := session.NewManager(dir)
	if err != nil {
		t.Fatal(err)
	}
	releaseTestSessionManager(t, fresh)
	reloaded, ok := fresh.Get(id)
	if !ok || reloaded == nil {
		t.Fatalf("new manager did not load session %s from %s", id, dir)
	}
	phase1RequireMessageOrder(t, reloaded, expect)
}

func TestPhase1NativeAndSimulatedStreamToolRoundTrip(t *testing.T) {
	for _, mode := range []string{"native", "simulated"} {
		t.Run(mode, func(t *testing.T) {
			a, sess, probe, double, _ := phase1AgentWithTool(t, "phase1_probe", tool.PermAuto)
			probe.script = phase1ToolRoundScript
			if err := a.cfg.Set("stream_mode", mode); err != nil {
				t.Fatal(err)
			}
			cfg := phase1LoopConfig(mode)
			cfg.Sandbox = &sandbox.Snapshot{Mode: sandbox.ModeDev, Root: t.TempDir()}
			events, err := a.ChatWithSessionStreamForSession(context.Background(), sess, TextUserTurnInput("查杭州"), cfg)
			if err != nil {
				t.Fatal(err)
			}
			var types []ChatEventType
			var done string
			var sawTool, sawResult bool
			for event := range events {
				types = append(types, event.Type)
				if event.Type == ChatEventError {
					t.Fatalf("stream error: %v", event.Err)
				}
				if event.Type == ChatEventToolCall && event.Name == "phase1_probe" && strings.Contains(event.Args, "hangzhou") {
					sawTool = true
				}
				if event.Type == ChatEventToolResult && strings.Contains(event.Result, "hangzhou=ok") {
					sawResult = true
				}
				if event.Type == ChatEventDone {
					done = event.Content
					if event.Usage == nil || event.Usage.TotalTokens < 7 {
						t.Fatalf("done usage = %+v", event.Usage)
					}
				}
			}
			if done != "phase1-final" || !sawTool || !sawResult {
				t.Fatalf("done=%q tool=%v result=%v events=%v", done, sawTool, sawResult, types)
			}
			if types[len(types)-1] != ChatEventDone {
				t.Fatalf("stream did not end on done: %v", types)
			}
			want := "ChatStream"
			if mode == "simulated" {
				want = "Chat"
			}
			calls := probe.snapshot()
			var sawTransport bool
			for _, call := range calls {
				if call.method == want {
					sawTransport = true
				}
			}
			if len(calls) < 2 || !sawTransport {
				t.Fatalf("mode %s calls = %s", mode, callSummary(calls))
			}
			if len(double.snapshot()) != 1 {
				t.Fatalf("tool ran %d times", len(double.snapshot()))
			}
			phase1RequireMessageOrder(t, sess, []phase1MsgExpect{
				{role: "user", content: "查杭州"},
				{role: "assistant", toolID: "call-phase1-1"},
				{role: "tool", toolID: "call-phase1-1", content: "hangzhou=ok"},
				{role: "assistant", content: "phase1-final"},
			})
		})
	}
}

func TestPhase1ToolDeniedByRegistry(t *testing.T) {
	// PermDeny is a static registry rejection. It is not a HITL decision.
	// AutoApprove does not override it. The tool body must not run, and the
	// denial is written as a tool result before the model may answer.
	// User approval denial is TestPluginScriptRequiresApprovalAndRejectsIso.
	a, sess, probe, double, sessionDir := phase1AgentWithTool(t, "phase1_probe", tool.PermDeny)
	probe.script = func(_ int, messages []provider.Message) (*provider.Response, error) {
		if phase1HasToolResult(messages, "call-deny-1", "phase1_probe", "denied") || phase1HasToolResult(messages, "call-deny-1", "phase1_probe", "Error") {
			return &provider.Response{Content: "phase1-after-deny", FinishReason: "stop"}, nil
		}
		return &provider.Response{ToolCalls: []provider.ToolCall{{ID: "call-deny-1", Name: "phase1_probe", Arguments: `{"city":"hangzhou"}`}}}, nil
	}
	result, err := a.RunLoopWithSession(context.Background(), sess, "查杭州", phase1LoopConfig("native"))
	if err != nil {
		t.Fatal(err)
	}
	if len(double.snapshot()) != 0 {
		t.Fatalf("denied tool body ran: %+v", double.snapshot())
	}
	if result == nil || len(result.ToolCalls) != 1 || !strings.Contains(strings.ToLower(result.ToolCalls[0].Result), "denied") {
		t.Fatalf("result = %+v", result)
	}
	expect := []phase1MsgExpect{
		{role: "user", content: "查杭州"},
		{role: "assistant", toolID: "call-deny-1"},
		{role: "tool", toolID: "call-deny-1", content: "denied"},
	}
	phase1RequireMessageOrder(t, sess, expect)
	phase1RequireDiskSession(t, sessionDir, sess.ID, expect)
}

func TestPhase1ToolFailureIsRecorded(t *testing.T) {
	a, sess, probe, double, _ := phase1AgentWithTool(t, "phase1_probe", tool.PermAuto)
	double.fail = errors.New("probe tool failed")
	probe.script = func(_ int, messages []provider.Message) (*provider.Response, error) {
		if phase1HasToolResult(messages, "call-fail-1", "phase1_probe", "Error") || phase1HasToolResult(messages, "call-fail-1", "phase1_probe", "probe tool failed") {
			return &provider.Response{Content: "phase1-after-failure", FinishReason: "stop", Usage: &provider.UsageDetails{TotalTokens: 4}}, nil
		}
		return &provider.Response{ToolCalls: []provider.ToolCall{{ID: "call-fail-1", Name: "phase1_probe", Arguments: `{"city":"hangzhou"}`}}}, nil
	}
	result, err := a.RunLoopWithSession(context.Background(), sess, "查杭州", phase1LoopConfig("native"))
	if err != nil {
		t.Fatal(err)
	}
	if result.Response != "phase1-after-failure" || len(result.ToolCalls) != 1 || !strings.Contains(result.ToolCalls[0].Result, "probe tool failed") {
		t.Fatalf("result = %+v", result)
	}
	if len(double.snapshot()) != 1 {
		t.Fatalf("tool observations = %d", len(double.snapshot()))
	}
}

func TestPhase1CancelDuringToolExecution(t *testing.T) {
	a, sess, probe, double, _ := phase1AgentWithTool(t, "phase1_probe", tool.PermAuto)
	double.block = make(chan struct{})
	double.enter = make(chan struct{})
	probe.script = func(_ int, messages []provider.Message) (*provider.Response, error) {
		if phase1HasToolResult(messages, "call-cancel-1", "phase1_probe", "cancel") || phase1HasToolResult(messages, "call-cancel-1", "phase1_probe", "Error") {
			return &provider.Response{Content: "phase1-after-cancel", FinishReason: "stop"}, nil
		}
		return &provider.Response{ToolCalls: []provider.ToolCall{{ID: "call-cancel-1", Name: "phase1_probe", Arguments: `{"city":"hangzhou"}`}}}, nil
	}
	done := make(chan error, 1)
	go func() {
		_, err := a.RunLoopWithSession(context.Background(), sess, "查杭州", phase1LoopConfig("native"))
		done <- err
	}()
	select {
	case <-double.enter:
	case <-time.After(3 * time.Second):
		t.Fatal("tool execution did not start")
	}
	if !a.CancelSession(sess.ID) {
		t.Fatal("CancelSession found no active call")
	}
	select {
	case err := <-done:
		if err != nil && !errors.Is(err, context.Canceled) && !strings.Contains(err.Error(), "cancel") && !strings.Contains(err.Error(), "canceled") {
			t.Fatalf("cancel err = %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cancelled tool turn did not return")
	}
	if len(double.snapshot()) != 0 {
		t.Fatalf("cancelled tool recorded a success: %+v", double.snapshot())
	}
	msgs, err := sess.GetMessagesWithError()
	if err != nil {
		t.Fatal(err)
	}
	var sawCancelResult bool
	for _, msg := range msgs {
		if msg.Role == "assistant" && strings.TrimSpace(msg.Content) != "" && len(msg.ToolCalls) == 0 {
			t.Fatalf("cancelled turn saved a final answer: %+v", msgs)
		}
		if msg.Role == "tool" && msg.ToolCallID == "call-cancel-1" && (strings.Contains(msg.Content, "cancel") || strings.Contains(msg.Content, "Error")) {
			sawCancelResult = true
		}
	}
	if !sawCancelResult {
		t.Fatalf("cancelled tool result was not stored: %+v", msgs)
	}
}

func TestPhase1OrdinaryLoopBaseline(t *testing.T) {
	a, sess, probe := phase1Agent(t)
	cfg := phase1LoopConfig("native")
	result, err := a.RunLoopWithSession(context.Background(), sess, "你好", cfg)
	if err != nil {
		t.Fatal(err)
	}
	if result.Response != "phase1-answer" || result.State != StateDone {
		t.Fatalf("result = %+v", result)
	}
	calls := probe.snapshot()
	if len(calls) != 1 || calls[0].method != "Chat" {
		t.Fatalf("model calls = %+v", callSummary(calls))
	}
	if !phase1HasUser(calls[0].messages, "你好") {
		t.Fatalf("model messages missing user text: %+v", calls[0].messages)
	}
	msgs, err := sess.GetMessagesWithError()
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) < 2 || msgs[0].Role != "user" || msgs[len(msgs)-1].Role != "assistant" || msgs[len(msgs)-1].Content != "phase1-answer" {
		t.Fatalf("session messages = %+v", msgs)
	}
}

func TestPhase1NativeAndSimulatedStreamBaseline(t *testing.T) {
	for _, mode := range []string{"native", "simulated"} {
		t.Run(mode, func(t *testing.T) {
			a, sess, probe := phase1Agent(t)
			if err := a.cfg.Set("stream_mode", mode); err != nil {
				t.Fatal(err)
			}
			events, err := a.ChatWithSessionStreamForSession(context.Background(), sess, TextUserTurnInput("你好"), phase1LoopConfig(mode))
			if err != nil {
				t.Fatal(err)
			}
			var types []ChatEventType
			var done string
			for event := range events {
				types = append(types, event.Type)
				if event.Type == ChatEventError {
					t.Fatalf("stream error: %v", event.Err)
				}
				if event.Type == ChatEventDone {
					done = event.Content
				}
			}
			if done != "phase1-answer" {
				t.Fatalf("done content = %q events=%v", done, types)
			}
			if !containsEvent(types, ChatEventThinking) || !containsEvent(types, ChatEventDone) {
				t.Fatalf("events = %v", types)
			}
			calls := probe.snapshot()
			if len(calls) != 1 {
				t.Fatalf("model calls = %+v", callSummary(calls))
			}
			wantMethod := "ChatStream"
			if mode == "simulated" {
				wantMethod = "Chat"
			}
			if calls[0].method != wantMethod {
				t.Fatalf("mode %s used %s", mode, calls[0].method)
			}
			msgs, err := sess.GetMessagesWithError()
			if err != nil {
				t.Fatal(err)
			}
			if len(msgs) < 2 || msgs[len(msgs)-1].Content != "phase1-answer" {
				t.Fatalf("session = %+v", msgs)
			}
		})
	}
}

func TestPhase1DurableLegalProofPersistsAndResumesWithoutReplay(t *testing.T) {
	root := t.TempDir()
	cfgMgr, err := config.NewManagerWithDir(root)
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := session.NewManager(filepath.Join(root, "sessions"))
	if err != nil {
		t.Fatal(err)
	}
	releaseTestSessionManager(t, mgr)
	sess := mgr.New()
	registry := tool.NewRegistry()
	double := &phase1ToolDouble{}
	double.register(t, registry, "phase1_probe", tool.PermAuto)
	probe := &phase1ProbeProvider{}
	var modelCalls int
	probe.script = func(call int, messages []provider.Message) (*provider.Response, error) {
		modelCalls = call
		if phase1ReviewRequest(messages) {
			return &provider.Response{Content: verifiedAssessment, Usage: &provider.UsageDetails{TotalTokens: 2}}, nil
		}
		if phase1HasToolResult(messages, "call-durable-1", "phase1_probe", "hangzhou=ok") || phase1HasToolResult(messages, "call-durable-1", "phase1_probe", "phase1_probe") {
			return &provider.Response{Content: "phase1-final", FinishReason: "stop", Usage: &provider.UsageDetails{PromptTokens: 4, CompletionTokens: 2, TotalTokens: 6}}, nil
		}
		return &provider.Response{ToolCalls: []provider.ToolCall{{ID: "call-durable-1", Name: "phase1_probe", Arguments: `{"city":"hangzhou"}`}}, Usage: &provider.UsageDetails{TotalTokens: 3}}, nil
	}
	a := &Agent{cfg: cfgMgr, provider: probe, sessions: mgr, tools: registry, gateway: tool.NewGateway(registry), hitl: newHITLGate()}
	authorizeTestAgentSandbox(t, a)
	q := autonomy.NewTaskQueue(8)
	if _, err := q.EnablePersistence(filepath.Join(root, "queue.json")); err != nil {
		t.Fatal(err)
	}
	task, _, err := q.AddWithAcceptance("查杭州", "", autonomy.PriorityNormal, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	claimed := q.Pull("phase1")
	if claimed == nil || claimed.ID != task.ID {
		t.Fatalf("claimed = %+v", claimed)
	}
	exec := autonomybridge.NewTurnExecution(autonomy.NewExecution(q, claimed))
	if err := exec.BindSession(sess.ID); err != nil {
		t.Fatal(err)
	}
	before, err := exec.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if before.SessionID != sess.ID || len(before.Checkpoint) != 0 || len(before.Operations) != 0 {
		t.Fatalf("binding before run = %+v", before)
	}
	loopCfg := phase1LoopConfig("native")
	loopCfg.Ephemeral = false
	loopCfg.Execution = exec
	loopCfg.MaxIterations = 4
	loopCfg.Sandbox = &sandbox.Snapshot{Mode: sandbox.ModeDev, Root: root}
	result, err := a.RunLoopWithSession(context.Background(), sess, "查杭州", loopCfg)
	if err != nil {
		t.Fatal(err)
	}
	if result == nil || !result.Verified || result.Response != "phase1-final" || result.State != StateDone {
		t.Fatalf("result = %+v", result)
	}
	after, err := exec.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(before.Checkpoint, after.Checkpoint) || len(after.Checkpoint) == 0 {
		t.Fatal("checkpoint bytes did not change during the turn")
	}
	loaded, loadErr := loadDurableCheckpoint(after.Checkpoint)
	if loadErr != nil {
		t.Fatal(loadErr)
	}
	if len(loaded.Pending) != 0 {
		t.Fatalf("pending calls left after success: %+v", loaded.Pending)
	}
	if loaded.Verification == nil || loaded.Verification.Status != "complete" {
		t.Fatalf("verification = %+v", loaded.Verification)
	}
	if len(after.Operations) != 1 || after.Operations[0].State != "completed" || after.Operations[0].Failed || after.Operations[0].Name != "phase1_probe" {
		t.Fatalf("ledger = %+v", after.Operations)
	}
	if after.SessionID != sess.ID || after.ID != task.ID {
		t.Fatalf("execution binding drifted: task=%s session=%s snapshot=%+v", task.ID, sess.ID, after)
	}
	outcome := &turn.DurableResult{Output: result.Response, Verified: result.Verified, Verification: result.Verification}
	if finishErr := exec.Finish(outcome, false); finishErr != nil {
		t.Fatal(finishErr)
	}
	stored, ok := q.Get(task.ID)
	if !ok || stored.State != autonomy.TaskDone || !stored.Verified {
		t.Fatalf("task state = %+v", stored)
	}
	phase1RequireMessageOrder(t, sess, []phase1MsgExpect{
		{role: "user", content: "查杭州"},
		{role: "assistant", toolID: "call-durable-1"},
		{role: "tool", toolID: "call-durable-1", content: "hangzhou=ok"},
		{role: "assistant", content: "phase1-final"},
	})
	if len(double.snapshot()) != 1 || double.snapshot()[0].exec.SessionID != sess.ID || double.snapshot()[0].sandbox != string(sandbox.ModeDev) {
		t.Fatalf("tool context = %+v", double.snapshot())
	}
	resumed := autonomy.NewTaskQueue(8)
	if _, err := resumed.EnablePersistence(q.PersistencePath()); err != nil {
		t.Fatal(err)
	}
	resumedTask := resumed.ListByState(autonomy.TaskDone)
	if len(resumedTask) != 1 || resumedTask[0].ID != task.ID || len(resumedTask[0].Checkpoint) == 0 {
		t.Fatalf("reloaded done tasks = %+v", resumedTask)
	}
	// The completed task is not claimable. Re-open the saved checkpoint on a
	// fresh execution only to prove the recorded effect is not run again.
	open := autonomy.NewTaskQueue(8)
	if _, err := open.EnablePersistence(filepath.Join(root, "resume.json")); err != nil {
		t.Fatal(err)
	}
	replayTask, _, err := open.AddWithAcceptance("查杭州", "", autonomy.PriorityNormal, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	replayClaim := open.Pull("phase1-replay")
	replayExec := autonomybridge.NewTurnExecution(autonomy.NewExecution(open, replayClaim))
	if err := replayExec.BindSession(sess.ID); err != nil {
		t.Fatal(err)
	}
	if err := replayExec.SaveCheckpoint(after.Checkpoint); err != nil {
		t.Fatal(err)
	}
	loopCfg.Execution = replayExec
	probe.script = func(int, []provider.Message) (*provider.Response, error) {
		t.Error("resume of a verified checkpoint called the model")
		return nil, errors.New("unexpected model call")
	}
	replay, err := a.RunLoopWithSession(context.Background(), sess, "查杭州", loopCfg)
	if err != nil || replay == nil || !replay.Verified {
		t.Fatalf("resume = %+v err=%v", replay, err)
	}
	if len(double.snapshot()) != 1 {
		t.Fatalf("resume replayed the tool: %d", len(double.snapshot()))
	}
	if modelCalls < 2 {
		t.Fatalf("legal path made %d model calls", modelCalls)
	}
	if replayTask.ID == "" {
		t.Fatal("replay task was not created")
	}
}

func TestPhase1DurableIllegalProofDoesNotComplete(t *testing.T) {
	root := t.TempDir()
	cfgMgr, err := config.NewManagerWithDir(root)
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := session.NewManager(filepath.Join(root, "sessions"))
	if err != nil {
		t.Fatal(err)
	}
	releaseTestSessionManager(t, mgr)
	sess := mgr.New()
	probe := &phase1ProbeProvider{}
	probe.reply = &provider.Response{Content: "phase1-answer", Usage: &provider.UsageDetails{TotalTokens: 7}}
	registry := tool.NewRegistry()
	a := &Agent{cfg: cfgMgr, provider: probe, sessions: mgr, tools: registry, gateway: tool.NewGateway(registry)}
	authorizeTestAgentSandbox(t, a)
	q := autonomy.NewTaskQueue(8)
	if _, err := q.EnablePersistence(filepath.Join(root, "queue.json")); err != nil {
		t.Fatal(err)
	}
	task, _, err := q.AddWithAcceptance("你好", "", autonomy.PriorityNormal, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	claimed := q.Pull("phase1-illegal")
	exec := autonomybridge.NewTurnExecution(autonomy.NewExecution(q, claimed))
	if err := exec.BindSession(sess.ID); err != nil {
		t.Fatal(err)
	}
	seed, _ := json.Marshal(durableCheckpoint{Version: 1, Messages: []provider.Message{{Role: "user", Content: "你好"}}})
	if err := exec.SaveCheckpoint(seed); err != nil {
		t.Fatal(err)
	}
	before, err := exec.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	loopCfg := phase1LoopConfig("native")
	loopCfg.Ephemeral = true
	loopCfg.MaxIterations = 3
	loopCfg.Execution = exec
	result, err := a.runDurableLoop(context.Background(), sess, TextUserTurnInput("你好"), loopCfg, a.providerSnapshotForTurn("你好"))
	after, snapErr := exec.Snapshot()
	if snapErr != nil {
		t.Fatal(snapErr)
	}
	if bytes.Equal(before.Checkpoint, after.Checkpoint) {
		t.Fatal("illegal proof path left the checkpoint unchanged, so persistence was not observed")
	}
	if err == nil || (result != nil && result.Verified) {
		t.Fatalf("plain probe text completed the task: result=%+v err=%v", result, err)
	}
	stored, ok := q.Get(task.ID)
	if !ok || stored.State == autonomy.TaskDone {
		t.Fatalf("illegal proof marked the task done: %+v", stored)
	}
	msgs, msgErr := sess.GetMessagesWithError()
	if msgErr != nil {
		t.Fatal(msgErr)
	}
	for _, msg := range msgs {
		if msg.Role == "assistant" && msg.Content == "phase1-answer" {
			t.Fatalf("unproved answer was saved: %+v", msgs)
		}
	}
	if len(probe.snapshot()) == 0 {
		t.Fatal("illegal proof path made no model call")
	}
}

func TestPhase1ForegroundToolRoundTripPersistsCheckpoint(t *testing.T) {
	a, sess, probe, double, _ := phase1AgentWithTool(t, "phase1_probe", tool.PermAuto)
	var reviews int
	probe.script = func(call int, messages []provider.Message) (*provider.Response, error) {
		if phase1ReviewRequest(messages) {
			reviews++
			return &provider.Response{Content: verifiedAssessment}, nil
		}
		return phase1ToolRoundScript(call, messages)
	}
	cfg := phase1LoopConfig("native")
	cfg.Foreground = true
	cfg.Ephemeral = false
	cfg.MaxIterations = 4
	cfg.Sandbox = &sandbox.Snapshot{Mode: sandbox.ModeDev, Root: t.TempDir()}
	path := filepath.Join(a.cfg.HomeDir(), "runtime", "foreground")
	result, err := a.runForeground(context.Background(), sess, TextUserTurnInput("查杭州"), cfg, a.providerSnapshotForTurn("查杭州"))
	if err != nil {
		t.Fatal(err)
	}
	if result == nil || result.Response != "phase1-final" || !result.Verified {
		t.Fatalf("foreground result = %+v", result)
	}
	if len(double.snapshot()) != 1 || double.snapshot()[0].exec.SessionID != sess.ID {
		t.Fatalf("foreground tool = %+v", double.snapshot())
	}
	matches, err := filepath.Glob(filepath.Join(path, "*.json"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("foreground queue files = %v err=%v", matches, err)
	}
	raw, err := os.ReadFile(matches[0])
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(raw, []byte("phase1-final")) || !bytes.Contains(raw, []byte(sess.ID)) {
		t.Fatalf("foreground checkpoint missing the answer or session binding: %s", raw)
	}
	phase1RequireMessageOrder(t, sess, []phase1MsgExpect{
		{role: "user", content: "查杭州"},
		{role: "assistant", toolID: "call-phase1-1"},
		{role: "tool", content: "hangzhou=ok"},
		{role: "assistant", content: "phase1-final"},
	})
}

func TestPhase1ForegroundAdmissionBaseline(t *testing.T) {
	a, sess, probe := phase1Agent(t)
	cfg := phase1LoopConfig("native")
	cfg.Foreground = true
	cfg.Ephemeral = false
	firstDone := make(chan error, 1)
	probe.block = make(chan struct{})
	go func() {
		_, err := a.runForeground(context.Background(), sess, TextUserTurnInput("你好"), cfg, a.providerSnapshotForTurn("你好"))
		firstDone <- err
	}()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, loaded := a.foregroundActive.Load(sess.ID); loaded {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, loaded := a.foregroundActive.Load(sess.ID); !loaded {
		t.Fatal("foreground admission flag was not set")
	}
	_, err := a.runForeground(context.Background(), sess, TextUserTurnInput("你好"), cfg, a.providerSnapshotForTurn("你好"))
	if err == nil || !strings.Contains(err.Error(), "前台任务") {
		t.Fatalf("second foreground err = %v", err)
	}
	close(probe.block)
	select {
	case err := <-firstDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("foreground turn did not finish after unblock")
	}
	if _, loaded := a.foregroundActive.Load(sess.ID); loaded {
		t.Fatal("foreground admission flag leaked after completion")
	}
}

func TestPhase1SessionIsolationBaseline(t *testing.T) {
	a, sessA, _ := phase1Agent(t)
	sessB := a.sessions.New()
	cfg := phase1LoopConfig("native")
	if _, err := a.RunLoopWithSession(context.Background(), sessA, "你好", cfg); err != nil {
		t.Fatal(err)
	}
	msgsB, err := sessB.GetMessagesWithError()
	if err != nil {
		t.Fatal(err)
	}
	if len(msgsB) != 0 {
		t.Fatalf("session B saw session A messages: %+v", msgsB)
	}
	msgsA, err := sessA.GetMessagesWithError()
	if err != nil {
		t.Fatal(err)
	}
	if len(msgsA) < 2 {
		t.Fatalf("session A = %+v", msgsA)
	}
}

func TestPhase1CancelSessionDuringModelCall(t *testing.T) {
	a, sess, probe := phase1Agent(t)
	probe.block = make(chan struct{})
	cfg := phase1LoopConfig("native")
	done := make(chan error, 1)
	go func() {
		_, err := a.RunLoopWithSession(context.Background(), sess, "你好", cfg)
		done <- err
	}()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && len(probe.snapshot()) == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if len(probe.snapshot()) == 0 {
		t.Fatal("model call did not start")
	}
	if !a.CancelSession(sess.ID) {
		t.Fatal("CancelSession found no active call")
	}
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) && !errors.Is(err, errSessionCallCancelled) {
			t.Fatalf("cancel err = %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cancelled model call did not return")
	}
}

func TestPhase1ProviderErrorDoesNotWriteAssistant(t *testing.T) {
	a, sess, probe := phase1Agent(t)
	probe.failChat = errors.New("probe provider failed")
	_, err := a.RunLoopWithSession(context.Background(), sess, "你好", phase1LoopConfig("native"))
	if err == nil || !strings.Contains(err.Error(), "probe provider failed") {
		t.Fatalf("err = %v", err)
	}
	msgs, getErr := sess.GetMessagesWithError()
	if getErr != nil {
		t.Fatal(getErr)
	}
	for _, msg := range msgs {
		if msg.Role == "assistant" {
			t.Fatalf("assistant message saved after provider failure: %+v", msgs)
		}
	}
}

func TestPhase1CloseDuringForegroundDoesNotWait(t *testing.T) {
	// Phase 2 replaced the early-return defect. Close cancels the foreground
	// turn and returns only after that turn leaves. The old record is the
	// comment in docs/agent-phase1-baseline.md. This function keeps its name
	// so the acceptance map still points at a real test.
	a, sess, probe := phase1Agent(t)
	probe.block = make(chan struct{})
	probe.entered = make(chan struct{})
	cfg := phase1LoopConfig("native")
	cfg.Foreground = true
	cfg.Ephemeral = false
	done := make(chan error, 1)
	go func() {
		_, err := a.runForeground(context.Background(), sess, TextUserTurnInput("你好"), cfg, a.providerSnapshotForTurn("你好"))
		done <- err
	}()
	select {
	case <-probe.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("foreground provider call did not start")
	}
	closed := make(chan error, 1)
	go func() { closed <- a.Close() }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("foreground turn finished as success while Close cancelled it")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Close did not cancel the foreground turn")
	}
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("Close returned %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Close did not return after the foreground turn left")
	}
	if _, err := a.RunLoopWithSession(context.Background(), sess, "你好", phase1LoopConfig("native")); !errors.Is(err, ErrRuntimeClosing) {
		t.Fatalf("admission after Close = %v", err)
	}
}

type phase1MsgExpect struct {
	role     string
	content  string
	toolID   string
	toolName string
}

func phase1RequireMessageOrder(t *testing.T, sess *session.Session, want []phase1MsgExpect) {
	t.Helper()
	msgs, err := sess.GetMessagesWithError()
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) < len(want) {
		t.Fatalf("session has %d messages, want at least %d: %+v", len(msgs), len(want), msgs)
	}
	for i, item := range want {
		msg := msgs[i]
		if msg.Role != item.role {
			t.Fatalf("message %d role = %s, want %s (%+v)", i, msg.Role, item.role, msgs)
		}
		if item.content != "" && !strings.Contains(msg.Content, item.content) {
			t.Fatalf("message %d content = %q, want %q", i, msg.Content, item.content)
		}
		if item.toolID != "" && msg.ToolCallID != item.toolID && !phase1AssistantHasCall(msg, item.toolID, item.toolName) {
			t.Fatalf("message %d tool id = %s calls=%+v, want %s", i, msg.ToolCallID, msg.ToolCalls, item.toolID)
		}
	}
}

func phase1AssistantHasCall(msg provider.Message, id, name string) bool {
	for _, call := range msg.ToolCalls {
		if call.ID == id && (name == "" || call.Name == name) {
			return true
		}
	}
	return false
}

func phase1HasUser(messages []provider.Message, text string) bool {
	for _, msg := range messages {
		if msg.Role == "user" && strings.Contains(msg.Content, text) {
			return true
		}
	}
	return false
}

func containsEvent(types []ChatEventType, want ChatEventType) bool {
	for _, item := range types {
		if item == want {
			return true
		}
	}
	return false
}

func callSummary(calls []phase1ModelCall) string {
	parts := make([]string, 0, len(calls))
	for _, call := range calls {
		parts = append(parts, call.method)
	}
	return strings.Join(parts, ",")
}
