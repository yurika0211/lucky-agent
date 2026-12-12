package agent

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/yurika0211/luckyagent-runtime/config"
	"github.com/yurika0211/luckyagent-runtime/contextx"
	"github.com/yurika0211/luckyagent-runtime/metrics"
	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/session"
	"github.com/yurika0211/luckyagent-runtime/tool"
)

func TestSplitInlineThinking(t *testing.T) {
	tests := []struct {
		name      string
		content   string
		body      string
		reasoning string
	}{
		{
			name:    "no tags",
			content: "just the answer",
			body:    "just the answer",
		},
		{
			name:      "one closed block",
			content:   "before<thinking>hidden</thinking>after",
			body:      "beforeafter",
			reasoning: "hidden",
		},
		{
			name:      "multiple closed blocks",
			content:   "A<thinking>one</thinking>B<thinking>two</thinking>C",
			body:      "ABC",
			reasoning: "one\ntwo",
		},
		{
			name:    "unclosed open tag",
			content: "answer <thinking>still thinking",
			body:    "answer <thinking>still thinking",
		},
		{
			name:      "body around tags keeps whitespace",
			content:   "  hello\n<thinking>step</thinking>\nworld  ",
			body:      "  hello\n\nworld  ",
			reasoning: "step",
		},
		{
			name:      "closed block then unclosed tail stays",
			content:   "ok<thinking>done</thinking> more <thinking>open",
			body:      "ok more <thinking>open",
			reasoning: "done",
		},
		{
			name:    "close before open stays",
			content: "</thinking>plain<thinking>",
			body:    "</thinking>plain<thinking>",
		},
		{
			name:    "case sensitive",
			content: "<Thinking>nope</Thinking>",
			body:    "<Thinking>nope</Thinking>",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body, reasoning := splitInlineThinking(tt.content)
			if body != tt.body || reasoning != tt.reasoning {
				t.Fatalf("splitInlineThinking(%q) = (%q, %q), want (%q, %q)", tt.content, body, reasoning, tt.body, tt.reasoning)
			}
		})
	}
}

func TestDetachInlineThinkingKeepsExistingReasoning(t *testing.T) {
	body, reasoning := detachInlineThinking("answer<thinking>inline</thinking>", "channel")
	if body != "answer" || reasoning != "channel\ninline" {
		t.Fatalf("detachInlineThinking() = (%q, %q)", body, reasoning)
	}
}

func TestFinalizeDetachesClosedInlineThinking(t *testing.T) {
	for _, mode := range []string{"sync", "simulated", "native"} {
		t.Run(mode, func(t *testing.T) {
			sessMgr, err := session.NewManager(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			sess := sessMgr.New()
			cfgMgr, err := config.NewManagerWithDir(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if err := cfgMgr.Set("stream_mode", mode); err != nil {
				t.Fatal(err)
			}
			const raw = "  hello\n<thinking>one</thinking>\nmid<thinking>two</thinking>\nworld  "
			a := &Agent{
				provider:   &staticInlineThinkingProvider{content: raw, reasoning: "channel"},
				sessions:   sessMgr,
				tools:      tool.NewRegistry(),
				cfg:        cfgMgr,
				metrics:    metrics.NewMetrics(),
				contextEst: contextx.NewTokenEstimator(4096),
				contextWin: contextx.NewContextWindow(contextx.DefaultWindowConfig()),
			}
			authorizeTestAgentSandbox(t, a)
			loopCfg := LoopConfig{MaxIterations: 2, Timeout: time.Second, AutoApprove: true, Source: "cli", Foreground: false}
			var got string
			switch mode {
			case "sync":
				result, err := a.RunLoopWithSession(context.Background(), sess, "hi", loopCfg)
				if err != nil {
					t.Fatal(err)
				}
				got = result.Response
			default:
				events, err := a.ChatWithSessionStreamInputWithLoopConfig(context.Background(), sess.ID, TextUserTurnInput("hi"), loopCfg)
				if err != nil {
					t.Fatal(err)
				}
				var streamed strings.Builder
				for evt := range events {
					if evt.Type == ChatEventError {
						t.Fatal(evt.Err)
					}
					if evt.Type == ChatEventContent {
						streamed.WriteString(evt.Content)
					}
					if evt.Type == ChatEventDone {
						got = evt.Content
					}
				}
				if mode == "simulated" && strings.TrimSpace(streamed.String()) != strings.TrimSpace(got) {
					t.Fatalf("simulated content events = %q, done = %q", streamed.String(), got)
				}
				if mode == "simulated" && strings.Contains(streamed.String(), "<thinking>") {
					t.Fatalf("simulated content events kept thinking tags: %q", streamed.String())
				}
			}
			if strings.Contains(got, "<thinking>") || strings.Contains(got, "</thinking>") || !strings.Contains(got, "hello") || !strings.Contains(got, "world") {
				t.Fatalf("visible response = %q", got)
			}
			var assistant *provider.Message
			for i := range sess.GetMessages() {
				msg := sess.GetMessages()[i]
				if msg.Role == "assistant" {
					assistant = &msg
				}
			}
			if assistant == nil {
				t.Fatal("assistant message was not persisted")
			}
			if strings.Contains(assistant.Content, "<thinking>") || strings.Contains(assistant.Content, "</thinking>") || assistant.Content != got {
				t.Fatalf("persisted content = %q, visible = %q", assistant.Content, got)
			}
			if assistant.ReasoningContent != "channel\none\ntwo" {
				t.Fatalf("persisted reasoning = %q", assistant.ReasoningContent)
			}
		})
	}
}

type staticInlineThinkingProvider struct {
	content   string
	reasoning string
}

func (p *staticInlineThinkingProvider) Name() string { return "inline-thinking" }
func (p *staticInlineThinkingProvider) Chat(context.Context, []provider.Message) (*provider.Response, error) {
	return &provider.Response{Content: p.content, ReasoningContent: p.reasoning, FinishReason: "stop"}, nil
}
func (p *staticInlineThinkingProvider) ChatStream(ctx context.Context, messages []provider.Message) (<-chan provider.StreamChunk, error) {
	return p.ChatStreamWithOptions(ctx, messages, provider.CallOptions{})
}
func (p *staticInlineThinkingProvider) ChatStreamWithOptions(ctx context.Context, messages []provider.Message, opts provider.CallOptions) (<-chan provider.StreamChunk, error) {
	if isIntentClassifyCall(messages) {
		ch := make(chan provider.StreamChunk, 2)
		ch <- provider.StreamChunk{Content: `{"profile":"chat","confidence":0.9}`, Done: true}
		close(ch)
		return ch, nil
	}
	ch := make(chan provider.StreamChunk, 4)
	go func() {
		defer close(ch)
		ch <- provider.StreamChunk{ReasoningContent: p.reasoning}
		ch <- provider.StreamChunk{Content: p.content}
		ch <- provider.StreamChunk{Done: true, FinishReason: "stop"}
	}()
	return ch, nil
}
func (p *staticInlineThinkingProvider) Validate() error { return nil }
