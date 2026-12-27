package agent

import (
	"context"
	"fmt"
	sdk "github.com/yurika0211/aestus/memory"
	"github.com/yurika0211/aestus/memory/resource"
	"github.com/yurika0211/luckyagent-runtime/memoryaestus"
	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/tool"
	"github.com/yurika0211/luckyagent-tools/memory"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type embeddingMeter struct {
	http.RoundTripper
	calls atomic.Int64
}

func (m *embeddingMeter) RoundTrip(r *http.Request) (*http.Response, error) {
	m.calls.Add(1)
	return m.RoundTripper.RoundTrip(r)
}

func waitVectors(t *testing.T, e *localEmbedding) {
	t.Helper()
	until := time.Now().Add(45 * time.Second)
	for time.Now().Before(until) {
		e.mu.Lock()
		busy, failed := e.running, time.Now().Before(e.retryAt)
		e.mu.Unlock()
		if failed {
			t.Fatal("local embedding circuit open")
		}
		if !busy {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("embedding worker did not finish")
}

func embeddingFixture(t *testing.T) (*Agent, *memoryaestus.Store) {
	t.Helper()
	in := phase1Inputs(t)
	store, err := memoryaestus.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	in.Memory.Store = store
	a, err := NewWithInputs(Options{}, &in)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close() })
	if a.localVectors() == nil {
		t.Fatal("embedding adapter was not bound")
	}
	return a, store
}

// Only this opt-in test contacts a real server. No home vault, API keys,
// external provider, tools or resource files are used.
func TestLocalEmbeddingLive(t *testing.T) {
	if os.Getenv("LH_TEST_LOCAL_EMBEDDING") != "1" {
		t.Skip("requires local loopback embedding server")
	}
	t.Setenv("LH_LOCAL_EMBEDDING", "true")
	t.Setenv("LH_EMBEDDING_URL", "http://127.0.0.1:8088/v1/embeddings")
	t.Setenv("LH_EMBEDDING_MODEL", "qwen3-embedding-0.6b")
	t.Setenv("LH_EMBEDDING_DIMS", "1024")
	t.Setenv(capabilityRoutingEnv, "true")
	t.Setenv(toolIntentGatingEnv, "off")
	a, store := embeddingFixture(t)
	e := a.localVectors()
	meter := &embeddingMeter{RoundTripper: e.client.Transport}
	e.client.Transport = meter
	ctx := context.Background()
	b, p := routingFixture(1)
	b.resources = &RuntimeResources{localEmbedding: e}
	b.cfg = a.cfg
	b.gateway = tool.NewGateway(b.tools)
	authorizeTestAgentSandbox(t, b)
	type row struct{ name, summary, query, question, content string }
	cases := []row{
		{"weather_forecast", "Check local rainfall and air temperature", "明天出门要带伞吗", "明天的降水概率是多少", "Tomorrow's weather forecast predicts heavy rain, bring an umbrella."},
		{"rail_booking", "Reserve a seat on a passenger train", "新幹線の切符を買いたい", "新幹線の予約は何時", "The bullet train reservation departs at noon from Tokyo station."},
		{"currency_rates", "Convert money between foreign currencies", "yen to dollars", "what is the foreign exchange rate", "The budget uses a yen to dollar conversion rate of 150."},
		{"calendar_plan", "Schedule appointments and meetings", "预订会议时间", "研讨会安排在哪天", "Our conference meeting is scheduled for next Tuesday."},
		{"recipe_lookup", "Look up cooking instructions for dishes", "夕食の作り方", "スープの作り方", "The recipe for cooking tomato soup calls for basil."},
		{"parcel_tracker", "Check shipment delivery status", "where is my package", "when will the parcel arrive", "The courier will deliver the shipment on Thursday."},
	}
	var ids []string
	var executed []string
	for _, r := range cases {
		b.tools.Register(&tool.Tool{Name: r.name, Description: r.summary, Handler: func(map[string]any) (string, error) { executed = append(executed, r.name); return "synthetic ok", nil }})
		saved, err := store.SaveWithOptionsResult(r.content, "fact", memory.TierMedium, .6, memory.SaveOptions{})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, saved.ID)
	}
	b.tools.Register(&tool.Tool{Name: "hidden_weather", Description: "明天出门要带伞吗", HiddenFromModel: true})
	b.tools.Register(&tool.Tool{Name: "denied_weather", Description: "明天出门要带伞吗", Permission: tool.PermDeny})
	cfg, _ := capabilityFixture(t, "你好", b, LoopConfig{})
	c := cfg.capabilities
	idx := c.index(b)
	if len(idx) != len(cases)+1 {
		t.Fatal("unexpected visible catalog size", len(idx))
	}
	search := func(q string) []string {
		var out []string
		for _, h := range c.ranked(ctx, b, c.index(b), strings.ToLower(q), "tool", 3) {
			out = append(out, h.entry.name)
		}
		return out
	}
	recall := func(q string) []string {
		results, err := a.RecallMemory(ctx, memory.RecallRequest{Query: q, Options: memory.SearchOptions{Limit: 3, IncludeGraph: true, GraphDepth: 1, SkipAccessStats: true}})
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, hit := range results {
			out = append(out, hit.Entry.ID)
		}
		return out
	}
	start := time.Now()
	coldTools := search(cases[0].query)
	coldToolElapsed := time.Since(start)
	mstart := time.Now()
	coldMemory := recall(cases[0].question)
	coldMemoryElapsed := time.Since(mstart)
	waitVectors(t, e)
	t.Logf("empty index tools=%d/%s notes=%d/%s full build=%s calls=%d", len(coldTools), coldToolElapsed, len(coldMemory), coldMemoryElapsed, time.Since(start), meter.calls.Load())
	if coldToolElapsed > time.Second || coldMemoryElapsed > time.Second {
		t.Fatal("cold path blocked")
	}
	for _, mode := range []string{"warm", "cached"} {
		var durations []time.Duration
		var tools, notes, lexTools, lexNotes int
		before := meter.calls.Load()
		for i, r := range cases {
			for _, h := range idx.search(r.query, "tool", 3) {
				if h.entry.name == r.name {
					lexTools++
					break
				}
			}
			base, err := store.Recall(ctx, memory.RecallRequest{Query: r.question, Options: memory.SearchOptions{Limit: 3, IncludeGraph: true, GraphDepth: 1, SkipAccessStats: true}})
			if err != nil {
				t.Fatal(err)
			}
			for _, h := range base {
				if h.Entry.ID == ids[i] {
					lexNotes++
					break
				}
			}
			start := time.Now()
			matches := search(r.query)
			durations = append(durations, time.Since(start))
			start = time.Now()
			found := recall(r.question)
			durations = append(durations, time.Since(start))
			if slices.Contains(matches, r.name) {
				tools++
			}
			if slices.Contains(found, ids[i]) {
				notes++
			}
			t.Logf("%s %d tool=%t memory=%t candidates=%v", mode, i, slices.Contains(matches, r.name), slices.Contains(found, ids[i]), matches)
		}
		slices.Sort(durations)
		t.Logf("%s Recall@3 tool=%d/%d notes=%d/%d lexical=%d,%d p95=%s n=%d calls=%d", mode, tools, len(cases), notes, len(cases), lexTools, lexNotes, durations[(95*len(durations)+99)/100-1], len(durations), meter.calls.Load()-before)
		if mode == "cached" && (meter.calls.Load() != before || tools < 4 || notes < 4) {
			t.Error("insufficient recall or cache miss")
		}
		waitVectors(t, e)
	}
	negativeTools, negativeNotes, baselineTools, baselineNotes := 0, 0, 0, 0
	negatives := []string{"火星の地質年代測定", "量子色动力学", "medieval poetry", "宇宙の起源", "how do I trim a hedge", "你好", "公元前的陶器", "violin tuning", "細胞の構造"}
	for _, q := range negatives {
		if len(idx.search(q, "tool", 3)) > 0 {
			baselineTools++
		}
		raw, err := store.Recall(ctx, memory.RecallRequest{Query: q, Options: memory.SearchOptions{Limit: 3, IncludeGraph: true, GraphDepth: 1, SkipAccessStats: true}})
		if err != nil {
			t.Fatal(err)
		}
		if len(raw) > 0 {
			baselineNotes++
		}
		if len(search(q)) > 0 {
			negativeTools++
		}
		if len(recall(q)) > 0 {
			negativeNotes++
		}
	}
	t.Logf("negative queries=%d false hits tools=%d notes=%d baseline=%d,%d", len(negatives), negativeTools, negativeNotes, baselineTools, baselineNotes)
	if negativeTools > 1 || negativeNotes > 1 {
		t.Error("excessive false hits")
	}
	before := meter.calls.Load()
	if v := search("rail_booking"); len(v) == 0 || v[0] != "rail_booking" || before != meter.calls.Load() {
		t.Fatal("exact ID lost")
	}
	if names := b.extractRequiredToolNames("开个 subagent 写总结"); !slices.Contains(names, "subagent") {
		t.Fatal("unprotected delegation")
	}
	// Script only the provider. The discovery result must supply the target
	// before the loader, next request and real registry dispatch can succeed.
	round, schemas, tokens := 0, 0, 0
	p.chat = func(msgs []provider.Message, opts provider.CallOptions) (*provider.Response, error) {
		if len(opts.Tools) == 0 && round == 0 {
			return &provider.Response{Content: `{"profile":"tool_task","confidence":0.95}`}, nil
		}
		names := toolNamesIn(opts.Tools)
		if names["hidden_weather"] || names["denied_weather"] {
			return nil, fmt.Errorf("scope crossed")
		}
		tokens += estimateToolSchemas(b.contextEst, opts.Tools)
		schemas += len(opts.Tools)
		round++
		name, args := "", ""
		switch round {
		case 1:
			name, args = "capability_find", `{"query":"明天出门要带伞吗","type":"tool","limit":3}`
		case 2:
			if !strings.Contains(msgs[len(msgs)-1].Content, "tool:weather_forecast") {
				return nil, fmt.Errorf("semantic target absent")
			}
			name, args = "tool_load", `{"ids":["tool:weather_forecast"]}`
		case 3:
			name, args = "weather_forecast", "{}"
		default:
			return &provider.Response{Content: "synthetic complete", FinishReason: "stop"}, nil
		}
		if !names[name] {
			return nil, fmt.Errorf("missing schema %s", name)
		}
		return &provider.Response{ToolCalls: []provider.ToolCall{{ID: fmt.Sprintf("local_%d", round), Name: name, Arguments: args}}}, nil
	}
	loop := phase1LoopConfig("native")
	loop.MaxIterations = 6
	if _, err := b.RunLoop(ctx, "帮我检查出门条件", loop); err != nil || !slices.Equal(executed, []string{"weather_forecast"}) {
		t.Fatalf("loop %v %v", err, executed)
	}
	t.Logf("RunLoop round=%d schema_count_sum=%d estimated_schema_tokens=%d", round, schemas, tokens)
	testDescriptionLane(t, a)
	waitVectors(t, e)
	before = meter.calls.Load()
	if err := store.SaveWithOptions("A new note on synthetic gardening supplies", "fact", memory.TierMedium, .5, memory.SaveOptions{}); err != nil {
		t.Fatal(err)
	}
	recall(cases[0].question)
	waitVectors(t, e)
	if meter.calls.Load() != before+1 {
		t.Error("single incremental note should require one request")
	}
	if len(search(cases[0].query)) == 0 || meter.calls.Load() != before+1 {
		t.Error("note addition invalidated tool lane")
	}
	t.Logf("incremental insert calls=%d", meter.calls.Load()-before)

	t.Logf("total calls=%d", meter.calls.Load())
}

func testDescriptionLane(t *testing.T, a *Agent) {
	t.Helper()
	s, err := sdk.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	registry, err := resource.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	ref := resource.Ref{ID: "deck", Version: "v1"}
	hidden := resource.Ref{ID: "hidden", Version: "v1"}
	for _, v := range []resource.Ref{ref, hidden} {
		if _, err = s.SaveWithOptionsResult("fixture "+v.ID, "fact", sdk.TierMedium, .6, sdk.SaveOptions{Resources: []resource.Ref{v}}); err != nil {
			t.Fatal(err)
		}
		m, err := registry.Import(v, "fixture.txt", "text/plain", strings.NewReader("DO_NOT_EMBED_ORIGINAL"), 512)
		if err != nil {
			t.Fatal(err)
		}
		text := "Long range weather forecast for tomorrow predicts thunderstorms and rain."
		if v == hidden {
			text = "SECRET_DESCRIPTION"
		}
		err = registry.Annotate(resource.Annotations{Ref: v, SHA256: m.SHA256, Fragments: []resource.Fragment{{Kind: "summary", Text: text, Evidence: resource.Evidence{Source: "synthetic", GeneratorVersion: "one", At: time.Now(), Location: resource.Locator{Page: 1}}}}})
		if err != nil {
			t.Fatal(err)
		}
	}
	permit := func(v resource.Ref, l resource.Level) bool {
		if l == resource.Original {
			t.Error("unexpected original read")
		}
		return v == ref && l != resource.Original
	}
	q := sdk.ResourceQuery{Query: "明天的降水概率是多少", EntryFilter: func(sdk.Entry) bool { return true }, Permit: permit, Text: a.ResourceTextIndex(registry, permit)}
	if _, err = s.RecallResources(context.Background(), registry, q); err != nil {
		t.Fatal(err)
	}
	waitVectors(t, a.localVectors())
	out, err := s.RecallResources(context.Background(), registry, q)
	if err != nil || len(out.Hits) != 1 || out.Hits[0].Metadata.Ref != ref || out.Hits[0].Scores.Text <= 0 || !out.Hits[0].Uncertain || len(out.Hits[0].Original) > 0 {
		t.Fatalf("resource missing or out of scope %v, hits=%d", err, len(out.Hits))
	}
}
