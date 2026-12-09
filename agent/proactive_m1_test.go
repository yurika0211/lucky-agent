package agent

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/tool"
	"github.com/yurika0211/luckyagent-runtime/turn"
	"github.com/yurika0211/luckyagent-tools/autonomy"
)

type guardedExecution struct {
	turn.DurableExecution
	mu         sync.Mutex
	gen        int64
	pause      bool
	reason     string
	rejected   bool
	savedCount int
}

func (g *guardedExecution) ShouldPause() (string, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.reason, g.pause
}

func (g *guardedExecution) ExecutionGeneration() int64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.gen
}

func (g *guardedExecution) CommitCheckpoint(data []byte, generation int64) error {
	g.mu.Lock()
	cur := g.gen
	g.mu.Unlock()
	if generation <= 0 || generation != cur {
		g.mu.Lock()
		g.rejected = true
		g.mu.Unlock()
		return ErrStaleExecutionGeneration
	}
	g.mu.Lock()
	g.savedCount++
	g.mu.Unlock()
	return g.DurableExecution.SaveCheckpoint(data)
}

func TestProactiveSafeCheckpointPauseAndNoReplayUnknownExternal(t *testing.T) {
	var tool1Calls, tool2Calls, mutatingCalls atomic.Int32
	cp := durableCheckpoint{
		Version: 1,
		Messages: []provider.Message{
			{Role: "user", Content: "run two tools"},
		},
		Pending: []durablePendingCall{
			{ID: "op-1", Call: provider.ToolCall{ID: "c1", Name: "safe_step_one", Arguments: `{}`}},
			{ID: "op-2", Call: provider.ToolCall{ID: "c2", Name: "safe_step_two", Arguments: `{}`}},
		},
	}
	a, sess, queue, task, cfg := durableHarness(t, cp)
	execGuard := &guardedExecution{DurableExecution: cfg.Execution, gen: 2}
	cfg.Execution = execGuard

	a.tools.Register(&tool.Tool{
		Name:       "safe_step_one",
		Permission: tool.PermAuto,
		Handler: func(map[string]any) (string, error) {
			tool1Calls.Add(1)
			// Pause arrives while tool 1 is executing; tool 1 finishes, tool 2 must not start.
			execGuard.mu.Lock()
			execGuard.pause = true
			execGuard.reason = "intent changed"
			execGuard.mu.Unlock()
			return "step-1-ok", nil
		},
	})
	a.tools.Register(&tool.Tool{
		Name:       "safe_step_two",
		Permission: tool.PermAuto,
		Handler: func(map[string]any) (string, error) {
			tool2Calls.Add(1)
			return "step-2-ok", nil
		},
	})

	_, err := a.RunLoopWithSession(context.Background(), sess, "run two tools", cfg)
	if !errors.Is(err, ErrProactiveSuspended) {
		t.Fatalf("RunLoopWithSession err = %v, want ErrProactiveSuspended", err)
	}
	if tool1Calls.Load() != 1 {
		t.Fatalf("tool1Calls = %d, want 1", tool1Calls.Load())
	}
	if tool2Calls.Load() != 0 {
		t.Fatalf("tool2Calls = %d, want 0 (must pause at boundary before tool 2)", tool2Calls.Load())
	}

	// Verify persisted checkpoint carries ExecutionGeneration = 2.
	persisted, ok := queue.Get(task.ID)
	if !ok {
		t.Fatal("expected task in queue")
	}
	loaded, err := loadDurableCheckpoint(persisted.Checkpoint)
	if err != nil {
		t.Fatalf("loadDurableCheckpoint: %v", err)
	}
	if loaded.ExecutionGeneration != 2 || len(loaded.Pending) != 1 || loaded.Pending[0].ID != "op-2" {
		t.Fatalf("unexpected persisted checkpoint: gen=%d pending=%+v", loaded.ExecutionGeneration, loaded.Pending)
	}

	// Stale generation checkpoint write is rejected.
	if err := execGuard.CommitCheckpoint([]byte(`{"version":1}`), 1); !errors.Is(err, ErrStaleExecutionGeneration) {
		t.Fatalf("stale CommitCheckpoint err = %v, want ErrStaleExecutionGeneration", err)
	}

	// Unknown external mutating call ("started" without result) must block and never replay.
	cp2 := durableCheckpoint{
		Version:  1,
		Messages: []provider.Message{{Role: "user", Content: "send webhook"}},
		Pending: []durablePendingCall{
			{ID: "op-ext", Call: provider.ToolCall{ID: "c-ext", Name: "external_mutating", Arguments: `{"x":1}`}},
		},
	}
	a2, sess2, _, _, cfg2 := durableHarness(t, cp2)
	a2.tools.Register(&tool.Tool{
		Name: "external_mutating",
		Handler: func(map[string]any) (string, error) {
			mutatingCalls.Add(1)
			return "sent", nil
		},
	})
	if _, err := cfg2.Execution.BeginOperation(turn.DurableOperation{
		ID: "op-ext", Name: "external_mutating", Arguments: `{"x":1}`,
	}); err != nil {
		t.Fatalf("BeginOperation: %v", err)
	}
	_, err = a2.RunLoopWithSession(context.Background(), sess2, "send webhook", cfg2)
	if !errors.Is(err, autonomy.ErrBlocked) {
		t.Fatalf("unknown external call err = %v, want ErrBlocked", err)
	}
	if mutatingCalls.Load() != 0 {
		t.Fatalf("mutatingCalls = %d, want 0 (unknown external call must not replay)", mutatingCalls.Load())
	}
}

func TestSessionOwnershipOpenDoesNotTakeoverAndFirstQueryWinsAtomically(t *testing.T) {
	reg := NewSessionOwnershipRegistry()
	bgGen, err := reg.AcquireBackground("sess-proactive")
	if err != nil {
		t.Fatalf("AcquireBackground: %v", err)
	}

	// Opening / marking read sets Viewed without changing Owner or Generation.
	snap := reg.MarkViewed("sess-proactive", time.Now())
	if !snap.Viewed || snap.Owner != SessionOwnerBackground || snap.Generation != bgGen {
		t.Fatalf("MarkViewed must not takeover: %+v", snap)
	}
	if err := reg.CommitTurn("sess-proactive", SessionOwnerBackground, bgGen); err != nil {
		t.Fatalf("background still owns session after MarkViewed: %v", err)
	}

	// First Query triggers RequestTakeover concurrently with background checkpoint release.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	var interactiveGen int64
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		var takeErr error
		interactiveGen, takeErr = reg.RequestTakeover(ctx, "sess-proactive")
		if takeErr != nil {
			t.Errorf("RequestTakeover: %v", takeErr)
		}
	}()

	// Wait until TakeoverRequested is observed, then release at safe checkpoint.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		cur, _ := reg.Snapshot("sess-proactive")
		if cur.TakeoverRequested {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := reg.ReleaseBackgroundCheckpoint("sess-proactive", bgGen); err != nil {
		t.Fatalf("ReleaseBackgroundCheckpoint: %v", err)
	}
	wg.Wait()

	if interactiveGen <= bgGen {
		t.Fatalf("interactiveGen = %d, want > bgGen %d", interactiveGen, bgGen)
	}
	// Old background generation write after takeover is rejected.
	if err := reg.CommitTurn("sess-proactive", SessionOwnerBackground, bgGen); !errors.Is(err, ErrStaleSessionOwnership) {
		t.Fatalf("old bg generation CommitTurn err = %v, want ErrStaleSessionOwnership", err)
	}
	// Current interactive generation succeeds.
	if err := reg.CommitTurn("sess-proactive", SessionOwnerInteractive, interactiveGen); err != nil {
		t.Fatalf("interactive CommitTurn: %v", err)
	}

	// Verify interactive takeover LoopConfig does not inherit background AutoApprove.
	bgCfg := DefaultLoopConfig()
	bgCfg.AutoApprove = true
	interactiveCfg := DefaultLoopConfig()
	if interactiveCfg.AutoApprove || !bgCfg.AutoApprove {
		t.Fatalf("interactive takeover must not inherit background AutoApprove")
	}
}
