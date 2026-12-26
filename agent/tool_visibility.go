package agent

import (
	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/session"
	"github.com/yurika0211/luckyagent-runtime/tool"
)

// CheckPermission includes registry overrides. Approval and action-specific
// rules still run at execution time, when the arguments are known.
func modelToolVisible(reg *tool.Registry, name string) bool {
	if reg == nil || name == "" {
		return false
	}
	t, ok := reg.Get(name)
	if !ok || t == nil || !t.Enabled || t.HiddenFromModel {
		return false
	}
	perm, err := reg.CheckPermission(t.Name)
	return err == nil && perm != tool.PermDeny
}

// The catalog may also contain scoped, unregistered ephemeral tools. Their
// owner supplies only VisibleTools(sessionID). Never replace them by name.
func (a *Agent) filterRegisteredSchemas(opts provider.CallOptions) provider.CallOptions {
	if a == nil || a.tools == nil {
		return opts
	}
	filtered := make([]map[string]any, 0, len(opts.Tools))
	for _, s := range opts.Tools {
		name := functionToolNameFromSchema(s)
		if _, ok := a.tools.Get(name); ok && !modelToolVisible(a.tools, name) {
			continue
		}
		filtered = append(filtered, s)
	}
	opts.Tools = filtered
	opts.ToolChoice = normalizeToolChoiceForTools(opts.ToolChoice, filtered)
	return opts
}

// Both paths resolve model aliases to the policy name and recheck rewritten
// arguments. Preserve the original name for provider tool-result pairing.
func (a *Agent) prepareModelToolCall(guard *toolExecutionGuard, call provider.ToolCall, source string, sess *session.Session) (provider.ToolCall, string, bool) {
	if guard != nil && guard.capabilities != nil {
		if msg, blocked := guard.capabilities.checkCall(a, call.Name); blocked {
			return call, msg, true
		}
	}
	canonical := call
	canonical.Name = a.canonicalToolName(call.Name)
	msg, blocked := a.modelCallBlocked(guard, canonical)
	if blocked || !a.hooks.Enabled() {
		return call, msg, blocked
	}
	sessionID := ""
	if sess != nil {
		sessionID = sess.ID
	}
	args, blocked, msg := a.hooks.RunPre(canonical.Name, call.Arguments, source, sessionID)
	if blocked {
		return call, msg, true
	}
	call.Arguments, canonical.Arguments = args, args
	msg, blocked = a.modelCallBlocked(guard, canonical)
	return call, msg, blocked
}

// Apply visibility only at the model boundary. Aggregate tools can still call
// their internal implementations through the registry.
func (a *Agent) modelCallBlocked(guard *toolExecutionGuard, call provider.ToolCall) (string, bool) {
	if msg, blocked := guard.blockMessage(call); blocked {
		return msg, true
	}
	if a != nil && a.tools != nil {
		if _, ok := a.tools.Get(call.Name); ok && !modelToolVisible(a.tools, call.Name) {
			return "Error: tool denied by model visibility policy", true
		}
	}
	return "", false
}
