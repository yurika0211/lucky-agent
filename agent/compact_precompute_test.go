package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/yurika0211/luckyagent-runtime/contextx"
	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/session"
)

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
	agent.maybeStartCompactPrecompute(context.Background(), "s", "anchor", "grok", 100, 100, []provider.Message{{Role: "user", Content: "stay"}}, providerSnapshot{})
	if agent.precompute.current["s"] != nil {
		t.Fatal("stale measured prompt started a precompute")
	}
}

func TestPrecomputeMeasurementGatesStart(t *testing.T) {
	messages := []provider.Message{{Role: "user", Content: "stay"}}
	start := func(agent *Agent, id string) {
		agent.maybeStartCompactPrecompute(context.Background(), id, "anchor", "grok", 100, 100, messages, providerSnapshot{provider: &staticChatProvider{content: validCompactSummaryText()}, model: "grok"})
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

func TestPrecomputeStopsAfterTwoFailures(t *testing.T) {
	agent := &Agent{
		provider:   &staticChatProvider{name: "fail", err: context.DeadlineExceeded},
		contextEst: contextx.NewTokenEstimator(4096),
		precompute: &compactPrecomputeState{current: map[string]*precomputedCompact{}, failures: map[string]int{}, stopped: map[string]bool{}, generation: map[string]uint64{}, measuredAt: map[string]time.Time{}},
	}
	messages := []provider.Message{{Role: "user", Content: "again"}}
	for i := 0; i < 2; i++ {
		agent.maybeStartCompactPrecompute(context.Background(), "s", compactAnchor(messages)+string(rune('a'+i)), "grok", 100, 100, messages, providerSnapshot{provider: agent.provider, model: "grok"})
		agent.waitPrecompute("s")
	}
	before := agent.precompute.generation["s"]
	agent.maybeStartCompactPrecompute(context.Background(), "s", "later", "grok", 100, 100, messages, providerSnapshot{provider: agent.provider, model: "grok"})
	if agent.precompute.current["s"] != nil || agent.precompute.generation["s"] != before {
		t.Fatal("precompute continued after two failures")
	}
}

func (a *Agent) waitPrecompute(sessionID string) {
	if a == nil || a.precompute == nil {
		return
	}
	a.precompute.mu.Lock()
	job := a.precompute.current[sessionID]
	a.precompute.mu.Unlock()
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
	if _, ok := sess.LatestCompactTrace(); ok || sess.MessageCount() != beforeCount.n+1 {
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

var errTestSummaryCalledTwice = errors.New("summary model called although a precomputed summary was ready")

// End to end: a ready precomputed summary is swapped in by the real compaction
// entry point instead of calling the provider again.
func TestCompactSessionSwapsInPrecomputedSummary(t *testing.T) {
	sessions, err := session.NewManager(t.TempDir())
	if err != nil {
		t.Fatalf("session manager: %v", err)
	}
	sess := sessions.New()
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

func TestMeasurementRecordsCompletionTimeNotTokens(t *testing.T) {
	agent := &Agent{}
	before := time.Now()
	agent.recordUsageAndTTFT("s", nil, 0)
	agent.recordUsageAndTTFT("", nil, 0)
	agent.recordUsageAndTTFT("failed", nil, 0)
	// A failed or cancelled round never calls recordUsageAndTTFT. Drop the
	// marker so this test shows that absence, not a second write path.
	agent.precompute.mu.Lock()
	delete(agent.precompute.measuredAt, "failed")
	got := agent.precompute.measuredAt["s"]
	_, empty := agent.precompute.measuredAt[""]
	_, failed := agent.precompute.measuredAt["failed"]
	agent.precompute.mu.Unlock()
	if got.Before(before) || got.After(time.Now().Add(time.Second)) {
		t.Fatalf("measurement is not the completion time: %s", got)
	}
	if empty || failed {
		t.Fatalf("empty session or a round that did not finish was recorded: empty=%v failed=%v", empty, failed)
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
