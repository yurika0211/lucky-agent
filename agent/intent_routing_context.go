package agent

import (
	"os"
	"strconv"
	"strings"

	"github.com/yurika0211/luckyagent-runtime/contextx"
	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/session"
	"github.com/yurika0211/luckyagent-runtime/turn"
)

// Routing context limits for the request-profile classifier.
//
// The token cap covers the whole classifier user message. History rows and
// attachment names are dropped oldest-first until the message fits; the
// current RoutingText, last_profile, and previous_task are never dropped.
// The default stays far below the smallest chat context budget (24000 tokens
// in contextBuildOptionsForProfileSource), so classification is never the
// most expensive call of a chat turn.
const (
	defaultIntentRoutingMaxTokens = 1024
	intentRoutingMaxTokensEnv     = "LUCKYAGENT_INTENT_ROUTING_MAX_TOKENS"
	intentRoutingHistoryMessages  = 6   // user/assistant text rows, about 3 turns
	intentRoutingExcerptRunes     = 240 // per history row, head and tail
	intentRoutingMaxAttachments   = 8
)

// intentTaskState says whether the previous turn of the session ended with a
// final answer. Only the session tail is read; the task store has no session
// filter.
type intentTaskState uint8

const (
	intentTaskUnknown intentTaskState = iota
	intentTaskOpen
	intentTaskDone
)

func (s intentTaskState) String() string {
	switch s {
	case intentTaskOpen:
		return "open"
	case intentTaskDone:
		return "done"
	default:
		return "unknown"
	}
}

// intentRoutingInput is what one turn hands to the classifier. Session is
// read only, and only after the program-level hard rules have passed.
type intentRoutingInput struct {
	Text        string
	Session     *session.Session
	Attachments []turn.Attachment
}

func (in intentRoutingInput) history() []provider.Message {
	if in.Session == nil {
		return nil
	}
	// Compact metadata indexes the full raw list, so the boundary must be
	// resolved on all messages, not on a GetMessages(n) window.
	messages, err := in.Session.GetMessagesWithError()
	if err != nil {
		return nil
	}
	return messages
}

type intentRoutingTurn struct {
	Role string
	Text string
}

type intentRoutingAttachment struct {
	Type string
	Name string
}

// intentRoutingContext is the bounded classifier input. It never holds tool
// results, tool-call arguments, reasoning, or attachment bytes.
type intentRoutingContext struct {
	Text        string
	History     []intentRoutingTurn
	LastProfile RequestProfile
	TaskState   intentTaskState
	Attachments []intentRoutingAttachment
}

// buildIntentRoutingContext keeps the newest user/assistant text after the
// last compact boundary, the current attachments' type and file name, the
// last profile, and the previous task state, then trims to maxTokens.
func buildIntentRoutingContext(text string, history []provider.Message, attachments []turn.Attachment, last RequestProfile, maxTokens int) intentRoutingContext {
	tail, _, _, _ := session.MessagesAfterLastCompactBoundary(history)
	rc := intentRoutingContext{
		Text:        strings.TrimSpace(text),
		LastProfile: last,
		TaskState:   intentTaskStateFromHistory(tail),
	}
	for _, msg := range tail {
		if msg.Role != "user" && msg.Role != "assistant" {
			continue
		}
		body := strings.TrimSpace(msg.Content)
		if body == "" {
			continue
		}
		rc.History = append(rc.History, intentRoutingTurn{Role: msg.Role, Text: intentRoutingExcerpt(body, intentRoutingExcerptRunes)})
	}
	if len(rc.History) > intentRoutingHistoryMessages {
		rc.History = rc.History[len(rc.History)-intentRoutingHistoryMessages:]
	}
	for _, att := range attachments {
		if len(rc.Attachments) == intentRoutingMaxAttachments {
			break
		}
		rc.Attachments = append(rc.Attachments, intentRoutingAttachment{
			Type: strings.TrimSpace(string(att.Type)),
			Name: intentRoutingExcerpt(strings.TrimSpace(att.FileName), 80),
		})
	}
	rc.trim(maxTokens)
	return rc
}

// trim drops the oldest history rows, then the last attachments, until the
// rendered message fits. RoutingText is kept even when it alone is larger.
func (rc *intentRoutingContext) trim(maxTokens int) {
	if maxTokens <= 0 {
		maxTokens = defaultIntentRoutingMaxTokens
	}
	est := contextx.NewTokenEstimator(0)
	for est.Estimate(rc.render()) > maxTokens {
		switch {
		case len(rc.History) > 0:
			rc.History = rc.History[1:]
		case len(rc.Attachments) > 0:
			rc.Attachments = rc.Attachments[:len(rc.Attachments)-1]
		default:
			return
		}
	}
}

// render is the classifier user message. Context comes first; the request
// is last and fenced so the model classifies it, not the history.
func (rc intentRoutingContext) render() string {
	var b strings.Builder
	if len(rc.History) > 0 {
		b.WriteString("<recent_conversation>\n")
		for _, row := range rc.History {
			b.WriteString(row.Role)
			b.WriteString(": ")
			b.WriteString(row.Text)
			b.WriteByte('\n')
		}
		b.WriteString("</recent_conversation>\n")
	}
	if rc.LastProfile != "" {
		b.WriteString("last_profile=")
		b.WriteString(string(rc.LastProfile))
		b.WriteByte('\n')
	}
	if rc.TaskState != intentTaskUnknown {
		b.WriteString("previous_task=")
		b.WriteString(rc.TaskState.String())
		b.WriteByte('\n')
	}
	if len(rc.Attachments) > 0 {
		parts := make([]string, 0, len(rc.Attachments))
		for _, att := range rc.Attachments {
			kind := att.Type
			if kind == "" {
				kind = "file"
			}
			if att.Name != "" {
				kind += ":" + att.Name
			}
			parts = append(parts, kind)
		}
		b.WriteString("attachments=")
		b.WriteString(strings.Join(parts, ", "))
		b.WriteByte('\n')
	}
	b.WriteString("<request>\n")
	b.WriteString(rc.Text)
	b.WriteString("\n</request>")
	return b.String()
}

// intentTaskStateFromHistory reads the last non-system row. A tool row or an
// assistant row with tool calls means the loop stopped before a final answer
// (max iterations, timeout, interruption). A plain assistant answer is done,
// unless it carries the pending multi-agent notice.
func intentTaskStateFromHistory(messages []provider.Message) intentTaskState {
	for i := len(messages) - 1; i >= 0; i-- {
		msg := messages[i]
		switch msg.Role {
		case "tool":
			return intentTaskOpen
		case "assistant":
			if len(msg.ToolCalls) > 0 || strings.Contains(msg.Content, runningTaskNoticePrefix) {
				return intentTaskOpen
			}
			if strings.TrimSpace(msg.Content) != "" {
				return intentTaskDone
			}
			return intentTaskUnknown
		case "user":
			return intentTaskUnknown
		}
	}
	return intentTaskUnknown
}

// intentRoutingExcerpt flattens whitespace and keeps the head and tail of a
// long row, where options and conclusions usually sit.
func intentRoutingExcerpt(text string, limit int) string {
	text = strings.Join(strings.Fields(text), " ")
	runes := []rune(text)
	if limit <= 0 || len(runes) <= limit {
		return text
	}
	head := limit / 2
	tail := limit - head
	return string(runes[:head]) + " … " + string(runes[len(runes)-tail:])
}

func intentRoutingMaxTokens() int {
	if raw := strings.TrimSpace(os.Getenv(intentRoutingMaxTokensEnv)); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			return n
		}
	}
	return defaultIntentRoutingMaxTokens
}

// intentRoutingTokens is the estimated size of one classifier request. It is
// recorded when the provider reports no usage.
func intentRoutingTokens(system, user string) int {
	est := contextx.NewTokenEstimator(0)
	return est.Estimate(system) + est.Estimate(user)
}
