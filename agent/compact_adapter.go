package agent

import (
	compactpkg "github.com/yurika0211/lucky-agent/agent/compact"
	"github.com/yurika0211/luckyagent-runtime/contextx"
	"github.com/yurika0211/luckyagent-runtime/provider"
	compactlib "github.com/yurika0211/luckyagent-tools/compact"
)

const compactSummaryTimeout = compactpkg.SummaryTimeout

func toCompactMessages(messages []provider.Message) []compactlib.Message {
	return compactpkg.Messages(messages)
}

func compactEstimator(est *contextx.TokenEstimator) compactlib.Estimator {
	return compactpkg.Estimator(est)
}

// compactTextOptions renders summarizer transcripts and merges segments. A
// tool result is printed once, as the CompressTool body. There is no
// SummarizeTool header: tools v0.2.10 prints that header above the body, and
// both carried the same excerpt.
func compactTextOptions() compactlib.TextOptions {
	opts := compactpkg.TextOptions(nil)
	opts.CompressTool = transcriptToolExcerpt
	return opts
}

// compactToolLineOptions is for LocalSummary and RestoreAttachments. Those
// use the SummarizeTool result as the whole tool line, not as a header, so the
// excerpt is supplied there.
func compactToolLineOptions() compactlib.TextOptions {
	opts := compactTextOptions()
	opts.SummarizeTool = transcriptToolSummary
	return opts
}
