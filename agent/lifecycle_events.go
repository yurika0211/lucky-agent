package agent

import (
	"context"
	"time"

	"github.com/yurika0211/luckyagent-runtime/session"
)

// AgentLifecycleEvent names a built-in session lifecycle point. These events
// are emitted by the agent core at boundaries shared by normal, streaming,
// durable and foreground execution; external tool hooks stay at tool edges.
type AgentLifecycleEvent string

const (
	LifecycleEventSessionStart AgentLifecycleEvent = "SessionStart"
	LifecycleEventBeforeTurn   AgentLifecycleEvent = "BeforeTurn"
	LifecycleEventBeforeModel  AgentLifecycleEvent = "BeforeModel"
	LifecycleEventTurnEnd      AgentLifecycleEvent = "TurnEnd"
)

// AgentLifecyclePayload carries the built-in goal snapshot (when goal mode is
// active) to in-process observers.
type AgentLifecyclePayload struct {
	Event     AgentLifecycleEvent
	SessionID string
	Source    string
	Goal      GoalSnapshot
	HasGoal   bool
	At        time.Time
}

// AgentLifecycleObserver receives lifecycle events. Observers must be fast and
// must not call back into the agent loop synchronously.
type AgentLifecycleObserver func(ctx context.Context, payload AgentLifecyclePayload)

type lifecycleObserverEntry struct {
	id uint64
	fn AgentLifecycleObserver
}

// AddLifecycleObserver registers an in-process lifecycle observer and returns
// an unsubscribe function. It is intended for runtime instrumentation and tests.
func (a *Agent) AddLifecycleObserver(fn AgentLifecycleObserver) func() {
	if a == nil || fn == nil {
		return func() {}
	}
	a.lifecycleMu.Lock()
	a.lifecycleNextID++
	id := a.lifecycleNextID
	a.lifecycleObservers = append(a.lifecycleObservers, lifecycleObserverEntry{id: id, fn: fn})
	a.lifecycleMu.Unlock()
	return func() {
		a.lifecycleMu.Lock()
		defer a.lifecycleMu.Unlock()
		for i, entry := range a.lifecycleObservers {
			if entry.id == id {
				a.lifecycleObservers = append(a.lifecycleObservers[:i], a.lifecycleObservers[i+1:]...)
				return
			}
		}
	}
}

func (a *Agent) emitAgentLifecycle(ctx context.Context, sessionID, source string, event AgentLifecycleEvent) {
	if a == nil {
		return
	}
	a.lifecycleMu.RLock()
	observers := append([]lifecycleObserverEntry(nil), a.lifecycleObservers...)
	a.lifecycleMu.RUnlock()
	if len(observers) == 0 {
		return
	}
	snap, hasGoal := goalSnapshotFromContext(ctx)
	payload := AgentLifecyclePayload{
		Event:     event,
		SessionID: sessionID,
		Source:    source,
		Goal:      snap,
		HasGoal:   hasGoal,
		At:        time.Now().UTC(),
	}
	for _, observe := range observers {
		if observe.fn != nil {
			observe.fn(ctx, payload)
		}
	}
}

func (a *Agent) emitAgentLifecycleForSession(ctx context.Context, sess *session.Session, source string, event AgentLifecycleEvent) {
	sessionID := ""
	if sess != nil {
		sessionID = sess.ID
	}
	a.emitAgentLifecycle(ctx, sessionID, source, event)
}
