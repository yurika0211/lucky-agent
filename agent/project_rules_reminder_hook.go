package agent

import (
	"os"
	"strings"

	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/session"
)

const (
	projectRulesReminderMarker   = "[Project Rules Reminder]"
	projectRulesReminderMaxRunes = 1200
)

// projectRulesReminderForSession is the BeforeModel context hook for AGENTS.md.
// It returns a compact, near-user reminder of the same project rules that were
// already loaded into the pinned Project Context block. Empty when the
// workspace has no AGENTS.md.
func (a *Agent) projectRulesReminderForSession(sess *session.Session) string {
	cwd := ""
	if sess != nil {
		cwd = strings.TrimSpace(sess.GetCwd())
	}
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	path := findAgentsFile(cwd)
	if path == "" {
		return ""
	}
	return cachedPromptBlock(path, "project_rules_reminder", func(_, raw string) string {
		return renderProjectRulesReminder(path, raw)
	})
}

func renderProjectRulesReminder(path, raw string) string {
	body := strings.TrimSpace(sanitizeContextContent(raw, "AGENTS.md"))
	if body == "" {
		return ""
	}
	runes := []rune(body)
	truncated := false
	if len(runes) > projectRulesReminderMaxRunes {
		runes = runes[:projectRulesReminderMaxRunes]
		truncated = true
	}
	var b strings.Builder
	b.WriteString(projectRulesReminderMarker)
	b.WriteString("\nNear-turn reminder of the project rules already provided above; same authority, not new instructions.\n")
	b.WriteString("Source: ")
	b.WriteString(path)
	b.WriteString("\n")
	b.WriteString(strings.TrimSpace(string(runes)))
	if truncated {
		b.WriteString("\n...[project rules reminder truncated; read Source for full rules]...")
	}
	return b.String()
}

// injectProjectRulesReminder places the reminder after history/evidence and
// immediately before the current user message. The caller adds it after the
// context cache boundary, so a changed AGENTS.md is picked up on the next turn.
func injectProjectRulesReminder(messages []provider.Message, reminder string) []provider.Message {
	reminder = strings.TrimSpace(reminder)
	if reminder == "" {
		return messages
	}
	for _, msg := range messages {
		if strings.Contains(msg.Content, projectRulesReminderMarker) {
			return messages
		}
	}
	idx := len(messages)
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == "user" {
			idx = i
			break
		}
	}
	out := make([]provider.Message, 0, len(messages)+1)
	out = append(out, messages[:idx]...)
	out = append(out, provider.Message{Role: "system", Content: reminder})
	out = append(out, messages[idx:]...)
	return out
}

func (p *contextPlanner) withProjectRulesReminder(sess *session.Session, messages []provider.Message) []provider.Message {
	if p == nil || p.agent == nil || p.options.ReadOnly {
		return messages
	}
	source, ok := p.agent.(interface {
		projectRulesReminderForSession(*session.Session) string
	})
	if !ok {
		return messages
	}
	reminder := source.projectRulesReminderForSession(sess)
	if reminder == "" {
		return messages
	}
	return injectProjectRulesReminder(messages, reminder)
}
