package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/tool"
	"github.com/yurika0211/luckyagent-runtime/turn"
	"github.com/yurika0211/luckyagent-tools/autonomy"
)

// checkpointFenceStore is a task record guarded by an execution generation.
// It rejects a save from a superseded attempt the way the autonomy queue does
// after a suspend, cancel or requeue.
type checkpointFenceStore struct {
	mu     sync.Mutex
	gen    int64
	stored []byte
	fail   error
}

func (s *checkpointFenceStore) bump() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gen++
}

func (s *checkpointFenceStore) setFailure(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fail = err
}

func (s *checkpointFenceStore) committed() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]byte(nil), s.stored...)
}

// checkpointFenceAttempt is one attempt's execution handle, bound to the
// generation the attempt started under.
type checkpointFenceAttempt struct {
	turn.DurableExecution
	store *checkpointFenceStore
	gen   int64
	// afterCommit runs once, after the store accepted a save and before the
	// save returns, so a test can supersede the attempt in the middle of it.
	afterCommit func()
}

func (a *checkpointFenceAttempt) ShouldPause() (string, bool) { return "", false }

func (a *checkpointFenceAttempt) ExecutionGeneration() int64 { return a.gen }

func (a *checkpointFenceAttempt) CommitCheckpoint(data []byte, generation int64) error {
	a.store.mu.Lock()
	if generation != a.store.gen {
		a.store.mu.Unlock()
		return ErrStaleExecutionGeneration
	}
	if a.store.fail != nil {
		err := a.store.fail
		a.store.mu.Unlock()
		return err
	}
	a.store.stored = append([]byte(nil), data...)
	a.store.mu.Unlock()
	if hook := a.afterCommit; hook != nil {
		a.afterCommit = nil
		hook()
	}
	return nil
}

// checkpointFenceRun is one execution slice wired like runDurableLoop: it
// loads the committed checkpoint, adopts its journal and saves through the
// generation guard.
type checkpointFenceRun struct {
	exec   *checkpointFenceAttempt
	writer checkpointWriter
	cp     durableCheckpoint
}

func startCheckpointFenceRun(t *testing.T, store *checkpointFenceStore, dir string, initial durableCheckpoint) *checkpointFenceRun {
	t.Helper()
	store.mu.Lock()
	gen := store.gen
	store.mu.Unlock()
	run := &checkpointFenceRun{
		exec:   &checkpointFenceAttempt{store: store, gen: gen},
		writer: checkpointWriter{dir: dir},
		cp:     initial,
	}
	if data := store.committed(); len(data) > 0 {
		loaded, err := loadDurableCheckpoint(data)
		if err != nil {
			t.Fatalf("committed checkpoint does not load: %v", err)
		}
		run.cp = loaded
		run.writer.adopt(data)
	}
	return run
}

func (r *checkpointFenceRun) save() error {
	return saveDurableCheckpointWithGuard(r.exec, &r.cp, r.writer.save)
}

func (r *checkpointFenceRun) add(role, content string) {
	r.cp.Messages = append(r.cp.Messages, provider.Message{Role: role, Content: content})
}

func loadCommittedCheckpoint(t *testing.T, store *checkpointFenceStore) durableCheckpoint {
	t.Helper()
	cp, err := loadDurableCheckpoint(store.committed())
	if err != nil {
		t.Fatalf("committed checkpoint does not load: %v", err)
	}
	return cp
}

func committedJournalLog(t *testing.T, store *checkpointFenceStore) string {
	t.Helper()
	var journal checkpointJournal
	if err := json.Unmarshal(store.committed(), &journal); err != nil || journal.Log == "" {
		t.Fatalf("committed checkpoint is not a journal with a log: %v", err)
	}
	return journal.Log
}

func fencedTask() durableCheckpoint {
	return durableCheckpoint{Version: 1, Messages: []provider.Message{{Role: "user", Content: "task"}}}
}

func fencedPendingTask() durableCheckpoint {
	cp := fencedTask()
	cp.Pending = []durablePendingCall{{ID: "step-1-1", Call: provider.ToolCall{ID: "c1", Name: "file_read", Arguments: "{}"}}}
	return cp
}

// A snapshot rollover whose commit fails must leave the committed anchor and
// its log intact. The replaced log is removed only after a later commit.
func TestCheckpointRolloverKeepsCommittedLogWhenCommitFails(t *testing.T) {
	store := &checkpointFenceStore{gen: 1}
	run := startCheckpointFenceRun(t, store, t.TempDir(), fencedTask())
	if err := run.save(); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= checkpointSnapshotEvery; i++ {
		run.add("assistant", fmt.Sprintf("step %d", i))
		run.cp.Batch = i
		if err := run.save(); err != nil {
			t.Fatal(err)
		}
	}
	want := loadCommittedCheckpoint(t, store)
	replaced := committedJournalLog(t, store)

	// The next save rewrites the snapshot, and the store fails to write it.
	store.setFailure(errors.New("disk full"))
	run.add("assistant", "rollover")
	run.cp.Batch++
	if err := run.save(); !errors.Is(err, autonomy.ErrBlocked) {
		t.Fatalf("failed rollover save err = %v, want ErrBlocked", err)
	}
	got, err := loadDurableCheckpoint(store.committed())
	if err != nil {
		t.Fatalf("committed checkpoint no longer loads after a failed rollover: %v", err)
	}
	if !sameCheckpoint(&want, &got) {
		t.Fatalf("failed rollover rolled the committed checkpoint back: batch %d -> %d, messages %d -> %d", want.Batch, got.Batch, len(want.Messages), len(got.Messages))
	}

	store.setFailure(nil)
	if err := run.save(); err != nil {
		t.Fatal(err)
	}
	if got := loadCommittedCheckpoint(t, store); !sameCheckpoint(&run.cp, &got) {
		t.Fatalf("committed rollover did not replay: batch %d messages %d", got.Batch, len(got.Messages))
	}
	if _, err := os.Stat(replaced); !os.IsNotExist(err) {
		t.Fatalf("replaced log %s survived a committed snapshot: %v", replaced, err)
	}
}

// A save the generation guard rejects must not add anything to replay.
func TestCheckpointRejectedSaveLeavesNoEvents(t *testing.T) {
	store := &checkpointFenceStore{gen: 1}
	run := startCheckpointFenceRun(t, store, t.TempDir(), fencedTask())
	if err := run.save(); err != nil {
		t.Fatal(err)
	}
	run.add("assistant", "first")
	if err := run.save(); err != nil {
		t.Fatal(err)
	}
	want := loadCommittedCheckpoint(t, store)
	logPath := committedJournalLog(t, store)
	before, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}

	store.bump()
	run.add("assistant", "stale attempt output")
	if err := run.save(); !errors.Is(err, ErrStaleExecutionGeneration) {
		t.Fatalf("stale save err = %v, want ErrStaleExecutionGeneration", err)
	}
	got := loadCommittedCheckpoint(t, store)
	if !sameCheckpoint(&want, &got) {
		t.Fatalf("rejected save is visible on replay: %d messages, last %q", len(got.Messages), got.Messages[len(got.Messages)-1].Content)
	}
	after, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Fatalf("rejected save appended %d bytes to the committed log", len(after)-len(before))
	}
}

// A superseded attempt and the new owner both finish the same pending call.
// Only the new owner's events may reach the committed journal.
func TestCheckpointStaleAttemptCannotInterleaveWithNewOwner(t *testing.T) {
	store := &checkpointFenceStore{gen: 1}
	dir := t.TempDir()
	stale := startCheckpointFenceRun(t, store, dir, fencedPendingTask())
	if err := stale.save(); err != nil {
		t.Fatal(err)
	}
	store.bump()
	owner := startCheckpointFenceRun(t, store, dir, durableCheckpoint{})
	owner.cp.Pending = nil
	owner.add("tool", "owner result")
	if err := owner.save(); err != nil {
		t.Fatal(err)
	}

	stale.cp.Pending = nil
	stale.add("tool", "stale result")
	if err := stale.save(); !errors.Is(err, ErrStaleExecutionGeneration) {
		t.Fatalf("stale save err = %v, want ErrStaleExecutionGeneration", err)
	}
	got, err := loadDurableCheckpoint(store.committed())
	if err != nil {
		t.Fatalf("committed checkpoint no longer loads: %v", err)
	}
	if !sameCheckpoint(&owner.cp, &got) {
		t.Fatalf("committed checkpoint is not the new owner's: %d messages, last %q", len(got.Messages), got.Messages[len(got.Messages)-1].Content)
	}
}

// A superseded attempt reaching its snapshot rollover must not remove the
// log the new owner appends to.
func TestCheckpointStaleRolloverCannotDeleteNewOwnerLog(t *testing.T) {
	store := &checkpointFenceStore{gen: 1}
	dir := t.TempDir()
	initial := fencedPendingTask()
	initial.Pending = append(initial.Pending, durablePendingCall{ID: "step-1-2", Call: provider.ToolCall{ID: "c2", Name: "file_read", Arguments: `{"path":"b"}`}})
	stale := startCheckpointFenceRun(t, store, dir, initial)
	if err := stale.save(); err != nil {
		t.Fatal(err)
	}
	store.bump()
	owner := startCheckpointFenceRun(t, store, dir, durableCheckpoint{})
	owner.add("assistant", "owner 1")
	if err := owner.save(); err != nil {
		t.Fatal(err)
	}

	// Dropping a pending call from the back makes the stale attempt's next
	// save rewrite the snapshot.
	stale.cp.Pending = stale.cp.Pending[:1]
	if err := stale.save(); !errors.Is(err, ErrStaleExecutionGeneration) {
		t.Fatalf("stale rollover err = %v, want ErrStaleExecutionGeneration", err)
	}
	owner.add("assistant", "owner 2")
	if err := owner.save(); err != nil {
		t.Fatalf("new owner's save failed after the stale attempt's rollover: %v", err)
	}
	if got := loadCommittedCheckpoint(t, store); !sameCheckpoint(&owner.cp, &got) {
		t.Fatalf("committed checkpoint is not the new owner's: %d messages", len(got.Messages))
	}
}

// The store accepts a save, then the task is requeued and the next attempt
// resumes before the accepted save's events reach the log. Those late events
// must not land in the log the new owner appends to.
func TestCheckpointLateAppendFromSupersededAttemptStaysInvisible(t *testing.T) {
	store := &checkpointFenceStore{gen: 1}
	dir := t.TempDir()
	stale := startCheckpointFenceRun(t, store, dir, fencedPendingTask())
	if err := stale.save(); err != nil {
		t.Fatal(err)
	}
	var owner *checkpointFenceRun
	stale.exec.afterCommit = func() {
		store.bump()
		owner = startCheckpointFenceRun(t, store, dir, durableCheckpoint{})
		owner.cp.Pending = nil
		owner.add("tool", "owner result")
		if err := owner.save(); err != nil {
			t.Errorf("new owner save: %v", err)
		}
	}
	stale.cp.Pending = nil
	stale.add("tool", "stale result")
	// The late append may fail once the new owner replaced the log.
	_ = stale.save()
	if owner == nil {
		t.Fatal("new owner never ran")
	}
	got, err := loadDurableCheckpoint(store.committed())
	if err != nil {
		t.Fatalf("committed checkpoint no longer loads: %v", err)
	}
	if !sameCheckpoint(&owner.cp, &got) {
		t.Fatalf("committed checkpoint is not the new owner's: %d messages, last %q", len(got.Messages), got.Messages[len(got.Messages)-1].Content)
	}
}

// A journal whose log disappeared cannot be replayed from its snapshot alone.
func TestCheckpointMissingLogIsReported(t *testing.T) {
	writer := testJournalWriter(t)
	cp := fencedTask()
	if _, err := writer.encode(&cp); err != nil {
		t.Fatal(err)
	}
	cp.Messages = append(cp.Messages, provider.Message{Role: "assistant", Content: "after snapshot"})
	anchor, err := writer.encode(&cp)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(writer.log); err != nil {
		t.Fatal(err)
	}
	if loaded, err := loadDurableCheckpoint(anchor); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing log replayed as empty: %d messages, err=%v", len(loaded.Messages), err)
	}
}

// The durable loop blocks a task whose checkpoint log is missing, names the
// cause, and runs no pending operation from the stale snapshot.
func TestDurableMissingCheckpointLogBlocksTask(t *testing.T) {
	a, sess, _, _, cfg := durableHarness(t, pendingCheckpoint())
	writer := checkpointWriter{dir: cfg.CheckpointLogDir}
	cp := pendingCheckpoint()
	cp.Version = 1
	anchor, err := writer.encode(&cp)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(writer.log); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Execution.SaveCheckpoint(anchor); err != nil {
		t.Fatal(err)
	}
	calls := 0
	a.tools.Register(&tool.Tool{Name: "perform_operation", Permission: tool.PermAuto, Handler: func(map[string]any) (string, error) {
		calls++
		return "effect", nil
	}})
	_, err = a.RunLoopWithSession(context.Background(), sess, "perform requested operation", cfg)
	if !errors.Is(err, autonomy.ErrBlocked) || !strings.Contains(err.Error(), "unreadable or unsupported task checkpoint") || !strings.Contains(err.Error(), filepath.Base(writer.log)) {
		t.Fatalf("missing checkpoint log err = %v, want ErrBlocked on load naming the log", err)
	}
	if calls != 0 {
		t.Fatalf("pending operation ran %d times from a checkpoint with a missing log", calls)
	}
}

// A journal stored by an earlier build, in the current on-disk layout, still
// loads and resumes. The resumed attempt moves to a log of its own and the
// adopted one is removed once the new snapshot is committed.
func TestCheckpointResumesExistingJournalLayout(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "checkpoint-1700000000000000000.log")
	lines := `{"kind":"messages","since":1,"added":[{"role":"assistant","content":"step 1"}]}
{"kind":"state","since":1,"state":{"version":0,"messages":null,"batch":1,"tokens":0},"changed":["batch"]}
`
	if err := os.WriteFile(logPath, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	anchor := fmt.Sprintf(`{"format":2,"snapshot":{"version":1,"messages":[{"role":"user","content":"task"}],"batch":0,"tokens":0},"log":%q}`, logPath)
	store := &checkpointFenceStore{gen: 1, stored: []byte(anchor)}

	run := startCheckpointFenceRun(t, store, dir, durableCheckpoint{})
	if run.cp.Batch != 1 || len(run.cp.Messages) != 2 || run.cp.Messages[1].Content != "step 1" {
		t.Fatalf("existing journal did not replay: batch %d messages %+v", run.cp.Batch, run.cp.Messages)
	}
	run.add("assistant", "step 2")
	run.cp.Batch = 2
	if err := run.save(); err != nil {
		t.Fatal(err)
	}
	if got := loadCommittedCheckpoint(t, store); !sameCheckpoint(&run.cp, &got) {
		t.Fatalf("resumed journal did not replay: batch %d messages %d", got.Batch, len(got.Messages))
	}
	if committedJournalLog(t, store) == logPath {
		t.Fatal("resumed attempt appended to the adopted log")
	}
	if _, err := os.Stat(logPath); !os.IsNotExist(err) {
		t.Fatalf("adopted log survived the committed snapshot: %v", err)
	}
}
