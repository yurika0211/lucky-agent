package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/yurika0211/luckyagent-runtime/turn"
	"github.com/yurika0211/luckyagent-tools/autonomy"
)

var (
	// ErrProactiveSuspended indicates a proactive task paused cleanly at a safe checkpoint.
	ErrProactiveSuspended = errors.New("proactive task suspended at safe checkpoint")
	// ErrStaleExecutionGeneration indicates a checkpoint or turn write used an outdated generation.
	ErrStaleExecutionGeneration = errors.New("stale execution generation")
	// ErrStaleSessionOwnership indicates a write came from a superseded session owner or generation.
	ErrStaleSessionOwnership = errors.New("stale session ownership")
)

// ProactiveCheckpointGuard is an optional extension on turn.DurableExecution
// for proactive tasks that support safe checkpoint suspension and generation fencing.
type ProactiveCheckpointGuard interface {
	ShouldPause() (reason string, paused bool)
	ExecutionGeneration() int64
	CommitCheckpoint(data []byte, generation int64) error
}

// SessionOwner identifies who currently holds write authority for a session.
type SessionOwner string

const (
	SessionOwnerBackground  SessionOwner = "background"
	SessionOwnerInteractive SessionOwner = "interactive"
)

// SessionOwnership tracks generation-fenced ownership of a proactive session.
// Opening or viewing a session only sets Viewed without transferring ownership;
// only an explicit first user Query triggers takeover at a safe checkpoint.
type SessionOwnership struct {
	SessionID         string
	Generation        int64
	Owner             SessionOwner
	Viewed            bool
	LastViewedAt      time.Time
	TakeoverRequested bool
}

// SessionOwnershipRegistry coordinates background vs interactive session ownership.
type SessionOwnershipRegistry struct {
	mu       sync.Mutex
	sessions map[string]*SessionOwnership
	waiters  map[string]chan struct{}
}

// NewSessionOwnershipRegistry creates a thread-safe ownership registry.
func NewSessionOwnershipRegistry() *SessionOwnershipRegistry {
	return &SessionOwnershipRegistry{
		sessions: make(map[string]*SessionOwnership),
		waiters:  make(map[string]chan struct{}),
	}
}

// AcquireBackground claims or refreshes background ownership for a session.
func (r *SessionOwnershipRegistry) AcquireBackground(sessionID string) (int64, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return 0, errors.New("session_id is required")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	cur, ok := r.sessions[sessionID]
	if !ok {
		cur = &SessionOwnership{
			SessionID:  sessionID,
			Generation: 1,
			Owner:      SessionOwnerBackground,
		}
		r.sessions[sessionID] = cur
		return cur.Generation, nil
	}
	if cur.Owner == SessionOwnerInteractive {
		return 0, fmt.Errorf("%w: session %s is owned by interactive user", ErrStaleSessionOwnership, sessionID)
	}
	cur.Generation++
	cur.Owner = SessionOwnerBackground
	cur.TakeoverRequested = false
	return cur.Generation, nil
}

// MarkViewed records that the user opened or marked the session read without
// taking ownership away from a running background task.
func (r *SessionOwnershipRegistry) MarkViewed(sessionID string, now time.Time) SessionOwnership {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	cur, ok := r.sessions[sessionID]
	if !ok {
		cur = &SessionOwnership{
			SessionID:  sessionID,
			Generation: 1,
			Owner:      SessionOwnerInteractive,
		}
		r.sessions[sessionID] = cur
	}
	cur.Viewed = true
	cur.LastViewedAt = now
	return *cur
}

// ReleaseBackgroundCheckpoint notifies any pending takeover that the background
// task reached a safe checkpoint and released its generation.
func (r *SessionOwnershipRegistry) ReleaseBackgroundCheckpoint(sessionID string, generation int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	cur, ok := r.sessions[sessionID]
	if !ok {
		return fmt.Errorf("session %s not found", sessionID)
	}
	if cur.Owner != SessionOwnerBackground || cur.Generation != generation {
		return fmt.Errorf("%w: generation %d is not current (%s gen %d)", ErrStaleSessionOwnership, generation, cur.Owner, cur.Generation)
	}
	cur.Generation++
	cur.Owner = SessionOwnerInteractive
	cur.TakeoverRequested = false
	if ch, ok := r.waiters[sessionID]; ok {
		close(ch)
		delete(r.waiters, sessionID)
	}
	return nil
}

// RequestTakeover is called only when the user sends their first new Query.
// If a background task holds the session, it requests pause at the next safe
// checkpoint, waits for release, and atomically switches to interactive ownership
// with a bumped generation (without inheriting background pre-authorizations).
func (r *SessionOwnershipRegistry) RequestTakeover(ctx context.Context, sessionID string) (int64, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return 0, errors.New("session_id is required")
	}
	r.mu.Lock()
	cur, ok := r.sessions[sessionID]
	if !ok {
		cur = &SessionOwnership{
			SessionID:  sessionID,
			Generation: 1,
			Owner:      SessionOwnerInteractive,
		}
		r.sessions[sessionID] = cur
		r.mu.Unlock()
		return cur.Generation, nil
	}
	if cur.Owner == SessionOwnerInteractive {
		gen := cur.Generation
		r.mu.Unlock()
		return gen, nil
	}
	cur.TakeoverRequested = true
	ch, exists := r.waiters[sessionID]
	if !exists {
		ch = make(chan struct{})
		r.waiters[sessionID] = ch
	}
	r.mu.Unlock()

	select {
	case <-ch:
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.sessions[sessionID].Generation, nil
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

// CommitTurn verifies that the caller's (owner, generation) is still current.
func (r *SessionOwnershipRegistry) CommitTurn(sessionID string, owner SessionOwner, generation int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	cur, ok := r.sessions[sessionID]
	if !ok {
		return fmt.Errorf("session %s not found", sessionID)
	}
	if cur.Owner != owner || cur.Generation != generation {
		return fmt.Errorf("%w: expected (%s, gen %d), got (%s, gen %d)", ErrStaleSessionOwnership, cur.Owner, cur.Generation, owner, generation)
	}
	return nil
}

// Snapshot returns a copy of the current ownership state.
func (r *SessionOwnershipRegistry) Snapshot(sessionID string) (SessionOwnership, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	cur, ok := r.sessions[sessionID]
	if !ok {
		return SessionOwnership{}, false
	}
	return *cur, true
}

func saveDurableCheckpointWithGuard(exec turn.DurableExecution, cp *durableCheckpoint, encode func(*durableCheckpoint) ([]byte, error)) error {
	if guard, ok := exec.(ProactiveCheckpointGuard); ok {
		cp.ExecutionGeneration = guard.ExecutionGeneration()
	}
	data, err := encode(cp)
	if err == nil {
		if guard, ok := exec.(ProactiveCheckpointGuard); ok {
			err = guard.CommitCheckpoint(data, cp.ExecutionGeneration)
		} else {
			err = exec.SaveCheckpoint(data)
		}
	}
	if err != nil {
		if errors.Is(err, ErrStaleExecutionGeneration) {
			return err
		}
		return fmt.Errorf("%w: checkpoint persistence failed: %v", autonomy.ErrBlocked, err)
	}
	return nil
}

func checkDurablePauseBoundary(ctx context.Context, cfg LoopConfig, save func() error) error {
	if pauseGuard, ok := cfg.Execution.(ProactiveCheckpointGuard); ok {
		if reason, paused := pauseGuard.ShouldPause(); paused {
			if err := save(); err != nil {
				return err
			}
			return fmt.Errorf("%w: %s", ErrProactiveSuspended, reason)
		}
	}
	if err := ctx.Err(); err != nil {
		return durableProviderError(ctx, err)
	}
	return nil
}
