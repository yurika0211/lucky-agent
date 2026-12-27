package agent

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/yurika0211/luckyagent-runtime/memoryaestus"
	"github.com/yurika0211/luckyagent-tools/memory"
)

// Hold an actual Aestus filter until the caller has returned. A second Count
// on the timeout path used to wait for the filter's exclusive lock.
func TestRecallDeadlineWhileAestusFilterBlocked(t *testing.T) {
	for _, skip := range []bool{true, false} {
		name := "with_stats"
		if skip {
			name = "skip_stats"
		}
		t.Run(name, func(t *testing.T) {
			vault, err := memoryaestus.NewStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer vault.Close()
			if err := vault.SaveWithOptions("synthetic amber fact", "fact", memory.TierMedium, .8, memory.SaveOptions{}); err != nil {
				t.Fatal(err)
			}
			seen := &lockRecallObserver{}
			store := &recallTimeoutStore{RuntimeStore: vault, timeout: 100 * time.Millisecond, observer: seen}
			entered, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			started := sync.OnceFunc(func() { close(entered) })
			result := make(chan error, 1)
			go func() {
				_, err := store.Recall(context.Background(), memory.RecallRequest{Query: "amber", Options: memory.SearchOptions{
					SkipAccessStats: skip,
					EntryFilter:     func(memory.Entry) bool { started(); <-release; return true },
				}})
				result <- err
			}()
			select {
			case <-entered:
			case <-time.After(2 * time.Second):
				t.Fatal("filter never entered")
			}
			select {
			case err := <-result:
				var timeout *RecallTimeoutError
				if !errors.As(err, &timeout) || timeout.Phase != "scan" || len(timeout.Partial) != 0 {
					t.Fatalf("unexpected timeout: %v", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("deadline blocked on vault lock")
			}
			if lines := seen.snapshot(); len(lines) != 1 || lines[0].ScanScope != 1 || !lines[0].TimedOut {
				t.Fatalf("observations=%+v", lines)
			}
			unblock()
			waitRecallWorkers(t, store)
			got, err := store.Recall(context.Background(), memory.RecallRequest{Query: "amber", Options: memory.SearchOptions{SkipAccessStats: true}})
			if err != nil || len(got) != 1 || got[0].Entry.Content != "synthetic amber fact" || got[0].Entry.AccessCount != 0 {
				t.Fatalf("late access or lost note: results=%+v err=%v", got, err)
			}
		})
	}
}

func waitRecallWorkers(t *testing.T, store *recallTimeoutStore) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for len(store.workers) > 0 {
		if time.Now().After(deadline) {
			t.Fatal("recall workers did not drain")
		}
		time.Sleep(time.Millisecond)
	}
}

type stalledRecallCount struct {
	scriptRecallStore
	started chan struct{}
	release chan struct{}
}

func (s *stalledRecallCount) Count() int {
	s.started <- struct{}{}
	<-s.release
	return 1
}

func TestRecallBlockedCountCancellationAndBackpressure(t *testing.T) {
	inner := &stalledRecallCount{started: make(chan struct{}, maxRecallWorkers+2), release: make(chan struct{})}
	unblock := sync.OnceFunc(func() { close(inner.release) })
	defer unblock()
	seen := &lockRecallObserver{}
	store := &recallTimeoutStore{RuntimeStore: inner, timeout: time.Second, observer: seen}
	for i := 0; i < maxRecallWorkers; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		result := make(chan error, 1)
		go func() { _, err := store.Recall(ctx, memory.RecallRequest{}); result <- err }()
		select {
		case <-inner.started:
		case <-time.After(2 * time.Second):
			cancel()
			t.Fatal("Count did not start")
		}
		cancel()
		select {
		case err := <-result:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("cancellation=%v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("caller waited on Count")
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err := store.Recall(ctx, memory.RecallRequest{})
	if !errors.Is(err, context.DeadlineExceeded) || len(inner.started) != 0 {
		t.Fatalf("unexpected queue admission: %v", err)
	}
	lines := seen.snapshot()
	if len(lines) != maxRecallWorkers+1 || lines[0].TimedOut || lines[0].ScanScope != -1 || lines[len(lines)-1].TimeoutPhase != "queue" {
		t.Fatalf("observations=%+v", lines)
	}
	unblock()
	waitRecallWorkers(t, store)
	if _, err := store.Recall(context.Background(), memory.RecallRequest{}); err != nil {
		t.Fatal(err)
	}
}
