package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yurika0211/luckyagent-runtime/metrics"
	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/tool"
)

func TestUsageBoundaryAtChatEntry(t *testing.T) {
	for _, mode := range []string{"sync", "native", "simulated", "foreground", "resume-stream"} {
		t.Run(mode, func(t *testing.T) {
			a, sess, cfg := foregroundHarness(t)
			cfg.Foreground = mode == "foreground" || mode == "resume-stream"
			cfg.MaxIterations = 6
			if !cfg.Foreground {
				if err := a.cfg.Set("agent.foreground.enabled", "false"); err != nil {
					t.Fatal(err)
				}
			}
			if err := a.cfg.Set("agent.max_iterations", "6"); err != nil {
				t.Fatal(err)
			}
			if cfg.Foreground {
				cfg.MaxIterations = 2
				if err := a.cfg.Set("agent.max_iterations", "2"); err != nil {
					t.Fatal(err)
				}
			}
			const goal = "Read a short synthetic receipt and check its content"
			a.Tools().Register(&tool.Tool{Name: "read_receipt", Enabled: true, Permission: tool.PermAuto, ParallelSafe: true, Handler: func(map[string]any) (string, error) { return "receipt present", nil }})
			p := &foregroundProvider{}
			p.chat = func(_ context.Context, msgs []provider.Message) (*provider.Response, error) {
				if isIntentClassifyCall(msgs) {
					return &provider.Response{Content: `{"profile":"long_task","confidence":1}`}, nil
				}
				if strings.HasPrefix(msgs[0].Content, "Review whether") {
					return &provider.Response{Content: verifiedAssessment, Usage: &provider.UsageDetails{}}, nil
				}
				if !strings.Contains(providerMessagesContent(msgs), goal) {
					return &provider.Response{Content: "recap"}, nil
				}
				if hasToolMessage(msgs, "read_receipt") {
					return &provider.Response{Content: "checked", TokensUsed: 200, Usage: &provider.UsageDetails{PromptTokens: 170, CompletionTokens: 30, CachedPromptTokens: 70, TotalTokens: 200}}, nil
				}
				return &provider.Response{ToolCalls: []provider.ToolCall{{ID: "receipt", Name: "read_receipt", Arguments: "{}"}}, TokensUsed: 100, Usage: &provider.UsageDetails{PromptTokens: 80, CompletionTokens: 20, CachedPromptTokens: 20, TotalTokens: 100}}, nil
			}
			p.stream = func(ctx context.Context, msgs []provider.Message) (<-chan provider.StreamChunk, error) {
				r, err := p.chat(ctx, msgs)
				if err != nil {
					return nil, err
				}
				ch := make(chan provider.StreamChunk, 3)
				for _, c := range r.ToolCalls {
					ch <- provider.StreamChunk{ToolCallDeltas: []provider.StreamToolCallDelta{{ID: c.ID, Name: c.Name, Arguments: c.Arguments}}}
				}
				ch <- provider.StreamChunk{Content: r.Content, Done: true, Usage: r.Usage, FinishReason: "stop"}
				close(ch)
				return ch, nil
			}
			a.provider = p
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			var samples []UsageSample
			if mode == "sync" || mode == "foreground" {
				got, err := a.ChatWithSession(ctx, sess.ID, goal)
				if err != nil || got != "checked" {
					t.Fatalf("chat %q %v", got, err)
				}
			} else {
				if mode == "resume-stream" {
					mode = "native"
				}
				if err := a.cfg.Set("stream_mode", mode); err != nil {
					t.Fatal(err)
				}
				ch, err := a.ChatWithSessionStreamWithLoopConfig(ctx, sess.ID, goal, cfg)
				if err != nil {
					t.Fatal(err)
				}
				for ev := range ch {
					if ev.Err != nil {
						t.Fatal(ev.Err)
					}
					if ev.Type == ChatEventDone {
						samples = append(samples, ev.CompletionUsage(), ev.CompletionUsage())
					}
					if ev.Type == ChatEventDone && (ev.Usage == nil || ev.Usage.TotalTokens != 300) {
						t.Errorf("stream_end=%+v", ev.Usage)
					}
				}
			}
			rows, err := sess.GetMessagesWithError()
			if err != nil {
				t.Fatal(err)
			}
			var total, raw, scoped int
			for _, row := range rows {
				if row.Role == "assistant" && row.Usage != nil {
					samples = append(samples, AssistantUsage(sess.ID, row))
					raw += row.Usage.TotalTokens
					if row.RunID != "" {
						scoped++
					}
					if len(row.ToolCalls) == 0 {
						total = row.Usage.TotalTokens
					}
				}
			}
			data, err := os.ReadFile(filepath.Join(a.cfg.HomeDir(), "metrics", "usage.jsonl"))
			if err != nil {
				t.Fatal(err)
			}
			var record metrics.UsageRecord
			if err := json.Unmarshal(data, &record); err != nil {
				t.Fatal(err)
			}
			samples = append(samples, LedgerUsage(record))
			report := ReconcileUsage(samples...)
			if report.Confirmed.TotalTokens != 300 || report.Runs != 1 || report.Unassigned != 0 || report.Partial.TotalTokens != 0 || report.Conflicts != 0 {
				t.Errorf("export=%+v", report)
			}
			bucket := a.UsageInsights(metrics.UsageInsightsQuery{Window: "all", SessionID: sess.ID}).Totals
			t.Logf("rows naive=%d scoped=%d final=%d ledger requests=%d tokens=%d", raw, scoped, total, bucket.Requests, bucket.TotalTokens)
			if total != 300 || scoped != 2 || bucket.Requests != 1 || bucket.TotalTokens != 300 || bucket.CachedTokens != 90 {
				t.Error("inconsistent accounting")
			}
		})
	}
}
