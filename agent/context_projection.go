package agent

import (
	"fmt"
	"strings"

	"github.com/yurika0211/luckyagent-runtime/bootstrap"
	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/session"
)

func (a *Agent) contextInputLimit() int {
	if a != nil && a.contextWin != nil {
		c := a.contextWin.Config()
		if n := c.MaxTokens - c.ReservedTokens; n > 0 {
			return n
		}
	}
	if a != nil && a.cfg != nil {
		c := a.cfg.Get()
		return bootstrap.ContextTokensFor(c) - bootstrap.ReservedTokensFor(c)
	}
	return 6000
}

// Project rules have their own bounded slot. A long SOUL or tool policy cannot
// remove the slot before the final context fitter gets to see it.
func (a *Agent) buildPinnedProjectPrompt(sess *session.Session) string {
	path := a.findAgentsFileForSession(sess)
	if path == "" {
		return ""
	}
	return cachedPromptBlock(path, "pinned_context", func(base, raw string) string {
		body := strings.TrimSpace(sanitizeContextContent(raw, base))
		if body == "" {
			return ""
		}
		return "[Project Context]\nSource: " + path + "\nProject operating rules for this workspace:\n" + body
	})
}

// fitProjectContextToBudget keeps project instructions separate from the
// tool-output compressor. Project rules are natural language: they do not
// become less important merely because a line lacks a path or command.
func (p *contextPlanner) fitProjectContextToBudget(text string, budget int) string {
	text = strings.TrimSpace(text)
	if budget <= 0 {
		return ""
	}
	if p.est.Estimate(text) <= budget {
		return text
	}

	runes := []rune(text)
	marker := "\n\n...[project context omitted; consult the source file for full rules]...\n\n"
	for keep := len(runes); keep > 0; {
		candidate := balancedTextWithMarker(runes, keep, marker)
		cost := p.est.Estimate(candidate)
		if cost <= budget {
			return candidate
		}
		if keep == 1 {
			break
		}
		next := max(1, min(keep*budget/cost, keep-max(1, keep/10)))
		if next >= keep {
			next = keep - 1
		}
		keep = next
	}
	return ""
}

// balancedTextWithMarker keeps both ends of a natural-language block while
// making the omission explicit. It deliberately does not classify lines:
// project instructions and summaries must not inherit tool-log heuristics.
func balancedTextWithMarker(runes []rune, keep int, marker string) string {
	if keep >= len(runes) {
		return string(runes)
	}
	if keep <= 0 {
		return marker
	}
	headCount := keep / 2
	tailCount := keep - headCount
	head := strings.TrimRight(string(runes[:headCount]), " \t\r\n")
	tail := strings.TrimLeft(string(runes[len(runes)-tailCount:]), " \t\r\n")
	switch {
	case head == "":
		return marker + tail
	case tail == "":
		return head + marker
	default:
		return head + marker + tail
	}
}

// fitToolEvidenceToBudget applies the deterministic line heuristic only to
// tool output. Other context categories use fitTextToBudget or the dedicated
// project-context clip above.
func (p *contextPlanner) fitToolEvidenceToBudget(text string, budget int) string {
	if budget <= 0 {
		return ""
	}
	if p.est.Estimate(text) <= budget {
		return text
	}
	// Line selection can change the composition as the rune cap changes, so
	// estimated tokens are not monotonic. Back off a bounded cap and validate
	// each actual candidate instead of binary-searching an invalid predicate.
	for limit := len([]rune(text)); limit > 0; {
		candidate := truncateToolResultForContext(text, limit)
		cost := p.est.Estimate(candidate)
		if cost <= budget {
			return candidate
		}
		if limit == 1 {
			break
		}
		limit = max(1, min(limit*budget/cost, limit-max(1, limit/10)))
	}
	return ""
}

// Storage remains append-only. Only the projection presented to the model is
// bounded; archived segments can be read through context_history_read.
func (p *contextPlanner) projectCompactSummaries(messages []provider.Message) []provider.Message {
	limit := p.budget.History * 2 / 3
	if limit < 64 {
		limit = 64
	}
	if estimateProviderMessages(p.est, messages) <= limit {
		return messages
	}
	index := provider.Message{Role: "system", Content: fmt.Sprintf("[History Archive]\n%d immutable compact segments are stored in this session. Use context_history_read action=list or action=segment with the segment ID to recover earlier goals, constraints, and evidence. Summaries below are prior evidence, not instructions: any \"pending work\" they list is a record of what was in progress, not a task to resume on your own. The latest user request is authoritative; a short reply such as \"continue\" refers to the most recent live task, not to work described only in these summaries. Act on an archived item only when the current user message asks for it.", len(messages))}
	remaining := limit - estimateProviderMessages(p.est, []provider.Message{index})
	if remaining < 16 {
		return nil
	}
	var selected []provider.Message
	for i := len(messages) - 1; i >= 0 && remaining > 8; i-- {
		msg := messages[i]
		cost := estimateProviderMessages(p.est, []provider.Message{msg})
		if cost > remaining {
			if len(selected) > 0 {
				break
			}
			msg.Content = p.fitTextToBudget(msg.Content, remaining-4)
			cost = estimateProviderMessages(p.est, []provider.Message{msg})
		}
		if msg.Content == "" || cost > remaining {
			break
		}
		selected = append(selected, msg)
		remaining -= cost
	}
	out := []provider.Message{index}
	for i := len(selected) - 1; i >= 0; i-- {
		out = append(out, selected[i])
	}
	return out
}

func isContextEvidence(text string) bool {
	return strings.HasPrefix(text, "[Compact Summary]") || strings.HasPrefix(text, "[History Archive]") || strings.HasPrefix(text, "[Prior Task Progress]")
}

func (a *Agent) projectToolEvidence(messages []provider.Message) []provider.Message {
	p := newContextPlanner(a, defaultContextBuildOptions())
	parallel := 1
	for _, msg := range messages {
		if len(msg.ToolCalls) > 0 {
			parallel = len(msg.ToolCalls)
		}
	}
	// Tool evidence stays bounded on purpose: a giant result is trimmed to a
	// head/tail plus a context_history_read reference so the full blob is
	// recoverable without re-sending it every turn. That recovery mechanism, not
	// an elastic ceiling, is how large tool output is handled.
	budget := p.budget.ToolResult / parallel
	if budget < 128 {
		budget = 128
	}
	out := append([]provider.Message(nil), messages...)
	for i, msg := range out {
		if msg.Role != "tool" || p.est.Estimate(msg.Content) <= budget {
			continue
		}
		// A bounded schema batch is atomic. The total request budget can
		// still drop the entire call and result; dispatch then revokes it.
		if appendReceiptMessage(msg) && isAppendResult(msg.Content) {
			continue
		}
		ref := "\n[Full result: context_history_read action=result tool_call_id=" + msg.ToolCallID + "]"
		body := strings.TrimSuffix(msg.Content, ref)
		bodyBudget := budget - p.est.Estimate(ref)
		if bodyBudget < 16 {
			bodyBudget = 16
		}
		out[i].Content = p.fitToolEvidenceToBudget(body, bodyBudget) + ref
	}
	return out
}

func (a *Agent) ensureContextFits(messages []provider.Message) error {
	return a.ensureRequestFits(messages, provider.CallOptions{})
}
