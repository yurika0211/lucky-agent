package agent

import (
	"strings"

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

// Temporary wrappers are always hidden globally. Only the owning service's
// current, session-specific schema can be exposed, never a registry lookup.
func (a *Agent) scopedSchemas(sessionID string) map[string]map[string]any {
	var scoped map[string]map[string]any
	if sessionID == "" || a == nil || a.tools == nil {
		return nil
	}
	for _, s := range a.appendEphemeralToolSchemas(provider.CallOptions{}, sessionID).Tools {
		name := functionToolNameFromSchema(s)
		t, ok := a.tools.Get(name)
		if !ok || t == nil || !t.Enabled || (t.Source != "ephemeral_credential" && t.Source != "ephemeral_credential_terminal") {
			continue
		}
		if perm, err := a.tools.CheckPermission(name); err != nil || perm == tool.PermDeny {
			continue
		}
		if scoped == nil {
			scoped = make(map[string]map[string]any)
		}
		scoped[name] = s
	}
	return scoped
}

func isTemporaryToolName(name string) bool {
	return strings.HasPrefix(name, "tmp_credential_") || strings.HasPrefix(name, "tmp_terminal_credential_")
}

func (a *Agent) filterRegisteredSchemas(opts provider.CallOptions, sessionID string) provider.CallOptions {
	if a == nil || a.tools == nil {
		return opts
	}
	scoped := a.scopedSchemas(sessionID)
	filtered := make([]map[string]any, 0, len(opts.Tools))
	for _, s := range opts.Tools {
		name := functionToolNameFromSchema(s)
		if local, ok := scoped[name]; ok {
			filtered = append(filtered, local)
			continue
		}
		if _, ok := a.tools.Get(name); (ok && !modelToolVisible(a.tools, name)) || (!ok && isTemporaryToolName(name)) {
			continue
		}
		filtered = append(filtered, s)
	}
	opts.Tools = filtered
	opts.ToolChoice = normalizeToolChoiceForTools(opts.ToolChoice, filtered)
	return opts
}

type toolBlock struct {
	reason       string
	schemaQueued bool
}

func blockTool(reason string) *toolBlock { return &toolBlock{reason: reason} }

func (b *toolBlock) message() (string, bool) {
	if b == nil {
		return "", false
	}
	return b.reason, true
}

// Both paths resolve model aliases to the policy name and recheck rewritten
// arguments. Preserve the original name for provider tool-result pairing.
func (a *Agent) prepareModelToolCall(guard *toolExecutionGuard, call provider.ToolCall, source string, sess *session.Session) (provider.ToolCall, *toolBlock) {
	sessionID := ""
	if sess != nil {
		sessionID = sess.ID
	}
	canonical := call
	canonical.Name = a.canonicalToolName(call.Name)
	denial := a.modelCallBlock(guard, canonical, sessionID, call.Name)
	if denial != nil || !a.hooks.Enabled() {
		return call, denial
	}
	args, blocked, msg := a.hooks.RunPre(canonical.Name, call.Arguments, source, sessionID)
	if blocked {
		return call, blockTool(msg)
	}
	call.Arguments, canonical.Arguments = args, args
	return call, a.modelCallBlock(guard, canonical, sessionID)
}

// Apply visibility only at the model boundary. Aggregate tools can still call
// their internal implementations through the registry.
func (a *Agent) modelCallBlocked(guard *toolExecutionGuard, call provider.ToolCall, sessionID string, rawModelName ...string) (string, bool) {
	return a.modelCallBlock(guard, call, sessionID, rawModelName...).message()
}

func (a *Agent) modelCallBlock(guard *toolExecutionGuard, call provider.ToolCall, sessionID string, rawModelName ...string) *toolBlock {
	if guard != nil && guard.capabilities != nil {
		// Only the currently owning session can request a schema repair.
		// Revalidating after hooks or approval must never queue a new load.
		if guard.capabilities.session != sessionID {
			rawModelName = nil
		}
		if denial := guard.capabilities.checkModelCall(a, call.Name, rawModelName...); denial != nil {
			return denial
		}
	}
	if msg, blocked := guard.blockMessage(call); blocked {
		return blockTool(msg)
	}
	if a != nil && a.tools != nil {
		if _, ok := a.tools.Get(call.Name); (ok && !modelToolVisible(a.tools, call.Name)) || (!ok && isTemporaryToolName(call.Name)) {
			if _, local := a.scopedSchemas(sessionID)[call.Name]; local {
				return nil
			}
			return blockTool("Error: tool denied by model visibility policy")
		}
	}
	return nil
}
