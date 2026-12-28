package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/yurika0211/luckyagent-runtime/contextx"
	"github.com/yurika0211/luckyagent-runtime/logger"
	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/session"
	compactlib "github.com/yurika0211/luckyagent-tools/compact"
)

type CompactSessionResult struct {
	BoundaryID    string
	Trigger       string
	Summary       string
	FromMessage   int
	ToMessage     int
	ContentHash   string
	PolicyVersion string
	// PreTokenEstimate and PostTokenEstimate are the same full candidate
	// request estimates written to CompactMetadata. They include the frozen
	// non-history snapshot, history, schema, and prepareModelRequest fit.
	// They are local estimates, not provider usage. SummaryTokens is only
	// the summary body. A recorded zero is a real estimate, not "missing".
	PreTokenEstimate    int
	PostTokenEstimate   int
	SummaryTokens       int
	DroppedMessages     int
	RetainedMessages    int
	RestoredAttachments int
	SummarySource       string
	DryRun              bool
	Backup              *session.BackupInfo
	SummaryCalls        int
	SummaryUsageRecords int
	SummaryUsage        *provider.TokenUsage
}

// compactSegmentPolicyVersion marks boundaries whose pre/post estimates are
// the full candidate request, not the covered-message and summary-body pair.
// Older sessions keep checkpoint-segments-v1 and must be read as that older
// pair. Readers do not rewrite those stored numbers.
const compactSegmentPolicyVersion = "checkpoint-segments-v2"

// compactRangeFingerprint identifies the messages a summary is about to cover.
// A count check misses a rewrite that keeps the same number of messages.
func compactRangeFingerprint(messages []provider.Message, from, to int) string {
	if from < 0 {
		from = 0
	}
	if to > len(messages) {
		to = len(messages)
	}
	if from > to {
		from = to
	}
	data, err := json.Marshal(messages[from:to])
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

type CompactSessionOptions struct {
	ForceLocal        bool
	DryRun            bool
	RetainRecentTurns int
	TargetTailTokens  int
	// Query is the next-turn text included in the before/after request.
	// Manual compact leaves it empty. Auto passes the routing text so the
	// comparison uses the same current-turn baseline as the live loop.
	Query string
	// Loop carries the turn's tool allowlist into the benefit comparison.
	// Manual compact leaves it empty and uses the default visible tool set.
	Loop LoopConfig
	// OnProgress reports compact phases to streaming clients (SSE/WebSocket).
	OnProgress func(CompactProgress)
	observe    *compactSummaryObservation
}

// CompactSession summarizes raw session history since the latest compact
// boundary and appends a compact_boundary marker. The compaction call does not
// expose tools; it is a plain text-only provider request.
func (a *Agent) CompactSession(ctx context.Context, sess *session.Session, trigger string) (*CompactSessionResult, error) {
	return a.CompactSessionWithOptions(ctx, sess, trigger, CompactSessionOptions{})
}

func (a *Agent) CompactSessionWithOptions(ctx context.Context, sess *session.Session, trigger string, opts CompactSessionOptions) (*CompactSessionResult, error) {
	return a.compactSessionWithProvider(ctx, sess, trigger, opts, a.providerSnapshotForTurn(""))
}

func (a *Agent) compactSessionWithProvider(ctx context.Context, sess *session.Session, trigger string, opts CompactSessionOptions, turnProvider providerSnapshot) (*CompactSessionResult, error) {
	if sess == nil {
		return nil, fmt.Errorf("compact session: session is nil")
	}
	if !opts.ForceLocal && !turnProvider.valid() {
		return nil, fmt.Errorf("compact session: provider is not initialized")
	}
	if strings.TrimSpace(trigger) == "" {
		trigger = "manual"
	}
	// Shrink giant inline tool dumps before estimating or summarizing so the
	// compact request itself does not re-send multi-megabyte bodies.
	if err := sess.ExternalizeLargeMessages(); err != nil {
		logger.Warn("compact session: externalize large messages", "session_id", sess.ID, "error", err)
	}
	all := sess.GetMessages()
	if len(all) == 0 {
		return nil, fmt.Errorf("compact session: no messages to compact")
	}
	_, raw, covered := session.CompactSegments(all)
	if len(raw) == 0 {
		return nil, fmt.Errorf("compact session: nothing to compact after latest boundary")
	}

	est := a.contextEst
	if est == nil {
		est = contextx.NewTokenEstimator(4096)
	}
	historyTokens := estimateProviderMessages(est, raw)
	keepTokens := compactTailBudget(a.compactSettings().KeepTokens, opts.TargetTailTokens, historyTokens)
	compactInput, retained := selectCompactSegmentInput(raw, est, opts.RetainRecentTurns, keepTokens)
	if !compactCutIsExchange(retained) {
		return nil, fmt.Errorf("compact session: cut landed on a tool result")
	}
	coveredFingerprint := compactRangeFingerprint(raw, 0, len(compactInput))
	if coveredFingerprint == "" {
		return nil, fmt.Errorf("compact session: cannot fingerprint source messages")
	}
	if len(compactInput) == 0 {
		return nil, fmt.Errorf("compact session: retained tail leaves no complete messages to compact")
	}
	sourceTokens := estimateProviderMessages(est, compactInput)
	emitCompactProgress(opts, CompactProgress{
		Phase:            "start",
		Trigger:          trigger,
		Message:          fmt.Sprintf("Compressing conversation context… (%d messages, ~%d summary-input tokens)", len(compactInput), sourceTokens),
		PreTokenEstimate: sourceTokens,
		DroppedMessages:  len(compactInput),
		RetainedMessages: len(retained),
	})
	summarySource := "llm"
	var summary string
	var evidence string
	var observed *compactSummaryObservation
	anchor := compactAnchor(compactInput)
	manual := strings.Contains(trigger, "manual")
	var compactProvider providerSnapshot
	if !opts.ForceLocal {
		compactProvider = a.resolveCompactProvider(turnProvider)
	}
	if opts.ForceLocal {
		summarySource = "local"
		summary = generateLocalCompactSummary(compactInput, est)
		if strings.TrimSpace(summary) == "" {
			err := fmt.Errorf("compact session: local summary is empty")
			emitCompactProgress(opts, CompactProgress{Phase: "failed", Trigger: trigger, Message: err.Error(), Error: err.Error()})
			return nil, err
		}
		if !localCompactFits(sourceTokens, est.Estimate(summary)) {
			err := compactNoBenefitError(sourceTokens, est.Estimate(summary))
			logger.Info("compact skipped: no-benefit", "session_id", sess.ID, "before_tokens", sourceTokens, "after_tokens", est.Estimate(summary), "cooldown", false)
			return nil, err
		}
		evidence = compactEvidenceBlock(compactInput)
	} else if !manual {
		tailTokens := estimateProviderMessages(est, retained)
		if swapped, swappedEvidence, swappedSource, ok := a.takePrecomputedCompact(sess.ID, anchor, compactModelName(compactProvider), tailTokens, keepTokens); ok {
			summary, evidence, summarySource = swapped, swappedEvidence, "precomputed:"+swappedSource
			logger.Info("compact path", "session_id", sess.ID, "mode", "precomputed")
		}
	}
	if summary == "" && !opts.ForceLocal {
		var err error
		summary, evidence, summarySource, observed, err = a.generateCompactSummaryObserved(ctx, compactInput, compactProvider, opts)
		if err == nil && !opts.DryRun && (ctx == nil || ctx.Err() == nil) {
			local := isLocalCompactSource(summarySource)
			if !local || trigger == "auto" {
				a.noteCompactProviderOutcome(sess.ID, local)
			}
		}
		if evidence == "" {
			evidence = compactEvidenceBlock(compactInput)
		}
		logger.Info("compact path", "session_id", sess.ID, "mode", "synchronous")
		if err != nil {
			if errors.Is(err, ErrCompactNoBenefit) {
				logger.Info("compact skipped: no-benefit", "session_id", sess.ID, "error", err)
				return nil, err
			}
			emitCompactProgress(opts, CompactProgress{Phase: "failed", Trigger: trigger, Message: err.Error(), Error: err.Error(), PreTokenEstimate: sourceTokens})
			a.logCompactAttempt(sess.ID, trigger, "failed", observed, len(sessionSegments(all)))
			return nil, err
		}
		if strings.TrimSpace(summarySource) == "" {
			summarySource = "llm"
		}
	}
	if validation := validateCompactSummary(joinCompactRecord(summary, evidence), compactInput); !validation.Valid {
		repaired, ok := repairCompactSummary(joinCompactRecord(summary, evidence), compactInput)
		if !ok {
			err := fmt.Errorf("compact session: invalid summary: %s", validation.Reason)
			emitCompactProgress(opts, CompactProgress{Phase: "failed", Trigger: trigger, Message: err.Error(), Error: err.Error()})
			a.logCompactAttempt(sess.ID, trigger, "invalid-summary", observed, len(sessionSegments(all)))
			return nil, err
		}
		summary = repaired
		if !strings.Contains(summarySource, "repaired") {
			summarySource = strings.TrimSpace(summarySource) + "+repaired"
		}
	}
	summaryTokens := est.Estimate(compactBodyForLength(summary))
	attachments := buildPostCompactAttachments(sess, raw, est)
	boundaryID := fmt.Sprintf("compact-%d", time.Now().UnixNano())
	if strings.TrimSpace(evidence) == "" {
		return nil, fmt.Errorf("compact session: evidence block missing")
	}
	if !compactRecordRebuildable(summary, evidence, retained) {
		return nil, fmt.Errorf("compact session: summary, evidence, and retained tail are all required")
	}
	meta := session.CompactMetadata{
		ID:                  boundaryID,
		Trigger:             trigger,
		Summary:             joinCompactRecord(summary, evidence),
		FromMessage:         covered,
		ToMessage:           covered + len(compactInput),
		PolicyVersion:       compactSegmentPolicyVersion,
		CreatedAt:           time.Now(),
		SummaryTokens:       summaryTokens,
		DroppedMessages:     len(compactInput),
		RetainedMessages:    len(retained),
		RestoredAttachments: len(attachments),
		SummarySource:       summarySource,
		Attachments:         attachments,
	}
	if observed != nil {
		observed.apply(&meta, compactSegmentCount(all))
	}
	baseline := compactBenefitBaseline{
		Query:         opts.Query,
		Manual:        !strings.Contains(trigger, "auto"),
		DisabledTools: opts.Loop.DisabledTools,
		Loop:          opts.Loop,
		RetainTurns:   opts.RetainRecentTurns,
		TargetTail:    opts.TargetTailTokens,
	}
	_, _, _, _, beforeTokens, afterTokens, benefitErr := a.compareCompactBenefit(ctx, sess, all, raw, compactInput, retained, meta, baseline, turnProvider)
	if errors.Is(benefitErr, ErrCompactNoBenefit) {
		calls, records, _, _ := observed.snapshot()
		logCompactNoBenefit(trigger, sess.ID, beforeTokens, afterTokens, opts.DryRun, calls, records)
		if strings.Contains(trigger, "auto") && !strings.Contains(trigger, "degraded") && (observed != nil || !isLocalCompactSource(summarySource)) {
			a.noteCompactNoBenefit(sess.ID, trigger)
		}
		emitCompactProgress(opts, CompactProgress{
			Phase:   "skipped",
			Trigger: trigger,
			Message: fmt.Sprintf("full request estimate %d → %d tokens, not provider usage; %s", beforeTokens, afterTokens, benefitErr.Error()),
			Error:   benefitErr.Error(),
			// Same full-request estimate as a written boundary. This skip
			// writes no metadata, so the numbers exist only on this event.
			PreTokenEstimate:  beforeTokens,
			PostTokenEstimate: afterTokens,
			DroppedMessages:   len(compactInput),
			RetainedMessages:  len(retained),
			SummarySource:     summarySource,
		})
		return nil, benefitErr
	}
	if benefitErr != nil {
		emitCompactProgress(opts, CompactProgress{Phase: "failed", Trigger: trigger, Message: benefitErr.Error(), Error: benefitErr.Error()})
		return nil, benefitErr
	}
	meta.PreTokenEstimate = beforeTokens
	meta.PostTokenEstimate = afterTokens
	meta.ContentHash = fmt.Sprintf("%x", makeContextCacheKey(map[string]any{
		"from":        meta.FromMessage,
		"to":          meta.ToMessage,
		"summary":     meta.Summary,
		"evidence":    evidence,
		"attachments": meta.Attachments,
		"policy":      meta.PolicyVersion,
	}))
	meta.Summary = joinCompactRecord(summary, evidence)
	// Backup only after a valid summary exists so timed-out LLM calls do not
	// copy multi-megabyte sessions for a boundary that will never be written.
	var backup *session.BackupInfo
	if !opts.DryRun {
		var err error
		backup, err = sess.CreateBackup(trigger)
		if err != nil {
			err = fmt.Errorf("compact session: create pre-compaction backup: %w", err)
			emitCompactProgress(opts, CompactProgress{Phase: "failed", Trigger: trigger, Message: err.Error(), Error: err.Error()})
			return nil, err
		}
		// A summary may only replace messages that are still recoverable. Re-read
		// the session after the backup and refuse to write a boundary when the
		// covered range moved underneath this compaction, so a boundary never
		// replaces messages that now exist only as an earlier summary.
		if _, reread, coveredAgain := session.CompactSegments(sess.GetMessages()); coveredAgain != covered || len(reread) < len(raw) || compactRangeFingerprint(reread, 0, len(compactInput)) != coveredFingerprint {
			err := fmt.Errorf("compact session: raw messages changed during compaction; refusing to overwrite them with a summary")
			emitCompactProgress(opts, CompactProgress{Phase: "failed", Trigger: trigger, Message: err.Error(), Error: err.Error()})
			return nil, err
		}
		sess.AddCompactBoundary(meta)
		if err := a.saveSession(sess); err != nil {
			err = fmt.Errorf("compact session: save boundary: %w", err)
			emitCompactProgress(opts, CompactProgress{Phase: "failed", Trigger: trigger, Message: err.Error(), Error: err.Error()})
			return nil, err
		}
	}
	result := &CompactSessionResult{
		BoundaryID:          boundaryID,
		Trigger:             trigger,
		Summary:             joinCompactRecord(summary, evidence),
		FromMessage:         meta.FromMessage,
		ToMessage:           meta.ToMessage,
		ContentHash:         meta.ContentHash,
		PolicyVersion:       meta.PolicyVersion,
		PreTokenEstimate:    beforeTokens,
		PostTokenEstimate:   afterTokens,
		SummaryTokens:       summaryTokens,
		DroppedMessages:     len(compactInput),
		RetainedMessages:    len(retained),
		RestoredAttachments: len(attachments),
		SummarySource:       summarySource,
		DryRun:              opts.DryRun,
		Backup:              backup,
		SummaryCalls:        meta.SummaryCalls,
		SummaryUsageRecords: meta.SummaryUsageRecords,
		SummaryUsage:        meta.SummaryUsage,
	}
	phase := "done"
	if isLocalCompactSource(summarySource) {
		phase = "degraded"
	}
	emitCompactProgress(opts, compactProgressFromResult(phase, "", result))
	return result, nil
}

func compactTailBudget(keepTokens, targetTailTokens, historyTokens int) int {
	if targetTailTokens > 0 && targetTailTokens < keepTokens {
		keepTokens = targetTailTokens
	}
	if keepTokens >= historyTokens && historyTokens > 1 {
		return historyTokens / 2
	}
	return keepTokens
}

func selectCompactSegmentInput(raw []provider.Message, est *contextx.TokenEstimator, retainTurns, targetTailTokens int) ([]provider.Message, []provider.Message) {
	input, tail := compactlib.SelectInput(toCompactMessages(raw), compactEstimator(est), retainTurns, targetTailTokens)
	if len(raw) == 0 {
		return nil, nil
	}
	compacted := append([]provider.Message(nil), raw[:len(input)]...)
	retained := append([]provider.Message(nil), raw[len(raw)-len(tail):]...)
	return moveCompactCutToExchange(compacted, retained)
}

// moveCompactCutToExchange walks a tool-result cut back onto the user or
// assistant message that owns it. compact_keep_tokens wins over retain turns
// because the caller already folded that choice into targetTailTokens.
func moveCompactCutToExchange(compacted, retained []provider.Message) ([]provider.Message, []provider.Message) {
	for len(retained) > 0 && !compactCutIsExchange(retained) {
		last := compacted[len(compacted)-1]
		compacted = compacted[:len(compacted)-1]
		retained = append([]provider.Message{last}, retained...)
		if len(compacted) == 0 {
			break
		}
	}
	return compacted, retained
}

func (a *Agent) generateCompactSummary(ctx context.Context, messages []provider.Message) (string, string, error) {
	return a.generateCompactSummaryWithProvider(ctx, messages, a.providerSnapshotForTurn(""), CompactSessionOptions{})
}

// generateCompactSummaryWithProvider sends one transcript when it fits and
// processes oversized transcripts sequentially before merging their summaries.
// context.compact_model selects the summarizer model when set.
func (a *Agent) generateCompactSummaryWithProvider(ctx context.Context, messages []provider.Message, turnProvider providerSnapshot, opts CompactSessionOptions) (string, string, error) {
	summary, _, source, _, err := a.generateCompactSummaryObserved(ctx, messages, a.resolveCompactProvider(turnProvider), opts)
	return summary, source, err
}

func (a *Agent) generateCompactSummaryObserved(ctx context.Context, messages []provider.Message, snap providerSnapshot, opts CompactSessionOptions) (string, string, string, *compactSummaryObservation, error) {
	observed := &compactSummaryObservation{}
	observed.start()
	opts.observe = observed
	summary, evidence, source, err := a.summarizeCompactRange(ctx, messages, snap, opts)
	observed.finish()
	return summary, evidence, source, observed, err
}

func sessionSegments(messages []provider.Message) []session.CompactMetadata {
	segments, _, _ := session.CompactSegments(messages)
	return segments
}

func (a *Agent) logCompactAttempt(sessionID, trigger, phase string, observed *compactSummaryObservation, segments int) {
	calls, records, durationMS := 0, 0, int64(0)
	var usage *provider.TokenUsage
	if observed != nil {
		calls, records, usage, durationMS = observed.snapshot()
	}
	logger.Info("compact attempt",
		"session_id", sessionID,
		"trigger", trigger,
		"phase", phase,
		"summary_calls", calls,
		"summary_usage_records", records,
		"summary_usage_present", usage != nil,
		"summary_duration_ms", durationMS,
		"summary_segments", segments,
	)
}

func estimateProviderMessages(est *contextx.TokenEstimator, messages []provider.Message) int {
	if est == nil {
		return 0
	}
	total := 0
	for _, message := range messages {
		total += compactlib.EstimateMessage(est, message.Content, message.ReasoningContent)
		if message.Name != "" {
			total += est.Estimate(message.Name) + 1
		}
		for _, call := range message.ToolCalls {
			total += est.Estimate(call.Name) + est.Estimate(call.Arguments) + 4
		}
	}
	return total
}
