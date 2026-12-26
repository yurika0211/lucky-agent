package agent

import (
	"github.com/yurika0211/luckyagent-runtime/provider"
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
