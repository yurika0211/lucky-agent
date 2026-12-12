package agent

import (
	"strings"

	"github.com/yurika0211/luckyagent-runtime/provider"
)

const (
	inlineThinkingOpen  = "<thinking>"
	inlineThinkingClose = "</thinking>"
)

// splitInlineThinking removes closed <thinking>…</thinking> blocks from
// assistant content. Inner text is joined in appearance order with newlines.
// An opening tag without a matching close leaves the whole string unchanged.
// Match is literal and case-sensitive; other tag names are ignored.
func splitInlineThinking(content string) (body string, reasoning string) {
	if !strings.Contains(content, inlineThinkingOpen) || !strings.Contains(content, inlineThinkingClose) {
		return content, ""
	}
	var text strings.Builder
	var thought strings.Builder
	rest := content
	found := false
	for {
		open := strings.Index(rest, inlineThinkingOpen)
		if open < 0 {
			text.WriteString(rest)
			break
		}
		close := strings.Index(rest[open+len(inlineThinkingOpen):], inlineThinkingClose)
		if close < 0 {
			text.WriteString(rest)
			break
		}
		close += open + len(inlineThinkingOpen)
		text.WriteString(rest[:open])
		if found {
			thought.WriteByte('\n')
		}
		thought.WriteString(rest[open+len(inlineThinkingOpen) : close])
		found = true
		rest = rest[close+len(inlineThinkingClose):]
	}
	if !found {
		return content, ""
	}
	return text.String(), thought.String()
}

func inlineThinkingBody(content string) string {
	body, _ := splitInlineThinking(content)
	return body
}

// emitDurableVisibleContent forwards a non-native durable reply without closed
// thinking tags. Native streaming already emitted its own chunks.
func emitDurableVisibleContent(cfg LoopConfig, resp *provider.Response) {
	if resp == nil || resp.Content == "" {
		return
	}
	visible, inline := splitInlineThinking(resp.Content)
	if inline != "" {
		emitForeground(cfg, ChatEvent{Type: ChatEventReasoningContent, Content: inline})
	} else {
		visible = resp.Content
	}
	if visible != "" {
		emitForeground(cfg, ChatEvent{Type: ChatEventContent, Content: visible})
	}
}

// detachInlineThinking moves closed inline thinking blocks out of the visible
// body and appends them to existing reasoning. Unclosed tags stay in content.
func detachInlineThinking(content, reasoning string) (string, string) {
	body, inline := splitInlineThinking(content)
	if inline == "" {
		return content, reasoning
	}
	if reasoning == "" {
		return body, inline
	}
	return body, reasoning + "\n" + inline
}
