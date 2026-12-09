package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	autonomybridge "github.com/yurika0211/luckyagent-runtime/autonomy"
	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/sandbox"
	"github.com/yurika0211/luckyagent-runtime/session"
	"github.com/yurika0211/luckyagent-runtime/tool"
	"github.com/yurika0211/luckyagent-tools/autonomy"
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
	// Hold Close at the drain so the second Admit observes Closing.
	a.lifecycle.closeTimeout.Store(int64(2 * time.Second))
	closeDone := make(chan error, 1)
	go func() { closeDone <- a.Close() }()
	deadline := time.Now().Add(2 * time.Second)
	for a.lifecycle.State() == LifecycleRunning && time.Now().Before(deadline) {
		runtimeYield()
	}
	if a.lifecycle.State() == LifecycleRunning {
		t.Fatal("Close did not reach Closing before the second turn")
	}
	denied := make(chan error, 1)
	go func() {
		_, err := a.RunLoopWithSession(context.Background(), other, "你好", phase1LoopConfig("native"))
		denied <- err
	}()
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
	seen := make(chan phase1ModelCall, 4)
	release := make(chan struct{})
	var calls atomic.Int32
	probe.script = func(_ int, messages []provider.Message) (*provider.Response, error) {
		if calls.Add(1) <= 2 {
			seen <- phase1ModelCall{messages: messages}
			<-release
		}
		return &provider.Response{Content: "phase1-answer", FinishReason: "stop"}, nil
	}
	var wg sync.WaitGroup
	run := func(s *session.Session, text string) {
		defer wg.Done()
		cfg := phase1LoopConfig("native")
		cfg.Sandbox = &sandbox.Snapshot{Mode: sandbox.ModeDev, Root: t.TempDir()}
		_, _ = a.RunLoopWithSession(context.Background(), s, text, cfg)
	}
	wg.Add(2)
	go run(sess, "甲会话")
	go run(other, "乙会话")
	first := <-seen
	second := <-seen
	close(release)
	wg.Wait()
	if phase1HasUser(first.messages, "甲会话") == phase1HasUser(second.messages, "甲会话") {
		t.Fatalf("both model calls saw the same user text: %#v %#v", first.messages, second.messages)
	}
	if phase1HasUser(first.messages, "乙会话") == phase1HasUser(second.messages, "乙会话") {
		t.Fatalf("both model calls saw the second user text")
	}
}

func TestPhase2TurnRecordsStayIsolated(t *testing.T) {
	a, sess, probe, double, _ := phase1AgentWithTool(t, "phase1_probe", tool.PermAuto)
	other := a.sessions.New()
	rootA, rootB := t.TempDir(), t.TempDir()
	probe.script = phase1ToolRoundScript
	var wg sync.WaitGroup
	run := func(s *session.Session, text, root string) {
		defer wg.Done()
		cfg := phase1LoopConfig("native")
		cfg.Sandbox = &sandbox.Snapshot{Mode: sandbox.ModeDev, Root: root}
		_, _ = a.RunLoopWithSession(context.Background(), s, text, cfg)
	}
	wg.Add(2)
	go run(sess, "甲会话", rootA)
	go run(other, "乙会话", rootB)
	wg.Wait()
	seenA, seenB := false, false
	for _, call := range double.snapshot() {
		switch call.root {
		case rootA:
			seenA = true
			if call.exec.SessionID != sess.ID || call.sandbox != string(sandbox.ModeDev) {
				t.Fatalf("root A context = %+v mode=%s", call.exec, call.sandbox)
			}
		case rootB:
			seenB = true
			if call.exec.SessionID != other.ID || call.sandbox != string(sandbox.ModeDev) {
				t.Fatalf("root B context = %+v mode=%s", call.exec, call.sandbox)
			}
		default:
			t.Fatalf("tool saw an unknown sandbox root %q", call.root)
		}
	}
	if !seenA || !seenB {
		t.Fatalf("sandbox roots not both observed: A=%v B=%v calls=%+v", seenA, seenB, double.snapshot())
	}
	ctxA, stopA := context.WithCancel(context.Background())
	ctxB, stopB := context.WithCancel(context.Background())
	defer stopB()
	stopA()
	if ctxA.Err() == nil || ctxB.Err() != nil {
		t.Fatalf("cancel leaked: A=%v B=%v", ctxA.Err(), ctxB.Err())
	}
}

func TestPhase2CloseRetriesAfterBusy(t *testing.T) {
	var releases atomic.Int32
	owner := newResourceOwner(func() error {
		releases.Add(1)
		return nil
	})
	owner.closeTimeout.Store(int64(30 * time.Millisecond))
	hold := make(chan struct{})
	_, finish, err := owner.Admit(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		<-hold
		finish()
	}()
	if err := owner.Close(); !errors.Is(err, ErrCloseBusy) {
		t.Fatalf("first Close = %v", err)
	}
	if releases.Load() != 0 {
		t.Fatalf("released during timeout: %d", releases.Load())
	}
	close(hold)
	deadline := time.Now().Add(time.Second)
	for owner.State() == LifecycleClosing && time.Now().Before(deadline) {
		runtimeYield()
	}
	if err := owner.Close(); err != nil {
		t.Fatalf("retry Close = %v", err)
	}
	if releases.Load() != 1 || owner.State() != LifecycleClosed {
		t.Fatalf("releases=%d state=%s", releases.Load(), owner.State())
	}
	if err := owner.Close(); err != nil || releases.Load() != 1 {
		t.Fatalf("third Close err=%v releases=%d", err, releases.Load())
	}
}

func TestPhase2NilSessionStillAdmits(t *testing.T) {
	a, _, probe := phase1Agent(t)
	probe.reply = &provider.Response{Content: "phase1-answer", FinishReason: "stop"}
	if _, err := a.RunLoop(context.Background(), "你好", phase1LoopConfig("native")); err != nil {
		t.Fatal(err)
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := a.RunLoop(context.Background(), "你好", phase1LoopConfig("native")); !errors.Is(err, ErrRuntimeClosing) {
		t.Fatalf("nil session after Close = %v", err)
	}
}

func TestPhase2NilSessionCancelledCtxDoesNotLeakInflight(t *testing.T) {
	a, _, _ := phase1Agent(t)
	a.ensureLifecycle()
	a.lifecycle.closeTimeout.Store(int64(200 * time.Millisecond))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	gotCtx, finish, err := a.beginSessionCall(ctx, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("beginSessionCall err = %v, want context.Canceled", err)
	}
	if gotCtx != nil || finish != nil {
		t.Fatalf("expected nil ctx and finish on error, got ctx=%v finish=%v", gotCtx, finish != nil)
	}

	a.lifecycle.mu.Lock()
	inflightCount := len(a.lifecycle.inflight)
	a.lifecycle.mu.Unlock()
	if inflightCount != 0 {
		t.Fatalf("inflight leaked = %d, want 0", inflightCount)
	}

	if err := a.Close(); err != nil {
		t.Fatalf("Close after cancelled nil-session call = %v", err)
	}
}

func TestPhase2SessionSaveFailureBlocksRelease(t *testing.T) {
	a, sess, probe, _, dir := phase1AgentWithTool(t, "phase1_probe", tool.PermAuto)
	probe.reply = &provider.Response{Content: "phase1-answer", FinishReason: "stop"}
	if _, err := a.RunLoopWithSession(context.Background(), sess, "你好", phase1LoopConfig("native")); err != nil {
		t.Fatal(err)
	}
	if err := sess.Save(); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir, []byte("not-a-directory"), 0600); err != nil {
		t.Fatal(err)
	}
	owned := &phase1ResourceDouble{}
	a.resources = &RuntimeResources{}
	a.resources.AddReleaseHook(owned.Close)
	a.ensureLifecycle()
	a.lifecycle.persist = func(ctx context.Context) error {
		return flushCloseState(ctx, a.sessions, a.cfg.HomeDir())
	}
	err := a.Close()
	if err == nil {
		t.Fatal("Close succeeded while the session directory was not a directory")
	}
	if owned.count() != 0 {
		t.Fatalf("released despite save failure: %d", owned.count())
	}
	if a.lifecycle.State() == LifecycleClosed {
		t.Fatal("save failure reported Closed")
	}
}

func TestPhase2ForegroundPersistFailureBlocksRelease(t *testing.T) {
	a, sess, probe, _, _ := phase1AgentWithTool(t, "phase1_probe", tool.PermAuto)
	probe.reply = &provider.Response{Content: "phase1-answer", FinishReason: "stop"}
	q, err := a.openForeground(sess)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := q.AddWithAcceptance("查杭州", "查杭州", autonomy.PriorityNormal, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	queuePath := q.PersistencePath()
	if err := os.RemoveAll(filepath.Dir(queuePath)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Dir(queuePath), []byte("not-a-directory"), 0600); err != nil {
		t.Fatal(err)
	}
	owned := &phase1ResourceDouble{}
	a.resources = &RuntimeResources{}
	a.resources.AddReleaseHook(owned.Close)
	a.ensureLifecycle()
	a.lifecycle.persist = func(ctx context.Context) error {
		return flushCloseState(ctx, nil, a.cfg.HomeDir())
	}
	err = a.Close()
	if err == nil {
		t.Fatal("Close succeeded while the foreground directory was not a directory")
	}
	if owned.count() != 0 {
		t.Fatalf("released despite queue flush failure: %d", owned.count())
	}
	if a.lifecycle.State() != LifecycleFailed {
		t.Fatalf("state = %s", a.lifecycle.State())
	}
}

func TestPhase2CancelledTaskIsNotMarkedDone(t *testing.T) {
	a, sess, probe, double, root := phase1AgentWithTool(t, "phase1_probe", tool.PermAuto)
	entered := make(chan struct{})
	probe.entered = entered
	probe.block = make(chan struct{})
	probe.reply = &provider.Response{Content: "phase1-answer", FinishReason: "stop"}
	q := autonomy.NewTaskQueue(8)
	if _, err := q.EnablePersistence(filepath.Join(root, "queue.json")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := q.AddWithAcceptance("查杭州", "", autonomy.PriorityNormal, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	claimed := q.Pull("phase2-cancel")
	exec := autonomybridge.NewTurnExecution(autonomy.NewExecution(q, claimed))
	if err := exec.BindSession(sess.ID); err != nil {
		t.Fatal(err)
	}
	cfg := phase1LoopConfig("native")
	cfg.Ephemeral = true
	cfg.Execution = exec
	cfg.MaxIterations = 2
	cfg.Sandbox = &sandbox.Snapshot{Mode: sandbox.ModeDev, Root: t.TempDir()}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := a.RunLoopWithSession(ctx, sess, "查杭州", cfg)
		done <- err
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("durable turn did not reach the model")
	}
	cancel()
	close(probe.block)
	if err := <-done; err == nil {
		t.Fatal("cancelled durable turn returned success")
	}
	stored, ok := q.Get(claimed.ID)
	if !ok {
		t.Fatal("task disappeared")
	}
	if stored.State == autonomy.TaskDone {
		t.Fatalf("cancelled task was marked done: %+v", stored)
	}
	before := len(double.snapshot())
	replay := autonomy.NewTaskQueue(8)
	if _, err := replay.EnablePersistence(q.PersistencePath()); err != nil {
		t.Fatal(err)
	}
	again := replay.ListAll()
	if len(again) != 1 || again[0].State == autonomy.TaskDone {
		t.Fatalf("reloaded task = %+v", again)
	}
	if len(double.snapshot()) != before {
		t.Fatalf("reload executed the tool: before=%d after=%d", before, len(double.snapshot()))
	}
	if len(probe.snapshot()) == 0 {
		t.Fatal("cancelled turn never reached the model, so the side effect was not armed")
	}
}

func runtimeYield() { runtime.Gosched() }

func TestPhase2ConcurrentCloseSharesOneResult(t *testing.T) {
	var releases atomic.Int32
	owner := newResourceOwner(func() error {
		releases.Add(1)
		return nil
	})
	owner.closeTimeout.Store(int64(40 * time.Millisecond))
	hold := make(chan struct{})
	_, finish, err := owner.Admit(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		<-hold
		finish()
	}()
	var wg sync.WaitGroup
	errs := make([]error, 4)
	wg.Add(len(errs))
	for i := range errs {
		go func(i int) {
			defer wg.Done()
			errs[i] = owner.Close()
		}(i)
	}
	deadline := time.Now().Add(time.Second)
	for owner.State() == LifecycleRunning && time.Now().Before(deadline) {
		runtimeYield()
	}
	close(hold)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("Close %d = %v", i, err)
		}
	}
	if releases.Load() != 1 || owner.State() != LifecycleClosed {
		t.Fatalf("releases=%d state=%s", releases.Load(), owner.State())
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
