package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yurika0211/luckyagent-runtime/config"
	"github.com/yurika0211/luckyagent-runtime/contextx"
	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/sandbox"
	"github.com/yurika0211/luckyagent-runtime/session"
	"github.com/yurika0211/luckyagent-runtime/tool"
)

func TestCompactPrecomputePublishesOnce(t *testing.T) {
	// The old publish read nil, built a state, then wrote the pointer with
	// nothing in between. Two callers that both passed the nil check each
	// wrote their own state, and the second write discarded the first.
	// Yielding inside the publish hook opens that window on purpose. With
	// the pointer published under precomputeMu, the second caller blocks
	// until the first write is visible and reuses it.
	agent := &Agent{}
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	previous := compactPrecomputePublish
	t.Cleanup(func() { compactPrecomputePublish = previous })
	compactPrecomputePublish = func() {
		once.Do(func() { close(entered) })
		<-release
	}

	var wg sync.WaitGroup
	got := make([]*compactPrecomputeState, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			got[i] = agent.compactPrecompute()
		}(i)
	}
	<-entered
	close(release)
	wg.Wait()
	if got[0] == nil || got[1] == nil || got[0] != got[1] {
		t.Fatalf("concurrent first publish returned %p and %p", got[0], got[1])
	}
	if agent.precompute != got[0] {
		t.Fatal("published pointer is not the agent state")
	}
}

func TestPrecomputedCompactHitDoesNotCallModelAgain(t *testing.T) {
	agent := &Agent{}
	messages := []provider.Message{{Role: "user", Content: "read /tmp/notes/alpha.go:12"}}
	anchor := compactAnchor(messages)
	agent.compactPrecompute()
	agent.precompute.current["s"] = &precomputedCompact{
		anchor: anchor, model: "grok", summary: validCompactSummaryText(),
		evidence: compactEvidenceBlock(messages), source: "llm", tailLimit: 15000, ready: true, done: closedChan(),
	}
	summary, evidence, source, ok := agent.takePrecomputedCompact("s", anchor, "grok", 10, 15000)
	if !ok || !strings.Contains(source, "llm") || summary == "" || !strings.Contains(evidence, "/tmp/notes/alpha.go") {
		t.Fatalf("hit summary=%q evidence=%q source=%q ok=%v", summary, evidence, source, ok)
	}
}

func TestPrecomputedCompactMissFallsThrough(t *testing.T) {
	agent := &Agent{}
	_, _, _, ok := agent.takePrecomputedCompact("missing", "anchor", "grok", 1, 15000)
	if ok {
		t.Fatal("missing precompute was treated as a hit")
	}
}

func TestPrecomputeSkipsWhenMeasuredPromptIsOlderThanCache(t *testing.T) {
	agent := &Agent{}
	agent.recordMeasuredPromptUsage("s", &provider.TokenUsage{InputTokens: 10})
	agent.precompute.mu.Lock()
	agent.precompute.measuredAt["s"] = time.Now().Add(-6 * time.Minute)
	agent.precompute.mu.Unlock()
	agent.maybeStartCompactPrecompute(context.Background(), "s", "anchor", 100, 100, []provider.Message{{Role: "user", Content: "stay"}}, providerSnapshot{})
	if agent.precompute.current["s"] != nil {
		t.Fatal("stale measured prompt started a precompute")
	}
}

func TestPrecomputeMeasurementGatesStart(t *testing.T) {
	messages := []provider.Message{{Role: "user", Content: "stay"}}
	start := func(agent *Agent, id string) {
		agent.maybeStartCompactPrecompute(context.Background(), id, "anchor", 100, 100, messages, providerSnapshot{provider: &staticChatProvider{content: validCompactSummaryText()}, model: "grok"})
	}

	missing := &Agent{}
	start(missing, "missing")
	if missing.precompute != nil && missing.precompute.current["missing"] != nil {
		t.Fatal("missing measurement started a precompute")
	}

	stale := &Agent{}
	stale.recordMeasuredPromptUsage("stale", &provider.TokenUsage{InputTokens: 12})
	stale.precompute.mu.Lock()
	stale.precompute.measuredAt["stale"] = time.Now().Add(-6 * time.Minute)
	stale.precompute.mu.Unlock()
	start(stale, "stale")
	if stale.precompute.current["stale"] != nil {
		t.Fatal("expired measurement started a precompute")
	}

	fresh := &Agent{provider: &staticChatProvider{content: validCompactSummaryText()}, contextEst: contextx.NewTokenEstimator(4096)}
	fresh.recordMeasuredPromptUsage("fresh", &provider.TokenUsage{InputTokens: 20})
	start(fresh, "fresh")
	if fresh.precompute == nil || fresh.precompute.current["fresh"] == nil {
		t.Fatal("fresh measurement did not start a precompute")
	}
	fresh.waitPrecompute("fresh")
}

func TestPrecomputeUsesCurrentCacheLifetimeAndMargin(t *testing.T) {
	mgr, err := config.NewManagerWithDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p := &staticChatProvider{content: validCompactSummaryText()}
	a := &Agent{cfg: mgr, contextEst: contextx.NewTokenEstimator(4096)}
	messages := []provider.Message{{Role: "user", Content: "stay"}}
	start := func(id string, age time.Duration) bool {
		a.noteMeasuredPrompt(id, time.Now().Add(-age))
		a.maybeStartCompactPrecompute(t.Context(), id, "anchor", 100, 100, messages, providerSnapshot{provider: p, model: "grok"})
		a.waitPrecompute(id)
		state := a.compactPrecompute()
		state.mu.Lock()
		defer state.mu.Unlock()
		job := state.current[id]
		return job != nil && job.ready
	}
	set := func(key, value string) {
		t.Helper()
		if err := mgr.Set(key, value); err != nil {
			t.Fatal(err)
		}
	}

	if start("default-margin", 280*time.Second) {
		t.Fatal("default margin admitted a nearly expired measurement")
	}
	set("context.compact_cache_margin_seconds", "5")
	if !start("small-margin", 280*time.Second) {
		t.Fatal("smaller margin did not admit a nearly expired measurement")
	}
	if start("expired", 310*time.Second) {
		t.Fatal("smaller margin admitted an expired measurement")
	}

	set("context.compact_cache_lifetime_seconds", "360")
	if !start("live-lifetime-override", 310*time.Second) {
		t.Error("current lifetime override was ignored before another completed model round")
	}
	a.recordMeasuredPromptUsage("recorded", nil)
	set("context.compact_cache_lifetime_seconds", "0")
	if start("removed-lifetime-override", 310*time.Second) {
		t.Error("removed lifetime override still applied after config changed")
	}
}

func TestPrecomputeStopsAfterTwoFailures(t *testing.T) {
	p := &staticChatProvider{name: "fail", err: context.DeadlineExceeded}
	a := &Agent{provider: p, contextEst: contextx.NewTokenEstimator(4096)}
	a.noteMeasuredPrompt("s", time.Now())
	messages := []provider.Message{{Role: "user", Content: "again"}}
	for i := 1; i <= 3; i++ {
		a.maybeStartCompactPrecompute(t.Context(), "s", fmt.Sprintf("attempt-%d", i), 100, 100, messages, providerSnapshot{provider: p, model: "grok"})
		a.waitPrecompute("s")
		state := a.compactPrecompute()
		state.mu.Lock()
		failures, stopped, current := state.failures["s"], state.stopped["s"], state.current["s"]
		state.mu.Unlock()
		want := min(i, 2)
		if p.calls != want*compactSummaryMaxAttempts || failures != want || stopped != (i >= 2) || current != nil {
			t.Fatalf("round %d: calls=%d failures=%d stopped=%t published=%t", i, p.calls, failures, stopped, current != nil)
		}
	}
}

func TestCompactPrecomputeInFlightIsExclusiveAndCancelable(t *testing.T) {
	entered := make(chan struct{})
	p := &scriptedTurnProvider{block: true, entered: entered}
	a := &Agent{provider: p, contextEst: contextx.NewTokenEstimator(4096)}
	a.noteMeasuredPrompt("s", time.Now())
	start := func(input string) {
		messages := []provider.Message{{Role: "user", Content: input}}
		a.maybeStartCompactPrecompute(t.Context(), "s", compactAnchor(messages), 100, 100, messages, providerSnapshot{provider: p, model: "grok"})
	}
	start("initial")
	defer a.invalidatePrecomputedCompact("s", "")
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("background provider did not start")
	}
	job := precomputedJobOf(a, "s")
	start("new anchor")
	if precomputedJobOf(a, "s") != job {
		t.Fatal("replaced a running request")
	}
	a.invalidatePrecomputedCompact("s", "")
	select {
	case <-job.done:
	case <-time.After(3 * time.Second):
		t.Fatal("discarded request still active")
	}
	if p.calls != 1 || a.precompute.failures["s"] != 0 || precomputedJobOf(a, "s") != nil {
		t.Fatal("invalidated job retried, counted as a failure, or published")
	}
}

func TestCompactProviderBreakerWithLocalBoundaries(t *testing.T) {
	a, sess, _ := compactBenefitHarness(t, "first")
	cfg := a.cfg.Get()
	cfg.Context.AutoCompact = true
	cfg.Context.AutoCompactMinMessages = 1
	cfg.Context.AutoCompactThreshold = 0.01
	cfg.Context.AutoCompactTargetRatio = 0.009
	cfg.Context.AutoCompactRetainTurns = 1
	cfg.Context.AutoCompactCooldownTurns = 1
	cfg.Context.AutoCompactReservedSummaryTokens = 1
	a.cfg.SetConfig(cfg)
	p := &staticChatProvider{name: "fail", err: context.DeadlineExceeded}
	snap := providerSnapshot{provider: p, model: "grok"}
	for i := 1; i <= maxAutoCompactFailures+1; i++ {
		sess.AddMessage("user", strings.Repeat("fix the ledger checks ", 400))
		sess.AddMessage("assistant", "reviewed")
		sess.AddMessage("user", "next")
		var phase string
		a.maybeAutoCompactSessionWithProvider(t.Context(), sess, "continue", false, snap, func(event CompactProgress) { phase = event.Phase })
		if i <= maxAutoCompactFailures && phase != "degraded" {
			t.Errorf("round %d: phase=%q, want degraded", i, phase)
		}
		if want := min(i, maxAutoCompactFailures) * compactSummaryMaxAttempts; p.calls != want {
			t.Fatalf("round %d: calls=%d, want %d", i, p.calls, want)
		}
	}
	// The normal skipped-auto branch must not start background work either.
	a.recordMeasuredPromptUsage(sess.ID, nil)
	a.maybeAutoCompactSessionWithProvider(t.Context(), sess, strings.Repeat("x", 320000), false, snap, nil)
	a.waitPrecompute(sess.ID)
	if p.calls != maxAutoCompactFailures*compactSummaryMaxAttempts {
		t.Fatalf("background offer bypassed provider breaker, calls=%d", p.calls)
	}
	// An explicit successful model request re-enables automatic compaction.
	sess.AddMessage("user", strings.Repeat("healthy again ", 400))
	sess.AddMessage("assistant", "ack")
	snap.provider = &staticChatProvider{name: "ok", content: compactSemanticSummary()}
	if _, err := a.compactSessionWithProvider(t.Context(), sess, "manual", CompactSessionOptions{TargetTailTokens: 10}, snap); err != nil {
		t.Fatal(err)
	}
	if a.autoCompactBlocked(sess.ID) {
		t.Fatal("successful model request did not rearm automatic compaction")
	}
}

func TestAutoCompactInlineLocalNoBenefitCoolsDown(t *testing.T) {
	a, sess, _ := compactBenefitHarness(t, "tiny")
	p := &staticChatProvider{name: "fail", err: context.DeadlineExceeded}
	snap := providerSnapshot{provider: p, model: "grok"}
	_, err := a.compactSessionWithProvider(t.Context(), sess, "auto", CompactSessionOptions{}, snap)
	if !errors.Is(err, ErrCompactNoBenefit) || p.calls != compactSummaryMaxAttempts || !a.autoCompactNoBenefitCooling(sess.ID) {
		t.Fatalf("err=%v calls=%d cooldown=%t", err, p.calls, a.autoCompactNoBenefitCooling(sess.ID))
	}
	if _, ok := sess.LatestCompactTrace(); ok {
		t.Fatal("no-benefit fallback wrote a boundary")
	}
}

func (a *Agent) waitPrecompute(sessionID string) {
	state := a.peekCompactPrecompute()
	if state == nil {
		return
	}
	state.mu.Lock()
	job := state.current[sessionID]
	state.mu.Unlock()
	if job != nil {
		<-job.done
	}
}

func TestCompactCutDoesNotLandOnToolResult(t *testing.T) {
	raw := []provider.Message{
		{Role: "user", Content: "inspect"},
		{Role: "assistant", Content: "reading", ToolCalls: []provider.ToolCall{{ID: "1", Name: "file_read"}}},
		{Role: "tool", Name: "file_read", Content: "File: /tmp/notes/alpha.go\nline 12"},
		{Role: "assistant", Content: "done"},
		{Role: "user", Content: "next"},
	}
	input, retained := selectCompactSegmentInput(raw, contextx.NewTokenEstimator(4096), 0, 20)
	if len(retained) == 0 || !compactCutIsExchange(retained) {
		t.Fatalf("cut retained=%#v input=%d", retained, len(input))
	}
	if retained[0].Role == "tool" {
		t.Fatal("cut landed on a tool result")
	}
}

func TestLocalCandidateNoBenefitSkipsCooldownAfterBenefitCheck(t *testing.T) {
	est := contextx.NewTokenEstimator(4096)
	sess := session.NewSession("local-benefit-cooldown", t.TempDir())
	sess.AddMessage("user", "note")
	sess.AddMessage("assistant", "ack")
	beforeMessages := sess.MessageCount()
	agent := &Agent{
		contextEst:          est,
		autoCompactFailures: map[string]int{},
		provider:            &staticChatProvider{name: "static", content: validCompactSummaryText()},
	}
	raw := sess.GetMessages()
	keep := agent.compactSettings().KeepTokens
	historyTokens := estimateProviderMessages(est, raw)
	if keep >= historyTokens && historyTokens > 1 {
		keep = historyTokens / 2
		if keep < 1 {
			keep = 1
		}
	}
	compactInput, retained := selectCompactSegmentInput(raw, est, 0, keep)
	if len(compactInput) == 0 {
		t.Fatal("fixture left nothing to compact")
	}
	summary := validCompactSummaryText() + "\n" + strings.Repeat("expanded local candidate ", 40)
	anchor := compactAnchor(compactInput)
	agent.compactPrecompute()
	agent.precompute.current[sess.ID] = &precomputedCompact{
		anchor:    anchor,
		model:     "grok",
		summary:   summary,
		evidence:  compactEvidenceBlock(compactInput),
		source:    "local",
		tailLimit: keep,
		ready:     true,
		done:      closedChan(),
	}
	failures := agent.autoCompactFailureCount(sess.ID)
	_, err := agent.compactSessionWithProvider(context.Background(), sess, "auto", CompactSessionOptions{}, providerSnapshot{provider: agent.provider, model: "grok"})
	if err == nil || !strings.Contains(err.Error(), "no-benefit") {
		t.Fatalf("local candidate after benefit check = %v", err)
	}
	if agent.autoCompactNoBenefitCooling(sess.ID) {
		t.Fatal("local candidate entered no-benefit cooldown after the benefit check")
	}
	if got := agent.autoCompactFailureCount(sess.ID); got != failures {
		t.Fatalf("failure count changed: %d -> %d", failures, got)
	}
	if _, ok := sess.LatestCompactTrace(); ok || sess.MessageCount() != beforeMessages {
		t.Fatalf("boundary written: messages %d -> %d", beforeMessages, sess.MessageCount())
	}
	if calls := agent.provider.(*staticChatProvider).calls; calls != 0 {
		t.Fatalf("benefit-check path called the model %d times", calls)
	}
	if estimateProviderMessages(est, retained) > keep {
		t.Fatalf("tail %d exceeds keep %d", estimateProviderMessages(est, retained), keep)
	}
}

func TestLocalExpansionDoesNotEnterCooldown(t *testing.T) {
	est := contextx.NewTokenEstimator(4096)
	messages := []provider.Message{{Role: "user", Content: "x"}}
	source := estimateProviderMessages(est, messages)
	summary := strings.Repeat("expanded local summary ", 40)
	if est.Estimate(summary) < source {
		t.Fatalf("fixture did not expand: source=%d summary=%d", source, est.Estimate(summary))
	}
	agent := &Agent{contextEst: est, autoCompactFailures: map[string]int{}}
	beforeCount := sessMessageCount(t)
	sess := beforeCount.sess
	sess.AddMessage("user", "x")
	sess.AddMessage("assistant", "ACK")
	failures := agent.autoCompactFailureCount(sess.ID)
	_, err := agent.compactSessionWithProvider(context.Background(), sess, "auto-degraded", CompactSessionOptions{ForceLocal: true}, providerSnapshot{})
	if err == nil || !strings.Contains(err.Error(), "no-benefit") {
		t.Fatalf("expanded local candidate error = %v", err)
	}
	if agent.autoCompactNoBenefitCooling(sess.ID) {
		t.Fatal("expanded local candidate entered no-benefit cooldown")
	}
	if got := agent.autoCompactFailureCount(sess.ID); got != failures {
		t.Fatalf("failure count changed: %d -> %d", failures, got)
	}
	if _, ok := sess.LatestCompactTrace(); ok || sess.MessageCount() != beforeCount.n+2 {
		t.Fatalf("boundary written: messages %d -> %d", beforeCount.n, sess.MessageCount())
	}
}

type countedSession struct {
	sess *session.Session
	n    int
}

func sessMessageCount(t *testing.T) countedSession {
	t.Helper()
	sess := session.NewSession("local-expand", t.TempDir())
	return countedSession{sess: sess, n: sess.MessageCount()}
}

func TestLocalExpansionIsRejected(t *testing.T) {
	if localCompactFits(100, 120) {
		t.Fatal("larger local summary was accepted")
	}
	if !localCompactFits(120, 40) {
		t.Fatal("smaller local summary was rejected")
	}
	err := compactNoBenefitError(56317, 58157)
	if err == nil || !strings.Contains(err.Error(), "no-benefit") {
		t.Fatalf("error = %v", err)
	}
}

func TestEvidenceBlockDoesNotRequireBodyToRepeatIdentifiers(t *testing.T) {
	messages := []provider.Message{{Role: "tool", Name: "file_read", Content: "File: /tmp/notes/alpha.go\nShowing from line 12, max 20 lines"}}
	evidence := compactEvidenceBlock(messages)
	summary := validCompactSummaryText()
	record := joinCompactRecord(summary, evidence)
	if missing := missingCompactIdentifiers(record, requiredCompactIdentifiers(messages)); len(missing) != 0 {
		t.Fatalf("evidence block still failed: %v", missing)
	}
	if missing := missingCompactIdentifiers(summary, requiredCompactIdentifiers(messages)); len(missing) == 0 {
		t.Fatal("summary without an evidence block was accepted")
	}
}

func closedChan() chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}

// A provider that streams without usage used to leave the measurement empty, so
// the precompute gate answered "no measurement" forever. A finished round is a
// measurement even when usage is nil.
func TestPrecomputeMeasurementWithoutUsage(t *testing.T) {
	agent := &Agent{}
	agent.recordUsageAndTTFT("s", nil, 0)

	agent.precompute.mu.Lock()
	measured, ok := agent.precompute.measuredAt["s"]
	agent.precompute.mu.Unlock()
	if !ok || measured.IsZero() {
		t.Fatal("a provider round without usage must still record a measurement")
	}
}

// Measurement is keyed by session, so one session cannot erase another's. The
// old code read a single shared field and the last writer won.
func TestPrecomputeMeasurementIsPerSession(t *testing.T) {
	agent := &Agent{}
	agent.recordUsageAndTTFT("a", &provider.TokenUsage{InputTokens: 5}, 0)
	agent.recordUsageAndTTFT("b", nil, 0)

	agent.precompute.mu.Lock()
	_, hasA := agent.precompute.measuredAt["a"]
	_, hasB := agent.precompute.measuredAt["b"]
	agent.precompute.mu.Unlock()
	if !hasA || !hasB {
		t.Fatalf("both sessions must keep their own measurement: a=%v b=%v", hasA, hasB)
	}

	agent.recordUsageAndTTFT("c", nil, 0)
	agent.precompute.mu.Lock()
	_, stillA := agent.precompute.measuredAt["a"]
	agent.precompute.mu.Unlock()
	if !stillA {
		t.Fatal("recording session c dropped session a's measurement")
	}
}

// Two finished rounds write different sessions at the same time. A barrier
// makes both writes overlap; each session must keep the timestamp its own
// round stored.
func TestPrecomputeMeasurementIsPerSessionConcurrent(t *testing.T) {
	agent := &Agent{}
	const sessions = 8
	var start sync.WaitGroup
	var done sync.WaitGroup
	start.Add(1)
	done.Add(sessions)
	written := make([]time.Time, sessions)
	for i := 0; i < sessions; i++ {
		i := i
		go func() {
			defer done.Done()
			start.Wait()
			at := time.Now().Add(time.Duration(i) * time.Millisecond)
			written[i] = at
			agent.noteMeasuredPrompt(fmt.Sprintf("session-%d", i), at)
		}()
	}
	start.Done()
	done.Wait()

	agent.precompute.mu.Lock()
	defer agent.precompute.mu.Unlock()
	if len(agent.precompute.measuredAt) != sessions {
		t.Fatalf("measured sessions = %d, want %d", len(agent.precompute.measuredAt), sessions)
	}
	for i := 0; i < sessions; i++ {
		got, ok := agent.precompute.measuredAt[fmt.Sprintf("session-%d", i)]
		if !ok || !got.Equal(written[i]) {
			t.Fatalf("session %d timestamp = %s, want %s (ok=%v)", i, got, written[i], ok)
		}
	}
}

var errTestSummaryCalledTwice = errors.New("summary model called although a precomputed summary was ready")

// End to end: a ready precomputed summary is swapped in by the real compaction
// entry point instead of calling the provider again.
func TestCompactSessionSwapsInPrecomputedSummary(t *testing.T) {
	sess := session.NewSession("compact-swap", t.TempDir())
	// The benefit gate compares the candidate (summary + evidence) against the
	// source segment. The evidence block copies every required identifier, and
	// those scale with distinct paths, so the fixture repeats ONE path in plain
	// prose: the source grows while the evidence stays one line.
	filler := strings.Repeat("Detailed background about the retry policy and the scheduler budget. ", 40)
	for i := 0; i < 10; i++ {
		sess.AddProviderMessage(provider.Message{Role: "user", Content: fmt.Sprintf("question %d: %s", i, filler)})
		sess.AddProviderMessage(provider.Message{Role: "assistant", Content: fmt.Sprintf("answer %d: %s", i, filler)})
	}
	// One identifier keeps the evidence block at a single line.
	sess.AddProviderMessage(provider.Message{Role: "user", Content: "also keep in mind /tmp/notes/alpha.go and nothing else"})

	agent := &Agent{}
	messages := sess.GetMessages()
	_, raw, _ := session.CompactSegments(messages)
	if len(raw) == 0 {
		t.Fatalf("no compactable messages: %+v", messages)
	}
	// The swap compares the anchor and tail of the compacted segment, not the
	// whole history, so build the fixture from the same selection the entry
	// point uses.
	est := contextx.NewTokenEstimator(4096)
	keepTokens := agent.compactSettings().KeepTokens
	const targetTail = 60
	if targetTail < keepTokens {
		keepTokens = targetTail
	}
	compactInput, retained := selectCompactSegmentInput(raw, est, 1, keepTokens)
	if len(compactInput) == 0 {
		t.Fatalf("fixture left no compactable input")
	}
	anchor := compactAnchor(compactInput)
	tailTokens := estimateProviderMessages(est, retained)
	// A provider that fails the test if it is called: the swap must not reach
	// the model at all.
	called := 0
	turnProvider := providerSnapshot{
		provider: &durableScriptProvider{chat: func(context.Context, []provider.Message) (*provider.Response, error) {
			called++
			return nil, errTestSummaryCalledTwice
		}},
		model: "grok",
	}
	model := compactModelName(agent.resolveCompactProvider(turnProvider))
	agent.compactPrecompute()
	agent.precompute.current[sess.ID] = &precomputedCompact{
		anchor: anchor, model: model, summary: validCompactSummaryText(),
		evidence: compactEvidenceBlock(compactInput), source: "llm", tailLimit: tailTokens, ready: true, done: closedChan(),
	}

	result, err := agent.compactSessionWithProvider(context.Background(), sess, "auto", CompactSessionOptions{RetainRecentTurns: 1, TargetTailTokens: targetTail}, turnProvider)

	// The swap itself is what this test proves: the provider was never called,
	// because generateCompactSummaryObserved is the only path that would call it.
	if called != 0 {
		t.Fatalf("a swapped-in summary must not call the model, calls=%d", called)
	}
	agent.precompute.mu.Lock()
	held := agent.precompute.current[sess.ID]
	agent.precompute.mu.Unlock()
	if held != nil {
		t.Fatal("the precomputed summary was not consumed by compaction")
	}
	// The benefit gate compares a next-turn baseline, not the source segment, so
	// this fixture's candidate can legitimately lose that comparison. Either
	// outcome is fine here; a model call would not be.
	if err != nil {
		if !errors.Is(err, ErrCompactNoBenefit) {
			t.Fatalf("unexpected compact error: %v", err)
		}
		if result != nil {
			t.Fatalf("a rejected compaction must not return a result: %+v", result)
		}
		return
	}
	if result == nil || !strings.Contains(result.SummarySource, "precomputed") {
		t.Fatalf("expected the precomputed summary to be swapped in, got %+v", result)
	}
}

// scriptedTurnProvider answers "你好" from the keyword path and fails, or
// blocks until the caller cancels, on every later turn.
type scriptedTurnProvider struct {
	mu      sync.Mutex
	content string
	err     error
	block   bool
	entered chan struct{}
	calls   int
}

func (p *scriptedTurnProvider) Name() string    { return "scripted-turn" }
func (p *scriptedTurnProvider) Validate() error { return nil }
func (p *scriptedTurnProvider) Chat(ctx context.Context, messages []provider.Message) (*provider.Response, error) {
	if isIntentClassifyCall(messages) {
		return &provider.Response{Content: `{"profile":"chat","confidence":0.9}`}, nil
	}
	p.mu.Lock()
	p.calls++
	content, err, block, entered := p.content, p.err, p.block, p.entered
	if block && entered != nil {
		p.entered = nil
	}
	p.mu.Unlock()
	if block {
		if entered != nil {
			close(entered)
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, err
	}
	return &provider.Response{Content: content}, nil
}
func (p *scriptedTurnProvider) ChatStream(context.Context, []provider.Message) (<-chan provider.StreamChunk, error) {
	return nil, fmt.Errorf("unexpected ChatStream")
}

func measurementTestAgent(t *testing.T, prov provider.Provider) (*Agent, *session.Session) {
	t.Helper()
	sessions, err := session.NewManager(t.TempDir())
	if err != nil {
		t.Fatalf("session manager: %v", err)
	}
	cfg, err := config.NewManagerWithDir(t.TempDir())
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	registry := tool.NewRegistry()
	manager, err := sandbox.NewManager(t.TempDir())
	if err != nil {
		t.Fatalf("sandbox manager: %v", err)
	}
	sess := sessions.New()
	return &Agent{
		provider:   prov,
		sessions:   sessions,
		tools:      registry,
		gateway:    tool.NewGateway(registry),
		cfg:        cfg,
		contextEst: contextx.NewTokenEstimator(4096),
		contextWin: contextx.NewContextWindow(contextx.WindowConfig{MaxTokens: 8000, ReservedTokens: 512}),
		sandbox:    manager,
	}, sess
}

func measuredAtOf(agent *Agent, sessionID string) (time.Time, bool) {
	agent.precompute.mu.Lock()
	defer agent.precompute.mu.Unlock()
	got, ok := agent.precompute.measuredAt[sessionID]
	return got, ok
}

// A finished ChatWithSession records a completion timestamp. A later provider
// error and a later cancelled ChatWithSession must leave that timestamp as it
// was. The test does not write or delete the measurement map itself.
func TestMeasurementRecordsCompletionTimeNotTokens(t *testing.T) {
	prov := &scriptedTurnProvider{content: "hello back"}
	agent, sess := measurementTestAgent(t, prov)
	if err := agent.sandbox.Set(sandbox.ModeDev); err != nil {
		t.Fatalf("authorize dev: %v", err)
	}

	before := time.Now()
	if _, err := agent.ChatWithSession(context.Background(), sess.ID, "你好"); err != nil {
		t.Fatalf("successful chat: %v", err)
	}
	got, ok := measuredAtOf(agent, sess.ID)
	if !ok || got.Before(before) || got.After(time.Now().Add(time.Second)) {
		t.Fatalf("finished chat did not record a completion time: %s ok=%v", got, ok)
	}

	prov.mu.Lock()
	prov.err = errors.New("model rejected the request")
	prov.mu.Unlock()
	if _, err := agent.ChatWithSession(context.Background(), sess.ID, "你好"); err == nil {
		t.Fatal("model error was swallowed")
	}
	afterErr, ok := measuredAtOf(agent, sess.ID)
	if !ok || !afterErr.Equal(got) {
		t.Fatalf("model error refreshed measurement: before=%s after=%s", got, afterErr)
	}

	entered := make(chan struct{})
	prov.mu.Lock()
	prov.err = nil
	prov.block = true
	prov.entered = entered
	prov.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = agent.ChatWithSession(ctx, sess.ID, "你好")
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("blocking chat call never reached provider")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled chat did not return")
	}
	afterCancel, ok := measuredAtOf(agent, sess.ID)
	if !ok || !afterCancel.Equal(got) {
		t.Fatalf("cancelled chat refreshed measurement: before=%s after=%s", got, afterCancel)
	}
	if _, empty := measuredAtOf(agent, ""); empty {
		t.Fatal("empty session id was recorded")
	}
}

func TestPrecomputedSummaryCommitsAndShrinksTheNextRequest(t *testing.T) {
	a, sess, prov := compactBenefitHarness(t, strings.Repeat("unique ledger fact ", 800))
	prov.summary = validCompactSummaryText()
	messages := sess.GetMessages()
	est := a.contextEst
	_, raw, _ := session.CompactSegments(messages)
	keepTokens := a.compactSettings().KeepTokens
	historyTokens := estimateProviderMessages(est, raw)
	if keepTokens >= historyTokens && historyTokens > 1 {
		keepTokens = historyTokens / 2
	}
	compactInput, retained := selectCompactSegmentInput(raw, est, 0, keepTokens)
	if len(compactInput) == 0 {
		t.Fatal("fixture left no compactable input")
	}
	turnProvider := a.baseProviderSnapshot()
	model := compactModelName(a.resolveCompactProvider(turnProvider))
	a.compactPrecompute()
	a.precompute.current[sess.ID] = &precomputedCompact{
		anchor: compactAnchor(compactInput), model: model, summary: validCompactSummaryText(),
		evidence: compactEvidenceBlock(compactInput), source: "llm",
		tailLimit: estimateProviderMessages(est, retained), ready: true, done: closedChan(),
	}
	result, err := a.compactSessionWithProvider(context.Background(), sess, "auto", CompactSessionOptions{}, turnProvider)
	if err != nil {
		t.Fatalf("beneficial precomputed compact must commit, not stop at cache consumption: %v", err)
	}
	if result == nil || !strings.Contains(result.SummarySource, "precomputed") || result.PostTokenEstimate >= result.PreTokenEstimate || result.PreTokenEstimate == 0 {
		t.Fatalf("commit result = %+v", result)
	}
	afterMessages := sess.GetMessages()
	if _, _, _, hadBoundary := session.MessagesAfterLastCompactBoundary(afterMessages); !hadBoundary {
		t.Fatal("session has no compact boundary")
	}
	if !strings.Contains(messagesToTestText(afterMessages), "Current user goal:") {
		t.Fatal("committed summary is not in the session the next request reads")
	}
}

// #528: one turn starts the background precompute, the provider generates the
// summary, the cache holds it, and a later compact consumes that cache and
// commits a boundary. Planting a ready cache is a different test. Consuming
// the cache without a boundary is not a pass.
func TestPrecomputeLifecycleGeneratesCachesConsumesAndCommits(t *testing.T) {
	a, sess, prov := compactBenefitHarness(t, strings.Repeat("unique ledger fact ", 800))
	prov.summary = validCompactSummaryText()
	a.activeModel = "grok"
	messages := sess.GetMessages()
	_, raw, _ := session.CompactSegments(messages)
	if len(raw) == 0 {
		t.Fatal("fixture left no compactable history")
	}
	a.noteMeasuredPrompt(sess.ID, time.Now())
	turnProvider := a.baseProviderSnapshot()
	ceiling := estimateProviderMessages(a.contextEst, raw)
	if ceiling < 2 {
		ceiling = 2
	}
	callsBefore := prov.calls.Load()
	a.maybeStartCompactPrecompute(context.Background(), sess.ID, compactAnchor(raw), ceiling, ceiling, raw, turnProvider)

	deadline := time.Now().Add(5 * time.Second)
	var job *precomputedCompact
	for time.Now().Before(deadline) {
		a.precompute.mu.Lock()
		job = a.precompute.current[sess.ID]
		a.precompute.mu.Unlock()
		if job != nil {
			select {
			case <-job.done:
				deadline = time.Time{}
			default:
				time.Sleep(10 * time.Millisecond)
			}
		} else {
			time.Sleep(10 * time.Millisecond)
		}
		if deadline.IsZero() {
			break
		}
	}
	if job == nil {
		t.Fatal("background precompute never stored a job")
	}
	select {
	case <-job.done:
	default:
		t.Fatal("background precompute did not finish")
	}
	if prov.calls.Load() <= callsBefore {
		t.Fatal("background precompute did not call the summary model")
	}
	a.precompute.mu.Lock()
	ready := job.ready && job.err == nil && job.summary != ""
	a.precompute.mu.Unlock()
	if !ready {
		t.Fatalf("generated summary was not cached ready: err=%v", job.err)
	}

	// The next turn must stay outside the range the background job saw.
	sess.AddMessage("user", "Continue reviewing the ledger.")
	cachedCalls := prov.calls.Load()
	result, err := a.compactSessionWithProvider(context.Background(), sess, "auto", CompactSessionOptions{RetainRecentTurns: 1}, turnProvider)
	if err != nil {
		t.Fatalf("lifecycle compact must commit: %v", err)
	}
	if result == nil || !strings.Contains(result.SummarySource, "precomputed") || result.PostTokenEstimate >= result.PreTokenEstimate || result.PreTokenEstimate == 0 {
		t.Fatalf("commit result = %+v", result)
	}
	if result.DroppedMessages != len(raw) || result.RetainedMessages != 1 || prov.calls.Load() != cachedCalls {
		t.Fatalf("expected the cached range and one retained turn without a second provider call: %+v", result)
	}
	a.precompute.mu.Lock()
	held := a.precompute.current[sess.ID]
	a.precompute.mu.Unlock()
	if held != nil {
		t.Fatal("commit left the precomputed summary in the cache")
	}
	afterMessages := sess.GetMessages()
	if _, _, _, hadBoundary := session.MessagesAfterLastCompactBoundary(afterMessages); !hadBoundary {
		t.Fatal("cache consumption did not commit a compact boundary")
	}
	if !strings.Contains(messagesToTestText(afterMessages), "Current user goal:") {
		t.Fatal("committed summary is not in the session the next request reads")
	}
}

func precomputedJobOf(agent *Agent, sessionID string) *precomputedCompact {
	if agent == nil || agent.precompute == nil {
		return nil
	}
	agent.precompute.mu.Lock()
	defer agent.precompute.mu.Unlock()
	return agent.precompute.current[sessionID]
}

func mustSession(t *testing.T, dir, id string) *session.Session {
	t.Helper()
	sess := session.NewSession(id, dir)
	if err := sess.AddProviderMessageWithError(provider.Message{Role: "user", Content: "stay"}); err != nil {
		t.Fatal(err)
	}
	return sess
}

func TestTurnFinishWithoutUsageMeasuresThatSession(t *testing.T) {
	// Ceiling 128000 keeps the default lead of 60000, because half the ceiling
	// is larger. Start requires estimated >= ceiling-lead, which is 68000.
	// 1000 stays below that window. 68000 is inside it.
	const ceiling = 128000
	agent := &Agent{
		provider:   &scriptedTurnProvider{content: validCompactSummaryText()},
		contextEst: contextx.NewTokenEstimator(ceiling),
		contextWin: contextx.NewContextWindow(contextx.WindowConfig{MaxTokens: ceiling, Strategy: contextx.TrimLowPriority}),
	}
	dir := t.TempDir()
	sessA := mustSession(t, dir, "sess-a")
	sessB := mustSession(t, dir, "sess-b")
	defer func() {
		agent.waitPrecompute(sessA.ID)
		agent.waitPrecompute(sessB.ID)
	}()
	snap := providerSnapshot{provider: agent.provider, model: "grok"}
	transcript := func(sess *session.Session) []provider.Message {
		t.Helper()
		raw, _, _, _ := session.MessagesAfterLastCompactBoundary(sess.GetMessages())
		return raw
	}

	agent.recordUsageAndTTFT("", nil, 0)
	agent.maybeOfferCompactPrecompute(context.Background(), sessA, "stay", false, snap)
	if precomputedJobOf(agent, sessA.ID) != nil {
		t.Fatal("a turn that never finished started precompute")
	}

	finish := func(sess *session.Session) {
		events := make(chan ChatEvent, 4)
		agent.finalizeStreamWithUsage(events, sess, UserTurnInput{}, "answer", "", nil)
		<-events
	}

	finish(sessA)
	finish(sessB)
	agent.recordUsageAndTTFT("", nil, 0)
	agent.recordUsageAndTTFT("", &provider.TokenUsage{}, 0)

	belowText := strings.Repeat("x", 1000)
	belowEstimate := estimateProviderMessages(agent.contextEst, append(append([]provider.Message{}, transcript(sessA)...), provider.Message{Role: "user", Content: belowText}))
	if belowEstimate >= ceiling-60000 {
		t.Fatalf("below-window text estimated %d, which is inside the lead", belowEstimate)
	}
	agent.maybeOfferCompactPrecompute(context.Background(), sessA, belowText, false, snap)
	if precomputedJobOf(agent, sessA.ID) != nil {
		t.Fatal("a measured session below the lead window started precompute")
	}

	insideText := strings.Repeat("x", 68000*4)
	insideEstimate := estimateProviderMessages(agent.contextEst, append(append([]provider.Message{}, transcript(sessA)...), provider.Message{Role: "user", Content: insideText}))
	if insideEstimate < ceiling-60000 {
		t.Fatalf("inside-window text estimated %d, which is below the lead", insideEstimate)
	}
	agent.maybeOfferCompactPrecompute(context.Background(), sessA, insideText, false, snap)
	agent.maybeOfferCompactPrecompute(context.Background(), sessB, insideText, false, snap)
	jobA := precomputedJobOf(agent, sessA.ID)
	jobB := precomputedJobOf(agent, sessB.ID)
	if jobA == nil || jobB == nil {
		t.Fatal("finishing two sessions without usage did not measure both")
	}
	if jobA.anchor != compactAnchor(transcript(sessA)) || jobB.anchor != compactAnchor(transcript(sessB)) {
		t.Fatal("precompute did not keep the session transcript anchor")
	}
	sessC := mustSession(t, dir, "sess-c")
	agent.maybeOfferCompactPrecompute(context.Background(), sessC, insideText, false, snap)
	if precomputedJobOf(agent, sessC.ID) != nil {
		t.Fatal("a session that did not finish was measured by the other session")
	}
}

func TestLoopRuntimeRecordsMeasurementWithoutUsage(t *testing.T) {
	agent := &Agent{
		provider:   &scriptedTurnProvider{content: validCompactSummaryText()},
		contextEst: contextx.NewTokenEstimator(4096),
	}
	runtime := newAgentLoopRuntime(agent)
	messages := []provider.Message{{Role: "user", Content: "stay"}}
	snap := providerSnapshot{provider: agent.provider, model: "grok"}

	recordRuntimeUsage(runtime, "loop-session", &LoopResult{}, false)
	agent.maybeStartCompactPrecompute(context.Background(), "loop-session", "anchor", 100, 100, messages, snap)
	if precomputedJobOf(agent, "loop-session") != nil {
		t.Fatal("incomplete loop runtime usage recorded a measurement")
	}

	recordRuntimeUsage(runtime, "loop-session", &LoopResult{}, true)
	agent.maybeStartCompactPrecompute(context.Background(), "loop-session", "anchor", 100, 100, messages, snap)
	defer agent.waitPrecompute("loop-session")
	if precomputedJobOf(agent, "loop-session") == nil {
		t.Fatal("loop end with nil usage did not record this session")
	}
	agent.maybeStartCompactPrecompute(context.Background(), "other", "anchor", 100, 100, messages, snap)
	if precomputedJobOf(agent, "other") != nil {
		t.Fatal("loop measurement was stored on another session")
	}
}

type concurrentCompactProvider struct {
	content string
	calls   atomic.Int64
}

func (p *concurrentCompactProvider) Name() string { return "concurrent-compact" }

func (p *concurrentCompactProvider) Chat(ctx context.Context, messages []provider.Message) (*provider.Response, error) {
	p.calls.Add(1)
	return &provider.Response{Content: p.content}, nil
}

func (p *concurrentCompactProvider) ChatStream(ctx context.Context, messages []provider.Message) (<-chan provider.StreamChunk, error) {
	return nil, fmt.Errorf("unexpected ChatStream call")
}

func (p *concurrentCompactProvider) Validate() error { return nil }

func TestCompactPrecomputeConcurrentInitAndTake(t *testing.T) {
	agent := &Agent{
		provider:   &concurrentCompactProvider{content: validCompactSummaryText()},
		contextEst: contextx.NewTokenEstimator(4096),
	}
	messages := []provider.Message{{Role: "user", Content: "concurrent"}}
	anchor := compactAnchor(messages)

	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	previous := compactPrecomputePublish
	t.Cleanup(func() { compactPrecomputePublish = previous })
	compactPrecomputePublish = func() {
		once.Do(func() { close(entered) })
		<-release
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		agent.noteMeasuredPrompt("s1", time.Now())
	}()

	<-entered
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			<-start
			agent.takePrecomputedCompact("s1", anchor, "grok", 10, 15000)
			agent.waitPrecompute("s1")
			agent.noteMeasuredPrompt("s1", time.Now())
		}(i)
	}
	close(start)
	// Give the concurrent readers/writers a moment to contend on precomputeMu
	// while the first publish is still paused.
	time.Sleep(10 * time.Millisecond)
	close(release)
	wg.Wait()
}

func TestCompactPrecomputeConcurrentLifecycle(t *testing.T) {
	agent := &Agent{
		provider:   &concurrentCompactProvider{content: validCompactSummaryText()},
		contextEst: contextx.NewTokenEstimator(4096),
	}
	messages := []provider.Message{{Role: "user", Content: "read /tmp/notes/alpha.go:12"}}
	snap := providerSnapshot{provider: agent.provider, model: "grok"}
	anchor := compactAnchor(messages)

	var wg sync.WaitGroup
	const workers = 8
	const iters = 25
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			sid := "s"
			if id%2 == 1 {
				sid = "s2"
			}
			for i := 0; i < iters; i++ {
				agent.noteMeasuredPrompt(sid, time.Now())
				agent.maybeStartCompactPrecompute(context.Background(), sid, anchor, 100, 100, messages, snap)
				agent.takePrecomputedCompact(sid, anchor, "grok", 10, 15000)
				agent.waitPrecompute(sid)
				if i%5 == 0 {
					agent.invalidatePrecomputedCompact(sid, "test")
				}
			}
		}(w)
	}
	wg.Wait()
}

func TestPrecomputeAutoOfferMatchesRetainedTurns(t *testing.T) {
	body := strings.Repeat("synthetic ledger note ", 350)
	a, sess, prov := compactBenefitHarness(t, body)
	prov.summary = validCompactSummaryText()
	a.activeModel = "grok"
	for i := 1; i < 8; i++ {
		sess.AddMessage("user", body)
		sess.AddMessage("assistant", "ledger reviewed")
	}
	n := estimateProviderMessages(a.contextEst, sess.GetMessages())
	a.contextWin = contextx.NewContextWindow(contextx.WindowConfig{MaxTokens: n * 17 / 10, ReservedTokens: 100})
	cfg := a.cfg.Get()
	cfg.Context.AutoCompact = true
	cfg.Context.AutoCompactThreshold = .70
	cfg.Context.AutoCompactTargetRatio = .5
	cfg.Context.AutoCompactRetainTurns = 4
	cfg.Context.AutoCompactReservedSummaryTokens = 64
	cfg.Context.AutoCompactMinMessages = 1
	a.cfg.SetConfig(cfg)
	a.recordUsageAndTTFT(sess.ID, nil, 0)
	snap := a.baseProviderSnapshot()
	const next = "review one more"
	a.maybeAutoCompactSessionWithProvider(t.Context(), sess, next, false, snap, nil)
	job := precomputedJobOf(a, sess.ID)
	if job == nil {
		t.Fatalf("no precompute, history=%d ceiling=%d calls=%d", n, a.contextInputLimit(), prov.calls.Load())
	}
	select {
	case <-job.done:
	case <-time.After(5 * time.Second):
		t.Fatal("precompute timeout")
	}
	if !job.ready {
		t.Fatalf("precompute unavailable: %v", job.err)
	}
	calls := prov.calls.Load()
	if calls == 0 {
		t.Fatal("expected a background summary request")
	}
	sess.AddMessage("user", next)
	// A longer answer pushes the next request over the threshold without
	// changing which four user turns fit in the retained tail.
	list := strings.Repeat(body, 2) + "1. Read\n2. Test\n3. Report\n4. Check\n5. Verify cobalt\n6. Close"
	sess.AddMessage("assistant", list)
	a.maybeAutoCompactSessionWithProvider(t.Context(), sess, "请做第五点", false, snap, nil)
	segs, raw, covered := session.CompactSegments(sess.GetMessages())
	if len(segs) != 1 || covered != 10 || len(raw) != 8 || raw[len(raw)-1].Content != list {
		t.Fatalf("segments=%d covered=%d raw=%d calls=%d", len(segs), covered, len(raw), prov.calls.Load())
	}
	if prov.calls.Load() != calls {
		t.Fatalf("precomputed prefix missed: summarizer calls %d -> %d", calls, prov.calls.Load())
	}
}
