package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	orchautonomy "github.com/yurika0211/luckyagent-orchestrator/autonomy"
	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/session"
	"github.com/yurika0211/luckyagent-runtime/tool"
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

// saveDurableCheckpointWithGuard hands save the fenced commit for this
// execution. save must not make any part of cp visible to replay before that
// commit succeeds.
func saveDurableCheckpointWithGuard(exec turn.DurableExecution, cp *durableCheckpoint, save func(*durableCheckpoint, func([]byte) error) error) error {
	commit := exec.SaveCheckpoint
	if guard, ok := exec.(ProactiveCheckpointGuard); ok {
		cp.ExecutionGeneration = guard.ExecutionGeneration()
		generation := cp.ExecutionGeneration
		commit = func(data []byte) error {
			return guard.CommitCheckpoint(data, generation)
		}
	}
	if err := save(cp, commit); err != nil {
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
	if exec, ok := cfg.Execution.(*runtimeProactiveExecution); ok && exec.agent != nil {
		if err := exec.agent.admitProactiveModelCall(cfg, nil, 0, save); err != nil {
			return err
		}
	}
	return nil
}

// proactivePauseCheckFunc reports whether a proactive task must pause at the
// next safe checkpoint and, if so, why.
type proactivePauseCheckFunc func(taskID string, generation int64) (string, bool)

// SetProactivePauseChecker registers a host-level pause/revocation check
// evaluated at every durable safe checkpoint before model and tool calls.
// Passing nil removes the checker. Close also removes it.
func (a *Agent) SetProactivePauseChecker(fn func(taskID string, generation int64) (string, bool)) {
	if a == nil {
		return
	}
	if fn == nil {
		a.proactivePauseChecker.Store(nil)
		return
	}
	check := proactivePauseCheckFunc(fn)
	a.proactivePauseChecker.Store(&check)
}

func (a *Agent) checkProactivePause(taskID string, generation int64) (string, bool) {
	if a == nil {
		return "", false
	}
	if check := a.proactivePauseChecker.Load(); check != nil && *check != nil {
		return (*check)(taskID, generation)
	}
	return "", false
}

func isProactiveTaskID(a *Agent, taskID string) bool {
	if a == nil || a.autonomy == nil || a.autonomy.Queue() == nil {
		return false
	}
	task, ok := a.autonomy.Queue().Get(taskID)
	if !ok {
		return false
	}
	if task.IntentSeq > 0 || task.Metadata["proposal_id"] != "" {
		return true
	}
	for _, tag := range task.Tags {
		if tag == "proactive" {
			return true
		}
	}
	return false
}

type runtimeProactiveExecution struct {
	turn.DurableExecution
	taskID string
	agent  *Agent
}

func (r *runtimeProactiveExecution) ExecutionGeneration() int64 {
	if r == nil || r.agent == nil || r.agent.autonomy == nil || r.agent.autonomy.Queue() == nil {
		return 1
	}
	if task, ok := r.agent.autonomy.Queue().Get(r.taskID); ok && task.ExecutionGeneration > 0 {
		return task.ExecutionGeneration
	}
	return 1
}

func (r *runtimeProactiveExecution) ShouldPause() (string, bool) {
	if r == nil {
		return "", false
	}
	gen := int64(1)
	if r.agent != nil && r.agent.autonomy != nil && r.agent.autonomy.Queue() == nil {
		return "", false
	}
	if r.agent != nil && r.agent.autonomy != nil && r.agent.autonomy.Queue() != nil {
		task, ok := r.agent.autonomy.Queue().Get(r.taskID)
		if !ok {
			return "task missing", true
		}
		if task.ExecutionGeneration > 0 {
			gen = task.ExecutionGeneration
		}
		if task.State == orchautonomy.TaskSuspended {
			reason := strings.TrimSpace(task.PauseReason)
			if reason == "" {
				reason = "task suspended"
			}
			return reason, true
		}
		if task.State != orchautonomy.TaskInProgress {
			return "task no longer in progress", true
		}
	}
	if r.agent != nil {
		if reason, paused := r.agent.checkProactivePause(r.taskID, gen); paused {
			return reason, true
		}
	}
	return "", false
}

func (r *runtimeProactiveExecution) CommitCheckpoint(data []byte, generation int64) error {
	if r == nil {
		return ErrStaleExecutionGeneration
	}
	if r.agent != nil && r.agent.autonomy != nil && r.agent.autonomy.Queue() != nil {
		task, ok := r.agent.autonomy.Queue().Get(r.taskID)
		if !ok || task.State != orchautonomy.TaskInProgress || (task.ExecutionGeneration > 0 && task.ExecutionGeneration != generation) {
			return ErrStaleExecutionGeneration
		}
	}
	return r.SaveCheckpoint(data)
}

func (a *Agent) admitDurableCall(ctx context.Context, cfg LoopConfig, cp *durableCheckpoint, estimatedTokens int, save func() error) error {
	if err := checkDurablePauseBoundary(ctx, cfg, save); err != nil {
		return err
	}
	return a.admitProactiveModelCall(cfg, cp, estimatedTokens, save)
}

func (a *Agent) admitProactiveModelCall(cfg LoopConfig, cp *durableCheckpoint, estimatedTokens int, save func() error) error {
	if a == nil || cfg.Foreground || a.autonomy == nil || a.autonomy.Queue() == nil {
		return nil
	}
	if _, ok := cfg.Execution.(*runtimeProactiveExecution); !ok {
		return nil
	}
	taskSnap, err := cfg.Execution.Snapshot()
	if err != nil {
		if save != nil {
			_ = save()
		}
		return fmt.Errorf("%w: execution snapshot unavailable: %v", autonomy.ErrBlocked, err)
	}
	task, ok := a.autonomy.Queue().Get(taskSnap.ID)
	if !ok {
		if save != nil {
			_ = save()
		}
		return fmt.Errorf("%w: proactive task %s missing from queue", autonomy.ErrBlocked, taskSnap.ID)
	}
	if task.IntentSeq <= 0 {
		return nil
	}
	var gen int64
	if cp != nil && cp.ExecutionGeneration > 0 {
		gen = cp.ExecutionGeneration
	} else if task.ExecutionGeneration > 0 {
		gen = task.ExecutionGeneration
	} else {
		gen = 1
	}
	if err := a.autonomy.Queue().AdmitProactiveCall(taskSnap.ID, gen, estimatedTokens, time.Now().UTC()); err != nil {
		if save != nil {
			_ = save()
		}
		return fmt.Errorf("%w: %v", autonomy.ErrBlocked, err)
	}
	return nil
}

func (a *Agent) finishProactiveModelCall(cfg LoopConfig, cp *durableCheckpoint, reservedTokens, actualTokens int, elapsed time.Duration) {
	if a == nil || cfg.Foreground || a.autonomy == nil || a.autonomy.Queue() == nil {
		return
	}
	if _, ok := cfg.Execution.(*runtimeProactiveExecution); !ok {
		return
	}
	taskSnap, err := cfg.Execution.Snapshot()
	if err != nil {
		return
	}
	task, ok := a.autonomy.Queue().Get(taskSnap.ID)
	if !ok || task.IntentSeq <= 0 {
		return
	}
	gen := cp.ExecutionGeneration
	if gen <= 0 {
		gen = 1
	}
	_ = a.autonomy.Queue().FinishProactiveCall(taskSnap.ID, gen, reservedTokens, actualTokens, elapsed)
}

func (a *Agent) recordForegroundUsage(cfg LoopConfig, tokens int) {
	if a == nil || cfg.Execution != nil || tokens <= 0 || a.autonomy == nil || a.autonomy.Queue() == nil {
		return
	}
	a.autonomy.Queue().RecordForegroundTokens(tokens)
}

func estimateTextReserveTokens(text string, outputReserve int) int {
	est := len(strings.TrimSpace(text))/4 + outputReserve
	if est < outputReserve {
		return outputReserve
	}
	return est
}

func estimateProactiveRequestTokens(messages []provider.Message, toolCount int, outputReserve int) int {
	totalChars := 0
	for _, m := range messages {
		totalChars += len(m.Content) + 64
	}
	// Each tool schema definition contributes roughly ~160 tokens on average.
	toolTokens := toolCount * 160
	est := totalChars/4 + toolTokens + outputReserve
	if est < outputReserve+toolTokens {
		return outputReserve + toolTokens
	}
	return est
}

const (
	investigateMaxTotalModelCalls     = 4
	investigateMaxTotalToolCalls      = 4
	investigateSynthesisReserveTokens = 3000
	investigateOutputReserveTokens    = 512
)

var proactiveInvestigateReadOnlyWhitelist = map[string]bool{
	"file_read":  true,
	"file_list":  true,
	"rag_search": true,
}

func isProactiveInvestigateMode(cfg LoopConfig, routingText, taskDesc string) bool {
	if _, ok := cfg.Execution.(*runtimeProactiveExecution); !ok {
		return false
	}
	return strings.Contains(routingText, "[MODE: investigate — READ-ONLY]") ||
		strings.Contains(taskDesc, "[MODE: investigate — READ-ONLY]")
}

func buildDurableTurnMessages(
	ctx context.Context,
	a *Agent,
	routingText string,
	cp *durableCheckpoint,
	cfg LoopConfig,
	snapshot providerSnapshot,
	save func() error,
) ([]provider.Message, error) {
	if err := a.compactDurableCheckpoint(ctx, routingText, cp, cfg, snapshot, save); err != nil {
		return nil, durableProviderError(ctx, err)
	}
	currentTask, err := cfg.Execution.Snapshot()
	if err != nil {
		return nil, err
	}
	history := append(durableHistory(cp), durableTaskState(currentTask, cp))
	return a.durableContext(history, routingText, currentTask.AcceptanceCriteria)
}

func finishInvestigateLoop(isInvestigate bool, cp *durableCheckpoint, finish func() (*LoopResult, error), result *LoopResult) (*LoopResult, error) {
	if isInvestigate {
		if strings.TrimSpace(cp.Candidate) != "" {
			if cp.Verification == nil {
				cp.Verification = &durableVerification{
					Status:   "complete",
					Reason:   "Bounded read-only investigation completed",
					Evidence: []string{cp.Candidate},
				}
			}
			return finish()
		}
		return result, fmt.Errorf("%w: investigate exceeded cumulative step limit", autonomy.ErrBlocked)
	}
	return result, autonomy.ErrYield
}

func buildInitialDurableMessages(
	ctx context.Context,
	a *Agent,
	sess *session.Session,
	input UserTurnInput,
	cfg LoopConfig,
	snapshot providerSnapshot,
	isInvestigate bool,
) ([]provider.Message, error) {
	var msgs []provider.Message
	if isInvestigate {
		msgs = []provider.Message{
			{Role: "system", Content: "You are a concise read-only investigator. Inspect only the target files/queries with 1-3 read-only tool calls (file_read, file_list, rag_search) and immediately report a crisp 1-2 sentence actionable finding with concrete file/line evidence."},
			input.Message,
		}
	} else {
		opts := defaultContextBuildOptions()
		opts.DisabledTools = cfg.DisabledTools
		msgs = a.buildContextMessagesForInputWithProvider(ctx, sess, input, opts, snapshot)
	}
	if sess != nil {
		if err := sess.AddProviderMessageWithError(input.Message); err != nil {
			return nil, sessionError(err)
		}
	}
	return msgs, nil
}

func prepareProactiveModelStep(
	ctx context.Context,
	a *Agent,
	cfg LoopConfig,
	cp *durableCheckpoint,
	messages []provider.Message,
	opts provider.CallOptions,
	isInvestigate bool,
	save func() error,
) ([]provider.Message, provider.CallOptions, int, error) {
	if isInvestigate && cp.ProactiveModelCalls >= investigateMaxTotalModelCalls {
		return nil, opts, 0, fmt.Errorf("%w: investigate cumulative model call limit (%d) reached", autonomy.ErrBlocked, investigateMaxTotalModelCalls)
	}
	callOpts := opts
	callMessages := messages
	reserve := estimateProactiveRequestTokens(callMessages, len(callOpts.Tools), investigateOutputReserveTokens)
	if isInvestigate && shouldWrapUpInvestigate(a, cfg, cp, reserve) {
		callOpts.Tools = nil
		callMessages = append(append([]provider.Message(nil), messages...), provider.Message{
			Role:    "user",
			Content: "Budget or tool-call limit reached. Summarize your concrete read-only findings now without calling any tools.",
		})
		reserve = estimateProactiveRequestTokens(callMessages, 0, investigateOutputReserveTokens)
	}
	if err := a.admitDurableCall(ctx, cfg, cp, reserve, save); err != nil {
		return nil, opts, 0, err
	}
	cp.ProactiveModelCalls++
	// Durable/foreground slices rebuild messages from checkpoints; inject the
	// fresh goal snapshot on every model step so resumed tasks see updates.
	callMessages = injectProtectedGoalContext(ctx, callMessages)
	return callMessages, callOpts, reserve, nil
}

func shouldWrapUpInvestigate(a *Agent, cfg LoopConfig, cp *durableCheckpoint, estTokens int) bool {
	if cp == nil {
		return false
	}
	if cp.ProactiveToolCalls >= investigateMaxTotalToolCalls || cp.ProactiveModelCalls >= investigateMaxTotalModelCalls-1 {
		return true
	}
	if a != nil && a.autonomy != nil && a.autonomy.Queue() != nil && cfg.Execution != nil {
		if snap, err := cfg.Execution.Snapshot(); err == nil {
			if task, ok := a.autonomy.Queue().Get(snap.ID); ok && task.MaxTokens > 0 {
				remaining := task.MaxTokens - task.TokensUsed
				if remaining <= estTokens+investigateSynthesisReserveTokens {
					return true
				}
			}
		}
	}
	return false
}

var proactiveInvestigateWriteTools = []string{
	"file_write", "file_patch", "file_edit", "file_delete",
	"write_file", "edit_file", "patch_file", "delete_file",
	"terminal", "shell", "bash", "exec", "run_command",
	"autonomy", "delegate_task", "delegate_parallel", "plugin_agent", "subagent",
	"skill_install", "memory_write", "cron", "git_commit", "git_push",
}

func applyProactiveInvestigateReadOnly(owner *Agent, userInput string, metadata map[string]string, cfg *LoopConfig) {
	if cfg == nil {
		return
	}
	isInvestigate := strings.EqualFold(strings.TrimSpace(metadata["proactive_mode"]), "investigate") ||
		strings.Contains(userInput, "[MODE: investigate — READ-ONLY]")
	if !isInvestigate {
		return
	}
	if cfg.MaxIterations <= 0 || cfg.MaxIterations > 8 {
		cfg.MaxIterations = 8
	}
	if cfg.RepeatToolCallLimit <= 0 || cfg.RepeatToolCallLimit > 2 {
		cfg.RepeatToolCallLimit = 2
	}
	if cfg.DuplicateFetchLimit <= 0 || cfg.DuplicateFetchLimit > 2 {
		cfg.DuplicateFetchLimit = 2
	}
	disabled := append([]string(nil), cfg.DisabledTools...)
	disabled = append(disabled, proactiveInvestigateWriteTools...)
	if owner != nil {
		if owner.tools != nil {
			// Enforce capability/permission-based read-only filtering: only
			// auto-approved builtin tools in the minimal read-only set are
			// permitted; all others are disabled. (Note: file_read and
			// file_list declare PermAuto+CatBuiltin without ParallelSafe.)
			for _, item := range owner.tools.ListEnabled() {
				if item == nil {
					continue
				}
				capableReadOnly := item.Permission == tool.PermAuto &&
					(item.Category == "" || item.Category == tool.CatBuiltin)
				if !capableReadOnly || !proactiveInvestigateReadOnlyWhitelist[item.Name] {
					disabled = append(disabled, item.Name)
				}
			}
		}
		if exploreCfg, err := owner.resolveSubagentRole("explore", "", false); err == nil {
			disabled = append(disabled, exploreCfg.DisabledTools...)
			if len(exploreCfg.BlockedActions) > 0 {
				if cfg.BlockedActions == nil {
					cfg.BlockedActions = make(map[string][]string, len(exploreCfg.BlockedActions))
				}
				for k, v := range exploreCfg.BlockedActions {
					cfg.BlockedActions[k] = append([]string(nil), v...)
				}
			}
		}
	}
	cfg.DisabledTools = normalizeToolNameList(disabled)
}
