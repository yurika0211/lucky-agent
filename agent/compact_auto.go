package agent

import (
	"context"
	"errors"
	"strings"

	"github.com/yurika0211/luckyagent-runtime/config"
	"github.com/yurika0211/luckyagent-runtime/logger"
	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/session"
	compactlib "github.com/yurika0211/luckyagent-tools/compact"
)

// maybeRollSession archives older turns in-place when soft limits are exceeded.
// Session id stays the same so gateways keep their binding.
func (a *Agent) maybeRollSession(sess *session.Session) {
	if a == nil || sess == nil {
		return
	}
	cfg := a.autoCompactConfig()
	if !cfg.SessionAutoRoll {
		return
	}
	if !sess.NeedsRoll(cfg.SessionMaxMessages, cfg.SessionMaxBytes) {
		return
	}
	retain := cfg.SessionRollRetainTurns
	if retain <= 0 {
		retain = 12
	}
	result, err := sess.Roll(retain)
	if err != nil {
		logger.Warn("session auto roll failed", "session_id", sess.ID, "error", err)
		return
	}
	a.invalidatePrecomputedCompact(sess.ID, "session rolled")
	if !result.Rolled {
		return
	}
	logger.Info("session auto rolled",
		"session_id", sess.ID,
		"dropped", result.Dropped,
		"retained", result.Retained,
		"archive", result.ArchivePath,
	)
}

const maxAutoCompactFailures = 3

func (a *Agent) maybeAutoCompactSession(ctx context.Context, sess *session.Session, routingText string, ephemeral bool) {
	a.maybeAutoCompactSessionWithProvider(ctx, sess, routingText, ephemeral, a.providerSnapshotForTurn(routingText), nil)
}

// maybeAutoCompactSessionWithProvider keeps automatic compaction on the same
// provider snapshot as the surrounding turn. Without this, a concurrent model
// switch could make the pre-loop compaction call use a different provider than
// the actual loop.
//
// onProgress is optional; when set (streaming chat), clients receive compact
// start/progress/done events for UI display.
func (a *Agent) maybeAutoCompactSessionWithProvider(ctx context.Context, sess *session.Session, routingText string, ephemeral bool, turnProvider providerSnapshot, onProgress func(CompactProgress)) {
	if a == nil || !a.autoCompactConfig().AutoCompact {
		return
	}
	if !a.shouldAutoCompactSession(sess, routingText, ephemeral) {
		a.maybeOfferCompactPrecompute(ctx, sess, routingText, ephemeral, turnProvider)
		return
	}
	if !turnProvider.valid() {
		a.recordAutoCompactFailure(sess.ID)
		logger.Warn("auto compact skipped: provider not initialized", "session_id", sess.ID)
		return
	}
	cfg := a.autoCompactConfig()
	maxTokens := a.contextInputLimit()
	targetTailTokens := autoCompactTargetTailTokens(cfg, maxTokens)
	// Prefer a full summarizer budget over a nearly-expired turn deadline.
	// Explicit cancel still fails fast inside the compaction engine.
	compactCtx := ctx

	opts := CompactSessionOptions{
		RetainRecentTurns: cfg.AutoCompactRetainTurns,
		TargetTailTokens:  targetTailTokens,
		Query:             routingText,
		OnProgress:        onProgress,
	}
	result, err := a.compactSessionWithProvider(compactCtx, sess, "auto", opts, turnProvider)
	if errors.Is(err, compactlib.ErrTranscriptBudget) {
		// Chunking is disabled. ForceLocal would defeat the coverage guard.
		logger.Info("auto compact skipped: transcript over cap", "session_id", sess.ID)
		return
	}
	if errors.Is(err, ErrCompactNoBenefit) {
		// The provider outcome and cooldown were recorded before returning.
		// Do not count another failure or run ForceLocal.
		logger.Info("auto compact skipped: no-benefit", "session_id", sess.ID, "error", err)
		return
	}
	if err != nil {
		// User cancel stops the chat turn. Local ForceLocal still writes a
		// boundary on a context that is not canceled. The existing degrade
		// path already uses Background when the parent is done.
		a.recordAutoCompactFailure(sess.ID)
		logger.Warn("auto compact failed", "session_id", sess.ID, "error", err)
		// Degrade: local summary without the provider. Keeps the session usable
		// when the model call times out on a huge history. Local path does not
		// need the provider or a live parent deadline.
		degradeCtx := context.Background()
		if ctx != nil && ctx.Err() == nil {
			degradeCtx = context.WithoutCancel(ctx)
		}
		degraded, degErr := a.compactSessionWithProvider(degradeCtx, sess, "auto-degraded", CompactSessionOptions{
			ForceLocal:        true,
			RetainRecentTurns: cfg.AutoCompactRetainTurns,
			TargetTailTokens:  targetTailTokens,
			OnProgress:        onProgress,
		}, turnProvider)
		if degErr != nil {
			logger.Warn("auto compact local degrade failed", "session_id", sess.ID, "error", degErr)
			return
		}
		if ctx == nil || ctx.Err() != context.Canceled {
			a.resetAutoCompactFailure(sess.ID)
		}
		logger.Info("auto compact degraded to local summary",
			"session_id", sess.ID,
			"boundary_id", degraded.BoundaryID,
			"from_message", degraded.FromMessage,
			"to_message", degraded.ToMessage,
			"dropped_messages", degraded.DroppedMessages,
			"retained_messages", degraded.RetainedMessages,
			"pre_tokens", degraded.PreTokenEstimate,
			"post_tokens", degraded.PostTokenEstimate,
			"summary_source", degraded.SummarySource,
		)
		return
	}
	a.resetAutoCompactFailure(sess.ID)
	logger.Info("auto compact completed",
		"session_id", sess.ID,
		"boundary_id", result.BoundaryID,
		"from_message", result.FromMessage,
		"to_message", result.ToMessage,
		"dropped_messages", result.DroppedMessages,
		"retained_messages", result.RetainedMessages,
		"pre_tokens", result.PreTokenEstimate,
		"post_tokens", result.PostTokenEstimate,
	)
}

// compactProgressEmitter adapts LoopConfig.emit into CompactSessionOptions.OnProgress.
func compactProgressEmitter(loopCfg LoopConfig) func(CompactProgress) {
	if loopCfg.emit == nil {
		return nil
	}
	return func(progress CompactProgress) {
		emitCompactChatEvent(func(event ChatEvent) {
			loopCfg.emit(loopCfg.eventContext, event)
		}, progress)
	}
}

func (a *Agent) shouldAutoCompactSession(sess *session.Session, routingText string, ephemeral bool) bool {
	if a == nil || sess == nil || ephemeral {
		return false
	}
	cfg := a.autoCompactConfig()
	if !cfg.AutoCompact {
		return false
	}
	if a.autoCompactBlocked(sess.ID) {
		return false
	}
	all := sess.GetMessages()
	raw, _, _, hadPrior := session.MessagesAfterLastCompactBoundary(all)
	planner := newContextPlanner(a, defaultContextBuildOptions())
	checkMessages := append([]provider.Message(nil), raw...)
	checkMessages = append(checkMessages, provider.Message{Role: "user", Content: routingText})
	core := a.buildSystemPromptWithOptions(sess, systemPromptOptions{OmitProjectContext: true})
	checkMessages = append(checkMessages, provider.Message{Role: "system", Content: planner.fitTextToBudget(core, planner.budget.System)})
	project := planner.fitProjectContextToBudget(a.buildPinnedProjectPrompt(sess), planner.budget.Project)
	checkMessages = append(checkMessages, provider.Message{Role: "system", Content: project})
	estimated := estimateProviderMessages(planner.est, checkMessages)
	maxTokens := a.contextInputLimit()
	emergency := estimated >= maxTokens
	if !emergency && a.autoCompactNoBenefitCooling(sess.ID) {
		return false
	}
	// Gate on content mass, not message count. The message and turn counts are a
	// poor proxy for tokens: a user turn averages a few tokens ("continue") while
	// a single tool result can be thousands, so 24 messages or 8 turns can mean
	// anywhere from ~1k to ~50k tokens. raw after the last compact boundary is
	// exactly what has accrued since then, so rawTokens drives both the
	// "enough to bother" floor and the re-compact cooldown. The count checks stay
	// as a secondary lower bound so existing config keeps its meaning: a gate
	// blocks only when BOTH the count and the token mass are too small. A few
	// large tool results therefore qualify, and many tiny turns do not.
	rawTokens := estimateProviderMessages(planner.est, raw)
	heavyTokens := maxTokens / 10
	if heavyTokens < 4000 {
		heavyTokens = 4000
	}

	minMessages := cfg.AutoCompactMinMessages
	if minMessages <= 0 {
		minMessages = 24
	}
	if len(raw) < minMessages && rawTokens < heavyTokens && !emergency {
		return false
	}
	cooldownTurns := cfg.AutoCompactCooldownTurns
	if cooldownTurns <= 0 {
		cooldownTurns = 8
	}
	if hadPrior && compactMessageTurns(raw) < cooldownTurns && rawTokens < heavyTokens && !emergency {
		return false
	}
	threshold := cfg.AutoCompactThreshold
	if threshold <= 0 {
		threshold = 0.82
	}
	if estimated <= 0 {
		return false
	}
	return float64(estimated)/float64(maxTokens) >= threshold
}

func autoCompactTargetTailTokens(cfg config.ContextConfig, maxTokens int) int {
	targetRatio := cfg.AutoCompactTargetRatio
	if targetRatio <= 0 || targetRatio >= cfg.AutoCompactThreshold {
		targetRatio = 0.50
	}
	targetTailTokens := int(float64(maxTokens) * targetRatio)
	targetTailTokens -= cfg.AutoCompactReservedSummaryTokens
	if targetTailTokens <= 0 {
		targetTailTokens = 1
	}
	return targetTailTokens
}

func (a *Agent) maybeOfferCompactPrecompute(ctx context.Context, sess *session.Session, routingText string, ephemeral bool, turnProvider providerSnapshot) {
	if a == nil || sess == nil || ephemeral || !turnProvider.valid() ||
		a.autoCompactBlocked(sess.ID) || a.autoCompactNoBenefitCooling(sess.ID) {
		return
	}
	raw, _, _, _ := session.MessagesAfterLastCompactBoundary(sess.GetMessages())
	if len(raw) == 0 {
		return
	}
	settings := a.compactSettings()
	if !settings.Background || a.contextEst == nil {
		return
	}
	// The caller has not persisted the incoming user message yet. Account for
	// that turn when projecting the next cut, but never summarize the new text.
	projected := append(append([]provider.Message{}, raw...), provider.Message{Role: "user", Content: routingText})
	estimated := estimateProviderMessages(a.contextEst, projected)
	ceiling := a.contextInputLimit()
	if !settings.inPrecomputeWindow(estimated, ceiling) {
		return
	}
	cfg := a.autoCompactConfig()
	keep := compactTailBudget(settings.KeepTokens, autoCompactTargetTailTokens(cfg, ceiling), estimated)
	prefix, tail := selectCompactSegmentInput(projected, a.contextEst, cfg.AutoCompactRetainTurns, keep)
	if len(prefix) == 0 || len(prefix) > len(raw) || !compactCutIsExchange(tail) {
		return
	}
	// A changed cut after a large response or more tool calls will still
	// fail the normal exact fingerprint check at consumption time.
	messages := raw[:len(prefix)]
	a.maybeStartCompactPrecompute(ctx, sess.ID, compactAnchor(messages), estimated, ceiling, messages, turnProvider)
}

func (a *Agent) autoCompactConfig() config.ContextConfig {
	if a != nil && a.cfg != nil {
		return a.cfg.Get().Context
	}
	return config.DefaultConfig().Context
}

func compactMessageTurns(messages []provider.Message) int {
	if len(messages) == 0 {
		return 0
	}
	return (len(messages) + 1) / 2
}

func (a *Agent) autoCompactFailureCount(sessionID string) int {
	a.autoCompactMu.Lock()
	defer a.autoCompactMu.Unlock()
	if a.autoCompactFailures == nil {
		return 0
	}
	return a.autoCompactFailures[sessionID]
}

func (a *Agent) recordAutoCompactFailure(sessionID string) {
	a.autoCompactMu.Lock()
	defer a.autoCompactMu.Unlock()
	if a.autoCompactFailures == nil {
		a.autoCompactFailures = make(map[string]int)
	}
	a.autoCompactFailures[sessionID]++
}

func (a *Agent) autoCompactBlocked(sessionID string) bool {
	if a.autoCompactFailureCount(sessionID) >= maxAutoCompactFailures {
		return true
	}
	state := a.peekCompactPrecompute()
	if state == nil {
		return false
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	return state.autoProviderFailures[sessionID] >= maxAutoCompactFailures
}

// Track actual synchronous model outcomes, independent of whether a local
// fallback is smaller and whether a boundary can be persisted.
func (a *Agent) noteCompactProviderOutcome(sessionID string, local bool) {
	state := a.compactPrecompute()
	state.mu.Lock()
	defer state.mu.Unlock()
	if !local {
		delete(state.autoProviderFailures, sessionID)
		delete(state.stopped, sessionID)
		delete(state.failures, sessionID)
		return
	}
	if state.autoProviderFailures == nil {
		state.autoProviderFailures = make(map[string]int)
	}
	state.autoProviderFailures[sessionID]++
}

func (a *Agent) resetAutoCompactFailure(sessionID string) {
	a.autoCompactMu.Lock()
	defer a.autoCompactMu.Unlock()
	delete(a.autoCompactFailures, sessionID)
}

func (a *Agent) forgetAutoCompactFailure(sessionID string) {
	if a == nil {
		return
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return
	}
	a.resetAutoCompactFailure(sessionID)
	if state := a.peekCompactPrecompute(); state != nil {
		state.mu.Lock()
		delete(state.autoProviderFailures, sessionID)
		delete(state.stopped, sessionID)
		delete(state.failures, sessionID)
		state.mu.Unlock()
	}
}

func (a *Agent) autoCompactFailureCountMapSize() int {
	if a == nil {
		return 0
	}
	a.autoCompactMu.Lock()
	defer a.autoCompactMu.Unlock()
	return len(a.autoCompactFailures)
}
