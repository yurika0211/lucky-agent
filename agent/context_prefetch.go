package agent

import (
	"context"
	"time"

	"github.com/yurika0211/luckyagent-runtime/logger"
	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/rag"
	"github.com/yurika0211/luckyagent-runtime/session"
	"github.com/yurika0211/luckyagent-tools/memory"
)

// Prefetch outcomes for lh_context_prefetch_total.
const (
	// contextPrefetchUsed: BuildInput consumed at least one prefetched lookup.
	contextPrefetchUsed = "used"
	// contextPrefetchUnused: BuildInput joined but needed none of the results,
	// for example on a context cache hit or a changed RAG follow-up query.
	contextPrefetchUnused = "unused"
	// contextPrefetchCanceled: the turn context ended before the join.
	contextPrefetchCanceled = "canceled"
	// contextPrefetchAbandoned: the turn returned without building context.
	contextPrefetchAbandoned = "abandoned"
)

// contextPrefetch runs the context lookups that do not depend on the request
// profile while the request-profile classifier waits on the model: memory
// hygiene, the memory route, and the RAG search. The turn settles it right
// after the classifier. BuildInput joins it before its own hygiene step and
// packs the results with the profile's budget, so the messages match a
// serial build. Each result is consumed at most once.
//
// The prefetch goroutine writes the result fields before closing done. The
// turn goroutine reads them only after done is closed and owns the join
// fields, so no lock is needed.
type contextPrefetch struct {
	owner   *Agent
	query   string
	scope   TurnScope
	started time.Time
	cancel  context.CancelFunc
	done    chan struct{}

	// Written by the prefetch goroutine before done closes.
	elapsed     time.Duration
	hygieneDone bool
	memoryRoute memory.RouteAnalysis
	memoryOK    bool
	ragStamp    ragStamp
	ragQuery    string
	ragResults  []rag.RetrievalResult
	ragErr      error
	ragOK       bool

	// Owned by the turn goroutine.
	settled  bool
	joined   bool
	usable   bool
	canceled bool
	waited   time.Duration
	used     bool
	recorded bool
}

// startContextPrefetch starts the lookups for one ordinary turn. Callers
// start it only when the classifier will call the model, because otherwise
// there is no wait to overlap. The query is normalized exactly as BuildInput
// normalizes it. Call stop when the turn ends.
func (a *Agent) startContextPrefetch(ctx context.Context, sess *session.Session, input UserTurnInput) *contextPrefetch {
	if a == nil {
		return nil
	}
	input = input.Normalize()
	ctx, cancel := context.WithCancel(ctx)
	f := &contextPrefetch{
		owner:   a,
		query:   input.RoutingText,
		scope:   input.Scope,
		started: time.Now(),
		cancel:  cancel,
		done:    make(chan struct{}),
	}
	// The lookup helpers read only the agent; budgets are applied at pack time.
	planner := newContextPlanner(a, defaultContextBuildOptions())
	go f.run(ctx, planner, sess)
	return f
}

func (f *contextPrefetch) run(ctx context.Context, planner *contextPlanner, sess *session.Session) {
	defer close(f.done)
	defer func() {
		if r := recover(); r != nil {
			// BuildInput repeats every lookup that did not finish.
			f.memoryOK, f.ragOK = false, false
			logger.Warn("context prefetch panicked", "panic", r)
		}
		f.elapsed = time.Since(f.started)
	}()
	// BuildInput runs hygiene before any memory read, so the route must
	// see the same post-hygiene store.
	planner.agent.runContextMemoryHygieneHook()
	f.hygieneDone = true
	if planner.agent.ContextMemory() != nil {
		f.memoryRoute = planner.lookupMemoryRoute(ctx, f.query, f.scope)
		f.memoryOK = true
	}
	if planner.options.IncludeRAG && planner.ragHasDocuments() {
		f.ragQuery = planner.rewriteRAGFollowUp(sess, f.query)
		f.ragStamp = ragIndexStamp(planner.agent.RAG())
		f.ragResults, f.ragErr = planner.lookupRAG(ctx, f.ragQuery)
		// A canceled search says nothing about the index; let BuildInput retry.
		f.ragOK = ctx.Err() == nil
	}
}

// settle waits until the prefetch goroutine has exited. The turn calls it
// as soon as the classifier returns, before any other memory read of the
// turn (memory tool gate, compact benefit check, BuildInput): aestus
// RouteWithOptions renders route policies into slices shared with the stored
// entry outside its lock, so two routes at once race. When ctx ends first,
// settle cancels the lookups and still waits. The memory route is local and
// the RAG search honors ctx, so that wait is short.
func (f *contextPrefetch) settle(ctx context.Context) {
	if f == nil || f.settled {
		return
	}
	f.settled = true
	waitStart := time.Now()
	select {
	case <-f.done:
	case <-ctx.Done():
		f.canceled = true
		f.cancel()
		<-f.done
	}
	f.waited = time.Since(waitStart)
}

// join attaches the prefetch to BuildInput. A prefetch for another query or
// scope, a canceled one, or one that a read-only build would not have run is
// not usable.
func (f *contextPrefetch) join(ctx context.Context, query string, scope TurnScope, readOnly bool) {
	if f == nil || f.joined {
		return
	}
	f.settle(ctx)
	f.joined = true
	f.usable = !f.canceled && !readOnly && f.query == query && f.scope == scope
}

// ranHygiene reports whether BuildInput may skip its own hygiene step.
func (f *contextPrefetch) ranHygiene() bool {
	return f != nil && f.usable && f.hygieneDone
}

// takeMemoryRoute returns the prefetched route for query and scope once.
func (f *contextPrefetch) takeMemoryRoute(query string, scope TurnScope) (memory.RouteAnalysis, bool) {
	if f == nil || !f.usable || !f.memoryOK || f.query != query || f.scope != scope {
		return memory.RouteAnalysis{}, false
	}
	route := f.memoryRoute
	f.memoryOK = false
	f.memoryRoute = memory.RouteAnalysis{}
	f.used = true
	return route, true
}

// ragStamp identifies the index a single-turn prefetch read. Legacy stats
// are only a freshness check for that turn, never a cache version.
type ragStamp struct {
	index     *rag.Indexer
	revision  uint64
	documents int
	indexedAt time.Time
}

func ragIndexStamp(m *rag.RAGManager) ragStamp {
	if m == nil {
		return ragStamp{}
	}
	s := ragStamp{index: m.Indexer()}
	if r, ok := any(s.index).(interface{ ContentRevision() uint64 }); ok {
		s.revision = r.ContentRevision()
	} else {
		stats := m.Stats()
		s.documents, s.indexedAt = stats.DocumentCount, stats.LastIndexed
	}
	return s
}

// takeRAG returns the prefetched search for retrievalQuery once. The query
// is compared after rewriting because the rewrite reads session history,
// which auto-compact may have changed since the prefetch.
func (f *contextPrefetch) takeRAG(retrievalQuery string, m *rag.RAGManager) ([]rag.RetrievalResult, error, bool) {
	if f == nil || !f.usable || !f.ragOK || f.ragQuery != retrievalQuery || f.ragStamp != ragIndexStamp(m) {
		return nil, nil, false
	}
	results, err := f.ragResults, f.ragErr
	f.ragOK = false
	f.ragResults, f.ragErr = nil, nil
	f.used = true
	return results, err, true
}

// finish records the outcome after BuildInput.
func (f *contextPrefetch) finish() {
	if f == nil || f.recorded || !f.joined {
		return
	}
	f.recorded = true
	switch {
	case f.canceled:
		f.owner.recordContextPrefetch(contextPrefetchCanceled, 0)
	case f.used:
		saved := f.elapsed - f.waited
		if saved < 0 {
			saved = 0
		}
		f.owner.recordContextPrefetch(contextPrefetchUsed, saved)
	default:
		f.owner.recordContextPrefetch(contextPrefetchUnused, 0)
	}
}

// stop ends the prefetch when the turn ends and returns after the goroutine
// has exited. A prefetch that BuildInput never joined is counted as
// abandoned.
func (f *contextPrefetch) stop() {
	if f == nil {
		return
	}
	f.cancel()
	<-f.done
	if !f.joined && !f.recorded {
		f.recorded = true
		f.owner.recordContextPrefetch(contextPrefetchAbandoned, 0)
	}
}

// lookupMemoryRoute runs the memory route for one context build. The caller
// checks that ContextMemory is not nil.
func (p *contextPlanner) lookupMemoryRoute(ctx context.Context, query string, scope TurnScope) memory.RouteAnalysis {
	started := time.Now()
	opts := memory.RouteOptions{
		EntryFilter: func(entry memory.Entry) bool {
			return memoryEntryVisibleInScope(entry, scope)
		},
	}
	var retrieval *semanticMemory
	owner, _ := p.agent.(*Agent)
	if owner != nil && owner.resources != nil {
		retrieval = owner.resources.noteRetrieval
	}
	o, ctx := beginRetrieval(ctx, "context", owner.localVectors())
	route := p.agent.ContextMemory().RouteWithOptions(query, opts)
	if o != nil {
		if retrieval == nil && o.enabled {
			o.skip("unsupported_store")
		}
		for _, v := range route.Entries {
			o.add(v.ID, routeSource)
		}
	}
	if owner != nil {
		retrieval.supplementRoute(ctx, &route, query, opts)
		owner.recordMemoryRecall()
		owner.recordContextLookup(contextLookupMemory, time.Since(started))
	}
	if o != nil {
		for _, v := range route.Entries {
			o.add(v.ID, selectedSource)
		}
		o.finish(ctx.Err())
	}
	return route
}

// ragHasDocuments reports whether a RAG search can return anything.
func (p *contextPlanner) ragHasDocuments() bool {
	return p.agent != nil && p.agent.RAG() != nil && p.agent.RAG().Stats().DocumentCount > 0
}

// lookupRAG runs the RAG search for one context build.
func (p *contextPlanner) lookupRAG(ctx context.Context, retrievalQuery string) ([]rag.RetrievalResult, error) {
	started := time.Now()
	results, err := p.agent.RAG().Search(ctx, retrievalQuery)
	if owner, ok := p.agent.(*Agent); ok {
		owner.recordRAGSearch()
		owner.recordContextLookup(contextLookupRAG, time.Since(started))
	}
	return results, err
}

// contextPrefetchRuntime is the optional loopRuntime extension for the
// prefetch. Test runtimes without it keep the serial build.
type contextPrefetchRuntime interface {
	intentRoutingCallsModel(string, LoopConfig, providerSnapshot) bool
	startContextPrefetch(context.Context, *session.Session, UserTurnInput) *contextPrefetch
	buildContextMessagesWithPrefetch(context.Context, *session.Session, UserTurnInput, contextBuildOptions, providerSnapshot, *contextPrefetch) []provider.Message
}

// buildContextMessagesWithPrefetch is buildContextMessagesForInputWithProvider
// with the turn's prefetch attached. A nil prefetch is a serial build.
func (a *Agent) buildContextMessagesWithPrefetch(ctx context.Context, sess *session.Session, input UserTurnInput, opts contextBuildOptions, turnProvider providerSnapshot, prefetch *contextPrefetch) []provider.Message {
	planner := newContextPlannerWithProvider(a, opts, turnProvider)
	planner.prefetch = prefetch
	return planner.BuildInput(ctx, sess, input)
}
