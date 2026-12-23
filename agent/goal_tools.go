package agent

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/yurika0211/luckyagent-runtime/session"
	"github.com/yurika0211/luckyagent-runtime/tool"
)

const (
	goalToolSetup         = "goal_setup"
	goalToolUpdateCurrent = "goal_update_current"
	goalToolUpdateOverall = "goal_update_overall"
)

func (a *Agent) registerGoalProtocolTools() {
	if a == nil || a.tools == nil {
		return
	}
	a.tools.Register(&tool.Tool{
		Name:         goalToolSetup,
		Description:  "Initialize goal.md and current.md for the current task session after the user confirms the overall goal and target short name. Refuses to overwrite existing or damaged goal files.",
		Category:     tool.CatBuiltin,
		Enabled:      true,
		Source:       "builtin",
		Permission:   tool.PermAuto,
		ParallelSafe: false,
		Parameters: map[string]tool.Param{
			"target":  {Type: "string", Required: true, Description: "Target short name used for .note/goal-{target}/; letters, digits, _ or - only"},
			"goal":    {Type: "string", Required: true, Description: "Overall goal to write into goal.md"},
			"current": {Type: "string", Required: true, Description: "Current-round goal to write into current.md"},
		},
		ContextDetailedHandler: a.handleGoalSetupTool,
	})
	a.tools.Register(&tool.Tool{
		Name:         goalToolUpdateCurrent,
		Description:  "Update this round's current.md. The runtime first copies the existing file to current-{timestamp}.md and then atomically writes the new content.",
		Category:     tool.CatBuiltin,
		Enabled:      true,
		Source:       "builtin",
		Permission:   tool.PermAuto,
		ParallelSafe: false,
		Parameters: map[string]tool.Param{
			"content": {Type: "string", Required: true, Description: "New current-round goal content"},
		},
		ContextDetailedHandler: a.handleGoalUpdateCurrentTool,
	})
	a.tools.Register(&tool.Tool{
		Name:         goalToolUpdateOverall,
		Description:  "Update the overall goal.md. Requires an explicit user command or confirmation in the latest user message and confirmed=true; otherwise the runtime rejects the change.",
		Category:     tool.CatBuiltin,
		Enabled:      true,
		Source:       "builtin",
		Permission:   tool.PermAuto,
		ParallelSafe: false,
		Parameters: map[string]tool.Param{
			"content":   {Type: "string", Required: true, Description: "New overall goal content"},
			"confirmed": {Type: "boolean", Required: true, Description: "True only when the user explicitly commanded or confirmed this overall-goal change"},
		},
		ContextDetailedHandler: a.handleGoalUpdateOverallTool,
	})
}

func (a *Agent) goalSessionFromExec(exec tool.ExecutionContext) (*session.Session, error) {
	if a == nil || a.sessions == nil || strings.TrimSpace(exec.SessionID) == "" {
		return nil, fmt.Errorf("goal tool requires a host-bound session")
	}
	sess, ok := a.sessions.Get(exec.SessionID)
	if !ok {
		return nil, fmt.Errorf("current session not found")
	}
	return sess, nil
}

func (a *Agent) goalWorkspaceForSession(sess *session.Session) (GoalProtocolConfig, GoalSnapshot, error) {
	snap, active := a.ResolveGoalSnapshot(sess)
	if !active {
		return GoalProtocolConfig{}, snap, fmt.Errorf("goal protocol is not enabled for this session")
	}
	if strings.TrimSpace(snap.WorkspaceDir) == "" {
		return GoalProtocolConfig{}, snap, fmt.Errorf("goal: 当前会话没有工作目录")
	}
	return a.GoalProtocol(), snap, nil
}

func goalToolResult(ws string, fields map[string]any) (tool.ToolCallResult, error) {
	data, err := json.Marshal(fields)
	if err != nil {
		return tool.ToolCallResult{}, err
	}
	return tool.ToolCallResult{Output: string(data)}, nil
}

func (a *Agent) handleGoalSetupTool(exec tool.ExecutionContext, args map[string]any) (tool.ToolCallResult, error) {
	sess, err := a.goalSessionFromExec(exec)
	if err != nil {
		return tool.ToolCallResult{}, err
	}
	_, snap, err := a.goalWorkspaceForSession(sess)
	if err != nil {
		return tool.ToolCallResult{}, err
	}
	target, _ := args["target"].(string)
	goal, _ := args["goal"].(string)
	current, _ := args["current"].(string)
	target = strings.TrimSpace(target)
	if target == "" {
		target = snap.Target
	}
	if err := InitializeGoal(snap.WorkspaceDir, target, goal, current); err != nil {
		return tool.ToolCallResult{}, err
	}
	return goalToolResult(snap.WorkspaceDir, map[string]any{
		"status":       string(GoalStatusReady),
		"target":       target,
		"goal_path":    ".note/goal-" + target + "/goal.md",
		"current_path": ".note/goal-" + target + "/current.md",
	})
}

func (a *Agent) handleGoalUpdateCurrentTool(exec tool.ExecutionContext, args map[string]any) (tool.ToolCallResult, error) {
	sess, err := a.goalSessionFromExec(exec)
	if err != nil {
		return tool.ToolCallResult{}, err
	}
	_, snap, err := a.goalWorkspaceForSession(sess)
	if err != nil {
		return tool.ToolCallResult{}, err
	}
	if snap.Target == "" {
		return tool.ToolCallResult{}, fmt.Errorf("goal: 尚未确认目标简称，请先调用 %s", goalToolSetup)
	}
	content, _ := args["content"].(string)
	backup, err := UpdateCurrentGoal(snap.WorkspaceDir, snap.Target, content, time.Now())
	if err != nil {
		return tool.ToolCallResult{}, err
	}
	return goalToolResult(snap.WorkspaceDir, map[string]any{
		"status":      "updated",
		"path":        snap.CurrentPath,
		"backup_path": backup,
	})
}

func goalLatestUserConfirmsOverall(sess *session.Session) bool {
	if sess == nil {
		return false
	}
	last := sess.LastMessage()
	if last == nil || last.Role != "user" {
		return false
	}
	text := strings.ToLower(last.Content)
	for _, phrase := range []string{"确认", "同意", "修改整体目标", "更新整体目标", "改整体目标", "confirm", "approve"} {
		if strings.Contains(text, phrase) {
			return true
		}
	}
	return false
}

func (a *Agent) handleGoalUpdateOverallTool(exec tool.ExecutionContext, args map[string]any) (tool.ToolCallResult, error) {
	sess, err := a.goalSessionFromExec(exec)
	if err != nil {
		return tool.ToolCallResult{}, err
	}
	_, snap, err := a.goalWorkspaceForSession(sess)
	if err != nil {
		return tool.ToolCallResult{}, err
	}
	if snap.Target == "" {
		return tool.ToolCallResult{}, fmt.Errorf("goal: 尚未确认目标简称，请先调用 %s", goalToolSetup)
	}
	confirmed, _ := args["confirmed"].(bool)
	if !confirmed || !goalLatestUserConfirmsOverall(sess) {
		return tool.ToolCallResult{}, ErrGoalConfirmationRequired
	}
	content, _ := args["content"].(string)
	backup, err := UpdateOverallGoal(snap.WorkspaceDir, snap.Target, content, true, time.Now())
	if err != nil {
		return tool.ToolCallResult{}, err
	}
	return goalToolResult(snap.WorkspaceDir, map[string]any{
		"status":      "updated",
		"path":        snap.GoalPath,
		"backup_path": backup,
	})
}
