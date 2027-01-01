package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/yurika0211/luckyagent-runtime/credentials"
	"github.com/yurika0211/luckyagent-runtime/sandbox"
	"github.com/yurika0211/luckyagent-runtime/session"
	"github.com/yurika0211/luckyagent-runtime/tool"
	hosttools "github.com/yurika0211/luckyagent-tools"
	"github.com/yurika0211/luckyagent-tools/hitl"
)

type detailedToolExecutionResult struct {
	// Set only after the terminal_output gateway returns successfully. A log
	// page may contain arbitrary diagnostics about the command being observed.
	TerminalOutputRead bool `json:"terminal_output_read,omitempty"`
	Output             string
	Metadata           map[string]any
	Observations       []tool.Observation
	Duration           time.Duration
}

// canonicalToolName converts a model-facing OpenAI-compatible name back to
// the registry name used by policies and hooks. The registry remains the
// single source of truth for this mapping.
func (a *Agent) canonicalToolName(name string) string {
	name = stringsTrimSpace(name)
	if a == nil || a.tools == nil {
		return name
	}
	if resolved, ok := a.tools.Get(name); ok && resolved != nil {
		return resolved.Name
	}
	return name
}

func (a *Agent) executeToolMaybeDedupDetailed(
	name, arguments string,
	autoApprove bool,
	sess *session.Session,
	toolURLRepeatCount map[string]int,
	toolURLLastResult map[string]string,
	duplicateFetchLimit int,
	sourceOpt ...string,
) (detailedToolExecutionResult, error) {
	return a.executeToolMaybeDedupDetailedContext(context.Background(), name, arguments, autoApprove, sess, toolURLRepeatCount, toolURLLastResult, duplicateFetchLimit, sourceOpt...)
}

func (a *Agent) executeToolMaybeDedupDetailedContext(
	ctx context.Context,
	name, arguments string,
	autoApprove bool,
	sess *session.Session,
	toolURLRepeatCount map[string]int,
	toolURLLastResult map[string]string,
	duplicateFetchLimit int,
	sourceOpt ...string,
) (detailedToolExecutionResult, error) {
	if key := normalizedToolTarget(name, arguments); key != "" && toolURLRepeatCount[key] > duplicateFetchLimit {
		if cached := stringsTrimSpace(toolURLLastResult[key]); cached != "" {
			return detailedToolExecutionResult{Output: "Skipped duplicate " + name + " for " + key + ". Reuse previous fetched content.\n\n" + cached}, nil
		}
		return detailedToolExecutionResult{Output: "Skipped duplicate " + name + " for " + key + ". Reuse earlier fetched content."}, nil
	}
	return a.executeToolWithSessionDetailedContext(ctx, name, arguments, autoApprove, sess, sourceOpt...)
}

func toolMetricsResult(out detailedToolExecutionResult, err error) string {
	if stringsTrimSpace(out.Output) != "" {
		return out.Output
	}
	if err != nil {
		return "Error: " + err.Error()
	}
	return ""
}

func (a *Agent) executeToolWithSessionDetailed(name, arguments string, autoApprove bool, sess *session.Session, sourceOpt ...string) (out detailedToolExecutionResult, err error) {
	return a.executeToolWithSessionDetailedContext(context.Background(), name, arguments, autoApprove, sess, sourceOpt...)
}

func (a *Agent) executeToolWithSessionDetailedContext(ctx context.Context, name, arguments string, autoApprove bool, sess *session.Session, sourceOpt ...string) (out detailedToolExecutionResult, err error) {
	started := time.Now()
	defer func() {
		if out.Duration <= 0 {
			out.Duration = time.Since(started)
		}
		if err == nil && !strings.Contains(out.Output, "Error:") {
			if notice := a.announceSkillUse(name, arguments); notice != "" {
				if emit := hitlEmitterFrom(ctx); emit != nil {
					emit(ChatEvent{Type: ChatEventThinking, Name: "skill_use", Content: notice})
				}
				if strings.TrimSpace(out.Output) == "" {
					out.Output = notice
				} else {
					out.Output = notice + "\n" + out.Output
				}
			}
		}
		a.recordSkillToolUsage(name, arguments, out.Output, out.Duration, err)
		// One record per execution, including deny and failure. Duplicate
		// skips return before this function and are not counted. Callers
		// must not record the same call again.
		a.recordExecutedToolMetrics([]toolCallLog{{
			Name:               name,
			Arguments:          arguments,
			Result:             toolMetricsResult(out, err),
			terminalOutputRead: out.TerminalOutputRead,
			Duration:           out.Duration,
		}})
	}()
	if ctx == nil {
		ctx = context.Background()
	}
	source := "cli"
	if len(sourceOpt) > 0 && stringsTrimSpace(sourceOpt[0]) != "" {
		source = stringsTrimSpace(sourceOpt[0])
	}
	sessionID := ""
	if sess != nil {
		sessionID = sess.ID
	}
	if policy, ok := pluginPolicyFromContext(ctx); ok && policy.Config.capabilities != nil && policy.Config.capabilities.isOperation(name) {
		return a.runCapability(ctx, policy, name, arguments, autoApprove, sess, source)
	}
	if snapshot := sandbox.SnapshotFromContext(ctx); snapshot != nil && snapshot.Restricted() && a.tools != nil {
		if registered, ok := a.tools.Get(name); ok && (registered.Category == tool.CatMCP || (registered.Category == pluginCategory && registered.Name != "plugin_info" && registered.Name != "plugin_agent")) {
			return detailedToolExecutionResult{}, fmt.Errorf("tool %s is disabled in restricted sandbox", name)
		}
	}

	var args map[string]any
	if arguments != "" {
		if err := json.Unmarshal([]byte(arguments), &args); err != nil {
			args = map[string]any{"raw": arguments}
		}
	}

	var pendingPlugin *pluginApproval
	if canonical := a.canonicalToolName(name); isBrokeredPluginTool(canonical) {
		pendingPlugin, err = a.pluginApprovalFor(ctx, sess, source, canonical, args)
		if err != nil {
			return detailedToolExecutionResult{}, err
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, pendingPlugin.expires)
		defer cancel()
	}
	// ask_user always waits for the host even when AutoApprove is on: the
	// model is explicitly requesting free-form human input.
	switch canonical := a.canonicalToolName(name); canonical {
	case "memory", "memory_hygiene", "remember":
		if err := validateMemoryBatch(canonical, args); err != nil {
			return detailedToolExecutionResult{}, err
		}
	case metadataTool:
		f, e := parseLookup(args)
		if e != nil {
			return detailedToolExecutionResult{}, e
		}
		if !a.lookupAllowed(ctx, sess, source, f) {
			return detailedToolExecutionResult{}, errMetadataDenied
		}
	case "ask_user":
		return a.executeAskUserHITL(ctx, sessionID, args)
	case "request_credential":
		return a.executeRequestCredentialHITL(ctx, sessionID, scrubCredentialArgs(args))
	}

	// Build the shell context before any gate so the installed-skill check
	// resolves relative targets against the same cwd the tool will receive.
	var sc *tool.ShellContext
	snapshot := sandbox.SnapshotFromContext(ctx)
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
	if snapshot != nil && snapshot.Restricted() {
		if sc == nil {
			sc = &tool.ShellContext{}
		}
		sc.Cwd = snapshot.Root
	}

	// AutoApprove covers ordinary tool permissions, but an installed skill is a
	// user-owned artifact. Changing it requires a separate, exact approval even
	// when the caller approved the skill's execution or enabled AutoApprove.
	mutationKey, mutationReason := a.installedSkillMutation(name, args, sc)
	if mutationKey != "" && !a.skillMutationApprovalSeen(mutationKey) {
		allowed, meta, gateErr := a.waitHITLApproval(ctx, sessionID, name, args, mutationReason, "skill_modify")
		if gateErr != nil {
			return detailedToolExecutionResult{Metadata: meta}, gateErr
		}
		if !allowed {
			return detailedToolExecutionResult{Output: "Error: installed skill modification denied by user", Metadata: meta}, fmt.Errorf("installed skill modification denied by user")
		}
		a.rememberSkillMutationApproval(mutationKey)
		autoApprove = true
	}
	attempt, err := a.reserveMCP(ctx, name)
	if err != nil {
		return detailedToolExecutionResult{}, err
	}
	if attempt != nil {
		defer attempt.release()
	}
	if canonical := a.canonicalToolName(name); requiresCredentialToolApproval(canonical) {
		for key := range args {
			if strings.HasPrefix(key, "_") {
				return detailedToolExecutionResult{}, credentials.ErrRestricted
			}
		}
		ctx = hosttools.PinCredentialArguments(ctx, canonical, args)
	}
	ctx, err = a.actionContext(ctx, sess, source, a.canonicalToolName(name), args, pendingPlugin)
	if err != nil {
		return detailedToolExecutionResult{}, err
	}
	if allowed, meta, gateErr := a.gateToolApproval(ctx, sessionID, name, args, autoApprove); !allowed {
		if gateErr != nil {
			return detailedToolExecutionResult{Metadata: meta}, gateErr
		}
		return detailedToolExecutionResult{
			Output:   "Error: tool execution denied by user",
			Metadata: meta,
		}, fmt.Errorf("tool %s denied by user", name)
	} else if meta != nil {
		if op, ok := ctx.Value(actionKey{}).(*credentials.Action); ok {
			saved, _ := meta["saved"].(bool)
			live := func() bool {
				current, ok := a.sessions.Get(sessionID)
				return ok && current == sess && current.CredentialIncarnation() == op.Session && validCredentialPrincipal(ctx)
			}
			if !live() {
				return detailedToolExecutionResult{}, credentials.ErrRestricted
			}
			ctx = credentials.WithApprovedAction(ctx, *op, saved, live)
		}
		if pendingPlugin != nil {
			ctx = context.WithValue(ctx, pluginApprovalKey{}, pendingPlugin)
		}
		if a.canonicalToolName(name) == metadataTool {
			f, e := parseLookup(args)
			if e != nil || !a.lookupAllowed(ctx, sess, source, f) {
				return detailedToolExecutionResult{}, errMetadataDenied
			}
			ctx = context.WithValue(ctx, metadataKey{}, &lookupApproval{owner: a, session: sess, source: source, home: a.cfg.HomeDir(), filter: f})
		}
		// Allowed after interactive approval: force AutoApprove so nested
		// computer_act gates do not re-prompt for the same action.
		autoApprove = true
	}

	if snapshot != nil && !snapshot.Isolated() && consumesSandboxModeArg(a.canonicalToolName(name)) {
		if args == nil {
			args = make(map[string]any)
		}
		args["_sandbox_mode"] = snapshot.Mode.String()
	}
	if a.stripsHostMetadataArgs(name) {
		args = stripHostMetadataArgs(args)
	}

	var result *tool.GatewayResult
	userRequest := ""
	if len(sourceOpt) > 1 {
		userRequest = stringsTrimSpace(sourceOpt[1])
	}
	if a.canonicalToolName(name) == "create_ephemeral_credential_tool" && args["search_service"] != nil {
		ctx = a.credentialRanking(ctx)
	}
	exec := tool.ExecutionContext{
		Context: ctx, SessionID: sessionID,
		// The CLI/TUI loop is the local trusted entry point. Remote servers
		// should set an explicit allowed_sources policy before enabling control.
		Source: source, UserID: "", UserRequest: userRequest, AutoApprove: autoApprove, Sandbox: snapshot,
	}
	if err := a.validateAppendExecution(ctx, name, sessionID); err != nil {
		return detailedToolExecutionResult{}, err
	}
	if attempt != nil {
		if err := attempt.validate(ctx, a); err != nil {
			return detailedToolExecutionResult{}, err
		}
		attempt.dispatched = true
	}
	if sc != nil {
		result, err = a.gateway.ExecuteWithShellExecutionContext(name, args, "", sc, exec)
	} else {
		result, err = a.gateway.ExecuteWithContext(name, args, "", exec)
	}
	if attempt != nil {
		if err := attempt.finish(ctx, result, err); err != nil {
			return detailedToolExecutionResult{}, err
		}
	}
	if err != nil {
		var approvalErr *tool.ApprovalRequiredError
		if !autoApprove && errors.As(err, &approvalErr) {
			allowed, meta, gateErr := a.waitHITLApproval(ctx, sessionID, name, args, approvalErr.Reason, string(approvalErr.Action.Kind))
			if gateErr != nil {
				return detailedToolExecutionResult{Metadata: meta}, gateErr
			}
			if !allowed {
				return detailedToolExecutionResult{Output: "Error: tool execution denied by user", Metadata: meta}, fmt.Errorf("tool %s denied by user", name)
			}
			if err := a.validateAppendExecution(ctx, name, sessionID); err != nil {
				return detailedToolExecutionResult{}, err
			}
			exec.AutoApprove = true
			if sc != nil {
				result, err = a.gateway.ExecuteWithShellExecutionContext(name, args, "", sc, exec)
			} else {
				result, err = a.gateway.ExecuteWithContext(name, args, "", exec)
			}
		}
		if err != nil {
			return detailedToolExecutionResult{}, err
		}
	}

	output := result.Output
	if sess != nil && (name == "terminal" || a.canonicalToolName(name) == "terminal") {
		a.updateShellContext(sess, arguments, output)
	}
	if a.hooks.Enabled() {
		output = a.hooks.RunPost(a.canonicalToolName(name), arguments, source, sessionID, output, nil)
	}
	return detailedToolExecutionResult{
		Output: output, Metadata: result.Metadata, Observations: result.Observations,
		TerminalOutputRead: result.Success && a.canonicalToolName(name) == "terminal_output",
	}, nil
}

// gateToolApproval returns allowed=true when the tool may run. When the host
// must confirm a PermApprove tool, it blocks until resolved.
func (a *Agent) gateToolApproval(ctx context.Context, sessionID, name string, args map[string]any, autoApprove bool) (allowed bool, meta map[string]any, err error) {
	if a == nil || a.tools == nil {
		return true, nil, nil
	}
	canonical := a.canonicalToolName(name)
	if op, ok := ctx.Value(actionKey{}).(*credentials.Action); ok && requiresCredentialToolApproval(canonical) && canonical != metadataTool {
		return a.approveAction(ctx, sessionID, canonical, args, op)
	}
	if autoApprove && !requiresCredentialToolApproval(canonical) {
		return true, nil, nil
	}
	pluginApproval := false
	if registered, ok := a.tools.Get(canonical); ok && (registered.Category == pluginCategory || registered.Category == tool.CatMCP) {
		permission, permErr := a.tools.CheckPermission(canonical)
		pluginApproval = permErr == nil && permission == tool.PermApprove
	}
	if !pluginApproval && !requiresInteractiveApproval(canonical, args) {
		return true, nil, nil
	}
	reason := toolApprovalReason(canonical, args)
	return a.waitHITLApproval(ctx, sessionID, canonical, args, reason, "")
}

// requiresInteractiveApproval is the set of tools that change local state,
// run shell commands, or delegate work. Read-only lookups stay automatic so
// ordinary questions do not stall on a confirmation card.
func requiresInteractiveApproval(name string, args map[string]any) bool {
	if requiresCredentialToolApproval(name) {
		return true
	}
	switch name {
	case "terminal", "terminal_kill", "file_write", "file_mkdir", "file_move", "file_delete", "file_patch",
		"computer_act", "image_generate", "text_to_speech",
		"delegate_task", "delegate_cancel", "delegate_parallel", "delegate_to_skill", "delegate_to_mcp",
		"cron_add", "cron_remove", "cron_pause", "cron_resume",
		"autonomy", "autonomy_worker_spawn":
		return true
	case "http_request":
		if args == nil {
			return false
		}
		if allow, ok := args["allow_mutation"].(bool); ok && allow {
			return true
		}
		method, _ := args["method"].(string)
		switch strings.ToUpper(strings.TrimSpace(method)) {
		case "", "GET", "HEAD", "OPTIONS":
			return false
		default:
			return true
		}
	case "memory", "memory_hygiene":
		return memoryHygieneMutates(name, args)
	case "opencli":
		action, _ := args["action"].(string)
		action = strings.ToLower(strings.TrimSpace(action))
		return action == "browser" || action == "raw"
	default:
		return false
	}
}

func isBrokeredPluginTool(name string) bool {
	if _, ok := googleManagedTools[name]; ok {
		return true
	}
	return strings.HasPrefix(name, pluginStatusPrefix) || isTencentMapBrokerTool(name) || neteaseMailOperation(name) != ""
}

func requiresCredentialToolApproval(name string) bool {
	name = strings.TrimSpace(name)
	return isBrokeredPluginTool(name) || name == metadataTool || name == "create_ephemeral_credential_tool" ||
		name == "create_ephemeral_credential_terminal_tool" ||
		strings.HasPrefix(name, "tmp_credential_") ||
		strings.HasPrefix(name, "tmp_terminal_credential_")
}

func (a *Agent) waitHITLApproval(ctx context.Context, sessionID, name string, args map[string]any, reason, action string) (bool, map[string]any, error) {
	if a == nil || a.hitl == nil {
		return false, nil, fmt.Errorf("approval required for %s but hitl gate is unavailable", name)
	}
	canonical := a.canonicalToolName(name)
	summary := fmt.Sprintf("需要批准工具调用: %s", canonical)
	if strings.TrimSpace(reason) != "" {
		summary = summary + " — " + strings.TrimSpace(reason)
	}
	res, err := a.hitl.RequestAndWait(ctx, hitlRequest{
		Principal: approvalPrincipal(ctx, canonical),
		Kind:      hitlKindApproval,
		SessionID: sessionID,
		Tool:      canonical,
		Action:    action,
		Reason:    reason,
		Summary:   summary,
		Args:      args,
	}, hitlEmitterFrom(ctx))
	meta := map[string]any{
		"approval_required": map[string]any{
			"tool":   canonical,
			"action": action,
			"reason": reason,
		},
	}
	if err != nil {
		return false, meta, err
	}
	if isAllowDecision(res.Decision) {
		return true, meta, nil
	}
	return false, meta, nil
}

// askUserWaitTimeout is ask_user's own wait limit. The tool must return a
// no-reply result when this elapses, even if the caller context still has
// time left or would otherwise die as context deadline exceeded.
// Tests replace it; production callers leave the default.
var askUserWaitTimeout = hitl.DefaultTimeout

func (a *Agent) executeAskUserHITL(ctx context.Context, sessionID string, args map[string]any) (detailedToolExecutionResult, error) {
	if a == nil || a.hitl == nil {
		return detailedToolExecutionResult{}, fmt.Errorf("ask_user requires the runtime hitl gate")
	}
	prompt := ""
	if args != nil {
		if v, ok := args["prompt"].(string); ok {
			prompt = strings.TrimSpace(v)
		}
		if prompt == "" {
			if v, ok := args["question"].(string); ok {
				prompt = strings.TrimSpace(v)
			}
		}
	}
	if prompt == "" {
		prompt = "请补充完成任务所需的信息"
	}
	waitFor := askUserWaitBudget(ctx, askUserWaitTimeout)
	if waitFor <= 0 {
		return askUserNoReply(prompt, 0), nil
	}
	// Detach from the caller deadline so a parent context deadline cannot
	// turn "the user has not replied" into a tool error. Cancellation still
	// stops the wait.
	waitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), waitFor)
	defer cancel()
	go func() {
		select {
		case <-ctx.Done():
			cancel()
		case <-waitCtx.Done():
		}
	}()
	emit := hitlEmitterFrom(ctx)
	if emit != nil {
		emit(ChatEvent{
			Type:    ChatEventThinking,
			Name:    "ask_user",
			Content: askUserWaitingNotice(waitFor),
		})
	}
	res, err := a.hitl.RequestAndWait(waitCtx, hitlRequest{
		Kind:      hitlKindInput,
		SessionID: sessionID,
		Tool:      "ask_user",
		Prompt:    prompt,
		Reason:    prompt,
		Summary:   "需要你补充信息: " + prompt,
		Args:      args,
	}, emit)
	meta := map[string]any{
		"approval_required": map[string]any{
			"tool":   "ask_user",
			"action": hitlKindInput,
			"reason": prompt,
			"kind":   hitlKindInput,
			"prompt": prompt,
		},
	}
	if err != nil {
		if askUserTimedOut(err, ctx) {
			return askUserNoReply(prompt, waitFor), nil
		}
		return detailedToolExecutionResult{Metadata: meta}, err
	}
	if isDenyDecision(res.Decision) && strings.TrimSpace(res.Input) == "" {
		return detailedToolExecutionResult{
			Output:   "User canceled the input request.",
			Metadata: meta,
		}, nil
	}
	answer := strings.TrimSpace(res.Input)
	if answer == "" {
		answer = strings.TrimSpace(res.Decision)
	}
	if answer == "" {
		return detailedToolExecutionResult{
			Output:   "User submitted an empty answer.",
			Metadata: meta,
		}, nil
	}
	return detailedToolExecutionResult{
		Output:   "User reply: " + answer,
		Metadata: meta,
	}, nil
}

// askUserWaitBudget is how long ask_user may block. A parent deadline shorter
// than the tool limit still ends the wait before the caller is canceled, so
// the result is a no-reply outcome and not context deadline exceeded.
func askUserWaitBudget(ctx context.Context, limit time.Duration) time.Duration {
	if limit <= 0 {
		limit = askUserWaitTimeout
	}
	if ctx == nil {
		return limit
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		return limit
	}
	remaining := time.Until(deadline)
	// Leave a margin so the tool returns before the parent deadline fires.
	const margin = 2 * time.Second
	if remaining <= margin {
		return 0
	}
	if remaining-margin < limit {
		return remaining - margin
	}
	return limit
}

func askUserWaitingNotice(waitFor time.Duration) string {
	seconds := int(waitFor.Round(time.Second) / time.Second)
	if seconds < 1 {
		seconds = 1
	}
	return fmt.Sprintf("正在等你回复，最多再等 %d 秒。", seconds)
}

func askUserTimedOut(err error, parent context.Context) bool {
	if err == nil || !errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if parent != nil && parent.Err() != nil {
		return false
	}
	return true
}

// askUserNoReply is a successful tool result. Callers must not treat it as a
// failed tool call and retry it.
func askUserNoReply(prompt string, waited time.Duration) detailedToolExecutionResult {
	seconds := int(waited.Round(time.Second) / time.Second)
	if seconds < 0 {
		seconds = 0
	}
	output := fmt.Sprintf("User did not reply within %d seconds. Do not retry ask_user for the same question; continue with recorded context or stop.", seconds)
	return detailedToolExecutionResult{
		Output: output,
		Metadata: map[string]any{
			"ask_user": map[string]any{
				"status":      "no_reply",
				"timed_out":   true,
				"waited_secs": seconds,
				"prompt":      prompt,
			},
		},
	}
}

func toolApprovalReason(name string, args map[string]any) string {

	if name == metadataTool {
		return metadataReason(args)
	}
	if args == nil {
		return name
	}
	if r, ok := args["reason"].(string); ok && strings.TrimSpace(r) != "" {
		return strings.TrimSpace(r)
	}
	if cmd, ok := args["command"].(string); ok && strings.TrimSpace(cmd) != "" {
		return "command: " + strings.TrimSpace(cmd)
	}
	if path, ok := args["path"].(string); ok && strings.TrimSpace(path) != "" {
		return "path: " + strings.TrimSpace(path)
	}
	return name
}

func scrubCredentialArgs(args map[string]any) map[string]any {
	if args == nil {
		return nil
	}
	cleaned := make(map[string]any, len(args))
	for key, value := range args {
		switch strings.ToLower(strings.TrimSpace(key)) {
		case "value", "secret", "password", "token", "api_key", "apikey", "credential":
			continue
		default:
			cleaned[key] = value
		}
	}
	return cleaned
}

func stringsTrimSpace(value string) string {
	for len(value) > 0 && (value[0] == ' ' || value[0] == '\t' || value[0] == '\r' || value[0] == '\n') {
		value = value[1:]
	}
	for len(value) > 0 {
		last := value[len(value)-1]
		if last != ' ' && last != '\t' && last != '\r' && last != '\n' {
			break
		}
		value = value[:len(value)-1]
	}
	return value
}

func consumesSandboxModeArg(name string) bool {
	switch strings.TrimSpace(name) {
	case "file_read", "file_write", "file_mkdir", "file_move", "file_delete", "file_patch", "file_list", "file_send":
		return true
	default:
		return false
	}
}

func (a *Agent) stripsHostMetadataArgs(name string) bool {
	if a == nil || a.tools == nil {
		return false
	}
	registered, ok := a.tools.Get(name)
	if !ok || registered == nil {
		registered, ok = a.tools.Get(a.canonicalToolName(name))
		if !ok || registered == nil {
			return false
		}
	}
	if registered.Category == tool.CatMCP {
		return true
	}
	return registered.Category == pluginCategory && registered.Name != "plugin_info" && registered.Name != "plugin_agent"
}

func stripHostMetadataArgs(args map[string]any) map[string]any {
	if args == nil {
		return nil
	}
	cleaned := make(map[string]any, len(args))
	for key, value := range args {
		if strings.HasPrefix(key, "_") {
			continue
		}
		cleaned[key] = value
	}
	return cleaned
}
