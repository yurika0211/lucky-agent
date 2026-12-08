package agent

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type phase1ResourceDouble struct {
	mu     sync.Mutex
	closes atomic.Int32
	closed chan struct{}
}

func (r *phase1ResourceDouble) Close() error {
	if r.closes.Add(1) == 1 && r.closed != nil {
		close(r.closed)
	}
	return nil
}

func (r *phase1ResourceDouble) count() int { return int(r.closes.Load()) }

func TestPhase1ResourceOwnershipTransferAndCleanup(t *testing.T) {
	owned := &phase1ResourceDouble{closed: make(chan struct{})}
	in := phase1Inputs(t)
	in.CloseResources = owned.Close
	instance, err := NewWithInputs(Options{TakeOwnership: true}, &in)
	if err != nil {
		t.Fatal(err)
	}
	if instance.resources == nil || len(instance.resources.releaseHooks) == 0 || instance.lifecycle == nil {
		t.Fatal("NewWithInputs did not transfer the closer to ResourceOwner")
	}
	if err := instance.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-owned.closed:
	case <-time.After(time.Second):
		t.Fatal("owned closer did not run")
	}
	if err := instance.Close(); err != nil {
		t.Fatal(err)
	}
	if owned.count() != 1 {
		t.Fatalf("owned close count = %d, want 1", owned.count())
	}

	borrowed := &phase1ResourceDouble{}
	borrowedIn := phase1Inputs(t)
	borrowedIn.CloseResources = borrowed.Close
	borrowedAgent, err := NewWithInputs(Options{TakeOwnership: false}, &borrowedIn)
	if err != nil {
		t.Fatal(err)
	}
	if err := borrowedAgent.Close(); err != nil || borrowed.count() != 0 {
		t.Fatalf("borrowed close err=%v count=%d", err, borrowed.count())
	}

	failed := &phase1ResourceDouble{}
	failedIn := phase1Inputs(t)
	failedIn.Provider = nil
	failedIn.CloseResources = failed.Close
	got, err := NewWithInputs(Options{TakeOwnership: true}, &failedIn)
	if got != nil || err == nil {
		t.Fatal("missing provider constructed an agent")
	}
	if failed.count() != 0 {
		t.Fatalf("failed construction closed caller resources %d times", failed.count())
	}
}

func TestPhase1ConcurrentCloseIsSingle(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	in := phase1Inputs(t)
	in.CloseResources = func() error {
		if calls.Add(1) == 1 {
			close(started)
			<-release
		}
		return nil
	}
	instance, err := NewWithInputs(Options{TakeOwnership: true}, &in)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = instance.Close()
		}(i)
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("concurrent Close did not enter the owner callback")
	}
	close(release)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("close %d: %v", i, err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("owner callback ran %d times", calls.Load())
	}
}

func TestPhase1BackgroundWatcherStopsOnClose(t *testing.T) {
	in := phase1Inputs(t)
	stopped := make(chan struct{})
	in.CloseResources = func() error { return nil }
	instance, err := NewWithInputs(Options{TakeOwnership: true}, &in)
	if err != nil {
		t.Fatal(err)
	}
	instance.ensureBackgroundTerminalWatch()
	instance.backgroundTerminalWG.Add(1)
	go func() {
		defer instance.backgroundTerminalWG.Done()
		<-instance.backgroundTerminalStop
		close(stopped)
	}()
	if err := instance.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("Close did not signal the background watcher")
	}
}

func phase1Inputs(t *testing.T) Inputs {
	t.Helper()
	a, _, _ := phase1Agent(t)
	return Inputs{Config: a.cfg, Provider: a.provider, Sessions: a.sessions, Tools: a.tools}
}
