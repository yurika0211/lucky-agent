package agent

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/yurika0211/luckyagent-runtime/logger"
	"github.com/yurika0211/luckyagent-tools/memory"
)

// DefaultMemoryRecallTimeout bounds one memory recall. The vault search holds
// its lock until it finishes, so a cancelled caller used to wait out the
// request deadline. 15s is far above a small vault and far under the hangs
// that ran for minutes on an empty result.
const DefaultMemoryRecallTimeout = 15 * time.Second

// Limit detached calls per store, including Count and Get calls that cannot
// observe cancellation. Waiting for a slot is part of the same recall budget.
const maxRecallWorkers = 8

// RecallTimeoutError is a recall that exceeded its own deadline. Partial is
// set only when a phase finished before the deadline; a hang inside one phase
// returns this error with Partial nil.
type RecallTimeoutError struct {
	Limit   time.Duration
	Phase   string
	Partial []memory.SearchResult
}

func (e *RecallTimeoutError) Error() string {
	if e == nil {
		return "memory recall timed out"
	}
	return "memory recall timed out after " + e.Limit.String() + " during " + e.Phase
}

func (e *RecallTimeoutError) Timeout() bool { return true }

func (e *RecallTimeoutError) Unwrap() error { return context.DeadlineExceeded }

// recallObservation is one recall's phase timings. Zero durations are phases
// that did not run. ScanScope is -1 until Count returns; ReadCount is
// notes opened one by one after the scan.
type recallObservation struct {
	CallID       uint64
	Scan         time.Duration
	ScanScope    int
	Graph        time.Duration
	GraphHits    int
	Read         time.Duration
	ReadCount    int
	Hits         int
	Partial      bool
	TimedOut     bool
	TimeoutPhase string
}

// recallObserver receives phase timings. Tests install one; production logs.
type recallObserver interface {
	observeRecall(recallObservation)
}

type logRecallObserver struct{}

func (logRecallObserver) observeRecall(obs recallObservation) {
	args := []any{
		"scan_ms", obs.Scan.Milliseconds(),
		"scan_scope", obs.ScanScope,
		"graph_ms", obs.Graph.Milliseconds(),
		"graph_hits", obs.GraphHits,
		"read_ms", obs.Read.Milliseconds(),
		"read_count", obs.ReadCount,
		"hits", obs.Hits,
		"partial", obs.Partial,
		"timed_out", obs.TimedOut,
	}
	if obs.CallID != 0 {
		args = append(args, "call_id", obs.CallID)
	}
	if obs.TimeoutPhase != "" {
		args = append(args, "timeout_phase", obs.TimeoutPhase)
	}
	if obs.TimedOut {
		logger.Warn("memory recall timed out", args...)
		return
	}
	logger.Info("memory recall", args...)
}

// recallTimeoutStore bounds Recall and records scan, graph, and per-note read
// time. Ranking stays on the inner store.
type recallTimeoutStore struct {
	memory.RuntimeStore
	timeout     time.Duration
	observer    recallObserver
	initWorkers sync.Once
	workers     chan struct{}
}

func wrapRecallTimeout(store memory.RuntimeStore, timeout time.Duration) memory.RuntimeStore {
	if store == nil {
		return nil
	}
	if timeout <= 0 {
		timeout = DefaultMemoryRecallTimeout
	}
	if existing, ok := store.(*recallTimeoutStore); ok {
		existing.timeout = timeout
		return existing
	}
	return &recallTimeoutStore{
		RuntimeStore: store,
		timeout:      timeout,
		observer:     logRecallObserver{},
	}
}

func (s *recallTimeoutStore) Recall(ctx context.Context, request memory.RecallRequest) ([]memory.SearchResult, error) {
	if s == nil || s.RuntimeStore == nil {
		return nil, errors.New("memory runtime is unavailable")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	timeout := s.timeout
	if timeout <= 0 {
		timeout = DefaultMemoryRecallTimeout
	}
	recallCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// The worker owns all mutable attribution until it sends done.
	// On timeout only the immutable identity and returned partials are safe.
	store := s.RuntimeStore
	if capped, ok := store.(*cappedMemoryStore); ok {
		store = capped.RuntimeStore
	}
	semantic, _ := store.(*semanticMemory)
	var engine *localEmbedding
	if semantic != nil {
		engine = semantic.engine
	}
	o, recallCtx := beginRetrieval(recallCtx, "recall", engine)
	var initial retrievalObservation
	if o != nil {
		initial = *o
	}
	progress := &recallProgress{phase: "queue", scanScope: -1}
	cancelled := func() ([]memory.SearchResult, error) {
		// Count can be blocked on the same vault lock as the stalled search.
		// Only read values published by this worker, never the store itself.
		obs, partial := progress.snapshot()
		obs.CallID = initial.call
		obs.TimedOut = errors.Is(recallCtx.Err(), context.DeadlineExceeded)
		if o != nil {
			snapshot := initial
			snapshot.reason = "incomplete"
			for _, hit := range partial {
				snapshot.add(hit.Entry.ID, routeSource)
				snapshot.add(hit.Entry.ID, selectedSource)
			}
			snapshot.finish(recallCtx.Err())
		}
		s.observe(obs)
		if err := ctx.Err(); err != nil {
			return partial, err
		}
		return partial, &RecallTimeoutError{Limit: timeout, Phase: obs.TimeoutPhase, Partial: partial}
	}

	s.initWorkers.Do(func() { s.workers = make(chan struct{}, maxRecallWorkers) })
	select {
	case s.workers <- struct{}{}:
	case <-recallCtx.Done():
		return cancelled()
	}
	if recallCtx.Err() != nil {
		<-s.workers
		return cancelled()
	}
	progress.setPhase("scan")
	done := make(chan recallOutcome)
	returned := make(chan struct{})
	defer close(returned)
	go func() {
		defer func() { <-s.workers }()
		outcome := s.runRecall(recallCtx, request, timeout, progress)
		outcome.obs.CallID = initial.call
		select {
		case done <- outcome:
		case <-recallCtx.Done():
			// Serialize the late observation after the caller's snapshot.
			<-returned
			outcome.obs.TimedOut = errors.Is(recallCtx.Err(), context.DeadlineExceeded)
			if outcome.obs.TimeoutPhase == "" {
				outcome.obs.TimeoutPhase = progress.phaseName()
			}
			s.observe(outcome.obs)
		}
	}()

	select {
	case outcome := <-done:
		if recallCtx.Err() != nil {
			return cancelled()
		}
		if o != nil {
			for _, hit := range outcome.results {
				if semantic == nil {
					o.memoryHit(hit)
				}
				o.add(hit.Entry.ID, selectedSource)
			}
			o.finish(outcome.err)
		}
		s.observe(outcome.obs)
		return outcome.results, outcome.err
	case <-recallCtx.Done():
		return cancelled()
	}
}

// recallProgress is what the caller can see while runRecall is still inside
// a phase that does not stop for cancellation.
type recallProgress struct {
	mu           sync.Mutex
	phase        string
	opened       []memory.SearchResult
	readCount    int
	scanScope    int
	scanElapsed  time.Duration
	graphElapsed time.Duration
	graphEdges   int
	readElapsed  time.Duration
}

func (p *recallProgress) setPhase(phase string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.phase = phase
	p.mu.Unlock()
}

func (p *recallProgress) phaseName() string {
	if p == nil {
		return "scan"
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.phase == "" {
		return "scan"
	}
	return p.phase
}

func (p *recallProgress) setScan(d time.Duration) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.scanElapsed = d
	p.mu.Unlock()
}

func (p *recallProgress) setGraph(d time.Duration, hits int) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.graphElapsed = d
	p.graphEdges = hits
	p.mu.Unlock()
}

func (p *recallProgress) setRead(d time.Duration) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.readElapsed = d
	p.mu.Unlock()
}

func (p *recallProgress) setReadCount(n int) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.readCount = n
	p.mu.Unlock()
}

func (p *recallProgress) add(result memory.SearchResult) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.opened = append(p.opened, result)
	p.mu.Unlock()
}

func (p *recallProgress) snapshot() (recallObservation, []memory.SearchResult) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return recallObservation{
		TimeoutPhase: p.phase, ScanScope: p.scanScope, Scan: p.scanElapsed,
		Graph: p.graphElapsed, GraphHits: p.graphEdges,
		Read: p.readElapsed, ReadCount: p.readCount,
		Hits: len(p.opened), Partial: len(p.opened) > 0,
	}, append([]memory.SearchResult(nil), p.opened...)
}

// runRecall is the phase sequence. It may outlive the caller when the inner
// search ignores cancellation. It always records what it measured.
func (s *recallTimeoutStore) runRecall(ctx context.Context, request memory.RecallRequest, timeout time.Duration, progress *recallProgress) recallOutcome {
	obs := recallObservation{ScanScope: -1}
	if err := ctx.Err(); err != nil {
		return recallOutcome{obs: obs, err: err}
	}
	obs.ScanScope = storeCount(s.RuntimeStore)
	progress.mu.Lock()
	progress.scanScope = obs.ScanScope
	progress.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return recallOutcome{obs: obs, err: err}
	}
	started := time.Now()
	// One search. ScanScope is the vault size it walked. When the caller asked
	// for graph expansion, that work is inside this same call: GraphHits is
	// the edges in the result, and a deadline during it is reported as graph.
	graphOn := request.Options.IncludeGraph && request.Options.GraphDepth > 0
	if graphOn && progress != nil {
		progress.setPhase("graph")
	}
	// The backend may continue walking entries after the caller has left.
	// Stop invoking the caller's visibility predicate and discard any decision
	// that arrived too late, before it can contribute a hit or access count.
	if allowed := request.Options.EntryFilter; allowed != nil {
		request.Options.EntryFilter = func(e memory.Entry) bool {
			return ctx.Err() == nil && allowed(e) && ctx.Err() == nil
		}
	}
	results, err := s.RuntimeStore.Recall(ctx, request)
	elapsed := time.Since(started)
	obs.GraphHits = countRecallGraphEdges(results)
	if graphOn {
		obs.Graph = elapsed
		if progress != nil {
			progress.setGraph(elapsed, obs.GraphHits)
		}
	}
	obs.Scan = elapsed
	if progress != nil {
		progress.setScan(elapsed)
	}

	if err == nil && len(results) > 0 {
		obs.ReadCount = countUnfilledRecallHits(results)
		if obs.ReadCount > 0 {
			if progress != nil {
				progress.setReadCount(obs.ReadCount)
				progress.setPhase("read")
			}
			readStarted := time.Now()
			filled, readErr := fillRecallEntries(ctx, s.RuntimeStore, results, progress)
			obs.Read = time.Since(readStarted)
			if progress != nil {
				progress.setRead(obs.Read)
			}
			if readErr != nil && ctx.Err() != nil {
				obs.Partial = len(filled) > 0
				obs.Hits = len(filled)
				obs.TimedOut = true
				obs.TimeoutPhase = "read"
				if len(filled) == 0 {
					return recallOutcome{err: &RecallTimeoutError{Limit: timeout, Phase: "read"}, obs: obs}
				}
				return recallOutcome{results: filled, err: &RecallTimeoutError{Limit: timeout, Phase: "read", Partial: filled}, obs: obs}
			}
			if readErr != nil {
				return recallOutcome{results: results, err: readErr, obs: obs}
			}
			results = filled
		}
	}

	obs.Hits = len(results)
	if err == nil && ctx.Err() != nil {
		obs.Partial = len(results) > 0
		obs.TimedOut = true
		obs.TimeoutPhase = "scan"
		return recallOutcome{results: results, err: &RecallTimeoutError{Limit: timeout, Phase: "scan", Partial: results}, obs: obs}
	}
	if err != nil && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)) {
		phase := "scan"
		if request.Options.IncludeGraph && request.Options.GraphDepth > 0 && obs.GraphHits == 0 && obs.Scan > 0 {
			phase = "graph"
		}
		if obs.ReadCount > 0 && obs.Read == 0 {
			phase = "read"
		}
		obs.TimedOut = true
		obs.TimeoutPhase = phase
		obs.Partial = len(results) > 0
		return recallOutcome{results: results, err: &RecallTimeoutError{Limit: timeout, Phase: phase, Partial: results}, obs: obs}
	}
	return recallOutcome{results: results, err: err, obs: obs}
}

type recallOutcome struct {
	results []memory.SearchResult
	err     error
	obs     recallObservation
}

func storeCount(store memory.RuntimeStore) int {
	if store == nil {
		return 0
	}
	counter, ok := store.(interface{ Count() int })
	if !ok || counter == nil {
		return 0
	}
	return counter.Count()
}

func (s *recallTimeoutStore) observe(obs recallObservation) {
	if s == nil || s.observer == nil {
		return
	}
	s.observer.observeRecall(obs)
}

func countRecallGraphEdges(results []memory.SearchResult) int {
	total := 0
	for _, result := range results {
		total += len(result.Paths)
		if len(result.Paths) == 0 && result.GraphScore > 0 {
			total++
		}
	}
	return total
}

func countUnfilledRecallHits(results []memory.SearchResult) int {
	missing := 0
	for _, result := range results {
		if result.Entry.ID != "" && result.Entry.Content == "" && result.Entry.Path == "" {
			missing++
		}
	}
	return missing
}

func fillRecallEntries(ctx context.Context, store memory.RuntimeStore, results []memory.SearchResult, progress *recallProgress) ([]memory.SearchResult, error) {
	if store == nil {
		return results, nil
	}
	getter, ok := store.(interface {
		Get(string) (*memory.Entry, error)
	})
	if !ok {
		return results, nil
	}
	filled := make([]memory.SearchResult, 0, len(results))
	for _, result := range results {
		if err := ctx.Err(); err != nil {
			return filled, err
		}
		if result.Entry.ID == "" || result.Entry.Content != "" || result.Entry.Path != "" {
			filled = append(filled, result)
			progress.add(result)
			continue
		}
		// The caller already waits on ctx. Keep the worker slot until Get
		// returns, and never publish a note that arrived after cancellation.
		entry, err := getter.Get(result.Entry.ID)
		if ctx.Err() != nil {
			return filled, ctx.Err()
		}
		if err != nil {
			return filled, err
		}
		if entry != nil {
			result.Entry = *entry
		}
		filled = append(filled, result)
		progress.add(result)
	}
	return filled, nil
}

// blockingRecallStore stalls Recall until release is closed or ctx ends.
// phase selects where it stalls: "scan", "graph", or "read".
type blockingRecallStore struct {
	memory.RuntimeStore
	phase   string
	release chan struct{}
	started chan struct{}
	once    sync.Once
	hits    []memory.SearchResult
}

func (s *blockingRecallStore) Recall(ctx context.Context, request memory.RecallRequest) ([]memory.SearchResult, error) {
	if s.phase == "read" {
		s.markStarted()
		return s.hits, nil
	}
	if s.phase == "graph" && !(request.Options.IncludeGraph && request.Options.GraphDepth > 0) {
		return s.RuntimeStore.Recall(ctx, request)
	}
	s.markStarted()
	select {
	case <-s.release:
		if len(s.hits) > 0 {
			return s.hits, nil
		}
		return s.RuntimeStore.Recall(ctx, request)
	case <-ctx.Done():
		// Honor cancellation. The production vault search does not; tests
		// that need that shape use hangRecallStore.
		return nil, ctx.Err()
	}
}

func (s *blockingRecallStore) Get(id string) (*memory.Entry, error) {
	if s.phase == "read" {
		s.markStarted()
		select {
		case <-s.release:
		case <-time.After(time.Hour):
			return nil, errors.New("memory note read timed out")
		}
	}
	if s.RuntimeStore == nil {
		return &memory.Entry{ID: id, Content: "filled"}, nil
	}
	return s.RuntimeStore.Get(id)
}

func (s *blockingRecallStore) markStarted() {
	s.once.Do(func() {
		if s.started != nil {
			close(s.started)
		}
	})
}

// hangRecallStore ignores ctx until release closes, matching the vault search
// that holds its lock through the whole scan.
type hangRecallStore struct {
	memory.RuntimeStore
	release chan struct{}
	started chan struct{}
	once    sync.Once
	hits    []memory.SearchResult
}

func (s *hangRecallStore) Count() int {
	if s == nil || s.RuntimeStore == nil {
		return 0
	}
	return s.RuntimeStore.Count()
}

func (s *blockingRecallStore) Count() int {
	if s == nil || s.RuntimeStore == nil {
		return 0
	}
	return s.RuntimeStore.Count()
}

func (s *hangRecallStore) Recall(ctx context.Context, request memory.RecallRequest) ([]memory.SearchResult, error) {
	s.once.Do(func() {
		if s.started != nil {
			close(s.started)
		}
	})
	<-s.release
	if ctx.Err() != nil {
		return s.hits, ctx.Err()
	}
	return s.hits, nil
}
