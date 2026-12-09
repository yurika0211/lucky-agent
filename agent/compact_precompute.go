package agent

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/yurika0211/luckyagent-runtime/config"
	"github.com/yurika0211/luckyagent-runtime/logger"
	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/session"
)

// The published runtime ContextConfig cannot carry these keys. They live in
// config.example.json and are read here with the defaults from #528.
const (
	defaultCompactBackground            = true
	defaultCompactPrecomputeLeadTokens  = 60000
	defaultCompactPrecomputeMaxFailures = 2
	defaultCompactCacheMarginSeconds    = 30
	defaultCompactKeepTokens            = 15000
	defaultCompactChunkFallback         = true
	defaultCompactCacheLifetime         = 5 * time.Minute
	compactEvidenceBlockHeader          = "Source evidence:"
)

type compactSettings struct {
	Background    bool
	LeadTokens    int
	MaxFailures   int
	CacheMargin   time.Duration
	KeepTokens    int
	ChunkFallback bool
	CacheLifetime time.Duration
}

func (a *Agent) compactSettings() compactSettings {
	settings := compactSettings{
		Background:    defaultCompactBackground,
		LeadTokens:    defaultCompactPrecomputeLeadTokens,
		MaxFailures:   defaultCompactPrecomputeMaxFailures,
		CacheMargin:   defaultCompactCacheMarginSeconds * time.Second,
		KeepTokens:    defaultCompactKeepTokens,
		ChunkFallback: defaultCompactChunkFallback,
		CacheLifetime: defaultCompactCacheLifetime,
	}
	if a == nil || a.cfg == nil {
		a.logCompactSettings(settings, "no config manager", compactDefaultKeys(), nil)
		return settings
	}
	cfg := a.cfg.Get()
	if cfg == nil {
		a.logCompactSettings(settings, "empty config", compactDefaultKeys(), nil)
		return settings
	}

	// #531: these six keys are formal config.ContextConfig fields now. Compare
	// the resolved formal values against DefaultConfig().Context.CompactSettings()
	// so in-memory Set() calls take effect immediately without requiring Save(),
	// and legacy Extra["context.compact_*"] still acts as fallback when the formal
	// field is still at its default.
	def := config.DefaultConfig().Context.CompactSettings()
	resolved := cfg.Context.CompactSettings()
	var fromDefault []string
	var legacy []string
	extra := cfg.Extra

	if resolved.Background != def.Background {
		settings.Background = resolved.Background
	} else if _, ok := extra["context.compact_background"]; ok {
		settings.Background = compactExtraBool(extra, "context.compact_background", settings.Background)
		legacy = append(legacy, "compact_background")
	} else {
		fromDefault = append(fromDefault, "compact_background")
	}
	if resolved.PrecomputeLeadTokens != def.PrecomputeLeadTokens {
		settings.LeadTokens = resolved.PrecomputeLeadTokens
	} else if n, ok := compactExtraInt(extra, "context.compact_precompute_lead_tokens"); ok && n > 0 {
		settings.LeadTokens = n
		legacy = append(legacy, "compact_precompute_lead_tokens")
	} else {
		fromDefault = append(fromDefault, "compact_precompute_lead_tokens")
	}
	if resolved.PrecomputeMaxFailures != def.PrecomputeMaxFailures {
		settings.MaxFailures = resolved.PrecomputeMaxFailures
	} else if n, ok := compactExtraInt(extra, "context.compact_precompute_max_failures"); ok && n > 0 {
		settings.MaxFailures = n
		legacy = append(legacy, "compact_precompute_max_failures")
	} else {
		fromDefault = append(fromDefault, "compact_precompute_max_failures")
	}
	if resolved.CacheMarginSeconds != def.CacheMarginSeconds {
		settings.CacheMargin = time.Duration(resolved.CacheMarginSeconds) * time.Second
	} else if n, ok := compactExtraInt(extra, "context.compact_cache_margin_seconds"); ok && n >= 0 {
		settings.CacheMargin = time.Duration(n) * time.Second
		legacy = append(legacy, "compact_cache_margin_seconds")
	} else {
		fromDefault = append(fromDefault, "compact_cache_margin_seconds")
	}
	if resolved.KeepTokens != def.KeepTokens {
		settings.KeepTokens = resolved.KeepTokens
	} else if n, ok := compactExtraInt(extra, "context.compact_keep_tokens"); ok && n > 0 {
		settings.KeepTokens = n
		legacy = append(legacy, "compact_keep_tokens")
	} else {
		fromDefault = append(fromDefault, "compact_keep_tokens")
	}
	if resolved.ChunkFallback != def.ChunkFallback {
		settings.ChunkFallback = resolved.ChunkFallback
	} else if _, ok := extra["context.compact_chunk_fallback"]; ok {
		settings.ChunkFallback = compactExtraBool(extra, "context.compact_chunk_fallback", settings.ChunkFallback)
		legacy = append(legacy, "compact_chunk_fallback")
	} else {
		fromDefault = append(fromDefault, "compact_chunk_fallback")
	}

	a.logCompactSettings(settings, "", fromDefault, legacy)
	return settings
}

// compactDefaultKeys names every knob when there is no config to read.
func compactDefaultKeys() []string {
	return []string{
		"compact_background",
		"compact_precompute_lead_tokens",
		"compact_precompute_max_failures",
		"compact_cache_margin_seconds",
		"compact_keep_tokens",
		"compact_chunk_fallback",
	}
}

func (a *Agent) logCompactSettings(settings compactSettings, reason string, fromDefault, legacy []string) {
	emit := func() {
		fields := []any{
			"background", settings.Background,
			"precompute_lead_tokens", settings.LeadTokens,
			"precompute_max_failures", settings.MaxFailures,
			"cache_margin_seconds", int(settings.CacheMargin / time.Second),
			"keep_tokens", settings.KeepTokens,
			"chunk_fallback", settings.ChunkFallback,
		}
		if reason != "" {
			fields = append(fields, "reason", reason)
		}
		if len(fromDefault) > 0 {
			fields = append(fields, "using_default", strings.Join(fromDefault, ","))
		}
		if len(legacy) > 0 {
			fields = append(fields, "legacy_extra", strings.Join(legacy, ","))
		}
		logger.Info("compact config: resolved", fields...)
	}
	if a != nil {
		a.compactPrecompute().logOnce.Do(emit)
	} else {
		emit()
	}
}

func compactExtraBool(extra map[string]string, key string, fallback bool) bool {
	raw, ok := extra[key]
	if !ok {
		return fallback
	}
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return fallback
	}
}

func compactExtraInt(extra map[string]string, key string) (int, bool) {
	raw, ok := extra[key]
	if !ok {
		return 0, false
	}
	n := 0
	for _, r := range strings.TrimSpace(raw) {
		if r < '0' || r > '9' {
			return 0, false
		}
		n = n*10 + int(r-'0')
	}
	return n, true
}

// precomputedCompact is one in-memory summary for one session anchor.
// It is discarded when the session is deleted, rolled back, or the swap
// checks fail. It is never written by itself.
type precomputedCompact struct {
	anchor    string
	model     string
	summary   string
	evidence  string
	source    string
	tailLimit int
	ready     bool
	err       error
	done      chan struct{}
}

type compactPrecomputeState struct {
	mu            sync.Mutex
	current       map[string]*precomputedCompact
	failures      map[string]int
	stopped       map[string]bool
	generation    map[string]uint64
	measuredAt    map[string]time.Time
	cacheLifetime time.Duration
	// logOnce keeps the resolved-settings line to one per Agent, not one per
	// process, without adding a field to Agent itself.
	logOnce sync.Once
}

// compactPrecomputePublish is nil in production. Tests set it to pause between
// observing a nil a.precompute and writing the new state, so a lost update is
// deterministic. The hook runs only on the first publish, while precomputeMu
// is held, and must not touch that lock.
var compactPrecomputePublish func()

func (a *Agent) compactPrecompute() *compactPrecomputeState {
	// precomputeMu publishes the pointer. An unsynchronized nil check races
	// with the first write when two goroutines record the first measurement.
	a.precomputeMu.Lock()
	defer a.precomputeMu.Unlock()
	if a.precompute == nil {
		if compactPrecomputePublish != nil {
			compactPrecomputePublish()
		}
		a.precompute = &compactPrecomputeState{
			current:    map[string]*precomputedCompact{},
			failures:   map[string]int{},
			stopped:    map[string]bool{},
			generation: map[string]uint64{},
			measuredAt: map[string]time.Time{},
		}
	}
	return a.precompute
}

func (a *Agent) peekCompactPrecompute() *compactPrecomputeState {
	if a == nil {
		return nil
	}
	a.precomputeMu.RLock()
	state := a.precompute
	a.precomputeMu.RUnlock()
	return state
}

func (a *Agent) noteMeasuredPrompt(sessionID string, at time.Time) {
	if a == nil || sessionID == "" || at.IsZero() {
		return
	}
	state := a.compactPrecompute()
	state.mu.Lock()
	state.measuredAt[sessionID] = at
	state.mu.Unlock()
}

// recordMeasuredPromptUsage stores the wall-clock time a provider round
// completed for this session. recordUsageAndTTFT is the only caller. The loop
// calls it only after a finished answer, and the stream skips it when the
// round ended in cancellation or timeout.
//
// The stored value is a completion timestamp, not a token measurement and not
// an estimate. usage is ignored on purpose: cache warmth is decided by when
// the last response finished, and some providers stream without usage.
// Requiring usage here made the precompute gate impossible to satisfy for
// those providers. An empty sessionID is ignored.
func (a *Agent) recordMeasuredPromptUsage(sessionID string, usage *provider.TokenUsage) {
	if a == nil || sessionID == "" {
		return
	}
	_ = usage
	a.noteMeasuredPrompt(sessionID, time.Now())
	if ttl := a.modelCacheLifetime(); ttl > 0 {
		state := a.compactPrecompute()
		state.mu.Lock()
		state.cacheLifetime = ttl
		state.mu.Unlock()
	}
}

// sessionIDOf is the nil-safe session id used by every caller that records a
// provider round. Measurement is keyed by this id, never by shared state.
func sessionIDOf(sess *session.Session) string {
	if sess == nil {
		return ""
	}
	return strings.TrimSpace(sess.ID)
}

func (a *Agent) modelCacheLifetime() time.Duration {
	if a == nil || a.cfg == nil {
		return 0
	}
	cfg := a.cfg.Get()
	if cfg == nil {
		return 0
	}
	if n, ok := compactExtraInt(cfg.Extra, "context.compact_cache_lifetime_seconds"); ok && n > 0 {
		return time.Duration(n) * time.Second
	}
	return 0
}

func (a *Agent) invalidatePrecomputedCompact(sessionID, reason string) {
	if a == nil || sessionID == "" {
		return
	}
	state := a.peekCompactPrecompute()
	if state == nil {
		return
	}
	state.mu.Lock()
	delete(state.current, sessionID)
	state.generation[sessionID]++
	state.mu.Unlock()
	if reason != "" {
		logger.Info("precomputed compact discarded", "session_id", sessionID, "reason", reason)
	}
}

// maybeStartCompactPrecompute starts one background summary when the context
// is within the lead of the ceiling. Manual compact does not call this.
func (a *Agent) maybeStartCompactPrecompute(ctx context.Context, sessionID, anchor, model string, estimated, ceiling int, messages []provider.Message, turnProvider providerSnapshot) {
	if a == nil || sessionID == "" || anchor == "" || len(messages) == 0 {
		return
	}
	settings := a.compactSettings()
	if !settings.Background {
		return
	}
	state := a.compactPrecompute()
	state.mu.Lock()
	if state.cacheLifetime > 0 {
		settings.CacheLifetime = state.cacheLifetime
	}
	if state.stopped[sessionID] {
		state.mu.Unlock()
		return
	}
	if held := state.current[sessionID]; held != nil && held.anchor == anchor {
		state.mu.Unlock()
		return
	}
	measured, measuredOK := state.measuredAt[sessionID]
	if !measuredOK || measured.IsZero() {
		state.mu.Unlock()
		logger.Info("compact precompute skipped: no measurement", "session_id", sessionID, "reason", "no measurement")
		return
	}
	if time.Since(measured) > settings.CacheLifetime-settings.CacheMargin {
		state.mu.Unlock()
		logger.Info("compact precompute skipped: cache expired", "session_id", sessionID, "reason", "measured prompt response is older than cache lifetime minus margin")
		return
	}
	lead := settings.LeadTokens
	cycle := ceiling
	if cycle < 0 {
		cycle = 0
	}
	if half := cycle / 2; half < lead {
		lead = half
	}
	if estimated < ceiling-lead {
		state.mu.Unlock()
		return
	}
	state.generation[sessionID]++
	generation := state.generation[sessionID]
	job := &precomputedCompact{anchor: anchor, model: model, tailLimit: settings.KeepTokens, done: make(chan struct{})}
	state.current[sessionID] = job
	state.mu.Unlock()

	go func() {
		defer close(job.done)
		summary, evidence, source, err := a.summarizeCompactRange(context.WithoutCancel(ctx), messages, turnProvider, CompactSessionOptions{})
		state.mu.Lock()
		defer state.mu.Unlock()
		if state.generation[sessionID] != generation {
			return
		}
		if err != nil {
			state.failures[sessionID]++
			job.err = err
			delete(state.current, sessionID)
			if state.failures[sessionID] >= settings.MaxFailures {
				state.stopped[sessionID] = true
				logger.Info("precomputed compact stopped", "session_id", sessionID, "failures", state.failures[sessionID])
			}
			return
		}
		state.failures[sessionID] = 0
		job.summary = summary
		job.evidence = evidence
		job.source = source
		job.ready = true
	}()
}

// takePrecomputedCompact returns a ready summary only when the anchor, model,
// and tail still match. A miss leaves the caller on the synchronous path.
func (a *Agent) takePrecomputedCompact(sessionID, anchor, model string, tailTokens, tailLimit int) (summary, evidence, source string, ok bool) {
	state := a.peekCompactPrecompute()
	if state == nil {
		return "", "", "", false
	}
	state.mu.Lock()
	job := state.current[sessionID]
	state.mu.Unlock()
	if job == nil {
		logger.Info("compact path", "session_id", sessionID, "mode", "synchronous", "reason", "no precomputed summary")
		return "", "", "", false
	}
	select {
	case <-job.done:
	default:
		logger.Info("compact path", "session_id", sessionID, "mode", "synchronous", "reason", "precomputed summary not ready")
		return "", "", "", false
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.current[sessionID] != job {
		logger.Info("compact path", "session_id", sessionID, "mode", "synchronous", "reason", "precomputed summary replaced")
		return "", "", "", false
	}
	delete(state.current, sessionID)
	switch {
	case job.err != nil || !job.ready:
		logger.Info("compact path", "session_id", sessionID, "mode", "synchronous", "reason", "precomputed summary failed")
	case job.anchor != anchor:
		logger.Info("compact path", "session_id", sessionID, "mode", "synchronous", "reason", "precomputed summary start does not match current history")
	case job.model != model:
		logger.Info("compact path", "session_id", sessionID, "mode", "synchronous", "reason", "precomputed summary model does not match")
	case tailTokens > tailLimit || tailTokens > job.tailLimit:
		logger.Info("compact path", "session_id", sessionID, "mode", "synchronous", "reason", "precomputed summary tail exceeds tailLimit")
	default:
		logger.Info("compact path", "session_id", sessionID, "mode", "precomputed")
		return job.summary, job.evidence, job.source, true
	}
	return "", "", "", false
}

func compactAnchor(messages []provider.Message) string {
	if len(messages) == 0 {
		return ""
	}
	return compactRangeFingerprint(messages, 0, 1) + ":" + compactRangeFingerprint(messages, 0, len(messages))
}

func compactModelName(turn providerSnapshot) string {
	return strings.TrimSpace(turn.model)
}
