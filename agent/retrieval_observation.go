package agent

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/yurika0211/luckyagent-runtime/logger"
	"github.com/yurika0211/luckyagent-tools/memory"
)

// IDs are local counters. Even a provider's call ID can contain user input.
// Keep one trace per chat turn and a different call per actual lookup/load.
type retrievalTraceKey struct{}
type retrievalCallKey struct{}

var retrievalSequence atomic.Uint64
var retrievalSamples [3]atomic.Uint64

func withRetrievalTrace(ctx context.Context) context.Context {
	return context.WithValue(ctx, retrievalTraceKey{}, retrievalSequence.Add(1))
}

type retrievalSource uint8

const (
	exactSource retrievalSource = 1 << iota
	lexicalSource
	graphSource
	vectorSource
	routeSource // SDK route and other hits without per-entry scores
	selectedSource
)

type retrievalObservation struct {
	scope              retrievalScope
	trace, call, query uint64
	domain, operation  string
	started            time.Time
	failedLoads        int

	index, model              string
	dimensions                int
	enabled, multi, attempted bool
	state, reason             string
	embedding                 time.Duration

	queries, scored, filtered                   int
	cachedDocs, missingDocs, queuedDocs         int
	queuedQueries, sharedQueries, cachedQueries int
	shared                                      [maxIntentQueries]uint64

	// Transient IDs, never emitted or passed to the worker.
	sources     map[string]retrievalSource
	occurrences int
}

func beginRetrieval(ctx context.Context, op string, engine *localEmbedding) (*retrievalObservation, context.Context) {
	domain, lane, sample := "memory", noteLane, 0
	switch op {
	case "credential_find":
		domain, lane, sample = "tool", credentialLane, 1
	case "capability_find":
		domain, lane, sample = "tool", capLane, 1
	case "tool_load", "skill_load", "plugin_load":
		domain, lane, sample = "tool", capLane, 2
	case "resource":
		lane = resourceLane
	case "recall", "context":
	default:
		return nil, ctx
	}
	every, err := strconv.ParseUint(strings.TrimSpace(os.Getenv("LH_RETRIEVAL_TRACE_EVERY")), 10, 32)
	if err != nil {
		every = 1
	}
	if every == 0 || (every > 1 && (retrievalSamples[sample].Add(1)-1)%every != 0) ||
		!logger.GetLogger().Enabled(ctx, slog.LevelInfo) {
		return nil, ctx
	}
	trace, _ := ctx.Value(retrievalTraceKey{}).(uint64)
	id := retrievalSequence.Add(1)
	if trace == 0 {
		trace = id
	}
	o := &retrievalObservation{trace: trace, call: id, operation: op, domain: domain, index: lane,
		started: time.Now(), reason: "not_run", state: "unchecked"}
	if op == "capability_find" || domain == "memory" {
		o.scope, _ = ctx.Value(retrievalScopeKey{}).(retrievalScope)
	}
	if sample != 2 {
		o.query = retrievalSequence.Add(1)
		o.queries = 1
		if engine == nil {
			o.reason = "disabled"
		} else {
			o.enabled = true
			o.dimensions = engine.config.dimensions
			o.multi = engine.planner != nil
			o.model = "custom"
			if engine.config.model == "qwen3-embedding-0.6b" {
				o.model = "qwen3-embedding-0.6b"
			}
		}
	}
	return o, context.WithValue(ctx, retrievalCallKey{}, o)
}

func observedRetrieval(ctx context.Context) *retrievalObservation {
	o, _ := ctx.Value(retrievalCallKey{}).(*retrievalObservation)
	return o
}

func (o *retrievalObservation) skip(reason string) {
	if o != nil {
		o.reason = reason
	}
}

func (o *retrievalObservation) add(id string, source retrievalSource) {
	if o == nil {
		return
	}
	if o.sources == nil {
		o.sources = make(map[string]retrievalSource)
	}
	if source != selectedSource {
		o.occurrences++
	}
	o.sources[id] |= source
}

func (o *retrievalObservation) toolHits(hits []capabilityHit) {
	if o == nil {
		return
	}
	for _, h := range hits {
		source := lexicalSource
		if h.score >= 10000 {
			source = exactSource
		}
		o.add(h.entry.ID, source)
	}
}

func (o *retrievalObservation) memoryHit(hit memory.SearchResult) {
	if o == nil {
		return
	}
	var source retrievalSource
	if hit.DirectScore > 0 {
		source |= lexicalSource
	}
	if hit.GraphScore > 0 || len(hit.Paths) > 0 {
		source |= graphSource
	}
	if source == 0 {
		source = routeSource
	}
	o.add(hit.Entry.ID, source)
}

// A candidate may have multiple sources, or occur under multiple intents.
// Count distinct IDs at each boundary. Never count the ranker's priority
// insertions as extra results, or infer a graph path from a combined score.
type sourceCounts struct{ candidates, only, selected, selectedOnly int }

func (o *retrievalObservation) counts(source retrievalSource) (c sourceCounts) {
	for _, mask := range o.sources {
		if mask&source == 0 {
			continue
		}
		c.candidates++
		only := mask&^selectedSource == source
		if only {
			c.only++
		}
		if mask&selectedSource != 0 {
			c.selected++
			if only {
				c.selectedOnly++
			}
		}
	}
	return
}

func (o *retrievalObservation) finish(err error) {
	if o == nil {
		return
	}
	o.emit(logger.GetLogger(), err)
}

// Only fixed labels, counters, flags and elapsed times reach the logger.
// In particular, never stringify a job, observation, user error or config.
func (o *retrievalObservation) emit(log *slog.Logger, err error) {
	status := "ok"
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		status = "timeout"
	case errors.Is(err, context.Canceled):
		status = "cancelled"
	case o.failedLoads > 0:
		status = "item_error"
	case err != nil:
		status = "error"
	}
	args := []any{"trace_id", o.trace, "call_id", o.call, "domain", o.domain, "operation", o.operation,
		"status", status, "elapsed_us", time.Since(o.started).Microseconds()}
	if o.query == 0 {
		if o.failedLoads > 0 {
			args = append(args, "failed_items", o.failedLoads)
		}
		log.Info("capability load", args...)
		return
	}
	cache := "unchecked"
	if o.cachedQueries > 0 {
		cache = "hit"
		if o.cachedQueries < o.queries {
			cache = "mixed"
		}
	} else if o.queuedQueries+o.sharedQueries > 0 {
		cache = "miss"
	}
	v := o.counts(vectorSource)
	reason := o.reason
	if o.scored > 0 && v.candidates == 0 && reason == "scored" {
		reason = "below_cutoff"
		if o.filtered > 0 {
			reason = "filtered"
		}
	}
	// A deliberate bypass (exact name, full route) is not a failure.
	fallback := false
	switch reason {
	case "disabled", "not_run", "incomplete", "exact", "route_full":
	default:
		fallback = o.enabled && status == "ok" && v.candidates == 0
	}
	args = append(args, "query_id", o.query, "vector_enabled", o.enabled, "vector_attempted", o.attempted,
		"vector_state", reason, "vector_participated", o.scored > 0,
		"vector_fallback", fallback, "vector_filtered", o.filtered,
		"index_version", o.index, "index_state", o.state, "query_cache", cache,
		"multi_enabled", o.multi, "queries", o.queries, "intents", max(1, o.queries-1),
		"vector_scored", o.scored, "vector_selected", v.selected, "vector_only_selected", v.selectedOnly)
	if o.enabled {
		args = append(args, "model", o.model, "dimensions", o.dimensions, "embedding_us", o.embedding.Microseconds(),
			"doc_hits", o.cachedDocs, "doc_misses", o.missingDocs, "doc_queued", o.queuedDocs,
			"query_hits", o.cachedQueries, "query_queued", o.queuedQueries, "query_joined", o.sharedQueries)
		if o.sharedQueries > 0 {
			args = append(args, "joined_calls", o.shared[:o.sharedQueries])
		}
	}
	common, selectedCommon, selected := 0, 0, 0
	for _, mask := range o.sources {
		sources := mask &^ selectedSource
		if mask&selectedSource != 0 {
			selected++
		}
		if sources&(sources-1) != 0 {
			common++
			if mask&selectedSource != 0 {
				selectedCommon++
			}
		}
	}
	args = append(args, "candidates", len(o.sources), "duplicates", max(0, o.occurrences-len(o.sources)),
		"shared", common, "selected", selected, "shared_selected", selectedCommon,
		"vector", v.candidates, "vector_only", v.only)
	for i, name := range [...]string{"exact", "lexical", "graph", "vector", "route"} {
		if source := retrievalSource(1 << i); source != vectorSource {
			c := o.counts(source)
			if c.candidates != 0 {
				args = append(args, name, c.candidates, name+"_only", c.only, name+"_selected", c.selected, name+"_only_selected", c.selectedOnly)
			}
		}
	}
	log.Info("retrieval summary", args...)
	o.scope.record(args)
}
