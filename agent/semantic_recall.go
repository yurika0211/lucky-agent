package agent

import (
	"cmp"
	"context"
	"slices"
	"strings"

	"github.com/yurika0211/luckyagent-tools/memory"
)

// Similarity is only a candidate-ranking signal. Retain lexical results for
// weak or flat distributions. These cutoffs are heuristics for local Qwen. No thresholds grant permissions.
func semanticIDs(scores map[string]float64) []string {
	var ids []string
	for id, s := range scores {
		if s >= .50 {
			ids = append(ids, id)
		}
	}
	slices.SortFunc(ids, func(a, b string) int {
		if scores[a] != scores[b] {
			return cmp.Compare(scores[b], scores[a])
		}
		return cmp.Compare(a, b)
	})
	if len(ids) == 0 {
		return nil
	}
	best := scores[ids[0]]
	if len(scores) >= 4 && best < .60 {
		var background []float64
		for _, v := range scores {
			background = append(background, v)
		}
		slices.Sort(background)
		if best-background[len(background)/2] < .08 {
			return nil
		}
	}
	for i, id := range ids {
		if i >= 2 || scores[id] < best-.04 {
			return ids[:i]
		}
	}
	return ids
}

func capabilityDocs(idx capabilityIndex, kind string) []embeddingDoc {
	var docs []embeddingDoc
	for _, v := range idx {
		// Never vectorize a session credential wrapper or its dynamic description.
		if v.ephemeral != nil || kind != "all" && kind != v.Kind {
			continue
		}
		docs = append(docs, embeddingDoc{v.ID, strings.Join([]string{v.name, v.Version, v.Summary, v.tags, v.Plugin}, " ")})
	}
	return docs
}

// Only capability_find gets vector candidates. Initial schema selection,
// explicit mentions, forced native delegation and all loads remain deterministic.
func (c *capabilityTurn) ranked(ctx context.Context, a *Agent, idx capabilityIndex, q, kind string, limit int) []capabilityHit {
	hits := idx.search(q, kind, limit)
	if a == nil || a.localVectors() == nil || len(hits) > 0 && hits[0].score >= 10000 {
		return hits
	}
	scores := a.localVectors().scores(ctx, capLane, q, capabilityDocs(idx, kind))
	// Never return a stale snapshot after waiting for a query vector.
	live := c.index(a)
	hits = live.search(q, kind, limit)
	if scores == nil {
		return hits
	}
	var ranked []capabilityHit
	seen := map[string]bool{}
	add := func(h capabilityHit) {
		if len(ranked) < limit && !seen[h.entry.ID] {
			ranked = append(ranked, h)
			seen[h.entry.ID] = true
		}
	}
	if len(hits) > 0 && hits[0].score >= 40 {
		add(hits[0])
	}
	for _, id := range semanticIDs(scores) {
		if e, ok := live[id]; ok && e.capabilityVersion == idx[id].capabilityVersion && e.ephemeral == nil {
			add(capabilityHit{entry: e})
		}
	}
	for _, h := range hits {
		add(h)
	}
	return ranked
}

type semanticMemory struct {
	memory.RuntimeStore
	engine *localEmbedding
}

func withSemanticMemory(store memory.RuntimeStore, e *localEmbedding) memory.RuntimeStore {
	if store == nil || e == nil || store.Source().Kind != "markdown" {
		return store
	}
	return &semanticMemory{store, e}
}

// ByTierWithOptions resolves temporal state in the already filtered view,
// dropping expired, superseded and concept-only notes. No path is opened.
func noteSnapshot(store memory.ContextReader, opt memory.SearchOptions) (map[string]memory.Entry, []embeddingDoc) {
	filter := memory.RouteOptions{EntryFilter: opt.EntryFilter}
	entries := map[string]memory.Entry{}
	var docs []embeddingDoc
	for _, tier := range []memory.Tier{memory.TierShort, memory.TierMedium, memory.TierLong} {
		if opt.Tier != nil && tier != *opt.Tier {
			continue
		}
		for _, v := range store.ByTierWithOptions(tier, filter) {
			if v.ID == "" || strings.TrimSpace(v.Content) == "" {
				continue
			}
			if strings.TrimSpace(opt.Category) != "" && !strings.EqualFold(opt.Category, v.Category) {
				continue
			}
			if opt.EntryFilter != nil && !opt.EntryFilter(v) {
				continue
			}
			entries[v.ID] = v
			docs = append(docs, embeddingDoc{v.ID, v.Content})
			if len(docs) > maxEmbeddingDocs {
				return nil, nil
			}
		}
	}
	return entries, docs
}

func (e *localEmbedding) notes(ctx context.Context, store memory.ContextReader, q string, opt memory.SearchOptions) []memory.Entry {
	if e == nil || strings.TrimSpace(q) == "" || opt.IncludeInactive || opt.IncludeExpired || !opt.AsOf.IsZero() || ctx.Err() != nil {
		return nil
	}
	entries, docs := noteSnapshot(store, opt)
	ids := semanticIDs(e.scores(ctx, noteLane, q, docs))
	if len(ids) == 0 || ctx.Err() != nil {
		return nil
	}
	// Recheck deletion, scope and content after the bounded wait. Never use
	// cached text or synthesize confidence, graph evidence or route policy.
	live, _ := noteSnapshot(store, opt)
	var out []memory.Entry
	for _, id := range ids {
		if v, ok := live[id]; ok && v.Content == entries[id].Content {
			out = append(out, v)
		}
	}
	return out
}

func (s *semanticMemory) Recall(ctx context.Context, r memory.RecallRequest) ([]memory.SearchResult, error) {
	base, err := s.RuntimeStore.Recall(ctx, r)
	if err != nil {
		return base, err
	}
	extra := s.engine.notes(ctx, s.RuntimeStore, r.Query, r.Options)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if len(extra) == 0 {
		return base, nil
	}
	// Retain the strongest existing keyword/topology result and its explanation.
	byID := map[string]memory.SearchResult{}
	for _, v := range base {
		byID[v.Entry.ID] = v
	}
	var out []memory.SearchResult
	seen := map[string]bool{}
	add := func(v memory.SearchResult) {
		if !seen[v.Entry.ID] && (r.Options.Limit <= 0 || len(out) < r.Options.Limit) {
			out = append(out, v)
			seen[v.Entry.ID] = true
		}
	}
	if len(base) > 0 {
		add(base[0])
	}
	for _, entry := range extra {
		if v, ok := byID[entry.ID]; ok {
			add(v)
		} else {
			add(memory.SearchResult{Entry: entry})
		}
	}
	for _, v := range base {
		add(v)
	}
	return out, nil
}

// Context evidence is separate from buildMemoryToolGate. Never run route
// policies or create tool requirements from a similarity match.
func (e *localEmbedding) supplementRoute(store memory.RuntimeStore, route *memory.RouteAnalysis, q string, opts memory.RouteOptions) {
	if e == nil || store == nil || store.Source().Kind != "markdown" || len(route.Entries) >= 12 {
		return
	}
	extra := e.notes(context.Background(), store, q, memory.SearchOptions{EntryFilter: opts.EntryFilter})
	for _, v := range extra {
		if len(route.Entries) < 12 && !slices.ContainsFunc(route.Entries, func(x memory.Entry) bool { return v.ID == x.ID }) {
			route.Entries = append(route.Entries, v)
		}
	}
}
