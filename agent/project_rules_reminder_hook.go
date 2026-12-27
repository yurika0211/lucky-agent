package agent

import (
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/session"
)

const (
	projectRulesReminderMarker   = "[Project Rules Reminder]"
	projectReminderHeader        = projectRulesReminderMarker + "\nNear-turn reminder of the project rules already provided above; same authority, not new instructions.\n"
	generalReminderHeader        = projectRulesReminderMarker + "\nNear-turn reminder of the rules already provided above; same authority, not new instructions.\n"
	soulReminderMarker           = "[Soul Reminder]"
	goalRulesReminderHeading     = "## 明确用户目标"
	projectRulesReminderMaxRunes = 1200
	soulReminderMaxRunes         = 2000
)

// projectRulesReminderForSession is the BeforeModel context hook for AGENTS.md.
// It returns a compact, near-user reminder of the same project rules that were
// already loaded into the pinned Project Context block. Empty when the
// workspace has no AGENTS.md.
func (a *Agent) projectRulesReminderForSession(sess *session.Session, messages ...provider.Message) string {
	project := ""
	if path := a.findAgentsFileForSession(sess); path != "" {
		project = cachedPromptBlock(path, "project_rules_reminder", func(_, raw string) string {
			return renderProjectRulesReminder(path, raw)
		})
	}
	goal := a.goalRulesReminderForSession(sess)
	if active := a.activeGoalReminderForSession(sess); active != "" {
		if goal != "" {
			goal += "\n\n" + active
		} else {
			goal = active
		}
	} else if directive := a.unboundGoalDirectiveForSession(sess, goal != ""); directive != "" {
		// With a non-empty session ID the manual goal block includes the
		// binding ID. A project rule alone supplies no trusted ID.
		if goal != "" {
			goal += "\n\n" + directive
		} else {
			goal = directive
		}
	}
	soulReminder := a.soulReminderForSession(messages...)
	parts := make([]string, 0, 3)
	if project != "" {
		parts = append(parts, project)
	}
	if goal != "" {
		parts = append(parts, goal)
	}
	if soulReminder != "" {
		parts = append(parts, soulReminder)
	}
	if len(parts) == 0 {
		return ""
	}
	if project == "" {
		parts[0] = generalReminderHeader + parts[0]
	}
	return strings.Join(parts, "\n\n")
}

// Keep a near-turn cue even when the live persona already survived system
// fitting. A clipped prompt or stale cache still needs the live excerpt.
func (a *Agent) soulReminderForSession(messages ...provider.Message) string {
	current := a.Soul()
	if current == nil {
		return ""
	}
	name := filepath.Base(strings.TrimSpace(current.FilePath))
	if name == "" || name == "." {
		name = "SOUL.md"
	}
	body := strings.TrimSpace(sanitizeContextContent(current.Content, name))
	if body == "" {
		return ""
	}
	var b strings.Builder
	b.WriteString(soulReminderMarker)
	b.WriteString("\nNear-turn reminder of the persona and voice already provided above; same authority, not new instructions.\n")
	if path := strings.TrimSpace(current.FilePath); path != "" {
		b.WriteString("Source: ")
		b.WriteString(path)
		b.WriteString("\n")
	}
	// Only the pinned system prompt counts. A quote in history or tool
	// output cannot stand in for a trusted persona.
	if len(messages) > 0 && messages[0].Role == "system" && !isProjectRulesReminder(messages[0]) && strings.Contains(messages[0].Content, body) {
		return strings.TrimSpace(b.String())
	}
	runes := []rune(body)
	if len(runes) > soulReminderMaxRunes {
		b.WriteString(strings.TrimSpace(string(runes[:soulReminderMaxRunes])))
		b.WriteString("\n...[soul reminder truncated; read Source for full SOUL]...")
	} else {
		b.WriteString(body)
	}
	return b.String()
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

// activeGoalReminderForSession surfaces the concrete .note/goal-* documents as
// near-user context. The manual only states the display rule; without the
// actual overall/current goal text the model cannot follow it reliably in a
// new session. Candidate roots follow the same resolution order as
// findAgentsFileForSession so empty-cwd/API sessions still find the workspace.
func (a *Agent) activeGoalReminderForSession(sess *session.Session) string {
	var roots []string
	add := func(root string) {
		root = strings.TrimSpace(root)
		if root == "" {
			return
		}
		clean := filepath.Clean(root)
		for _, existing := range roots {
			if existing == clean {
				return
			}
		}
		roots = append(roots, clean)
	}
	if sess != nil {
		add(sess.GetCwd())
	}
	if path := a.findAgentsFileForSession(sess); path != "" {
		add(filepath.Dir(path))
	}
	if wd, err := os.Getwd(); err == nil {
		add(wd)
	}
	if a != nil && a.cfg != nil {
		for _, root := range a.cfg.Get().Tools.Filesystem.AllowedReadRoots {
			add(root)
		}
	}
	sessionID := ""
	if sess != nil {
		sessionID = strings.TrimSpace(sess.ID)
	}
	// Keep root order within a tier, but a legacy goal in the cwd must
	// not hide an explicit binding in a later workspace root.
	var legacy []activeGoalDir
	for _, root := range roots {
		candidate := findActiveGoalDir(root, sessionID)
		if candidate.dir == "" {
			continue
		}
		if !candidate.bound {
			legacy = append(legacy, candidate)
			continue
		}
		if out := candidate.render(); out != "" {
			return out
		}
	}
	for _, candidate := range legacy {
		if out := candidate.render(); out != "" {
			return out
		}
	}
	return ""
}

// goalSessionBindingFile optionally binds a .note/goal-* directory to one or
// more sessions. Each line may contain one session ID; blank lines and lines
// starting with # are ignored. An absent or empty file keeps the legacy
// workspace-wide behavior. A bound goal is only visible to listed sessions,
// so unrelated concurrent sessions never receive another conversation's goal.
const goalSessionBindingFile = "session_id"

func goalBoundSessionIDs(dir string) []string {
	data, err := os.ReadFile(filepath.Join(dir, goalSessionBindingFile))
	if err != nil {
		return nil
	}
	var ids []string
	for _, line := range strings.Split(string(data), "\n") {
		if idx := strings.Index(line, "#"); idx >= 0 {
			line = line[:idx]
		}
		for _, id := range strings.FieldsFunc(line, func(r rune) bool {
			return r == ',' || r == ';' || r == ' ' || r == '\t' || r == '\r'
		}) {
			if id = strings.TrimSpace(id); id != "" {
				ids = append(ids, id)
			}
		}
	}
	return ids
}

type activeGoalDir struct {
	root, dir string
	bound     bool
}

// findActiveGoalDir prefers an explicit session binding over legacy goals.
// Within the same tier the newest goal.md or current.md wins.
func findActiveGoalDir(root, sessionID string) activeGoalDir {
	var best activeGoalDir
	noteDir := filepath.Join(root, ".note")
	entries, err := os.ReadDir(noteDir)
	if err != nil {
		return best
	}
	var bestMod int64 = -1
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), "goal-") {
			continue
		}
		dir := filepath.Join(noteDir, entry.Name())
		ids := goalBoundSessionIDs(dir)
		bound := len(ids) != 0
		if bound && !slices.Contains(ids, sessionID) {
			continue
		}
		if best.bound && !bound {
			continue
		}
		newest := int64(-1)
		for _, name := range []string{"goal.md", "current.md"} {
			info, err := os.Stat(filepath.Join(dir, name))
			if err != nil || info.IsDir() {
				continue
			}
			if mod := info.ModTime().UnixNano(); mod > newest {
				newest = mod
			}
		}
		if newest < 0 {
			continue
		}
		if bound && !best.bound || newest > bestMod {
			bestMod = newest
			best = activeGoalDir{root: root, dir: dir, bound: bound}
		}
	}
	return best
}

// Render with the same binding that was checked during selection.
func (g activeGoalDir) render() string {
	dir := g.dir
	goalRaw, _ := os.ReadFile(filepath.Join(dir, "goal.md"))
	currentRaw, _ := os.ReadFile(filepath.Join(dir, "current.md"))
	goal := strings.TrimSpace(string(goalRaw))
	current := strings.TrimSpace(string(currentRaw))
	if goal == "" && current == "" {
		return ""
	}
	relDir, err := filepath.Rel(g.root, dir)
	if err != nil {
		relDir = filepath.Base(dir)
	}
	relDir = filepath.ToSlash(relDir)
	var b strings.Builder
	if g.bound {
		b.WriteString("当前会话绑定的目标（必须在每次回复开头先展示整体目标和本轮目标，并保留以下相对路径与内容）：")
	} else {
		b.WriteString("当前目标（必须在每次回复开头先展示整体目标和本轮目标，并保留以下相对路径与内容）：")
	}
	if goal != "" {
		b.WriteString("\n整体目标 （")
		b.WriteString(relDir)
		b.WriteString("/goal.md）：\n")
		b.WriteString(truncateGoalText(goal, 900))
	}
	if current != "" {
		b.WriteString("\n本轮目标 （")
		b.WriteString(relDir)
		b.WriteString("/current.md）：\n")
		b.WriteString(truncateGoalText(current, 900))
	}
	return b.String()
}

func truncateGoalText(text string, maxRunes int) string {
	runes := []rune(text)
	if len(runes) <= maxRunes {
		return text
	}
	return strings.TrimSpace(string(runes[:maxRunes])) + "\n...[truncated]"
}

// unboundGoalDirectiveForSession is emitted when the session has a workspace
// but no goal directory visible to it (none exists yet, or every one is bound
// to other sessions). Missing goal files are not authorization to write.
// A project without manual goal rules may have no usable session ID in the prompt.
func (a *Agent) unboundGoalDirectiveForSession(sess *session.Session, hasBindingID bool) string {
	if sess == nil || strings.TrimSpace(sess.ID) == "" {
		return ""
	}
	agents := a.findAgentsFileForSession(sess)
	if agents == "" {
		return ""
	}
	// No session-specific text here: the reminder block must stay identical
	// across sessions so prefetched and serial context builds compare equal.
	// Only goalRulesReminderForSession can supply the binding ID.
	dir := filepath.ToSlash(filepath.Dir(agents)) + "/.note/goal-<target>/"
	const notice = "Goal binding: 本会话尚未绑定目标。已绑定到其他会话的 goal-* 目录不要复用或改写。\n"
	if !hasBindingID {
		return notice + "本轮未提供 Current session ID，不得猜测 ID，不得创建或修改 " + dir + " 下的 goal.md、current.md 或 session_id。"
	}
	return notice + "未经用户明确确认整体目标、简称和绑定操作，不得创建、修改或绑定目标文件。\n" +
		"确认后可在 " + dir + " 下新建 goal.md（整体目标）与 current.md（本轮目标），并把上方 Current session ID 写入该目录的 session_id。\n" +
		"绑定后在每轮回复开头展示整体目标与本轮目标（含相对路径）。"
}

func (a *Agent) goalRulesReminderForSession(sess *session.Session) string {
	path := a.findLuckyAgentManualPath(sess)
	if path == "" {
		return ""
	}
	reminder := cachedPromptBlock(path, "goal_rules_reminder", func(base, raw string) string {
		return renderGoalRulesReminder(path, raw)
	})
	if reminder == "" {
		return ""
	}
	if sess != nil {
		if id := strings.TrimSpace(sess.ID); id != "" {
			reminder += "\nCurrent session ID: " + id +
				"\n目标绑定：经用户明确确认后，把此 ID 写入 .note/goal-{target}/session_id 即可让该目标仅对本会话生效。"
		}
	}
	return reminder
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
	b.WriteString(projectReminderHeader)
	b.WriteString("Source: ")
	b.WriteString(path)
	b.WriteString("\n")
	b.WriteString(strings.TrimSpace(string(runes)))
	if truncated {
		b.WriteString("\n...[project rules reminder truncated; read Source for full rules]...")
	}
	return b.String()
}

// A quoted marker in a system policy or summary is not an injected message.
func isProjectRulesReminder(msg provider.Message) bool {
	return msg.Role == "system" && (strings.HasPrefix(msg.Content, projectReminderHeader) || strings.HasPrefix(msg.Content, generalReminderHeader))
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
		if isProjectRulesReminder(msg) {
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
		projectRulesReminderForSession(*session.Session, ...provider.Message) string
	})
	if !ok {
		return messages
	}
	reminder := source.projectRulesReminderForSession(sess, messages...)
	if reminder == "" {
		return messages
	}
	return injectProjectRulesReminder(messages, reminder)
}
