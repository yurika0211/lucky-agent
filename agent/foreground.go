package agent

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	autonomybridge "github.com/yurika0211/luckyagent-runtime/autonomy"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/yurika0211/lucky-agent/agent/textcall"
	"github.com/yurika0211/luckyagent-runtime/config"
	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/session"
	"github.com/yurika0211/luckyagent-runtime/turn"
	"github.com/yurika0211/luckyagent-tools/autonomy"
)

func (a *Agent) useForeground(sess *session.Session, cfg LoopConfig) bool {
	if !cfg.Foreground || cfg.Ephemeral || cfg.Execution != nil || sess == nil || a.cfg == nil {
		return false
	}
	switch cfg.Source {
	case "autonomy", "delegate", "heartbeat", "cron":
		return false
	}
	return true
}

func sendForegroundEvent(ctx context.Context, events chan<- ChatEvent, event ChatEvent) {
	select {
	case events <- event:
	case <-ctx.Done():
	}
}

func emitForeground(cfg LoopConfig, event ChatEvent) {
	if cfg.emit != nil {
		cfg.emit(cfg.eventContext, event)
	}
}

func (a *Agent) foregroundPolicy() autonomy.RunPolicy {
	p := autonomy.DefaultRunPolicy()
	p.MaxTotalTime, p.RetryInitial, p.RetryMax = time.Hour, time.Second, 30*time.Second
	c := config.DefaultForegroundConfig()
	if a.cfg != nil {
		c = a.cfg.Get().Agent.Foreground
	}
	if c.MaxSlices > 0 {
		p.MaxSlices = c.MaxSlices
	}
	if c.MaxTotalSeconds > 0 {
		p.MaxTotalTime = time.Duration(c.MaxTotalSeconds) * time.Second
	}
	if c.MaxRetries != nil {
		p.MaxRetries = *c.MaxRetries
	}
	return p
}

func (a *Agent) openForeground(sess *session.Session) (*autonomy.TaskQueue, error) {
	q := autonomy.NewTaskQueue(8)
	q.SetRunPolicy(a.foregroundPolicy())
	name := fmt.Sprintf("%x.json", sha256.Sum256([]byte(sess.ID)))
	_, err := q.EnablePersistence(filepath.Join(a.cfg.HomeDir(), "runtime", "foreground", name))
	if err == nil {
		err = q.SetSessionInitializer(func(*autonomy.QueueTask) (string, error) {
			return sess.ID, nil
		})
	}
	if err == nil {
		err = q.CompactCompleted(10)
	}
	if err == nil {
		for _, task := range q.ListByState(autonomy.TaskReady) {
			for _, op := range task.Operations {
				if op.State != "started" {
					continue
				}
				// A read-only operation has no side effect to reconcile, so
				// recovery replays it instead of blocking the task.
				if a.durableReplaySafeCall(op.Name, op.Arguments) {
					continue
				}
				err = q.Block(task.ID, "中断操作 "+op.ID+" 没有确认结果，需先核对")
				break
			}
			if err != nil {
				break
			}
		}
	}
	return q, err
}

// runForeground owns the entire execution lifetime. The store is deliberately
// separate from autonomy: no dispatcher ever polls these records.
func (a *Agent) runForeground(ctx context.Context, sess *session.Session, input UserTurnInput, cfg LoopConfig, snapshot providerSnapshot) (*LoopResult, error) {
	a.ensureLifecycle()
	admitted, admitDone, admitErr := a.lifecycle.Admit(ctx)
	if admitErr != nil {
		return nil, admitErr
	}
	ctx = admitted
	if _, loaded := a.foregroundActive.LoadOrStore(sess.ID, struct{}{}); loaded {
		admitDone()
		return nil, fmt.Errorf("该会话已有前台任务正在运行，请先等待或取消")
	}
	defer a.foregroundActive.Delete(sess.ID)
	defer admitDone()
	q, err := a.openForeground(sess)
	if err != nil {
		return nil, fmt.Errorf("前台恢复记录不可用: %w", err)
	}

	var task *autonomy.QueueTask
	text := strings.TrimSpace(input.OriginalText)
	if len(input.Attachments) > 0 {
		text = ""
	}
	switch {
	case text == "查看前台任务":
		tasks := q.ListAll()
		sort.Slice(tasks, func(i, j int) bool { return tasks[i].CreatedAt.After(tasks[j].CreatedAt) })
		var lines []string
		for _, t := range tasks {
			if !foregroundScopeMatches(t, input.Scope) {
				continue
			}
			lines = append(lines, foregroundTaskStatus(t))
			if len(lines) == 10 {
				break
			}
		}
		if len(lines) == 0 {
			lines = append(lines, "该会话没有前台任务记录。")
		}
		return &LoopResult{Response: strings.Join(lines, "\n"), State: StateDone, foregroundControl: true}, nil
	case text == "继续前台任务" || strings.HasPrefix(text, "继续前台任务 "):
		id := strings.TrimSpace(strings.TrimPrefix(text, "继续前台任务"))
		for _, t := range q.ListAll() {
			if !foregroundScopeMatches(t, input.Scope) {
				continue
			}
			if id != "" && t.ID != id {
				continue
			}
			if t.State == autonomy.TaskDone {
				if id != "" {
					return &LoopResult{Response: t.Result, State: StateDone, Verified: t.Verified, Verification: t.Verification, foregroundControl: true}, nil
				}
				continue
			}
			if task == nil || t.CreatedAt.After(task.CreatedAt) {
				task = t
			}
		}
		if task == nil {
			return nil, fmt.Errorf("没有可恢复的前台任务；发送“查看前台任务”检查记录")
		}
		if task.State != autonomy.TaskBlocked {
			if err := q.Block(task.ID, "用户请求恢复"); err != nil {
				return nil, err
			}
		}
		if err := q.Unblock(task.ID); err != nil {
			return nil, fmt.Errorf("%s\n恢复前需要核对中断操作: %w", foregroundTaskStatus(task), err)
		}
		if err := json.Unmarshal([]byte(task.Description), &input); err != nil {
			return nil, fmt.Errorf("无法恢复原始请求: %w", err)
		}
		input = input.Normalize()
		snapshot = a.providerSnapshotForTurn(input.RoutingText)
	case strings.HasPrefix(text, "处理前台操作 "):
		var request struct {
			TaskID      string `json:"task_id"`
			OperationID string `json:"operation_id"`
			Resolution  string `json:"resolution"`
			Result      string `json:"result"`
		}
		if err := json.Unmarshal([]byte(strings.TrimPrefix(text, "处理前台操作 ")), &request); err != nil {
			return nil, fmt.Errorf("处理前台操作需要 JSON: %w", err)
		}
		t, ok := q.Get(request.TaskID)
		if !ok || !foregroundScopeMatches(t, input.Scope) {
			return nil, fmt.Errorf("该会话范围内没有此任务")
		}
		if err := q.ResolveOperation(request.TaskID, request.OperationID, request.Resolution, request.Result); err != nil {
			return nil, err
		}
		return &LoopResult{Response: "操作处理决定已保存；发送“继续前台任务 " + request.TaskID + "”恢复执行。", State: StateDone, foregroundControl: true}, nil
	default:
		data, err := json.Marshal(input)
		if err != nil {
			return nil, err
		}
		policy := a.foregroundPolicy()
		metadata := map[string]string{
			"foreground_source":            foregroundSource(input),
			"foreground_max_slices":        strconv.Itoa(policy.MaxSlices),
			"foreground_max_total_seconds": strconv.Itoa(int(policy.MaxTotalTime / time.Second)),
		}
		task, _, err = q.AddWithAcceptance(input.RoutingText, string(data), autonomy.PriorityNormal, nil, metadata, nil)
		if err != nil {
			return nil, err
		}
	}

	return a.runForegroundTask(ctx, sess, input, cfg, snapshot, q, task)
}

func foregroundSource(input UserTurnInput) string {
	source := strings.ToLower(strings.TrimSpace(input.Scope.Platform))
	if source == "" {
		return "cli"
	}
	return source
}

// runForegroundTask executes one persisted task. Both request-bound turns and
// explicitly enabled startup recovery use this path so their checkpoint and
// budget semantics stay identical.
func (a *Agent) runForegroundTask(ctx context.Context, sess *session.Session, input UserTurnInput, cfg LoopConfig, snapshot providerSnapshot, q *autonomy.TaskQueue, task *autonomy.QueueTask) (*LoopResult, error) {
	sanitizeLoopConfig(&cfg)
	a.applyIntentToolGating(&cfg, input.RoutingText)
	a.applyVisionToolPolicy(&cfg, snapshot)
	a.applyStoryModePolicy(sess, &cfg, input.RoutingText)
	policy := a.foregroundPolicy()
	// Active execution time is persisted by the orchestrator. Queue waits,
	// retry backoff, and time spent waiting for a user must not consume the
	// foreground budget.
	task, _ = q.Get(task.ID)
	var last *LoopResult
	for {
		if err := ctx.Err(); err != nil {
			return last, foregroundInterrupted(task, err)
		}
		task, _ = q.Get(task.ID)
		if task.State == autonomy.TaskBlocked {
			return last, foregroundInterrupted(task, errors.New(task.BlockReason))
		}
		if delay := time.Until(task.NextRunAt); delay > 0 {
			emitForeground(cfg, ChatEvent{Type: ChatEventThinking, Content: fmt.Sprintf("请求暂时失败，%.0f 秒后从检查点重试。", delay.Seconds())})
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return last, foregroundInterrupted(task, ctx.Err())
			case <-timer.C:
			}
		}
		claimed, err := q.ClaimTask(task.ID, "foreground")
		if err != nil {
			return last, err
		}
		if claimed == nil {
			task, _ = q.Get(task.ID)
			return last, foregroundInterrupted(task, errors.New("执行预算已用完"))
		}
		remaining := policy.MaxTotalTime - time.Duration(claimed.ExecutedNanos)
		if remaining <= 0 {
			return last, foregroundInterrupted(claimed, errors.New("执行预算已用完"))
		}
		sliceCtx, cancel := context.WithTimeout(ctx, remaining)
		cfg.eventContext = sliceCtx
		cfg.Execution = autonomybridge.NewTurnExecution(autonomy.NewExecution(q, claimed))
		if err := cfg.Execution.BindSession(sess.ID); err != nil {
			cancel()
			return last, err
		}
		emitForeground(cfg, ChatEvent{Type: ChatEventThinking, TaskID: task.ID, Content: fmt.Sprintf("前台任务 %s，执行第 %d 段。", task.ID, claimed.Attempts-claimed.BudgetStartAttempt)})
		sliceStarted := time.Now()
		last, err = a.runDurableLoop(sliceCtx, sess, input, cfg, snapshot)
		if sliceCtx.Err() != nil && !errors.Is(err, autonomy.ErrBlocked) && !errors.Is(ctx.Err(), context.Canceled) {
			err = autonomy.ErrYield
		}
		outcome := &turn.DurableResult{Error: err, Duration: time.Since(sliceStarted)}
		if last != nil {
			outcome.Output, outcome.Verified, outcome.Verification = last.Response, last.Verified, last.Verification
		}
		persistErr := cfg.Execution.Finish(outcome, errors.Is(sliceCtx.Err(), context.Canceled) && ctx.Err() != nil)
		cancel()
		if persistErr != nil {
			return last, fmt.Errorf("前台任务结果保存失败: %w", persistErr)
		}
		task, _ = q.Get(task.ID)
		// A slice deadline is the foreground active-budget boundary. Preserve
		// that cause for callers instead of turning it into a generic blocked
		// queue reason after the lease is released.
		if errors.Is(sliceCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
			return last, foregroundInterrupted(task, context.DeadlineExceeded)
		}
		if err == nil {
			last.foregroundInput = &input
			return last, nil
		}
		if isSessionError(err) {
			return last, foregroundInterrupted(task, err)
		}
		if ctx.Err() != nil {
			return last, foregroundInterrupted(task, ctx.Err())
		}
	}
}

func foregroundScopeMatches(t *autonomy.QueueTask, scope TurnScope) bool {
	var original UserTurnInput
	if json.Unmarshal([]byte(t.Description), &original) != nil {
		return false
	}
	x, y := original.Scope.Normalize(), scope.Normalize()
	return x.Platform == y.Platform && x.ChatID == y.ChatID && x.SenderID == y.SenderID
}

func foregroundTaskStatus(t *autonomy.QueueTask) string {
	line := fmt.Sprintf("%s [%s] %s", t.ID, t.State, t.Title)
	if t.BlockReason != "" {
		line += "；" + t.BlockReason
	}
	for _, op := range t.Operations {
		if op.State == "started" {
			line += fmt.Sprintf("；待核对操作 %s (%s)，参数 %s", op.ID, op.Name, op.Arguments)
		}
	}
	return line
}

func foregroundInterrupted(t *autonomy.QueueTask, err error) error {
	return fmt.Errorf("前台任务未完成，已保留恢复记录。%s\n可发送“继续前台任务 %s”恢复；结果不明的工具操作需要先核对。原因: %w", foregroundTaskStatus(t), t.ID, err)
}

func (a *Agent) finishForegroundMemory(sess *session.Session, input UserTurnInput, result *LoopResult) {
	if result.foregroundControl {
		return
	}
	if result.foregroundInput != nil {
		input = *result.foregroundInput
	}
	maintenance := a.recordMemoryTurn(sess)
	a.saveConversationMemoryFromSession(sess, input, result.Response)
	a.applyMemoryMaintenance(maintenance)
	if a.ragManager != nil && autoIndexFinalAnswersEnabled() {
		a.indexConversationTurn(input.RoutingText, result.Response)
	}
	if a.metrics != nil && !streamRecordsChatAtEntry(input.Scope.Platform) {
		a.metrics.RecordChatRequest()
	}
	if result != nil && result.State == StateDone {
		a.recordTurnUsage(sessionIDOf(sess), result.UsageKey, result.Usage, result.LastTTFT, result.UsageIncomplete)
	}
}

// foregroundModelCall preserves native streaming, while treating text as a
// draft until the persisted completion check succeeds.
func (a *Agent) foregroundModelCall(ctx context.Context, messages []provider.Message, opts provider.CallOptions, cfg LoopConfig, snapshot providerSnapshot) (*provider.Response, error) {
	cfg.eventContext = ctx
	if cfg.emit == nil || a.getStreamMode() != StreamModeNative {
		return a.chatLoopIteration(ctx, messages, opts, false, snapshot)
	}
	ch, err := a.streamLoopIteration(ctx, messages, opts, false, snapshot)
	if err != nil {
		return nil, err
	}
	var content, reasoning strings.Builder
	var thinking inlineThinkingStream
	var acc []streamToolCallAcc
	resp := &provider.Response{}
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case chunk, ok := <-ch:
			if !ok {
				return nil, fmt.Errorf("provider stream closed without terminal event")
			}
			if chunk.Err != nil {
				return nil, chunk.Err
			}
			content.WriteString(chunk.Content)
			reasoning.WriteString(chunk.ReasoningContent)
			if chunk.ReasoningContent != "" {
				emitForeground(cfg, ChatEvent{Type: ChatEventReasoningContent, Content: chunk.ReasoningContent})
			}
			if chunk.Content != "" {
				// Closed thinking blocks become reasoning events; the visible
				// remainder keeps the text-tool-call holding rule.
				if thought := thinking.feed(content.String(), false, reasoning.String()); thought != "" {
					emitForeground(cfg, ChatEvent{Type: ChatEventReasoningContent, Content: thought})
				}
				if pending := thinking.release(); pending != "" {
					emitForeground(cfg, ChatEvent{Type: ChatEventContent, Content: pending})
				}
			}
			for _, delta := range chunk.ToolCallDeltas {
				if delta.Index < 0 || delta.Index > 1024 {
					return nil, fmt.Errorf("invalid tool call index")
				}
				for len(acc) <= delta.Index {
					acc = append(acc, streamToolCallAcc{})
				}
				c := &acc[delta.Index]
				if delta.ID != "" {
					c.id = delta.ID
				}
				if delta.Name != "" {
					c.name = delta.Name
				}
				c.arguments += delta.Arguments
			}
			if chunk.FinishReason != "" {
				resp.FinishReason = chunk.FinishReason
			}
			if chunk.Usage != nil {
				resp.Usage = provider.MergeUsageDetails(resp.Usage, chunk.Usage)
				resp.TokensUsed = resp.Usage.TotalTokens
			}
			if !chunk.Done {
				continue
			}
			resp.Content, resp.ReasoningContent = content.String(), reasoning.String()
			// Release what the filter still holds: an unclosed tag stays visible.
			if thought := thinking.feed(resp.Content, true, resp.ReasoningContent); thought != "" {
				emitForeground(cfg, ChatEvent{Type: ChatEventReasoningContent, Content: thought})
			}
			if tail := thinking.unsent(); tail != "" && !textcall.ShouldHoldStream(thinking.visible.String()) {
				emitForeground(cfg, ChatEvent{Type: ChatEventContent, Content: tail})
			}
			for _, c := range acc {
				if c.name == "" {
					continue
				}
				if c.id == "" {
					c.id = provider.GenerateCallID()
				}
				resp.ToolCalls = append(resp.ToolCalls, provider.ToolCall{ID: c.id, Name: c.name, Arguments: c.arguments})
			}
			return resp, nil
		}
	}
}
