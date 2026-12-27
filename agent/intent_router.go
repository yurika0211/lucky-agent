package agent

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/yurika0211/lucky-agent/agent/intentclassify"
	"github.com/yurika0211/luckyagent-runtime/provider"
)

// intentRouterSystemPrompt is the only classifier prompt. The ordinary loop
// and the stream path both reach it through classifyRequestProfileWithModel.
const intentRouterSystemPrompt = `Classify the user's request into exactly one profile.
Return JSON only: {"profile":"chat|tool_task|code_task|long_task","confidence":0.0-1.0}.
confidence is how sure you are of this one classification, not a calibrated probability. Use a low value when two profiles both fit.
Classify the text inside <request>. recent_conversation, last_profile, previous_task, and attachments are context for references such as "the second option" or "continue".
previous_task=open means the last turn stopped before a final answer; previous_task=done means it already answered.
Use long_task only when the user explicitly asks for a sustained/background task.
Use code_task for writing, changing, testing, building, debugging, or committing code.
Use tool_task for lookup, search, inspection, listing, reading, or reviewing code, even when the request also says not to modify anything.
Use chat for explanation, conversation, or anything that does not need tools, including requests that only ask to explain and say not to change files or run commands.`

// defaultIntentRouterTimeout bounds the classifier call. A timeout falls back
// to the keyword classifier.
const defaultIntentRouterTimeout = 8 * time.Second

// intentRouterTimeoutEnv overrides the bound in milliseconds. The classifier
// sits before the first token of every turn, so a provider whose p95 already
// touches the default needs a shorter bound, and a slow one needs a longer
// bound rather than a silent fallback on every ambiguous request (#550).
const intentRouterTimeoutEnv = "LUCKYAGENT_INTENT_TIMEOUT_MS"

// intentRouterTimeout is the per-call bound. Read once from the environment at
// startup; tests replace it directly.
var intentRouterTimeout = intentRouterTimeoutFromEnv()

func intentRouterTimeoutFromEnv() time.Duration {
	if raw := strings.TrimSpace(os.Getenv(intentRouterTimeoutEnv)); raw != "" {
		if ms, err := strconv.Atoi(raw); err == nil && ms > 0 {
			return time.Duration(ms) * time.Millisecond
		}
	}
	return defaultIntentRouterTimeout
}

// intentFallbackSourcePrefix marks a keyword decision made because the model
// call failed. Source then reads model_fallback:<keyword source>.
const intentFallbackSourcePrefix = "model_fallback:"

// intentFallbackResultPrefix names the metric results that describe a keyword
// fallback: fallback_timeout, fallback_error, fallback_invalid and friends.
const intentFallbackResultPrefix = "fallback_"

// intentModelSource marks a decision the model made and rated.
const intentModelSource = "model_intent"

// intentModelNoConfidenceSource marks a decision the model made but did not
// rate. Confidence is then zero, which means unknown, never certain.
const intentModelNoConfidenceSource = "model_intent_no_confidence"

type intentRouterResponse struct {
	Profile    string          `json:"profile"`
	Confidence json.RawMessage `json:"confidence"`
}

// intentRouteResult is one parsed classifier reply. Reason is empty only when
// the reply is usable, so the caller can record why it fell back.
// Confidence is nil when the model returned no value.
type intentRouteResult struct {
	Profile    RequestProfile
	Confidence *float64
	Reason     string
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
// The provider's fallback chain is reused, so its final fallback node, with
// whatever reasoning_effort it is configured with, is also the final
// classifier retry.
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

	if ctx.Err() != nil {
		a.recordIntentRoute("fallback_canceled", 0, 0)
		return intentFallbackDecision(text, cfg)
	}

	// A repeated routing context is a repeated question: the answer cannot have
	// changed within the TTL, and the classifier sits before the first token.
	// The lookup happens before any provider work, which costs ~250us by itself.
	user := routing.render()
	cacheable := a.cfg != nil && a.registry != nil
	cacheKey := ""
	if cacheable {
		cacheKey = intentCacheKey(snapshot, classifierEffort, user)
		if entry, ok := a.intentCache().get(cacheKey, time.Now()); ok && snapshot.matchesConfiguredProvider(a.cfg.Get().LlmProvider.Name) {
			a.recordIntentRoute("cache_hit", 0, 0)
			return RequestProfileDecision{Profile: entry.profile, Source: intentCacheSource, Confidence: entry.confidence}
		}
	}

	// Classify at the cheapest reasoning effort. The turn keeps the configured
	// effort until its profile is known; the classifier must not pay it first.
	classifier := a.providerSnapshotForClassifier(snapshot)
	// Remember only decisions from the configured provider. An injected
	// provider belongs to the caller and may answer differently every call.
	cacheable = intentCacheable(snapshot, classifier)

	started := time.Now()
	callCtx, cancel := context.WithTimeout(ctx, intentRouterTimeout)
	defer cancel()
	resp, err := classifier.provider.Chat(callCtx, []provider.Message{
		{Role: "system", Content: intentRouterSystemPrompt},
		{Role: "user", Content: user},
	})
	tokens := intentRoutingTokens(intentRouterSystemPrompt, user)
	if resp != nil && resp.TokensUsed > 0 {
		tokens = resp.TokensUsed
	}

	result := "model"
	var parsed intentRouteResult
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
		parsed = parseIntentRoute(resp.Content)
		switch parsed.Reason {
		case "":
			if parsed.Confidence == nil {
				result = "model_no_confidence"
			}
		case "invalid_confidence":
			result = "fallback_confidence"
		default:
			result = "fallback_invalid"
		}
	}
	a.recordIntentRoute(result, time.Since(started), tokens)
	profile := parsed.Profile
	if profile == "" {
		return intentFallbackDecision(text, cfg)
	}
	// long_task is reserved for an explicit Execution or Foreground caller.
	// This function already returned before the model call in those cases.
	if profile == RequestProfileLongTask {
		profile = RequestProfileCodeTask
	}
	// The confidence is the model's own rating of this classification. It is
	// a heuristic hint, not a calibrated probability, and no budget or tool
	// decision may read it. When the model does not rate itself, Confidence
	// stays zero instead of borrowing a constant.
	if parsed.Confidence == nil {
		decision := RequestProfileDecision{Profile: profile, Source: intentModelNoConfidenceSource, Confidence: 0}
		a.rememberIntent(cacheable, cacheKey, decision)
		return decision
	}
	decision := RequestProfileDecision{Profile: profile, Source: intentModelSource, Confidence: float32(*parsed.Confidence)}
	a.rememberIntent(cacheable, cacheKey, decision)
	return decision
}

func intentFallbackDecision(text string, cfg LoopConfig) RequestProfileDecision {
	decision := classifyRequestProfile(text, cfg)
	decision.Source = intentFallbackSourcePrefix + decision.Source
	return decision
}

// rememberIntent stores a fresh model decision for later identical contexts.
// A short TTL keeps the cache from outliving the conversation it describes.
func (a *Agent) rememberIntent(cacheable bool, key string, decision RequestProfileDecision) {
	if !cacheable || key == "" || decision.Profile == "" {
		return
	}
	a.intentCache().put(key, intentCacheEntry{profile: decision.Profile, confidence: decision.Confidence}, time.Now())
}

// parseIntentConfidence reads the rating without trusting its spelling. Some
// models quote the number, and a quoted or unparsable rating is treated as no
// rating rather than as a reason to throw away a usable profile. A rating that
// parses but sits outside 0-1 is different: the model answered outside its own
// contract, so the whole reply is rejected.
func parseIntentConfidence(raw json.RawMessage) (*float64, bool) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil, true
	}
	trimmed = strings.Trim(strings.Trim(trimmed, `"`), " ")
	value, err := strconv.ParseFloat(trimmed, 64)
	if err != nil {
		return nil, true
	}
	if math.IsNaN(value) || value < 0 || value > 1 {
		return nil, false
	}
	return &value, true
}

// parseIntentRoute accepts a fenced, decorated, or bare JSON reply. It returns
// a usable profile with an optional confidence, or the reason it rejected the
// reply. A confidence outside 0-1 rejects the whole reply: the profile and the
// rating come from the same answer, so half of a bad answer is not trustworthy.
func parseIntentRoute(content string) intentRouteResult {
	content = strings.TrimSpace(content)
	content = strings.TrimPrefix(content, "```")
	content = strings.TrimSuffix(content, "```")
	content = strings.TrimSpace(strings.TrimPrefix(content, "json"))
	var parsed intentRouterResponse
	if json.Unmarshal([]byte(content), &parsed) != nil {
		start, end := strings.IndexByte(content, '{'), strings.LastIndexByte(content, '}')
		if start < 0 || end <= start || json.Unmarshal([]byte(content[start:end+1]), &parsed) != nil {
			return intentRouteResult{Reason: "invalid_json"}
		}
	}
	profile := RequestProfile(strings.ToLower(strings.TrimSpace(parsed.Profile)))
	switch profile {
	case RequestProfileChat, RequestProfileToolTask, RequestProfileCodeTask, RequestProfileLongTask:
	default:
		return intentRouteResult{Reason: "invalid_profile"}
	}
	confidence, ok := parseIntentConfidence(parsed.Confidence)
	if !ok {
		return intentRouteResult{Reason: "invalid_confidence"}
	}
	return intentRouteResult{Profile: profile, Confidence: confidence}
}
