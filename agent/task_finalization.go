package agent

import (
	"fmt"
	"strings"

	taskstore "github.com/yurika0211/luckyagent-tools/task"
)

// runningTaskNoticePrefix starts the notice below. The request-profile
// classifier reads it to tell an unfinished turn from a final answer.
const runningTaskNoticePrefix = "Pending multi-agent work remains:"

func (a *Agent) appendRunningTaskNotice(response string) string {
	if a == nil || a.taskStore == nil {
		return response
	}
	tasks := a.runningUnifiedTasks(4)
	if len(tasks) == 0 {
		return response
	}
	ids := make([]string, 0, len(tasks))
	for _, task := range tasks {
		ids = append(ids, task.ID)
	}
	note := fmt.Sprintf(runningTaskNoticePrefix+" %s. Use subagent action=wait with these IDs to collect terminal results before finalizing, or action=status/list to inspect progress.", strings.Join(ids, ", "))
	response = strings.TrimSpace(response)
	if response == "" {
		return note
	}
	if strings.Contains(response, note) {
		return response
	}
	return response + "\n\n" + note
}

func (a *Agent) runningUnifiedTasks(limit int) []taskstore.Record {
	if a == nil || a.taskStore == nil {
		return nil
	}
	if limit <= 0 {
		limit = 4
	}
	var out []taskstore.Record
	for _, status := range []taskstore.Status{taskstore.StatusRunning, taskstore.StatusPending} {
		records, err := a.taskStore.List(taskstore.ListFilter{Status: status, Limit: limit})
		if err != nil {
			continue
		}
		out = append(out, records...)
		if len(out) >= limit {
			return out[:limit]
		}
	}
	return out
}
