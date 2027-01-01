package agent

import (
	"encoding/json"
	"path/filepath"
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
	now := time.Now().UTC()
	for _, id := range []string{"remove-me", "keep-me"} {
		if err := a.cronEngine.AddJobWithMeta(id, id, "", cron.IntervalSchedule{Interval: time.Hour}, func() error { return nil }, nil); err != nil {
			t.Fatal(err)
		}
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
