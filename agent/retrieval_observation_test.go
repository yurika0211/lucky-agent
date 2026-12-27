package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yurika0211/luckyagent-runtime/logger"
	"github.com/yurika0211/luckyagent-runtime/tool"
	"github.com/yurika0211/luckyagent-tools/memory"
)

func retrievalMark() uint64 { _, _, seq := logger.RingStats(); return seq }

func retrievalEvents(t *testing.T, after uint64, message string) []map[string]any {
	t.Helper()
	entries, _ := logger.QueryLogs(logger.LogQuery{AfterSeq: after})
	var events []map[string]any
	for _, entry := range entries {
		switch entry.Message {
		case "capability load", "retrieval summary", "embedding batch":
			data, err := json.Marshal(entry)
			if err != nil || strings.Contains(string(data), "CANARY") {
				t.Fatal("opaque data in telemetry")
			}
			if message == entry.Message {
				events = append(events, entry.Attrs)
			}
		}
	}
	return events
}

func onlyRetrieval(t *testing.T, mark uint64, msg string, fields ...any) map[string]any {
	t.Helper()
	events := retrievalEvents(t, mark, msg)
	if len(events) != 1 {
		t.Fatalf("want one %s, got %d", msg, len(events))
	}
	requireRetrieval(t, events[0], fields...)
	return events[0]
}

func requireRetrieval(t *testing.T, entry map[string]any, fields ...any) {
	t.Helper()
	for i := 0; i < len(fields); i += 2 {
		key := fields[i].(string)
		if fmt.Sprint(entry[key]) != fmt.Sprint(fields[i+1]) {
			t.Errorf("field %s want %v, got %v", key, fields[i+1], entry[key])
		}
	}
}

func TestRetrievalObservationToolBoundary(t *testing.T) {
	t.Setenv("LH_RETRIEVAL_TRACE_EVERY", "1")
	a, _ := routingFixture(398)
	a.tools.Register(&tool.Tool{Name: "forecast", Description: "CANARY rain"})
	a.tools.Register(&tool.Tool{Name: "CANARY_hidden", HiddenFromModel: true, Description: "rain"})
	ctx := withRetrievalTrace(context.Background())
	var requests atomic.Int32
	fakeEmbedding(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		syntheticVector(w, r, func(s string) {
			if strings.Contains(s, "CANARY_hidden") {
				t.Error("hidden tool indexed")
			}
		})
	})
	before := retrievalMark()
	cfg, opts := capabilityFixture(t, "hello", a, LoopConfig{})
	if _, err := a.chatLoopIteration(ctx, nil, opts, false, cfg.turn.Provider); err != nil {
		t.Fatal(err)
	}
	if len(opts.Tools) == 0 || len(retrievalEvents(t, before, "retrieval summary")) != 0 {
		t.Fatal("catalog delivery counted as search")
	}
	run := func(op, raw string) string {
		t.Helper()
		result, err := a.runCapability(ctx, pluginCallPolicy{Config: cfg}, op, raw, true, nil, "cli")
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(result.Output, "trace_id") || strings.Contains(result.Output, "vector_") {
			t.Fatal("changed wire format")
		}
		return result.Output
	}
	run("capability_find", `{"query":"CANARY","type":"tool"}`)
	disabled := onlyRetrieval(t, before, "retrieval summary", "vector_state", "disabled", "vector_enabled", false, "lexical_only_selected", 1)
	e := embeddingFromEnv()
	defer e.close()
	a.resources = &RuntimeResources{localEmbedding: e}
	mark := retrievalMark()
	run("capability_find", `{"query":"forecast"}`)
	onlyRetrieval(t, mark, "retrieval summary", "vector_state", "exact", "vector_attempted", false, "exact_only_selected", 1, "trace_id", disabled["trace_id"])
	if requests.Load() != 0 {
		t.Fatal("exact match sent an embedding request")
	}
	mark = retrievalMark()
	run("tool_load", `{"ids":["tool:forecast"]}`)
	onlyRetrieval(t, mark, "capability load", "operation", "tool_load", "status", "ok", "trace_id", disabled["trace_id"])
	if len(retrievalEvents(t, mark, "retrieval summary")) > 0 {
		t.Fatal("load counted as search")
	}
	mark = retrievalMark()
	run("capability_find", `{"query":"umbrella","type":"tool"}`)
	cold := onlyRetrieval(t, mark, "retrieval summary", "index_state", "cold", "query_cache", "miss", "vector_state", "index_pending", "vector_scored", 0, "query_queued", 1)
	waitVectors(t, e)
	batches := retrievalEvents(t, mark, "embedding batch")
	if len(batches) != 5 || requests.Load() != 101 {
		t.Fatalf("expected one query and sampled indexing, got %d", len(batches))
	}
	for _, batch := range batches {
		requireRetrieval(t, batch, "call_id", cold["call_id"], "query_id", cold["query_id"], "result", "success")
	}
	n := requests.Load()
	mark = retrievalMark()
	got := run("capability_find", `{"query":"umbrella","type":"tool","limit":2}`)
	if !strings.Contains(got, "tool:forecast") || requests.Load() != n {
		t.Fatal("cache did not satisfy search")
	}
	onlyRetrieval(t, mark, "retrieval summary", "query_cache", "hit", "vector_participated", true, "vector_fallback", false, "index_state", "warm", "vector_only_selected", 1, "vector_selected", 1, "selected", 1)
	mark = retrievalMark()
	run("capability_find", `{"query":"rain","type":"tool"}`)
	onlyRetrieval(t, mark, "retrieval summary", "query_cache", "miss", "vector_only_selected", 0, "shared_selected", 1, "lexical_selected", 1, "vector_selected", 1)
	mark = retrievalMark()
	if _, err := a.runCapability(ctx, pluginCallPolicy{Config: cfg}, "capability_find", "CANARY", true, nil, "cli"); err == nil {
		t.Fatal("invalid call accepted")
	}
	onlyRetrieval(t, mark, "retrieval summary", "status", "error", "selected", 0, "vector_attempted", false)
}

func TestRetrievalObservationMemory(t *testing.T) {
	t.Setenv("LH_RETRIEVAL_TRACE_EVERY", "1")
	t.Setenv("LH_MULTI_INTENT_RETRIEVAL", "true")
	fakeEmbedding(t, func(w http.ResponseWriter, r *http.Request) { syntheticVector(w, r, func(string) {}) })
	a, store := embeddingFixture(t)
	ctx := withRetrievalTrace(context.Background())
	recall := func(query string) map[string]any {
		t.Helper()
		mark := retrievalMark()
		hits, err := a.RecallMemory(ctx, memory.RecallRequest{Query: query, Options: memory.SearchOptions{Limit: 3}})
		if err != nil {
			t.Fatal(err)
		}
		event := onlyRetrieval(t, mark, "retrieval summary", "domain", "memory", "operation", "recall", "selected", len(hits))
		records, _ := logger.QueryLogs(logger.LogQuery{AfterSeq: mark, Contains: "memory recall"})
		if len(records) == 0 || fmt.Sprint(records[0].Attrs["call_id"]) != fmt.Sprint(event["call_id"]) {
			t.Fatal("phase correlation")
		}
		return event
	}
	requireRetrieval(t, recall("CANARY umbrella"), "vector_state", "empty_index")
	if err := store.SaveWithOptions("CANARY_note rain", "fact", memory.TierMedium, .6, memory.SaveOptions{}); err != nil {
		t.Fatal(err)
	}
	requireRetrieval(t, recall(railCompound), "index_state", "cold", "intents", 2, "queries", 3)
	waitVectors(t, a.localVectors())
	requireRetrieval(t, recall(railCompound), "vector_state", "below_cutoff", "vector_participated", true, "vector_fallback", true, "vector_scored", 3, "selected", 0)
	hit := recall("umbrella")
	requireRetrieval(t, hit, "vector_only_selected", 1, "query_cache", "miss", "doc_hits", 1)
	mark := retrievalMark()
	p := &contextPlanner{agent: a, est: a.contextEst}
	p.lookupMemoryRoute(ctx, "umbrella", TurnScope{})
	onlyRetrieval(t, mark, "retrieval summary", "operation", "context", "trace_id", hit["trace_id"], "query_cache", "hit", "vector_only_selected", 1)
	mark = retrievalMark()
	o, _ := beginRetrieval(ctx, "recall", a.localVectors())
	o.memoryHit(memory.SearchResult{Entry: memory.Entry{ID: "CANARY_1"}, GraphScore: .5, DirectScore: 1})
	o.memoryHit(memory.SearchResult{Entry: memory.Entry{ID: "CANARY_2"}, GraphScore: .5})
	o.add("CANARY_1", vectorSource)
	o.add("CANARY_1", vectorSource)
	o.add("CANARY_1", selectedSource)
	o.add("CANARY_2", selectedSource)
	o.finish(errors.New("CANARY_ciphertext"))
	onlyRetrieval(t, mark, "retrieval summary", "status", "error", "graph", 2, "graph_only_selected", 1, "shared_selected", 1, "vector_only_selected", 0, "duplicates", 2, "candidates", 2)
}

func TestRetrievalObservationRequestLifetime(t *testing.T) {
	for _, failure := range []string{"wait_timeout", "request_timeout", "http_error", "shape_mismatch"} {
		t.Run(failure, func(t *testing.T) {
			t.Setenv("LH_RETRIEVAL_TRACE_EVERY", "1")
			var fail atomic.Bool
			release := make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			fakeEmbedding(t, func(w http.ResponseWriter, r *http.Request) {
				if fail.Load() {
					switch failure {
					case "wait_timeout", "request_timeout":
						<-release
					case "http_error":
						http.Error(w, "CANARY ciphertext", 503)
						return
					case "shape_mismatch":
						fmt.Fprint(w, `{"model":"CANARY","data":[]}`)
						return
					}
				}
				syntheticVector(w, r, func(string) {})
			})
			t.Setenv("LH_EMBEDDING_WAIT_MS", "500")
			if failure == "wait_timeout" {
				t.Setenv("LH_EMBEDDING_WAIT_MS", "20")
			}
			e := embeddingFromEnv()
			defer e.close()
			docs := []embeddingDoc{{"CANARY", "rain"}}
			ctx := context.Background()
			e.scores(ctx, noteLane, "prime", docs)
			waitVectors(t, e)
			if failure == "request_timeout" {
				e.client.Timeout = 30 * time.Millisecond
			}
			fail.Store(true)
			run := func(expected string) map[string]any {
				t.Helper()
				before := retrievalMark()
				o, child := beginRetrieval(ctx, "recall", e)
				if e.scores(child, noteLane, "CANARY umbrella", docs) != nil {
					t.Fatal("unexpected scores")
				}
				o.finish(nil)
				return onlyRetrieval(t, before, "retrieval summary", "vector_state", expected, "vector_scored", 0, "vector_selected", 0)
			}
			mark := retrievalMark()
			event := run(failure)
			result := failure
			if failure == "wait_timeout" {
				other := run("slow_pending")
				requireRetrieval(t, other, "query_joined", 1, "joined_calls", fmt.Sprintf("[%v]", event["call_id"]))
				result = "success"
			} else {
				run("circuit_open")
			}
			unblock()
			e.wg.Wait()
			onlyRetrieval(t, mark, "embedding batch", "result", result, "kind", "query", "call_id", event["call_id"])
		})
	}
}

func TestRetrievalObservationSampling(t *testing.T) {
	for _, every := range []int{0, 1, 4} {
		t.Setenv("LH_RETRIEVAL_TRACE_EVERY", fmt.Sprint(every))
		mark := retrievalMark()
		for range 12 {
			o, _ := beginRetrieval(context.Background(), "capability_find", nil)
			o.finish(nil)
		}
		want := 0
		if every > 0 {
			want = 12 / every
		}
		if len(retrievalEvents(t, mark, "retrieval summary")) != want {
			t.Fatal("unexpected sample frequency")
		}
	}
	if o, _ := beginRetrieval(context.Background(), "CANARY", nil); o != nil {
		t.Fatal("untrusted operation")
	}
}

func BenchmarkRetrievalObservation(b *testing.B) {
	log := slog.New(slog.NewJSONHandler(io.Discard, nil))
	e := &localEmbedding{config: localEmbeddingConfig{model: "fixture", dimensions: 1024}}
	for _, every := range []string{"0", "1"} {
		b.Run("every_"+every, func(b *testing.B) {
			b.Setenv("LH_RETRIEVAL_TRACE_EVERY", every)
			b.ReportAllocs()
			ctx := withRetrievalTrace(context.Background())
			for b.Loop() {
				o, _ := beginRetrieval(ctx, "capability_find", e)
				for _, id := range []string{"a", "b", "c", "d", "e"} {
					o.add(id, lexicalSource)
					o.add(id, selectedSource)
				}
				o.add("a", vectorSource)
				if o != nil {
					o.emit(log, nil)
				}
			}
		})
	}
}
