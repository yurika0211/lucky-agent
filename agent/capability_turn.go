package agent

import (
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/tool"
)

const capabilityRoutingEnv = "LH_CAPABILITY_ROUTING"
const capabilityPrompt = "Available capabilities include tools, skills and installed plugins. For a missing capability call capability_find, then the matching loader with its exact IDs. Only call tools present in this request. A load never grants permission. For privileged terminal work or missing credential references, discover the approved credential lookup and terminal factory. Never guess references or inspect credential storage. Continue the original task after loading. Do not replace native delegation with external CLIs."

var capabilityOperations = []string{"capability_find", "tool_load", "skill_load", "plugin_load"}

func isCapabilityOperation(name string) bool { return slices.Contains(capabilityOperations, name) }

func (c *capabilityTurn) isOperation(name string) bool {
	return isCapabilityOperation(name) || c != nil && c.appended && name == appendExecuteName
}

func positiveSetting(name string, fallback int) int {
	n, err := strconv.Atoi(strings.TrimSpace(os.Getenv(name)))
	if err != nil || n <= 0 {
		return fallback
	}
	return n
}

// Only the current user turn holds this pointer. Tool calls from a single
// model response can run concurrently. Never hold mu while invoking a tool.
type capabilityTurn struct {
	appended                bool
	appendReady             map[string]capabilityVersion
	appendReceipts          map[string]appendReceipt
	cacheProbe              *capabilityCacheProbe
	mcp                     *mcpRecovery
	mu                      sync.Mutex
	session                 string
	restricted              bool
	disabled, allowed       map[string]struct{}
	countLimit, tokenLimit  int
	preferred               map[string]struct{}
	required                []string
	loaded, seen            map[string]capabilityVersion
	pending                 []string
	offered                 map[string]capabilityVersion
	sent                    map[string]capabilityVersion
	searches                map[string]bool
	searchesUsed, loadsUsed int
}

func (a *Agent) startCapabilityTurn(cfg *LoopConfig, input string) bool {
	if cfg == nil || cfg.turn == nil || a == nil || a.tools == nil {
		return false
	}
	cfg.capabilities = nil
	cfg.turn.Provider.mcp = &mcpRecovery{}
	cfg.turn.Provider.bindToolScope(*cfg)
	setting := strings.TrimSpace(os.Getenv(capabilityRoutingEnv))
	on, _ := strconv.ParseBool(setting)
	if !on && !strings.EqualFold(setting, "on") {
		return false
	}
	if _, ok := cfg.turn.Provider.provider.(provider.FunctionCallingProvider); !ok {
		return false
	}
	for _, name := range capabilityOperations {
		if _, exists := a.tools.Get(name); exists {
			return false
		}
	}
	c := &capabilityTurn{
		mcp:        cfg.turn.Provider.mcp,
		countLimit: positiveSetting("LH_TOOL_SCHEMA_LIMIT", 20),
		tokenLimit: positiveSetting("LH_TOOL_SCHEMA_TOKENS", 0),
		loaded:     map[string]capabilityVersion{}, seen: map[string]capabilityVersion{}, searches: map[string]bool{},
		required: slices.Clone(cfg.turn.Provider.requiredTools),
	}
	c.setPolicy(*cfg)
	c.appended = appendModeEnabled(*cfg, input) && c.allows(appendExecuteName)
	if on, _ := strconv.ParseBool(strings.TrimSpace(os.Getenv("LH_CAPABILITY_CACHE_DIAGNOSTICS"))); on {
		c.cacheProbe = &capabilityCacheProbe{}
	}
	if _, exists := a.tools.Get(appendExecuteName); exists {
		c.appended = false
	}
	if !c.allows("capability_find") || !c.allows("tool_load") {
		return false
	}
	c.preferred, _ = a.intentAllowedTools(input)
	// Generic skill intent must not select every installed workflow.
	for name := range c.preferred {
		if strings.HasPrefix(name, "skill_") && strings.HasSuffix(name, "_run") {
			delete(c.preferred, name)
		}
	}
	cfg.capabilities = c
	cfg.turn.Provider.bindToolScope(*cfg)
	return true
}

func (c *capabilityTurn) setPolicy(cfg LoopConfig) {
	c.session = cfg.SessionID
	if cfg.turn != nil && cfg.turn.Session != "" {
		c.session = cfg.turn.Session
	}
	c.restricted = cfg.RestrictTools
	c.disabled = makeToolNameSet(cfg.DisabledTools)
	c.allowed = makeToolNameSet(cfg.AllowedTools)
}

// Bind the final sandbox/role/story policy after admission. Warm up only a
// shortlist of names. Full tool schemas are materialized at request time.
func (c *capabilityTurn) initial(a *Agent, input string, cfg LoopConfig) provider.CallOptions {
	c.setPolicy(cfg)
	idx := c.index(a)
	opts := provider.CallOptions{ToolChoice: "auto"}
	for _, hit := range idx.search(input, "tool", c.countLimit) {
		if hit.score >= 8 {
			c.preferred[hit.entry.name] = struct{}{}
		}
	}
	for _, e := range idx {
		if e.Kind != "tool" {
			continue
		}
		if strings.Contains(input, e.name) && e.name != "subagent" {
			if pos := strings.Index(input, e.name); isExplicitRequiredToolMention(input, pos, e.name) {
				c.required = append(c.required, e.name)
			} else if strings.ContainsAny(e.name, "_.-") {
				c.preferred[e.name] = struct{}{}
			}
		}
	}
	if parseDelegationIntent(input).inspectOnly {
		delete(c.preferred, "subagent")
	}
	if match := a.matchSkillRoute(input); match != nil && match.skill != nil && !match.preferredMissing && match.preferenceErr == nil && !(strings.EqualFold(match.skill.Name, "obsidian") && isLuckyAgentMemoryBackendQuestion(input)) {
		if _, ok := idx["skill:"+match.skill.Name]; ok {
			a.recordMatchedSkillRoute(match, input)
			c.preferred["skill_read"] = struct{}{}
			if match.preferredRun != "" {
				c.preferred[match.preferredRun] = struct{}{}
			}
			if match.explicit && len(c.required) == 0 {
				c.required = append(c.required, "skill_read")
				opts.ToolChoice = map[string]any{"type": "function", "function": map[string]any{"name": "skill_read"}}
			}
		}
	}
	if cfg.Execution != nil || cfg.task != nil || c.restricted || len(c.required) > 0 || !c.allows(appendExecuteName) || !c.allows("tool_load") || !c.allows("capability_find") {
		c.appended = false
	}
	return c.route(a, opts, idx)
}

// Rebuild from current visibility before each request. A registry replacement
// invalidates loads even when the replacement reuses an identical wire name.
func (c *capabilityTurn) route(a *Agent, base provider.CallOptions, idx capabilityIndex) provider.CallOptions {
	if c.appended {
		return c.appendRoute(a, base)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.offered = map[string]capabilityVersion{}
	var schemas []map[string]any
	// The host can publish or retire skills and plugins between model calls.
	// Recompute the available loaders together with their targets.
	kinds := map[string]bool{"tool": true}
	for _, e := range idx {
		kinds[e.Kind] = true
	}
	for _, name := range capabilityOperations {
		if c.loadsUsed >= maxLoadCalls || (name == "capability_find" && c.searchesUsed >= maxFindCalls) {
			continue
		}
		if !c.allows(name) || name != "capability_find" && !kinds[strings.TrimSuffix(name, "_load")] {
			continue
		}
		if _, exists := a.tools.Get(name); exists {
			continue
		}
		schemas = append(schemas, capabilitySchema(name))
		c.offered[name] = capabilityVersion{}
	}
	add := func(name string) {
		name = tool.ToOpenAIName(name)
		if _, ok := c.offered[name]; ok {
			return
		}
		e, ok := idx["tool:"+name]
		if !ok {
			return
		}
		schemas = append(schemas, e.schema())
		c.offered[name] = e.capabilityVersion
	}
	for _, name := range c.required {
		add(name)
	}
	var optional []string
	for id, version := range c.loaded {
		e, ok := idx[id]
		if !ok || version != e.capabilityVersion {
			reason := "changed"
			if !ok {
				reason = "unavailable"
			}
			c.mcp.trace(strings.TrimPrefix(id, "tool:"), version.registered).record("selection", reason, "not_executed")
			delete(c.loaded, id)
			continue
		}
		if e.Kind == "tool" {
			optional = append(optional, e.name)
		}
	}
	for _, name := range c.pending {
		if _, ok := c.loaded["tool:"+name]; ok {
			add(name)
		}
	}
	slices.Sort(optional)
	for _, name := range optional {
		add(name)
	}
	optional = optional[:0]
	for name := range c.preferred {
		optional = append(optional, name)
	}
	slices.Sort(optional)
	for _, name := range optional {
		add(name)
	}
	base.Tools = schemas
	base.ToolChoice = normalizeToolChoiceForTools(base.ToolChoice, schemas)
	return base
}

func (c *capabilityTurn) pins() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	names := slices.Clone(c.required)
	for _, name := range capabilityOperations {
		if _, ok := c.offered[name]; ok {
			names = append(names, name)
		}
	}
	if c.appended {
		return append(names, appendExecuteName)
	}
	return append(names, c.pending...)
}

func (c *capabilityTurn) recordSent(opts provider.CallOptions, messages ...provider.Message) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sent = map[string]capabilityVersion{}
	for _, schema := range opts.Tools {
		name := functionToolNameFromSchema(schema)
		c.sent[name] = c.offered[name]
	}
	if c.appended {
		c.publishAppendReady(messages)
		return
	}
	for name, v := range c.offered {
		if v.registered == nil || v.registered.Category != tool.CatMCP {
			continue
		}
		t := c.mcp.trace(name, nil)
		if _, selected := c.sent[name]; selected {
			t.record("selection", "selected", "not_executed")
		} else {
			t.record("selection", "trimmed", "not_executed")
		}
	}
	c.pending = slices.DeleteFunc(c.pending, func(name string) bool {
		_, sent := c.sent[name]
		_, valid := c.loaded["tool:"+name]
		return sent || !valid
	})
}

func (c *capabilityTurn) checkCall(a *Agent, name string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	name = tool.ToOpenAIName(name)
	version, ok := c.sent[name]
	if !ok {
		reason := "not_selected"
		if slices.Contains(c.pending, name) {
			reason = "queued"
		}
		c.mcp.trace(name, nil).record("call", reason, "not_executed")
		if c.mcp.unresolved(name) {
			return errMCPUnknown.Error(), true
		}
		if c.loadsUsed >= maxLoadCalls || c.searchesUsed >= maxFindCalls {
			return "Discovery limit reached. Use available capabilities or report the gap.", true
		}
		return "Error: Tool not loaded in this request. Use capability_find and the appropriate loader first.", true
	}
	if c.isOperation(name) {
		if _, exists := a.tools.Get(name); exists {
			return "Capability interface changed. Retry in a new turn.", true
		}
		return "", false
	}
	if current, ok := c.index(a)["tool:"+name]; !ok || current.capabilityVersion != version {
		reason := "changed"
		if !ok {
			reason = "unavailable"
		}
		c.mcp.trace(name, version.registered).record("call", reason, "not_executed")
		if c.mcp.unresolved(name) {
			return errMCPUnknown.Error(), true
		}
		if c.loadsUsed >= maxLoadCalls || c.searchesUsed >= maxFindCalls {
			return "Tool unavailable. Use available capabilities or report the gap.", true
		}
		return "Tool unavailable or changed. Search again before use.", true
	}
	return "", false
}
