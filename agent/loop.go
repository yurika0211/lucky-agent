package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/yurika0211/lucky-agent/agent/artifact"
	"github.com/yurika0211/lucky-agent/agent/textcall"
	"github.com/yurika0211/luckyagent-runtime/config"
	"github.com/yurika0211/luckyagent-runtime/logger"
	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/sandbox"
	"github.com/yurika0211/luckyagent-runtime/session"
	"github.com/yurika0211/luckyagent-runtime/telemetry"
	"github.com/yurika0211/luckyagent-runtime/tool"
	"github.com/yurika0211/luckyagent-runtime/turn"
	"github.com/yurika0211/luckyagent-runtime/utils"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var shellCommandSeparator = regexp.MustCompile(`\s*(?:;|&&|\|\|)\s*`)

func getConversationSummaryPrompt() string {
	loader := getPromptLoader()
	defaultPrompt := `You are a helpful assistant that summarizes conversations.

Summarize the key points, decisions, and outcomes from the conversation segment provided.
Focus on:
- Main topics discussed
- Important decisions made
- Action items or next steps
- Key information exchanged

Keep the summary concise but comprehensive.`

	return loader.LoadOrDefault("functions/conversation_summary.md", defaultPrompt)
}

// LoopState 代表 Agent Loop 的状态
type LoopState int

const (
	StateReason  LoopState = iota // 推理：分析用户意图，决定下一步
	StateAct                      // 行动：调用工具或生成回复
	StateObserve                  // 观察：处理工具结果，决定是否继续
	StateDone                     // 完成：输出最终结果
)

/*
String 返回 LoopState 的可读名称。
*/
func (s LoopState) String() string {
	switch s {
	case StateReason:
		return "Reason"
	case StateAct:
		return "Act"
	case StateObserve:
		return "Observe"
	case StateDone:
		return "Done"
	default:
		return "Unknown"
	}
}

func providerNameForLog(p provider.Provider) string {
	if p == nil {
		return ""
	}
	return p.Name()
}

func toolLogLabel(name string) string {
	if strings.HasPrefix(name, "mcp_") {
		return "mcp"
	}
	return name
}

func toolCallNamesForLog(calls []provider.ToolCall) []string {
	names := make([]string, 0, len(calls))
	for _, call := range calls {
		name := strings.TrimSpace(call.Name)
		if name != "" {
			names = append(names, toolLogLabel(name))
		}
	}
	return names
}

func formatToolCallsForLog(calls []provider.ToolCall) string {
	if len(calls) == 0 {
		return "[]"
	}
	for _, call := range calls {
		if strings.HasPrefix(strings.TrimSpace(call.Name), "mcp_") || isCapabilityOperation(call.Name) || call.Name == appendExecuteName {
			return "[redacted capability batch]"
		}
	}
	data, err := json.Marshal(calls)
	if err != nil {
		return fmt.Sprint(calls)
	}
	return string(data)
}

// LoopConfig 是 Agent Loop 的配置
/*
LoopConfig 定义一次 Agent Loop 执行的关键参数。
*/
type LoopConfig struct {
	Foreground   bool // continue and checkpoint in the caller's request
	emit         func(context.Context, ChatEvent)
	eventContext context.Context
	Execution    turn.DurableExecution // durable background task claim
	// CheckpointLogDir holds the append-only checkpoint event log. Empty uses
	// the runtime home. The task record stores only the latest snapshot anchor.
	CheckpointLogDir string
	// subagentRolePrompt replaces the fixed child profile when a role file
	// supplied one. Empty keeps delegatedSubagentSystemPrompt.
	subagentRolePrompt string
	// subagentModel overrides the parent model for this child loop. Empty
	// keeps the parent snapshot.
	subagentModel string
	// delegateTaskID is the running child this loop belongs to. Parent
	// messages queued for that id are appended after the current tool round.
	delegateTaskID         string
	MaxIterations          int                 // 最大循环次数
	Timeout                time.Duration       // 单次循环超时
	AutoApprove            bool                // 自动批准工具调用 (--yolo)
	RepeatToolCallLimit    int                 // 相同工具签名重复上限
	NoProgressWindow       int                 // stagnant tool batches before one review, 0 inherits tool-only cadence (4..8), negative disables
	ToolOnlyIterationLimit int                 // 连续纯工具轮次上限
	DuplicateFetchLimit    int                 // 同一 URL 抓取上限
	DisabledTools          []string            // 本轮对模型隐藏的工具名
	RestrictTools          bool                // enforce a positive per-turn allowlist
	AllowedTools           []string            // canonical tool names; empty denies every tool
	BlockedActions         map[string][]string // 工具名到本轮禁止的 action
	Ephemeral              bool                // 临时后台执行，不写会话外持久化上下文
	Source                 string              // 调用入口，例如 cli、tui、http、telegram
	SessionID              string              // 当前回合的会话作用域（临时工具使用）
	Sandbox                *sandbox.Snapshot   // task-scoped execution boundary
	RunID                  string              // one user turn, shared by its tool results
	// turn is the admitted slice for this call. Nil on paths that have not
	// entered ResourceOwner. It is not a second copy of the session.
	turn         *TurnContext
	capabilities *capabilityTurn
	// task is set only for a durable or foreground slice. Ordinary chat leaves it nil.
	task              *TaskExecutionContext
	Profile           RequestProfile // resource profile selected before tool gating
	ProfileSource     string         // profile decision source
	ProfileConfidence float32        // classifier hint, not a calibrated probability
	// Set by ApplyAgentLoopConfig when agent.max_iterations / timeout_seconds
	// are copied. Profile caps must not lower those values.
	maxIterationsFromConfig bool
	timeoutFromConfig       bool
	// requestProfiles is the agent.request_profiles copy for this turn.
	// Zero profile fields fall back to config.DefaultConfig.
	requestProfiles config.RequestProfilesConfig
	// requestProfileClosingPrompt is the wrap-up text for this turn. Empty
	// for long_task and when the selected profile has no prompt.
	requestProfileClosingPrompt string
	// inheritProfile is the session's last non-chat profile, copied for this
	// turn so a short 「继续」 can reuse it. Not persisted.
	inheritProfile RequestProfile
	// inheritTaskState is whether the previous turn reached a final answer,
	// read from the session tail by the classifier. A short 「继续」 inherits
	// inheritProfile only while it is not intentTaskDone. Not persisted.
	inheritTaskState intentTaskState
}

// loopRuntime is the narrow set of services used by one ordinary turn. The
// runtime is deliberately an interface: Loop does not own or reference the
// Agent coordinator, autonomy kit, or gateway manager.
type loopRuntime interface {
	providerSnapshotForTurn(string) providerSnapshot
	sandboxSnapshot(*session.Session) (*sandbox.Snapshot, error)
	SandboxMode() sandbox.Mode
	applySandboxToolPolicy(*LoopConfig, *sandbox.Snapshot)
	applyIntentToolGating(*LoopConfig, string)
	applyStoryModePolicy(*session.Session, *LoopConfig, string)
	classifyRequestProfile(context.Context, intentRoutingInput, LoopConfig, providerSnapshot) RequestProfileDecision
	providerSnapshotForProfile(providerSnapshot, RequestProfile) providerSnapshot
	applyVisionToolPolicy(*LoopConfig, providerSnapshot)
	getStreamMode() StreamMode
	appendNaturalCitationsIfEnabled(string, []toolCallLog) string
	loopHasRAG() bool
	indexConversationTurn(string, string)
	saveFinalAnswerDocument(string, string, string) error
	maybeRollSession(*session.Session)
	buildMemoryToolGate(string, TurnScope, []string) *memoryToolGate
	maybeAutoCompactSessionWithProvider(context.Context, *session.Session, string, bool, providerSnapshot, func(CompactProgress))
	buildContextMessagesForInputWithProvider(context.Context, *session.Session, UserTurnInput, contextBuildOptions, providerSnapshot) []provider.Message
	buildLoopCallOptions(string, LoopConfig) provider.CallOptions
	appendEphemeralToolSchemas(provider.CallOptions, string) provider.CallOptions
	chatLoopIterationWithSoftRetry(context.Context, time.Duration, []provider.Message, provider.CallOptions, bool, providerSnapshot, func()) (*provider.Response, error, bool)
	processToolCallBatch(*provider.Response, LoopConfig, *LoopResult, *session.Session, []provider.Message, *loopRuntimeState, *memoryToolGate, string) ([]provider.Message, bool, string)
	executeMemoryGateForLoop(*memoryToolGate, LoopConfig, *LoopResult, *session.Session, []provider.Message, *loopRuntimeState) ([]provider.Message, bool)
	processDirectResponse(*provider.Response, []provider.Message, *loopRuntimeState) ([]provider.Message, bool, string)
}

// Loop executes one turn using only the services exposed by loopRuntime.
// Agent remains the compatibility coordinator and constructs this facade.
type Loop struct {
	runtime loopRuntime
	options LoopOptions
}

// LoopOptions contains coordinator callbacks that sit outside the turn
// execution core. They are optional so background callers can run a turn
// without starting process-wide autonomy or appending coordinator notices.
type LoopOptions struct {
	EnsureAutonomy          func(context.Context) error
	AppendRunningTaskNotice func(string) string
	UseForeground           func(*session.Session, LoopConfig) bool
	RunDurable              func(context.Context, *session.Session, UserTurnInput, LoopConfig, providerSnapshot) (*LoopResult, error)
	RunForeground           func(context.Context, *session.Session, UserTurnInput, LoopConfig, providerSnapshot) (*LoopResult, error)
}

func NewLoop(runtime loopRuntime, options ...LoopOptions) *Loop {
	var opts LoopOptions
	if len(options) > 0 {
		opts = options[0]
	}
	return &Loop{runtime: runtime, options: opts}
}

// Run executes one turn using the provider snapshot selected by the runtime.
// Callers such as autonomy and cron do not need to know provider selection or
// Agent's model registry.
func (l *Loop) Run(ctx context.Context, sess *session.Session, input UserTurnInput, cfg LoopConfig) (*LoopResult, error) {
	if l == nil || l.runtime == nil {
		return nil, fmt.Errorf("loop runtime not initialized")
	}
	input = input.Normalize()
	if strings.TrimSpace(cfg.RunID) == "" {
		cfg.RunID = fmt.Sprintf("run-%d", time.Now().UnixNano())
	}
	return l.RunWithProviderSnapshot(ctx, sess, input, cfg, l.runtime.providerSnapshotForTurn(input.RoutingText))
}

// DefaultLoopConfig 返回默认 Loop 配置
func DefaultLoopConfig() LoopConfig {
	return LoopConfig{
		MaxIterations:          10,
		Timeout:                60 * time.Second,
		AutoApprove:            false,
		RepeatToolCallLimit:    3,
		ToolOnlyIterationLimit: 3,
		DuplicateFetchLimit:    1,
	}
}

// maxAllowedIterations 是 MaxIterations 的硬上限
const maxAllowedIterations = 300

const (
	maxEmptyResponseRetries        = 2
	searchSynthesisThreshold       = 2
	emptyResponseRecoveryPrompt    = "Your last response was empty. Please provide a direct, complete answer to my previous request. Avoid tool calls unless required."
	lengthRecoveryPrompt           = "Continue exactly from where you stopped. Do not repeat previous content."
	searchSynthesisPrompt          = "You now have enough search evidence from previous tool results. Synthesize a direct, source-aware answer now. Do not call any more tools unless a critical factual gap remains unresolved."
	explorationHandoffBytes        = 12 * 1024
	explorationHandoffSummaryBytes = 1500
	explorationHandoffMarker       = "[exploration handed off]"
	computerObservationLoopMessage = "Computer-use stalled: the agent requested screenshots repeatedly without performing an action. The loop was stopped to avoid an observation-only cycle. Re-observe once, then perform one concrete computer_act action or explain the blocker."
	computerActDirectiveMarker     = "[computer-use action required]"
	computerActDirectiveMessage    = computerActDirectiveMarker + " The latest computer_observe reason requires a desktop action. In the next response, call computer_act with the newest frame_id and the concrete action. Do not call computer_observe again or use terminal to simulate the GUI action."
	emptyFinalResponseMessage      = "I couldn't produce a complete answer this round. Please retry."
)

// sanitizeLoopConfig 校验并修正 LoopConfig 的安全边界
func sanitizeLoopConfig(cfg *LoopConfig) {
	if cfg.MaxIterations <= 0 {
		cfg.MaxIterations = 10
	}
	if cfg.MaxIterations > maxAllowedIterations {
		cfg.MaxIterations = maxAllowedIterations
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 60 * time.Second
	}
	if cfg.Timeout > 10*time.Minute {
		cfg.Timeout = 10 * time.Minute
	}
	if cfg.RepeatToolCallLimit <= 0 {
		cfg.RepeatToolCallLimit = 3
	}
	if cfg.ToolOnlyIterationLimit <= 0 {
		cfg.ToolOnlyIterationLimit = 3
	}
	if cfg.DuplicateFetchLimit <= 0 {
		cfg.DuplicateFetchLimit = 1
	}
	cfg.DisabledTools = normalizeToolNameList(cfg.DisabledTools)
}

func normalizeToolNameList(names []string) []string {
	if len(names) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(names))
	normalized := make([]string, 0, len(names))
	for _, name := range names {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		normalized = append(normalized, name)
	}
	return normalized
}

/*
canonicalToolArguments 将工具参数 JSON 规范化为稳定字符串。
*/
func canonicalToolArguments(arguments string) string {
	trimmed := strings.TrimSpace(arguments)
	if trimmed == "" {
		return ""
	}

	var decoded any
	if err := json.Unmarshal([]byte(trimmed), &decoded); err != nil {
		return trimmed
	}

	canonical, err := json.Marshal(decoded)
	if err != nil {
		return trimmed
	}
	return string(canonical)
}

/*
toolCallSignature 为工具调用生成用于比较的签名。
*/
func toolCallSignature(name, arguments string) string {
	return name + "|" + canonicalToolArguments(arguments)
}

/*
ApplyAgentLoopConfig 将配置文件中的 AgentLoopConfig 应用到运行时 LoopConfig。
*/
func ApplyAgentLoopConfig(loopCfg *LoopConfig, cfg config.AgentLoopConfig) {
	loopCfg.Foreground = cfg.Foreground.Enabled == nil || *cfg.Foreground.Enabled
	if cfg.MaxIterations > 0 {
		loopCfg.MaxIterations = cfg.MaxIterations
		loopCfg.maxIterationsFromConfig = true
	}
	if cfg.TimeoutSeconds > 0 {
		loopCfg.Timeout = time.Duration(cfg.TimeoutSeconds) * time.Second
		loopCfg.timeoutFromConfig = true
	}
	loopCfg.AutoApprove = cfg.AutoApprove
	if cfg.RepeatToolCallLimit > 0 {
		loopCfg.RepeatToolCallLimit = cfg.RepeatToolCallLimit
	}
	if cfg.ToolOnlyIterationLimit > 0 {
		loopCfg.ToolOnlyIterationLimit = cfg.ToolOnlyIterationLimit
	}
	if cfg.DuplicateFetchLimit > 0 {
		loopCfg.DuplicateFetchLimit = cfg.DuplicateFetchLimit
	}
	loopCfg.requestProfiles = cfg.RequestProfiles
}

// LoopResult 是 Agent Loop 的执行结果
/*
LoopResult 描述一次 Agent Loop 执行完成后的结果摘要。
*/
type LoopResult struct {
	foregroundInput   *UserTurnInput
	foregroundControl bool
	UsageKey          string // opaque reconciliation key shared by all views of this run
	UsageIncomplete   bool
	Verified          bool
	Verification      string
	Response          string               // 最终回复
	Iterations        int                  // 实际循环次数
	ToolCalls         []toolCallLog        // 工具调用记录
	State             LoopState            // 结束状态
	TokensUsed        int                  // 总 token 消耗
	Usage             *provider.TokenUsage // provider-reported usage for the whole turn
	LastRound         int64                // latest provider round, milliseconds
	LastTTFT          int64                // latest streamed round's first token, milliseconds
	RoundUsage        *provider.TokenUsage // latest provider round only
	CreatedAt         *time.Time           // server timestamp of the final assistant message
	Profile           RequestProfile       // resource profile selected for this turn
	ProfileSource     string
	ProfileConfidence float32
}

/*
toolCallLog 记录单次工具调用的参数、结果和耗时。
*/
type toolCallLog struct {
	terminalOutputRead bool
	Name               string
	Arguments          string
	Result             string
	Duration           time.Duration
}

// RunLoop 执行 Agent Loop
func (a *Agent) RunLoop(ctx context.Context, userInput string, loopCfg LoopConfig) (*LoopResult, error) {
	return a.RunLoopWithSessionInput(ctx, nil, TextUserTurnInput(userInput), loopCfg)
}

// RunLoopWithSession 执行 Agent Loop（带会话上下文）
func (a *Agent) RunLoopWithSession(ctx context.Context, sess *session.Session, userInput string, loopCfg LoopConfig) (result *LoopResult, err error) {
	return a.RunLoopWithSessionInput(ctx, sess, TextUserTurnInput(userInput), loopCfg)
}

// RunLoopWithSessionInput 执行 Agent Loop（带结构化多模态输入）。
func (a *Agent) RunLoopWithSessionInput(ctx context.Context, sess *session.Session, turnInput UserTurnInput, loopCfg LoopConfig) (result *LoopResult, err error) {
	ctx = withPluginGeneration(ctx, a.currentPlugins())
	turnInput = a.expandPluginCommand(turnInput)
	return a.runLoopWithProviderSnapshot(ctx, sess, turnInput, loopCfg, a.providerSnapshotForTurn(turnInput.RoutingText))
}

func (a *Agent) loopRunner() *Loop {
	if a == nil {
		return nil
	}
	a.loopMu.Lock()
	defer a.loopMu.Unlock()
	if a.loop == nil {
		a.loop = NewLoop(newAgentLoopRuntime(a), LoopOptions{
			EnsureAutonomy: func(ctx context.Context) error {
				if a.autonomy == nil {
					return nil
				}
				return a.StartAutonomy(ctx)
			},
			AppendRunningTaskNotice: a.appendRunningTaskNotice,
			UseForeground:           a.useForeground,
			RunDurable:              a.runDurableLoop,
			RunForeground:           a.runForeground,
		})
	}
	return a.loop
}

func (a *Agent) loopHasRAG() bool {
	return a != nil && a.ragManager != nil
}

func (a *Agent) runLoopWithProviderSnapshot(ctx context.Context, sess *session.Session, turnInput UserTurnInput, loopCfg LoopConfig, turnProvider providerSnapshot) (result *LoopResult, err error) {
	runner := a.loopRunner()
	if runner == nil {
		return nil, fmt.Errorf("loop runtime not initialized")
	}
	return runner.RunWithProviderSnapshot(ctx, sess, turnInput, loopCfg, turnProvider)
}

// withTurnSnapshot keeps the sandbox and retrieval trace paired on both
// streaming and synchronous turns. The caller owns the snapshot lifetime.
func withTurnSnapshot(ctx context.Context, snapshot *sandbox.Snapshot) context.Context {
	return withRetrievalTrace(sandbox.WithSnapshot(ctx, snapshot))
}

// runLoopWithProviderSnapshot executes one turn using the provider selected at
// its boundary. Every model call in the loop receives this same snapshot,
// including retries and tool-result follow-up iterations.
func (l *Loop) RunWithProviderSnapshot(ctx context.Context, sess *session.Session, turnInput UserTurnInput, loopCfg LoopConfig, turnProvider providerSnapshot) (result *LoopResult, err error) {
	if l == nil || l.runtime == nil {
		return nil, fmt.Errorf("loop runtime not initialized")
	}
	if owner, ok := l.runtime.(interface {
		beginSessionCall(context.Context, *session.Session) (context.Context, func(), error)
	}); ok {
		var finish func()
		ctx, finish, err = owner.beginSessionCall(ctx, sess)
		if err != nil {
			return nil, err
		}
		defer finish()
	} else if err := checkSessionHistory(ctx, sess); err != nil {
		return nil, err
	}
	turnInput = turnInput.Normalize()
	routingText := turnInput.RoutingText
	if !turnProvider.valid() {
		return nil, fmt.Errorf("provider not initialized")
	}

	// 安全边界校验
	sanitizeLoopConfig(&loopCfg)
	snapshot := loopCfg.Sandbox
	ownedSnapshot := false
	if snapshot == nil {
		var snapshotErr error
		snapshot, snapshotErr = l.runtime.sandboxSnapshot(sess)
		if snapshotErr != nil {
			return nil, fmt.Errorf("prepare %s sandbox: %w", l.runtime.SandboxMode(), snapshotErr)
		}
		ownedSnapshot = true
	}
	loopCfg.Sandbox = snapshot
	if ownedSnapshot {
		defer snapshot.Close()
	}
	ctx, finishGrants := beginCredentialRun(ctx)
	defer finishGrants()
	ctx = withTurnSnapshot(ctx, snapshot)
	if loopCfg.emit != nil {
		emit := loopCfg.emit
		ctx = withHITLEmitter(ctx, func(event ChatEvent) {
			emit(ctx, event)
		})
	}
	l.runtime.applySandboxToolPolicy(&loopCfg, snapshot)
	if strings.TrimSpace(loopCfg.Source) == "" {
		loopCfg.Source = "cli"
	}
	if sess != nil {
		loopCfg.SessionID = strings.TrimSpace(sess.ID)
	}
	if remember, ok := l.runtime.(interface {
		lastRequestProfile(string) RequestProfile
	}); ok {
		loopCfg.inheritProfile = remember.lastRequestProfile(loopCfg.SessionID)
	}
	// Run the profile-independent context lookups while the classifier waits
	// on the model, and settle them before any other memory read. Turns that
	// return before the context build abandon the result.
	prefetcher, _ := l.runtime.(contextPrefetchRuntime)
	var prefetch *contextPrefetch
	if prefetcher != nil && prefetcher.intentRoutingCallsModel(routingText, loopCfg, turnProvider) {
		prefetch = prefetcher.startContextPrefetch(ctx, sess, turnInput)
		defer prefetch.stop()
	}
	profile := l.runtime.classifyRequestProfile(ctx, intentRoutingInput{Text: routingText, Session: sess, Attachments: turnInput.Attachments}, loopCfg, turnProvider)
	prefetch.settle(ctx)
	applyRequestProfileDecision(&loopCfg, profile)
	if remember, ok := l.runtime.(interface {
		rememberRequestProfile(string, RequestProfile)
	}); ok {
		remember.rememberRequestProfile(loopCfg.SessionID, profile.Profile)
	}
	if withSource, ok := l.runtime.(interface {
		providerSnapshotForProfileSource(providerSnapshot, RequestProfile, string) providerSnapshot
	}); ok {
		turnProvider = withSource.providerSnapshotForProfileSource(turnProvider, profile.Profile, profile.Source)
	} else {
		turnProvider = l.runtime.providerSnapshotForProfile(turnProvider, profile.Profile)
	}
	turnSessionID := ""
	if sess != nil {
		turnSessionID = sess.ID
	}
	if strings.TrimSpace(loopCfg.RunID) == "" {
		loopCfg.RunID = fmt.Sprintf("run-%d", time.Now().UnixNano())
	}
	loopCfg.turn = &TurnContext{
		RunID:    loopCfg.RunID,
		Session:  turnSessionID,
		Provider: turnProvider,
		Sandbox:  loopCfg.Sandbox,
		Ctx:      ctx,
	}
	turnProvider = loopCfg.turn.Provider
	ctx = loopCfg.turn.Ctx
	sessionID := ""
	if sess != nil {
		sessionID = sess.ID
	}
	startAt := time.Now()
	ctx, span := telemetry.StartSpan(ctx, "agent.loop",
		trace.WithAttributes(
			attribute.String("agent.session_id", sessionID),
			attribute.Int("agent.max_iterations", loopCfg.MaxIterations),
		),
	)
	defer span.End()
	defer func() {
		recordRuntimeLoopStop(l.runtime, loopStopReason(err, ""))
		// All successful synchronous paths, including a resumed checkpoint,
		// cross this boundary once. The outer Chat wrapper must not record it again.
		completed := err == nil && ctx.Err() == nil && result != nil && result.State == StateDone && !result.foregroundControl
		recordRuntimeUsage(l.runtime, sessionID, result, completed)
	}()

	if loopCfg.Execution != nil {
		l.runtime.applyIntentToolGating(&loopCfg, routingText)
		l.runtime.applyVisionToolPolicy(&loopCfg, loopCfg.turn.Provider)
		if l.options.RunDurable == nil {
			err = fmt.Errorf("durable loop coordinator not initialized")
			return nil, err
		}
		result, err = l.options.RunDurable(loopCfg.turn.Ctx, sess, turnInput, loopCfg, loopCfg.turn.Provider)
		return result, err
	}
	if l.options.UseForeground != nil && l.options.UseForeground(sess, loopCfg) {
		if l.options.RunForeground == nil {
			err = fmt.Errorf("foreground loop coordinator not initialized")
			return nil, err
		}
		result, err = l.options.RunForeground(loopCfg.turn.Ctx, sess, turnInput, loopCfg, loopCfg.turn.Provider)
		return result, err
	}
	l.runtime.applyIntentToolGating(&loopCfg, routingText)
	l.runtime.applyVisionToolPolicy(&loopCfg, loopCfg.turn.Provider)
	l.runtime.applyStoryModePolicy(sess, &loopCfg, routingText)
	loopCfg.eventContext = withPluginCallPolicy(ctx, loopCfg, turnInput.Scope, routingText)

	if l.options.EnsureAutonomy != nil {
		if startErr := l.options.EnsureAutonomy(ctx); startErr != nil {
			return nil, fmt.Errorf("start autonomy: %w", startErr)
		}
	}

	logger.Info("agent loop started",
		"session_id", sessionID,
		"provider", turnProvider.name(),
		"model", turnProvider.model,
		"max_iterations", loopCfg.MaxIterations,
		"timeout_ms", loopCfg.Timeout.Milliseconds(),
		"auto_approve", loopCfg.AutoApprove,
		"stream_mode", l.runtime.getStreamMode(),
		"profile", profile.Profile,
		"profile_source", profile.Source,
		"profile_confidence", profile.Confidence,
		"input_len", len(routingText),
	)
	logger.Debug("agent loop input",
		"session_id", sessionID,
		"input", routingText,
		"scope_platform", turnInput.Scope.Platform,
		"scope_chat_id", turnInput.Scope.ChatID,
		"scope_chat_type", turnInput.Scope.ChatType,
		"scope_sender_id", turnInput.Scope.SenderID,
		"attachments", len(turnInput.Attachments),
		"disabled_tools", strings.Join(loopCfg.DisabledTools, ","),
	)
	defer func() {
		state := StateDone.String()
		iterations := 0
		tokens := 0
		if result != nil {
			state = result.State.String()
			iterations = result.Iterations
			tokens = result.TokensUsed
		}

		fields := []any{
			"session_id", sessionID,
			"state", state,
			"iterations", iterations,
			"tokens_used", tokens,
			"duration_ms", time.Since(startAt).Milliseconds(),
		}
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
			fields = append(fields, "error", err)
			logger.Warn("agent loop finished with error", fields...)
			return
		}
		span.SetStatus(codes.Ok, "")
		span.SetAttributes(
			attribute.String("agent.state", state),
			attribute.Int("agent.iterations", iterations),
			attribute.Int("agent.tokens_used", tokens),
			attribute.Int64("agent.duration_ms", time.Since(startAt).Milliseconds()),
		)
		logger.Info("agent loop finished", fields...)
	}()

	result = &LoopResult{
		UsageKey:          usageKey(runKeyPrefix, sessionID, loopCfg.RunID),
		State:             StateReason,
		Profile:           profile.Profile,
		ProfileSource:     profile.Source,
		ProfileConfidence: profile.Confidence,
	}
	finalizer := newLoopFinalizer(l.runtime, l.options.AppendRunningTaskNotice, result, sess, loopCfg, sessionID, routingText)
	loopState := newLoopRuntimeState()
	loopState.provider = loopCfg.turn.Provider
	loopState.toolExecutionGuard = configuredTurnToolGuard(routingText, loopCfg)
	loopState.artifactGuard = artifact.NewGuard(routingText)
	memoryGate := l.runtime.buildMemoryToolGate(routingText, turnInput.Scope, loopCfg.DisabledTools)

	// Resolve forced-tool/native fallback before choosing the system prompt.
	callOpts := l.runtime.buildLoopCallOptions(routingText, loopCfg)
	// 构建初始消息
	l.runtime.maybeAutoCompactSessionWithProvider(loopCfg.turn.Ctx, sess, routingText, loopCfg.Ephemeral, loopCfg.turn.Provider, compactProgressEmitter(loopCfg))
	buildOpts := contextBuildOptionsForProfileSource(loopCfg.Profile, loopCfg.ProfileSource)
	buildOpts.DisabledTools = append([]string(nil), loopCfg.DisabledTools...)
	var messages []provider.Message
	if prefetch != nil {
		messages = prefetcher.buildContextMessagesWithPrefetch(loopCfg.turn.Ctx, sess, turnInput, buildOpts, loopCfg.turn.Provider, prefetch)
	} else {
		messages = l.runtime.buildContextMessagesForInputWithProvider(loopCfg.turn.Ctx, sess, turnInput, buildOpts, loopCfg.turn.Provider)
	}
	messages = appendRequestProfileClosingMessage(messages, loopCfg)
	if sess != nil {
		if err := sess.AddProviderMessageWithError(turnInput.Message); err != nil {
			return result, sessionError(err)
		}
	}

	logger.Debug("agent loop context prepared",
		"session_id", sessionID,
		"messages", len(messages),
		"tools", len(callOpts.Tools),
		"tool_choice", fmt.Sprint(callOpts.ToolChoice),
		"force_search_synthesis", loopState.forceSearchSynthesis,
	)

	for i := 0; i < loopCfg.MaxIterations; i++ {
		if loopState.sessionErr != nil {
			return result, sessionError(loopState.sessionErr)
		}
		if err := checkSessionHistory(ctx, sess); err != nil {
			return result, err
		}
		callOpts = l.runtime.appendEphemeralToolSchemas(callOpts, loopCfg.SessionID)
		callOpts = applyToolAllowlist(callOpts, loopCfg)
		synthesizeAtLimit := i == loopCfg.MaxIterations-1 && len(result.ToolCalls) > 0 && loopCfg.Execution == nil && (memoryGate == nil || !memoryGate.shouldBlockFinal())
		if synthesizeAtLimit {
			messages = appendIterationSynthesisPrompt(messages)
		}
		result.Iterations = i + 1
		result.State = StateReason
		logger.Debug("agent loop iteration started",
			"session_id", sessionID,
			"iteration", i+1,
			"messages", len(messages),
			"tools", len(callOpts.Tools),
			"tool_choice", fmt.Sprint(callOpts.ToolChoice),
			"force_search_synthesis", loopState.forceSearchSynthesis,
			"consecutive_tool_only_iterations", loopState.consecutiveToolOnlyIters,
		)

		// Reason: 调用 LLM（带 function calling 支持）
		roundStarted := time.Now()
		resp, err, _ := l.runtime.chatLoopIterationWithSoftRetry(
			ctx,
			loopCfg.Timeout,
			messages,
			callOpts,
			loopState.forceSearchSynthesis || synthesizeAtLimit,
			loopState.provider,
			nil,
		)

		if err != nil {
			return result, fmt.Errorf("loop iteration %d: %w", i+1, err)
		}

		result.observeRoundUsage(resp)
		textcall.ApplyToResponse(resp, loopCfg.DisabledTools)
		result.LastRound = measuredMillis(time.Since(roundStarted))
		if synthesizeAtLimit && (len(resp.ToolCalls) > 0 || strings.TrimSpace(resp.Content) == "") {
			return result, finalizer.Finalize(iterationLimitFallback(result.ToolCalls), "")
		}
		logger.Debug("agent loop provider response",
			"session_id", sessionID,
			"iteration", i+1,
			"model", resp.Model,
			"finish_reason", resp.FinishReason,
			"tokens_used", resp.TokensUsed,
			"content_bytes", len(resp.Content),
			"reasoning_bytes", len(resp.ReasoningContent),
			"tool_calls", len(resp.ToolCalls),
			"tool_names", strings.Join(toolCallNamesForLog(resp.ToolCalls), ","),
		)

		// 检查是否有工具调用
		if len(resp.ToolCalls) > 0 {
			var finalized bool
			var finalResponse string
			messages, finalized, finalResponse = l.runtime.processToolCallBatch(resp, loopCfg, result, sess, messages, loopState, memoryGate, turnInput.RoutingText)
			if loopState.sessionErr != nil {
				return result, sessionError(loopState.sessionErr)
			}
			if finalized {
				if updatedMessages, enforced := l.runtime.executeMemoryGateForLoop(memoryGate, loopCfg, result, sess, messages, loopState); enforced {
					messages = updatedMessages
					continue
				}
				return result, finalizer.Finalize(finalResponse, "")
			}
			if updatedMessages, enforced := l.runtime.executeMemoryGateForLoop(memoryGate, loopCfg, result, sess, messages, loopState); enforced {
				messages = updatedMessages
			}
			continue // 继续循环，让 LLM 处理工具结果
		}

		if updatedMessages, enforced := l.runtime.executeMemoryGateForLoop(memoryGate, loopCfg, result, sess, messages, loopState); enforced {
			messages = updatedMessages
			continue
		}

		var finalized bool
		var finalResponse string
		if loopState.progress.Review {
			return result, finalizer.Finalize(progressGap, "")
		}
		messages, finalized, finalResponse = l.runtime.processDirectResponse(resp, messages, loopState)
		if !finalized {
			continue
		}
		return result, finalizer.Finalize(finalResponse, directReasoningContent(resp, loopState))
	}

	if memoryGate != nil && (memoryGate.shouldBlockFinal() || len(memoryGate.attemptedTools()) > 0) {
		result.Response = memoryGate.incompleteMessage()
		result.State = StateDone
		if sess != nil {
			if saveErr := saveRuntimeSession(l.runtime, sess); saveErr != nil {
				return result, sessionError(saveErr)
			}
			l.runtime.maybeRollSession(sess)
		}
		return result, fmt.Errorf("memory gate did not produce final synthesis")
	}

	// 达到最大循环次数
	result.Response = "Max iterations reached, last response may be incomplete"
	result.State = StateDone

	// v0.24.1: 保存会话到磁盘
	if sess != nil {
		if saveErr := saveRuntimeSession(l.runtime, sess); saveErr != nil {
			return result, sessionError(saveErr)
		}
		l.runtime.maybeRollSession(sess)
	}

	return result, fmt.Errorf("max iterations (%d) reached", loopCfg.MaxIterations)
}

/*
shouldForceSearchSynthesis 判断是否应强制进入搜索结果综合阶段。
*/
func shouldForceSearchSynthesis(successfulSearchEvidenceCount, consecutiveToolOnlyIters int) bool {
	if successfulSearchEvidenceCount >= 3 && consecutiveToolOnlyIters >= 1 {
		return true
	}
	return successfulSearchEvidenceCount >= searchSynthesisThreshold && consecutiveToolOnlyIters >= 2
}

/*
loopRuntimeState 收纳 RunLoopWithSession 在单次执行过程中的临时状态。

这些字段都只服务于当前这一轮 agent loop，不属于 Agent、Session 或 Memory 的长期状态。
把它们集中到一个结构体里，能让主循环更容易阅读和后续拆分。
*/
type loopRuntimeState struct {
	progress   evidenceWindow
	sessionErr error
	// provider is captured once when the turn starts and must not be replaced
	// while iterations or tool-recovery paths are running.
	provider                       providerSnapshot
	toolCallRepeatCount            map[string]int
	toolCallLastResult             map[string]string
	failureRepeatCount             map[string]int
	toolURLRepeatCount             map[string]int
	toolURLLastResult              map[string]string
	toolExecutionGuard             *toolExecutionGuard
	consecutiveToolOnlyIters       int
	consecutiveComputerObserveOnly int
	emptyResponseRetries           int
	successfulSearchEvidence       int
	detailedSearchEvidence         int
	forceSearchSynthesis           bool
	explorationBytes               int
	handoffUsed                    bool
	artifactGuard                  *artifact.Guard
}

/*
newLoopRuntimeState 创建并初始化一份新的循环临时状态。
*/
func newLoopRuntimeState() *loopRuntimeState {
	return &loopRuntimeState{
		toolCallRepeatCount: make(map[string]int),
		toolCallLastResult:  make(map[string]string),
		toolURLRepeatCount:  make(map[string]int),
		toolURLLastResult:   make(map[string]string),
	}
}

// trackComputerObservationLoop stops the common GUI failure mode where the
// model keeps taking screenshots but never attempts a concrete action.
// limit comes from tools.computer_use.max_consecutive_observe_only (default 2).
func (s *loopRuntimeState) trackComputerObservationLoop(toolCalls []provider.ToolCall, limit int) bool {
	if s == nil {
		return false
	}
	if computerObserveOnlyBatch(toolCalls) {
		s.consecutiveComputerObserveOnly++
	} else {
		s.consecutiveComputerObserveOnly = 0
	}
	return s.consecutiveComputerObserveOnly >= computerObserveOnlyLimit(limit)
}

func computerObserveOnlyLimit(limit int) int {
	if limit <= 0 {
		return 2
	}
	return limit
}

func computerObserveOnlyBatch(toolCalls []provider.ToolCall) bool {
	if len(toolCalls) == 0 {
		return false
	}
	hasObserve := false
	for _, call := range toolCalls {
		switch strings.TrimSpace(call.Name) {
		case "computer_observe":
			hasObserve = true
		case "computer_act":
			return false
		}
	}
	return hasObserve
}

func computerObservationRequestsAction(toolCalls []provider.ToolCall) bool {
	for _, call := range toolCalls {
		if strings.TrimSpace(call.Name) != "computer_observe" {
			continue
		}
		var args struct {
			Reason string `json:"reason"`
		}
		if err := json.Unmarshal([]byte(call.Arguments), &args); err != nil {
			continue
		}
		reason := strings.ToLower(strings.TrimSpace(args.Reason))
		for _, keyword := range []string{
			"click", "double_click", "double click", "move", "drag", "type", "keypress", "scroll",
			"open", "switch", "play", "dismiss", "close", "select", "launch", "taskbar",
			"点", "点击", "双击", "移动", "拖拽", "输入", "按键", "滚动", "打开", "切换", "播放", "关闭", "选择", "启动", "任务栏",
		} {
			if strings.Contains(reason, keyword) {
				return true
			}
		}
	}
	return false
}

func appendComputerActDirective(messages []provider.Message, toolCalls []provider.ToolCall) []provider.Message {
	if !computerObservationRequestsAction(toolCalls) || hasPendingComputerActDirective(messages) {
		return messages
	}
	return append(messages, provider.Message{Role: "user", Content: computerActDirectiveMessage})
}

/*
processDirectResponse 处理模型在当前轮次没有返回工具调用时的回复路径。

它负责：
1. 空回复恢复
2. 决定是否直接结束本轮

返回值含义：
- updatedMessages: 可能附加了恢复提示的消息序列
- finalized: 是否已经得到最终响应
- finalResponse: 当 finalized=true 时的最终输出
*/
func (a *Agent) processDirectResponse(
	resp *provider.Response,
	messages []provider.Message,
	loopState *loopRuntimeState,
) (updatedMessages []provider.Message, finalized bool, finalResponse string) {
	// Empty-body checks use the stripped text. Keep the extracted blocks on
	// the response so the finalizer persists them with existing reasoning.
	raw, reasoning := detachInlineThinking(resp.Content, resp.ReasoningContent)
	resp.ReasoningContent = reasoning
	clean := strings.TrimSpace(raw)

	if clean == "" {
		if loopState.emptyResponseRetries < maxEmptyResponseRetries {
			loopState.emptyResponseRetries++
			messages = append(messages, provider.Message{Role: "assistant", Content: raw, ReasoningContent: resp.ReasoningContent})
			messages = append(messages, provider.Message{Role: "user", Content: emptyResponseRecoveryPrompt})
			return messages, false, ""
		}
		return messages, true, emptyFinalResponseMessage
	}
	loopState.emptyResponseRetries = 0

	if msg, blocked := loopState.artifactGuard.BlockMessage(raw); blocked {
		messages = append(messages, provider.Message{Role: "assistant", Content: raw, ReasoningContent: resp.ReasoningContent})
		messages = append(messages, provider.Message{Role: "user", Content: msg})
		return messages, false, ""
	}
	return messages, true, raw
}

func directReasoningContent(resp *provider.Response, loopState *loopRuntimeState) string {
	if resp == nil {
		return ""
	}
	return resp.ReasoningContent
}

/*
processToolCallBatch 处理模型在单轮中返回的一整批 tool_calls。

它负责：
1. 重复工具调用检测
2. 记录 assistant/tool 消息到上下文与 session
3. 按并发安全策略执行工具
4. 按原始顺序收集并回写工具结果
5. 触发必要的搜索综合提示

返回值含义：
- updatedMessages: 工具结果回写后的消息序列
- finalized: 是否已经直接结束本轮并产出最终响应
- finalResponse: 当 finalized=true 时的最终响应文本
*/
func (a *Agent) processToolCallBatch(
	resp *provider.Response,
	loopCfg LoopConfig,
	result *LoopResult,
	sess *session.Session,
	messages []provider.Message,
	loopState *loopRuntimeState,
	memoryGate *memoryToolGate,
	userRequest string,
) (updatedMessages []provider.Message, finalized bool, finalResponse string) {
	logger.Info("agent loop tool call batch",
		"session_id", func() string {
			if sess != nil {
				return sess.ID
			}
			return ""
		}(),
		"count", len(resp.ToolCalls),
		"tool_names", strings.Join(toolCallNamesForLog(resp.ToolCalls), ","),
	)
	logger.Debug("agent loop tool call batch detail",
		"session_id", func() string {
			if sess != nil {
				return sess.ID
			}
			return ""
		}(),
		"tool_calls", formatToolCallsForLog(resp.ToolCalls),
	)
	loopState.emptyResponseRetries = 0
	result.State = StateAct
	if strings.TrimSpace(resp.Content) == "" {
		loopState.consecutiveToolOnlyIters++
	} else {
		loopState.consecutiveToolOnlyIters = 0
	}
	effective := *resp
	effective.ToolCalls = loopCfg.capabilities.effectiveCalls(resp.ToolCalls)
	if loopState.trackComputerObservationLoop(effective.ToolCalls, a.cfg.Get().Tools.ComputerUse.MaxConsecutiveObserveOnly) {
		return messages, true, computerObservationLoopMessage
	}

	if synthesize, reason := loopState.checkRepeatedBatch(&effective, loopCfg); synthesize {
		return append(messages, provider.Message{Role: "user", Content: searchSynthesisPrompt}), false, ""
	} else if reason != "" {
		return messages, true, reason
	}

	roundMS := result.LastRound
	messages = append(messages, provider.Message{
		Role:             "assistant",
		Content:          resp.Content,
		ReasoningContent: resp.ReasoningContent,
		ToolCalls:        resp.ToolCalls,
		DurationMS:       roundMS,
	})
	if sess != nil {
		if err := sess.AddProviderMessageWithError(provider.Message{
			Role:             "assistant",
			Content:          resp.Content,
			ReasoningContent: resp.ReasoningContent,
			ToolCalls:        resp.ToolCalls,
			DurationMS:       roundMS,
			RunID:            loopCfg.RunID,
			Usage:            assistantUsage(result.RoundUsage),
		}); err != nil {
			loopState.sessionErr = err
			return messages, false, ""
		}
	}

	executed := a.executeToolCallsOrderedGuardedContext(
		loopCfg.eventContext,
		resp.ToolCalls,
		loopCfg.AutoApprove,
		sess,
		loopState.toolURLRepeatCount,
		loopState.toolURLLastResult,
		loopCfg.DuplicateFetchLimit,
		false,
		loopState.toolExecutionGuard,
		loopCfg.Source,
		userRequest,
	)

	for _, execResult := range executed {
		if memoryGate != nil {
			memoryGate.markExecuted(execResult.ToolCall.Name, execResult.Result)
		}
		if delta, note := takeOrBuildOpenUIDelta(execResult.ToolCall.Name, execResult.Result, loopCfg.Source); delta != nil {
			if loopCfg.emit != nil {
				loopCfg.emit(loopCfg.eventContext, ChatEvent{Type: ChatEventUIDelta, UI: delta})
			}
			execResult.Result = note
		}
		tcLog := toolCallLog{
			Name:      execResult.ToolCall.Name,
			Arguments: execResult.ToolCall.Arguments,
			Result:    execResult.Result,
			Duration:  execResult.Duration,
		}
		result.ToolCalls = append(result.ToolCalls, tcLog)
		if loopState.artifactGuard != nil {
			loopState.artifactGuard.RecordToolResult(execResult.ToolCall.Name, execResult.ToolCall.Arguments, execResult.Result)
		}

		contextToolMsg := liveToolPromptMessage(loopCfg.RunID, execResult, sess != nil, &loopState.successfulSearchEvidence, &loopState.detailedSearchEvidence)
		loopState.rememberBatchResult(tcLog)
		messages = append(messages, contextToolMsg)
		loopState.noteExplorationResult(execResult.ToolCall, len(execResult.Result))
		if sess != nil {
			if err := sess.AddProviderMessageWithError(observedToolMessage(loopCfg.RunID, execResult, execResult.Result)); err != nil {
				loopState.sessionErr = err
				return messages, false, ""
			}
		}
		logger.Debug("agent loop tool result appended",
			"session_id", func() string {
				if sess != nil {
					return sess.ID
				}
				return ""
			}(),
			"tool", execResult.ToolCall.Name,
			"tool_call_id", execResult.ToolCall.ID,
			"result_bytes", len(execResult.Result),
			"duration_ms", execResult.Duration.Milliseconds(),
		)
	}

	messages = appendLatestComputerObservation(messages, executed)
	messages = appendComputerActDirective(messages, effective.ToolCalls)
	messages = a.drainParentMessagesAfterToolRound(messages, sess, loopCfg.delegateTaskID)
	messages = a.fitContextWindow(messages)
	if sess == nil {
		messages = dropUnreadToolResultRefs(messages)
	}
	result.State = StateObserve

	messages = maybeAppendSearchSynthesisMessage(messages, &loopState.forceSearchSynthesis, loopState.successfulSearchEvidence, loopState.consecutiveToolOnlyIters)
	messages = a.maybeHandOffExploration(messages, executed, loopCfg, loopState, sess, userRequest)
	if memoryGate == nil || !memoryGate.shouldBlockFinal() {
		remaining := loopCfg.MaxIterations - result.Iterations
		if loopState.progress.batch(a, executed, loopCfg.evidenceLimit()) || loopState.progress.Review && remaining == 0 {
			return messages, true, progressGap
		}
		messages = loopState.progress.prompt(messages, remaining)
	}

	return messages, false, ""
}

/*
isUsefulSearchEvidence 判断某个工具结果是否可作为有效搜索证据。
*/
func isUsefulSearchEvidence(toolName, result string) bool {
	if toolName != "web_search" && toolName != "web_fetch" && toolName != "opencli" {
		return false
	}
	out := strings.TrimSpace(result)
	if out == "" {
		return false
	}
	lower := strings.ToLower(out)
	if strings.HasPrefix(lower, "error:") {
		return false
	}
	if strings.Contains(lower, "no results found for") {
		return false
	}
	if strings.Contains(lower, "all search sources failed") {
		return false
	}
	return true
}

/*
normalizedToolTarget 提取并归一化工具调用的主要目标对象。
*/
func normalizedToolTarget(toolName, arguments string) string {
	if toolName != "web_fetch" && toolName != "opencli" {
		return ""
	}

	var args map[string]any
	if arguments == "" {
		return ""
	}
	if err := json.Unmarshal([]byte(arguments), &args); err != nil {
		return ""
	}
	rawURL, _ := args["url"].(string)
	if rawURL == "" && toolName == "opencli" {
		rawURL = openCLIToolURLFromArgs(args)
	}
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return ""
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	u.Fragment = ""
	u.Host = strings.ToLower(u.Host)
	return u.String()
}

func openCLIToolURLFromArgs(args map[string]any) string {
	rawArgs, ok := args["args"]
	if !ok {
		return ""
	}
	items, ok := rawArgs.([]any)
	if !ok {
		return ""
	}
	for i, item := range items {
		value, ok := item.(string)
		if !ok {
			continue
		}
		value = strings.TrimSpace(value)
		if strings.HasPrefix(value, "--url=") {
			return strings.TrimSpace(strings.TrimPrefix(value, "--url="))
		}
		if value == "--url" && i+1 < len(items) {
			next, _ := items[i+1].(string)
			return strings.TrimSpace(next)
		}
	}
	return ""
}

/*
executeToolMaybeDedup 执行工具，并在需要时避免重复抓取相同目标。
*/
func (a *Agent) executeToolMaybeDedup(name, arguments string, autoApprove bool, sess *session.Session, toolURLRepeatCount map[string]int, toolURLLastResult map[string]string, duplicateFetchLimit int) (string, error) {
	if key := normalizedToolTarget(name, arguments); key != "" && toolURLRepeatCount[key] > duplicateFetchLimit {
		if cached := strings.TrimSpace(toolURLLastResult[key]); cached != "" {
			return fmt.Sprintf("Skipped duplicate %s for %s. Reuse previous fetched content.\n\n%s", name, key, cached), nil
		}
		return fmt.Sprintf("Skipped duplicate %s for %s. Reuse earlier fetched content.", name, key), nil
	}
	return a.executeToolWithSession(name, arguments, autoApprove, sess)
}

/*
compactToolResultForContext 将工具结果压缩成适合继续放入上下文的文本。
*/
func (s *loopRuntimeState) noteExplorationResult(call provider.ToolCall, resultBytes int) {
	if s == nil || resultBytes <= 0 || !isExplorationTool(call) {
		return
	}
	s.explorationBytes += resultBytes
}

// isExplorationTool is the single policy for counting, handing off and replacing
// inspection results. Mixed-action tools must be classified by the actual call:
// e.g. memory recall is evidence, but memory remember is a durable write.
// Unknown tools and unrestricted shell/browser commands stay in the parent.
func isExplorationTool(call provider.ToolCall) bool {
	switch strings.ToLower(strings.TrimSpace(call.Name)) {
	case "file_read", "file_list", "document_read", "web_search", "web_fetch",
		"data_query", "csv_query", "sql_query", "db_schema", "log", "log_file",
		"recall", "rag_search":
		return true
	case "data", "memory":
		var args struct {
			Action string `json:"action"`
		}
		if err := json.Unmarshal([]byte(call.Arguments), &args); err != nil {
			return false
		}
		action := strings.ToLower(strings.TrimSpace(args.Action))
		if strings.EqualFold(strings.TrimSpace(call.Name), "memory") {
			return action == "recall"
		}
		switch action {
		case "log", "query", "csv", "sql", "schema":
			return true
		}
	}
	return false
}

func shouldHandOffExploration(loopCfg LoopConfig, state *loopRuntimeState, executed []executedToolCall) bool {
	if state == nil || state.handoffUsed || state.explorationBytes < explorationHandoffBytes {
		return false
	}
	if state.consecutiveToolOnlyIters < 2 {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(loopCfg.Source), "subagent") {
		return false
	}
	for _, execResult := range executed {
		if !isExplorationTool(execResult.ToolCall) {
			return false
		}
	}
	return len(executed) > 0
}

func (a *Agent) maybeHandOffExploration(messages []provider.Message, executed []executedToolCall, loopCfg LoopConfig, state *loopRuntimeState, sess *session.Session, userRequest string) []provider.Message {
	if a == nil || a.Delegate() == nil || !shouldHandOffExploration(loopCfg, state, executed) {
		return messages
	}
	ownerSessionID := ""
	if sess != nil {
		ownerSessionID = sess.ID
	}
	taskID, summary, err := a.Delegate().RunExplorationHandoff(
		context.Background(),
		ownerSessionID,
		explorationHandoffDescription(userRequest),
		explorationHandoffContext(executed),
		loopCfg.Timeout,
	)
	state.handoffUsed = true
	state.explorationBytes = 0
	if err != nil {
		logger.Warn("exploration handoff failed", "error", err, "task_id", taskID)
		return messages
	}
	replaced := replaceExplorationToolResults(messages, executed)
	return append(replaced, provider.Message{
		Role:    "user",
		Content: explorationHandoffNote(taskID, summary),
	})
}

func explorationHandoffDescription(userRequest string) string {
	request := strings.TrimSpace(userRequest)
	if request == "" {
		request = "Continue the current investigation."
	}
	return "Continue this investigation in a clean context. Return only the conclusion, key paths, failures, and unfinished work.\n\n" + request
}

func explorationHandoffContext(executed []executedToolCall) string {
	var b strings.Builder
	b.WriteString("Already observed in the parent context:\n")
	for _, execResult := range executed {
		if !isExplorationTool(execResult.ToolCall) {
			continue
		}
		fmt.Fprintf(&b, "- %s (%d bytes)\n", execResult.ToolCall.Name, len(execResult.Result))
	}
	b.WriteString("Do not paste raw tool output. Cite paths and say what remains unverified.")
	return b.String()
}

func explorationHandoffNote(taskID, summary string) string {
	summary = strings.TrimSpace(summary)
	runes := []rune(summary)
	if len(runes) > explorationHandoffSummaryBytes {
		summary = string(runes[:explorationHandoffSummaryBytes]) + "..."
	}
	return fmt.Sprintf("%s task=%s. Parent tool output was removed from context; the full transcript stays in the sub-agent session.\n%s", explorationHandoffMarker, taskID, summary)
}

func replaceExplorationToolResults(messages []provider.Message, executed []executedToolCall) []provider.Message {
	replaced := make(map[string]executedToolCall, len(executed))
	for _, execResult := range executed {
		if isExplorationTool(execResult.ToolCall) && len(execResult.Result) > 0 {
			replaced[execResult.ToolCall.ID] = execResult
		}
	}
	out := make([]provider.Message, len(messages))
	copy(out, messages)
	for i := range out {
		execResult, ok := replaced[out[i].ToolCallID]
		if !ok || out[i].Role != "tool" {
			continue
		}
		out[i].Content = fmt.Sprintf("[Tool Summary]\n- tool: %s\n- finding: output removed after exploration handoff (%d bytes)", execResult.ToolCall.Name, len(execResult.Result))
	}
	return out
}

func compactToolResultForContext(toolName, result string) string {
	return compactToolResultForContextKey(toolName, result, "", false)
}

// compactToolResultForContextKey prepares one tool result for the next turn.
// The one-line finding stays, then the shape rewrite and the line compressor
// share the same rune budget. assignmentKey selects the A/B arm; the paired
// lengths are recorded either way.
func compactToolResultForContextKey(toolName, result, assignmentKey string, toolError bool) string {
	out := strings.TrimSpace(result)
	if out == "" {
		return result
	}
	// A replayed result is evidence of a previous load, never a grant for a new turn.
	if toolName == "tool_load" && isAppendResult(out) {
		return appendOmitted
	}
	summary := summarizeToolResult(toolName, out)
	if summary != "" && toolName != "file_list" {
		out = fmt.Sprintf("[Tool Summary]\n- tool: %s\n- finding: %s\n\n%s", toolName, summary, out)
	}

	return compactToolResultAB(toolName, out, assignmentKey, toolResultRuneLimit(toolName), toolError)
}

func toolResultRuneLimit(toolName string) int {
	switch toolName {
	case "web_search":
		return 2400
	case "web_fetch", "opencli":
		return 6000
	case "file_list":
		return 1200
	default:
		return 8000
	}
}

// truncateToolResultForContext keeps identifier-bearing lines and drops the most
// redundant lines first, instead of cutting a fixed head and tail. The budget is
// the per-tool rune limit described in compactToolResultForContext.
func truncateToolResultForContext(out string, limit int) string {
	return compressToolResultLines(out, limit)
}

// extractRequiredToolNames 从用户输入中提取显式点名的工具（按出现顺序）。
/*
extractRequiredToolNames 从用户输入中提取被显式点名要求使用的工具名。
*/
func (a *Agent) extractRequiredToolNames(input string) []string {
	if a == nil || a.tools == nil {
		return nil
	}
	type hit struct {
		name string
		pos  int
	}

	var hits []hit
	for _, t := range a.tools.ListModelVisible() {
		if !modelToolVisible(a.tools, t.Name) {
			continue
		}
		if t.Name == "subagent" {
			if d := parseDelegationIntent(input); d.requested {
				hits = append(hits, hit{name: t.Name, pos: d.position})
			}
			continue
		}
		searchFrom := 0
		for {
			idx := strings.Index(input[searchFrom:], t.Name)
			if idx < 0 {
				break
			}
			pos := searchFrom + idx
			if isExplicitRequiredToolMention(input, pos, t.Name) {
				hits = append(hits, hit{name: t.Name, pos: pos})
			}
			searchFrom = pos + len(t.Name)
		}
	}
	if len(hits) == 0 {
		return nil
	}

	sort.SliceStable(hits, func(i, j int) bool {
		return hits[i].pos < hits[j].pos
	})

	seen := make(map[string]struct{}, len(hits))
	result := make([]string, 0, len(hits))
	for _, h := range hits {
		if _, ok := seen[h.name]; ok {
			continue
		}
		seen[h.name] = struct{}{}
		result = append(result, h.name)
	}
	return result
}

func isExplicitRequiredToolMention(input string, pos int, name string) bool {
	if pos < 0 || strings.TrimSpace(name) == "" {
		return false
	}
	if pos > len(input) {
		pos = len(input)
	}
	start := pos - 64
	if start < 0 {
		start = 0
	}
	end := pos + len(name) + 32
	if end > len(input) {
		end = len(input)
	}
	window := input[start:end]
	if toolMentionNegated(input, pos) {
		return false
	}
	lower := strings.ToLower(window)
	lowerName := strings.ToLower(name)
	if strings.Contains(window, "必须调用") ||
		strings.Contains(window, "强制调用") ||
		strings.Contains(window, "调用 "+name) ||
		strings.Contains(window, "调用"+name) ||
		strings.Contains(window, "用 "+name) ||
		strings.Contains(window, "用"+name) ||
		strings.Contains(lower, "use "+lowerName) ||
		strings.Contains(lower, "call "+lowerName) ||
		strings.Contains(lower, "tool "+lowerName) ||
		strings.Contains(lower, "to="+lowerName) {
		return true
	}
	// "调用一次 file_read" keeps the verb in the same clause without gluing
	// it to the tool name.
	return clauseRequestsTool(input, pos)
}

func clauseRequestsTool(input string, pos int) bool {
	clause := strings.ToLower(clauseBeforeTool(toolMentionContext(input, pos)))
	if clause == "" {
		return false
	}
	for _, verb := range []string{"调用", "使用", "use ", "call "} {
		if strings.Contains(clause, verb) {
			return true
		}
	}
	return false
}

// toolMentionNegated reports whether this occurrence is in a clause that
// forbids the tool. Only the text between the previous sentence boundary and
// the tool name counts, so an earlier "不要解释" cannot drop a later
// "调用 file_read".
func toolMentionNegated(input string, pos int) bool {
	clause := clauseBeforeTool(toolMentionContext(input, pos))
	if clause == "" {
		return false
	}
	negatives := []string{
		"不要使用", "禁止使用", "别使用", "不要调用", "不要用", "别调用", "别用", "禁止调用", "禁止用",
		"不能调用", "不能用", "不可调用", "不可用", "不用调用",
		"do not call", "do not use", "don't call", "don't use", "never call", "never use",
	}
	lower := strings.ToLower(clause)
	for _, neg := range negatives {
		if strings.Contains(lower, strings.ToLower(neg)) {
			return true
		}
	}
	return false
}

func toolMentionContext(input string, pos int) string {
	if pos < 0 {
		return ""
	}
	if pos > len(input) {
		pos = len(input)
	}
	start := pos - 64
	if start < 0 {
		start = 0
	}
	return input[start:pos]
}

func clauseBeforeTool(before string) string {
	cut := 0
	for i, r := range before {
		switch r {
		case '。', '\n', '；', ';', '.', '!', '！', '？', '?':
			cut = i + utf8.RuneLen(r)
		}
	}
	return strings.TrimSpace(before[cut:])
}

// fitContextWindow 裁剪消息列表到上下文窗口内
/*
fitContextWindow 将消息序列裁剪到上下文窗口预算内。
*/
func (a *Agent) fitContextWindow(messages []provider.Message) []provider.Message {
	// Computer frames are transient observations. Remove them before fitting so
	// an old screenshot cannot disable trimming or accumulate across steps; the
	// latest frame is restored after fitting.
	var latestComputerFrame *provider.Message
	for i := range messages {
		if isTransientComputerObservation(messages[i]) {
			copy := messages[i]
			latestComputerFrame = &copy
		}
	}
	messages = removeTransientComputerObservations(messages)
	if a == nil || a.contextWin == nil {
		if latestComputerFrame != nil {
			messages = append(messages, *latestComputerFrame)
		}
		return messages
	}
	// Structured parts are not represented in contextx.Message. Hold those
	// messages out of Fit, trim the text history, then restore them in place.
	// A single image must not keep the whole history.
	held := make(map[int]provider.Message)
	text := make([]provider.Message, 0, len(messages))
	for i, msg := range messages {
		if len(msg.ContentParts) == 0 {
			text = append(text, msg)
			continue
		}
		held[i] = msg
	}
	text = a.projectToolEvidence(text)
	if len(text) > 0 {
		fitted, trimResult := a.contextWin.Fit(a.toContextMessages(text))
		if trimResult.Trimmed {
			text = a.fromContextMessages(fitted)
		}
	}
	messages = restoreHeldMessages(text, held, len(messages))
	if latestComputerFrame != nil {
		messages = append(messages, *latestComputerFrame)
	}
	return messages
}

func restoreHeldMessages(text []provider.Message, held map[int]provider.Message, originalLen int) []provider.Message {
	if len(held) == 0 {
		return text
	}
	trimmed := originalLen - len(text) - len(held)
	if trimmed < 0 {
		trimmed = 0
	}
	out := make([]provider.Message, 0, len(text)+len(held))
	textIdx := 0
	for i := 0; i < originalLen; i++ {
		if msg, ok := held[i]; ok {
			out = append(out, msg)
			continue
		}
		if i < trimmed {
			continue
		}
		if textIdx >= len(text) {
			break
		}
		out = append(out, text[textIdx])
		textIdx++
	}
	for textIdx < len(text) {
		out = append(out, text[textIdx])
		textIdx++
	}
	return out
}

// indexConversationTurn 将最终答案索引进 RAG（异步执行）
/*
indexConversationTurn 异步将本轮最终答案写入 RAG。
它使用每轮唯一的 source，避免固定 source 导致的新答案覆盖旧答案问题。
*/
func (a *Agent) indexConversationTurn(userInput, assistantResponse string) {
	go func() {
		source, title, content, ok := buildFinalAnswerRAGDocument(userInput, assistantResponse)
		if !ok {
			return
		}

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		if _, err := a.ragManager.IndexText(source, title, content); err != nil {
			// 索引失败不影响主流程，静默忽略
			_ = ctx.Err()
		} else {
			a.recordRAGIndex()
		}
	}()
}

func autoIndexFinalAnswersEnabled() bool {
	value := strings.TrimSpace(os.Getenv("LH_RAG_INDEX_FINAL_ANSWERS"))
	if value == "" {
		return false
	}
	switch strings.ToLower(value) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

/*
buildFinalAnswerRAGDocument 将最终答案整理成适合写入 RAG 的文档。
*/
func buildFinalAnswerRAGDocument(userInput, assistantResponse string) (source, title, content string, ok bool) {
	assistantResponse = strings.TrimSpace(utils.SanitizeToolProtocolOutput(assistantResponse))
	userInput = strings.TrimSpace(userInput)
	if assistantResponse == "" {
		return "", "", "", false
	}

	title = userInput
	if title == "" {
		title = "Final Answer"
	}
	if len(title) > 80 {
		title = title[:80] + "..."
	}

	var b strings.Builder
	b.WriteString("Final Answer:\n")
	b.WriteString(assistantResponse)
	if userInput != "" {
		b.WriteString("\n\nUser Request:\n")
		b.WriteString(userInput)
	}
	content = b.String()

	h := fnv.New64a()
	_, _ = h.Write([]byte(userInput))
	_, _ = h.Write([]byte{'\n'})
	_, _ = h.Write([]byte(assistantResponse))
	source = fmt.Sprintf("conversation/final/%x", h.Sum64())
	return source, title, content, true
}

/*
saveFinalAnswerDocument 将本轮最终答案落盘为 Markdown 文档。
*/
func (a *Agent) saveFinalAnswerDocument(sessionID, userInput, assistantResponse string) error {
	if a == nil || a.cfg == nil {
		return nil
	}

	source, title, content, ok := buildFinalAnswerRAGDocument(userInput, assistantResponse)
	if !ok {
		return nil
	}

	dir := filepath.Join(a.cfg.HomeDir(), "knowledge", "final_answers")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create final answer dir: %w", err)
	}

	filename := buildFinalAnswerFilename(source, time.Now())
	path := filepath.Join(dir, filename)

	var b strings.Builder
	b.WriteString("# ")
	b.WriteString(title)
	b.WriteString("\n\n")
	b.WriteString("- Generated At: ")
	b.WriteString(time.Now().Format(time.RFC3339))
	b.WriteString("\n")
	if strings.TrimSpace(sessionID) != "" {
		b.WriteString("- Session ID: ")
		b.WriteString(sessionID)
		b.WriteString("\n")
	}
	b.WriteString("- Source: ")
	b.WriteString(source)
	b.WriteString("\n\n")
	b.WriteString("## Final Answer\n\n")
	b.WriteString(strings.TrimSpace(utils.SanitizeToolProtocolOutput(assistantResponse)))
	if strings.TrimSpace(userInput) != "" {
		b.WriteString("\n\n## User Request\n\n")
		b.WriteString(strings.TrimSpace(userInput))
	}
	b.WriteString("\n\n## RAG Content\n\n")
	b.WriteString(content)
	b.WriteString("\n")

	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		return fmt.Errorf("write final answer doc: %w", err)
	}
	return nil
}

/*
buildFinalAnswerFilename 为最终答案文档生成稳定且可读的文件名。
*/
func buildFinalAnswerFilename(source string, now time.Time) string {
	h := fnv.New64a()
	_, _ = h.Write([]byte(source))
	return fmt.Sprintf("%s_%x.md", now.Format("20060102_150405"), h.Sum64())
}

// executeToolWithSession 执行工具调用（带 session，支持 shell 上下文持久化）
/*
executeToolWithSession 在带会话上下文的情况下执行一次工具调用。
*/
func (a *Agent) executeToolWithSession(name, arguments string, autoApprove bool, sess *session.Session) (output string, err error) {
	sessionID := ""
	if sess != nil {
		sessionID = sess.ID
	}
	startAt := time.Now()
	logger.Debug("tool execution started",
		"session_id", sessionID,
		"tool", name,
		"auto_approve", autoApprove,
		"arguments", arguments,
		"argument_bytes", len(arguments),
	)
	defer func() {
		fields := []any{
			"session_id", sessionID,
			"tool", name,
			"duration_ms", time.Since(startAt).Milliseconds(),
		}
		if err != nil {
			fields = append(fields,
				"error", err,
				"arguments", arguments,
				"output", output,
				"output_bytes", len(output),
			)
			logger.Warn("tool execution failed", fields...)
			return
		}
		fields = append(fields, "output_bytes", len(output))
		logger.Info("tool execution completed", fields...)
		logger.Debug("tool execution output",
			"session_id", sessionID,
			"tool", name,
			"output", output,
			"output_bytes", len(output),
		)
	}()

	// 解析参数
	var args map[string]any
	if arguments != "" {
		if err := json.Unmarshal([]byte(arguments), &args); err != nil {
			args = map[string]any{"raw": arguments}
		}
	}

	// 构建 shell 上下文
	var sc *tool.ShellContext
	if sess != nil {
		cwd := sess.GetCwd()
		env := sess.GetEnv()
		if cwd != "" || len(env) > 0 {
			sc = &tool.ShellContext{
				Cwd: cwd,
				Env: env,
			}
		}
	}

	// 通过 Gateway 执行
	var result *tool.GatewayResult
	if sc != nil {
		result, err = a.gateway.ExecuteWithShellContext(name, args, "", sc)
	} else {
		result, err = a.gateway.Execute(name, args, "")
	}
	if err != nil {
		return "", err
	}

	// terminal 执行后更新 session 的 cwd/env
	if sess != nil && name == "terminal" {
		a.updateShellContext(sess, arguments, result.Output)
	}

	output = result.Output
	if a.hooks.Enabled() {
		// PostToolUse: 允许 hook 在工具结果回上下文前改写/脱敏/截断。
		// source 暂传空（匹配全部来源），TODO 接入网关来源。
		output = a.hooks.RunPost(a.canonicalToolName(name), arguments, "", sessionID, output, nil)
	}
	return output, nil
}

// updateShellContext 从 shell 执行结果中提取 cwd 和 env 变更
func (a *Agent) updateShellContext(sess *session.Session, command, output string) {
	_ = output

	currentCwd := strings.TrimSpace(sess.GetCwd())
	for _, segment := range splitShellCommands(command) {
		segment = strings.TrimSpace(segment)
		if segment == "" || strings.Contains(segment, "|") {
			continue
		}

		lower := strings.ToLower(segment)
		switch {
		case strings.HasPrefix(lower, "cd "):
			target := strings.TrimSpace(segment[len("cd "):])
			if target == "" {
				continue
			}
			resolved := resolveShellPath(currentCwd, target)
			if info, err := os.Stat(resolved); err == nil && info.IsDir() {
				sess.SetCwd(resolved)
				currentCwd = resolved
			}
		case strings.HasPrefix(lower, "export "):
			key, value, ok := parseShellExport(segment[len("export "):])
			if ok {
				sess.SetEnv(key, value)
			}
		case strings.HasPrefix(lower, "unset "):
			for _, key := range strings.Fields(segment[len("unset "):]) {
				key = strings.TrimSpace(key)
				if key != "" {
					sess.UnsetEnv(key)
				}
			}
		}
	}
}

/*
splitShellCommands 按常见 shell 连接符拆分命令片段。
*/
func splitShellCommands(command string) []string {
	trimmed := strings.TrimSpace(command)
	if trimmed == "" {
		return nil
	}
	return shellCommandSeparator.Split(trimmed, -1)
}

/*
resolveShellPath 根据当前工作目录解析 shell 中的路径参数。
*/
func resolveShellPath(baseCwd, target string) string {
	target = strings.TrimSpace(target)
	if target == "" {
		return ""
	}
	if filepath.IsAbs(target) {
		return filepath.Clean(target)
	}
	if baseCwd != "" {
		return filepath.Clean(filepath.Join(baseCwd, target))
	}
	if abs, err := filepath.Abs(target); err == nil {
		return abs
	}
	return filepath.Clean(target)
}

/*
parseShellExport 解析 export 语句中的键值对。
*/
func parseShellExport(expr string) (string, string, bool) {
	key, value, ok := strings.Cut(strings.TrimSpace(expr), "=")
	if !ok {
		return "", "", false
	}
	key = strings.TrimSpace(key)
	value = strings.TrimSpace(value)
	if key == "" {
		return "", "", false
	}
	if unquoted, err := strconv.Unquote(value); err == nil {
		value = unquoted
	}
	return key, value, true
}

// buildMessages 构建消息列表
/*
buildMessages 使用默认上下文选项构造一次普通对话的消息列表。
*/
func (a *Agent) buildMessages(userInput string) []provider.Message {
	return a.buildContextMessages(context.Background(), nil, userInput, defaultContextBuildOptions())
}

// isToolParallelSafe 检查工具是否可安全并发执行
/*
isToolParallelSafe 判断某个工具是否可以安全并发执行。
*/
func (a *Agent) isToolParallelSafe(toolName string) bool {
	t, ok := a.tools.Get(toolName)
	if !ok {
		return false // 未知工具保守处理
	}
	return t.ParallelSafe
}

// ParallelSummarizeThreshold 触发并行摘要的对话条数阈值
const ParallelSummarizeThreshold = 20

// ParallelSummarize 并行摘要对话历史
// 当对话超过阈值时，将对话分成两半，用 goroutine 并行调用 LLM 摘要
// 合并结果替换原对话
/*
ParallelSummarize 对消息列表执行并行摘要压缩。
*/
func (a *Agent) ParallelSummarize(messages []provider.Message) ([]provider.Message, error) {
	if len(messages) <= ParallelSummarizeThreshold {
		return messages, nil // 未达阈值，不处理
	}

	// 保留 system 消息
	var systemMsgs []provider.Message
	var conversationMsgs []provider.Message
	for _, msg := range messages {
		if msg.Role == "system" {
			systemMsgs = append(systemMsgs, msg)
		} else {
			conversationMsgs = append(conversationMsgs, msg)
		}
	}

	if len(conversationMsgs) <= ParallelSummarizeThreshold {
		return messages, nil
	}

	// 将对话分成两半
	mid := len(conversationMsgs) / 2
	firstHalf := conversationMsgs[:mid]
	secondHalf := conversationMsgs[mid:]

	// 使用 channel 收集摘要结果
	type summarizeResult struct {
		summary string
		err     error
	}
	resultCh := make(chan summarizeResult, 2)
	turnProvider := a.baseProviderSnapshot()
	if !turnProvider.valid() {
		return messages, fmt.Errorf("provider not initialized")
	}

	// 定义摘要 prompt
	summarizePrompt := func(msgs []provider.Message, part string) string {
		var sb strings.Builder
		sb.WriteString(fmt.Sprintf("Please summarize the following conversation %s concisely in 2-3 sentences. ", part))
		sb.WriteString("Preserve key information, decisions, and action items. ")
		sb.WriteString("Output only the summary, no additional commentary.\n\n")
		sb.WriteString("Conversation:\n")
		for _, m := range msgs {
			role := m.Role
			if role == "assistant" {
				role = "Assistant"
			} else {
				role = "User"
			}
			sb.WriteString(fmt.Sprintf("%s: %s\n", role, m.Content))
		}
		return sb.String()
	}

	// 并发摘要两半对话
	ctx := context.Background()

	// 第一部分
	go func() {
		prompt := summarizePrompt(firstHalf, "(first part)")
		messages := []provider.Message{
			{Role: "system", Content: getConversationSummaryPrompt()},
			{Role: "user", Content: prompt},
		}

		resp, err := a.chatLoopIteration(ctx, messages, provider.CallOptions{}, true, turnProvider)
		if err != nil {
			resultCh <- summarizeResult{summary: "", err: err}
			return
		}
		resultCh <- summarizeResult{summary: resp.Content, err: nil}
	}()

	// 第二部分
	go func() {
		prompt := summarizePrompt(secondHalf, "(second part)")
		messages := []provider.Message{
			{Role: "system", Content: getConversationSummaryPrompt()},
			{Role: "user", Content: prompt},
		}

		resp, err := a.chatLoopIteration(ctx, messages, provider.CallOptions{}, true, turnProvider)
		if err != nil {
			resultCh <- summarizeResult{summary: "", err: err}
			return
		}
		resultCh <- summarizeResult{summary: resp.Content, err: nil}
	}()

	// 收集两个摘要结果
	var firstSummary, secondSummary string
	for i := 0; i < 2; i++ {
		result := <-resultCh
		if result.err != nil {
			// 如果摘要失败，返回原始消息
			return messages, result.err
		}
		if firstSummary == "" {
			firstSummary = result.summary
		} else {
			secondSummary = result.summary
		}
	}

	// 合并摘要
	var summaryContent strings.Builder
	summaryContent.WriteString("[Conversation Summary - Parallel Summarization]\n")
	summaryContent.WriteString(fmt.Sprintf("First Part Summary: %s\n", firstSummary))
	summaryContent.WriteString(fmt.Sprintf("Second Part Summary: %s\n", secondSummary))
	summaryContent.WriteString("\n[End Summary]\n")

	// 构建新的消息列表：system + 摘要 + 最近少量原始消息
	newMessages := make([]provider.Message, 0, len(systemMsgs)+1+5)

	// 添加 system 消息
	newMessages = append(newMessages, systemMsgs...)

	// 添加摘要消息
	newMessages = append(newMessages, provider.Message{
		Role:    "system",
		Content: summaryContent.String(),
	})

	// 保留最后 5 条原始对话作为上下文
	keepCount := 5
	if keepCount > len(conversationMsgs) {
		keepCount = len(conversationMsgs)
	}
	startIdx := len(conversationMsgs) - keepCount
	newMessages = append(newMessages, conversationMsgs[startIdx:]...)

	return newMessages, nil
}

func (result *LoopResult) observeRoundUsage(resp *provider.Response) {
	result.TokensUsed += resp.TokensUsed
	var roundUsage *provider.TokenUsage
	if resp.Usage != nil || resp.TokensUsed > 0 {
		if result.Usage == nil {
			result.Usage = &provider.TokenUsage{}
		}
		result.Usage.AddResponse(resp)
		roundUsage = &provider.TokenUsage{}
		roundUsage.AddResponse(resp)
	}
	result.RoundUsage = roundUsage
	result.UsageIncomplete = result.UsageIncomplete || roundUsage == nil

}
