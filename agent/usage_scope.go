package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"

	"github.com/yurika0211/luckyagent-runtime/metrics"
	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/session"
)

// UsageScope describes what a provider counter covers. Counting units are
// identified by execution identity, never by the model or token amounts.
type UsageScope string

const (
	UsageUnknown     UsageScope = "unknown"
	UsageRound       UsageScope = "round_delta"
	UsageRun         UsageScope = "run_total"
	UsageIndependent UsageScope = "independent"
	runKeyPrefix                = "run-v1-"
)

// UsageSample joins the history, stream and ledger views without exporting a
// session ID, tool arguments or text. An empty Key cannot be reconciled.
type UsageSample struct {
	Scope      UsageScope           `json:"scope"`
	Key        string               `json:"key,omitempty"`
	Part       string               `json:"part,omitempty"`
	Tokens     *provider.TokenUsage `json:"tokens,omitempty"`
	Incomplete bool                 `json:"incomplete,omitempty"`
}

func usageKey(prefix, sessionID, id string) string {
	if strings.TrimSpace(id) == "" {
		return ""
	}
	raw, _ := json.Marshal([2]string{sessionID, id})
	sum := sha256.Sum256(raw)
	return prefix + hex.EncodeToString(sum[:16])
}

// AssistantUsage distinguishes a model step from its turn summary. Legacy
// assistants have no run identity. Leave those visible but unassigned.
func AssistantUsage(sessionID string, m provider.Message) UsageSample {
	s := UsageSample{Scope: UsageUnknown, Tokens: assistantUsage(m.Usage), Incomplete: m.Usage == nil}
	if m.Role != "assistant" || m.RunID == "" {
		return s
	}
	s.Key = usageKey(runKeyPrefix, sessionID, m.RunID)
	s.Scope = UsageRun
	if len(m.ToolCalls) > 0 {
		s.Scope = UsageRound
		s.Part = usageKey("step-", s.Key, m.ToolCalls[0].ID)
	}
	return s
}

// LedgerUsage accepts only versioned IDs emitted by this writer. Older
// anonymous ledger rows remain part of their original single-source query.
func LedgerUsage(r metrics.UsageRecord) UsageSample {
	s := UsageSample{Scope: UsageUnknown, Tokens: &provider.TokenUsage{InputTokens: int(r.PromptTokens), OutputTokens: int(r.CompletionTokens), CachedInputTokens: int(r.CachedTokens), TotalTokens: int(r.TotalTokens), Model: r.Model}}
	if id, ok := ledgerRunKey(r.ID); ok {
		s.Scope, s.Key = UsageRun, id
		s.Incomplete = id != r.ID
	}
	return s
}

func ledgerRunKey(id string) (string, bool) {
	key := strings.TrimSuffix(id, "-partial")
	if !strings.HasPrefix(key, runKeyPrefix) || len(key) != len(runKeyPrefix)+32 {
		return "", false
	}
	_, err := hex.DecodeString(key[len(runKeyPrefix):])
	return key, err == nil
}

// CompactUsage is independent of the conversation total. Pre/post estimates
// and summary length describe context size, not measured provider usage.
func CompactUsage(sessionID string, c session.CompactMetadata) UsageSample {
	return UsageSample{Scope: UsageIndependent, Key: usageKey("compact-v1-", sessionID, c.ID), Tokens: assistantUsage(c.SummaryUsage), Incomplete: !c.SummaryUsageComplete || c.SummaryUsage == nil}
}

// UsageReport is an exportable reconciliation. Partial subtotals, independent
// work and ambiguous history never inflate confirmed run totals. The provider
// DTO does not expose reasoning tokens, so unknown stays null rather than 0.
type UsageReport struct {
	Confirmed       provider.TokenUsage `json:"confirmed"`
	Partial         provider.TokenUsage `json:"partial"`
	Independent     provider.TokenUsage `json:"independent"`
	Runs            int                 `json:"runs"`
	Incomplete      int                 `json:"incomplete"`
	Unassigned      int                 `json:"unassigned"`
	Replays         int                 `json:"replays"`
	Conflicts       int                 `json:"conflicts"`
	Unattributed    int                 `json:"unattributed_tokens"`
	ReasoningTokens *int                `json:"reasoning_tokens"`
}

func addUsage(dst *provider.TokenUsage, u *provider.TokenUsage) {
	if u == nil {
		return
	}
	dst.InputTokens += u.InputTokens
	dst.OutputTokens += u.OutputTokens
	dst.CachedInputTokens += u.CachedInputTokens
	dst.TotalTokens += u.TotalTokens
}

// ReconcileUsage counts each run once. If there is no final total, report
// uniquely identified rounds only as a provisional subtotal. Conflicting
// summaries are ambiguous rather than a reason to take a max or add both.
func ReconcileUsage(samples ...UsageSample) (out UsageReport) {
	type group struct {
		final             *provider.TokenUsage
		parts             map[string]*provider.TokenUsage
		partial, conflict bool
	}
	groups := make(map[string]*group)
	for _, s := range samples {
		if s.Key == "" || (s.Scope != UsageRun && s.Scope != UsageRound && s.Scope != UsageIndependent) {
			out.Unassigned++
			continue
		}
		k := "run:" + s.Key
		if s.Scope == UsageIndependent {
			k = "call:" + s.Key
		}
		g := groups[k]
		if g == nil {
			g = &group{}
			groups[k] = g
		}
		g.partial = g.partial || s.Incomplete || s.Tokens == nil
		if s.Tokens == nil {
			continue
		}
		prev := g.final
		if s.Scope == UsageRound {
			if s.Part == "" {
				out.Unassigned++
				continue
			}
			if g.parts == nil {
				g.parts = map[string]*provider.TokenUsage{}
			}
			prev = g.parts[s.Part]
			if prev == nil {
				g.parts[s.Part] = s.Tokens
			}
		} else if prev == nil {
			g.final = s.Tokens
		}
		if prev != nil {
			if prev.TotalTokens != s.Tokens.TotalTokens || prev.InputTokens != s.Tokens.InputTokens || prev.OutputTokens != s.Tokens.OutputTokens || prev.CachedInputTokens != s.Tokens.CachedInputTokens {
				g.conflict = true
			} else {
				out.Replays++
			}
		}
	}
	for key, g := range groups {
		switch {
		case g.conflict:
			out.Conflicts++
			out.Incomplete++
		case g.final == nil:
			out.Incomplete++
			for _, u := range g.parts {
				addUsage(&out.Partial, u)
			}
		case g.partial:
			out.Incomplete++
			addUsage(&out.Partial, g.final)
		case strings.HasPrefix(key, "call:"):
			addUsage(&out.Independent, g.final)
		default:
			out.Runs++
			addUsage(&out.Confirmed, g.final)
		}
	}
	out.Unattributed = out.Confirmed.TotalTokens - out.Confirmed.InputTokens - out.Confirmed.OutputTokens
	return out
}

// CompletionUsage converts the Agent's done event. Unkeyed legacy events
// cannot be combined safely with a session summary by amount alone.
func (e ChatEvent) CompletionUsage() UsageSample {
	if e.Type != ChatEventDone || e.UsageKey == "" {
		return UsageSample{Scope: UsageUnknown, Tokens: assistantUsage(e.Usage), Incomplete: true}
	}
	return UsageSample{Scope: UsageRun, Key: e.UsageKey, Tokens: assistantUsage(e.Usage), Incomplete: e.UsageIncomplete || e.Usage == nil}
}
