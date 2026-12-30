package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/yurika0211/luckyagent-runtime/logger"
	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/session"
	"github.com/yurika0211/luckyagent-runtime/tool"
)

const appendModeEnv = "LH_CAPABILITY_APPEND_SCHEMA"
const appendExecuteName = "capability_execute"
const appendCapabilityPrompt = "Batch exact typed IDs from authorized discovery in one tool_load. For unknown IDs use capability_find first. Never guess IDs. tool_load returns the complete typed schema in a tool result, not a new function. On the next model request, invoke capability_execute with the loaded exact ID and an arguments object conforming to that schema. Never call a dynamic tool name directly. A load grants no permission; execution still requires authorization. For skills or plugins use skill_load or plugin_load. Continue the original task after loading. Use approved credential tools only. Never substitute external CLIs for native delegation."

// Explicitly experimental: durable recovery and native forced-tool turns retain
// the established native schema path. The selection never changes mid-turn.
func appendModeEnabled(cfg LoopConfig, input string) bool {
	setting := strings.TrimSpace(os.Getenv(appendModeEnv))
	on, _ := strconv.ParseBool(setting)
	return (on || strings.EqualFold(setting, "on")) && cfg.Execution == nil && cfg.task == nil && (!cfg.Foreground || cfg.Ephemeral) && !cfg.RestrictTools && !parseDelegationIntent(input).requested && (cfg.turn == nil || len(cfg.turn.Provider.requiredTools) == 0)
}

func appendExecuteSchema() map[string]any {
	op := tool.Tool{Name: appendExecuteName, Description: "Invoke exactly one loaded capability by its typed ID. Provide arguments matching the full schema returned by tool_load. Loading does not authorize execution.", Parameters: map[string]tool.Param{
		"id":        {Type: "string", Required: true, Description: "Exact tool:<name> ID from tool_load"},
		"arguments": {Type: "object", Required: true, Description: "Object matching that tool's returned parameters schema", Schema: map[string]any{"additionalProperties": true}},
	}}
	return op.ToOpenAIFormat()
}

// Keep the provider-facing interface stable regardless of which tools, skills,
// plugins or generations are currently loaded. Exhaustion and visibility are
// still checked server-side, and per-turn policy can suppress interfaces.
func (c *capabilityTurn) appendRoute(a *Agent, base provider.CallOptions) provider.CallOptions {
	schemas := make([]map[string]any, 0, len(capabilityOperations)+1)
	for _, name := range append(append([]string{}, capabilityOperations...), appendExecuteName) {
		if !c.allows(name) {
			continue
		}
		if _, exists := a.tools.Get(name); exists {
			continue
		}
		var schema map[string]any
		if name == appendExecuteName {
			schema = appendExecuteSchema()
		} else {
			schema = capabilitySchema(name)
		}
		schemas = append(schemas, schema)
		c.offered[name] = capabilityVersion{}
	}
	// In append mode forced native tools are unsupported; native mode handles
	// those turns. Generic force/none is still handled by normal loop policy.
	base.Tools = schemas
	base.ToolChoice = normalizeToolChoiceForTools(base.ToolChoice, schemas)
	return base
}

func appendSchemaResult(entry capabilityEntry) map[string]any {
	return map[string]any{"id": entry.ID, "status": "ready on next model request", "dispatch": appendExecuteName, "schema": entry.schema()}
}

func appendSchemaDigest(schemas []map[string]any) string {
	b, err := json.Marshal(schemas)
	if err != nil {
		return ""
	}
	hash := sha256.Sum256(b)
	return hex.EncodeToString(hash[:])
}

type appendExecuteArgs struct {
	ID        string          `json:"id"`
	Arguments json.RawMessage `json:"arguments"`
}

func decodeAppendExecute(raw string) (appendExecuteArgs, error) {
	var args appendExecuteArgs
	d := json.NewDecoder(strings.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(&args); err != nil {
		return args, fmt.Errorf("invalid capability_execute envelope")
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return args, fmt.Errorf("invalid capability_execute envelope")
	}
	if !strings.HasPrefix(args.ID, "tool:") || len(args.ID) <= 5 || len(args.Arguments) == 0 || !bytes.HasPrefix(bytes.TrimSpace(args.Arguments), []byte("{")) {
		return args, fmt.Errorf("exact typed tool ID and arguments object required")
	}
	return args, nil
}

func validateAppendArgs(entry capabilityEntry, raw string) error {
	fn, ok := entry.schema()["function"].(map[string]any)
	if !ok {
		return fmt.Errorf("tool schema unavailable")
	}
	params, ok := fn["parameters"]
	if !ok {
		return fmt.Errorf("tool schema unavailable")
	}
	b, err := json.Marshal(params)
	if err != nil {
		return fmt.Errorf("tool schema unavailable")
	}
	var schema jsonschema.Schema
	if err := json.Unmarshal(b, &schema); err != nil {
		return fmt.Errorf("tool schema unavailable")
	}
	// Resolve without a loader: never follow external refs / untrusted URLs.
	resolved, err := schema.Resolve(nil)
	if err != nil {
		return fmt.Errorf("tool schema unsupported")
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(raw), &obj); err != nil || obj == nil {
		return fmt.Errorf("arguments object required")
	}
	if err := resolved.Validate(obj); err != nil {
		return fmt.Errorf("arguments do not match the loaded schema")
	}
	return nil
}

// A load result can be executed only after a subsequent provider dispatch has
// published the snapshot. This prevents same-response parallel find/load/execute.
func (c *capabilityTurn) appendTarget(a *Agent, id, sessionID string) (capabilityEntry, bool) {
	c.mu.Lock()
	version, ready := c.appendReady[id]
	_, sent := c.sent[appendExecuteName]
	c.mu.Unlock()
	if !c.appended || sessionID != c.session || !sent || !ready {
		return capabilityEntry{}, false
	}
	current, ok := c.index(a)[id]
	if !ok || current.Kind != "tool" || current.registered == nil || current.capabilityVersion != version {
		return capabilityEntry{}, false
	}
	return current, true
}

// Translate at the model guard boundary, not inside the driver or tool registry.
// The canonical target passes the same hook, action/role guard, gateway, approval,
// parallel classification, image handling and metrics as a native call. The
// original provider call ID remains unchanged and its name is restored in the
// provider-facing result only.
func (a *Agent) prepareAppendOrNativeCall(guard *toolExecutionGuard, call provider.ToolCall, source string, sess *session.Session, singleCall bool) (provider.ToolCall, *toolBlock) {
	if call.Name != appendExecuteName || guard == nil || guard.capabilities == nil || !guard.capabilities.appended {
		return a.prepareModelToolCall(guard, call, source, sess)
	}
	fail := func(msg string) (provider.ToolCall, *toolBlock) { return call, blockTool("Error: " + msg) }
	c := guard.capabilities
	if denial := c.checkModelCall(a, appendExecuteName); denial != nil {
		return call, denial
	}
	args, err := decodeAppendExecute(call.Arguments)
	if err != nil {
		return fail(err.Error())
	}
	sessionID := ""
	if sess != nil {
		sessionID = sess.ID
	}
	c.mu.Lock()
	previous, repeated := c.appendReceipts[call.ID]
	c.mu.Unlock()
	if repeated && previous.name == appendExecuteName {
		return fail("schema preparation already recorded; submit a fresh tool call")
	}
	target, ok := c.appendTarget(a, args.ID, sessionID)
	if !ok {
		stage := c.appendMissStage(args.ID, sessionID, singleCall)
		var receipt *toolBlock
		if singleCall && sessionID == c.session && call.ID != "" {
			receipt = a.prepareMissingAppendSchema(guard, call.ID, args.ID, source, sess)
		}
		logger.Info("append capability not ready", "stage", stage, "schema_prepared", receipt != nil && receipt.schemaQueued)
		if receipt != nil {
			return call, receipt
		}
		return fail("capability unavailable or changed; load its schema again")
	}
	translated := provider.ToolCall{ID: call.ID, Name: target.registered.Name, Arguments: string(args.Arguments)}
	if err := validateAppendArgs(target, translated.Arguments); err != nil {
		return fail(err.Error())
	}
	// Native guard checks are preserved; only the dynamic provider-name test
	// is replaced by the explicit per-turn load snapshot check above.
	checkedGuard := *guard
	checkedGuard.capabilities = nil
	prepared, denial := a.prepareModelToolCall(&checkedGuard, translated, source, sess)
	if denial != nil {
		return call, denial
	}
	current, ok := c.appendTarget(a, args.ID, sessionID)
	if !ok || current.capabilityVersion != target.capabilityVersion {
		return fail("capability unavailable or changed")
	}
	if prepared.Arguments != translated.Arguments {
		if err := validateAppendArgs(current, prepared.Arguments); err != nil {
			return fail(err.Error())
		}
	}
	return prepared, nil
}

type appendGuardKey struct{}
type appendLoadKey struct{}

func appendLoadID(ctx context.Context) string {
	id, _ := ctx.Value(appendLoadKey{}).(string)
	return id
}

// Trust only receipts made in this turn. ID alone is not proof: projection,
// request fitting or replay can replace a result while retaining its call ID.
type appendReceipt struct {
	name     string
	body     [sha256.Size]byte
	versions map[string]capabilityVersion
}

const maxAppendBatchBytes = 32 << 10

// Called under c.mu. Publish the batch atomically, after checking the byte
// budget. A repeated load while the schema is in context costs only a status.
func (c *capabilityTurn) appendBatch(idx capabilityIndex, ids []string, callID, name string) ([]any, error) {
	if callID == "" {
		return nil, fmt.Errorf("tool_load requires a call ID")
	}
	results := make([]any, 0, len(ids))
	receipt := appendReceipt{name: name, versions: make(map[string]capabilityVersion)}
	for _, id := range ids {
		entry := idx[id]
		if old, seen := c.loaded[id]; seen && old == entry.capabilityVersion {
			results = append(results, map[string]string{"id": id, "status": "already loaded"})
			continue
		}
		item := appendSchemaResult(entry)
		if name == appendExecuteName {
			item["executed"] = false
			item["next"] = "Submit a fresh capability_execute call using this schema."
		}
		results = append(results, item)
		receipt.versions[id] = entry.capabilityVersion
	}
	if len(receipt.versions) == 0 {
		return results, nil
	}
	b, err := json.Marshal(results)
	if err != nil {
		return nil, fmt.Errorf("tool schema cannot be encoded")
	}
	if len(b) > maxAppendBatchBytes {
		return nil, fmt.Errorf("schema batch too large; load fewer IDs")
	}
	receipt.body = sha256.Sum256(b)
	if c.appendReceipts == nil {
		c.appendReceipts = make(map[string]appendReceipt)
	}
	c.appendReceipts[callID] = receipt
	for id, v := range receipt.versions {
		c.seen[id], c.loaded[id] = v, v
	}
	return results, nil
}

// Only the fitted request can promote a receipt. A dropped or shortened
// schema is no longer executable and may be loaded again.
func (c *capabilityTurn) publishAppendReady(messages []provider.Message) {
	c.appendReady = make(map[string]capabilityVersion)
	if _, sent := c.sent[appendExecuteName]; sent {
		for _, msg := range messages {
			if !appendReceiptMessage(msg) {
				continue
			}
			r, ok := c.appendReceipts[msg.ToolCallID]
			if !ok || r.name != msg.Name || sha256.Sum256([]byte(msg.Content)) != r.body {
				continue
			}
			for id, v := range r.versions {
				if current, ok := c.loaded[id]; ok && current == v {
					c.appendReady[id] = v
				}
			}
		}
	}
	for id := range c.loaded {
		if _, kept := c.appendReady[id]; !kept && strings.HasPrefix(id, "tool:") {
			delete(c.loaded, id)
		}
	}
}

func isAppendResult(body string) bool {
	if len(body) > maxAppendBatchBytes || !strings.Contains(body, appendExecuteName) {
		return false
	}
	var items []struct {
		ID, Dispatch string
		Schema       json.RawMessage
	}
	if json.Unmarshal([]byte(body), &items) != nil {
		return false
	}
	for _, item := range items {
		if item.Dispatch == appendExecuteName && strings.HasPrefix(item.ID, "tool:") && len(item.Schema) > 0 && item.Schema[0] == '{' {
			return true
		}
	}
	return false
}

// Approval may wait long enough for a provider/plugin to be replaced. Recheck
// the selected generation at both gateway boundaries, including HITL retries.
func (a *Agent) validateAppendExecution(ctx context.Context, name, sessionID string) error {
	c, _ := ctx.Value(appendGuardKey{}).(*capabilityTurn)
	if c == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	current, ok := c.appendTarget(a, "tool:"+tool.ToOpenAIName(name), sessionID)
	if !ok || current.registered == nil || current.registered.Name != name {
		return fmt.Errorf("capability unavailable or changed; load its schema again")
	}
	return nil
}

// Read-only view for UI events, repeated-call limits, and GUI loop guards.
// Never send this view to the provider or dispatch it without authorization.
func (c *capabilityTurn) effectiveCalls(calls []provider.ToolCall) []provider.ToolCall {
	if c == nil || !c.appended {
		return calls
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	out := append([]provider.ToolCall(nil), calls...)
	for i, call := range out {
		if call.Name != appendExecuteName {
			continue
		}
		args, err := decodeAppendExecute(call.Arguments)
		if err != nil {
			continue
		}
		if v, ok := c.appendReady[args.ID]; ok && v.registered != nil {
			out[i].Name = v.registered.Name
			out[i].Arguments = string(args.Arguments)
		}
	}
	return out
}

const appendOmitted = "[Previous tool schemas omitted. Use tool_load again if needed.]"

// Do not resend schemas from a withdrawn generation. A mixed batch is
// invalidated as a unit so that the remaining text never forms a partial schema.
func (c *capabilityTurn) filterAppendHistory(a *Agent, messages []provider.Message) []provider.Message {
	var idx capabilityIndex
	var out []provider.Message
	for i, msg := range messages {
		if !appendReceiptMessage(msg) {
			continue
		}
		c.mu.Lock()
		r, found := c.appendReceipts[msg.ToolCallID]
		c.mu.Unlock()
		if !found && !isAppendResult(msg.Content) {
			continue
		}
		valid := found && r.name == msg.Name && sha256.Sum256([]byte(msg.Content)) == r.body
		if valid {
			if idx == nil {
				idx = c.index(a)
			}
			for id, v := range r.versions {
				if current, ok := idx[id]; !ok || v != current.capabilityVersion {
					valid = false
					break
				}
			}
		}
		if !valid {
			if out == nil {
				out = append([]provider.Message(nil), messages...)
			}
			out[i].Content = appendOmitted
		}
	}
	if out != nil {
		return out
	}
	return messages
}

func appendReceiptMessage(msg provider.Message) bool {
	return msg.Role == "tool" && (msg.Name == "tool_load" || msg.Name == appendExecuteName && msg.Status == ToolStatusSchemaQueued)
}

// Called only for a missing typed ID in a single-call response. Never pass the
// original arguments to a hook or handler, and never promote readiness here.
func (a *Agent) prepareMissingAppendSchema(guard *toolExecutionGuard, callID, id, source string, sess *session.Session) *toolBlock {
	c := guard.capabilities
	name := strings.TrimPrefix(id, "tool:")
	c.mu.Lock()
	version, offered := c.recoverySent[name]
	c.mu.Unlock()
	if !offered {
		return nil
	}
	for _, op := range []string{"capability_find", "tool_load"} {
		if !c.allows(op) {
			return nil
		}
		// Honor the same model guards and pre-hooks as an explicit lookup/load.
		fields := map[string]any{"ids": []string{id}}
		if op == "capability_find" {
			fields = map[string]any{"type": "tool", "query": name}
		}
		raw, _ := json.Marshal(fields)
		call := provider.ToolCall{ID: callID, Name: op, Arguments: string(raw)}
		prepared, denial := a.prepareModelToolCall(guard, call, source, sess)
		if denial != nil || prepared.Arguments != call.Arguments {
			return nil
		}
	}
	idx := c.index(a)
	e, ok := idx[id]
	if !ok || e.capabilityVersion != version || e.registered == nil || e.registered.HiddenFromModel || e.ephemeral != nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, old := c.appendReceipts[callID]; old {
		return nil
	}
	if old, seen := c.seen[id]; seen && old != version {
		return nil
	}
	if _, loaded := c.loaded[id]; loaded {
		return nil
	}
	if _, tried := c.recovered[name]; tried || len(c.recovered) >= maxAutomaticToolRecoveries || c.loadsUsed >= maxLoadCalls || c.searchesUsed >= maxFindCalls || c.mcp.inFlight(name) || c.mcp.unresolved(name) {
		return nil
	}
	if c.recovered == nil {
		c.recovered = map[string]struct{}{}
	}
	c.recovered[name] = struct{}{}
	c.loadsUsed++
	items, err := c.appendBatch(idx, []string{id}, callID, appendExecuteName)
	if err != nil {
		return blockTool("Error: " + err.Error())
	}
	body, _ := json.Marshal(items) // appendBatch has already validated and hashed this exact result.
	return &toolBlock{reason: string(body), schemaQueued: true}
}

// Only report facts from this turn. A missing ID may be hidden or unknown.
func (c *capabilityTurn) appendMissStage(id, sessionID string, single bool) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if sessionID != c.session {
		return "session_mismatch"
	}
	if _, ok := c.appendReady[id]; ok {
		return "ready_generation_unavailable"
	}
	if !single {
		return "unready_in_batch"
	}
	for _, r := range c.appendReceipts {
		if _, ok := r.versions[id]; ok {
			return "receipt_not_in_request"
		}
	}
	return "no_current_receipt"
}
