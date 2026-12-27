package agent

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/session"
	"github.com/yurika0211/luckyagent-runtime/turn"
)

// intentModelHarness returns an agent whose provider records every classifier
// user message and answers with reply.
func intentModelHarness(t *testing.T, reply func(context.Context) (*provider.Response, error)) (*Agent, LoopConfig, *[]string) {
	t.Helper()
	a, _, cfg := foregroundHarness(t)
	cfg.Foreground = false
	cfg.Execution = nil
	var seen []string
	a.provider = &foregroundProvider{chat: func(ctx context.Context, messages []provider.Message) (*provider.Response, error) {
		if len(messages) != 2 || !strings.HasPrefix(messages[0].Content, "Classify the user's request") {
			t.Fatalf("classifier messages = %+v", messages)
		}
		seen = append(seen, messages[1].Content)
		return reply(ctx)
	}}
	return a, cfg, &seen
}

func intentTestSession(t *testing.T, messages ...provider.Message) *session.Session {
	t.Helper()
	sess := session.NewSession("intent-"+strings.ReplaceAll(t.Name(), "/", "-"), t.TempDir())
	for _, msg := range messages {
		if err := sess.AddProviderMessageWithError(msg); err != nil {
			t.Fatal(err)
		}
	}
	return sess
}

func modelReply(content string) func(context.Context) (*provider.Response, error) {
	return func(context.Context) (*provider.Response, error) {
		return &provider.Response{Content: content}, nil
	}
}

func TestIntentHardRulesSkipModel(t *testing.T) {
	a, cfg, seen := intentModelHarness(t, modelReply(`{"profile":"code_task","confidence":0.9}`))
	snap := providerSnapshot{provider: a.provider}
	sess := intentTestSession(t, provider.Message{Role: "assistant", Content: "上一轮结论"})
	cases := []struct {
		name string
		text string
		cfg  func(LoopConfig) LoopConfig
	}{
		{"execution", "修改 main.go", func(c LoopConfig) LoopConfig { c.Execution = markerDurable{}; return c }},
		{"foreground", "修改 main.go", func(c LoopConfig) LoopConfig { c.Foreground = true; return c }},
		{"empty", "   ", func(c LoopConfig) LoopConfig { return c }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := tc.cfg(cfg)
			got := a.classifyRequestProfileWithModel(context.Background(), intentRoutingInput{Text: tc.text, Session: sess}, c, snap)
			want := classifyRequestProfile(tc.text, c)
			if got != want {
				t.Fatalf("got %+v, want %+v", got, want)
			}
		})
	}
	if len(*seen) != 0 {
		t.Fatalf("hard rules called the model %d times", len(*seen))
	}
}

func TestIntentIssueSentencesReachModel(t *testing.T) {
	for _, text := range []string{"不要修改任何文件，只解释原理", "运行和编译有什么区别"} {
		t.Run(text, func(t *testing.T) {
			a, cfg, seen := intentModelHarness(t, modelReply(`{"profile":"chat","confidence":0.9}`))
			got := a.classifyRequestProfileWithModel(context.Background(), intentRoutingInput{Text: text}, cfg, providerSnapshot{provider: a.provider})
			if got.Profile != RequestProfileChat || got.Source != "model_intent" || len(*seen) != 1 {
				t.Fatalf("got %+v calls=%d", got, len(*seen))
			}
		})
	}
}

func TestIntentRoutingContextCarriesPreviousOptions(t *testing.T) {
	a, cfg, seen := intentModelHarness(t, modelReply(`{"profile":"code_task","confidence":0.9}`))
	sess := intentTestSession(t,
		provider.Message{Role: "user", Content: "这个模块有什么改法"},
		provider.Message{Role: "assistant", Content: "第一种方案是重写模块，第二种方案是只改测试。"},
	)
	got := a.classifyRequestProfileWithModel(context.Background(), intentRoutingInput{Text: "按照第二种方案来吧", Session: sess}, cfg, providerSnapshot{provider: a.provider})
	if got.Profile != RequestProfileCodeTask || got.Source != "model_intent" || len(*seen) != 1 {
		t.Fatalf("got %+v calls=%d", got, len(*seen))
	}
	user := (*seen)[0]
	if !strings.Contains(user, "第二种方案是只改测试") {
		t.Fatalf("classifier input lacks the previous options:\n%s", user)
	}
	if !strings.HasSuffix(user, "<request>\n按照第二种方案来吧\n</request>") {
		t.Fatalf("request is not the fenced tail:\n%s", user)
	}
}

func TestIntentContinueUsesSessionTaskState(t *testing.T) {
	down := func(context.Context) (*provider.Response, error) { return nil, errors.New("down") }
	cases := []struct {
		name       string
		messages   []provider.Message
		wantState  string
		wantSource string
		want       RequestProfile
	}{
		{
			name: "final answer",
			messages: []provider.Message{
				{Role: "user", Content: "修复 parser 的测试"},
				{Role: "assistant", Content: "已经修好，结论是边界条件写反了。"},
			},
			wantState:  "previous_task=done",
			wantSource: intentFallbackSourcePrefix + "fallback_needs_tools",
			want:       RequestProfileToolTask,
		},
		{
			name: "stopped on tool row",
			messages: []provider.Message{
				{Role: "user", Content: "修复 parser 的测试"},
				{Role: "assistant", ToolCalls: []provider.ToolCall{{ID: "c1", Name: "bash", Arguments: `{"cmd":"go test"}`}}},
				{Role: "tool", ToolCallID: "c1", Name: "bash", Content: "FAIL"},
			},
			wantState:  "previous_task=open",
			wantSource: intentFallbackSourcePrefix + "session_continue",
			want:       RequestProfileCodeTask,
		},
		{
			name: "pending subagent notice",
			messages: []provider.Message{
				{Role: "assistant", Content: "先做了一半。\n\n" + runningTaskNoticePrefix + " t1. Use subagent action=wait"},
			},
			wantState:  "previous_task=open",
			wantSource: intentFallbackSourcePrefix + "session_continue",
			want:       RequestProfileCodeTask,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, cfg, seen := intentModelHarness(t, down)
			cfg.inheritProfile = RequestProfileCodeTask
			sess := intentTestSession(t, tc.messages...)
			got := a.classifyRequestProfileWithModel(context.Background(), intentRoutingInput{Text: "继续", Session: sess}, cfg, providerSnapshot{provider: a.provider})
			if got.Profile != tc.want || got.Source != tc.wantSource {
				t.Fatalf("got %+v, want %s from %s", got, tc.want, tc.wantSource)
			}
			if len(*seen) != 1 || !strings.Contains((*seen)[0], tc.wantState) || !strings.Contains((*seen)[0], "last_profile=code_task") {
				t.Fatalf("classifier input:\n%v", *seen)
			}
		})
	}

	t.Run("no session messages", func(t *testing.T) {
		a, cfg, _ := intentModelHarness(t, down)
		cfg.inheritProfile = RequestProfileCodeTask
		got := a.classifyRequestProfileWithModel(context.Background(), intentRoutingInput{Text: "继续", Session: intentTestSession(t)}, cfg, providerSnapshot{provider: a.provider})
		want := classifyRequestProfile("继续", cfg)
		if want.Source != "session_continue" || got.Profile != want.Profile || got.Source != intentFallbackSourcePrefix+want.Source {
			t.Fatalf("got %+v, keyword result %+v", got, want)
		}
	})
}

func TestBuildIntentRoutingContextKeepsOnlyShortText(t *testing.T) {
	var history []provider.Message
	for i := 0; i < 5; i++ {
		history = append(history,
			provider.Message{Role: "user", Content: "问题 " + string(rune('A'+i))},
			provider.Message{Role: "assistant", Content: "回答 " + string(rune('A'+i)), ReasoningContent: "SECRET_REASONING"},
		)
	}
	history = append(history,
		provider.Message{Role: "assistant", ToolCalls: []provider.ToolCall{{ID: "c1", Name: "read", Arguments: `{"path":"SECRET_ARGS"}`}}},
		provider.Message{Role: "tool", ToolCallID: "c1", Name: "read", Content: "SECRET_TOOL_RESULT"},
		provider.Message{Role: "system", Content: "SECRET_SYSTEM"},
	)
	attachments := []turn.Attachment{
		{Type: turn.AttachmentImage, FileName: "screen.png", FilePath: "/tmp/SECRET_PATH.png", FileURL: "https://example.invalid/SECRET_URL", Data: []byte("SECRET_DATA")},
		{FileName: "notes.txt"},
	}
	rc := buildIntentRoutingContext("  看一下这张图  ", history, attachments, RequestProfileToolTask, defaultIntentRoutingMaxTokens)

	if rc.Text != "看一下这张图" || rc.TaskState != intentTaskOpen || rc.LastProfile != RequestProfileToolTask {
		t.Fatalf("context = %+v", rc)
	}
	wantHistory := []intentRoutingTurn{
		{"user", "问题 C"}, {"assistant", "回答 C"},
		{"user", "问题 D"}, {"assistant", "回答 D"},
		{"user", "问题 E"}, {"assistant", "回答 E"},
	}
	if !reflect.DeepEqual(rc.History, wantHistory) {
		t.Fatalf("history = %+v", rc.History)
	}
	rendered := rc.render()
	if strings.Contains(rendered, "SECRET") {
		t.Fatalf("routing context leaked hidden fields:\n%s", rendered)
	}
	for _, want := range []string{"attachments=image:screen.png, file:notes.txt", "previous_task=open", "last_profile=tool_task", "<request>\n看一下这张图\n</request>"} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("missing %q in:\n%s", want, rendered)
		}
	}
}

func TestBuildIntentRoutingContextStartsAfterCompactBoundary(t *testing.T) {
	history := []provider.Message{
		{Role: "user", Content: "OLD_QUESTION"},
		{Role: "assistant", Content: "OLD_ANSWER"},
		session.CompactBoundaryMessage(session.CompactMetadata{ID: "c1", Trigger: "auto", Summary: "OLD_SUMMARY"}),
		{Role: "user", Content: "新问题"},
		{Role: "assistant", Content: "新回答"},
	}
	rc := buildIntentRoutingContext("继续", history, nil, "", defaultIntentRoutingMaxTokens)
	rendered := rc.render()
	if strings.Contains(rendered, "OLD_") {
		t.Fatalf("rows before the compact boundary leaked:\n%s", rendered)
	}
	if len(rc.History) != 2 || rc.TaskState != intentTaskDone {
		t.Fatalf("context = %+v", rc)
	}
}

func TestBuildIntentRoutingContextTrimKeepsRequest(t *testing.T) {
	history := []provider.Message{
		{Role: "user", Content: strings.Repeat("很长的旧问题", 60)},
		{Role: "assistant", Content: strings.Repeat("很长的旧回答", 60)},
		{Role: "user", Content: "最近的问题"},
		{Role: "assistant", Content: "最近的回答"},
	}
	attachments := []turn.Attachment{{Type: turn.AttachmentDocument, FileName: "spec.pdf"}}
	full := buildIntentRoutingContext("按第二种来", history, attachments, RequestProfileCodeTask, defaultIntentRoutingMaxTokens)
	if len(full.History) != 4 {
		t.Fatalf("default cap trimmed history: %+v", full.History)
	}

	est := intentRoutingTokens("", full.render())
	small := buildIntentRoutingContext("按第二种来", history, attachments, RequestProfileCodeTask, est/2)
	if len(small.History) == 0 || len(small.History) >= len(full.History) {
		t.Fatalf("cap %d kept %d rows", est/2, len(small.History))
	}
	if small.History[len(small.History)-1].Text != "最近的回答" {
		t.Fatalf("trim dropped the newest row first: %+v", small.History)
	}
	if !strings.Contains(small.render(), "<request>\n按第二种来\n</request>") {
		t.Fatalf("request lost:\n%s", small.render())
	}

	long := strings.Repeat("只有请求本身就超过上限。", 40)
	tiny := buildIntentRoutingContext(long, history, attachments, RequestProfileCodeTask, 8)
	if len(tiny.History) != 0 || len(tiny.Attachments) != 0 || tiny.Text != long {
		t.Fatalf("tiny cap = %+v", tiny)
	}
	if !strings.Contains(tiny.render(), "last_profile=code_task") {
		t.Fatalf("last_profile dropped:\n%s", tiny.render())
	}
}

func TestIntentTaskStateFromHistory(t *testing.T) {
	cases := []struct {
		name     string
		messages []provider.Message
		want     intentTaskState
	}{
		{"empty", nil, intentTaskUnknown},
		{"user last", []provider.Message{{Role: "assistant", Content: "答"}, {Role: "user", Content: "问"}}, intentTaskUnknown},
		{"final answer", []provider.Message{{Role: "assistant", Content: "答"}}, intentTaskDone},
		{"answer then system", []provider.Message{{Role: "assistant", Content: "答"}, {Role: "system", Content: "note"}}, intentTaskDone},
		{"tool row", []provider.Message{{Role: "tool", Content: "out"}}, intentTaskOpen},
		{"tool calls", []provider.Message{{Role: "assistant", ToolCalls: []provider.ToolCall{{ID: "c1", Name: "bash"}}}}, intentTaskOpen},
		{"pending notice", []provider.Message{{Role: "assistant", Content: runningTaskNoticePrefix + " t1."}}, intentTaskOpen},
		{"blank assistant", []provider.Message{{Role: "assistant", Content: "  "}}, intentTaskUnknown},
	}
	for _, tc := range cases {
		if got := intentTaskStateFromHistory(tc.messages); got != tc.want {
			t.Errorf("%s: got %s, want %s", tc.name, got, tc.want)
		}
	}
}

func TestIntentModelFailuresFallBackWithPrefix(t *testing.T) {
	old := intentRouterTimeout
	intentRouterTimeout = 30 * time.Millisecond
	t.Cleanup(func() { intentRouterTimeout = old })

	cases := []struct {
		name   string
		reply  func(context.Context) (*provider.Response, error)
		result string
	}{
		{"error", func(context.Context) (*provider.Response, error) { return nil, errors.New("down") }, "fallback_error"},
		{"timeout", func(ctx context.Context) (*provider.Response, error) { <-ctx.Done(); return nil, ctx.Err() }, "fallback_timeout"},
		{"empty body", modelReply("  "), "fallback_empty"},
		{"nil response", func(context.Context) (*provider.Response, error) { return nil, nil }, "fallback_empty"},
		{"non json", modelReply("code please"), "fallback_invalid"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, cfg, seen := intentModelHarness(t, tc.reply)
			for _, text := range []string{"运行测试并修复失败", "查一下当前目录", "随便一句"} {
				got := a.classifyRequestProfileWithModel(context.Background(), intentRoutingInput{Text: text}, cfg, providerSnapshot{provider: a.provider})
				want := classifyRequestProfile(text, cfg)
				if got.Profile != want.Profile || got.Source != intentFallbackSourcePrefix+want.Source || got.Source == "model_intent" {
					t.Fatalf("%q: got %+v, keyword %+v", text, got, want)
				}
			}
			if len(*seen) != 3 {
				t.Fatalf("calls = %d", len(*seen))
			}
			m := a.executionMetrics()
			m.mu.Lock()
			counter := m.intentRoutes[tc.result]
			m.mu.Unlock()
			if counter == nil || counter.Load() != 3 {
				t.Fatalf("%s counter = %v", tc.result, counter)
			}
		})
	}
}

func TestIntentModelCanceledParentIsNotTimeout(t *testing.T) {
	a, cfg, seen := intentModelHarness(t, func(ctx context.Context) (*provider.Response, error) { return nil, ctx.Err() })
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	got := a.classifyRequestProfileWithModel(ctx, intentRoutingInput{Text: "随便一句"}, cfg, providerSnapshot{provider: a.provider})
	if len(*seen) != 0 {
		t.Errorf("canceled turn made %d classifier calls", len(*seen))
	}
	if !strings.HasPrefix(got.Source, intentFallbackSourcePrefix) {
		t.Fatalf("got %+v", got)
	}
	if out := a.MetricsPrometheus(); !strings.Contains(out, `lh_intent_route_total{result="fallback_canceled"} 1`) {
		t.Fatalf("metrics:\n%s", out)
	}
}

func TestIntentRoutingTokensIsStable(t *testing.T) {
	rc := buildIntentRoutingContext("按照第二种方案来吧", []provider.Message{
		{Role: "user", Content: "这个模块有什么改法"},
		{Role: "assistant", Content: "第一种方案是重写模块，第二种方案是只改测试。"},
	}, nil, RequestProfileToolTask, defaultIntentRoutingMaxTokens)
	got := intentRoutingTokens(intentRouterSystemPrompt, rc.render())
	if again := intentRoutingTokens(intentRouterSystemPrompt, rc.render()); again != got {
		t.Fatalf("estimate changed: %d then %d", got, again)
	}
	// The prompt gained the confidence field, its framing, and the
	// read-without-modifying disambiguation.
	const want = 321
	if got != want {
		t.Fatalf("tokens = %d, want %d", got, want)
	}
}

func TestIntentMetricsExport(t *testing.T) {
	a, cfg, _ := intentModelHarness(t, func(context.Context) (*provider.Response, error) {
		return &provider.Response{Content: `{"profile":"chat","confidence":0.9}`, TokensUsed: 128}, nil
	})
	a.classifyRequestProfileWithModel(context.Background(), intentRoutingInput{Text: "运行和编译有什么区别"}, cfg, providerSnapshot{provider: a.provider})
	out := a.MetricsPrometheus()
	for _, want := range []string{
		`lh_intent_route_total{result="model"} 1`,
		"lh_intent_route_tokens_total 128",
		"lh_intent_route_seconds_count 1",
		"# TYPE lh_intent_route_seconds histogram",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
}

func TestIntentRouterPromptHasOneCopy(t *testing.T) {
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	var hits []string
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if name := d.Name(); name == ".git" || name == "node_modules" || name == "vendor" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for range strings.Count(string(data), "Classify the user's request") {
			hits = append(hits, path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || !strings.HasSuffix(hits[0], filepath.Join("agent", "intent_router.go")) {
		t.Fatalf("classifier prompt copies = %v", hits)
	}
}

func TestIntentClassificationLeavesDisabledToolsAlone(t *testing.T) {
	a, cfg, _ := intentModelHarness(t, modelReply(`{"profile":"chat","confidence":0.9}`))
	cfg.DisabledTools = []string{"bash", "write_file"}
	decision := a.classifyRequestProfileWithModel(context.Background(), intentRoutingInput{Text: "不要修改任何文件，只解释原理"}, cfg, providerSnapshot{provider: a.provider})
	applyRequestProfileDecision(&cfg, decision)
	if !reflect.DeepEqual(cfg.DisabledTools, []string{"bash", "write_file"}) {
		t.Fatalf("DisabledTools = %v", cfg.DisabledTools)
	}
}

// Both entry points hand the live session to the classifier. The current
// user message is not yet in the session, so it appears only in <request>.
func TestIntentRoutingWiredIntoLoopAndStream(t *testing.T) {
	for _, entry := range []string{"loop", "stream"} {
		t.Run(entry, func(t *testing.T) {
			a, sess, cfg := foregroundHarness(t)
			cfg.Foreground = false
			cfg.Execution = nil
			if err := a.cfg.Set("agent.foreground.enabled", "false"); err != nil {
				t.Fatal(err)
			}
			for _, msg := range []provider.Message{
				{Role: "user", Content: "这个模块有什么改法"},
				{Role: "assistant", Content: "第一种方案是重写模块，第二种方案是只改测试。"},
			} {
				if err := sess.AddProviderMessageWithError(msg); err != nil {
					t.Fatal(err)
				}
			}
			var classifier []string
			a.provider = &foregroundProvider{chat: func(_ context.Context, messages []provider.Message) (*provider.Response, error) {
				if len(messages) > 0 && strings.HasPrefix(messages[0].Content, "Classify the user's request") {
					classifier = append(classifier, messages[len(messages)-1].Content)
					return &provider.Response{Content: `{"profile":"chat","confidence":0.9}`}, nil
				}
				return &provider.Response{Content: "好的，按第二种来。"}, nil
			}}
			const text = "按照第二种方案来吧"
			switch entry {
			case "loop":
				result, err := a.RunLoopWithSession(context.Background(), sess, text, cfg)
				if err != nil {
					t.Fatal(err)
				}
				if result.ProfileSource != "model_intent" {
					t.Fatalf("result = %+v", result)
				}
			case "stream":
				events, err := a.ChatWithSessionStreamForSession(context.Background(), sess, TextUserTurnInput(text), cfg)
				if err != nil {
					t.Fatal(err)
				}
				for event := range events {
					if event.Type == ChatEventError {
						t.Fatalf("stream error: %v", event.Err)
					}
				}
			}
			if len(classifier) != 1 {
				t.Fatalf("classifier calls = %d", len(classifier))
			}
			got := classifier[0]
			if !strings.Contains(got, "第二种方案是只改测试") || !strings.HasSuffix(got, "<request>\n"+text+"\n</request>") {
				t.Fatalf("classifier input:\n%s", got)
			}
			if strings.Count(got, text) != 1 {
				t.Fatalf("current request repeated in history:\n%s", got)
			}
		})
	}
}
