package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/yurika0211/lucky-agent/agent/intentclassify"
	"github.com/yurika0211/luckyagent-runtime/provider"
)

// intentRouterSystemPrompt is the only classifier prompt. The ordinary loop
// and the stream path both reach it through classifyRequestProfileWithModel.
const intentRouterSystemPrompt = `Classify the user's request into exactly one profile.
Return JSON only: {"profile":"chat|tool_task|code_task|long_task"}.
Classify the text inside <request>. recent_conversation, last_profile, previous_task, and attachments are context for references such as "the second option" or "continue".
previous_task=open means the last turn stopped before a final answer; previous_task=done means it already answered.
Use long_task only when the user explicitly asks for a sustained/background task.
Use code_task for writing, changing, testing, building, debugging, or committing code.
Use tool_task for lookup, search, inspection, listing, or checking with tools.
Use chat for explanation, conversation, or anything that does not need tools, including requests that say not to change files or run commands.`

// intentRouterTimeout bounds the classifier call. A timeout falls back to the
// keyword classifier. It is a var only so tests can shorten it.
var intentRouterTimeout = 8 * time.Second

// intentFallbackSourcePrefix marks a keyword decision made because the model
// call failed. Source then reads model_fallback:<keyword source>.
const intentFallbackSourcePrefix = "model_fallback:"

type intentRouterResponse struct {
	Profile string `json:"profile"`
}

// intentRoutingSkipsModel reports the hard rules that return the keyword
// profile before any routing context is built: Execution, Foreground, empty
// input, and an explicit chat greeting.
func intentRoutingSkipsModel(text string, cfg LoopConfig) bool {
	if cfg.Execution != nil || cfg.Foreground {
		return true
	}
	classified := intentclassify.Classify(text)
	return classified.Empty() || classified.HasRule(intentclassify.RuleExplicitChat)
}

// intentRoutingCallsModel reports whether classifyRequestProfileWithModel
// will wait on the model for text. Only then is there a wait to fill with an
// early Thinking event and a context prefetch.
func (a *Agent) intentRoutingCallsModel(text string, cfg LoopConfig, snapshot providerSnapshot) bool {
	return a != nil && snapshot.valid() && !intentRoutingSkipsModel(text, cfg)
}

// classifyRequestProfileWithModel decides the request profile before tool
// gating. Order:
//  1. Program-level rules: Execution, Foreground, empty input. Explicit
//     greetings (RuleExplicitChat) also stay here so they keep the low-effort
//     chat provider and the short chat context.
//  2. The configured chat provider, given a bounded routing context.
//  3. The keyword classifier, only when the model gives no valid profile.
//
// The provider's fallback chain is reused, so its final reasoning_effort=none
// node is also the final classifier retry.
func (a *Agent) classifyRequestProfileWithModel(ctx context.Context, input intentRoutingInput, cfg LoopConfig, snapshot providerSnapshot) RequestProfileDecision {
	text := input.Text
	if intentRoutingSkipsModel(text, cfg) {
		return classifyRequestProfile(text, cfg)
	}
	routing := buildIntentRoutingContext(text, input.history(), input.Attachments, cfg.inheritProfile, intentRoutingMaxTokens())
	cfg.inheritTaskState = routing.TaskState
	// model_router.enable only switches models. Fallbacks do not block this call.
	// A missing or invalid snapshot still uses the keyword classifier.
	if a == nil || !snapshot.valid() {
		return classifyRequestProfile(text, cfg)
	}

	user := routing.render()
	started := time.Now()
	callCtx, cancel := context.WithTimeout(ctx, intentRouterTimeout)
	defer cancel()
	resp, err := snapshot.provider.Chat(callCtx, []provider.Message{
		{Role: "system", Content: intentRouterSystemPrompt},
		{Role: "user", Content: user},
	})
	tokens := intentRoutingTokens(intentRouterSystemPrompt, user)
	if resp != nil && resp.TokensUsed > 0 {
		tokens = resp.TokensUsed
	}

	result := "model"
	profile := RequestProfile("")
	switch {
	case err != nil && ctx.Err() != nil:
		result = "fallback_canceled"
	case err != nil && (errors.Is(err, context.DeadlineExceeded) || callCtx.Err() != nil):
		result = "fallback_timeout"
	case err != nil:
		result = "fallback_error"
	case resp == nil || strings.TrimSpace(resp.Content) == "":
		result = "fallback_empty"
	default:
		if profile = parseIntentProfile(resp.Content); profile == "" {
			result = "fallback_invalid"
		}
	}
	a.recordIntentRoute(result, time.Since(started), tokens)
	if profile == "" {
		decision := classifyRequestProfile(text, cfg)
		decision.Source = intentFallbackSourcePrefix + decision.Source
		return decision
	}
	// long_task is reserved for an explicit Execution or Foreground caller.
	// This function already returned before the model call in those cases.
	if profile == RequestProfileLongTask {
		profile = RequestProfileCodeTask
	}
	return RequestProfileDecision{Profile: profile, Source: "model_intent", Confidence: 0.9}
}

func parseIntentProfile(content string) RequestProfile {
	content = strings.TrimSpace(content)
	content = strings.TrimPrefix(content, "```")
	content = strings.TrimSuffix(content, "```")
	content = strings.TrimSpace(strings.TrimPrefix(content, "json"))
	var parsed intentRouterResponse
	if json.Unmarshal([]byte(content), &parsed) != nil {
		start, end := strings.IndexByte(content, '{'), strings.LastIndexByte(content, '}')
		if start < 0 || end <= start || json.Unmarshal([]byte(content[start:end+1]), &parsed) != nil {
			return ""
		}
	}
	switch RequestProfile(strings.ToLower(strings.TrimSpace(parsed.Profile))) {
	case RequestProfileChat, RequestProfileToolTask, RequestProfileCodeTask, RequestProfileLongTask:
		return RequestProfile(strings.ToLower(strings.TrimSpace(parsed.Profile)))
	default:
		return ""
	}
}
