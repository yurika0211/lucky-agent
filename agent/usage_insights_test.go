package agent

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/yurika0211/luckyagent-runtime/config"
	"github.com/yurika0211/luckyagent-runtime/metrics"
	"github.com/yurika0211/luckyagent-runtime/provider"
)

type usageInsightsStubProvider struct {
	name string
}

func (p *usageInsightsStubProvider) Name() string { return p.name }

func (p *usageInsightsStubProvider) Chat(context.Context, []provider.Message) (*provider.Response, error) {
	return &provider.Response{}, nil
}

func (p *usageInsightsStubProvider) ChatStream(context.Context, []provider.Message) (<-chan provider.StreamChunk, error) {
	ch := make(chan provider.StreamChunk)
	close(ch)
	return ch, nil
}

func (p *usageInsightsStubProvider) Validate() error { return nil }

func TestUsageInsightsRecordsAndQueriesWindows(t *testing.T) {
	home := t.TempDir()
	cfg, err := config.NewManagerWithDir(home)
	if err != nil {
		t.Fatalf("NewManagerWithDir: %v", err)
	}

	a := &Agent{
		cfg:         cfg,
		provider:    &usageInsightsStubProvider{name: "openai"},
		activeModel: "gpt-5.4-mini",
	}

	a.recordUsageAndTTFT("sess-1", &provider.TokenUsage{
		InputTokens:       120,
		OutputTokens:      30,
		CachedInputTokens: 20,
		TotalTokens:       150,
		Model:             "gpt-5.4-mini",
	}, 240)
	a.recordUsageAndTTFT("sess-2", &provider.TokenUsage{
		InputTokens:  80,
		OutputTokens: 20,
		TotalTokens:  100,
	}, 120)

	ledgerPath := filepath.Join(home, "metrics", "usage.jsonl")
	if _, err := os.Stat(ledgerPath); err != nil {
		t.Fatalf("expected usage ledger at %s: %v", ledgerPath, err)
	}

	rep := a.UsageInsights(metrics.UsageInsightsQuery{Window: "24h"})
	if rep.Window != "24h" {
		t.Fatalf("window = %q, want 24h", rep.Window)
	}
	if rep.Totals.Requests != 2 || rep.Totals.PromptTokens != 200 || rep.Totals.CompletionTokens != 50 || rep.Totals.CachedTokens != 20 || rep.Totals.TotalTokens != 250 {
		t.Fatalf("unexpected totals: %+v", rep.Totals)
	}
	if len(rep.ByModel) != 1 || rep.ByModel[0].Key != "gpt-5.4-mini" {
		t.Fatalf("unexpected ByModel: %+v", rep.ByModel)
	}
	if len(rep.ByProvider) != 1 || rep.ByProvider[0].Key != "openai" {
		t.Fatalf("unexpected ByProvider: %+v", rep.ByProvider)
	}
	if len(rep.BySession) != 2 {
		t.Fatalf("unexpected BySession count: %d", len(rep.BySession))
	}

	repSess := a.UsageInsights(metrics.UsageInsightsQuery{Window: "7d", SessionID: "sess-1"})
	if repSess.Totals.Requests != 1 || repSess.Totals.TotalTokens != 150 {
		t.Fatalf("unexpected session-filtered totals: %+v", repSess.Totals)
	}

	// A new Agent pointing at the same HomeDir must lazily load persisted records.
	reopened := &Agent{cfg: cfg}
	repReopened := reopened.UsageInsights(metrics.UsageInsightsQuery{Window: "all"})
	if repReopened.Totals.Requests != 2 || repReopened.Totals.TotalTokens != 250 {
		t.Fatalf("reopened totals mismatch: %+v", repReopened.Totals)
	}

	future := time.Now().UTC().Add(time.Hour)
	repEmpty := reopened.UsageInsights(metrics.UsageInsightsQuery{Since: &future})
	if repEmpty.Totals.Requests != 0 {
		t.Fatalf("expected 0 requests in future window, got %+v", repEmpty.Totals)
	}
}

func TestUsageInsightsNilLedgerFallback(t *testing.T) {
	var nilAgent *Agent
	nilRep := nilAgent.UsageInsights(metrics.UsageInsightsQuery{Window: "24h"})
	if nilRep.Window != "24h" || nilRep.Totals.Requests != 0 || nilRep.ByModel == nil || nilRep.Timeline == nil {
		t.Fatalf("unexpected nil-agent fallback report: %+v", nilRep)
	}

	memOnly := &Agent{}
	memOnly.recordUsageAndTTFT("s-mem", &provider.TokenUsage{InputTokens: 40, OutputTokens: 10}, 50)
	memRep := memOnly.UsageInsights(metrics.UsageInsightsQuery{Window: "7d"})
	if memRep.Window != "7d" || memRep.Totals.PromptTokens != 40 || memRep.Totals.CompletionTokens != 10 || memRep.Totals.TotalTokens != 50 {
		t.Fatalf("unexpected in-memory fallback report: %+v", memRep)
	}
}
