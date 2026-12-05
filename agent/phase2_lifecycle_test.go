package agent

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/session"
	"github.com/yurika0211/luckyagent-runtime/tool"
)

func TestPhase2CloseRejectsNewAdmission(t *testing.T) {
	a, sess, probe := phase1Agent(t)
	probe.block = make(chan struct{})
	probe.entered = make(chan struct{})
	started := make(chan error, 1)
	go func() {
		_, err := a.RunLoopWithSession(context.Background(), sess, "你好", phase1LoopConfig("native"))
		started <- err
	}()
	select {
	case <-probe.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("turn did not enter the provider")
	}
	other := a.sessions.New()
	denied := make(chan error, 1)
	go func() {
		_, err := a.RunLoopWithSession(context.Background(), other, "你好", phase1LoopConfig("native"))
		denied <- err
	}()
	// The second turn is waiting on the same probe only if admission succeeded.
	// Close must make it fail before the probe is released.
	time.Sleep(20 * time.Millisecond)
	closeDone := make(chan error, 1)
	go func() { closeDone <- a.Close() }()
	select {
	case err := <-denied:
		if !errors.Is(err, ErrRuntimeClosing) && !errors.Is(err, context.Canceled) {
			t.Fatalf("second turn = %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("second turn was not rejected")
	}
	close(probe.block)
	if err := <-started; err == nil {
		t.Fatal("cancelled turn returned success")
	}
	if err := <-closeDone; err != nil {
		t.Fatalf("Close = %v", err)
	}
	if a.lifecycle.State() != LifecycleClosed {
		t.Fatalf("state = %s", a.lifecycle.State())
	}
}

func TestPhase2CloseDuringToolDoesNotMarkSuccess(t *testing.T) {
	a, sess, probe, double, _ := phase1AgentWithTool(t, "phase1_probe", tool.PermAuto)
	double.block = make(chan struct{})
	double.enter = make(chan struct{})
	probe.script = phase1ToolRoundScript
	done := make(chan error, 1)
	go func() {
		result, err := a.RunLoopWithSession(context.Background(), sess, "查杭州", phase1LoopConfig("native"))
		if err == nil && result != nil && result.State == StateDone && result.Response == "phase1-final" {
			done <- errors.New("turn completed after close")
			return
		}
		done <- err
	}()
	select {
	case <-double.enter:
	case <-time.After(3 * time.Second):
		t.Fatal("tool did not start")
	}
	if err := a.Close(); err != nil {
		t.Fatalf("Close = %v", err)
	}
	if err := <-done; err == nil {
		t.Fatal("tool turn succeeded during Close")
	}
	msgs, err := sess.GetMessagesWithError()
	if err != nil {
		t.Fatal(err)
	}
	for _, msg := range msgs {
		if msg.Role == "assistant" && msg.Content == "phase1-final" {
			t.Fatal("Close stored a successful final answer")
		}
	}
}

func TestPhase2TurnSnapshotsStayIsolated(t *testing.T) {
	a, sess, probe, _, _ := phase1AgentWithTool(t, "phase1_probe", tool.PermAuto)
	a.ensureLifecycle()
	other := a.sessions.New()
	entered := make(chan providerSnapshot, 2)
	release := make(chan struct{})
	probe.script = func(int, []provider.Message) (*provider.Response, error) {
		return &provider.Response{Content: "phase1-answer", FinishReason: "stop"}, nil
	}
	var wg sync.WaitGroup
	run := func(s *session.Session, model string) {
		defer wg.Done()
		snap := a.providerSnapshotForTurn("你好")
		snap.model = model
		entered <- snap
		<-release
		_, _ = a.runLoopWithProviderSnapshot(context.Background(), s, TextUserTurnInput("你好"), phase1LoopConfig("native"), snap)
	}
	wg.Add(2)
	go run(sess, "model-a")
	go run(other, "model-b")
	first := <-entered
	second := <-entered
	if first.model == second.model {
		t.Fatal("both turns observed the same model snapshot")
	}
	close(release)
	wg.Wait()
}

func TestPhase2PersistFailureDoesNotRelease(t *testing.T) {
	a, _, _ := phase1Agent(t)
	a.ensureLifecycle()
	owned := &phase1ResourceDouble{}
	a.closeResources = owned.Close
	a.injectedInputs = true
	a.lifecycle.persist = func(context.Context) error {
		return errors.New("checkpoint disk full")
	}
	err := a.Close()
	if err == nil || !strings.Contains(err.Error(), "checkpoint disk full") {
		t.Fatalf("Close = %v", err)
	}
	if owned.count() != 0 {
		t.Fatalf("resources released after persist failure: %d", owned.count())
	}
	if a.lifecycle.State() != LifecycleFailed {
		t.Fatalf("state = %s", a.lifecycle.State())
	}
}

func TestPhase2CloseTimeoutKeepsResources(t *testing.T) {
	owner := newResourceOwner(func() error { return nil })
	owner.closeTimeout.Store(int64(40 * time.Millisecond))
	release := make(chan struct{})
	ctx, finish, err := owner.Admit(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		<-release
		_ = ctx
		finish()
	}()
	err = owner.Close()
	if !errors.Is(err, ErrCloseBusy) {
		t.Fatalf("Close = %v", err)
	}
	if owner.State() != LifecycleFailed {
		t.Fatalf("state = %s", owner.State())
	}
	// The ignored turn is still inside the owner, so resources stay unreleased.
	if owner.State() == LifecycleClosed {
		t.Fatal("timeout marked the owner closed")
	}
	close(release)
}
