package agent

import (
	"crypto/sha256"
	"regexp"
	"strings"
	"sync"
	"unicode"
)

// One original plus at most three independent predicates fits one worker batch.
// Cache offsets only, never an authorization decision, result set or plaintext.
const maxIntentQueries = 4

type querySpan struct{ start, end int }
type retrievalPlanner struct {
	mu    sync.Mutex
	plans map[[32]byte][]querySpan
}

func (p *retrievalPlanner) queries(q string) []string {
	queries := []string{q}
	if p == nil || len(q) > 768 {
		return queries
	}
	key := sha256.Sum256([]byte(q))
	p.mu.Lock()
	defer p.mu.Unlock()
	spans, ok := p.plans[key]
	if !ok {
		spans = intentSpans(q)
		if p.plans == nil || len(p.plans) >= 128 {
			p.plans = make(map[[32]byte][]querySpan)
		}
		p.plans[key] = spans
	}
	for _, s := range spans {
		queries = append(queries, q[s.start:s.end])
	}
	return queries
}

// Protect names, code and URLs before looking for clause boundaries. Match on
// a byte-aligned mask and slice the original to preserve spelling and case.
var protectedPhrase = regexp.MustCompile("(?i)https?://[^\\s]+|\x60[^\x60]*\x60|\"[^\"]*\"|“[^”]*”|「[^」]*」|『[^』]*』|《[^》]*》|\\([^)]*\\)|（[^）]*）")
var intentBoundary = regexp.MustCompile(`(?i)[?？!！;；。\n]+|[.,，、]\s+|\s+(?:and(?: then| also)?|then|also|plus)\s+|[，、,]|然后|接着|再帮我|同时|并且|还要|另外|それから|そして|あとは|続いて|(?:何時|いつ|どこ|几点|什么时候)(?:ですか|なの|吗)?`)

const englishIntent = `(?:who|what|when|where|why|how|which|check|find|show|list|look up|book|reserve|buy|send|summarize|translate|compare|track|read|write|search|forecast|schedule|remind|fetch|open|create|cancel|use)`

var intentCue = regexp.MustCompile(`(?i)\b` + englishIntent + `\b|几点|何时|什么时候|哪里|在哪|多久|多少|怎么|如何|什么|谁|(?:吗|呢)$|查|预订|预定|订票|订一|买|提醒|总结|翻译|打开|读取|发送|搜索|对比|安排|何時|いつ|どこ|いくら|ですか|たい|教えて|調べ|確認|予約して|探して|見せて|ください`)
var englishConnector = regexp.MustCompile(`(?i)^\s+(?:and|then|also|plus)\b`)
var englishPredicate = regexp.MustCompile(`(?i)^(?:(?:please|can you|could you|help me|i want to)\s+)?` + englishIntent + `\b`)
var endQuestion = regexp.MustCompile(`^(何時|いつ|どこ|几点|什么时候)`)

func intentSpans(q string) []querySpan {
	masked := protectedPhrase.ReplaceAllStringFunc(q, func(s string) string { return strings.Repeat("_", len(s)) })
	var spans []querySpan
	add := func(lo, hi int) bool {
		sub := strings.TrimSpace(masked[lo:hi])
		if !intentCue.MatchString(sub) {
			return false
		}
		lo += len(masked[lo:hi]) - len(strings.TrimLeftFunc(masked[lo:hi], unicode.IsSpace))
		hi = lo + len(sub)
		for _, prev := range spans {
			if strings.EqualFold(q[lo:hi], q[prev.start:prev.end]) {
				return true
			}
		}
		spans = append(spans, querySpan{lo, hi})
		return true
	}
	start := 0
	for _, b := range intentBoundary.FindAllStringIndex(masked, -1) {
		left, right := b[0], b[1]
		boundary, rest := masked[left:right], masked[right:]
		if englishConnector.MatchString(boundary) && !englishPredicate.MatchString(rest) {
			continue
		}
		if endQuestion.MatchString(boundary) {
			// A predicate ending can itself mark an unpunctuated boundary. Avoid
			// splitting a leading interrogative or its following particle.
			prefix := strings.TrimSpace(masked[start:left])
			if prefix == "" {
				continue
			}
			// With no separator, require the subject to recur. This keeps a
			// question followed by a particle or a dependent verb intact.
			if rest != "" && strings.TrimSpace(rest) == rest {
				name, _, _ := strings.Cut(prefix, "の")
				if len([]rune(name)) < 2 || !strings.HasPrefix(rest, name) {
					continue
				}
			}
			if rest == "" {
				continue
			}
			left = right
		}
		if add(start, left) || strings.TrimSpace(masked[start:left]) == "" {
			start = right
		}
		if len(spans) == maxIntentQueries-1 {
			break
		}
	}
	if len(spans) < maxIntentQueries-1 {
		add(start, len(masked))
	}
	if len(spans) < 2 {
		return nil
	}
	return spans
}

// Interleave the strongest distinct hit for each intent before taking any
// second hits. Skip already covered IDs without spending another result slot.
func coverIntents(groups [][]string, limit int, priority ...string) []string {
	var out []string
	seen := map[string]bool{}
	for _, id := range priority {
		if !seen[id] && len(out) < limit {
			seen[id] = true
			out = append(out, id)
		}
	}
	for len(out) < limit {
		before := len(out)
		for i, g := range groups {
			for len(g) > 0 && seen[g[0]] {
				g = g[1:]
			}
			if len(g) == 0 {
				groups[i] = nil
				continue
			}
			seen[g[0]] = true
			out = append(out, g[0])
			groups[i] = g[1:]
			if len(out) == limit {
				return out
			}
		}
		if len(out) == before {
			break
		}
	}
	return out
}
