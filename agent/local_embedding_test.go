package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yurika0211/luckyagent-runtime/tool"
	"github.com/yurika0211/luckyagent-tools/memory"
)

func TestLocalEmbeddingOptInAndLoopback(t *testing.T) {
	t.Setenv("LH_LOCAL_EMBEDDING", "false")
	if embeddingFromEnv() != nil {
		t.Fatal("must opt in")
	}
	t.Setenv("LH_LOCAL_EMBEDDING", "true")
	for _, u := range []string{"https://example.org", "http://localhost:1234", "http://127.0.0.1@invalid.example", "http://user:pw@127.0.0.1", "http://0.0.0.0", "file:///tmp/v"} {
		t.Setenv("LH_EMBEDDING_URL", u)
		if embeddingFromEnv() != nil {
			t.Fatalf("accepted %q", u)
		}
	}
}

func fakeEmbedding(t *testing.T, handler http.HandlerFunc) string {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	t.Setenv("LH_LOCAL_EMBEDDING", "true")
	t.Setenv("LH_EMBEDDING_URL", server.URL)
	t.Setenv("LH_EMBEDDING_MODEL", "fixture")
	t.Setenv("LH_EMBEDDING_DIMS", "2")
	t.Setenv("LH_EMBEDDING_WAIT_MS", "60")
	t.Setenv("LH_EMBEDDING_TIMEOUT_MS", "800")
	t.Setenv("LH_EMBEDDING_COOLDOWN_MS", "1000")
	return server.URL
}
func syntheticVector(w http.ResponseWriter, r *http.Request, observe func(string)) {
	var body struct{ Input []string }
	if json.NewDecoder(r.Body).Decode(&body) != nil {
		w.WriteHeader(400)
		return
	}
	var data []map[string]any
	for i, s := range body.Input {
		observe(s)
		v := []int{0, 3}
		if strings.Contains(s, "rain") || strings.Contains(s, "降水") || strings.Contains(s, "天気") || strings.Contains(s, "umbrella") {
			v = []int{5, 0}
		}
		data = append(data, map[string]any{"embedding": v, "index": i})
	}
	slices.Reverse(data)
	json.NewEncoder(w).Encode(map[string]any{"model": "fixture", "data": data})
}

func TestLocalEmbeddingIncrementalIsolation(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	fakeEmbedding(t, func(w http.ResponseWriter, r *http.Request) {
		syntheticVector(w, r, func(s string) { mu.Lock(); defer mu.Unlock(); seen = append(seen, s) })
	})
	count := func() int { mu.Lock(); defer mu.Unlock(); return len(seen) }
	a, store := embeddingFixture(t)
	e := a.localVectors()
	docs := []embeddingDoc{{"same", "rain"}, {"other", "cooking"}}
	ctx := context.Background()
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() { e.scores(ctx, capLane, "umbrella", docs) })
	}
	wg.Wait()
	waitVectors(t, e)
	scores := e.scores(ctx, capLane, "umbrella", docs)
	if scores["same"] != 1 || scores["other"] != 0 || count() != 3 {
		t.Fatal("batch mapping or duplicate requests", scores, count())
	}
	e.scores(ctx, noteLane, "umbrella", docs)
	waitVectors(t, e)
	if count() != 5 {
		t.Fatal("document namespace shared or query repeated", count())
	}
	docs[0].text = "cooking now"
	if e.scores(ctx, capLane, "umbrella", docs) != nil {
		t.Fatal("stale version visible during rebuild")
	}
	waitVectors(t, e)
	if count() != 6 || e.scores(ctx, capLane, "umbrella", docs)["same"] != 0 {
		t.Fatal("unexpected incremental refresh")
	}
	if got := e.scores(ctx, capLane, "umbrella", docs[1:]); len(got) != 1 {
		t.Fatal("deleted key resurfaced")
	}
	old := e.key(capLane, docs[0])
	other := e.config
	other.revision = "changed"
	if old == (&localEmbedding{config: other}).key(capLane, docs[0]) {
		t.Fatal("missing model generation")
	}
	scope := TurnScope{Platform: "demo", SenderID: "alice"}
	otherScope := TurnScope{Platform: "demo", SenderID: "bob"}
	for _, v := range []struct{ content, tag string }{{"rain is expected", scope.UserTag()}, {"SECRET_NOTE rain", otherScope.UserTag()}} {
		if err := store.SaveWithOptions(v.content, "fact", memory.TierMedium, .6, memory.SaveOptions{Tags: []string{v.tag}}); err != nil {
			t.Fatal(err)
		}
	}
	filter := func(v memory.Entry) bool { return memoryEntryVisibleInScope(v, scope) }
	req := memory.RecallRequest{Query: "天気", Options: memory.SearchOptions{EntryFilter: filter, Limit: 3}}
	if _, err := a.RecallMemory(ctx, req); err != nil {
		t.Fatal(err)
	}
	waitVectors(t, e)
	got, err := a.RecallMemory(ctx, req)
	if err != nil || len(got) != 1 || got[0].Entry.Content != "rain is expected" {
		t.Fatal("scoped recall missing")
	}
	planner := &contextPlanner{agent: a, est: a.contextEst}
	msg := planner.buildRelevantMemoryMessage(context.Background(), "天気", scope)
	if !strings.Contains(msg.Content, "rain is expected") || strings.Contains(msg.Content, "SECRET_NOTE") {
		t.Fatal("incorrect evidence in context")
	}
	if err = store.Delete(got[0].Entry.ID); err != nil {
		t.Fatal(err)
	}
	if hits, err := a.RecallMemory(ctx, req); err != nil || len(hits) != 0 {
		t.Fatal("stale note")
	}
	b, _ := routingFixture(1)
	b.resources = &RuntimeResources{localEmbedding: e}
	b.tools.Register(&tool.Tool{Name: "allowed", Description: "rain report"})
	b.tools.Register(&tool.Tool{Name: "hidden", Description: "SECRET_HIDDEN", HiddenFromModel: true})
	b.tools.Register(&tool.Tool{Name: "denied", Description: "SECRET_DENIED", Permission: tool.PermDeny})
	b.tools.Register(&tool.Tool{Name: "restricted", Description: "SECRET_POLICY"})
	cfg, _ := capabilityFixture(t, "hello", b, LoopConfig{DisabledTools: []string{"restricted"}})
	c := cfg.capabilities
	c.ranked(ctx, b, c.index(b), "umbrella", "tool", 3)
	waitVectors(t, e)
	v, err := c.find(ctx, b, c.index(b), capabilityArgs{Query: "umbrella"})
	if err != nil || !strings.Contains(fmt.Sprint(v), "tool:allowed") {
		t.Fatal("semantic discovery failed", err)
	}
	if err = b.tools.Disable("allowed"); err != nil {
		t.Fatal(err)
	}
	if _, err = c.load(c.index(b), "tool", capabilityArgs{IDs: []string{"tool:allowed"}}, nil); err == nil {
		t.Fatal("revoked load")
	}
	testDescriptionLane(t, a)
	waitVectors(t, e)
	mu.Lock()
	defer mu.Unlock()
	for _, s := range seen {
		if strings.Contains(s, "SECRET_") || strings.Contains(s, "DO_NOT_EMBED") {
			t.Error("unauthorized content sent")
		}
	}
}

func TestLocalEmbeddingFailureFallback(t *testing.T) {
	for _, mode := range []string{"status", "timeout", "model", "dimension", "zero", "duplicate", "redirect"} {
		t.Run(mode, func(t *testing.T) {
			var calls atomic.Int32
			fakeEmbedding(t, func(w http.ResponseWriter, r *http.Request) {
				n := calls.Add(1)
				if n == 1 || n == 2 {
					syntheticVector(w, r, func(string) {})
					return
				}
				switch mode {
				case "status":
					w.WriteHeader(503)
				case "timeout":
					time.Sleep(250 * time.Millisecond)
				case "model":
					io.WriteString(w, `{"model":"other","data":[{"index":0,"embedding":[1,0]}]}`)
				case "dimension":
					io.WriteString(w, `{"model":"fixture","data":[{"index":0,"embedding":[1]}]}`)
				case "zero":
					io.WriteString(w, `{"model":"fixture","data":[{"index":0,"embedding":[0,0]}]}`)
				case "duplicate":
					io.WriteString(w, `{"model":"fixture","data":[{"index":0,"embedding":[1,0]},{"index":0,"embedding":[0,1]}]}`)
				case "redirect":
					http.Redirect(w, r, "/unexpected", 307)
				}
			})
			t.Setenv("LH_EMBEDDING_TIMEOUT_MS", "160")
			a, _ := routingFixture(2)
			a.resources = &RuntimeResources{localEmbedding: embeddingFromEnv()}
			defer a.localVectors().close()
			cfg, _ := capabilityFixture(t, "hello", a, LoopConfig{})
			c := cfg.capabilities
			idx := c.index(a)
			c.ranked(context.Background(), a, idx, "warm", "tool", 3)
			waitVectors(t, a.localVectors())
			start := time.Now()
			got := c.ranked(context.Background(), a, idx, "fixture", "tool", 3)
			if len(got) == 0 || got[0].entry.name != "fixture_000" || time.Since(start) > 145*time.Millisecond {
				t.Fatal("fallback was late or skipped")
			}
			time.Sleep(175 * time.Millisecond)
			for range 6 {
				c.ranked(context.Background(), a, idx, "other", "tool", 3)
			}
			if calls.Load() != 3 {
				t.Fatal("unexpected retry, proxy or redirect", calls.Load())
			}
			a.localVectors().mu.Lock()
			defer a.localVectors().mu.Unlock()
			if !time.Now().Before(a.localVectors().retryAt) {
				t.Fatal("breaker not active")
			}
			if (mode == "dimension" || mode == "model") && len(a.localVectors().caches[capLane].values) > 0 {
				t.Fatal("incompatible model reused")
			}
		})
	}
}
