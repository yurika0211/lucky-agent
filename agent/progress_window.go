package agent

import (
	"fmt"
	"slices"
	"strings"

	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/session"
	"github.com/yurika0211/luckyagent-tools/autonomy"
)

// Keep a short, turn-local history. A changed call ID, argument, order or
// narration is not a new observation. Never retain another copy of tool output.
type evidenceWindow struct {
	Recent []string `json:"recent,omitempty"`
	Stale  int      `json:"stale,omitempty"`
	Review bool     `json:"review,omitempty"`
	Read   bool     `json:"read,omitempty"`
	Novel  bool     `json:"novel,omitempty"`
}

func (p evidenceWindow) clone() evidenceWindow {
	p.Recent = slices.Clone(p.Recent)
	return p
}

func (c LoopConfig) evidenceLimit() int {
	if c.NoProgressWindow != 0 {
		return c.NoProgressWindow
	}
	// A legacy per-signature ceiling may be as high as the entire run budget.
	return min(8, max(4, c.ToolOnlyIterationLimit))
}

const progressGap = "重复检查没有取得新证据，剩余验收项和交付物未核验。已保留现有结果。后续需先确认待完成操作的状态，再换用其他证据来源。"

// Only successful observations age the window. Do not infer a stalled job
// from identical write acknowledgments, approval failures or shell output.
func (p *evidenceWindow) observe(a *Agent, call provider.ToolCall, output string) {
	if toolResultStatus(output) != "ok" {
		return
	}
	read := call.Name == "skill_read" || isExplorationTool(call) || a.durableRepeatCanConverge(call.Name, nil)
	p.Read = p.Read || read
	digest := durableResultDigest(call.Name + "\x00" + strings.TrimSpace(output))
	if slices.Contains(p.Recent, digest) {
		return
	}
	p.Novel = true
	const capacity = 64
	if len(p.Recent) >= capacity {
		p.Recent = p.Recent[len(p.Recent)-capacity+1:]
	}
	p.Recent = append(p.Recent, digest)
}

// One decision per complete tool batch. A review is part of the normal
// budget. Only a new observation earns another review in this turn.
func (p *evidenceWindow) finishBatch(limit int) (stop bool) {
	read, novel := p.Read, p.Novel
	p.Read, p.Novel = false, false
	if novel {
		p.Stale, p.Review = 0, false
		return false
	}
	if p.Review {
		return true
	}
	if !read || limit < 1 {
		return false
	}
	p.Stale++
	p.Review = p.Stale >= limit
	return false
}

func (p *evidenceWindow) batch(a *Agent, executed []executedToolCall, limit int) bool {
	if limit < 1 {
		return false
	}
	for _, r := range executed {
		p.observe(a, r.ToolCall, r.Result)
	}
	return p.finishBatch(limit)
}

func (p *evidenceWindow) prompt(messages []provider.Message, remaining int) []provider.Message {
	if !p.Review {
		return messages
	}
	return append(messages, provider.Message{Role: "user", Content: fmt.Sprintf("[progress review] %d consecutive tool batches added no new evidence. At most %d loop steps remain in this slice, including this request. Check the original acceptance items against actual results. Identify gaps and use one different source, a changed cursor, or a verifiable artifact check. Never replay a completed write. If blocked, state what is unverified and which prerequisite is missing. A plan or pending operation does not prove delivery.", p.Stale, max(0, remaining))})
}

func (a *Agent) checkStreamProgress(s *streamConvergenceState, events chan<- ChatEvent, sess *session.Session, input UserTurnInput, executed []executedToolCall, messages *[]provider.Message, remaining int) bool {
	if s.hasPendingDelegateTasks() {
		return false
	}
	if s.progress.batch(a, executed, s.progressLimit) || s.progress.Review && remaining <= 1 {
		a.finishProgressGap(events, sess, input, s)
		return true
	}
	*messages = s.progress.prompt(*messages, remaining-1)
	return false
}

func (a *Agent) finishProgressGap(events chan<- ChatEvent, sess *session.Session, input UserTurnInput, s *streamConvergenceState) {
	events <- ChatEvent{Type: ChatEventContent, Content: progressGap}
	a.finalizeStreamWithState(events, sess, input, progressGap, s)
}

func (cp *durableCheckpoint) blockForProgress(save func() error) error {
	// An explicit resume may bring new prerequisites. Keep prior evidence,
	// but do not place the same blocked attempt back on the automatic queue.
	cp.Progress.Stale, cp.Progress.Review = 0, false
	if err := save(); err != nil {
		return err
	}
	return fmt.Errorf("%w: %s", autonomy.ErrBlocked, progressGap)
}

// The existing signature and failure limits apply before execution. A search
// synthesis handles the batch without ending the turn.
func (loopState *loopRuntimeState) checkRepeatedBatch(resp *provider.Response, loopCfg LoopConfig) (synthesize bool, reason string) {
	repeatedSigs := make([]string, 0, len(resp.ToolCalls))
	allRepeated := true
	failureStopped := false
	for _, tc := range resp.ToolCalls {
		sig := toolCallSignature(tc.Name, tc.Arguments)
		repeatedSigs = append(repeatedSigs, sig)
		if loopState.failureRepeated(tc.Name, tc.Arguments) {
			failureStopped = true
			continue
		}
		loopState.toolCallRepeatCount[sig]++
		if key := normalizedToolTarget(tc.Name, tc.Arguments); key != "" {
			loopState.toolURLRepeatCount[key]++
		}
		if loopState.toolCallRepeatCount[sig] >= loopCfg.RepeatToolCallLimit {
			continue
		}
		allRepeated = false
	}
	if failureStopped && (strings.TrimSpace(resp.Content) == "" || loopState.consecutiveToolOnlyIters >= loopCfg.ToolOnlyIterationLimit) {
		return false, formatRepeatedToolStop(repeatedSigs, loopState.toolCallLastResult)
	}
	if allRepeated && (strings.TrimSpace(resp.Content) == "" || loopState.consecutiveToolOnlyIters >= loopCfg.ToolOnlyIterationLimit) {
		if !loopState.forceSearchSynthesis && loopState.successfulSearchEvidence > 0 {
			loopState.forceSearchSynthesis = true
			return true, ""
		}
		return false, formatRepeatedToolStop(repeatedSigs, loopState.toolCallLastResult)
	}

	return false, ""
}

func (loopState *loopRuntimeState) rememberBatchResult(tcLog toolCallLog) {
	sig := toolCallSignature(tcLog.Name, tcLog.Arguments)
	if previous, seen := loopState.toolCallLastResult[sig]; !seen || previous != tcLog.Result {
		loopState.toolCallRepeatCount[sig] = 0
	}
	loopState.toolCallLastResult[sig] = tcLog.Result
	if key := normalizedToolTarget(tcLog.Name, tcLog.Arguments); key != "" {
		loopState.toolURLLastResult[key] = tcLog.Result
	}
	loopState.noteFailureRepeat(tcLog.Name, tcLog.Result)

}
