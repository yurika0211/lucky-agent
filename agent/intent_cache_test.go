package agent

import (
	"context"
	"testing"
	"time"

	"github.com/yurika0211/luckyagent-runtime/config"
	"github.com/yurika0211/luckyagent-runtime/provider"
)

func TestIntentDecisionCacheHitExpiryAndEviction(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	c := newIntentDecisionCache()
	c.put("a", intentCacheEntry{profile: RequestProfileChat, confidence: 0.4}, now)
	if got, ok := c.get("a", now); !ok || got.profile != RequestProfileChat || got.confidence != 0.4 {
		t.Fatalf("hit = %+v ok=%v", got, ok)
	}
	if _, ok := c.get("a", now.Add(intentCacheTTL+time.Second)); ok {
		t.Fatal("entry outlived the TTL")
	}
	if _, ok := c.get("a", now.Add(time.Second)); ok {
		t.Fatal("expired entry was not removed")
	}
	for i := 0; i < intentCacheMaxEntries+10; i++ {
		c.put(intentCacheKey(providerSnapshot{model: "m"}, "low", string(rune('a'+i%26))+string(rune('0'+i/26))), intentCacheEntry{profile: RequestProfileChat}, now)
	}
	if len(c.entries) != intentCacheMaxEntries {
		t.Fatalf("entries = %d, want %d", len(c.entries), intentCacheMaxEntries)
	}
}

// A repeated routing context must not pay the model twice. Any difference in
// the context must miss, or a cached profile would leak across questions.
func TestClassifierReusesDecisionForIdenticalContext(t *testing.T) {
	a, cfg := liveStyleHarness(t)
	calls := 0
	stub := &foregroundProvider{chat: func(context.Context, []provider.Message) (*provider.Response, error) {
		calls++
		return &provider.Response{Content: `{"profile":"chat","confidence":0.75}`}, nil
	}}
	original := buildConfiguredProvider
	t.Cleanup(func() { buildConfiguredProvider = original })
	buildConfiguredProvider = func(*config.Config, *provider.Registry) (provider.Provider, error) { return stub, nil }

	snap := providerSnapshot{provider: stub, model: "m"}
	first := a.classifyRequestProfileWithModel(context.Background(), intentRoutingInput{Text: "这段日志和预期不一致"}, cfg, snap)
	if first.Source != intentModelSource || calls != 1 {
		t.Fatalf("first = %+v calls=%d", first, calls)
	}
	second := a.classifyRequestProfileWithModel(context.Background(), intentRoutingInput{Text: "这段日志和预期不一致"}, cfg, snap)
	if second.Source != intentCacheSource || second.Profile != RequestProfileChat || calls != 1 {
		t.Fatalf("second = %+v calls=%d, want a cache hit", second, calls)
	}
	if second.Confidence != 0.75 {
		t.Fatalf("cached confidence = %v, want 0.75", second.Confidence)
	}
	third := a.classifyRequestProfileWithModel(context.Background(), intentRoutingInput{Text: "换一个问题"}, cfg, snap)
	if third.Source != intentModelSource || calls != 2 {
		t.Fatalf("third = %+v calls=%d, want a fresh call", third, calls)
	}
}

// An injected provider is the caller's, so its answers are never remembered.
func TestClassifierDoesNotCacheInjectedProvider(t *testing.T) {
	a, cfg := liveStyleHarness(t)
	// A provider that does not match the configured name belongs to the caller.
	injected := a.cfg.Get()
	injected.LlmProvider.Name = "some-other-provider"
	a.cfg.SetConfig(injected)
	calls := 0
	original := buildConfiguredProvider
	t.Cleanup(func() { buildConfiguredProvider = original })
	buildConfiguredProvider = func(*config.Config, *provider.Registry) (provider.Provider, error) {
		t.Fatal("injected provider must not be rebuilt")
		return nil, nil
	}
	stub := &foregroundProvider{chat: func(context.Context, []provider.Message) (*provider.Response, error) {
		calls++
		return &provider.Response{Content: `{"profile":"chat","confidence":0.9}`}, nil
	}}
	snap := providerSnapshot{provider: stub, model: "m"}
	for i := 0; i < 2; i++ {
		if got := a.classifyRequestProfileWithModel(context.Background(), intentRoutingInput{Text: "同一句话"}, cfg, snap); got.Source != intentModelSource {
			t.Fatalf("call %d source = %q", i, got.Source)
		}
	}
	if calls != 2 {
		t.Fatalf("calls = %d, want 2", calls)
	}
}

// liveStyleHarness mirrors the live eval setup: the agent config names the same
// provider as the snapshot, so the classifier rebuilds it and caching applies.
func liveStyleHarness(t *testing.T) (*Agent, LoopConfig) {
	t.Helper()
	a, _, cfg := foregroundHarness(t)
	cfg.Foreground = false
	cfg.Execution = nil
	loaded := a.cfg.Get()
	loaded.LlmProvider.Name = "foreground-test"
	a.cfg.SetConfig(loaded)
	return a, cfg
}

// An expired key must lose its FIFO slot as well as its value. Otherwise
// its old slot evicts the refreshed decision before the cache is full.
func TestIntentDecisionCacheKeepsRefreshedKey(t *testing.T) {
	c := newIntentDecisionCache()
	now := time.Now()
	entry := intentCacheEntry{profile: RequestProfileToolTask}
	c.put("refresh", entry, now.Add(-intentCacheTTL-time.Second))
	if _, ok := c.get("refresh", now); ok {
		t.Fatal("expired hit")
	}
	c.put("refresh", entry, now)
	for i := 0; i < intentCacheMaxEntries-1; i++ {
		c.put(string(rune(i)), entry, now)
	}
	if _, ok := c.get("refresh", now); !ok {
		t.Fatal("refreshed key evicted with only one cacheful of live entries")
	}
}

// A routed endpoint can serve a different model under the same name. A
// caller's injected provider must also bypass a warm configured cache.
func TestClassifierCacheFollowsProvider(t *testing.T) {
	a, cfg := liveStyleHarness(t)
	calls := 0
	stub := &foregroundProvider{chat: func(context.Context, []provider.Message) (*provider.Response, error) {
		calls++
		return &provider.Response{Content: `{"profile":"chat"}`}, nil
	}}
	original := buildConfiguredProvider
	t.Cleanup(func() { buildConfiguredProvider = original })
	buildConfiguredProvider = func(*config.Config, *provider.Registry) (provider.Provider, error) { return stub, nil }
	input := intentRoutingInput{Text: "比较两个方案"}
	snap := providerSnapshot{provider: stub, model: "m", apiBase: "https://one.invalid"}
	route := func() RequestProfileDecision {
		return a.classifyRequestProfileWithModel(t.Context(), input, cfg, snap)
	}
	if got := route(); got.Profile != RequestProfileChat || calls != 1 {
		t.Fatalf("initial route = %+v, calls=%d", got, calls)
	}
	snap.apiBase = "https://two.invalid"
	if got := route(); got.Source == intentCacheSource || calls != 2 {
		t.Errorf("changed endpoint = %+v, calls=%d", got, calls)
	}
	snap.apiBase = "https://one.invalid"
	loaded := a.cfg.Get()
	loaded.LlmProvider.Name = "different-provider"
	a.cfg.SetConfig(loaded)
	snap.provider = &foregroundProvider{chat: func(context.Context, []provider.Message) (*provider.Response, error) {
		return &provider.Response{Content: `{"profile":"tool_task"}`}, nil
	}}
	if got := route(); got.Profile != RequestProfileToolTask || got.Source == intentCacheSource {
		t.Errorf("injected provider = %+v", got)
	}
}
