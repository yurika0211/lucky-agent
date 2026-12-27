package agent

import (
	"context"
	"encoding/json"
	"github.com/yurika0211/luckyagent-runtime/turn"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/yurika0211/luckyagent-runtime/config"
	"github.com/yurika0211/luckyagent-runtime/metrics"
	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/session"
)

func TestReconcileUsageOverlappingViews(t *testing.T) {
	const id = "example-session"
	step := func(n int, part string) UsageSample {
		return AssistantUsage(id, provider.Message{Role: "assistant", RunID: "a", Usage: &provider.TokenUsage{TotalTokens: n}, ToolCalls: []provider.ToolCall{{ID: part}}})
	}
	d1, d2 := step(100, "a1"), step(200, "a2")
	u := &provider.TokenUsage{Model: "same", InputTokens: 240, OutputTokens: 50, CachedInputTokens: 90, TotalTokens: 300}
	final := AssistantUsage(id, provider.Message{Role: "assistant", RunID: "a", Usage: u})
	event := ChatEvent{Type: ChatEventDone, UsageKey: final.Key, Usage: u}
	ledger := LedgerUsage(metrics.UsageRecord{ID: final.Key, PromptTokens: 240, CompletionTokens: 50, CachedTokens: 90, TotalTokens: 300})
	samples := []UsageSample{d1, d2, final, event.CompletionUsage(), ledger, event.CompletionUsage()}
	first := ReconcileUsage(samples...)
	if first.Runs != 1 || first.Replays != 3 || first.Confirmed.TotalTokens != 300 || first.Confirmed.CachedInputTokens != 90 || first.Unattributed != 10 || first.ReasoningTokens != nil {
		t.Fatalf("unexpected first run %+v", first)
	}
	second := AssistantUsage(id, provider.Message{Role: "assistant", RunID: "b", Usage: u})
	compact := CompactUsage(id, session.CompactMetadata{ID: "s1", PreTokenEstimate: 4000, PostTokenEstimate: 1000, SummaryTokens: 25, SummaryUsage: &provider.TokenUsage{TotalTokens: 45}, SummaryUsageComplete: true})
	legacy := AssistantUsage(id, provider.Message{Role: "assistant", Usage: u})
	both := ReconcileUsage(append(samples, second, compact, compact, legacy)...)
	if both.Runs != 2 || both.Confirmed.TotalTokens != 600 || both.Independent.TotalTokens != 45 || both.Unassigned != 1 || both.Replays != 4 {
		t.Fatal(both)
	}
	encoded, _ := json.Marshal(both)
	if strings.Contains(string(encoded), id) || !strings.Contains(string(encoded), `"reasoning_tokens":null`) {
		t.Fatal("unsafe or incomplete export")
	}
	t.Logf("first=%d replay=%d independent_runs=%d compact=%d unknown=%d", first.Confirmed.TotalTokens, first.Replays, both.Confirmed.TotalTokens, both.Independent.TotalTokens, both.Unassigned)
}

func TestReconcileIncompleteUsage(t *testing.T) {
	step := AssistantUsage("s", provider.Message{Role: "assistant", RunID: "r", Usage: &provider.TokenUsage{TotalTokens: 100}, ToolCalls: []provider.ToolCall{{ID: "1"}}})
	partial := ReconcileUsage(step, step)
	if partial.Partial.TotalTokens != 100 || partial.Runs != 0 || partial.Incomplete != 1 {
		t.Fatal(partial)
	}
	a := UsageSample{Key: step.Key, Tokens: &provider.TokenUsage{TotalTokens: 200}, Scope: UsageRun, Incomplete: true}
	if x := ReconcileUsage(step, a); x.Partial.TotalTokens != 200 || x.Incomplete != 1 || x.Confirmed.TotalTokens != 0 {
		t.Fatal(x)
	}
	a.Incomplete = false
	b := a
	b.Tokens = &provider.TokenUsage{TotalTokens: 300}
	if x := ReconcileUsage(a, b); x.Conflicts != 1 || x.Runs != 0 || x.Partial.TotalTokens != 0 {
		t.Fatal(x)
	}
	unknown := LedgerUsage(metrics.UsageRecord{ID: "anonymous", TotalTokens: 300})
	if unknown.Scope != UsageUnknown || ReconcileUsage(unknown).Unassigned != 1 {
		t.Fatal(unknown)
	}
	c := CompactUsage("s", session.CompactMetadata{ID: "c", SummaryTokens: 9, PreTokenEstimate: 200})
	if x := ReconcileUsage(c); x.Incomplete != 1 || x.Independent.TotalTokens != 0 {
		t.Fatal(x)
	}
}

func TestRunUsageReplayParallelChildrenAndReopen(t *testing.T) {
	cfg, err := config.NewManagerWithDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a := &Agent{cfg: cfg}
	u := &provider.TokenUsage{InputTokens: 220, OutputTokens: 80, TotalTokens: 300}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		for _, s := range []string{"parent", "child"} {
			wg.Add(1)
			go func() { defer wg.Done(); a.recordTurnUsage(s, usageKey(runKeyPrefix, s, "shared"), u, 0, false) }()
		}
	}
	wg.Wait()
	if x := a.UsageInsights(metrics.UsageInsightsQuery{}).Totals; x.Requests != 2 || x.TotalTokens != 600 {
		t.Fatal(x)
	}
	if n := a.executionMetrics().prompt.Load(); n != 440 {
		t.Fatalf("prompt metrics=%d", n)
	}
	// Simulate one normal rotation before restarting. The fixture has no live writer.
	path := filepath.Join(cfg.HomeDir(), "metrics", "usage.jsonl")
	if err := os.Rename(path, path+".1"); err != nil {
		t.Fatal(err)
	}
	b := &Agent{cfg: cfg}
	b.recordTurnUsage("parent", usageKey(runKeyPrefix, "parent", "shared"), u, 0, false)
	if x := b.UsageInsights(metrics.UsageInsightsQuery{}).Totals; x.Requests != 2 || x.TotalTokens != 600 {
		t.Fatal(x)
	}
	b.recordTurnUsage("parent", usageKey(runKeyPrefix, "parent", "next"), u, 0, false)
	if x := b.UsageInsights(metrics.UsageInsightsQuery{}).Totals; x.Requests != 3 || x.TotalTokens != 900 {
		t.Fatal(x)
	}
}

func TestDurableUsageReplaysVerifiedCheckpointOnce(t *testing.T) {
	a, sess, q, _, cfg := durableHarness(t, pendingCheckpoint())
	if _, err := cfg.Execution.BeginOperation(turn.DurableOperation{ID: "step-1-1", Name: "perform_operation", Arguments: "{}"}); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Execution.FinishOperation("step-1-1", "receipt", false, nil); err != nil {
		t.Fatal(err)
	}
	q = resumeDurableQueue(t, q, &cfg)
	a.provider = &durableScriptProvider{chat: func(_ context.Context, msgs []provider.Message) (*provider.Response, error) {
		if strings.HasPrefix(msgs[0].Content, "Review whether") {
			return &provider.Response{Content: verifiedAssessment, TokensUsed: 20}, nil
		}
		return &provider.Response{Content: "operation confirmed", TokensUsed: 300}, nil
	}}
	first, err := a.RunLoopWithSession(context.Background(), sess, "perform requested operation", cfg)
	if err != nil || !first.Verified || first.Usage == nil || first.Usage.TotalTokens < 300 {
		t.Fatalf("first %v %v", first, err)
	}
	resumeDurableQueue(t, q, &cfg)
	cfg.RunID = "different-slice"
	second, err := a.RunLoopWithSession(context.Background(), sess, "perform requested operation", cfg)
	if err != nil || !second.Verified || second.UsageKey != first.UsageKey || second.Usage.TotalTokens != first.Usage.TotalTokens {
		t.Fatalf("replay %+v %v", second, err)
	}
	if b := a.UsageInsights(metrics.UsageInsightsQuery{SessionID: sess.ID}).Totals; b.Requests != 1 || b.TotalTokens != int64(first.Usage.TotalTokens) {
		t.Fatal(b)
	}
}

func TestDurableUsageRecoveryAndIndependentSteps(t *testing.T) {
	cp := durableCheckpoint{Version: 1, Meter: durableUsage{RunID: "run"}}
	cp.Meter.observe(&provider.Response{TokensUsed: 100})
	before := cloneCheckpoint(&cp)
	cp.Meter.observe(&provider.Response{TokensUsed: 200})
	restored := cloneCheckpoint(&before)
	for _, e := range diffCheckpoint(&before, &cp) {
		if err := applyCheckpointEvent(&restored, e); err != nil {
			t.Fatal(err)
		}
	}
	if before.Meter.Total.TotalTokens != 100 || restored.Meter.Total.TotalTokens != 300 || restored.Meter.RunID != "run" {
		t.Fatal("lost checkpoint accounting")
	}
	restored.Meter.observe(&provider.Response{})
	if !restored.Meter.Incomplete || restored.Meter.Total.TotalTokens != 300 {
		t.Fatal("lost partial state")
	}
}
