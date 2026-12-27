package agent

import (
	"strings"

	"github.com/yurika0211/lucky-agent/agent/textcall"
	"github.com/yurika0211/luckyagent-runtime/provider"
)

const (
	inlineThinkingOpen  = "<thinking>"
	inlineThinkingClose = "</thinking>"
)

// splitInlineThinking removes closed <thinking>…</thinking> blocks from
// assistant content. Inner text is joined in appearance order with newlines;
// blocks with blank inner text are dropped without contributing reasoning.
// An opening tag without a matching close stays in the body, as do tags inside
// fenced or inline code. Match is literal and case-sensitive; other tag names
// are ignored.
func splitInlineThinking(content string) (body string, reasoning string) {
	if !strings.Contains(content, inlineThinkingOpen) {
		return content, ""
	}
	var scan inlineThinkingScanner
	return scan.advance(content, true)
}

// inlineThinkingScanner is the single implementation of the split rule, usable
// one-shot (splitInlineThinking) or incrementally on a growing stream. Feeding
// the accumulated text in any chunking yields the same total output as one
// final pass, because output is only produced for text whose treatment can no
// longer change: a possible partial opening tag, an opening tag still waiting
// for its close, a backtick run or an unterminated inline code span at the end
// of the buffer are held back until resolved (or until final).
type inlineThinkingScanner struct {
	pos     int  // bytes of the accumulated text already resolved
	fence   int  // backtick count of the fenced code block open at pos, else 0
	thought bool // a non-blank thought has already been produced
}

// advance consumes full[s.pos:] and returns the newly resolved visible text and
// thought text. full must only ever grow between calls. With final set, held
// text is released as visible: unclosed tags stay as-is.
func (s *inlineThinkingScanner) advance(full string, final bool) (visible, thought string) {
	var vis, th strings.Builder
	addThought := func(t string) {
		if strings.TrimSpace(t) == "" {
			return
		}
		if s.thought {
			th.WriteByte('\n')
		}
		th.WriteString(t)
		s.thought = true
	}
	i := s.pos
scan:
	for i < len(full) {
		if s.fence > 0 {
			from := i
			for {
				start, n := nextBacktickRun(full, from)
				if start < 0 {
					vis.WriteString(full[i:])
					i = len(full)
					break scan
				}
				if start+n == len(full) && !final {
					vis.WriteString(full[i:start])
					i = start
					break scan
				}
				if n >= s.fence {
					closes, pending := s.fenceLine(full, start, n, final)
					if pending {
						vis.WriteString(full[i:start])
						i = start
						break scan
					}
					if closes {
						vis.WriteString(full[i : start+n])
						i = start + n
						s.fence = 0
						break
					}
				}
				from = start + n
			}
			continue
		}
		tick, _ := nextBacktickRun(full, i)
		tag := strings.Index(full[i:], inlineThinkingOpen)
		if tag >= 0 {
			tag += i
		}
		if tick < 0 && tag < 0 {
			end := len(full)
			if !final {
				end -= partialInlineThinkingOpen(full[i:])
			}
			vis.WriteString(full[i:end])
			i = end
			break
		}
		if tag >= 0 && (tick < 0 || tag < tick) {
			vis.WriteString(full[i:tag])
			inner := tag + len(inlineThinkingOpen)
			end := strings.Index(full[inner:], inlineThinkingClose)
			if end < 0 {
				if final {
					vis.WriteString(full[tag:])
					i = len(full)
				} else {
					i = tag
				}
				break
			}
			addThought(full[inner : inner+end])
			i = inner + end + len(inlineThinkingClose)
			continue
		}
		vis.WriteString(full[i:tick])
		_, n := nextBacktickRun(full, tick)
		if tick+n == len(full) && !final {
			i = tick
			break
		}
		if n >= 3 {
			opens, pending := s.fenceLine(full, tick, n, final)
			if pending {
				i = tick
				break
			}
			if opens {
				vis.WriteString(full[tick : tick+n])
				s.fence = n
				i = tick + n
				continue
			}
		}
		end, state := inlineCodeSpanEnd(full, tick+n, n, final)
		switch state {
		case spanClosed:
			vis.WriteString(full[tick:end])
			i = end
		case spanLiteral:
			vis.WriteString(full[tick : tick+n])
			i = tick + n
		default:
			i = tick
			break scan
		}
	}
	s.pos = i
	return vis.String(), th.String()
}

// fenceLine checks a candidate run of sufficient length. A fence may be
// indented by up to three spaces. A backtick in the info string disqualifies
// an opener, and a closer may be followed only by whitespace. Wait for the
// line ending before committing to a fence in a partial stream.
func (s *inlineThinkingScanner) fenceLine(full string, start, n int, final bool) (match, pending bool) {
	for i := start; i > 0 && full[i-1] != '\n'; i-- {
		if start-i >= 3 || full[i-1] != ' ' {
			return false, false
		}
	}
	line, _, ended := strings.Cut(full[start+n:], "\n")
	if s.fence == 0 {
		if strings.Contains(line, "`") {
			return false, false
		}
	} else if strings.Trim(line, " \t\r") != "" {
		return false, false
	}
	return ended || final, !ended && !final
}

// nextBacktickRun returns the start and length of the first run of backticks at
// or after from, or start -1 when there is none.
func nextBacktickRun(full string, from int) (start, n int) {
	k := strings.IndexByte(full[from:], '`')
	if k < 0 {
		return -1, 0
	}
	start = from + k
	n = 1
	for start+n < len(full) && full[start+n] == '`' {
		n++
	}
	return start, n
}

const (
	spanClosed = iota
	spanLiteral
	spanUndecided
)

// inlineCodeSpanEnd looks for the backtick run of exactly n that closes an
// inline code span opened just before from. A span never crosses a newline; an
// opener without a closer on its line is literal text. Undecided means more
// input could still close it.
func inlineCodeSpanEnd(full string, from, n int, final bool) (int, int) {
	for {
		k := strings.IndexAny(full[from:], "`\n")
		if k < 0 {
			if final {
				return 0, spanLiteral
			}
			return 0, spanUndecided
		}
		p := from + k
		if full[p] == '\n' {
			return 0, spanLiteral
		}
		_, m := nextBacktickRun(full, p)
		if p+m == len(full) && !final {
			return 0, spanUndecided
		}
		if m == n {
			return p + m, spanClosed
		}
		from = p + m
	}
}

// partialInlineThinkingOpen is the length of the longest proper prefix of the
// opening tag that ends s, i.e. the tail a later chunk may complete.
func partialInlineThinkingOpen(s string) int {
	for k := min(len(inlineThinkingOpen)-1, len(s)); k >= 1; k-- {
		if strings.HasSuffix(s, inlineThinkingOpen[:k]) {
			return k
		}
	}
	return 0
}

func inlineThinkingBody(content string) string {
	body, _ := splitInlineThinking(content)
	return body
}

// joinReasoning appends more to reasoning, separated by a newline.
func joinReasoning(reasoning, more string) string {
	if reasoning == "" {
		return more
	}
	if more == "" {
		return reasoning
	}
	return reasoning + "\n" + more
}

// inlineReasoningEvent is the reasoning event text for inline thought that
// follows already-emitted channel reasoning, matching detachInlineThinking.
func inlineReasoningEvent(channelReasoning, inline string) string {
	if inline == "" {
		return ""
	}
	return joinReasoning(channelReasoning, inline)[len(channelReasoning):]
}

// emitDurableVisibleContent forwards a non-native durable reply without closed
// thinking tags. Native streaming already emitted its own chunks.
func emitDurableVisibleContent(cfg LoopConfig, resp *provider.Response) {
	if resp == nil || resp.Content == "" {
		return
	}
	visible, inline := splitInlineThinking(resp.Content)
	if inline != "" {
		emitForeground(cfg, ChatEvent{Type: ChatEventReasoningContent, Content: inlineReasoningEvent(resp.ReasoningContent, inline)})
	}
	if visible != "" {
		emitForeground(cfg, ChatEvent{Type: ChatEventContent, Content: visible})
	}
}

// detachInlineThinking moves closed inline thinking blocks out of the visible
// body and appends them to existing reasoning. Unclosed tags stay in content.
func detachInlineThinking(content, reasoning string) (string, string) {
	body, inline := splitInlineThinking(content)
	if body == content {
		return content, reasoning
	}
	return body, joinReasoning(reasoning, inline)
}

// inlineThinkingStream filters provider content chunks as they arrive: closed
// thinking blocks never reach content events (their text is returned for a
// reasoning event instead) and unclosed or still-ambiguous tag text is held
// back until it resolves or the stream ends.
type inlineThinkingStream struct {
	scan    inlineThinkingScanner
	visible strings.Builder
	sent    int // bytes of visible already released to content events
}

// feed advances the filter with the accumulated raw content and returns newly
// closed thought text, prefixed with a newline when it follows channel
// reasoning already seen. Pass final once the provider stream is complete.
func (s *inlineThinkingStream) feed(raw string, final bool, channelReasoning string) string {
	had := s.scan.thought
	vis, thought := s.scan.advance(raw, final)
	s.visible.WriteString(vis)
	if thought != "" && !had && channelReasoning != "" {
		thought = "\n" + thought
	}
	return thought
}

// release returns the visible text not yet sent, unless the text-tool-call
// holding rule says it may still turn into a tool call.
func (s *inlineThinkingStream) release() string {
	full := s.visible.String()
	pending := full[s.sent:]
	if pending == "" || textcall.ShouldHoldStream(full) || textcall.ShouldHoldStream(pending) {
		return ""
	}
	s.sent = len(full)
	return pending
}

// unsent returns the visible text not yet sent without marking it sent.
func (s *inlineThinkingStream) unsent() string {
	return s.visible.String()[s.sent:]
}
