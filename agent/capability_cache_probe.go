package agent

import (
	"github.com/yurika0211/luckyagent-runtime/logger"
	"github.com/yurika0211/luckyagent-runtime/provider"
	"sync/atomic"
)

// Opt-in request diagnostics, shared by the native and append arms. Hash only
// the ordered agent-side schemas, never input, call arguments or results.
// A provider may canonicalize these again; the wire tests inspect that stage.
var capabilityRequestSequence atomic.Uint64

type capabilityCacheProbe struct {
	id atomic.Uint64
}

func (p *capabilityCacheProbe) request(appended bool, tools []map[string]any, messages []provider.Message) {
	id := capabilityRequestSequence.Add(1)
	p.id.Store(id)
	afterLoad := false
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == "assistant" {
			for _, call := range messages[i].ToolCalls {
				switch call.Name {
				case "tool_load", "skill_load", "plugin_load":
					afterLoad = true
				}
			}
			break
		}
		if messages[i].Role == "user" {
			break
		}
	}
	logger.Info("capability request prefix", "request_seq", id, "append_schema", appended, "ordered_schema_sha256", appendSchemaDigest(tools), "schema_count", len(tools), "message_count", len(messages), "after_loader_call", afterLoad)
}

func (c *capabilityTurn) recordCacheUsage(u *provider.UsageDetails) {
	if c == nil || c.cacheProbe == nil || u == nil {
		return
	}
	fields := []any{"request_seq", c.cacheProbe.id.Load()}
	input := u.InputTokens
	if input == 0 {
		input = u.PromptTokens
	}
	fields = append(fields, "input_tokens", input)
	// The runtime currently normalizes absent and zero cached counts to 0.
	// Do not infer a billed miss when the provider omitted the breakdown.
	if u.CachedPromptTokens > 0 && u.CachedPromptTokens <= input {
		fields = append(fields, "cached_tokens", u.CachedPromptTokens, "uncached_tokens", input-u.CachedPromptTokens)
	} else {
		fields = append(fields, "cache_breakdown", "zero_or_unavailable")
	}
	logger.Info("capability request usage", fields...)
}
