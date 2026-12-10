package agent

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yurika0211/luckyagent-runtime/config"
	"github.com/yurika0211/luckyagent-runtime/contextx"
	"github.com/yurika0211/luckyagent-runtime/memoryaestus"
	"github.com/yurika0211/luckyagent-runtime/metrics"
	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/session"
	"github.com/yurika0211/luckyagent-runtime/tool"
)

type reasoningDeltaTestProvider struct {
	mu          sync.Mutex
	streamCalls int
	onStream    func(attempt int) []provider.StreamChunk
}

func (p *reasoningDeltaTestProvider) Name() string { return "reasoning-delta-test" }

func (p *reasoningDeltaTestProvider) Chat(context.Context, []provider.Message) (*provider.Response, error) {
	return nil, errors.New("unexpected Chat call")
}

func (p *reasoningDeltaTestProvider) ChatWithOptions(_ context.Context, messages []provider.Message, _ provider.CallOptions) (*provider.Response, error) {
	if isIntentClassifyCall(messages) {
		return &provider.Response{Content: `{"profile":"chat","confidence":0.9}`}, nil
	}
	return nil, errors.New("unexpected non-streaming ChatWithOptions call")
}

func (p *reasoningDeltaTestProvider) ChatStream(ctx context.Context, messages []provider.Message) (<-chan provider.StreamChunk, error) {
	return p.ChatStreamWithOptions(ctx, messages, provider.CallOptions{})
}

func (p *reasoningDeltaTestProvider) ChatStreamWithOptions(_ context.Context, messages []provider.Message, _ provider.CallOptions) (<-chan provider.StreamChunk, error) {
	if isIntentClassifyCall(messages) {
		ch := make(chan provider.StreamChunk, 1)
		ch <- provider.StreamChunk{Content: `{"profile":"chat","confidence":0.9}`, Done: true}
		close(ch)
		return ch, nil
	}
	p.mu.Lock()
	p.streamCalls++
	attempt := p.streamCalls
	p.mu.Unlock()

	chunks := p.onStream(attempt)
	ch := make(chan provider.StreamChunk, len(chunks))
	for _, chunk := range chunks {
		ch <- chunk
	}
	close(ch)
	return ch, nil
}

func (p *reasoningDeltaTestProvider) Validate() error { return nil }

func newReasoningStreamTestAgent(t *testing.T, p provider.Provider) (*Agent, string) {
	t.Helper()
	sessMgr, err := session.NewManager(t.TempDir())
	if err != nil {
		t.Fatalf("NewManager() error = %v", err)
	}
	sess := sessMgr.New()
	memStore, err := memoryaestus.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore() error = %v", err)
	}
	cfg, err := config.NewManagerWithDir(t.TempDir())
	if err != nil {
		t.Fatalf("NewManagerWithDir() error = %v", err)
	}
	if err := cfg.Set("stream_mode", "native"); err != nil {
		t.Fatalf("Set(stream_mode) error = %v", err)
	}
	registry := tool.NewRegistry()
	a := &Agent{
		provider:   p,
		sessions:   sessMgr,
		memory:     memStore,
		shortTerms: memoryaestus.NewSessionShortTermStore(8),
		tools:      registry,
		gateway:    tool.NewGateway(registry),
		cfg:        cfg,
		metrics:    metrics.NewMetrics(),
		contextEst: contextx.NewTokenEstimator(4096),
		contextWin: contextx.NewContextWindow(contextx.DefaultWindowConfig()),
	}
	authorizeTestAgentSandbox(t, a)
	return a, sess.ID
}

func TestChatStreamNativeReasoningPreservesWhitespaceAndRepeats(t *testing.T) {
	wantDeltas := []string{"正在", " 分析", "\n\n- step 1", "哈哈", "哈哈"}
	p := &reasoningDeltaTestProvider{
		onStream: func(int) []provider.StreamChunk {
			chunks := make([]provider.StreamChunk, 0, len(wantDeltas)+2)
			for _, delta := range wantDeltas {
				chunks = append(chunks, provider.StreamChunk{ReasoningContent: delta})
			}
			chunks = append(chunks,
				provider.StreamChunk{Content: "结论完成。"},
				provider.StreamChunk{Done: true, FinishReason: "stop"},
			)
			return chunks
		},
	}
	a, sessID := newReasoningStreamTestAgent(t, p)
	events, err := a.ChatWithSessionStreamInputWithLoopConfig(context.Background(), sessID, TextUserTurnInput("分析问题"), LoopConfig{
		MaxIterations: 2,
		Timeout:       2 * time.Second,
		AutoApprove:   true,
	})
	if err != nil {
		t.Fatalf("ChatWithSessionStreamInputWithLoopConfig() error = %v", err)
	}

	var gotDeltas []string
	var doneContent string
	for evt := range events {
		switch evt.Type {
		case ChatEventError:
			t.Fatalf("unexpected error event: %v", evt.Err)
		case ChatEventReasoningContent:
			if evt.Round != 1 {
				t.Fatalf("reasoning round = %d, want 1", evt.Round)
			}
			gotDeltas = append(gotDeltas, evt.Content)
		case ChatEventDone:
			doneContent = evt.Content
		}
	}
	if !reflect.DeepEqual(gotDeltas, wantDeltas) {
		t.Fatalf("reasoning deltas = %#v, want %#v", gotDeltas, wantDeltas)
	}
	if doneContent != "结论完成。" {
		t.Fatalf("done content = %q, want %q", doneContent, "结论完成。")
	}
}

func TestChatStreamNativeDoesNotSoftRetryAfterPartialReasoning(t *testing.T) {
	p := &reasoningDeltaTestProvider{
		onStream: func(attempt int) []provider.StreamChunk {
			if attempt == 1 {
				return []provider.StreamChunk{
					{ReasoningContent: "已发送部分推理"},
					{Err: fmt.Errorf("upstream timeout mid-reasoning: %w", context.DeadlineExceeded)},
				}
			}
			return []provider.StreamChunk{
				{ReasoningContent: "不应在同一 round 重试输出"},
				{Content: "unexpected retry"},
				{Done: true, FinishReason: "stop"},
			}
		},
	}
	a, sessID := newReasoningStreamTestAgent(t, p)
	events, err := a.ChatWithSessionStreamInputWithLoopConfig(context.Background(), sessID, TextUserTurnInput("测试中断"), LoopConfig{
		MaxIterations: 2,
		Timeout:       2 * time.Second,
		AutoApprove:   true,
	})
	if err != nil {
		t.Fatalf("ChatWithSessionStreamInputWithLoopConfig() error = %v", err)
	}

	var reasoning []string
	var doneContent string
	for evt := range events {
		switch evt.Type {
		case ChatEventReasoningContent:
			reasoning = append(reasoning, evt.Content)
		case ChatEventDone:
			doneContent = evt.Content
		}
	}
	if p.streamCalls != 1 {
		t.Fatalf("streamCalls = %d, want 1 (must not soft-retry after partial reasoning)", p.streamCalls)
	}
	if !reflect.DeepEqual(reasoning, []string{"已发送部分推理"}) {
		t.Fatalf("reasoning events = %#v, want single partial chunk without retry pollution", reasoning)
	}
	if strings.Contains(doneContent, "unexpected retry") {
		t.Fatalf("unexpected retry output leaked into done content: %q", doneContent)
	}
}

func TestChatStreamNativeSoftRetriesWhenNoReasoningOrContentEmitted(t *testing.T) {
	p := &reasoningDeltaTestProvider{
		onStream: func(attempt int) []provider.StreamChunk {
			if attempt == 1 {
				return []provider.StreamChunk{
					{Err: fmt.Errorf("initial connect timeout: %w", context.DeadlineExceeded)},
				}
			}
			return []provider.StreamChunk{
				{ReasoningContent: "重试后"},
				{ReasoningContent: "完成推理"},
				{Content: strings.TrimSpace("最终回复")},
				{Done: true, FinishReason: "stop"},
			}
		},
	}
	a, sessID := newReasoningStreamTestAgent(t, p)
	events, err := a.ChatWithSessionStreamInputWithLoopConfig(context.Background(), sessID, TextUserTurnInput("测试首次超时重试"), LoopConfig{
		MaxIterations: 2,
		Timeout:       2 * time.Second,
		AutoApprove:   true,
	})
	if err != nil {
		t.Fatalf("ChatWithSessionStreamInputWithLoopConfig() error = %v", err)
	}

	var reasoning []string
	var doneContent string
	for evt := range events {
		switch evt.Type {
		case ChatEventError:
			t.Fatalf("unexpected error event after clean soft retry: %v", evt.Err)
		case ChatEventReasoningContent:
			reasoning = append(reasoning, evt.Content)
		case ChatEventDone:
			doneContent = evt.Content
		}
	}
	if p.streamCalls != 2 {
		t.Fatalf("streamCalls = %d, want 2", p.streamCalls)
	}
	if !reflect.DeepEqual(reasoning, []string{"重试后", "完成推理"}) {
		t.Fatalf("reasoning = %#v, want clean retry slices", reasoning)
	}
	if doneContent != "最终回复" {
		t.Fatalf("done = %q, want %q", doneContent, "最终回复")
	}
}
