package agent

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yurika0211/luckyagent-runtime/config"
	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/session"
	"github.com/yurika0211/luckyagent-runtime/tool"
)

// phase1ProbeProvider records every Chat and ChatStream call. The script
// returns one fixed answer unless a test replaces reply. "你好" is an explicit
// chat greeting, so the request-profile classifier does not add a model call.
type phase1ProbeProvider struct {
	mu       sync.Mutex
	calls    []phase1ModelCall
	reply    *provider.Response
	failChat error
	block    chan struct{}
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

func (p *phase1ProbeProvider) Chat(ctx context.Context, messages []provider.Message) (*provider.Response, error) {
	p.record("Chat", messages)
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
	if p.reply != nil {
		return p.reply, nil
	}
	return &provider.Response{Content: "phase1-answer", Usage: &provider.UsageDetails{TotalTokens: 7}}, nil
}

func (p *phase1ProbeProvider) ChatStream(ctx context.Context, messages []provider.Message) (<-chan provider.StreamChunk, error) {
	p.record("ChatStream", messages)
	if p.failChat != nil {
		return nil, p.failChat
	}
	resp, err := p.chatBody(ctx, messages)
	if err != nil {
		return nil, err
	}
	ch := make(chan provider.StreamChunk, 2)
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
		ch <- provider.StreamChunk{Done: true, FinishReason: "stop", Usage: resp.Usage}
	}()
	return ch, nil
}

func (p *phase1ProbeProvider) chatBody(ctx context.Context, messages []provider.Message) (*provider.Response, error) {
	if p.reply != nil {
		return p.reply, nil
	}
	return &provider.Response{Content: "phase1-answer", Usage: &provider.UsageDetails{TotalTokens: 7}}, nil
}

func phase1Agent(t *testing.T) (*Agent, *session.Session, *phase1ProbeProvider) {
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
	probe := &phase1ProbeProvider{}
	registry := tool.NewRegistry()
	a := &Agent{
		cfg:      cfg,
		provider: probe,
		sessions: mgr,
		tools:    registry,
		gateway:  tool.NewGateway(registry),
		metrics:  nil,
	}
	return a, mgr.New(), probe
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

func TestPhase1DurableLoopBaseline(t *testing.T) {
	a, sess, probe := phase1Agent(t)
	_, _, _, _, cfg := durableHarness(t, durableCheckpoint{
		Messages: []provider.Message{{Role: "user", Content: "你好"}},
	})
	cfg.Ephemeral = true
	cfg.MaxIterations = 3
	result, err := a.runDurableLoop(context.Background(), sess, TextUserTurnInput("你好"), cfg, a.providerSnapshotForTurn("你好"))
	calls := probe.snapshot()
	// A direct answer still goes through the completion reviewer. The probe
	// returns the same text for that review, which is not a valid proof, so
	// the current durable path blocks instead of publishing the answer.
	// This records that behavior. It is not a contract that Phase 4 must keep
	// the block. The contract is: a Chat happened, and a checkpoint exists.
	if len(calls) == 0 || calls[0].method != "Chat" {
		t.Fatalf("durable model calls = %s err=%v", callSummary(calls), err)
	}
	saved, snapErr := cfg.Execution.Snapshot()
	if snapErr != nil {
		t.Fatal(snapErr)
	}
	if len(saved.Checkpoint) == 0 {
		t.Fatal("durable execution saved no checkpoint")
	}
	if err == nil && result != nil && result.Response == "phase1-answer" {
		t.Fatal("probe review text was accepted as a completion proof; update this baseline")
	}
	if err == nil {
		t.Fatalf("durable returned success without the probe answer: %+v", result)
	}
	msgs, msgErr := sess.GetMessagesWithError()
	if msgErr != nil {
		t.Fatal(msgErr)
	}
	for _, msg := range msgs {
		if msg.Role == "assistant" && msg.Content == "phase1-answer" {
			t.Fatalf("blocked durable turn still saved the unproved answer: %+v", msgs)
		}
	}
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

func TestPhase1CloseWhileForegroundStillRuns(t *testing.T) {
	a, sess, probe := phase1Agent(t)
	probe.block = make(chan struct{})
	cfg := phase1LoopConfig("native")
	cfg.Foreground = true
	cfg.Ephemeral = false
	done := make(chan struct{})
	go func() {
		_, _ = a.runForeground(context.Background(), sess, TextUserTurnInput("你好"), cfg, a.providerSnapshotForTurn("你好"))
		close(done)
	}()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, loaded := a.foregroundActive.Load(sess.ID); loaded {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	closeErr := a.Close()
	if closeErr != nil {
		t.Fatalf("Close returned %v", closeErr)
	}
	select {
	case <-done:
		t.Fatal("Close waited for the foreground turn; current Close does not own that lifetime")
	case <-time.After(200 * time.Millisecond):
	}
	close(probe.block)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("foreground turn stayed blocked after the probe was released")
	}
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
