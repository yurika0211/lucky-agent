package agent

import (
	"context"
	"fmt"
	"math"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/session"
	compactlib "github.com/yurika0211/luckyagent-tools/compact"
)

// compactPromptTranscript returns the conversation body of one segment prompt.
func compactPromptTranscript(t *testing.T, prompt string) string {
	t.Helper()
	const marker = "Conversation:\n"
	index := strings.Index(prompt, marker)
	if index < 0 {
		t.Fatalf("not a segment prompt: %s", truncate(prompt, 120))
	}
	return prompt[index+len(marker):]
}

// compactLongHistory is 40 prose turns after the harness's first exchange. It
// is far below the 128k token budget but renders well past the 48000-rune
// transcript cap.
func compactLongHistory(sess *session.Session) {
	for i := 0; i < 40; i++ {
		sess.AddMessage("user", fmt.Sprintf("turn-%d %s", i, strings.Repeat(fmt.Sprintf("word%d ", i), 300)))
		sess.AddMessage("assistant", fmt.Sprintf("reply-%d %s", i, strings.Repeat("ok done ", 120)))
	}
	sess.AddMessage("user", "latest small turn")
	sess.AddMessage("assistant", "latest ack")
}

// Chunking was removed: a range over the transcript cap is summarized in one
// call, and Transcript trims its oldest lines to fit. The boundary still covers
// the whole range, and the newest lines reach the summarizer.
func TestCompactSummaryTrimsOverCapTranscriptToOneCall(t *testing.T) {
	const head = "HEADGOAL-ZX91"
	a, sess, prov := compactBenefitHarness(t, head+" the user goal is to migrate /srv/app/head_only.go "+strings.Repeat("alpha beta gamma ", 100))
	prov.summary = compactSemanticSummary()
	compactLongHistory(sess)

	res, err := a.compactSessionWithProvider(context.Background(), sess, "manual", CompactSessionOptions{RetainRecentTurns: 1}, a.baseProviderSnapshot())
	if err != nil {
		t.Fatalf("compact: %v", err)
	}
	if res.FromMessage != 0 || res.ToMessage <= 2 {
		t.Fatalf("boundary [%d,%d) does not cover the history", res.FromMessage, res.ToMessage)
	}
	covered := sess.GetMessages()[res.FromMessage:res.ToMessage]
	whole := compactTextOptions()
	whole.TranscriptBudget = math.MaxInt
	if n := utf8.RuneCountInString(compactlib.Transcript(toCompactMessages(covered), whole)); n <= compactlib.TranscriptMaxRunes {
		t.Fatalf("fixture renders %d runes; it must exceed the %d-rune cap", n, compactlib.TranscriptMaxRunes)
	}

	prov.mu.Lock()
	prompts := append([]string(nil), prov.prompts...)
	prov.mu.Unlock()
	if len(prompts) != 1 {
		t.Fatalf("over-cap range was summarized in %d call(s); want exactly 1", len(prompts))
	}
	body := compactPromptTranscript(t, prompts[0])
	if n := utf8.RuneCountInString(body); n > compactlib.TranscriptMaxRunes {
		t.Fatalf("prompt carries %d transcript runes, over the %d cap", n, compactlib.TranscriptMaxRunes)
	}
	// Trimming drops the oldest lines and keeps the newest of the range.
	if newest := strings.TrimSpace(covered[len(covered)-1].Content); newest != "" && !strings.Contains(body, newest) {
		t.Errorf("newest covered content was dropped from the single call")
	}
}

// Chunking was removed, so the compact_chunk_fallback switch no longer rejects
// an over-cap range. Such a range is trimmed to its newest lines, summarized in
// one call, and a boundary is still written.
func TestCompactSummaryOverCapTranscriptCompactsInOneCall(t *testing.T) {
	a, sess, prov := compactBenefitHarness(t, "HEADGOAL-ZX91 first request "+strings.Repeat("alpha beta gamma ", 100))
	prov.summary = compactSemanticSummary()
	if err := a.cfg.Set("context.compact_chunk_fallback", "false"); err != nil {
		t.Fatalf("set chunk fallback: %v", err)
	}
	compactLongHistory(sess)

	res, err := a.compactSessionWithProvider(context.Background(), sess, "manual", CompactSessionOptions{RetainRecentTurns: 1}, a.baseProviderSnapshot())
	if err != nil {
		t.Fatalf("compact: %v", err)
	}
	if res.FromMessage != 0 || res.ToMessage <= 2 {
		t.Fatalf("boundary [%d,%d) does not cover the history", res.FromMessage, res.ToMessage)
	}
	foundBoundary := false
	for _, message := range sess.GetMessages() {
		if session.IsCompactBoundary(message) {
			foundBoundary = true
		}
	}
	if !foundBoundary {
		t.Fatal("compaction wrote no boundary")
	}
}

// Chunking was removed: one message longer than the cap is trimmed to its newest
// lines and summarized in one call instead of being split into windows. The
// single prompt stays within the cap and keeps the trailing content. Sessions
// externalize very large bodies before a synchronous compaction, but precompute
// summarizes raw session messages, so this drives the range summarizer directly.
func TestCompactSummaryTrimsMessageLongerThanTranscriptCap(t *testing.T) {
	const head, tail = "BIGHEAD-Q1", "BIGTAIL-Q1"
	big := head + " " + strings.Repeat("lorem ipsum dolor sit amet ", 2500) + tail
	if utf8.RuneCountInString(big) <= compactlib.TranscriptMaxRunes {
		t.Fatal("fixture message must exceed the transcript cap")
	}
	a, _, prov := compactBenefitHarness(t, "unused")
	prov.summary = compactSemanticSummary()
	messages := []provider.Message{{Role: "user", Content: big}, {Role: "assistant", Content: "ACK"}}

	_, _, source, err := a.summarizeCompactRange(context.Background(), messages, a.baseProviderSnapshot(), CompactSessionOptions{})
	if err != nil {
		t.Fatalf("summarize: %v", err)
	}
	if source != "llm" {
		t.Fatalf("source = %q, want llm", source)
	}
	prov.mu.Lock()
	prompts := append([]string(nil), prov.prompts...)
	prov.mu.Unlock()
	if len(prompts) != 1 {
		t.Fatalf("over-cap message was summarized in %d call(s); want exactly 1", len(prompts))
	}
	body := compactPromptTranscript(t, prompts[0])
	if n := utf8.RuneCountInString(body); n > compactlib.TranscriptMaxRunes {
		t.Fatalf("prompt carries %d transcript runes, over the %d cap", n, compactlib.TranscriptMaxRunes)
	}
	// Trimming keeps the newest lines: the trailing ACK survives.
	if !strings.Contains(body, "ACK") {
		t.Errorf("newest content ACK was dropped from the single call")
	}
}

// #603: tools v0.2.10 prints a SummarizeTool result as a header above the
// tool body. Returning the excerpt from that hook printed every tool result
// twice; the excerpt must appear once and keep its error and path evidence.
func TestCompactTranscriptRendersToolResultOnce(t *testing.T) {
	short := toCompactMessages([]provider.Message{
		{Role: "user", Content: "run tests"},
		{Role: "tool", Name: "terminal", Content: "FAIL /srv/pkg/widget_test.go:42 expected 3 got 4\nexit status 1"},
	})
	out := compactlib.Transcript(short, compactTextOptions())
	if n := strings.Count(out, "/srv/pkg/widget_test.go:42"); n != 1 {
		t.Fatalf("tool body rendered %d times:\n%s", n, out)
	}

	long := strings.Join([]string{
		"[Tool Error: terminal exited with status 2]",
		strings.Repeat("loading...\n", 60),
		"config: /srv/lucky/config.example.json",
		"error: module not found: example.com/x@v9",
		strings.Repeat("nothing here\n", 60),
	}, "\n")
	out = compactlib.Transcript(toCompactMessages([]provider.Message{
		{Role: "user", Content: "build"},
		{Role: "tool", Name: "terminal", Content: long},
	}), compactTextOptions())
	for _, want := range []string{"[Tool Error: terminal exited with status 2]", "/srv/lucky/config.example.json", "error: module not found"} {
		if n := strings.Count(out, want); n != 1 {
			t.Fatalf("%q rendered %d times:\n%s", want, n, out)
		}
	}
	if strings.Contains(out, "loading...") {
		t.Fatalf("redundant lines survived the tool budget:\n%s", out)
	}
}
