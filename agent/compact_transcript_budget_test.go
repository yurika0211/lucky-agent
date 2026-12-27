package agent

import (
	"context"
	"errors"
	"fmt"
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

func assertCompactTranscriptCoverage(t *testing.T, prompts []string, messages []provider.Message) {
	t.Helper()
	var transcript strings.Builder
	var segments, merges int
	for _, prompt := range prompts {
		if strings.Contains(prompt, "Segment summaries:\n") {
			merges++
			continue
		}
		body := compactPromptTranscript(t, prompt)
		if n := utf8.RuneCountInString(body); n > compactTranscriptLimit() || !utf8.ValidString(body) {
			t.Fatalf("invalid transcript segment, %d runes", n)
		}
		segments++
		transcript.WriteString(body)
	}
	want := renderCompactTranscript(messages)
	if transcript.String() != want {
		t.Fatalf("summarizer saw %d of %d rendered runes in %d segments", utf8.RuneCountInString(transcript.String()), utf8.RuneCountInString(want), segments)
	}
	if segments < 2 || merges == 0 {
		t.Fatalf("expected multiple segments and a merge, got %d/%d", segments, merges)
	}
}

func TestCompactSummaryCoversEntireOverCapTranscript(t *testing.T) {
	a, sess, prov := compactBenefitHarness(t, "HEADGOAL-ZX91 migrate "+strings.Repeat("alpha beta gamma ", 100))
	prov.summary = compactSemanticSummary()
	compactLongHistory(sess)
	res, err := a.CompactSessionWithOptions(t.Context(), sess, "manual", CompactSessionOptions{RetainRecentTurns: 1})
	if err != nil {
		t.Fatal(err)
	}
	if res.FromMessage != 0 || res.ToMessage != 82 || res.RetainedMessages != 2 {
		t.Fatalf("unexpected boundary [%d,%d), retained %d", res.FromMessage, res.ToMessage, res.RetainedMessages)
	}
	assertCompactTranscriptCoverage(t, prov.prompts, sess.GetMessages()[:res.ToMessage])
	if res.SummaryCalls != len(prov.prompts) || res.SummarySource != "llm-mapreduce" {
		t.Fatalf("calls=%d, source=%q", res.SummaryCalls, res.SummarySource)
	}
}

func TestCompactSummaryRejectsOverCapWhenChunkingDisabled(t *testing.T) {
	a, sess, prov := compactBenefitHarness(t, "first request")
	prov.summary = compactSemanticSummary()
	if err := a.cfg.Set("context.compact_chunk_fallback", "false"); err != nil {
		t.Fatal(err)
	}
	compactLongHistory(sess)
	before := sess.MessageCount()
	_, err := a.CompactSessionWithOptions(t.Context(), sess, "manual", CompactSessionOptions{RetainRecentTurns: 1})
	if !errors.Is(err, compactlib.ErrTranscriptBudget) || prov.calls.Load() != 0 || before != sess.MessageCount() {
		t.Fatalf("err=%v calls=%d messages=%d, want rejection before any call or boundary", err, prov.calls.Load(), sess.MessageCount())
	}
	cfg := a.cfg.Get()
	cfg.Context.AutoCompact = true
	cfg.Context.AutoCompactMinMessages = 1
	cfg.Context.AutoCompactThreshold = 0.01
	cfg.Context.AutoCompactTargetRatio = 0.009
	cfg.Context.AutoCompactRetainTurns = 1
	a.cfg.SetConfig(cfg)
	if !a.shouldAutoCompactSession(sess, "continue", false) {
		t.Fatal("automatic coverage guard was not exercised")
	}
	a.maybeAutoCompactSessionWithProvider(t.Context(), sess, "continue", false, a.baseProviderSnapshot(), nil)
	if prov.calls.Load() != 0 || sess.MessageCount() != before {
		t.Fatal("auto fell through to a partial or forced local boundary")
	}
}

func TestCompactSummaryRetriesOnlyFailedSegment(t *testing.T) {
	a, _, _ := compactBenefitHarness(t, "unused")
	messages := []provider.Message{{Role: "user", Content: "HEADGOAL " + strings.Repeat("文", compactTranscriptLimit()) + " TAILGOAL"}}
	var head, tail, merge int
	snap := a.baseProviderSnapshot()
	snap.provider = &durableScriptProvider{chat: func(_ context.Context, request []provider.Message) (*provider.Response, error) {
		prompt := request[len(request)-1].Content
		var marker string
		switch {
		case strings.Contains(prompt, "Segment summaries:\n"):
			merge++
			if !strings.Contains(prompt, "HEADGOAL") || !strings.Contains(prompt, "TAILGOAL") {
				t.Fatal("merge did not receive both segments")
			}
			marker = "HEADGOAL TAILGOAL"
		case strings.Contains(prompt, "HEADGOAL"):
			head++
			marker = "HEADGOAL"
		case strings.Contains(prompt, "TAILGOAL"):
			tail++
			if tail == 1 {
				return nil, context.DeadlineExceeded
			}
			marker = "TAILGOAL"
		default:
			t.Fatal("unexpected segment")
		}
		return &provider.Response{Content: strings.Replace(compactSemanticSummary(), "None.", marker, 1)}, nil
	}}
	text, _, source, err := a.summarizeCompactRange(t.Context(), messages, snap, CompactSessionOptions{})
	if err != nil || source != "llm-mapreduce" || !strings.Contains(text, "HEADGOAL TAILGOAL") || head != 1 || tail != 2 || merge != 1 {
		t.Fatalf("source=%q err=%v calls head=%d tail=%d merge=%d", source, err, head, tail, merge)
	}
}

func TestCompactPrecomputeCoversOversizedMessage(t *testing.T) {
	a, sess, prov := compactBenefitHarness(t, "unused")
	prov.summary = compactSemanticSummary()
	big := "BIGHEAD-Q1 " + strings.Repeat("甲乙丙移植测试 ", 7000) + "BIGTAIL-Q1"
	messages := []provider.Message{{Role: "user", Content: big}, {Role: "assistant", Content: "ACK"}}
	a.recordMeasuredPromptUsage(sess.ID, nil)
	a.maybeStartCompactPrecompute(t.Context(), sess.ID, compactAnchor(messages), 127000, 128000, messages, a.baseProviderSnapshot())
	a.waitPrecompute(sess.ID)
	assertCompactTranscriptCoverage(t, prov.prompts, messages)
	if job := precomputedJobOf(a, sess.ID); job == nil || !job.ready || job.source != "llm-mapreduce" {
		t.Fatal("complete precomputed range was not published")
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
