package agent

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/session"
)

const (
	projectRulesReminderMarker   = "[Project Rules Reminder]"
	goalRulesReminderHeading     = "## 明确用户目标"
	projectRulesReminderMaxRunes = 1200
)

// projectRulesReminderForSession is the BeforeModel context hook for AGENTS.md.
// It returns a compact, near-user reminder of the same project rules that were
// already loaded into the pinned Project Context block. Empty when the
// workspace has no AGENTS.md.
func (a *Agent) projectRulesReminderForSession(sess *session.Session) string {
	project := ""
	if path := a.findAgentsFileForSession(sess); path != "" {
		project = cachedPromptBlock(path, "project_rules_reminder", func(_, raw string) string {
			return renderProjectRulesReminder(path, raw)
		})
	}
	goal := a.goalRulesReminderForSession(sess)
	switch {
	case project == "" && goal == "":
		return ""
	case goal == "":
		return project
	case project == "":
		return projectRulesReminderMarker + "\nNear-turn reminder of the rules already provided above; same authority, not new instructions.\n" + goal
	default:
		return project + "\n\n" + goal
	}
}

// findAgentsFileForSession prefers the session cwd, but falls back to
// configured workspace roots when the session only carries the daemon's launch
// cwd (or no cwd at all). Without this, a session started outside a project
// silently misses both Project Context and the near-turn reminder.
func (a *Agent) findAgentsFileForSession(sess *session.Session) string {
	cwd := ""
	if sess != nil {
		cwd = strings.TrimSpace(sess.GetCwd())
	}
	if path := findAgentsFile(cwd); path != "" {
		return path
	}
	procCwd, _ := os.Getwd()
	daemonCwd := cwd == "" || (procCwd != "" && filepath.Clean(cwd) == filepath.Clean(procCwd))
	if !daemonCwd {
		return ""
	}
	if a != nil && a.cfg != nil {
		for _, root := range a.cfg.Get().Tools.Filesystem.AllowedReadRoots {
			root = strings.TrimSpace(root)
			if root == "" {
				continue
			}
			if path := findAgentsFile(root); path != "" {
				return path
			}
		}
	}
	if cwd == "" && procCwd != "" {
		return findAgentsFile(procCwd)
	}
	return ""
}

func (a *Agent) goalRulesReminderForSession(sess *session.Session) string {
	path := a.findLuckyAgentManualPath(sess)
	if path == "" {
		return ""
	}
	return cachedPromptBlock(path, "goal_rules_reminder", func(base, raw string) string {
		return renderGoalRulesReminder(path, raw)
	})
}

func renderGoalRulesReminder(path, raw string) string {
	body := strings.TrimSpace(sanitizeContextContent(raw, filepath.Base(path)))
	if body == "" || strings.HasPrefix(body, "[BLOCKED:") {
		return ""
	}
	section := extractMarkdownSection(body, goalRulesReminderHeading)
	if section == "" {
		return ""
	}
	section = compactPromptExcerpt(section, projectRulesReminderMaxRunes)
	return "Goal rules reminder:\nSource: " + path + "\n" + section
}

func extractMarkdownSection(raw, heading string) string {
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	start := -1
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if start < 0 {
			if trimmed == heading {
				start = i
			}
			continue
		}
		if strings.HasPrefix(trimmed, "# ") || strings.HasPrefix(trimmed, "## ") {
			return strings.TrimSpace(strings.Join(lines[start:i], "\n"))
		}
	}
	if start < 0 {
		return ""
	}
	return strings.TrimSpace(strings.Join(lines[start:], "\n"))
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
	// Drop only a previously injected reminder system message so each turn gets
	// a fresh copy. Marker text quoted in assistant/tool history (or summaries)
	// must not suppress injection, otherwise the reminder is lost for good once
	// it appears once in any reply.
	filtered := make([]provider.Message, 0, len(messages)+1)
	for _, msg := range messages {
		if msg.Role == "system" && strings.Contains(msg.Content, projectRulesReminderMarker) {
			continue
		}
		filtered = append(filtered, msg)
	}
	messages = filtered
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
