package agent

import (
	"context"
	"errors"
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

// #603: a range under the token budget but over the transcript cap was sent
// in one call, and Transcript dropped its oldest lines. The boundary still
// claimed to cover message 0.
func TestCompactSummaryKeepsHeadWhenTranscriptExceedsCap(t *testing.T) {
	const head = "HEADGOAL-ZX91"
	a, sess, prov := compactBenefitHarness(t, head+" the user goal is to migrate /srv/app/head_only.go "+strings.Repeat("alpha beta gamma ", 100))
	prov.summary = compactSemanticSummary()
	compactLongHistory(sess)

	res, err := a.compactSessionWithProvider(context.Background(), sess, "manual", CompactSessionOptions{RetainRecentTurns: 1}, a.baseProviderSnapshot())
	if err != nil {
		t.Fatalf("compact: %v", err)
	}
	if res.FromMessage != 0 || res.ToMessage <= 2 {
		t.Fatalf("boundary [%d,%d) does not cover the history head", res.FromMessage, res.ToMessage)
	}
	covered := sess.GetMessages()[res.FromMessage:res.ToMessage]
	whole := compactTextOptions()
	whole.TranscriptBudget = math.MaxInt
	if n := utf8.RuneCountInString(compactlib.Transcript(toCompactMessages(covered), whole)); n <= compactlib.TranscriptMaxRunes {
		t.Fatalf("fixture renders %d runes; it must exceed the %d-rune cap", n, compactlib.TranscriptMaxRunes)
	}
	if tokens, budget := estimateProviderMessages(a.contextEst, covered), 128000-a.compactSettings().KeepTokens; tokens >= budget {
		t.Fatalf("fixture estimates %d tokens; it must stay under the %d-token budget", tokens, budget)
	}

	prov.mu.Lock()
	prompts := append([]string(nil), prov.prompts...)
	prov.mu.Unlock()
	if len(prompts) < 2 {
		t.Fatalf("over-cap range was summarized in %d call(s); want chunks", len(prompts))
	}
	seen := map[string]bool{}
	for i, prompt := range prompts {
		body := compactPromptTranscript(t, prompt)
		if n := utf8.RuneCountInString(body); n > compactlib.TranscriptMaxRunes {
			t.Errorf("prompt %d carries %d transcript runes, over the %d cap", i, n, compactlib.TranscriptMaxRunes)
		}
		if strings.Contains(body, "earlier transcript lines omitted") {
			t.Errorf("prompt %d was cut by Transcript", i)
		}
		for _, message := range covered {
			if content := strings.TrimSpace(message.Content); content != "" && strings.Contains(body, content) {
				seen[content] = true
			}
		}
	}
	for index, message := range covered {
		if content := strings.TrimSpace(message.Content); content != "" && !seen[content] {
			t.Errorf("covered message %d (%s) never reached the summarizer", index, truncate(content, 40))
		}
	}
}

// #603: with chunk fallback off the range cannot be split, so compaction must
// fail before any provider call instead of summarizing a cut transcript.
func TestCompactSummaryWithoutChunkFallbackRejectsOverCapTranscript(t *testing.T) {
	a, sess, prov := compactBenefitHarness(t, "HEADGOAL-ZX91 first request "+strings.Repeat("alpha beta gamma ", 100))
	prov.summary = compactSemanticSummary()
	if err := a.cfg.Set("context.compact_chunk_fallback", "false"); err != nil {
		t.Fatalf("set chunk fallback: %v", err)
	}
	if a.compactSettings().ChunkFallback {
		t.Fatal("chunk fallback is still enabled")
	}
	compactLongHistory(sess)
	before := len(sess.GetMessages())

	_, err := a.compactSessionWithProvider(context.Background(), sess, "manual", CompactSessionOptions{RetainRecentTurns: 1}, a.baseProviderSnapshot())
	if !errors.Is(err, compactlib.ErrTranscriptBudget) {
		t.Fatalf("err = %v, want ErrTranscriptBudget", err)
	}
	if calls := prov.calls.Load(); calls != 0 {
		t.Fatalf("summarizer was called %d time(s) for a range it could not see whole", calls)
	}
	after := sess.GetMessages()
	if len(after) != before {
		t.Fatalf("session changed from %d to %d messages after a failed compaction", before, len(after))
	}
	for _, message := range after {
		if session.IsCompactBoundary(message) {
			t.Fatal("failed compaction wrote a boundary")
		}
	}
}

// #603: one message longer than the cap is split into windows instead of
// losing its head; no prompt exceeds the cap. Sessions externalize very large
// bodies before a synchronous compaction, but precompute summarizes raw
// session messages, so this drives the range summarizer directly.
func TestCompactSummarySplitsMessageLongerThanTranscriptCap(t *testing.T) {
	const head, tail = "BIGHEAD-Q1", "BIGTAIL-Q1"
	big := head + " " + strings.Repeat("lorem ipsum dolor sit amet ", 2500) + tail
	if utf8.RuneCountInString(big) <= compactlib.TranscriptMaxRunes {
		t.Fatal("fixture message must exceed the transcript cap")
	}
	a, _, prov := compactBenefitHarness(t, "unused")
	prov.summary = compactSemanticSummary()
	messages := []provider.Message{{Role: "user", Content: big}, {Role: "assistant", Content: "ACK"}}

	_, _, _, err := a.summarizeCompactRange(context.Background(), messages, a.baseProviderSnapshot(), CompactSessionOptions{})
	if err != nil {
		t.Fatalf("summarize: %v", err)
	}
	prov.mu.Lock()
	prompts := append([]string(nil), prov.prompts...)
	prov.mu.Unlock()
	if len(prompts) < 2 {
		t.Fatalf("over-cap message was summarized in %d call(s); want windows", len(prompts))
	}
	var joined strings.Builder
	for i, prompt := range prompts {
		body := compactPromptTranscript(t, prompt)
		if n := utf8.RuneCountInString(body); n > compactlib.TranscriptMaxRunes {
			t.Errorf("prompt %d carries %d transcript runes, over the %d cap", i, n, compactlib.TranscriptMaxRunes)
		}
		if strings.Contains(body, "omitted") {
			t.Errorf("prompt %d was cut by Transcript", i)
		}
		joined.WriteString(body)
	}
	all := joined.String()
	for _, want := range []string{head, tail, "ACK"} {
		if !strings.Contains(all, want) {
			t.Errorf("summarizer never saw %q", want)
		}
	}
	// A window boundary may fall between two words of one sentence.
	if got, want := strings.Count(all, "lorem ipsum dolor sit amet"), 2500; got < want-len(prompts) {
		t.Errorf("summarizer saw %d of %d sentences", got, want)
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
