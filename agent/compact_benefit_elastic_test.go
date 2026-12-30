package agent

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/yurika0211/luckyagent-runtime/contextx"
	"github.com/yurika0211/luckyagent-runtime/session"
)

func TestCompactBenefitElasticHistoryNoFalseSaving(t *testing.T) {
	a, sess, _ := compactBenefitHarness(t, "tiny")
	sess.AddMessage("user", "RETAINED-MARKER "+strings.Repeat("alpha beta gamma ", 1024))
	sess.AddMessage("assistant", "retained answer")
	sess.AddMessage("user", "latest request")
	all := sess.GetMessages()

	// The uncompressed turns fit just below the proportional target. Adding
	// a summary larger than the first turn crosses that target, but the
	// entire retained tail still fits well inside the actual input window.
	cost := estimateProviderMessages(a.contextEst, all)
	available := int(float64(cost+64) / contextBudgetShareFor(a).History)
	a.contextWin = contextx.NewContextWindow(contextx.WindowConfig{MaxTokens: available + 2048, ReservedTokens: 2048})
	meta := session.CompactMetadata{
		ID: "elastic-test", FromMessage: 0, ToMessage: 2,
		Summary: strings.Repeat("summary detail ", 100),
	}

	before, after, _, _, beforeTokens, afterTokens, err := a.compareCompactBenefit(
		context.Background(), sess, all, all, all[:2], all[2:], meta,
		compactBenefitBaseline{Manual: true}, a.baseProviderSnapshot())
	t.Logf("estimated request tokens before=%d after=%d", beforeTokens, afterTokens)
	if !errors.Is(err, ErrCompactNoBenefit) || afterTokens <= beforeTokens {
		t.Errorf("larger summary must be rejected, before=%d after=%d err=%v", beforeTokens, afterTokens, err)
	}
	if !strings.Contains(messagesToTestText(before), "RETAINED-MARKER") || !strings.Contains(messagesToTestText(after), "RETAINED-MARKER") {
		t.Error("comparison dropped a retained turn that fits the window")
	}

	// A real appended boundary must yield the same history the estimate used.
	sess.AddCompactBoundary(meta)
	p := newContextPlanner(a, contextBuildOptions{IncludeHistory: true})
	got := projectCompactCandidateHistory(p, sess.GetMessages())
	want := p.buildHistoryMessages(sess, "")
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("candidate history differs from live assembly, got=%d want=%d tokens",
			estimateProviderMessages(p.est, got), estimateProviderMessages(p.est, want))
	}
}

func TestCompactBenefitHistoryRecentMatchesPlanner(t *testing.T) {
	a, sess, _ := compactBenefitHarness(t, "earlier request")
	sess.AddMessage("user", "latest request")
	p := newContextPlanner(a, contextBuildOptions{IncludeHistory: true, HistoryRecent: 1})
	got := projectCompactCandidateHistory(p, sess.GetMessages())
	want := p.buildHistoryMessages(sess, "")
	if !reflect.DeepEqual(got, want) || len(got) != 1 || got[0].Content != "latest request" {
		t.Fatalf("expected only the latest turn, got %d candidate messages vs %d live", len(got), len(want))
	}
}
