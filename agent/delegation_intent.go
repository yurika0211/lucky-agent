package agent

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/yurika0211/luckyagent-runtime/provider"
)

type delegationIntent struct {
	requested   bool
	inspectOnly bool
	position    int
}

var (
	nativeToolMention = regexp.MustCompile(`(?i)\bsub[ -]?agents?\b|子\s*agent\b|子代理|子智能体`)
	delegateVerb      = regexp.MustCompile(`(?i)(开(?:启)?|派(?:出)?|拉起|启动|创建|新建|分配|委派(?:给)?|交给|让|找|安排|调用|用|\b(?:spawn|start|launch|create|open|ask|use|call|delegate to)\b)\s*(?:[一两二三四五六七八九十0-9]+|an?|the)?\s*(?:个|位|名|只)?\s*(?:新的?|原生|native|new)?\s*$`)
	delegateNegative  = regexp.MustCompile(`(?i)(?:不要|不用|不必|不需要|别|禁止|不能|不可|无需|不允许|先不|\b(?:never|do not|don't|don’t|without|avoid|no)\b)`)
	delegateQuestion  = regexp.MustCompile(`(?i)(?:怎么|如何|什么是|为什么|是否|能否|介绍|解释|请问|用法|举例|假如|如果|\b(?:how|what|why|explain|example|can i|can you|could i)\b)`)
	externalAgentCLI  = regexp.MustCompile(`(?i)\b(?:codex|claude(?:-code)?|gemini|copilot|aider)\b`)
)

// Resolve the requested action independently of registry contents. An
// unavailable native capability must not silently become a shell request.
func parseDelegationIntent(input string) delegationIntent {
	var result delegationIntent
	for _, loc := range nativeToolMention.FindAllStringIndex(input, -1) {
		before := clauseBeforeTool(input[:loc[0]])
		if i := strings.LastIndexAny(before, "，,"); i >= 0 {
			before = strings.TrimLeft(before[i:], "，,")
		}
		after := input[loc[1]:]
		if i := strings.IndexAny(after, "，,。；;!！\n."); i >= 0 {
			after = after[:i]
		}
		if delegateNegative.MatchString(before) || toolMentionNegated(input, loc[0]) || delegateQuestion.MatchString(before) || strings.ContainsAny(after, "?？吗") || intentTextContainsAny(after, "是什么", "怎么用", "如何使用", "的用法", "是什么意思") {
			result.inspectOnly = true
			continue
		}
		if delegateVerb.MatchString(before) || isExplicitRequiredToolMention(input, loc[0], input[loc[0]:loc[1]]) {
			return delegationIntent{requested: true, position: loc[0]}
		}
	}
	return result
}

// A literal search term or filename is not a CLI invocation. Recognize only
// simple read commands and inert arguments. Unknown syntax, shell operators,
// wrappers and options which can run programs keep the conservative guard.
// Normal terminal policy, sandbox and approval checks still apply.
var delegationDataWord = regexp.MustCompile(`^[a-zA-Z0-9_./:=+@-]+$`)

func ordinaryDelegationArgument(command string) bool {
	if strings.ContainsAny(command, "\n\r") {
		return false
	}
	fields := strings.Fields(command)
	if len(fields) < 2 {
		return false
	}
	start := 1
	switch fields[0] {
	case "git":
		if fields[1] != "log" {
			return false
		}
		start = 2
	case "cat", "rg", "grep":
	default:
		return false
	}
	for _, field := range fields[start:] {
		// A preceding option can consume -- as a value. Never assume all
		// following words are harmless filenames.
		if field == "--" {
			continue
		}
		if strings.HasPrefix(field, "-") {
			switch fields[0] {
			case "git":
				if field == "--oneline" || field == "--grep" {
					continue
				}
				if !strings.HasPrefix(field, "--grep=") {
					return false
				}
				field = strings.TrimPrefix(field, "--grep=")
			case "rg", "grep":
				if field == "-n" || field == "-i" || field == "-F" || field == "-e" {
					continue
				}
				return false
			default:
				return false
			}
		}
		if len(field) > 1 && (field[0] == '\'' || field[0] == '"') && field[0] == field[len(field)-1] {
			field = field[1 : len(field)-1]
			// Shell quoting does not stop a program interpreting options.
			if strings.HasPrefix(field, "-") {
				return false
			}
		}
		if !delegationDataWord.MatchString(field) {
			return false
		}
	}
	return true
}

func (d delegationIntent) block(call provider.ToolCall) (string, bool) {
	if !d.requested && !d.inspectOnly {
		return "", false
	}
	switch call.Name {
	case "terminal":
		command := guardStringArg(parseToolCallArgs(call.Arguments), "command")
		if externalAgentCLI.MatchString(command) && !ordinaryDelegationArgument(command) {
			return "Native delegation cannot be replaced by an external agent CLI. Report the native result or the reason it is unavailable.", true
		}
	case "subagent", "delegate_task", "delegate_parallel", "delegate_to_skill", "delegate_to_mcp":
		if d.inspectOnly {
			switch guardStringArg(parseToolCallArgs(call.Arguments), "action") {
			case "list", "status", "wait", "result":
				if call.Name != "subagent" {
					return "No new delegation was requested.", true
				}
			default:
				return "The user did not request a new delegation.", true
			}
		}
	}
	return "", false
}

func (a *Agent) prepareTurnCallOptions(messages []provider.Message, base provider.CallOptions, synthesize bool, s providerSnapshot) (provider.CallOptions, error) {
	if s.capabilities != nil && !synthesize && len(base.Tools) > 0 {
		idx := s.capabilities.index(a)
		s.capabilities.suggestPreviousTools(idx, messages)
		base = s.capabilities.route(a, base, idx)
	}
	base = a.filterRegisteredSchemas(base, s.toolSessionID)
	if s.nativeDelegation && !synthesize {
		reason := ""
		switch {
		case !a.hasModelVisibleTool("subagent"):
			reason = "工具未注册、未启用或当前无权使用"
		case len(filterFunctionToolsByName(base.Tools, "subagent")) == 0:
			reason = "当前会话或角色的工具策略不允许使用"
		default:
			if _, ok := s.provider.(provider.FunctionCallingProvider); !ok {
				reason = "当前模型接口不支持工具调用"
			}
		}
		if reason != "" {
			return base, fmt.Errorf("原生 subagent 不可用：%s。未启动外部 CLI。", reason)
		}
	}
	return prepareLoopCallOptions(messages, base, synthesize), nil
}
