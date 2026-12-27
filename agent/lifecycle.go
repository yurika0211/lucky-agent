package agent

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yurika0211/luckyagent-runtime/config"
	"github.com/yurika0211/luckyagent-runtime/contextx"
	"github.com/yurika0211/luckyagent-runtime/embedder"
	"github.com/yurika0211/luckyagent-runtime/gateway"
	"github.com/yurika0211/luckyagent-runtime/hook"
	"github.com/yurika0211/luckyagent-runtime/mcpclient"
	"github.com/yurika0211/luckyagent-runtime/metrics"
	"github.com/yurika0211/luckyagent-runtime/proactive"
	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/rag"
	"github.com/yurika0211/luckyagent-runtime/sandbox"
	"github.com/yurika0211/luckyagent-runtime/session"
	"github.com/yurika0211/luckyagent-runtime/soul"
	"github.com/yurika0211/luckyagent-runtime/tool"
	"github.com/yurika0211/luckyagent-runtime/turn"
	"github.com/yurika0211/luckyagent-tools/autonomy"
	"github.com/yurika0211/luckyagent-tools/collab"
	"github.com/yurika0211/luckyagent-tools/computer"
	"github.com/yurika0211/luckyagent-tools/cron"
	"github.com/yurika0211/luckyagent-tools/memory"
	"github.com/yurika0211/luckyagent-tools/multimodal"
	taskstore "github.com/yurika0211/luckyagent-tools/task"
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

// TurnContext is one execution slice. The fields below are the values the
// loop and stream actually read after routing and sandbox preparation.
// Config is not stored here: LoopConfig.turn points at this value, so a
// nested copy would recurse.
type TurnContext struct {
	RunID    string
	Session  string
	Provider providerSnapshot
	Sandbox  *sandbox.Snapshot
	Ctx      context.Context
	cancel   context.CancelCauseFunc
}

// TaskExecutionContext names a durable or foreground slice. Execution is the
// existing queue handle. Checkpoint bytes stay in that handle.
type TaskExecutionContext struct {
	TaskID    string
	SessionID string
	Execution turn.DurableExecution
}

// RuntimeResources holds the prepared capabilities and owned release hooks for
// one Agent. NewWithInputs populates this bundle once; Agent fields copy its
// pointers for legacy callers until those callers read RuntimeResources directly.
type RuntimeResources struct {
	localEmbedding   *localEmbedding
	noteRetrieval    *semanticMemory
	Config           *config.Manager
	Provider         provider.Provider
	ProviderRegistry *provider.Registry
	ModelCatalog     *provider.ModelCatalog
	TokenStore       *provider.TokenStore
	Soul             *soul.Soul
	Templates        *soul.TemplateManager
	Memory           memory.RuntimeStore
	ShortTerms       memory.SessionShortTermStore
	MidTerm          memory.MidTermStore
	Sessions         *session.Manager
	Tools            *tool.Registry
	ToolServices     *tool.Services
	ToolGateway      *tool.Gateway
	Delegate         *tool.DelegateManager
	Hooks            *hook.Runner
	Gateway          *gateway.GatewayManager
	MCP              *mcpclient.Manager
	ContextWindow    *contextx.ContextWindow
	TokenEstimator   *contextx.TokenEstimator
	RAG              *rag.RAGManager
	RAGPersistence   *rag.Persistence
	StreamIndexer    *rag.StreamIndexer
	Embedders        *embedder.Registry
	CollabRegistry   *collab.Registry
	CollabManager    *collab.DelegateManager
	Metrics          *metrics.Metrics
	MediaProcessor   *multimodal.Processor
	Tasks            taskstore.Store
	ProactiveStore   *proactive.Store
	ProactiveRuntime *proactive.RuntimeService
	Cron             *cron.Engine
	CronStore        *cron.Store
	CronResults      *cron.ResultStore
	Autonomy         *autonomy.AutonomyKit
	Computer         *computer.Manager
	Sandbox          *sandbox.Manager

	hookMu       sync.Mutex // guards releaseHooks; hooks may be added after construction
	releaseHooks []func() error
	// pluginReload serializes Agent.ReloadPlugins and config-driven MCP reloads.
	pluginReload sync.Mutex
}

// AddReleaseHook registers a cleanup function to run when the Agent's
// ResourceOwner releases owned resources.
func (r *RuntimeResources) AddReleaseHook(fn func() error) {
	if r == nil || fn == nil {
		return
	}
	r.hookMu.Lock()
	defer r.hookMu.Unlock()
	r.releaseHooks = append(r.releaseHooks, fn)
}

// prependReleaseHook registers fn to run before every hook added so far. A
// background worker that uses another owned resource (for example the plugin
// watcher and the MCP manager) must stop before that resource is closed.
func (r *RuntimeResources) prependReleaseHook(fn func() error) {
	if r == nil || fn == nil {
		return
	}
	r.hookMu.Lock()
	defer r.hookMu.Unlock()
	r.releaseHooks = append([]func() error{fn}, r.releaseHooks...)
}

// Release runs registered release hooks in registration order and returns the
// first non-nil error.
func (r *RuntimeResources) Release() error {
	if r == nil {
		return nil
	}
	r.hookMu.Lock()
	hooks := append([]func() error(nil), r.releaseHooks...)
	r.hookMu.Unlock()
	var firstErr error
	for _, fn := range hooks {
		if err := fn(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// ResourceOwner coordinates admission and release for one Agent.
// Close is the only release path.
type ResourceOwner struct {
	state atomic.Int32

	mu       sync.Mutex
	inflight map[*managedTurn]struct{}
	idle     chan struct{}

	releaseOnce sync.Once
	released    atomic.Bool
	closeErr    error
	// attempt is the in-flight Close. Nil means no Close is running.
	// A finished Failed attempt is cleared so the next Close can lead.
	attempt *closeAttempt
	// releaseErr is kept after the single release call.
	releaseErr error
	release    func() error

	// persist runs after cancellation and before release. It must not use
	// the cancelled request context. Nil skips the step. Production sets
	// this to the session flush in NewWithInputs.
	persist func(context.Context) error

	// closeTimeout bounds the wait for managed turns.
	closeTimeout atomic.Int64 // nanoseconds; 0 uses defaultCloseTimeout
}

type closeAttempt struct {
	done chan struct{}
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
		release:  release,
	}
	o.state.Store(int32(LifecycleRunning))
	o.closeTimeout.Store(defaultCloseTimeout)
	return o
}

// admission is a live permit for one ResourceOwner. A parent context value
// from another owner, or a permit whose finish already ran, is not reused.
type admission struct {
	owner *ResourceOwner
	live  atomic.Bool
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
	if permit, ok := ctx.Value(admittedKey{}).(*admission); ok && permit.owner == o && permit.live.Load() {
		return ctx, func() {}, nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if Lifecycle(o.state.Load()) != LifecycleRunning {
		return nil, nil, ErrRuntimeClosing
	}
	permit := &admission{owner: o}
	permit.live.Store(true)
	ctx = context.WithValue(ctx, admittedKey{}, permit)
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
		permit.live.Store(false)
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
// not release. Concurrent callers share one result. A Failed attempt is
// cleared so a later Close can lead. Closed is terminal.
func (o *ResourceOwner) Close() error {
	if o == nil {
		return nil
	}
	o.mu.Lock()
	if o.released.Load() {
		err := o.releaseErr
		o.mu.Unlock()
		return err
	}
	if o.attempt != nil {
		wait := o.attempt.done
		o.mu.Unlock()
		<-wait
		o.mu.Lock()
		err := o.closeErr
		o.mu.Unlock()
		return err
	}
	attempt := &closeAttempt{done: make(chan struct{})}
	o.attempt = attempt
	o.state.Store(int32(LifecycleClosing))
	o.mu.Unlock()

	err := o.closeBody()

	o.mu.Lock()
	o.closeErr = err
	// A drain or persist failure leaves attempt nil so the next Close leads.
	// A release failure stays on releaseErr and released stays true.
	o.attempt = nil
	close(attempt.done)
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
			o.mu.Lock()
			if !o.released.Load() {
				o.state.Store(int32(LifecycleFailed))
			}
			o.mu.Unlock()
			return fmt.Errorf("%w", ErrCloseBusy)
		}
	}

	if o.persist != nil {
		pctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeout))
		err := o.persist(pctx)
		cancel()
		if err != nil {
			o.mu.Lock()
			if !o.released.Load() {
				o.state.Store(int32(LifecycleFailed))
			}
			o.mu.Unlock()
			return fmt.Errorf("persist during close: %w", err)
		}
	}

	var releaseErr error
	o.releaseOnce.Do(func() {
		if o.release != nil {
			releaseErr = o.release()
		}
	})
	o.mu.Lock()
	o.releaseErr = releaseErr
	o.released.Store(true)
	if releaseErr != nil {
		o.state.Store(int32(LifecycleFailed))
	} else {
		o.state.Store(int32(LifecycleClosed))
	}
	o.mu.Unlock()
	return releaseErr
}
