package agent

import (
	"strings"

	"github.com/yurika0211/luckyagent-runtime/contextx"
	"github.com/yurika0211/luckyagent-runtime/logger"
	"github.com/yurika0211/luckyagent-runtime/provider"
)

// Only the sync and streaming dispatch paths publish the selected set.
// Read-only compaction estimates must not consume pending loads or emit sends.
func (a *Agent) prepareDispatch(messages []provider.Message, opts provider.CallOptions, s providerSnapshot) ([]provider.Message, provider.CallOptions, error) {
	candidates := len(opts.Tools)
	if c := s.capabilities; c != nil && c.appended {
		messages = c.filterAppendHistory(a, messages)
	}
	messages, opts, err := a.prepareModelRequest(messages, opts, s)
	if err != nil {
		return nil, opts, err
	}
	pins := s.requiredTools
	if c := s.capabilities; c != nil {
		pins = c.pins()
		c.recordSent(opts, messages...)
	} else if _, ok := s.provider.(provider.FunctionCallingProvider); ok {
		s.mcp.recordLegacy(opts)
	}
	registered := 0
	if a != nil && a.tools != nil {
		registered = a.tools.Count()
	}
	if len(opts.Tools) > 0 || s.capabilities != nil {
		required := makeToolNameSet(pins)
		labels := make([]string, 0, len(opts.Tools))
		for _, schema := range opts.Tools {
			name := functionToolNameFromSchema(schema)
			reason := "eligible"
			switch {
			case name == forcedToolChoiceName(opts.ToolChoice):
				reason = "forced"
			case s.capabilities != nil && s.capabilities.isOperation(name):
				reason = "discovery"
			case toolNameInSet(required, name):
				reason = "pinned"
			case s.capabilities != nil:
				reason = "relevant"
			}
			labels = append(labels, toolLogLabel(name)+"="+reason)
		}
		est := a.contextEst
		if s.budget != nil {
			est = s.budget.est
		}
		if est == nil {
			est = contextx.NewTokenEstimator(128000)
		}
		if c := s.capabilities; c != nil && c.cacheProbe != nil {
			c.cacheProbe.request(c.appended, opts.Tools, messages)
		}
		logger.Info("provider request tool selection", "registered", registered, "candidates", candidates, "sent", len(labels), "trimmed", candidates-len(labels), "schema_tokens", estimateToolSchemas(est, opts.Tools), "request_tokens", estimateProviderRequest(est, messages, opts.Tools), "tool_choices", strings.Join(labels, ","))
	}
	return messages, opts, nil
}
