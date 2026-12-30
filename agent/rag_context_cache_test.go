package agent

import (
	"context"
	"github.com/yurika0211/luckyagent-runtime/embedder"
	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/rag"
	"strings"
	"testing"
)

type cacheVectors struct {
	embedder.Embedder
	calls int
}

func (v *cacheVectors) Embed(context.Context, string) ([]float64, error) {
	v.calls++
	return []float64{1, 0}, nil
}
func (v *cacheVectors) EmbedBatch(_ context.Context, in []string) ([][]float64, error) {
	out := make([][]float64, len(in))
	for i := range in {
		out[i] = []float64{1, 0}
	}
	return out, nil
}
func TestContextCacheSameDocumentReplacement(t *testing.T) {
	a, _ := routingFixture(1)
	a.contextCache = newContextMessageCache(8)
	vec := &cacheVectors{Embedder: embedder.NewMockEmbedder(2)}
	a.ragManager = rag.NewRAGManager(vec, rag.DefaultRAGConfig())
	idx := func(body string) string {
		t.Helper()
		d, err := a.ragManager.IndexText("demo", "doc", body)
		if err != nil {
			t.Fatal(err)
		}
		return d.ID
	}
	build := func() string {
		p := newContextPlanner(a, defaultContextBuildOptions())
		var out string
		for _, m := range p.Build(context.Background(), nil, "find marker") {
			out += m.Content
		}
		return out
	}
	id := idx("marker OLD_675")
	if !strings.Contains(build(), "OLD_675") {
		t.Fatal("first document not retrieved")
	}
	stamp := ragIndexStamp(a.ragManager)
	before := a.contextCache.Stats()
	if stamp.revision == 0 || !strings.Contains(build(), "OLD_675") || vec.calls != 1 || a.contextCache.Stats().Hits != before.Hits+1 {
		t.Fatalf("stable cache miss: calls=%d", vec.calls)
	}
	prefetch := &contextPrefetch{usable: true, ragOK: true, ragQuery: "find marker", ragStamp: stamp}
	if id != idx("marker NEW_675") {
		t.Fatal("changed document identity")
	}
	if _, _, ok := prefetch.takeRAG("find marker", a.ragManager); ok {
		t.Fatal("accepted stale prefetch")
	}
	if got := build(); strings.Contains(got, "OLD_675") || !strings.Contains(got, "NEW_675") {
		t.Fatalf("stale document on same-ID replacement, query calls=%d", vec.calls)
	}
	snapshot := rag.NewPersistence(t.TempDir())
	if err := snapshot.Save(a.ragManager); err != nil {
		t.Fatal(err)
	}
	idx("marker TRANSIENT_675")
	if !strings.Contains(build(), "TRANSIENT_675") {
		t.Fatal("updated context missing")
	}
	if _, err := snapshot.Load(a.ragManager); err != nil {
		t.Fatal(err)
	}
	if got := build(); !strings.Contains(got, "NEW_675") || strings.Contains(got, "TRANSIENT_675") {
		t.Fatal("restored index reused previous context")
	}
	if !a.ragManager.RemoveDocument(id) {
		t.Fatal("remove failed")
	}
	other, err := a.ragManager.IndexText("other", "doc", "marker OTHER_675")
	if err != nil {
		t.Fatal(err)
	}
	if got := build(); !strings.Contains(got, "OTHER_675") || strings.Contains(got, "NEW_675") {
		t.Fatal("different document with same count")
	}
	if !a.ragManager.RemoveDocument(other.ID) || strings.Contains(build(), "OTHER_675") {
		t.Fatal("deleted document reused")
	}
}

type changeIndexDuringBuild struct {
	*Agent
	change func()
}

func (a *changeIndexDuringBuild) fitContextWindow(messages []provider.Message) []provider.Message {
	if a.change != nil {
		a.change()
		a.change = nil
	}
	return a.Agent.fitContextWindow(messages)
}
func TestContextCacheRAGChangeDuringBuild(t *testing.T) {
	a, _ := routingFixture(1)
	cache := newContextMessageCache(8)
	a.contextCache = cache
	a.ragManager = rag.NewRAGManager(&cacheVectors{Embedder: embedder.NewMockEmbedder(2)}, rag.DefaultRAGConfig())
	index := func(text string) {
		t.Helper()
		if _, err := a.ragManager.IndexText("demo", "doc", text); err != nil {
			t.Fatal(err)
		}
	}
	index("marker BEFORE_675")
	host := &changeIndexDuringBuild{Agent: a, change: func() { index("marker AFTER_675") }}
	build := func() string {
		p := newContextPlanner(a, defaultContextBuildOptions())
		p.agent = host
		var s string
		for _, msg := range p.Build(context.Background(), nil, "find marker") {
			s += msg.Content
		}
		return s
	}
	if !strings.Contains(build(), "BEFORE_675") || host.change != nil {
		t.Fatal("hook did not run after evidence read")
	}
	if len(cache.entries) != 0 {
		t.Fatal("published the stale build under a newer version")
	}
	if got := build(); !strings.Contains(got, "AFTER_675") || strings.Contains(got, "BEFORE_675") {
		t.Fatal("read stale evidence")
	}
	before := cache.Stats()
	if !strings.Contains(build(), "AFTER_675") || cache.Stats().Hits != before.Hits+1 {
		t.Fatal("completed replacement did not populate a reusable context")
	}
}
