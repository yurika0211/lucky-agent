package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"

	"github.com/yurika0211/luckyagent-runtime/credentials"
	"github.com/yurika0211/luckyagent-runtime/session"
	"github.com/yurika0211/luckyagent-runtime/tool"
)

const credentialAction = "credential_action"

type credentialSubjectKey struct{}
type actionKey struct{}
type principalGuardKey struct{}

func WithCredentialGuard(ctx context.Context, guard func() bool) context.Context {
	return context.WithValue(ctx, principalGuardKey{}, guard)
}
func validCredentialPrincipal(ctx context.Context) bool {
	guard, ok := ctx.Value(principalGuardKey{}).(func() bool)
	return !ok || guard != nil && guard()
}
func approvalPrincipal(ctx context.Context, name string) string {
	if requiresCredentialToolApproval(name) {
		return credentialSubject(ctx)
	}
	return ""
}

// WithCredentialPrincipal takes a stable, opaque, authenticated host identity.
// Do not derive this from a session name, message or tool argument.
func WithCredentialPrincipal(ctx context.Context, identity string) context.Context {
	return context.WithValue(ctx, credentialSubjectKey{}, identity)
}
func credentialSubject(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	subject, _ := ctx.Value(credentialSubjectKey{}).(string)
	return subject
}

func (a *Agent) actionContext(ctx context.Context, sess *session.Session, source, name string, args map[string]any, p *pluginApproval) (context.Context, error) {
	if !requiresCredentialToolApproval(name) || name == metadataTool || args["search_service"] != nil && name == httpFactory {
		return ctx, nil
	}
	if !validCredentialPrincipal(ctx) || sess == nil || a.sessions == nil || a.cfg == nil || ctx.Err() != nil {
		return ctx, credentials.ErrRestricted
	}
	active, ok := a.sessions.Get(sess.ID)
	if !ok || active != sess {
		return ctx, credentials.ErrRestricted
	}
	switch source {
	case "cli", "http", "ws", "websocket":
	default:
		return ctx, credentials.ErrRestricted
	}
	if policy, ok := pluginPolicyFromContext(ctx); ok {
		sc := policy.Scope.Normalize()
		if policy.Depth != 0 || sc.IsGroup() || sc.SenderID != "" || sc.ChatID != "" || (sc.Platform != "" && sc.Platform != source) || (policy.Config.SessionID != "" && policy.Config.SessionID != sess.ID) || (policy.Config.Source != "" && policy.Config.Source != source) {
			return ctx, credentials.ErrRestricted
		}
	}
	principal := credentialSubject(ctx)
	if source == "cli" && principal == "" {
		principal = "local-cli"
	}
	if principal == "" {
		return ctx, nil
	} // no durable identity: strict one-time prompt
	// The shell gateway adds private execution metadata to the dispatch map.
	// Freeze a separate copy of approved public parameters before any hook.
	var params map[string]any
	raw, marshalErr := json.Marshal(args)
	if marshalErr != nil || json.Unmarshal(raw, &params) != nil {
		return ctx, credentials.ErrRestricted
	}
	op := credentials.Action{Principal: principal, Session: sess.CredentialIncarnation(), Operation: name, Caller: source, Parameters: params}
	ex := tool.ExecutionContext{Context: ctx, SessionID: sess.ID, Source: source}
	var err error
	switch {
	case p != nil:
		op.Operation = p.grant.Permission
		if p.grant.IsGoogleOAuth() {
			op.Operation = name
		} else if p.grant.IsTencentMap() {
			op.Operation = tencentMapOperation(name)
		} else if p.grant.IsNetEaseMail() {
			op.Operation = neteaseMailOperation(name)
		}
		op.Plugin = &p.grant
		op.Caller = source + "/" + p.grant.Name
		op.Scope = p.grant.Scope
	case name == terminalFactory || name == httpFactory:
		op.Credential, _ = args["credential_ref"].(string)
		op.Scope, _ = args["credential_scope"].(string)
	case strings.HasPrefix(name, "tmp_terminal_credential_") && a.toolServices != nil:
		op.Operation = "terminal"
		op.Credential, op.Scope, op.Template, err = a.toolServices.EphemeralTerminal.GrantConstraint(ex, name)
	case strings.HasPrefix(name, "tmp_credential_") && a.toolServices != nil:
		op.Operation = "http"
		op.Credential, op.Scope, op.Template, err = a.toolServices.Ephemeral.GrantConstraint(ex, name)
	default:
		return ctx, credentials.ErrRestricted
	}
	if err != nil {
		return ctx, credentials.ErrRestricted
	}
	op.Scope, err = credentials.NormalizeScope(op.Scope)
	if err != nil {
		return ctx, credentials.ErrRestricted
	}
	if op.Operation == "terminal" || name == terminalFactory {
		// Include the resolved execution directory in the exact approval.
		op.Parameters = map[string]any{"arguments": params, "workspace": sess.GetCwd()}
	}
	s, err := credentials.NewStore(a.cfg.HomeDir())
	if err != nil {
		return ctx, credentials.ErrRestricted
	}
	defer s.Close()
	op, err = s.PinAction(ctx, op)
	if err != nil {
		return ctx, credentials.ErrRestricted
	}
	return context.WithValue(ctx, actionKey{}, &op), nil
}

func (a *Agent) approveAction(ctx context.Context, sessionID, name string, args map[string]any, op *credentials.Action) (bool, map[string]any, error) {
	meta := map[string]any{"credential_action": true}
	store, err := credentials.NewStore(a.cfg.HomeDir())
	if err != nil {
		return false, nil, credentials.ErrRestricted
	}
	defer store.Close()
	if matched, err := store.RuleDecision(ctx, *op); err != nil || matched {
		meta["saved"] = matched
		return matched, meta, err
	}
	// An unqualified AutoApprove flag cannot create or broaden a saved grant.
	if a.hitl == nil {
		return false, nil, credentials.ErrRestricted
	}
	reason := fmt.Sprintf("确认 %s 使用 %s，范围 %s。仅匹配本次 %s 操作和参数。", op.Caller, op.Credential, op.Scope, op.Operation)
	ex := tool.ExecutionContext{Context: ctx, SessionID: sessionID, Source: op.Caller}
	target := ""
	switch op.Operation {
	case "terminal":
		target = a.toolServices.EphemeralTerminal.GrantCommand(ex, name)
	case "http":
		target = a.toolServices.Ephemeral.GrantTarget(ex, name)
	case terminalFactory:
		target, _ = args["command_template"].(string)
	case httpFactory:
		raw, _ := args["url_template"].(string)
		if u, e := url.Parse(raw); e == nil && u.User == nil {
			target = u.Scheme + "://" + u.Host
		}
	}
	if target != "" {
		reason += fmt.Sprintf(" 目标 %q", target)
	}
	if op.Operation == "http" || op.Operation == "terminal" {
		b, err := json.Marshal(op.Parameters)
		if err != nil || target == "" {
			return false, meta, credentials.ErrRestricted
		}
		reason += " 参数 " + string(b)
	}
	if op.Plugin != nil && (op.Plugin.IsNetEaseMail() || op.Plugin.IsTencentMap()) {
		var description string
		if op.Plugin.IsNetEaseMail() {
			spec, ok := neteaseMailSpecs[name]
			if !ok || spec.Name != op.Operation {
				return false, meta, credentials.ErrRestricted
			}
			description = spec.Description
		} else {
			spec, ok := tencentMapSpecs[name]
			if !ok || spec.Name != op.Operation {
				return false, meta, credentials.ErrRestricted
			}
			description = spec.Description
		}
		params, err := json.Marshal(op.Parameters)
		if err != nil {
			return false, meta, credentials.ErrRestricted
		}
		reason += fmt.Sprintf(" 插件 %s %s。%s 结果将提供给当前对话。参数 %s", op.Plugin.Name, op.Plugin.Version, description, params)
	} else if op.Plugin != nil && op.Plugin.IsGoogleOAuth() {
		spec, ok := googleManagedTools[op.Operation]
		params, err := json.Marshal(op.Parameters)
		if !ok || spec.plugin != op.Plugin.Name || err != nil {
			return false, meta, credentials.ErrRestricted
		}
		reason += fmt.Sprintf(" 插件 %s %s。宿主可刷新 Google 授权。%s 结果将提供给当前对话。参数 %s", op.Plugin.Name, op.Plugin.Version, spec.description, params)
	} else if op.Plugin != nil {
		reason += fmt.Sprintf(" 插件 %s %s，服务 %s，用途 %s，仅返回状态。", op.Plugin.Name, op.Plugin.Version, op.Plugin.Service, op.Plugin.Purpose)
	}
	res, err := a.hitl.RequestAndWait(ctx, hitlRequest{Principal: credentialSubject(ctx), Kind: hitlKindApproval, Action: credentialAction, SessionID: sessionID, Tool: name, Reason: reason, Summary: reason, Args: args}, hitlEmitterFrom(ctx))
	if err != nil || ctx.Err() != nil || !validCredentialPrincipal(ctx) {
		return false, meta, credentials.ErrRestricted
	}
	current, ok := a.sessions.Get(sessionID)
	if !ok || current == nil || current.CredentialIncarnation() != op.Session {
		return false, meta, credentials.ErrRestricted
	}
	if _, err = store.RuleDecision(ctx, *op); err != nil {
		return false, meta, err
	}
	switch res.Decision {
	case "allow", "allow_once":
		return true, meta, nil
	case "allow_session", "allow_always":
		meta["saved"] = true
		if err = store.Remember(ctx, *op, res.Decision); err != nil {
			return false, meta, err
		}
		return true, meta, nil
	default:
		return false, meta, nil
	}
}
