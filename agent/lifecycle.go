package agent

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

// Lifecycle is the process runtime state owned by ResourceOwner.
// Closed is terminal and means every owned release has finished.
// Failed means Close stopped before release because work was still using
// those resources. A later Close may retry from Failed.
type Lifecycle int32

const (
	LifecycleCreated Lifecycle = iota
	LifecycleRunning
	LifecycleClosing
	LifecycleClosed
	LifecycleFailed
)

func (s Lifecycle) String() string {
	switch s {
	case LifecycleCreated:
		return "created"
	case LifecycleRunning:
		return "running"
	case LifecycleClosing:
		return "closing"
	case LifecycleClosed:
		return "closed"
	case LifecycleFailed:
		return "failed"
	default:
		return "unknown"
	}
}

// ErrRuntimeClosing is returned when a new turn arrives after Close has
// stopped admission. It is not a successful completion.
var ErrRuntimeClosing = errors.New("runtime is closing")

// ErrCloseBusy is returned when a managed turn ignores cancellation until
// the close deadline. Owned resources stay open.
var ErrCloseBusy = errors.New("runtime close timed out with work still running")

// RuntimeResources is the process-level bundle Agent already holds.
// It is not a service locator: callers use the named fields, and it does
// not point back at Agent. Turn messages, usage, budgets, approvals, and
// tool results do not belong here.
type RuntimeResources struct {
	// compat-copy: these pointers alias Agent fields. Agent remains the
	// storage until Phase 5. There is one mutable value behind each pointer.
	Sessions any
	Tools    any
	Memory   any
	Provider any
	Sandbox  any
	Cron     any
	Autonomy any
	MCP      any
	RAG      any
}

// TurnContext is one execution slice. Snapshots are fixed when the turn is
// admitted. Mutable fields change only on this turn.
type TurnContext struct {
	// Immutable after admit.
	RunID    string
	Session  string
	Provider providerSnapshot
	Sandbox  any
	Config   LoopConfig

	// Mutable for this slice only.
	Ctx    context.Context
	cancel context.CancelCauseFunc
}

// TaskExecutionContext names a durable or foreground task. It does not copy
// the queue or the ledger. Those stay in the existing execution handle.
type TaskExecutionContext struct {
	TaskID    string
	SessionID string
	Attempt   int
	// Checkpoint is the handle already owned by the task queue. Nil for an
	// ordinary chat turn, which does not create a task context.
	Checkpoint []byte
}

// ResourceOwner coordinates admission and release for one Agent.
// Close is the only release path.
type ResourceOwner struct {
	state atomic.Int32

	mu       sync.Mutex
	inflight map[*managedTurn]struct{}
	idle     chan struct{}

	releaseOnce sync.Once
	closeErr    error
	closing     chan struct{}
	releaseErr  error
	release     func() error

	// persist runs after cancellation and before release. It must not use
	// the cancelled request context. Nil skips the step.
	persist func(context.Context) error

	// resources aliases the process bundle. It is not a lookup API.
	resources RuntimeResources

	// closeTimeout bounds the wait for managed turns. Zero means no wait
	// limit beyond the turns themselves only when they exit. Tests set it.
	closeTimeout atomic.Int64 // nanoseconds; 0 uses defaultCloseTimeout
}

type managedTurn struct {
	cancel context.CancelCauseFunc
	done   chan struct{}
}

const defaultCloseTimeout = 30_000_000_000 // 30s in ns, stored as int64

func newResourceOwner(release func() error) *ResourceOwner {
	o := &ResourceOwner{
		inflight: map[*managedTurn]struct{}{},
		idle:     make(chan struct{}),
		closing:  make(chan struct{}),
		release:  release,
	}
	o.state.Store(int32(LifecycleRunning))
	o.closeTimeout.Store(defaultCloseTimeout)
	return o
}

type admittedKey struct{}

func (o *ResourceOwner) State() Lifecycle {
	if o == nil {
		return LifecycleClosed
	}
	return Lifecycle(o.state.Load())
}

// Admit is the atomic boundary with Close. A turn that loses this race
// does not start work and does not observe a half-closed runtime.
func (o *ResourceOwner) Admit(ctx context.Context) (context.Context, func(), error) {
	if o == nil {
		if ctx == nil {
			ctx = context.Background()
		}
		return ctx, func() {}, ctx.Err()
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if _, already := ctx.Value(admittedKey{}).(struct{}); already {
		return ctx, func() {}, nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if Lifecycle(o.state.Load()) != LifecycleRunning {
		return nil, nil, ErrRuntimeClosing
	}
	ctx = context.WithValue(ctx, admittedKey{}, struct{}{})
	ctx, cancel := context.WithCancelCause(ctx)
	turn := &managedTurn{cancel: cancel, done: make(chan struct{})}
	o.inflight[turn] = struct{}{}
	finished := false
	finish := func() {
		o.mu.Lock()
		defer o.mu.Unlock()
		if finished {
			return
		}
		finished = true
		cancel(nil)
		delete(o.inflight, turn)
		close(turn.done)
		if len(o.inflight) == 0 {
			select {
			case <-o.idle:
			default:
				close(o.idle)
			}
			o.idle = make(chan struct{})
		}
	}
	return ctx, finish, nil
}

// Close stops admission, cancels managed turns, waits, persists, then
// releases owned resources once. A timeout returns ErrCloseBusy and does
// not release. Concurrent callers share one result.
func (o *ResourceOwner) Close() error {
	if o == nil {
		return nil
	}
	o.mu.Lock()
	if o.closing == nil {
		err := o.closeErr
		o.mu.Unlock()
		return err
	}
	leader := false
	state := Lifecycle(o.state.Load())
	if state == LifecycleRunning || state == LifecycleCreated || state == LifecycleFailed {
		leader = true
		o.state.Store(int32(LifecycleClosing))
	}
	wait := o.closing
	o.mu.Unlock()
	if !leader {
		<-wait
		return o.closeErr
	}
	err := o.closeBody()
	o.mu.Lock()
	o.closeErr = err
	close(o.closing)
	o.closing = nil
	o.mu.Unlock()
	return err
}

func (o *ResourceOwner) closeBody() error {
	if Lifecycle(o.state.Load()) == LifecycleClosed {
		return o.releaseErr
	}
	o.mu.Lock()
	turns := make([]*managedTurn, 0, len(o.inflight))
	for turn := range o.inflight {
		turns = append(turns, turn)
	}
	idle := o.idle
	if len(turns) == 0 {
		idle = nil
	}
	o.mu.Unlock()

	for _, turn := range turns {
		turn.cancel(ErrRuntimeClosing)
	}

	timeout := o.closeTimeout.Load()
	if timeout <= 0 {
		timeout = defaultCloseTimeout
	}
	if idle != nil {
		timer := time.NewTimer(time.Duration(timeout))
		select {
		case <-idle:
			timer.Stop()
		case <-timer.C:
			o.state.Store(int32(LifecycleFailed))
			return fmt.Errorf("%w", ErrCloseBusy)
		}
	}

	if o.persist != nil {
		pctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeout))
		err := o.persist(pctx)
		cancel()
		if err != nil {
			o.state.Store(int32(LifecycleFailed))
			return fmt.Errorf("persist during close: %w", err)
		}
	}

	var releaseErr error
	o.releaseOnce.Do(func() {
		if o.release != nil {
			releaseErr = o.release()
		}
		o.releaseErr = releaseErr
	})
	if releaseErr != nil {
		o.state.Store(int32(LifecycleFailed))
		return releaseErr
	}
	o.state.Store(int32(LifecycleClosed))
	return o.releaseErr
}
