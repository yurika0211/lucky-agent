package agent

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/yurika0211/luckyagent-orchestrator/autonomy"
	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/tool"
)

func TestQueuedDelegateWaitsForToolExitOnCancel(t *testing.T) {
	a := newWorktreeTestAgent(t, nil)
	a.autonomy = autonomy.NewAutonomyKit(autonomy.DefaultAutonomyConfig(), nil)
	a.bindOptionalExecutionServices()
	t.Cleanup(func() {
		a.stopAutonomyResultReporter()
		a.autonomy.Stop()
		a.sessions.Close()
	})
	entered, cancelled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	defer finish()
	a.tools.Register(&tool.Tool{Name: "file_read", Enabled: true, Permission: tool.PermAuto, ContextDetailedHandler: func(e tool.ExecutionContext, _ map[string]any) (tool.ToolCallResult, error) {
		close(entered)
		<-e.Context.Done()
		close(cancelled)
		<-release
		return tool.ToolCallResult{}, e.Context.Err()
	}})
	a.provider = &durableScriptProvider{chat: func(context.Context, []provider.Message) (*provider.Response, error) {
		return &provider.Response{ToolCalls: []provider.ToolCall{{ID: "fixture-read", Name: "file_read", Arguments: `{"path":"fixture.txt"}`}}}, nil
	}}
	started := delegateInRepo(t, a, initTempGitRepo(t), map[string]any{"mode": "autonomy_queue", "description": "Read the test fixture", "timeout": 30})
	select {
	case <-entered:
	case <-time.After(4 * time.Second):
		s, _ := a.delegate.HandleStatus(map[string]any{"task_id": started.TaskID})
		t.Fatalf("tool not started: %s", s)
	}
	if err := a.delegate.CancelTask(started.TaskID, "stop selected fixture"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-cancelled:
	case <-time.After(3 * time.Second):
		t.Fatal("queued tool did not receive cancellation")
	}
	status := func() string {
		raw, err := a.delegate.HandleStatus(map[string]any{"task_id": started.TaskID})
		if err != nil {
			t.Fatal(err)
		}
		var s delegateStatus
		if err := json.Unmarshal([]byte(raw), &s); err != nil {
			t.Fatal(err)
		}
		return s.Status
	}
	// Keep cleanup blocked until after observing the delegate's public status.
	deadline := time.Now().Add(150 * time.Millisecond)
	for time.Now().Before(deadline) {
		if got := status(); got != "cancelling" {
			t.Fatalf("tool cleanup still blocked, delegate status=%s", got)
		}
		time.Sleep(5 * time.Millisecond)
	}
	finish()
	if got := waitDelegate(t, a, started.TaskID).Status; got != "cancelled" {
		t.Fatalf("after cleanup: %s", got)
	}
}
