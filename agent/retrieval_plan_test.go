package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yurika0211/luckyagent-runtime/tool"
	"github.com/yurika0211/luckyagent-tools/memory"
)

const railQuestion = "新幹線の予約は何時"
const railAction = "新幹線の切符を買いたい"
const railCompound = railQuestion + "？ " + railAction

func TestRetrievalPlan(t *testing.T) {
	p := &retrievalPlanner{}
	for _, tt := range []struct {
		q    string
		want []string
	}{
		{railCompound, []string{railQuestion, railAction}},
		{railQuestion + " " + railAction, []string{railQuestion, railAction}},
		{railQuestion + railAction, []string{railQuestion, railAction}},
		{"新幹線の切符を買いたい？ 明天出门要带伞吗", []string{railAction, "明天出门要带伞吗"}},
		{"明天出门要带伞吗？然后帮我买高铁票", []string{"明天出门要带伞吗", "帮我买高铁票"}},
		{"荷物はどこ？そして天気を教えて", []string{"荷物はどこ", "天気を教えて"}},
		{"查一下航班MU507几点然后帮我订票", []string{"查一下航班MU507几点", "帮我订票"}},
		{"提醒我开会，同时查汇率，另外总结Q3报告", []string{"提醒我开会", "查汇率", "总结Q3报告"}},
		{"What time is ICE 71 and book a seat", []string{"What time is ICE 71", "book a seat"}},
		{"Find 「Book and Send」 then check JFK", []string{"Find 「Book and Send」", "check JFK"}},
		{"Find AT&T; find AT&T; show LHR; read docs; book a seat", []string{"Find AT&T", "show LHR", "read docs"}},
		{"find Research and Development then book a train", []string{"find Research and Development", "book a train"}},
		{"新幹線の予約は何時出発か教えて", nil},
		{"我的预约什么时候可以查", nil},
		{"compare Tokyo and Osaka", nil}, {"How do I book a ticket?", nil}, {"天気を教えてください", nil},
		{"新幹線は何時に予約したいですか", nil}, {"查一下「几点？然后订票」", nil}, {"find https://example.test/q?book=a", nil},
		{"查一下天气？查一下天气", nil}, {strings.Repeat("長", 260) + railCompound, nil},
	} {
		want := append([]string{tt.q}, tt.want...)
		for range 2 {
			if got := p.queries(tt.q); !slices.Equal(got, want) {
				t.Errorf("plan %q got %q want %q", tt.q, got, want)
			}
		}
		if got := (*retrievalPlanner)(nil).queries(tt.q); len(got) != 1 || got[0] != tt.q {
			t.Fatal("off altered input")
		}
	}
	if got := coverIntents([][]string{{"a", "b", "c"}, {"a", "d"}, {"b", "e"}}, 3); !slices.Equal(got, []string{"a", "d", "b"}) {
		t.Fatal(got)
	}
	for i := range 260 {
		p.queries(fmt.Sprintf("check %d and read docs", i))
	}
	if len(p.plans) > 128 {
		t.Fatal("unbounded cache")
	}
}

func TestMultiIntentScopedHybrid(t *testing.T) {
	t.Setenv("LH_MULTI_INTENT_RETRIEVAL", "true")
	var mu sync.Mutex
	var batches [][]string
	fakeEmbedding(t, func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Input []string }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			w.WriteHeader(400)
			return
		}
		mu.Lock()
		batches = append(batches, body.Input)
		mu.Unlock()
		var data []map[string]any
		for i, text := range body.Input {
			v := []int{-1, -1} // full question matches neither axis
			switch {
			case text == railQuestion || strings.Contains(text, "noon"):
				v = []int{1, 0}
			case text == railAction || strings.Contains(text, "ticket"):
				v = []int{0, 1}
			}
			data = append(data, map[string]any{"index": i, "embedding": v})
		}
		json.NewEncoder(w).Encode(map[string]any{"model": "fixture", "data": data})
	})
	a, store := embeddingFixture(t)
	e := a.localVectors()
	ctx := context.Background()
	scope := TurnScope{Platform: "demo", SenderID: "alice"}
	bob := TurnScope{Platform: "demo", SenderID: "bob"}
	for _, item := range []struct{ content, tag string }{{"The train leaves at noon.", scope.UserTag()}, {"Buy a ticket with a pass.", scope.UserTag()}, {"PRIVATE noon", bob.UserTag()}} {
		if err := store.SaveWithOptions(item.content, "fact", memory.TierMedium, .6, memory.SaveOptions{Tags: []string{item.tag}}); err != nil {
			t.Fatal(err)
		}
	}
	req := memory.RecallRequest{Query: railCompound, Options: memory.SearchOptions{Limit: 2, EntryFilter: func(v memory.Entry) bool { return memoryEntryVisibleInScope(v, scope) }}}
	if _, err := a.RecallMemory(ctx, req); err != nil {
		t.Fatal(err)
	}
	waitVectors(t, e)
	hits, err := a.RecallMemory(ctx, req)
	if err != nil || len(hits) != 2 || !strings.Contains(hits[0].Entry.Content, "noon") || !strings.Contains(hits[1].Entry.Content, "ticket") {
		t.Fatalf("coverage %v %v", hits, err)
	}
	planner := &contextPlanner{agent: a, est: a.contextEst}
	msg := planner.buildRelevantMemoryMessage(context.Background(), railCompound, scope)
	if !strings.Contains(msg.Content, "noon") || strings.Contains(msg.Content, "PRIVATE") {
		t.Fatal("context evidence")
	}
	b, _ := routingFixture(0)
	b.resources = &RuntimeResources{localEmbedding: e}
	b.tools.Register(&tool.Tool{Name: "departure", Description: "noon"})
	b.tools.Register(&tool.Tool{Name: "rail_booking", Description: "ticket"})
	b.tools.Register(&tool.Tool{Name: "secret", Description: "PRIVATE", HiddenFromModel: true})
	b.tools.Register(&tool.Tool{Name: "disabled", Description: "PRIVATE", Permission: tool.PermDeny})
	b.tools.Register(&tool.Tool{Name: "policy", Description: "PRIVATE"})
	cfg, _ := capabilityFixture(t, "hello", b, LoopConfig{DisabledTools: []string{"policy"}})
	c := cfg.capabilities
	c.ranked(ctx, b, c.index(b), railCompound, "tool", 2)
	waitVectors(t, e)
	found, err := c.find(ctx, b, c.index(b), capabilityArgs{Query: railCompound, Kind: "tool"})
	if err != nil || !strings.Contains(fmt.Sprint(found), "tool:departure") || !strings.Contains(fmt.Sprint(found), "tool:rail_booking") {
		t.Fatal("missing capabilities", found, err)
	}
	if err = b.tools.Disable("departure"); err != nil {
		t.Fatal(err)
	}
	if _, err = c.load(c.index(b), "tool", capabilityArgs{IDs: []string{"tool:departure"}}, nil); err == nil {
		t.Fatal("revoked load")
	}
	exact := c.ranked(ctx, b, c.index(b), "rail_booking", "tool", 1)
	if len(exact) != 1 || exact[0].entry.name != "rail_booking" {
		t.Fatal("exact lookup")
	}
	waitVectors(t, e)
	mu.Lock()
	defer mu.Unlock()
	if len(batches) != 3 || !slices.Equal(batches[0], []string{railCompound, railQuestion, railAction}) || strings.Contains(fmt.Sprint(batches), "PRIVATE") {
		t.Fatalf("expected one shared query batch plus two scoped indexes: %v", batches)
	}
}

func TestMultiIntentWaitAndFallback(t *testing.T) {
	t.Setenv("LH_MULTI_INTENT_RETRIEVAL", "true")
	var slow atomic.Bool
	var calls atomic.Int32
	fakeEmbedding(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if slow.Load() {
			time.Sleep(350 * time.Millisecond)
			w.WriteHeader(503)
			return
		}
		syntheticVector(w, r, func(string) {})
	})
	a, store := embeddingFixture(t)
	ctx := context.Background()
	if err := store.SaveWithOptions("The weather forecast predicts rain.", "fact", memory.TierMedium, .6, memory.SaveOptions{}); err != nil {
		t.Fatal(err)
	}
	req := memory.RecallRequest{Query: "rain", Options: memory.SearchOptions{Limit: 2, IncludeGraph: true, GraphDepth: 1}}
	a.RecallMemory(ctx, req)
	waitVectors(t, a.localVectors())
	if calls.Load() != 2 {
		t.Fatal("single query or document repeated", calls.Load())
	}
	slow.Store(true)
	req.Query = "check rain and book my train then read mail"
	start := time.Now()
	hits, err := a.RecallMemory(ctx, req)
	if err != nil || len(hits) == 0 || time.Since(start) > 170*time.Millisecond {
		t.Fatal("lost fallback or paid per intent", err, len(hits), time.Since(start))
	}
	a.localVectors().wg.Wait()
	hits, err = a.RecallMemory(ctx, req)
	if err != nil || len(hits) == 0 || calls.Load() != 3 {
		t.Fatal("breaker or lexical fallback", calls.Load(), err)
	}
}

func TestMultiIntentWeakChildMatch(t *testing.T) {
	// An unrelated question can be nearly equidistant from every item
	// in a small catalog. Expansion must not turn that tie into two hits.
	flat := map[string]float64{"a": .463, "b": .501, "c": .534}
	if got := semanticIDs(flat, true); len(got) != 0 {
		t.Fatalf("weak child %v", got)
	}
	if got := semanticIDs(flat, false); !slices.Equal(got, []string{"c", "b"}) {
		t.Fatal("original ranking changed")
	}
	flat["c"] = .68
	if got := semanticIDs(flat, true); !slices.Equal(got, []string{"c"}) {
		t.Fatalf("strong child %v", got)
	}
}
