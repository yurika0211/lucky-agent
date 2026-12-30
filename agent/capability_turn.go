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
const capabilityPrompt = "Available capabilities include tools, skills and installed plugins. Use exposed tools directly. Batch exact IDs from authorized discovery in one matching load. Use capability_find for unknown IDs. Never guess IDs. Only call tools present in this request. A load never grants permission. For privileged terminal work or missing credential references, discover the approved credential lookup and terminal factory. Never guess references or inspect credential storage. Continue the original task after loading. Do not replace native delegation with external CLIs."

// Automatic recovery is schema-only, bounded, and shares the explicit load
// budget. Four unsolicited names cannot expand an entire capability catalog.
const maxAutomaticToolRecoveries = 4

const schemaQueuedResult = `Error: {"code":"tool_schema_queued","executed":false,"schema":"next_request","message":"The tool schema has been queued for the next model request. When it is present, generate a fresh tool call using that schema. The original arguments were not executed."}`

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
	appended               bool
	appendReady            map[string]capabilityVersion
	appendReceipts         map[string]appendReceipt
	cacheProbe             *capabilityCacheProbe
	mcp                    *mcpRecovery
	mu                     sync.Mutex
	session                string
	restricted             bool
	disabled, allowed      map[string]struct{}
	countLimit, tokenLimit int
	preferred              map[string]struct{}
	warm                   map[string]capabilityVersion
	continuation           bool
	required               []string
	loaded, seen           map[string]capabilityVersion
	pending                []string
	offered                map[string]capabilityVersion
	sent                   map[string]capabilityVersion
	// Recovery is based on a snapshot of exact authorized wire names taken
	// before dispatch, not on a live lookup of names guessed by the model.
	recoveryCatalog, recoverySent, schemaSeen map[string]capabilityVersion
	recovered                                 map[string]struct{}
	sentOrder                                 []string
	searches                                  map[string]bool
	searchesUsed, loadsUsed                   int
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
	c.suggestBuiltins(input, idx)
	return c.route(a, opts, idx)
}

// Rebuild from current visibility before each request. A registry replacement
// invalidates loads even when the replacement reuses an identical wire name.
func (c *capabilityTurn) route(a *Agent, base provider.CallOptions, idx capabilityIndex) provider.CallOptions {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.offered = map[string]capabilityVersion{}
	c.recoveryCatalog = map[string]capabilityVersion{}
	for _, e := range idx {
		// Temporary credential wrappers are intentionally excluded from
		// unsolicited recovery; use their explicit session-scoped loader.
		if e.Kind == "tool" && e.registered != nil && !e.registered.HiddenFromModel && e.ephemeral == nil {
			c.recoveryCatalog[e.name] = e.capabilityVersion
		}
	}
	if c.appended {
		return c.appendRoute(a, base)
	}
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
	for name, v := range c.warm {
		if e, ok := idx["tool:"+name]; ok && e.capabilityVersion == v {
			optional = append(optional, name)
		} else {
			delete(c.warm, name)
		}
	}
	slices.Sort(optional)
	for _, name := range optional {
		add(name)
	}
	// Loading or recovering a schema should append the new definition, not reorder the
	// previous request's unchanged schemas. Budget trimming can still remove
	// optional entries; this only preserves relative order of the survivors.
	if len(c.sentOrder) > 0 {
		byName := make(map[string]map[string]any, len(schemas))
		for _, schema := range schemas {
			byName[functionToolNameFromSchema(schema)] = schema
		}
		ordered := make([]map[string]any, 0, len(schemas))
		for _, name := range c.sentOrder {
			if schema, ok := byName[name]; ok {
				ordered = append(ordered, schema)
				delete(byName, name)
			}
		}
		for _, schema := range schemas {
			if _, ok := byName[functionToolNameFromSchema(schema)]; ok {
				ordered = append(ordered, schema)
			}
		}
		schemas = ordered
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
	c.sentOrder = c.sentOrder[:0]
	if c.schemaSeen == nil {
		c.schemaSeen = map[string]capabilityVersion{}
	}
	for _, schema := range opts.Tools {
		name := functionToolNameFromSchema(schema)
		v := c.offered[name]
		c.sent[name] = v
		c.sentOrder = append(c.sentOrder, name)
		if v.registered != nil {
			c.schemaSeen[name] = v
		}
	}
	// Only an actual provider dispatch with the discovery interface can
	// authorize a repair. Synthesis/empty requests cannot recover tools.
	c.recoverySent = nil
	if _, find := c.sent["capability_find"]; find {
		if _, load := c.sent["tool_load"]; load {
			c.recoverySent = c.recoveryCatalog
		}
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

// queueSchemaRecovery runs with c.mu held. All visibility and generation
// decisions reuse the same index as explicit discovery/loading. It cannot
// dispatch or authorize the original operation.
func (c *capabilityTurn) queueSchemaRecovery(a *Agent, name string) bool {
	if c.appended || a == nil || a.tools == nil || isCapabilityOperation(name) || c.mcp.inFlight(name) {
		return false
	}
	for _, op := range []string{"capability_find", "tool_load"} {
		if _, exists := a.tools.Get(op); exists || !c.allows(op) {
			return false // the host interface was replaced or withdrawn
		}
	}
	id := "tool:" + name
	snapshot, ok := c.recoverySent[name]
	if !ok {
		return false
	}
	current, ok := c.index(a)[id]
	if !ok || current.capabilityVersion != snapshot || current.registered == nil || current.registered.HiddenFromModel || current.ephemeral != nil {
		return false
	}
	// A previously discovered/sent generation must not be rebound to a
	// replacement by an unsolicited call. Explicit rediscovery is required.
	if old, seen := c.seen[id]; seen && old != snapshot {
		return false
	}
	if old, seen := c.schemaSeen[name]; seen && old != snapshot {
		return false
	}
	if old, loaded := c.loaded[id]; loaded && old != snapshot {
		return false
	}
	if slices.Contains(c.pending, name) {
		return c.loaded[id] == snapshot // explicit or automatic load already queued
	}
	if _, recovered := c.recovered[name]; recovered || len(c.recovered) >= maxAutomaticToolRecoveries || c.loadsUsed >= maxLoadCalls || c.searchesUsed >= maxFindCalls {
		return false
	}
	if c.recovered == nil {
		c.recovered = map[string]struct{}{}
	}
	c.recovered[name] = struct{}{}
	c.loadsUsed++
	c.loaded[id] = snapshot
	c.seen[id] = snapshot
	c.pending = append(c.pending, name)
	c.mcp.trace(name, snapshot.registered).record("load", "schema_recovery", "not_executed")
	return true
}

// rawModelName is supplied only at the first model-call boundary, before
// hooks, never during approval/dispatch revalidation. Aliases and fuzzy or
// typed IDs remain on the explicit discovery path.
func (c *capabilityTurn) checkCall(a *Agent, name string, rawModelName ...string) (string, bool) {
	return c.checkModelCall(a, name, rawModelName...).message()
}

// Only the guard can create a queued receipt. Neither hook output nor tool
// text/metadata is trusted to describe a tool that did not execute.
func (c *capabilityTurn) checkModelCall(a *Agent, name string, rawModelName ...string) *toolBlock {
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
			return blockTool(errMCPUnknown.Error())
		}
		if len(rawModelName) == 1 && rawModelName[0] == name && c.queueSchemaRecovery(a, name) {
			return &toolBlock{reason: schemaQueuedResult, schemaQueued: true}
		}
		if c.loadsUsed >= maxLoadCalls || c.searchesUsed >= maxFindCalls {
			return blockTool("Discovery limit reached. Use available capabilities or report the gap.")
		}
		return blockTool("Error: Tool not loaded in this request. Use capability_find and the appropriate loader first.")
	}
	if c.isOperation(name) {
		if _, exists := a.tools.Get(name); exists {
			return blockTool("Capability interface changed. Retry in a new turn.")
		}
		return nil
	}
	if current, ok := c.index(a)["tool:"+name]; !ok || current.capabilityVersion != version {
		reason := "changed"
		if !ok {
			reason = "unavailable"
		}
		c.mcp.trace(name, version.registered).record("call", reason, "not_executed")
		if c.mcp.unresolved(name) {
			return blockTool(errMCPUnknown.Error())
		}
		if c.loadsUsed >= maxLoadCalls || c.searchesUsed >= maxFindCalls {
			return blockTool("Tool unavailable. Use available capabilities or report the gap.")
		}
		return blockTool("Tool unavailable or changed. Search again before use.")
	}
	return nil
}
