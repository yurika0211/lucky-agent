package agent

import (
	"encoding/json"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/yurika0211/luckyagent-runtime/tool"
	"github.com/yurika0211/luckyagent-tools/cron"
)

func TestCronToolRemoveHidesHistoryAndCancelsPendingDelivery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "results.json")
	store, err := cron.NewResultStore(path)
	if err != nil {
		t.Fatal(err)
	}
	a := &Agent{cronEngine: cron.NewEngine(), cronResults: store, tools: tool.NewRegistry(), toolServices: &tool.Services{}}
	a.bindOptionalToolServices()
	for _, id := range []string{"remove-me", "keep-me"} {
		if err := a.cronEngine.AddJobWithMeta(id, id, "", cron.IntervalSchedule{Interval: time.Hour}, func() error { return nil }, nil); err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC()
		a.beginCronResultExecution(cron.Event{JobID: id, ScheduledAt: now, Time: now})
		a.recordCronDeliveryPayload(cronNotificationPayload{JobID: id, Outcome: "succeeded", RawResult: "fixture"})
		a.finishCronResultExecution(cron.Event{JobID: id, ScheduledAt: now, Time: now}, nil)
		if got := store.ListExecutions(id); len(got) != 1 || got[0].Status != cron.ExecutionSucceeded {
			t.Fatalf("seed %s executions: %+v", id, got)
		}
	}
	command, ok := a.tools.Get("cron")
	if !ok {
		t.Fatal("cron not registered")
	}
	args := map[string]any{"action": "remove", "id": "remove-me"}
	if command.PermissionFor(args) != tool.PermApprove {
		t.Fatal("remove must require approval")
	}
	gateway := tool.NewGateway(a.tools)
	result, err := gateway.Execute("cron", args, "")
	if err != nil {
		t.Fatal(err)
	}
	raw := result.Output
	var receipt struct{ ID, Message string }
	if err := json.Unmarshal([]byte(raw), &receipt); err != nil || receipt.ID != "remove-me" || receipt.Message != "removed" {
		t.Fatalf("unexpected remove receipt: %q, %v", raw, err)
	}
	if _, ok := a.cronEngine.GetJob("remove-me"); ok {
		t.Fatal("removed schedule still present")
	}
	reopened, err := cron.NewResultStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if rows := reopened.ListExecutions("remove-me"); len(rows) != 0 {
		t.Errorf("tool reported removed, but %d execution rows still visible after reopening", len(rows))
	}
	tasks := reopened.ListTasks(false)
	if len(tasks) != 1 || tasks[0].ID != "keep-me" {
		t.Errorf("visible tasks after removal: %d, want only keep-me", len(tasks))
	}
	if _, err := reopened.RegisterDevice(cron.Device{ID: "fixture-device", Channel: "android", NotificationsEnabled: true, ChannelEnabled: true}); err != nil {
		t.Fatal(err)
	}
	kept := reopened.ListExecutions("keep-me")
	if len(kept) != 1 || kept[0].Result != "fixture" {
		t.Fatalf("unrelated task history: %+v", kept)
	}
	pending, err := reopened.PendingForDevice("fixture-device", 10)
	if err != nil || len(pending) != 1 || pending[0].ExecutionID != kept[0].ID {
		t.Fatalf("device pending deliveries: %d, want only keep-me; error %v", len(pending), err)
	}
}

type cronStartBarrier struct {
	immediateOnceSchedule
	entered chan struct{}
	release chan struct{}
}

func (s *cronStartBarrier) String() string {
	close(s.entered)
	<-s.release
	return "first scheduled run"
}

func TestCronRemoveDuringFirstStartAllowsFreshRegistration(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "results.json")
	store, err := cron.NewResultStore(storePath)
	if err != nil {
		t.Fatal(err)
	}
	engine := cron.NewEngine()
	a := &Agent{cronEngine: engine, cronResults: store, tools: tool.NewRegistry(), toolServices: &tool.Services{}}
	a.bindOptionalToolServices()
	a.installCronEventHandler()
	blocked := &cronStartBarrier{entered: make(chan struct{}), release: make(chan struct{})}
	release := sync.OnceFunc(func() { close(blocked.release) })
	defer engine.Stop()
	defer release()
	oldReturned := make(chan struct{})
	if err := engine.AddJobWithMeta("reused", "old", "", blocked, func() error {
		a.recordCronDeliveryPayload(cronNotificationPayload{JobID: "reused", Outcome: "succeeded", RawResult: "old result"})
		close(oldReturned)
		return nil
	}, nil); err != nil {
		t.Fatal(err)
	}
	engine.Start()
	select {
	case <-blocked.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("old first start did not reach result admission")
	}
	old, _ := engine.GetJob("reused")
	if _, err := tool.NewGateway(a.tools).Execute("cron", map[string]any{"action": "remove", "id": "reused"}, ""); err != nil {
		t.Fatal(err)
	}

	// Put the same ID back while the first callback is still suspended.
	// The replacement must retain its own name, slot and result.
	if err := engine.AddJobWithMeta("reused", "replacement", "", &immediateOnceSchedule{}, func() error {
		// A successful task can finish without output.
		return nil
	}, nil); err != nil {
		t.Fatal(err)
	}
	a.beginCronResultExecution(cron.Event{Type: cron.EventJobStarted, JobID: "reused", Time: old.LastRun, ScheduledAt: old.LastRun})
	if _, ok := store.GetTask("reused"); ok {
		t.Fatal("old event created a result row for an unstarted replacement")
	}
	release()
	select {
	case <-oldReturned:
	case <-time.After(3 * time.Second):
		t.Fatal("old scheduler callback did not unwind")
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		rows := store.ListExecutions("reused")
		if len(rows) == 1 && rows[0].Status == cron.ExecutionSucceeded {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("replacement did not complete exactly once: %+v", rows)
		}
		time.Sleep(5 * time.Millisecond)
	}
	reopened, err := cron.NewResultStore(storePath)
	if err != nil {
		t.Fatal(err)
	}
	task, ok := reopened.GetTask("reused")
	rows := reopened.ListExecutions("reused")
	if !ok || task.Name != "replacement" || len(rows) != 1 || rows[0].ScheduledAt.Equal(old.LastRun) || rows[0].Result != "" {
		t.Fatalf("stale or missing result after restart: task=%+v rows=%+v", task, rows)
	}
}
