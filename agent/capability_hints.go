package agent

import (
	"strings"

	"github.com/yurika0211/lucky-agent/agent/intentclassify"
	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/tool"
)

// These hints are optional native schemas, never execution receipts, pending
// loads or permissions. Do not inherit a plugin alias or a credential wrapper.
func (c *capabilityTurn) suggestBuiltin(idx capabilityIndex, name string) {
	switch name {
	case "memory", "terminal", presentUIToolName:
	default:
		return
	}
	e, ok := idx["tool:"+name]
	if !ok || e.registered == nil || e.registered.Name != name || e.registered.Category != tool.CatBuiltin ||
		e.ephemeral != nil || e.registered.HiddenFromModel || !c.allows(name) {
		return
	}
	if _, already := c.preferred[name]; already {
		return
	}
	if c.warm == nil {
		c.warm = make(map[string]capabilityVersion)
	}
	c.warm[name] = e.capabilityVersion
}

// Scope the extra vocabulary to discovery. Legacy intent gating treats the
// classifier's shortlist as an allowlist and must not acquire new permissions.
func (c *capabilityTurn) suggestBuiltins(input string, idx capabilityIndex) {
	if c.appended || c.restricted || len(c.required) != 0 {
		return
	}
	hints := intentclassify.Classify(input)
	if hints.HasAny(intentclassify.LabelNoTools, intentclassify.LabelNegation, intentclassify.LabelExplain) {
		return
	}
	c.continuation = c.session != "" && hints.Has(intentclassify.LabelContinuation)
	text := strings.ToLower(input)
	if !hints.HasAny(intentclassify.LabelNoExecute, intentclassify.LabelReadOnlySource, intentclassify.LabelReadOnlyMutation) &&
		(hints.Has(intentclassify.LabelNeedsTerminal) || intentTextContainsAny(text, "本机排查", "检查本机", "检查系统状态", "查看磁盘空间", "跑一下命令", "run a command", "check disk space")) {
		c.suggestBuiltin(idx, "terminal")
	}
	if intentTextContainsAny(text, "交互卡片", "可点击的卡片", "做成卡片", "显示卡片", "生成表单", "交互表单", "交互图表", "interactive card", "interactive form") {
		c.suggestBuiltin(idx, presentUIToolName)
	}
	if !hints.Has(intentclassify.LabelNoMemoryWrite) && intentTextContainsAny(text, "还记得", "记一下", "记到记忆", "检索我的偏好", "查一下我的偏好", "remember my", "do you remember") {
		c.suggestBuiltin(idx, "memory")
	}
}

// A short continuation can refer to a name still visible in model history.
// Read only the preceding turn in the already assembled session context. Use
// the current authorized registry for fresh definitions, never past arguments,
// schemas, user text or tool output. Freeze hints before the first dispatch.
func (c *capabilityTurn) suggestPreviousTools(idx capabilityIndex, messages []provider.Message) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.continuation || c.appended {
		return
	}
	c.continuation = false
	i := len(messages) - 1
	if i < 1 || messages[i].Role != "user" || isTransientComputerObservation(messages[i]) {
		return
	}
	// Require a matching assistant call and successful receipt in one run.
	run := ""
	results := make(map[string]string)
	for i--; i >= 0 && i >= len(messages)-32; i-- {
		m := messages[i]
		if m.Role == "user" || m.Role == "system" {
			break
		}
		if m.RunID == "" {
			return
		}
		if run == "" {
			run = m.RunID
		}
		if run != m.RunID {
			break
		}
		switch m.Role {
		case "tool":
			if m.ToolCallID != "" && m.Status == "ok" {
				results[m.ToolCallID] = m.Name
			}
		case "assistant":
			for _, tc := range m.ToolCalls {
				if tc.ID != "" && results[tc.ID] == tc.Name {
					c.suggestBuiltin(idx, tc.Name)
					delete(results, tc.ID)
				}
			}
		}
	}
}
