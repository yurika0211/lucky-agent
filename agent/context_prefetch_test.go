package agent

import (
	"context"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yurika0211/luckyagent-runtime/embedder"
	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/rag"
	"github.com/yurika0211/luckyagent-tools/memory"
)

const prefetchQuery = "构建脚本为什么在 CI 上失败"

// prefetchHarness is foregroundHarness with long-term memory entries and an
// in-memory RAG index, so both lookups have something to return.
func prefetchHarness(t *testing.T, emb embedder.Embedder) (*Agent, providerSnapshot) {
	t.Helper()
	a, _, _ := foregroundHarness(t)
	if a.ContextMemory() == nil {
		t.Fatal("harness has no context memory")
	}
	for _, content := range []string{
		"构建脚本在 CI 上需要先安装 protoc",
		"CI 失败时先看构建脚本的日志",
		"用户喜欢简短的回答",
	} {
		if _, err := a.WriteMemory(t.Context(), memory.RememberRequest{Content: content, Category: "project", Tier: memory.TierLong, Importance: .8}); err != nil {
			t.Fatal(err)
		}
	}
	if emb == nil {
		emb = embedder.NewMockEmbedder(32)
	}
	a.ragManager = rag.NewRAGManager(emb, rag.DefaultRAGConfig())
	if _, err := a.ragManager.IndexText("notes", "ci", "构建脚本为什么在 CI 上失败：缺少 protoc。"); err != nil {
		t.Fatal(err)
	}
	return a, a.providerSnapshotForTurn(prefetchQuery)
}

// freshBuild builds context with an empty context cache, so every build runs
// the lookups instead of returning an earlier result.
func freshBuild(a *Agent, input UserTurnInput, snap providerSnapshot, prefetch *contextPrefetch) []provider.Message {
	a.contextCache = newContextMessageCache(0)
	opts := contextBuildOptionsForProfileSource(RequestProfileCodeTask, "model_intent")
	return a.buildContextMessagesWithPrefetch(context.Background(), a.Sessions().New(), input, opts, snap, prefetch)
}

func waitPrefetch(t *testing.T, f *contextPrefetch) {
	t.Helper()
	select {
	case <-f.done:
	case <-time.After(5 * time.Second):
		t.Fatal("prefetch goroutine did not exit")
	}
}

// assertPrefetchExited checks that the goroutine is gone the moment the
// named call returns, so no lookup outlives it.
func assertPrefetchExited(t *testing.T, f *contextPrefetch, after string) {
	t.Helper()
	select {
	case <-f.done:
	default:
		t.Fatalf("prefetch still running after %s returned", after)
	}
}

// Settling right after the classifier waits for the goroutine, so the
// turn's next memory route never runs alongside the prefetch route.
func TestContextPrefetchSettleWaitsForExit(t *testing.T) {
	a, _ := prefetchHarness(t, nil)
	f := a.startContextPrefetch(context.Background(), a.Sessions().New(), TextUserTurnInput(prefetchQuery))
	f.settle(context.Background())
	assertPrefetchExited(t, f, "settle")
	if f.canceled || !f.memoryOK || !f.ragOK {
		t.Fatalf("settled prefetch canceled=%v memoryOK=%v ragOK=%v", f.canceled, f.memoryOK, f.ragOK)
	}
	f.stop()
	if prefetchCount(a, contextPrefetchAbandoned) != 1 {
		t.Fatal("settled but unjoined prefetch not counted as abandoned")
	}
}

func prefetchCount(a *Agent, result string) int64 {
	m := a.executionMetrics()
	m.mu.Lock()
	defer m.mu.Unlock()
	if c := m.prefetchResults[result]; c != nil {
		return c.Load()
	}
	return 0
}

func lookupCounts(a *Agent) (recall, ragSearch int64) {
	m := a.executionMetrics()
	return m.contextRecall.total.Load(), m.contextRAG.total.Load()
}

// The prefetched build packs the same messages as a serial build and runs
// each lookup once.
func TestContextPrefetchMatchesSerialBuild(t *testing.T) {
	a, snap := prefetchHarness(t, nil)
	input := TextUserTurnInput(prefetchQuery)

	serial := freshBuild(a, input, snap, nil)
	if !strings.Contains(messagesText(serial), "protoc") {
		t.Fatalf("serial build has no memory or RAG evidence:\n%s", messagesText(serial))
	}
	recall0, rag0 := lookupCounts(a)
	if recall0 != 1 || rag0 != 1 {
		t.Fatalf("serial lookups recall=%d rag=%d, want 1 and 1", recall0, rag0)
	}

	f := a.startContextPrefetch(context.Background(), a.Sessions().New(), input)
	waitPrefetch(t, f)
	prefetched := freshBuild(a, input, snap, f)
	f.stop()
	if !reflect.DeepEqual(serial, prefetched) {
		t.Fatalf("prefetched build differs\nserial:\n%s\nprefetched:\n%s", messagesText(serial), messagesText(prefetched))
	}
	if recall, ragN := lookupCounts(a); recall != 2 || ragN != 2 {
		t.Fatalf("lookups after prefetched build recall=%d rag=%d, want 2 and 2", recall, ragN)
	}
	if got := prefetchCount(a, contextPrefetchUsed); got != 1 {
		t.Fatalf("used = %d", got)
	}
	if prefetchCount(a, contextPrefetchAbandoned) != 0 {
		t.Fatal("a joined prefetch was counted as abandoned")
	}
	if a.executionMetrics().prefetchSaved.total.Load() != 1 {
		t.Fatal("saved time not observed")
	}

	// A later serial build still matches, so the prefetch left no state behind.
	if again := freshBuild(a, input, snap, nil); !reflect.DeepEqual(serial, again) {
		t.Fatalf("serial build changed after prefetch:\n%s", messagesText(again))
	}
}

// A prefetch for another query or scope is never packed.
func TestContextPrefetchForOtherInputIsUnused(t *testing.T) {
	a, snap := prefetchHarness(t, nil)
	input := TextUserTurnInput(prefetchQuery)
	serial := freshBuild(a, input, snap, nil)

	for name, other := range map[string]UserTurnInput{
		"query": TextUserTurnInput("用户喜欢什么样的回答"),
		"scope": {Message: input.Message, RoutingText: prefetchQuery, Scope: TurnScope{Platform: "telegram", SenderID: "alice", ChatType: "private"}},
	} {
		t.Run(name, func(t *testing.T) {
			before := prefetchCount(a, contextPrefetchUnused)
			f := a.startContextPrefetch(context.Background(), a.Sessions().New(), other)
			waitPrefetch(t, f)
			got := freshBuild(a, input, snap, f)
			f.stop()
			if !reflect.DeepEqual(serial, got) {
				t.Fatalf("build used the other prefetch:\n%s", messagesText(got))
			}
			if prefetchCount(a, contextPrefetchUnused) != before+1 {
				t.Fatal("unused prefetch not counted")
			}
		})
	}
}

// A read-only build ignores the prefetch and does not skip hygiene.
func TestContextPrefetchIgnoredByReadOnlyBuild(t *testing.T) {
	a, snap := prefetchHarness(t, nil)
	input := TextUserTurnInput(prefetchQuery)
	f := a.startContextPrefetch(context.Background(), a.Sessions().New(), input)
	waitPrefetch(t, f)
	opts := contextBuildOptionsForProfileSource(RequestProfileCodeTask, "model_intent")
	opts.ReadOnly = true
	planner := newContextPlannerWithProvider(a, opts, snap)
	planner.prefetch = f
	planner.BuildInput(context.Background(), a.Sessions().New(), input)
	f.stop()
	if f.usable || f.used {
		t.Fatalf("read-only build used the prefetch: usable=%v used=%v", f.usable, f.used)
	}
}

// The RAG result is reused only for the same rewritten query. Here the
// session gains a newer user message after the prefetch, as auto-compact or
// another write could do, so the follow-up rewrite changes.
func TestContextPrefetchRepeatsRAGWhenRewriteChanges(t *testing.T) {
	a, snap := prefetchHarness(t, nil)
	sess := a.Sessions().New()
	if err := sess.AddProviderMessageWithError(provider.Message{Role: "user", Content: "构建脚本是什么"}); err != nil {
		t.Fatal(err)
	}
	const followUp = "为什么会失败"
	input := TextUserTurnInput(followUp)
	planner := newContextPlanner(a, defaultContextBuildOptions())
	before := planner.rewriteRAGFollowUp(sess, followUp)

	f := a.startContextPrefetch(context.Background(), sess, input)
	waitPrefetch(t, f)
	if err := sess.AddProviderMessageWithError(provider.Message{Role: "user", Content: "CI 的日志在哪里"}); err != nil {
		t.Fatal(err)
	}
	after := planner.rewriteRAGFollowUp(sess, followUp)
	if before == after {
		t.Fatalf("rewrite did not change: %q", after)
	}
	_, rag0 := lookupCounts(a)
	a.contextCache = newContextMessageCache(0)
	opts := contextBuildOptionsForProfileSource(RequestProfileCodeTask, "model_intent")
	got := a.buildContextMessagesWithPrefetch(context.Background(), sess, input, opts, snap, f)
	f.stop()
	if _, ragN := lookupCounts(a); ragN != rag0+1 {
		t.Fatalf("RAG searches during build = %d, want 1", ragN-rag0)
	}
	a.contextCache = newContextMessageCache(0)
	serial := a.buildContextMessagesForInputWithProvider(context.Background(), sess, input, opts, snap)
	if !reflect.DeepEqual(serial, got) {
		t.Fatalf("build differs from serial after rewrite change:\nserial:\n%s\ngot:\n%s", messagesText(serial), messagesText(got))
	}
	// The memory route does not read the session, so it was still reused.
	if prefetchCount(a, contextPrefetchUsed) != 1 {
		t.Fatal("memory route was not reused")
	}
}

// blockingEmbedder blocks query embeddings until the context ends, so a test
// can hold the prefetch inside the RAG search.
type blockingEmbedder struct {
	*embedder.MockEmbedder
	block   string
	entered chan struct{}
	once    sync.Once
}

func (e *blockingEmbedder) Embed(ctx context.Context, text string) ([]float64, error) {
	if text == e.block {
		e.once.Do(func() { close(e.entered) })
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return e.MockEmbedder.Embed(ctx, text)
}

// A turn that ends before its build cancels the prefetch, the goroutine
// exits, and the outcome is counted once.
func TestContextPrefetchStopsWithTheTurn(t *testing.T) {
	t.Run("canceled", func(t *testing.T) {
		emb := &blockingEmbedder{MockEmbedder: embedder.NewMockEmbedder(32), block: prefetchQuery, entered: make(chan struct{})}
		a, snap := prefetchHarness(t, emb)
		input := TextUserTurnInput(prefetchQuery)
		f := a.startContextPrefetch(context.Background(), a.Sessions().New(), input)
		<-emb.entered
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		planner := newContextPlannerWithProvider(a, defaultContextBuildOptions(), snap)
		planner.prefetch = f
		planner.BuildInput(ctx, a.Sessions().New(), input)
		assertPrefetchExited(t, f, "BuildInput")
		f.stop()
		if prefetchCount(a, contextPrefetchCanceled) != 1 || prefetchCount(a, contextPrefetchAbandoned) != 0 {
			t.Fatalf("canceled=%d abandoned=%d", prefetchCount(a, contextPrefetchCanceled), prefetchCount(a, contextPrefetchAbandoned))
		}
	})
	t.Run("abandoned", func(t *testing.T) {
		emb := &blockingEmbedder{MockEmbedder: embedder.NewMockEmbedder(32), block: prefetchQuery, entered: make(chan struct{})}
		a, _ := prefetchHarness(t, emb)
		f := a.startContextPrefetch(context.Background(), a.Sessions().New(), TextUserTurnInput(prefetchQuery))
		<-emb.entered
		f.stop()
		assertPrefetchExited(t, f, "stop")
		f.stop()
		if f.ragOK {
			t.Fatal("canceled search marked usable")
		}
		if prefetchCount(a, contextPrefetchAbandoned) != 1 {
			t.Fatalf("abandoned = %d", prefetchCount(a, contextPrefetchAbandoned))
		}
	})
	t.Run("nil", func(t *testing.T) {
		var f *contextPrefetch
		f.join(context.Background(), "", TurnScope{}, false)
		f.finish()
		f.stop()
		if f.ranHygiene() {
			t.Fatal("nil prefetch ran hygiene")
		}
		var a *Agent
		if a.startContextPrefetch(context.Background(), nil, TextUserTurnInput("x")) != nil {
			t.Fatal("nil agent started a prefetch")
		}
	})
}

func TestContextLookupMetricsExport(t *testing.T) {
	a := &Agent{}
	a.recordContextLookup(contextLookupMemory, 3*time.Millisecond)
	a.recordContextLookup(contextLookupRAG, 40*time.Millisecond)
	a.recordContextPrefetch(contextPrefetchUsed, 30*time.Millisecond)
	a.recordContextPrefetch(contextPrefetchAbandoned, 0)
	out := a.executionMetrics().exportPrometheus()
	for _, want := range []string{
		`lh_context_memory_recall_seconds_bucket{le="0.005"} 1`,
		"lh_context_memory_recall_seconds_count 1",
		`lh_context_rag_search_seconds_bucket{le="0.025"} 0`,
		`lh_context_rag_search_seconds_bucket{le="0.05"} 1`,
		"# TYPE lh_context_prefetch_total counter",
		`lh_context_prefetch_total{result="abandoned"} 1`,
		`lh_context_prefetch_total{result="used"} 1`,
		"lh_context_prefetch_saved_seconds_count 1",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
}

func TestIntentRoutingCallsModel(t *testing.T) {
	a, _, cfg := foregroundHarness(t)
	cfg.Foreground = false
	cfg.Execution = nil
	a.provider = &foregroundProvider{chat: func(context.Context, []provider.Message) (*provider.Response, error) {
		return &provider.Response{Content: "ok"}, nil
	}}
	snap := a.providerSnapshotForTurn("x")
	foreground := cfg
	foreground.Foreground = true
	execution := cfg
	execution.Execution = markerDurable{}
	for _, tc := range []struct {
		name string
		text string
		cfg  LoopConfig
		snap providerSnapshot
		want bool
	}{
		{"keyword question", "运行和编译有什么区别", cfg, snap, true},
		{"continue", "继续", cfg, snap, true},
		{"greeting", "你好", cfg, snap, false},
		{"empty", "  ", cfg, snap, false},
		{"foreground", "运行和编译有什么区别", foreground, snap, false},
		{"execution", "运行和编译有什么区别", execution, snap, false},
		{"no provider", "运行和编译有什么区别", cfg, providerSnapshot{}, false},
	} {
		if got := a.intentRoutingCallsModel(tc.text, tc.cfg, tc.snap); got != tc.want {
			t.Errorf("%s: got %v want %v", tc.name, got, tc.want)
		}
	}
	var nilAgent *Agent
	if nilAgent.intentRoutingCallsModel("运行和编译有什么区别", cfg, snap) {
		t.Error("nil agent calls model")
	}
}

// The stream shows round 1 while the classifier is still waiting on the
// model, and round 1 is not repeated after the context build.
func TestStreamSendsThinkingBeforeModelClassifier(t *testing.T) {
	for _, tc := range []struct {
		text       string
		classifier bool
	}{
		{"运行和编译有什么区别", true},
		{"你好", false},
	} {
		t.Run(tc.text, func(t *testing.T) {
			a, sess, cfg := foregroundHarness(t)
			cfg.Foreground = false
			cfg.Execution = nil
			if err := a.cfg.Set("agent.foreground.enabled", "false"); err != nil {
				t.Fatal(err)
			}
			release := make(chan struct{})
			var classifierCalls int
			a.provider = &foregroundProvider{chat: func(ctx context.Context, messages []provider.Message) (*provider.Response, error) {
				if len(messages) > 0 && strings.HasPrefix(messages[0].Content, "Classify the user's request") {
					classifierCalls++
					select {
					case <-release:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
					return &provider.Response{Content: `{"profile":"chat","confidence":0.9}`}, nil
				}
				return &provider.Response{Content: "编译生成文件，运行执行它。"}, nil
			}}
			events, err := a.ChatWithSessionStreamForSession(context.Background(), sess, TextUserTurnInput(tc.text), cfg)
			if err != nil {
				t.Fatal(err)
			}
			if tc.classifier {
				select {
				case ev := <-events:
					if ev.Type != ChatEventThinking || ev.Content != "Thinking... (round 1)" {
						t.Fatalf("first event = %+v", ev)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("no event while the classifier was waiting")
				}
			}
			close(release)
			roundOne := 0
			if tc.classifier {
				roundOne = 1
			}
			done := false
			for ev := range events {
				switch ev.Type {
				case ChatEventError:
					t.Fatalf("stream error: %v", ev.Err)
				case ChatEventThinking:
					if ev.Content == "Thinking... (round 1)" {
						roundOne++
					}
				case ChatEventDone:
					done = true
				}
			}
			if roundOne != 1 || !done {
				t.Fatalf("round 1 events = %d, done = %v", roundOne, done)
			}
			want := 0
			if tc.classifier {
				want = 1
			}
			if classifierCalls != want {
				t.Fatalf("classifier calls = %d, want %d", classifierCalls, want)
			}
			outcomes := prefetchCount(a, contextPrefetchUsed) + prefetchCount(a, contextPrefetchUnused)
			if outcomes != int64(want) || prefetchCount(a, contextPrefetchAbandoned) != 0 {
				t.Fatalf("prefetch outcomes = %d abandoned = %d, want %d and 0", outcomes, prefetchCount(a, contextPrefetchAbandoned), want)
			}
		})
	}
}

// The loop path joins the prefetch in its context build.
func TestLoopPrefetchesContextDuringClassifier(t *testing.T) {
	a, sess, cfg := foregroundHarness(t)
	cfg.Foreground = false
	cfg.Execution = nil
	if err := a.cfg.Set("agent.foreground.enabled", "false"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.WriteMemory(t.Context(), memory.RememberRequest{Content: "编译和运行的区别已经解释过一次", Category: "project", Tier: memory.TierLong, Importance: .8}); err != nil {
		t.Fatal(err)
	}
	a.provider = &foregroundProvider{chat: func(_ context.Context, messages []provider.Message) (*provider.Response, error) {
		if len(messages) > 0 && strings.HasPrefix(messages[0].Content, "Classify the user's request") {
			return &provider.Response{Content: `{"profile":"chat","confidence":0.9}`}, nil
		}
		return &provider.Response{Content: "编译生成文件，运行执行它。"}, nil
	}}
	if _, err := a.RunLoopWithSession(context.Background(), sess, "运行和编译有什么区别", cfg); err != nil {
		t.Fatal(err)
	}
	if prefetchCount(a, contextPrefetchUsed) != 1 {
		t.Fatalf("used = %d unused = %d abandoned = %d", prefetchCount(a, contextPrefetchUsed), prefetchCount(a, contextPrefetchUnused), prefetchCount(a, contextPrefetchAbandoned))
	}
	if recall, _ := lookupCounts(a); recall != 1 {
		t.Fatalf("memory routes = %d, want 1", recall)
	}
}

func messagesText(messages []provider.Message) string {
	var b strings.Builder
	for _, m := range messages {
		b.WriteString(m.Role + ": " + m.Content + "\n")
	}
	return b.String()
}
