package agent

import (
	"strings"
	"time"

	"github.com/yurika0211/luckyagent-runtime/provider"
)

// ToolStatusSchemaQueued marks an unexecuted call, not a successful action.
// Preserve the original model receipt and require a separate, fresh call.
const ToolStatusSchemaQueued = "tool_schema_queued"

func toolObservation(exec executedToolCall) (started *time.Time, durationMS int64, status string) {
	if exec.schemaQueued {
		return nil, 0, ToolStatusSchemaQueued
	}
	// Duration is the wall clock from execute start to result, including
	// timeout, non-zero exit, and sandbox reject. Zero means the call was
	// not measured; do not invent a start time for that case.
	if exec.Duration > 0 {
		begin := time.Now().Add(-exec.Duration)
		started = &begin
		durationMS = exec.Duration.Milliseconds()
		if durationMS < 1 {
			durationMS = 1
		}
	}
	return started, durationMS, exec.observationStatus()
}

func (exec executedToolCall) observationStatus() string {
	if exec.schemaQueued {
		return ToolStatusSchemaQueued
	}
	if exec.terminalOutputRead && !exec.guardDenied {
		return "ok"
	}
	status := toolResultStatus(exec.Result)
	// A plain-language denial from a hook/guard has no Error: prefix.
	if exec.guardDenied && status == "ok" {
		status = "error"
	}
	return status
}

func toolResultFailed(result string) bool {
	switch toolResultStatus(result) {
	case "timeout", "sandbox", "error":
		return true
	default:
		return false
	}
}

func toolResultStatus(result string) string {
	text := strings.TrimSpace(result)
	switch {
	case strings.Contains(text, "command timed out"):
		return "timeout"
	case strings.Contains(text, "restricted path") || strings.Contains(text, "outside sandbox") || strings.Contains(text, "access denied"):
		return "sandbox"
	case strings.Contains(text, "password is required") || strings.Contains(text, "terminal is required"):
		return "sudo"
	case strings.Contains(text, "executable file not found") || strings.Contains(text, "not found in $PATH") || strings.Contains(text, "pdftotext"):
		return "missing"
	case strings.HasPrefix(text, "Error:") || strings.HasPrefix(text, "error:") || strings.Contains(text, "[exit code:"):
		return "error"
	default:
		return "ok"
	}
}

func observedToolMessage(runID string, exec executedToolCall, content string) provider.Message {
	started, durationMS, status := toolObservation(exec)
	name := exec.ToolCall.Name
	if exec.wireToolName != "" {
		name = exec.wireToolName
	}
	return provider.Message{
		Role:       "tool",
		Content:    content,
		ToolCallID: exec.ToolCall.ID,
		Name:       name,
		RunID:      runID,
		StartedAt:  started,
		DurationMS: durationMS,
		Status:     status,
	}
}
