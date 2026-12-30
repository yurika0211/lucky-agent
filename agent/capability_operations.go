package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/session"
	"github.com/yurika0211/luckyagent-runtime/tool"
)

const (
	maxFindCalls   = 8
	maxLoadCalls   = 12
	maxLoadIDs     = 8
	maxFindResults = 10
)

func capabilitySchema(name string) map[string]any {
	ids := tool.Param{Type: "array", Required: true, Description: "Exact typed IDs from capability_find", Schema: map[string]any{"items": map[string]any{"type": "string"}, "minItems": 1, "maxItems": maxLoadIDs}}
	op := tool.Tool{Name: name, Parameters: map[string]tool.Param{"ids": ids}}
	switch name {
	case "capability_find":
		op.Description = "Find authorized tools, skills or plugins by name or task. Returns IDs only with short metadata. No execution."
		op.Parameters = map[string]tool.Param{
			"query": {Type: "string", Required: true, Description: "Task or capability name"},
			"type":  {Type: "string", Schema: map[string]any{"enum": []string{"all", "tool", "skill", "plugin"}}},
			"limit": {Type: "integer", Schema: map[string]any{"minimum": 1, "maximum": maxFindResults}},
		}
	case "tool_load":
		op.Description = "Request tool schemas for the NEXT model call. Wait for that request before invoking."
	case "skill_load":
		op.Description = "Read selected skill guidance once via skill_read. Does not execute the workflow."
	case "plugin_load":
		op.Description = "Inspect trusted active plugin metadata. Optional scope lists matching resources, without loading tool schemas."
		op.Parameters["capability_scope"] = tool.Param{Type: "string", Description: "Optional capability name, tool, skill or all"}
	}
	return op.ToOpenAIFormat()
}

type capabilityArgs struct {
	callID string   // from ordered dispatch only, never populated by model JSON
	Query  string   `json:"query"`
	Kind   string   `json:"type"`
	Limit  *int     `json:"limit"`
	IDs    []string `json:"ids"`
	Scope  string   `json:"capability_scope"`
}

func (c *capabilityTurn) find(ctx context.Context, a *Agent, idx capabilityIndex, args capabilityArgs) (any, error) {
	q := strings.ToLower(strings.Join(strings.Fields(args.Query), " "))
	normalized := q
	if e := a.localVectors(); e != nil && e.planner != nil {
		q = strings.TrimSpace(args.Query)
	}
	if q == "" || len(q) > 512 {
		return nil, fmt.Errorf("provide a short non-empty query")
	}
	kind := args.Kind
	if kind == "" {
		kind = "all"
	}
	switch kind {
	case "tool", "skill", "plugin", "all":
	default:
		return nil, fmt.Errorf("unknown capability type")
	}
	limit := 5
	if args.Limit != nil {
		limit = *args.Limit
	}
	if limit < 1 || limit > maxFindResults {
		return nil, fmt.Errorf("limit must be 1..%d", maxFindResults)
	}
	c.mu.Lock()
	if c.loadsUsed >= maxLoadCalls {
		c.mu.Unlock()
		return nil, fmt.Errorf("load limit reached; continue or report the capability gap")
	}
	if c.searchesUsed >= maxFindCalls {
		c.mu.Unlock()
		return nil, fmt.Errorf("search limit reached; continue with available capabilities or report the gap")
	}
	c.searchesUsed++
	c.mu.Unlock()
	hits := c.ranked(ctx, a, idx, q, kind, limit)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	key := fmt.Sprintf("%s/%d/%s", kind, limit, normalized)
	results := []capabilityDescriptor{}
	changed := false
	for _, hit := range hits {
		entry := hit.entry
		old, ok := c.seen[entry.ID]
		changed = changed || !ok || old != entry.capabilityVersion
		c.seen[entry.ID] = entry.capabilityVersion
		version, loaded := c.loaded[entry.ID]
		if entry.Kind == "tool" {
			if c.appended {
				version, loaded = c.appendReady[entry.ID]
			} else {
				version, loaded = c.sent[entry.name]
			}
		}
		entry.Loaded = loaded && version == entry.capabilityVersion
		results = append(results, entry.capabilityDescriptor)
	}
	if c.searches[key] && !changed {
		return nil, fmt.Errorf("duplicate search; use previous IDs or refine the query")
	}
	c.searches[key] = true
	if o := observedRetrieval(ctx); o != nil {
		for _, hit := range hits {
			o.add(hit.entry.ID, selectedSource)
		}
	}
	return map[string]any{"results": results, "remaining_searches": maxFindCalls - c.searchesUsed}, nil
}

func pluginDetails(idx capabilityIndex, e capabilityEntry, scope string) any {
	details := map[string]any{"plugin": e.capabilityDescriptor}
	if scope == "" {
		return details
	}
	kind := "all"
	if scope == "tool" || scope == "skill" || scope == "all" {
		kind, scope = scope, ""
	}
	resources := capabilityIndex{}
	for id, child := range idx {
		if child.Plugin == e.name && child.Kind != "plugin" {
			resources[id] = child
		}
	}
	matches := []capabilityDescriptor{}
	for _, hit := range resources.search(scope, kind, maxFindResults) {
		matches = append(matches, hit.entry.capabilityDescriptor)
	}
	details["resources"] = matches
	return details
}

// Validate the entire batch before scheduling any tool. Existing IDs must be
// rediscovered after a generation change. Never reveal why an ID is invisible.
func (c *capabilityTurn) load(idx capabilityIndex, kind string, args capabilityArgs, read func(string) (string, error)) (any, error) {
	if len(args.IDs) < 1 || len(args.IDs) > maxLoadIDs {
		return nil, fmt.Errorf("supply 1..%d typed IDs", maxLoadIDs)
	}
	c.mu.Lock()
	if c.loadsUsed >= maxLoadCalls {
		for _, id := range args.IDs {
			c.mcp.trace(strings.TrimPrefix(id, "tool:"), nil).record("load", "limit", "not_executed")
		}
		c.mu.Unlock()
		return nil, fmt.Errorf("load limit reached; continue or report the capability gap")
	}
	c.loadsUsed++
	var batch []string
	for _, id := range args.IDs {
		entry, ok := idx[id]
		old, known := c.seen[id]
		if !ok || entry.Kind != kind || (known && old != entry.capabilityVersion) {
			reason := "changed"
			if !ok {
				reason = "unavailable"
			} else if entry.Kind != kind {
				reason = "wrong_type"
			}
			c.mcp.trace(strings.TrimPrefix(id, "tool:"), entry.registered).record("load", reason, "not_executed")
			exhausted := c.loadsUsed >= maxLoadCalls || c.searchesUsed >= maxFindCalls
			c.mu.Unlock()
			if exhausted {
				return nil, fmt.Errorf("capability unavailable; continue or report the gap")
			}
			return nil, fmt.Errorf("capability unavailable or changed; use capability_find again")
		}
		if !slices.Contains(batch, id) {
			batch = append(batch, id)
		}
	}
	if c.appended && kind == "tool" {
		defer c.mu.Unlock()
		return c.appendBatch(idx, batch, args.callID, "tool_load")
	}
	c.mu.Unlock()
	results := []any{}
	for _, id := range batch {
		entry := idx[id]
		c.mu.Lock()
		if kind == "tool" {
			c.mcp.trace(entry.name, entry.registered).record("load", "queued", "not_executed")
		}
		previous, exists := c.loaded[id]
		if exists && previous == entry.capabilityVersion && kind != "plugin" {
			if kind == "tool" && !slices.Contains(c.pending, entry.name) {
				c.pending = append(c.pending, entry.name)
			}
			c.mu.Unlock()
			results = append(results, map[string]string{"id": id, "status": "already loaded"})
			continue
		}
		c.loaded[id] = entry.capabilityVersion
		c.seen[id] = entry.capabilityVersion
		if kind == "tool" {
			c.pending = append(c.pending, entry.name)
		}
		c.mu.Unlock()
		switch kind {
		case "tool":
			results = append(results, map[string]string{"id": id, "status": "queued for next request"})
		case "plugin":
			results = append(results, pluginDetails(idx, entry, args.Scope))
		case "skill":
			body, err := read(entry.name)
			if err != nil {
				c.mu.Lock()
				delete(c.loaded, id)
				c.mu.Unlock()
				results = append(results, map[string]string{"id": id, "error": err.Error()})
				continue
			}
			results = append(results, map[string]string{"id": id, "guidance": body})
		}
	}
	return results, nil
}

func (a *Agent) runCapability(ctx context.Context, policy pluginCallPolicy, name, arguments string, autoApprove bool, sess *session.Session, source string) (out detailedToolExecutionResult, err error) {
	o, callCtx := beginRetrieval(ctx, name, a.localVectors())
	defer func() { o.finish(err) }()
	c := policy.Config.capabilities
	sessionID := ""
	if sess != nil {
		sessionID = sess.ID
	}
	if c == nil || !c.allows(name) || sessionID != c.session || !c.isOperation(name) {
		return out, fmt.Errorf("capability unavailable in this turn")
	}
	if msg, blocked := c.checkCall(a, name); blocked {
		return out, fmt.Errorf("%s", msg)
	}
	if name == appendExecuteName {
		return out, fmt.Errorf("capability_execute must pass the guarded model execution boundary")
	}
	var args capabilityArgs
	if err := json.Unmarshal([]byte(arguments), &args); err != nil {
		return out, fmt.Errorf("invalid capability arguments")
	}
	args.callID = appendLoadID(ctx)
	idx := c.index(a)
	var value any
	if name == "capability_find" {
		value, err = c.find(callCtx, a, idx, args)
	} else {
		value, err = c.load(idx, strings.TrimSuffix(name, "_load"), args, func(skill string) (string, error) {
			// The underlying read retains normal hooks, action restrictions, approval,
			// sandbox and gateway processing. Loading grants no execution authority.
			cfg := policy.Config
			cfg.capabilities = nil
			guard := configuredTurnToolGuard(policy.UserRequest, cfg)
			raw, _ := json.Marshal(map[string]any{"action": "read", "name": skill, "detail": "full", "format": "text", "include_tools": false, "include_commands": false})
			call := provider.ToolCall{Name: "skill_read", Arguments: string(raw)}
			prepared, denial := a.prepareModelToolCall(guard, call, source, sess)
			if denial != nil {
				return "", fmt.Errorf("skill_read denied: %s", denial.reason)
			}
			if prepared.Arguments != call.Arguments {
				return "", fmt.Errorf("skill_read arguments changed; request a direct read")
			}
			result, err := a.executeToolWithSessionDetailedContext(ctx, "skill_read", call.Arguments, autoApprove, sess, source, policy.UserRequest)
			return result.Output, err
		})
	}
	if err != nil {
		return out, err
	}
	if loads, ok := value.([]any); ok && o != nil {
		for _, item := range loads {
			if fields, ok := item.(map[string]string); ok && fields["error"] != "" {
				o.failedLoads++
			}
		}
	}
	response, err := json.Marshal(value)
	out.Output = string(response)
	return out, err
}
