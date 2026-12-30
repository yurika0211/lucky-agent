package agent

import (
	"context"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yurika0211/luckyagent-runtime/logger"
	"github.com/yurika0211/luckyagent-runtime/metrics"
	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/session"
	"github.com/yurika0211/luckyagent-runtime/telemetry"
	"go.opentelemetry.io/otel/trace"
)

// executionMetrics holds counts that runtime Metrics has no labels for.
// Restart clears it. Labels are route, result, and token type only.
type executionMetrics struct {
	commits    usageCommits
	mu         sync.Mutex
	loopStops  map[string]*atomic.Int64
	saves      map[string]*atomic.Int64
	cron       map[string]*atomic.Int64
	autonomy   map[string]*atomic.Int64
	total      atomic.Int64
	prompt     atomic.Int64
	completion atomic.Int64
	ttft       *latencyHistogram
	// Request-profile classifier: calls by result (model or fallback_*),
	// estimated or reported tokens, and wall clock per model call.
	intentRoutes  map[string]*atomic.Int64
	intentTokens  atomic.Int64
	intentLatency *latencyHistogram
	// Context-build lookups: memory route and RAG search wall clock, the
	// prefetch outcome per turn, and the lookup time the classifier hid.
	contextRecall   *latencyHistogram
	contextRAG      *latencyHistogram
	prefetchResults map[string]*atomic.Int64
	prefetchSaved   *latencyHistogram
}

// contextLookupBuckets start lower than defaultLatencyBuckets because a
// local memory route or RAG search often finishes in a few milliseconds.
var contextLookupBuckets = []time.Duration{
	5 * time.Millisecond,
	10 * time.Millisecond,
	25 * time.Millisecond,
	50 * time.Millisecond,
	100 * time.Millisecond,
	250 * time.Millisecond,
	500 * time.Millisecond,
	time.Second,
	2 * time.Second,
	5 * time.Second,
}

// Context lookup kinds for recordContextLookup.
const (
	contextLookupMemory = "memory"
	contextLookupRAG    = "rag"
)

func newExecutionMetrics() *executionMetrics {
	return &executionMetrics{
		loopStops: map[string]*atomic.Int64{},
		saves:     map[string]*atomic.Int64{},
		cron:      map[string]*atomic.Int64{},
		autonomy:  map[string]*atomic.Int64{},
		ttft:      newLatencyHistogram(defaultLatencyBuckets),

		intentRoutes:  map[string]*atomic.Int64{},
		intentLatency: newLatencyHistogram(defaultLatencyBuckets),

		contextRecall:   newLatencyHistogram(contextLookupBuckets),
		contextRAG:      newLatencyHistogram(contextLookupBuckets),
		prefetchResults: map[string]*atomic.Int64{},
		prefetchSaved:   newLatencyHistogram(contextLookupBuckets),
	}
}

const defaultUsageLedgerMaxBytes int64 = 8 * 1024 * 1024

func (a *Agent) executionMetrics() *executionMetrics {
	if a == nil {
		return nil
	}
	// Every call goes through Once: an unsynchronized nil check races with
	// the first write when two goroutines of one turn record metrics, such
	// as the context prefetch and the classifier.
	a.executionMetricsOnce.Do(func() {
		if a.executionMetricsStore == nil {
			a.executionMetricsStore = newExecutionMetrics()
		}
		if a.usageLedger == nil {
			a.usageLedger = a.openUsageLedger()
		}
	})
	return a.executionMetricsStore
}

func (a *Agent) openUsageLedger() *metrics.UsageLedger {
	if a == nil || a.cfg == nil {
		return nil
	}
	home := strings.TrimSpace(a.cfg.HomeDir())
	if home == "" {
		return nil
	}
	path := filepath.Join(home, "metrics", "usage.jsonl")
	ledger, err := metrics.OpenUsageLedger(path, defaultUsageLedgerMaxBytes)
	if err != nil {
		logger.Warn("open usage ledger failed", "path", path, "error", err)
		return nil
	}
	return ledger
}

func (a *Agent) ensureUsageLedger() *metrics.UsageLedger {
	if a == nil {
		return nil
	}
	a.executionMetrics()
	return a.usageLedger
}

func (m *executionMetrics) add(bucket map[string]*atomic.Int64, key string) {
	if m == nil {
		return
	}
	key = strings.TrimSpace(key)
	if key == "" {
		key = "unknown"
	}
	m.mu.Lock()
	counter := bucket[key]
	if counter == nil {
		counter = &atomic.Int64{}
		bucket[key] = counter
	}
	m.mu.Unlock()
	counter.Add(1)
}

func (a *Agent) recordLoopStop(reason string) {
	if a == nil {
		return
	}
	a.executionMetrics().add(a.executionMetrics().loopStops, reason)
}

func (a *Agent) recordSessionSave(err error) {
	if a == nil {
		return
	}
	result := "ok"
	if err != nil {
		result = "error"
	}
	a.executionMetrics().add(a.executionMetrics().saves, result)
}

func (a *Agent) saveSession(sess *session.Session) error {
	if sess == nil {
		return nil
	}
	err := sess.Save()
	a.recordSessionSave(err)
	return err
}

func saveRuntimeSession(runtime any, sess *session.Session) error {
	if saver, ok := runtime.(interface {
		saveSession(*session.Session) error
	}); ok {
		return saver.saveSession(sess)
	}
	if sess == nil {
		return nil
	}
	return sess.Save()
}

func recordRuntimeLoopStop(runtime any, reason string) {
	if owner, ok := runtime.(interface{ recordLoopStop(string) }); ok {
		owner.recordLoopStop(reason)
	}
}

func recordRuntimeUsage(runtime any, sessionID string, result *LoopResult, completed bool) {
	if !completed || result == nil {
		return
	}
	if owner, ok := runtime.(interface {
		recordTurnUsage(string, string, *provider.TokenUsage, int64, bool)
	}); ok {
		owner.recordTurnUsage(sessionID, result.UsageKey, result.Usage, result.LastTTFT, result.UsageIncomplete)
	}
}

func (a *Agent) recordSessionOpen() {
	if a == nil || a.metrics == nil {
		return
	}
	a.metrics.RecordSessionOpen()
}

func (a *Agent) recordProviderChat(ctx context.Context, name string, started time.Time, err error) {
	if a == nil {
		return
	}
	if a.metrics != nil {
		a.metrics.RecordProviderCall(name, time.Since(started), err != nil)
	}
}

// observeProviderStream counts one provider call when the stream ends or fails
// to open. The span stays open until the first terminal read.
func (a *Agent) observeProviderStream(ch <-chan provider.StreamChunk, span trace.Span, name string, started time.Time) <-chan provider.StreamChunk {
	out := make(chan provider.StreamChunk)
	go func() {
		defer close(out)
		defer span.End()
		var streamErr error
		for chunk := range ch {
			if chunk.Err != nil && streamErr == nil {
				streamErr = chunk.Err
			}
			out <- chunk
			if chunk.Done || chunk.Err != nil {
				// Drain so the provider goroutine can exit, but count once.
				for rest := range ch {
					out <- rest
				}
				break
			}
		}
		a.recordProviderChat(context.Background(), name, started, streamErr)
	}()
	return out
}

func (a *Agent) startProviderSpan(ctx context.Context, name string) (context.Context, trace.Span) {
	if ctx == nil {
		ctx = context.Background()
	}
	return telemetry.StartSpan(ctx, "provider.chat")
}

func (a *Agent) recordUsageAndTTFT(sessionID string, usage *provider.TokenUsage, ttftMS int64) {
	a.recordTurnUsage(sessionID, "", usage, ttftMS, false)
}

func (a *Agent) recordTurnUsage(sessionID, key string, usage *provider.TokenUsage, ttftMS int64, partial bool) {
	if a == nil {
		return
	}
	m := a.executionMetrics()
	id := key
	if key != "" {
		c := &m.commits
		c.Lock()
		defer c.Unlock()
		if c.keys == nil {
			var home string
			if a.cfg != nil && a.usageLedger != nil {
				home = a.cfg.HomeDir()
			}
			c.load(home)
		}
		if _, ok := c.keys[key]; ok {
			return
		}
		if partial || usage == nil {
			id += "-partial"
		}
	}
	// A finished provider round is a measurement even when the provider reports
	// no token counts. Cache warmth depends on when the last response completed,
	// not on whether usage was reported, and grok's native stream omits usage.
	// The session id is passed in rather than read from a shared field, so two
	// sessions cannot overwrite each other's measurement.
	a.recordMeasuredPromptUsage(sessionID, usage)
	if usage != nil {
		total := usage.TotalTokens
		if total == 0 {
			total = usage.InputTokens + usage.OutputTokens
		}
		if total > 0 {
			m.total.Add(int64(total))
		}
		if usage.InputTokens > 0 {
			m.prompt.Add(int64(usage.InputTokens))
		}
		if usage.OutputTokens > 0 {
			m.completion.Add(int64(usage.OutputTokens))
		}
	}
	if ttftMS > 0 {
		m.ttft.observe(time.Duration(ttftMS) * time.Millisecond)
	}
	if a.recordUsageLedger(sessionID, id, usage, ttftMS) {
		m.commits.remember(key)
	}
}

func (a *Agent) recordUsageLedger(sessionID, id string, usage *provider.TokenUsage, ttftMS int64) bool {
	ledger := a.ensureUsageLedger()
	if ledger == nil {
		return true
	}
	rec := metrics.UsageRecord{
		ID:        id,
		Timestamp: time.Now().UTC(),
		SessionID: strings.TrimSpace(sessionID),
		Provider:  a.usageProviderName(),
		Model:     a.usageModelName(usage),
	}
	if ttftMS > 0 {
		rec.TTFTMS = ttftMS
	}
	if usage != nil {
		if usage.InputTokens > 0 {
			rec.PromptTokens = int64(usage.InputTokens)
		}
		if usage.OutputTokens > 0 {
			rec.CompletionTokens = int64(usage.OutputTokens)
		}
		if usage.CachedInputTokens > 0 {
			rec.CachedTokens = int64(usage.CachedInputTokens)
		}
		if usage.TotalTokens > 0 {
			rec.TotalTokens = int64(usage.TotalTokens)
		}
	}
	if err := ledger.Append(rec); err != nil {
		logger.Debug("append usage ledger failed", "error", err)
		return false
	}
	return true
}

func (a *Agent) usageProviderName() string {
	if a == nil {
		return ""
	}
	a.providerMu.RLock()
	p := a.provider
	a.providerMu.RUnlock()
	if p != nil {
		if name := strings.TrimSpace(p.Name()); name != "" {
			return name
		}
	}
	if a.cfg != nil {
		return strings.TrimSpace(a.cfg.Get().Provider)
	}
	return ""
}

func (a *Agent) usageModelName(usage *provider.TokenUsage) string {
	if usage != nil {
		if model := strings.TrimSpace(usage.Model); model != "" {
			return model
		}
	}
	if a == nil {
		return ""
	}
	a.providerMu.RLock()
	model := strings.TrimSpace(a.activeModel)
	a.providerMu.RUnlock()
	if model != "" {
		return model
	}
	if a.cfg != nil {
		return strings.TrimSpace(a.cfg.Get().Model)
	}
	return ""
}

// UsageInsights aggregates recorded usage telemetry across the requested window.
// When no durable ledger is configured, it falls back to an empty or in-memory summary.
func (a *Agent) UsageInsights(q metrics.UsageInsightsQuery) metrics.UsageInsightsReport {
	if ledger := a.ensureUsageLedger(); ledger != nil {
		return ledger.QueryInsights(q)
	}
	windowLabel := strings.ToLower(strings.TrimSpace(q.Window))
	if err := metrics.ValidateUsageWindow(windowLabel); err != nil || windowLabel == "" {
		if q.Since != nil {
			windowLabel = "custom"
		} else {
			windowLabel = "all"
		}
	} else if windowLabel == "quarter" {
		windowLabel = "qtr"
	}
	totals := metrics.UsageBucket{Key: "total"}
	if a != nil && strings.TrimSpace(q.SessionID) == "" {
		if m := a.executionMetrics(); m != nil {
			totals.PromptTokens = m.prompt.Load()
			totals.CompletionTokens = m.completion.Load()
			totals.TotalTokens = m.total.Load()
		}
	}
	return metrics.UsageInsightsReport{
		Window:      windowLabel,
		GeneratedAt: time.Now().UTC(),
		Totals:      totals,
		ByModel:     []metrics.UsageBucket{},
		ByProvider:  []metrics.UsageBucket{},
		Timeline:    []metrics.UsageBucket{},
		BySession:   []metrics.UsageBucket{},
	}
}

// intentFallbackWarnStreak is how many consecutive keyword fallbacks a turn
// stream tolerates before warning. Two in a row is noise; three means the
// classifier is not answering, and every one of those turns silently lost the
// model's judgment.
const intentFallbackWarnStreak = 3

// recordIntentRoute counts one request-profile model call. result is
// "model", "model_no_confidence", "cache_hit", or a fallback_* reason.
func (a *Agent) recordIntentRoute(result string, elapsed time.Duration, tokens int) {
	if a == nil {
		return
	}
	m := a.executionMetrics()
	m.add(m.intentRoutes, result)
	if tokens > 0 {
		m.intentTokens.Add(int64(tokens))
	}
	m.intentLatency.observe(elapsed)
	a.trackIntentFallback(result)
}

// trackIntentFallback turns a run of fallbacks into one warning instead of a
// log line per turn, and keeps the rate visible through lh_intent_route_total:
// rate(lh_intent_route_total{result=~"fallback_.*"}) over rate of all results.
func (a *Agent) trackIntentFallback(result string) {
	if !strings.HasPrefix(result, intentFallbackResultPrefix) {
		a.intentFallbackStreak.Store(0)
		return
	}
	streak := a.intentFallbackStreak.Add(1)
	if streak == intentFallbackWarnStreak || streak%intentFallbackWarnStreak == 0 {
		logger.Warn("request-profile classifier keeps falling back to keywords",
			"result", result,
			"consecutive", streak,
			"timeout_ms", intentRouterTimeout.Milliseconds())
	}
}

// recordContextLookup times one memory route or RAG search made for a
// context build, whether it ran in the prefetch or in BuildInput.
func (a *Agent) recordContextLookup(kind string, elapsed time.Duration) {
	if a == nil {
		return
	}
	m := a.executionMetrics()
	switch kind {
	case contextLookupMemory:
		m.contextRecall.observe(elapsed)
	case contextLookupRAG:
		m.contextRAG.observe(elapsed)
	}
}

// recordContextPrefetch counts one prefetch outcome. saved is observed only
// for "used": the lookup time that ran while the classifier was waiting.
func (a *Agent) recordContextPrefetch(result string, saved time.Duration) {
	if a == nil {
		return
	}
	m := a.executionMetrics()
	m.add(m.prefetchResults, result)
	if result == contextPrefetchUsed {
		m.prefetchSaved.observe(saved)
	}
}

func (a *Agent) recordCronResult(result string) {
	if a == nil {
		return
	}
	a.executionMetrics().add(a.executionMetrics().cron, result)
}

func (a *Agent) recordAutonomyResult(result string) {
	if a == nil {
		return
	}
	a.executionMetrics().add(a.executionMetrics().autonomy, result)
}

func loopStopReason(err error, state string) string {
	if err == nil {
		return "complete"
	}
	text := strings.ToLower(err.Error())
	switch {
	case strings.Contains(text, "max iterations"):
		return "max_iterations"
	case strings.Contains(text, "memory gate"):
		return "memory_gate"
	case strings.Contains(text, "context deadline") || strings.Contains(text, "timeout") || strings.Contains(text, "timed out"):
		return "timeout"
	case strings.Contains(text, "context canceled") || strings.Contains(text, "context cancelled"):
		return "canceled"
	default:
		if strings.EqualFold(state, "done") && strings.Contains(text, "incomplete") {
			return "error"
		}
		return "error"
	}
}

func streamRecordsChatAtEntry(source string) bool {
	switch strings.ToLower(strings.TrimSpace(source)) {
	case "http", "http-sse", "http_sse", "https":
		return true
	default:
		return false
	}
}

func (m *executionMetrics) exportPrometheus() string {
	if m == nil {
		return ""
	}
	var b strings.Builder
	writeLabeled := func(help, typ, metric string, bucket map[string]*atomic.Int64, label string) {
		m.mu.Lock()
		keys := make([]string, 0, len(bucket))
		copied := make(map[string]int64, len(bucket))
		for key, counter := range bucket {
			keys = append(keys, key)
			copied[key] = counter.Load()
		}
		m.mu.Unlock()
		if len(keys) == 0 {
			return
		}
		sort.Strings(keys)
		b.WriteString("# HELP " + help + "\n")
		b.WriteString("# TYPE " + metric + " " + typ + "\n")
		for _, key := range keys {
			b.WriteString(metric + `{` + label + `="` + promLabel(key) + `"} ` + formatMetricInt(copied[key]) + "\n")
		}
	}
	writeLabeled("lh_loop_stop_total Loop stops by reason.", "counter", "lh_loop_stop_total", m.loopStops, "reason")
	writeLabeled("lh_session_save_total Session saves by result.", "counter", "lh_session_save_total", m.saves, "result")
	writeLabeled("lh_cron_jobs_total Cron runs by result.", "counter", "lh_cron_jobs_total", m.cron, "result")
	writeLabeled("lh_autonomy_tasks_total Autonomy worker notifications by result.", "counter", "lh_autonomy_tasks_total", m.autonomy, "result")
	if prompt, completion := m.prompt.Load(), m.completion.Load(); prompt > 0 || completion > 0 {
		b.WriteString("# HELP lh_provider_tokens_total Provider tokens by type.\n")
		b.WriteString("# TYPE lh_provider_tokens_total counter\n")
		b.WriteString(`lh_provider_tokens_total{type="prompt"} ` + formatMetricInt(prompt) + "\n")
		b.WriteString(`lh_provider_tokens_total{type="completion"} ` + formatMetricInt(completion) + "\n")
	}
	writeLatencyHistogram(&b, "lh_chat_ttft_seconds", "Time to first token.", m.ttft)
	writeLabeled("lh_intent_route_total Request-profile classifier calls by result.", "counter", "lh_intent_route_total", m.intentRoutes, "result")
	if tokens := m.intentTokens.Load(); tokens > 0 {
		b.WriteString("# HELP lh_intent_route_tokens_total Request-profile classifier tokens.\n")
		b.WriteString("# TYPE lh_intent_route_tokens_total counter\n")
		b.WriteString("lh_intent_route_tokens_total ")
		b.WriteString(formatMetricInt(tokens))
		b.WriteByte('\n')
	}
	writeLatencyHistogram(&b, "lh_intent_route_seconds", "Request-profile classifier latency.", m.intentLatency)
	writeLatencyHistogram(&b, "lh_context_memory_recall_seconds", "Memory route latency during context build.", m.contextRecall)
	writeLatencyHistogram(&b, "lh_context_rag_search_seconds", "RAG search latency during context build.", m.contextRAG)
	writeLabeled("lh_context_prefetch_total Context lookup prefetch outcomes.", "counter", "lh_context_prefetch_total", m.prefetchResults, "result")
	writeLatencyHistogram(&b, "lh_context_prefetch_saved_seconds", "Context lookup time that overlapped the request-profile classifier.", m.prefetchSaved)
	return b.String()
}

// writeLatencyHistogram writes h in Prometheus text format. P50/P95 come
// from histogram_quantile over the buckets. An empty histogram writes nothing.
func writeLatencyHistogram(b *strings.Builder, metric, help string, h *latencyHistogram) {
	if h == nil || h.total.Load() == 0 {
		return
	}
	b.WriteString("# HELP " + metric + " " + help + "\n")
	b.WriteString("# TYPE " + metric + " histogram\n")
	var count int64
	for i := range h.buckets {
		le := "+Inf"
		if bound := h.buckets[i].upperBound; bound > 0 {
			le = strconv.FormatFloat(bound.Seconds(), 'f', -1, 64)
		} else {
			count = h.buckets[i].count.Load()
		}
		b.WriteString(metric + `_bucket{le="` + le + `"} ` + formatMetricInt(h.buckets[i].count.Load()) + "\n")
	}
	sum := time.Duration(h.sum.Load()).Seconds()
	b.WriteString(metric + "_sum " + strconv.FormatFloat(sum, 'f', 6, 64) + "\n")
	b.WriteString(metric + "_count " + formatMetricInt(count) + "\n")
}
