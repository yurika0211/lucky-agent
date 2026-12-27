package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/tool"
)

// Alternate tools, IDs and irrelevant arguments. Both handlers return a stable
// result until the fixture advances the cursor. No external processes or models.
func TestProgressWindowEntryPoints(t *testing.T) {
	for _, mode := range []string{"sync", "native", "simulated", "foreground"} {
		t.Run(mode, func(t *testing.T) {
			const goal = "Inspect the summary and verify both requested outputs"
			a, sess, cfg := foregroundHarness(t)
			cfg.Foreground = mode == "foreground"
			cfg.Ephemeral = !cfg.Foreground
			cfg.MaxIterations = 16
			if cfg.Foreground {
				cfg.MaxIterations = 3
			}
			cfg.ToolOnlyIterationLimit = 4
			var calls, reads, plans atomic.Int32
			for _, name := range []string{"inspect_page", "inspect_summary"} {
				a.Tools().Register(&tool.Tool{Name: name, Enabled: true, Permission: tool.PermAuto, ParallelSafe: true, Handler: func(map[string]any) (string, error) { reads.Add(1); return "same evidence, cursor=1", nil }})
			}
			a.provider = &foregroundProvider{chat: func(_ context.Context, msgs []provider.Message) (*provider.Response, error) {
				if isIntentClassifyCall(msgs) {
					return &provider.Response{Content: `{"profile":"long_task","confidence":1}`}, nil
				}
				if strings.HasPrefix(msgs[0].Content, "Review whether") {
					return &provider.Response{Content: verifiedAssessment}, nil
				}
				// Ignore auxiliary completions such as a checkpoint summary or a
				// generated status update. Only task calls carry the pinned goal.
				if cfg.Foreground && !strings.Contains(providerMessagesContent(msgs), "[Current Task]") {
					return &provider.Response{Content: "fixture auxiliary response"}, nil
				}
				if strings.Contains(msgs[len(msgs)-1].Content, "[progress review]") {
					plans.Add(1)
				}
				if !strings.Contains(providerMessagesContent(msgs), goal) {
					return &provider.Response{Content: "recap"}, nil
				}
				n := calls.Add(1)
				if n > 13 {
					return &provider.Response{Content: "claimed complete"}, nil
				}
				c := provider.ToolCall{ID: fmt.Sprint(n), Name: []string{"inspect_page", "inspect_summary"}[n%2], Arguments: fmt.Sprintf(`{"label":%d}`, n)}
				return &provider.Response{Content: "checking again", ToolCalls: []provider.ToolCall{c}, TokensUsed: 100, Usage: &provider.UsageDetails{PromptTokens: 80, CachedPromptTokens: 30, CompletionTokens: 20, TotalTokens: 100}}, nil
			}}
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			var answer string

			if mode == "sync" || mode == "foreground" {
				r, err := a.RunLoopWithSession(ctx, sess, goal, cfg)
				if err != nil {
					if !cfg.Foreground || !strings.Contains(err.Error(), "未核验") {
						t.Fatal(err)
					}
					answer = err.Error()
				} else {
					answer = r.Response
				}
			} else {
				if err := a.cfg.Set("stream_mode", mode); err != nil {
					t.Fatal(err)
				}
				ch, err := a.ChatWithSessionStreamWithLoopConfig(ctx, sess.ID, goal, cfg)
				if err != nil {
					t.Fatal(err)
				}
				for e := range ch {
					if e.Err != nil {
						t.Fatal(e.Err)
					}
					if e.Type == ChatEventDone {
						answer = e.Content
					}
				}
			}
			t.Logf("rounds=%d reads=%d reviews=%d", calls.Load(), reads.Load(), plans.Load())
			if plans.Load() != 1 || reads.Load() != 7 || calls.Load() != 7 || !strings.Contains(answer, "未核验") {
				t.Fatalf("unbounded or incorrectly completed: %q", answer)
			}
		})
	}
}

func TestLongTaskVerifiesTwoArtifactsPastFiftyCalls(t *testing.T) {
	a, sess, cfg := foregroundHarness(t)
	cfg.MaxIterations, cfg.Foreground, cfg.Ephemeral = 64, false, true
	dir := t.TempDir()
	var reads, checks atomic.Int32
	a.Tools().Register(&tool.Tool{Name: "inspect_page", Enabled: true, ParallelSafe: true, Permission: tool.PermAuto, Handler: func(_ map[string]any) (string, error) {
		n := reads.Add(1)
		if n == 26 || n == 52 {
			// These artifacts are created by the fixture's producer, never by a model.
			path := filepath.Join(dir, fmt.Sprint(n))
			expected := fmt.Sprintf("receipt %d", n)
			if err := os.WriteFile(path, []byte(expected), 0600); err != nil {
				return "", err
			}
			data, err := os.ReadFile(path)
			if err != nil || string(data) != expected {
				return "", fmt.Errorf("missing receipt %d", n)
			}
			checks.Add(1)
			return expected, nil
		}
		return fmt.Sprintf("cursor=%d", n), nil
	}})
	const goal = "Check all pages and verify two receipts"
	var reviews atomic.Int32
	a.provider = &foregroundProvider{chat: func(_ context.Context, msgs []provider.Message) (*provider.Response, error) {
		if isIntentClassifyCall(msgs) {
			return &provider.Response{Content: `{"profile":"long_task","confidence":1}`}, nil
		}
		// Ignore auxiliary completions such as a checkpoint summary or a
		// generated status update. Only task calls carry the pinned goal.
		if cfg.Foreground && !strings.Contains(providerMessagesContent(msgs), "[Current Task]") {
			return &provider.Response{Content: "fixture auxiliary response"}, nil
		}
		if strings.Contains(msgs[len(msgs)-1].Content, "[progress review]") {
			reviews.Add(1)
		}
		if reads.Load() >= 52 {
			return &provider.Response{Content: "two receipts verified", TokensUsed: 100}, nil
		}
		return &provider.Response{ToolCalls: []provider.ToolCall{{ID: fmt.Sprint(reads.Load()), Name: "inspect_page", Arguments: "{}"}}, Usage: &provider.UsageDetails{PromptTokens: 80, CompletionTokens: 20, CachedPromptTokens: 30, TotalTokens: 100}, TokensUsed: 100}, nil
	}}
	r, err := a.RunLoopWithSession(context.Background(), sess, goal, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("steps=%d tools=%d reviews=%d verified=%d usage=%+v", r.Iterations, len(r.ToolCalls), reviews.Load(), checks.Load(), r.Usage)
	if len(r.ToolCalls) != 52 || checks.Load() != 2 || reviews.Load() != 0 || r.Response != "two receipts verified" || r.Usage == nil || r.Usage.TotalTokens != 5300 {
		t.Fatal("healthy run stopped or miscounted")
	}
}

func TestEvidenceWindowBatchesAndRecovery(t *testing.T) {
	a, _, _ := foregroundHarness(t)
	read := func(name, value string) executedToolCall {
		return executedToolCall{ToolCall: provider.ToolCall{Name: name, Arguments: "{}"}, Result: value}
	}
	old := read("skill_read", "same")
	cp := durableCheckpoint{Version: 1}
	// Identical results in one parallel batch count once. Save before the review.
	p := &cp.Progress
	p.batch(a, []executedToolCall{old, old}, 2)
	p.batch(a, []executedToolCall{old, old}, 2)
	if p.Stale != 1 || p.Review {
		t.Fatal("counted calls instead of batches")
	}
	before := cloneCheckpoint(&cp)
	p.batch(a, []executedToolCall{old}, 2)
	restored := cloneCheckpoint(&before)
	for _, event := range diffCheckpoint(&before, &cp) {
		if err := applyCheckpointEvent(&restored, event); err != nil {
			t.Fatal(err)
		}
	}
	if !restored.Progress.Review || !restored.Progress.batch(a, []executedToolCall{old}, 2) {
		t.Fatal("resume lost bounded review state")
	}
	if p.batch(a, []executedToolCall{old, read("skill_read", "cursor 2")}, 2) || p.Review || p.Stale != 0 {
		t.Fatal("changed cursor ignored")
	}
	if p.batch(a, []executedToolCall{old, old}, -1) || p.Stale != 0 {
		t.Fatal("disabled window")
	}
	if (LoopConfig{ToolOnlyIterationLimit: 300}).evidenceLimit() != 8 || (LoopConfig{NoProgressWindow: 11}).evidenceLimit() != 11 {
		t.Fatal("legacy ceiling hid bounded progress review")
	}
	s := &streamConvergenceState{progressLimit: 1, pendingDelegateTaskIDs: map[string]struct{}{"pending": {}}}
	var msgs []provider.Message
	if a.checkStreamProgress(s, nil, nil, UserTurnInput{}, []executedToolCall{old}, &msgs, 2) || len(msgs) != 0 || len(s.progress.Recent) != 0 {
		t.Fatal("pending operation treated as finished")
	}
}
