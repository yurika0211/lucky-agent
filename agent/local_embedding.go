package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The host owns one immutable model configuration. Only derived vectors
// survive a batch. There is no persisted copy of a vault or capability list.
type localEmbeddingConfig struct {
	endpoint, model, revision             string
	dimensions                            int
	timeout, wait, compoundWait, cooldown time.Duration
}

func (a *Agent) localVectors() *localEmbedding {
	if a == nil || a.resources == nil {
		return nil
	}
	return a.resources.localEmbedding
}

func embeddingFromEnv() *localEmbedding {
	enabled, _ := strconv.ParseBool(os.Getenv("LH_LOCAL_EMBEDDING"))
	if !enabled {
		return nil
	}
	env := func(k, def string) string {
		if s := strings.TrimSpace(os.Getenv(k)); s != "" {
			return s
		}
		return def
	}
	millis := func(k string, def, maximum int) time.Duration {
		return time.Duration(min(positiveSetting(k, def), maximum)) * time.Millisecond
	}
	e := newLocalEmbedding(localEmbeddingConfig{
		endpoint:     env("LH_EMBEDDING_URL", "http://127.0.0.1:8088/v1/embeddings"),
		model:        env("LH_EMBEDDING_MODEL", "qwen3-embedding-0.6b"),
		revision:     os.Getenv("LH_EMBEDDING_REVISION"),
		dimensions:   positiveSetting("LH_EMBEDDING_DIMS", 1024),
		timeout:      millis("LH_EMBEDDING_TIMEOUT_MS", 12000, 30000),
		wait:         millis("LH_EMBEDDING_WAIT_MS", 220, 500),
		compoundWait: millis("LH_EMBEDDING_WAIT_MS", 450, 500),
		cooldown:     millis("LH_EMBEDDING_COOLDOWN_MS", 30000, 300000),
	})
	if enabled, _ := strconv.ParseBool(os.Getenv("LH_MULTI_INTENT_RETRIEVAL")); enabled && e != nil {
		e.planner = &retrievalPlanner{}
	}
	return e
}

type embeddingKey [32]byte
type embeddingDoc struct{ id, text string }
type embeddingJob struct {
	owner   embeddingOwner
	failure string // published by closing done
	key     embeddingKey
	text    string
	lane    string
	done    chan struct{}
}

const (
	capLane          = "capabilities-v1"
	credentialLane   = "credential-recipes-v1"
	noteLane         = "aestus-notes-v1"
	resourceLane     = "aestus-descriptions-v1"
	queryLane        = "query-v1"
	maxEmbeddingDocs = 4096
)

type vectorCache struct {
	values map[embeddingKey][]float32
	order  []embeddingKey
	next   int
}

func (c *vectorCache) put(k embeddingKey, v []float32, capacity int) {
	if len(c.order) < capacity {
		c.order = append(c.order, k)
	} else {
		delete(c.values, c.order[c.next])
		c.order[c.next] = k
		c.next = (c.next + 1) % capacity
	}
	c.values[k] = v
}

type localEmbedding struct {
	planner       *retrievalPlanner
	slow          *embeddingJob // suppress repeated foreground waits during a cold wake
	config        localEmbeddingConfig
	client        *http.Client
	ctx           context.Context
	cancel        context.CancelFunc
	mu            sync.Mutex
	caches        map[string]*vectorCache
	pending       map[embeddingKey]*embeddingJob
	queries, docs []*embeddingJob
	running       bool
	retryAt       time.Time
	wg            sync.WaitGroup
}

func newLocalEmbedding(c localEmbeddingConfig) *localEmbedding {
	u, err := url.Parse(c.endpoint)
	if err != nil || u.Scheme != "http" || !net.ParseIP(u.Hostname()).IsLoopback() || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil
	}
	if c.model == "" || c.dimensions < 1 || c.dimensions > 4096 || c.timeout <= 0 {
		return nil
	}
	// Deliberately bypass environment proxies, redirects and remote RAG defaults.
	client := &http.Client{
		Transport:     &http.Transport{MaxConnsPerHost: 1, IdleConnTimeout: 30 * time.Second},
		Timeout:       c.timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	ctx, cancel := context.WithCancel(context.Background())
	e := &localEmbedding{config: c, client: client, ctx: ctx, cancel: cancel, pending: map[embeddingKey]*embeddingJob{}, caches: map[string]*vectorCache{}}
	for _, lane := range []string{capLane, credentialLane, noteLane, resourceLane, queryLane} {
		e.caches[lane] = &vectorCache{values: map[embeddingKey][]float32{}}
	}
	return e
}

func (e *localEmbedding) close() error {
	e.mu.Lock()
	e.cancel()
	e.mu.Unlock()
	e.wg.Wait()
	e.mu.Lock()
	for _, job := range e.pending {
		close(job.done)
	}
	clear(e.pending)
	clear(e.caches)
	e.docs = nil
	e.queries = nil
	e.mu.Unlock()
	e.client.CloseIdleConnections()
	return nil
}

func (e *localEmbedding) key(lane string, d embeddingDoc) embeddingKey {
	c := e.config
	b, _ := json.Marshal([]string{lane, c.endpoint, c.model, c.revision, strconv.Itoa(c.dimensions), d.id, d.text})
	return sha256.Sum256(b)
}

func embeddingText(s string) string {
	s = strings.TrimSpace(s)
	if len(s) <= 768 {
		return s
	}
	return strings.ToValidUTF8(s[:768], "")
}

// The caller supplies the current authorized snapshot every time. Cached
// keys alone cannot enumerate IDs, revive deleted entries or confer scope.
func (e *localEmbedding) scores(ctx context.Context, lane, q string, docs []embeddingDoc) map[string]float64 {
	sets := e.scoreQueries(ctx, lane, []string{q}, docs)
	if len(sets) == 0 {
		return nil
	}
	return sets[0]
}

// Hash and authorize the document snapshot once. All missing queries enter
// the same queue under one lock and share one foreground wait budget.
func (e *localEmbedding) scoreQueries(ctx context.Context, lane string, queries []string, docs []embeddingDoc) []map[string]float64 {
	o := observedRetrieval(ctx)
	if o != nil {
		started := time.Now()
		defer func() { o.embedding = time.Since(started) }()
		o.queries = len(queries)
	}
	if e == nil || ctx.Err() != nil || len(docs) == 0 || len(docs) > maxEmbeddingDocs || len(queries) == 0 || len(queries) > maxIntentQueries || strings.TrimSpace(queries[0]) == "" {
		switch {
		case ctx.Err() != nil:
			o.skip("cancelled")
		case len(docs) == 0:
			o.skip("empty_index")
		case len(docs) > maxEmbeddingDocs:
			o.skip("index_limit")
		default:
			o.skip("invalid_input")
		}
		return nil
	}
	keys := make([]embeddingKey, len(docs))
	for i, d := range docs {
		d.text = embeddingText(d.text)
		keys[i] = e.key(lane, d)
	}
	qkeys := make([]embeddingKey, len(queries))
	for i, q := range queries {
		qkeys[i] = e.key(queryLane, embeddingDoc{text: embeddingText(q)})
	}
	e.mu.Lock()
	if e.ctx.Err() != nil || time.Now().Before(e.retryAt) {
		o.skip("circuit_open")
		if e.ctx.Err() != nil {
			o.skip("closed")
		}
		e.mu.Unlock()
		return nil
	}
	// Queue only changed documents. Do not rank a partially built snapshot.
	ready := true
	if o != nil {
		o.attempted = true
		o.state = "warm"
		o.cachedDocs = len(keys)
	}
	for i, k := range keys {
		if e.caches[lane].values[k] == nil {
			ready = false
			if o != nil {
				o.cachedDocs--
				o.missingDocs++
				o.state = "cold"
				o.reason = "index_pending"
			}
			if len(e.docs) < 2*maxEmbeddingDocs && e.pending[k] == nil {
				j := &embeddingJob{owner: o.owner(), key: k, lane: lane, text: embeddingText(docs[i].text), done: make(chan struct{})}
				e.pending[k] = j
				e.docs = append(e.docs, j)
				if o != nil {
					o.queuedDocs++
				}
			}
		}
	}
	var pending []*embeddingJob
	for i, k := range qkeys {
		if e.caches[queryLane].values[k] != nil {
			if o != nil {
				o.cachedQueries++
			}
			continue
		}
		job := e.pending[k]
		if job == nil {
			if len(e.queries) >= 32 {
				o.skip("queue_full")
				ready = false
				break
			}
			job = &embeddingJob{owner: o.owner(), key: k, lane: queryLane, text: embeddingText(queries[i]), done: make(chan struct{})}
			e.pending[k] = job
			e.queries = append(e.queries, job)
			if o != nil {
				o.queuedQueries++
			}
		} else if o != nil {
			o.shared[o.sharedQueries] = job.owner.call
			o.sharedQueries++
		}
		pending = append(pending, job)
	}
	if !e.running && len(e.pending) > 0 {
		e.running = true
		e.wg.Add(1)
		go e.run()
	}
	slow := e.slow != nil && len(pending) > 0
	e.mu.Unlock()
	if !ready || slow {
		if ready {
			o.skip("slow_pending")
		}
		return nil
	}
	if len(pending) > 0 {
		wait := e.config.wait
		if len(queries) > 1 && e.config.compoundWait > 0 {
			wait = e.config.compoundWait
		}
		t := time.NewTimer(wait)
		defer t.Stop()
		for _, job := range pending {
			select {
			case <-ctx.Done():
				o.skip("cancelled")
				return nil
			case <-t.C:
				o.skip("wait_timeout")
				e.mu.Lock()
				if e.pending[job.key] == job {
					e.slow = job
				}
				e.mu.Unlock()
				return nil
			case <-job.done:
				if job.failure != "" {
					o.skip(job.failure)
				}
			}
		}
	}
	e.mu.Lock()
	if e.ctx.Err() != nil {
		o.skip("closed")
		e.mu.Unlock()
		return nil
	}
	vecs := make([][]float32, len(qkeys))
	for i, k := range qkeys {
		vecs[i] = e.caches[queryLane].values[k]
		if vecs[i] == nil {
			if o != nil && o.reason == "not_run" {
				o.reason = "cache_evicted"
			}
			e.mu.Unlock()
			return nil
		}
	}
	if ctx.Err() != nil || time.Now().Before(e.retryAt) {
		if ctx.Err() != nil {
			o.skip("cancelled")
		} else {
			o.skip("circuit_open")
		}
		e.mu.Unlock()
		return nil
	}
	vectors := make([][]float32, len(keys))
	for i, k := range keys {
		vectors[i] = e.caches[lane].values[k]
		if vectors[i] == nil {
			o.skip("cache_evicted")
			e.mu.Unlock()
			return nil
		}
	}
	e.mu.Unlock()
	sets := make([]map[string]float64, len(vecs))
	for n, vec := range vecs {
		if ctx.Err() != nil {
			o.skip("cancelled")
			return nil
		}
		out := make(map[string]float64, len(keys))
		for i, v := range vectors {
			var dot float64
			for j, x := range v {
				dot += float64(x) * float64(vec[j])
			}
			out[docs[i].id] = dot
		}
		sets[n] = out
	}
	if o != nil {
		o.reason = "scored"
		o.scored = len(keys) * len(vecs)
	}
	return sets
}

// A single lazy worker bounds CPU load. Queries jump ahead of bulk indexing.
// A caller can stop waiting without killing another caller's cold wake-up.
func (e *localEmbedding) run() {
	defer e.wg.Done()
	for {
		e.mu.Lock()
		if len(e.pending) == 0 || e.ctx.Err() != nil {
			e.running = false
			e.mu.Unlock()
			return
		}
		queue := &e.docs
		if len(e.queries) > 0 {
			queue = &e.queries
		}
		n := min(embeddingBatchSize, len(*queue))
		batch := (*queue)[:n]
		*queue = (*queue)[n:]
		e.mu.Unlock()
		started := time.Now()
		vectors, err := e.request(batch)
		obs := observeBatch(batch, time.Since(started), err)
		e.mu.Lock()
		if err != nil {
			e.retryAt = time.Now().Add(e.config.cooldown)
			for _, j := range e.pending {
				j.failure = "batch_aborted"
				for _, sent := range batch {
					if sent == j {
						j.failure = obs.result
						break
					}
				}
				close(j.done)
			}
			clear(e.pending)
			e.slow = nil
			e.queries = nil
			e.docs = nil
			e.running = false
			if errors.Is(err, errEmbeddingShape) {
				for _, c := range e.caches {
					*c = vectorCache{values: map[embeddingKey][]float32{}}
				}
			}
			e.mu.Unlock()
			obs.emit()
			return
		}
		for i, j := range batch {
			capacity := maxEmbeddingDocs
			if j.lane == queryLane {
				capacity = 128
			}
			e.caches[j.lane].put(j.key, vectors[i], capacity)
			if j == e.slow {
				e.slow = nil
			}
			delete(e.pending, j.key)
			close(j.done)
			batch[i] = nil
		}
		e.mu.Unlock()
		obs.emit()
	}
}

var errEmbeddingHTTP = errors.New("local embedding unavailable")
var errEmbeddingShape = errors.New("incompatible local embedding response")

func (e *localEmbedding) request(batch []*embeddingJob) ([][]float32, error) {
	inputs := make([]string, len(batch))
	for i, j := range batch {
		inputs[i] = j.text
	}
	body, _ := json.Marshal(map[string]any{"model": e.config.model, "input": inputs})
	req, err := http.NewRequestWithContext(e.ctx, http.MethodPost, e.config.endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := e.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, errEmbeddingHTTP
	}
	var wire struct {
		Model string
		Data  []struct {
			Index     *int
			Embedding []float32
		}
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil && embeddingResult(err) == "request_timeout" {
		// Preserve the cache invalidation behavior on a failed body read.
		return nil, errors.Join(errEmbeddingShape, context.DeadlineExceeded)
	}
	if err != nil || json.Unmarshal(raw, &wire) != nil || len(wire.Data) != len(batch) || wire.Model != e.config.model {
		return nil, errEmbeddingShape
	}
	out := make([][]float32, len(batch))
	for _, item := range wire.Data {
		idx, v := item.Index, item.Embedding
		if idx == nil || *idx < 0 || *idx >= len(out) || out[*idx] != nil || len(v) != e.config.dimensions {
			return nil, errEmbeddingShape
		}
		var norm float64
		for _, x := range v {
			norm += float64(x) * float64(x)
		}
		if norm <= 0 || math.IsNaN(norm) || math.IsInf(norm, 0) {
			return nil, errEmbeddingShape
		}
		norm = math.Sqrt(norm)
		for i, x := range v {
			v[i] = float32(float64(x) / norm)
		}
		out[*idx] = v
	}
	return out, nil
}
