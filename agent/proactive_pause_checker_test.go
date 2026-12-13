package agent

import (
	"runtime"
	"testing"
	"weak"
)

func TestProactivePauseCheckerRegisterAndClear(t *testing.T) {
	a := &Agent{}
	if _, paused := a.checkProactivePause("task-1", 1); paused {
		t.Fatal("expected no pause without a checker")
	}

	a.SetProactivePauseChecker(func(taskID string, generation int64) (string, bool) {
		return "paused " + taskID, true
	})
	if reason, paused := a.checkProactivePause("task-1", 1); !paused || reason != "paused task-1" {
		t.Fatalf("checkProactivePause = (%q, %v), want (\"paused task-1\", true)", reason, paused)
	}

	a.SetProactivePauseChecker(nil)
	if _, paused := a.checkProactivePause("task-1", 1); paused {
		t.Fatal("expected no pause after clearing the checker")
	}
}

func TestProactivePauseCheckerIsScopedPerAgent(t *testing.T) {
	first, second := &Agent{}, &Agent{}
	first.SetProactivePauseChecker(func(string, int64) (string, bool) { return "first", true })
	if _, paused := second.checkProactivePause("task-1", 1); paused {
		t.Fatal("checker registered on one Agent affected another")
	}
}

func TestCloseClearsProactivePauseChecker(t *testing.T) {
	a := &Agent{}
	a.SetProactivePauseChecker(func(string, int64) (string, bool) { return "paused", true })
	if err := a.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if a.proactivePauseChecker.Load() != nil {
		t.Fatal("Close did not release the proactive pause checker")
	}
	if _, paused := a.checkProactivePause("task-1", 1); paused {
		t.Fatal("closed Agent still evaluates the host checker")
	}
}

// TestClosedAgentWithPauseCheckerIsCollectable guards against the checker
// being kept in package-level state that pins the Agent and the host closure.
func TestClosedAgentWithPauseCheckerIsCollectable(t *testing.T) {
	type hostState struct{ payload [64]byte }

	agentRef, hostRef := func() (weak.Pointer[Agent], weak.Pointer[hostState]) {
		a := &Agent{}
		host := &hostState{}
		a.SetProactivePauseChecker(func(string, int64) (string, bool) {
			_ = host.payload[0]
			return "", false
		})
		if err := a.Close(); err != nil {
			t.Fatalf("Close() error = %v", err)
		}
		return weak.Make(a), weak.Make(host)
	}()

	for i := 0; i < 10 && (agentRef.Value() != nil || hostRef.Value() != nil); i++ {
		runtime.GC()
	}
	if agentRef.Value() != nil {
		t.Fatal("closed Agent is still reachable after GC")
	}
	if hostRef.Value() != nil {
		t.Fatal("host state captured by the pause checker is still reachable after GC")
	}
}

// TestCloseKeepsPauseCheckerUntilResourcesReleased locks the shutdown order:
// a proactive checkpoint reached while autonomy workers are being released
// must still see the host checker.
func TestCloseKeepsPauseCheckerUntilResourcesReleased(t *testing.T) {
	a := &Agent{resources: &RuntimeResources{}}
	a.SetProactivePauseChecker(func(string, int64) (string, bool) { return "revoked", true })
	var sawReason string
	var sawPause bool
	a.resources.AddReleaseHook(func() error {
		sawReason, sawPause = a.checkProactivePause("task-1", 1)
		return nil
	})
	if err := a.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if !sawPause || sawReason != "revoked" {
		t.Fatalf("checkpoint during release = (%q, %v), want (\"revoked\", true)", sawReason, sawPause)
	}
	if _, paused := a.checkProactivePause("task-1", 1); paused {
		t.Fatal("checker survived Close")
	}
}
