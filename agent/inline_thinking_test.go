package agent

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yurika0211/luckyagent-runtime/config"
	"github.com/yurika0211/luckyagent-runtime/contextx"
	"github.com/yurika0211/luckyagent-runtime/metrics"
	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/session"
	"github.com/yurika0211/luckyagent-runtime/tool"
	"github.com/yurika0211/luckyagent-tools/autonomy"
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
			releaseTestSessionManager(t, sessMgr)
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

func TestSplitInlineThinkingSkipsCode(t *testing.T) {
	tests := []struct {
		name      string
		content   string
		body      string
		reasoning string
	}{
		{
			name:      "mid-line ticks do not open a fence",
			content:   "Use a ``` fence to open code\n<thinking>plan</thinking>\nDone",
			body:      "Use a ``` fence to open code\n\nDone",
			reasoning: "plan",
		},
		{
			name:      "mid-line triple ticks still delimit an inline span",
			content:   "See ```<thinking>x</thinking>``` then <thinking>y</thinking>ok",
			body:      "See ```<thinking>x</thinking>``` then ok",
			reasoning: "y",
		},
		{
			name:      "four spaces do not start a fence",
			content:   "    ```\n<thinking>x</thinking>ok",
			body:      "    ```\nok",
			reasoning: "x",
		},
		{
			name:      "mid-line ticks and trailing text do not close an indented fence",
			content:   "   ```txt\r\nuse ```\r\n``` more\r\n<thinking>x</thinking>\r\n  ```` \t\r\n<thinking>y</thinking>",
			body:      "   ```txt\r\nuse ```\r\n``` more\r\n<thinking>x</thinking>\r\n  ```` \t\r\n",
			reasoning: "y",
		},
		{
			name:      "line-start inline code does not open a fence",
			content:   "```<thinking>x</thinking>```\n<thinking>y</thinking>done",
			body:      "```<thinking>x</thinking>```\ndone",
			reasoning: "y",
		},
		{
			name:      "mid-line ticks do not close a fence",
			content:   "```txt\nuse ```\n<thinking>x</thinking>\n```\n<thinking>y</thinking>",
			body:      "```txt\nuse ```\n<thinking>x</thinking>\n```\n",
			reasoning: "y",
		},
		{
			name:    "fenced block keeps tags",
			content: "Use:\n```xml\n<thinking>x</thinking>\n```\ndone",
			body:    "Use:\n```xml\n<thinking>x</thinking>\n```\ndone",
		},
		{
			name:    "inline span keeps tags",
			content: "Write `<thinking>x</thinking>` to start.",
			body:    "Write `<thinking>x</thinking>` to start.",
		},
		{
			name:    "double backtick span keeps tags and inner backtick",
			content: "see ``a ` <thinking>x</thinking>`` ok",
			body:    "see ``a ` <thinking>x</thinking>`` ok",
		},
		{
			name:      "tags outside code are still stripped",
			content:   "<thinking>why</thinking>Use `<thinking>` or:\n```\n<thinking>a</thinking>\n```\n<thinking>more</thinking>end",
			body:      "Use `<thinking>` or:\n```\n<thinking>a</thinking>\n```\nend",
			reasoning: "why\nmore",
		},
		{
			name:    "unclosed fence runs to the end",
			content: "```\n<thinking>x</thinking>",
			body:    "```\n<thinking>x</thinking>",
		},
		{
			name:      "longer fence is not closed by a shorter run",
			content:   "````\n```\n<thinking>x</thinking>\n````\n<thinking>y</thinking>",
			body:      "````\n```\n<thinking>x</thinking>\n````\n",
			reasoning: "y",
		},
		{
			name:      "unmatched backtick is literal and does not protect later tags",
			content:   "it`s fine\n<thinking>x</thinking>ok",
			body:      "it`s fine\nok",
			reasoning: "x",
		},
		{
			name:      "span does not cross a newline",
			content:   "a ` b\n<thinking>x</thinking> c `",
			body:      "a ` b\n c `",
			reasoning: "x",
		},
		{
			name:    "blank closed block is dropped",
			content: "<thinking></thinking>answer",
			body:    "answer",
		},
		{
			name:      "blank block does not add a separator",
			content:   "<thinking> </thinking>a<thinking>x</thinking>b",
			body:      "ab",
			reasoning: "x",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body, reasoning := splitInlineThinking(tt.content)
			if body != tt.body || reasoning != tt.reasoning {
				t.Fatalf("splitInlineThinking(%q) = (%q, %q), want (%q, %q)", tt.content, body, reasoning, tt.body, tt.reasoning)
			}
			detached, detachedReasoning := detachInlineThinking(tt.content, "")
			if detached != tt.body || detachedReasoning != tt.reasoning {
				t.Fatalf("detachInlineThinking(%q) = (%q, %q), want (%q, %q)", tt.content, detached, detachedReasoning, tt.body, tt.reasoning)
			}
		})
	}
}

// Feeding a growing buffer in any chunking must produce, in total, exactly the
// one-shot split, and must never produce output for text it later reinterprets.
func TestInlineThinkingScannerChunkingInvariant(t *testing.T) {
	inputs := []string{
		"plain answer",
		"<thinking>plan</thinking>answer",
		"A<thinking>one</thinking>B<thinking>two</thinking>C",
		"answer <thinking>still thinking",
		"ok<thinking>done</thinking> more <thinking>open",
		"x < y <th <thinking not a tag <thinking>t</thinking>",
		"Use `<thinking>x</thinking>` and ``<thinking>y</thinking>`` then <thinking>z</thinking>.",
		"```go\n<thinking>x</thinking>\n```\n<thinking>y</thinking>tail",
		"Use a ``` fence\n<thinking>x</thinking>done",
		"```<thinking>x</thinking>```\n<thinking>y</thinking>done",
		"   ```txt\r\nuse ```\r\n``` more\r\n<thinking>x</thinking>\r\n  ```` \t\r\n<thinking>y</thinking>",
		"```\n<thinking>never closed fence</thinking>",
		"it`s <thinking>a</thinking> one-liner with a stray tick",
		"`open span\n<thinking>a</thinking>",
		"<thinking></thinking>blank<thinking>b</thinking>",
		"<thinking><thinking>nested</thinking>after",
		"边界<thinking>中文思考</thinking>正文",
	}
	for _, input := range inputs {
		wantBody, wantReasoning := splitInlineThinking(input)
		for size := 1; size <= len(input); size++ {
			var scan inlineThinkingScanner
			var body, reasoning strings.Builder
			for end := size; ; end += size {
				final := end >= len(input)
				if final {
					end = len(input)
				}
				vis, thought := scan.advance(input[:end], final)
				body.WriteString(vis)
				reasoning.WriteString(thought)
				if final {
					break
				}
			}
			if body.String() != wantBody || reasoning.String() != wantReasoning {
				t.Fatalf("input %q chunk %d: got (%q, %q), want (%q, %q)", input, size, body.String(), reasoning.String(), wantBody, wantReasoning)
			}
		}
	}
}

func TestInlineThinkingStreamHoldsPartialTags(t *testing.T) {
	var s inlineThinkingStream
	var visible, thoughts []string
	feed := func(raw string, final bool) {
		if thought := s.feed(raw, final, ""); thought != "" {
			thoughts = append(thoughts, thought)
		}
		if pending := s.release(); pending != "" {
			visible = append(visible, pending)
		}
	}
	feed("Hello <think", false)
	if len(visible) != 1 || visible[0] != "Hello " {
		t.Fatalf("partial opening tag leaked: %q", visible)
	}
	feed("Hello <thinking>pla", false)
	feed("Hello <thinking>plan</thi", false)
	if len(visible) != 1 || len(thoughts) != 0 {
		t.Fatalf("held text leaked: visible=%q thoughts=%q", visible, thoughts)
	}
	feed("Hello <thinking>plan</thinking>world", false)
	if got := strings.Join(visible, ""); got != "Hello world" || strings.Join(thoughts, "") != "plan" {
		t.Fatalf("visible=%q thoughts=%q", got, thoughts)
	}
	feed("Hello <thinking>plan</thinking>world <thinking>never", false)
	if thought := s.feed("Hello <thinking>plan</thinking>world <thinking>never", true, ""); thought != "" {
		t.Fatalf("unclosed tag produced thought %q", thought)
	}
	visible = append(visible, s.unsent())
	if got := strings.Join(visible, ""); got != "Hello world <thinking>never" {
		t.Fatalf("unclosed tag not released at the end: %q", got)
	}
}

type thinkingRound struct {
	chunks    []string
	reasoning string
	toolCall  string // tool name; empty for a final answer
}

// scriptedThinkingProvider answers a conversation in two phases: until a tool
// result is in the history it replays rounds[0], afterwards rounds[1].
type scriptedThinkingProvider struct {
	rounds []thinkingRound
	mu     sync.Mutex
	seen   [][]provider.Message
}

func (p *scriptedThinkingProvider) round(messages []provider.Message) thinkingRound {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.seen = append(p.seen, append([]provider.Message(nil), messages...))
	for _, m := range messages {
		if m.Role == "tool" && len(p.rounds) > 1 {
			return p.rounds[1]
		}
	}
	return p.rounds[0]
}

func (p *scriptedThinkingProvider) Name() string    { return "scripted-thinking" }
func (p *scriptedThinkingProvider) Validate() error { return nil }
func (p *scriptedThinkingProvider) Chat(_ context.Context, messages []provider.Message) (*provider.Response, error) {
	if isIntentClassifyCall(messages) {
		return &provider.Response{Content: `{"profile":"chat","confidence":0.9}`}, nil
	}
	r := p.round(messages)
	resp := &provider.Response{Content: strings.Join(r.chunks, ""), ReasoningContent: r.reasoning, FinishReason: "stop"}
	if r.toolCall != "" {
		resp.ToolCalls = []provider.ToolCall{{ID: "call-1", Name: r.toolCall, Arguments: "{}"}}
	}
	return resp, nil
}
func (p *scriptedThinkingProvider) ChatStream(ctx context.Context, messages []provider.Message) (<-chan provider.StreamChunk, error) {
	ch := make(chan provider.StreamChunk, 16)
	if isIntentClassifyCall(messages) {
		ch <- provider.StreamChunk{Content: `{"profile":"chat","confidence":0.9}`, Done: true}
		close(ch)
		return ch, nil
	}
	r := p.round(messages)
	go func() {
		defer close(ch)
		if r.reasoning != "" {
			ch <- provider.StreamChunk{ReasoningContent: r.reasoning}
		}
		for _, c := range r.chunks {
			ch <- provider.StreamChunk{Content: c}
		}
		if r.toolCall != "" {
			ch <- provider.StreamChunk{ToolCallDeltas: []provider.StreamToolCallDelta{{Index: 0, ID: "call-1", Name: r.toolCall, Arguments: "{}"}}}
		}
		ch <- provider.StreamChunk{Done: true, FinishReason: "stop"}
	}()
	return ch, nil
}

func newScriptedThinkingAgent(t *testing.T, mode string, p provider.Provider) (*Agent, *session.Session) {
	t.Helper()
	sessMgr, err := session.NewManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	releaseTestSessionManager(t, sessMgr)
	cfgMgr, err := config.NewManagerWithDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := cfgMgr.Set("stream_mode", mode); err != nil {
		t.Fatal(err)
	}
	a := &Agent{
		provider:   p,
		sessions:   sessMgr,
		tools:      tool.NewRegistry(),
		cfg:        cfgMgr,
		metrics:    metrics.NewMetrics(),
		contextEst: contextx.NewTokenEstimator(4096),
		contextWin: contextx.NewContextWindow(contextx.DefaultWindowConfig()),
	}
	a.gateway = tool.NewGateway(a.tools)
	a.tools.Register(&tool.Tool{Name: "probe_tool", Permission: tool.PermAuto, Handler: func(map[string]any) (string, error) { return "probe-result", nil }})
	authorizeTestAgentSandbox(t, a)
	return a, sessMgr.New()
}

type thinkingRun struct {
	content   []string // content event payloads, in order
	reasoning []string // reasoning event payloads, in order
	done      string
}

func runScriptedThinking(t *testing.T, mode string, p *scriptedThinkingProvider) (thinkingRun, *session.Session) {
	t.Helper()
	a, sess := newScriptedThinkingAgent(t, mode, p)
	loopCfg := LoopConfig{MaxIterations: 4, Timeout: 5 * time.Second, AutoApprove: true, Source: "cli"}
	var run thinkingRun
	if mode == "sync" {
		result, err := a.RunLoopWithSession(context.Background(), sess, "hi", loopCfg)
		if err != nil {
			t.Fatal(err)
		}
		run.done = result.Response
		return run, sess
	}
	events, err := a.ChatWithSessionStreamInputWithLoopConfig(context.Background(), sess.ID, TextUserTurnInput("hi"), loopCfg)
	if err != nil {
		t.Fatal(err)
	}
	for evt := range events {
		switch evt.Type {
		case ChatEventError:
			t.Fatal(evt.Err)
		case ChatEventContent:
			run.content = append(run.content, evt.Content)
		case ChatEventReasoningContent:
			run.reasoning = append(run.reasoning, evt.Content)
		case ChatEventDone:
			run.done = evt.Content
		}
	}
	return run, sess
}

func assistantMessages(sess *session.Session) []provider.Message {
	var out []provider.Message
	for _, m := range sess.GetMessages() {
		if m.Role == "assistant" {
			out = append(out, m)
		}
	}
	return out
}

func TestNativeStreamFiltersInlineThinkingAcrossChunks(t *testing.T) {
	tests := []struct {
		name          string
		chunks        []string
		wantContent   string
		wantReasoning string
	}{
		{"split open and close tags", []string{"<think", "ing>plan</thi", "nking>answer"}, "answer", "plan"},
		{"one byte at a time", strings.Split("<thinking>plan</thinking>answer", ""), "answer", "plan"},
		{"text before and after", []string{"Hi <", "thinking>a</thinking> th", "ere <thinking>b</think", "ing>!"}, "Hi  there !", "a\nb"},
		{"unclosed tag stays visible at stream end", []string{"ans <think", "ing>still going"}, "ans <thinking>still going", ""},
		{"partial tag at stream end stays visible", []string{"x <thin"}, "x <thin", ""},
		{"stray mid-line ticks", []string{"Use a `", "`` fence\n<think", "ing>x</thi", "nking>ok"}, "Use a ``` fence\nok", "x"},
		{"fenced code is not thinking", []string{"```\n<think", "ing>x</thinking>\n``", "`\nok"}, "```\n<thinking>x</thinking>\n```\nok", ""},
		{"composes with text-call holding", []string{"<think", "ing>p</thinking>", "<b", "ar>"}, "<bar>", "p"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			run, sess := runScriptedThinking(t, "native", &scriptedThinkingProvider{rounds: []thinkingRound{{chunks: tt.chunks}}})
			if got := strings.Join(run.content, ""); got != tt.wantContent {
				t.Fatalf("content events = %q (%q), want %q", got, run.content, tt.wantContent)
			}
			if got := strings.Join(run.reasoning, ""); got != tt.wantReasoning {
				t.Fatalf("reasoning events = %q, want %q", got, tt.wantReasoning)
			}
			if run.done != tt.wantContent {
				t.Fatalf("done = %q, want %q", run.done, tt.wantContent)
			}
			msgs := assistantMessages(sess)
			if len(msgs) != 1 || msgs[0].Content != tt.wantContent || msgs[0].ReasoningContent != tt.wantReasoning {
				t.Fatalf("persisted = %+v", msgs)
			}
		})
	}
}

func TestForegroundNativeStreamFiltersInlineThinking(t *testing.T) {
	a, _ := newScriptedThinkingAgent(t, "native", &scriptedThinkingProvider{rounds: []thinkingRound{{chunks: []string{"<think", "ing>plan</thi", "nking>answer ", "<thinking>open"}}}})
	var content, reasoning []string
	cfg := LoopConfig{emit: func(_ context.Context, evt ChatEvent) {
		switch evt.Type {
		case ChatEventContent:
			content = append(content, evt.Content)
		case ChatEventReasoningContent:
			reasoning = append(reasoning, evt.Content)
		}
	}}
	resp, err := a.foregroundModelCall(context.Background(), []provider.Message{{Role: "user", Content: "hi"}}, provider.CallOptions{}, cfg, a.baseProviderSnapshot())
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(content, ""); got != "answer <thinking>open" {
		t.Fatalf("content events = %q", content)
	}
	if got := strings.Join(reasoning, ""); got != "plan" {
		t.Fatalf("reasoning events = %q", reasoning)
	}
	if resp.Content != "<thinking>plan</thinking>answer <thinking>open" {
		t.Fatalf("response must stay raw for the durable loop to detach: %q", resp.Content)
	}
}

func TestToolRoundsDetachInlineThinking(t *testing.T) {
	for _, mode := range []string{"sync", "simulated", "native"} {
		t.Run(mode, func(t *testing.T) {
			p := &scriptedThinkingProvider{rounds: []thinkingRound{
				{chunks: []string{"<think", "ing>plan</thi", "nking>checking"}, toolCall: "probe_tool"},
				{chunks: []string{"<think", "ing>review</thinking>", "answer"}},
			}}
			run, sess := runScriptedThinking(t, mode, p)
			if run.done != "answer" {
				t.Fatalf("done = %q", run.done)
			}
			for _, evt := range append(append([]string{}, run.content...), run.reasoning...) {
				if strings.Contains(evt, "<think") || strings.Contains(evt, "</think") {
					t.Fatalf("event leaked a thinking tag: %q", evt)
				}
			}
			if mode == "native" {
				if got := strings.Join(run.content, ""); got != "checkinganswer" {
					t.Fatalf("native content events = %q", got)
				}
			}
			if mode != "sync" {
				if got := strings.Join(run.reasoning, ""); got != "planreview" {
					t.Fatalf("reasoning events = %q", got)
				}
			}
			msgs := assistantMessages(sess)
			if len(msgs) != 2 {
				t.Fatalf("assistant messages = %+v", msgs)
			}
			if len(msgs[0].ToolCalls) != 1 || msgs[0].Content != "checking" || msgs[0].ReasoningContent != "plan" {
				t.Fatalf("persisted tool round = %+v", msgs[0])
			}
			if msgs[1].Content != "answer" || msgs[1].ReasoningContent != "review" {
				t.Fatalf("persisted final = %+v", msgs[1])
			}
			// The model must not see its own raw tags fed back next round.
			p.mu.Lock()
			defer p.mu.Unlock()
			for _, seen := range p.seen {
				for _, m := range seen {
					if m.Role == "assistant" && (strings.Contains(m.Content, "<thinking>") || strings.Contains(m.Content, "</thinking>")) {
						t.Fatalf("raw tags fed back to context: %+v", m)
					}
				}
			}
		})
	}
}

func TestDurableToolRoundDetachesInlineThinking(t *testing.T) {
	a, sess, _, _, cfg := durableHarness(t, durableCheckpoint{})
	a.tools.Register(&tool.Tool{Name: "perform_operation", Permission: tool.PermAuto, Handler: func(map[string]any) (string, error) { return "evidence", nil }})
	round := 0
	a.provider = &durableScriptProvider{chat: func(_ context.Context, messages []provider.Message) (*provider.Response, error) {
		if strings.HasPrefix(messages[0].Content, "Review whether") {
			return &provider.Response{Content: verifiedAssessment}, nil
		}
		round++
		if round == 1 {
			call := provider.ToolCall{ID: "call-1", Name: "perform_operation", Arguments: "{}"}
			return &provider.Response{Content: "<thinking>plan</thinking>running", ReasoningContent: "channel", ToolCalls: []provider.ToolCall{call}}, nil
		}
		return &provider.Response{Content: "Completed with evidence"}, nil
	}}
	cfg.MaxIterations = 8
	if _, err := a.RunLoopWithSession(context.Background(), sess, "perform requested operation", cfg); err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, m := range sess.GetMessages() {
		if m.Role == "assistant" && len(m.ToolCalls) > 0 {
			found = true
			if m.Content != "running" || m.ReasoningContent != "channel\nplan" {
				t.Fatalf("persisted durable tool round = %+v", m)
			}
		}
	}
	if !found {
		t.Fatal("tool round was not persisted")
	}
}

func TestDurableLengthContinuationKeepsReasoning(t *testing.T) {
	a, sess, _, _, cfg := durableHarness(t, durableCheckpoint{})
	round := 0
	a.provider = &durableScriptProvider{chat: func(_ context.Context, messages []provider.Message) (*provider.Response, error) {
		if strings.HasPrefix(messages[0].Content, "Review whether") {
			return &provider.Response{Content: verifiedAssessment}, nil
		}
		round++
		if round == 1 {
			return &provider.Response{Content: "<thinking>first</thinking>partial ", ReasoningContent: "chan1", FinishReason: "length"}, nil
		}
		return &provider.Response{Content: "<thinking>second</thinking>rest", ReasoningContent: "chan2", FinishReason: "stop"}, nil
	}}
	cfg.MaxIterations = 8
	result, err := a.RunLoopWithSession(context.Background(), sess, "perform requested operation", cfg)
	if err != nil && !errors.Is(err, autonomy.ErrBlocked) {
		t.Fatal(err)
	}
	if result == nil || result.Response != "partial rest" {
		t.Fatalf("result = %+v err=%v", result, err)
	}
	msgs := assistantMessages(sess)
	if len(msgs) == 0 {
		t.Fatal("final answer was not persisted")
	}
	last := msgs[len(msgs)-1]
	if last.Content != "partial rest" || last.ReasoningContent != "chan1\nfirst\nchan2\nsecond" {
		t.Fatalf("persisted final = %+v", last)
	}
}
