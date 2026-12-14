package agent

import "strings"

// transcriptToolLimit matches the compact engine's per-tool transcript cap.
const transcriptToolLimit = 220

// transcriptToolExcerpt is the TextOptions.CompressTool hook: the body of one
// tool message in a summarizer transcript. It keeps the file path, error
// head, or value that only appears part way through a long result instead of
// describing the result in one sentence.
func transcriptToolExcerpt(toolName, result string, budget int) string {
	if budget <= 0 {
		budget = transcriptToolLimit
	}
	trimmed := strings.TrimSpace(result)
	if trimmed == "" {
		return ""
	}
	compressed := compactToolResultAB(toolName, trimmed, "", budget, strings.HasPrefix(trimmed, "[Tool Error:"))
	if len([]rune(compressed)) > budget {
		// Identifier lines outrank the budget inside compressToolResultLines. The
		// engine still caps this message, so cut the middle here to keep both the
		// head and the tail rather than letting a positional cut take one end.
		compressed = truncateToolResultMiddle(compressed, budget)
	}
	return compressed
}

// transcriptToolSummary is the TextOptions.SummarizeTool hook for
// LocalSummary and RestoreAttachments, which use its result as the whole tool
// line. A one-line description would drop the path or error the next turn
// needs, so it returns the same excerpt as the transcript body.
//
// Transcript rendering must not receive this hook: tools v0.2.10 prints a
// SummarizeTool result as a header above the CompressTool body, so the same
// excerpt appeared twice. compactTextOptions leaves it unset.
func transcriptToolSummary(toolName, result string) string {
	return transcriptToolExcerpt(toolName, result, transcriptToolLimit)
}
