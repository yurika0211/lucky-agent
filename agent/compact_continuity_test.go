package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/session"
)

func TestAutoCompactKeepsNumberedListForOrdinalFollowup(t *testing.T) {
	a, sess, prov := compactBenefitHarness(t, strings.Repeat("prior ledger review ", 500))
	cfg := a.cfg.Get()
	cfg.Context.AutoCompact = true
	cfg.Context.AutoCompactMinMessages = 1
	cfg.Context.AutoCompactThreshold = 0.01
	cfg.Context.AutoCompactTargetRatio = 0.009
	cfg.Context.AutoCompactReservedSummaryTokens = 1
	cfg.Context.AutoCompactRetainTurns = 6
	a.cfg.SetConfig(cfg)
	// The synthetic summary omits the list. The ordinal reference must
	// remain resolvable from the actual assistant response after compaction.
	prov.summary = compactSemanticSummary()
	sess.AddMessage("user", "核对账目后，列出接下来可以做的六件事。")
	sess.AddProviderMessage(provider.Message{
		Role: "assistant", ToolCalls: []provider.ToolCall{{ID: "check", Name: "ledger_read", Arguments: "{}"}},
	})
	sess.AddProviderMessage(provider.Message{
		Role: "tool", Name: "ledger_read", ToolCallID: "check", Content: strings.Repeat("synthetic ledger entry\n", 300),
	})
	const list = "1. 汇总账目\n2. 检查币种\n3. 比对发票\n4. 核对日期\n5. 导出未匹配的蓝色凭证\n6. 归档报告"
	sess.AddMessage("assistant", list)
	const query = "请做第五点"
	a.maybeAutoCompactSessionWithProvider(context.Background(), sess, query, false, a.baseProviderSnapshot(), nil)

	segments, raw, covered := session.CompactSegments(sess.GetMessages())
	if len(segments) != 1 || segments[0].Trigger != "auto" || covered == 0 || prov.calls.Load() == 0 {
		t.Fatalf("expected successful automatic compact, got %d segments, %d covered, %d calls", len(segments), covered, prov.calls.Load())
	}
	if len(raw) == 0 || raw[len(raw)-1].Content != list {
		t.Fatalf("numbered answer lost at compact boundary, retained=%d", len(raw))
	}
	history := newContextPlanner(a, defaultContextBuildOptions()).buildHistoryMessages(sess, query)
	if len(history) == 0 || history[len(history)-1].Role != "assistant" || history[len(history)-1].Content != list {
		t.Fatalf("follow-up needs the exact six items, including the original fifth item, got %d history messages", len(history))
	}
}

func TestCompactIncompleteLeadingTool(t *testing.T) {
	a, _, prov := compactBenefitHarness(t, "ledger")
	sess := session.NewSession("synthetic-incomplete", t.TempDir())
	sess.AddProviderMessage(provider.Message{Role: "tool", Name: "ledger_read", ToolCallID: "missing", Content: "incomplete result"})
	if _, err := a.CompactSessionWithOptions(t.Context(), sess, "manual", CompactSessionOptions{ForceLocal: true}); err == nil || !strings.Contains(err.Error(), "cut landed") {
		t.Fatalf("unexpected incomplete history result %v", err)
	}
	if prov.calls.Load() != 0 || len(sess.GetMessages()) != 1 {
		t.Fatal("invalid cut modified session or invoked provider")
	}
}
