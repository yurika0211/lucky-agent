package agent

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	"github.com/yurika0211/luckyagent-tools/memory"
)

// Similarity is only a candidate-ranking signal. Retain lexical results for
// weak or flat distributions. These cutoffs are heuristics for local Qwen. No thresholds grant permissions.
// Expansion introduces more chances for a spurious match. For a child,
// reject weak near-ties even when the catalog has just three entries.
// Preserve the original query's cutoff and the single-intent path.
func semanticIDs(scores map[string]float64, child bool) []string {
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
	if (len(scores) >= 4 || child && len(scores) == 3) && best < .60 {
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
	o := observedRetrieval(ctx)
	hits := idx.search(q, kind, limit)
	if a == nil || a.localVectors() == nil || len(hits) > 0 && hits[0].score >= 10000 {
		o.toolHits(hits)
		if len(hits) > 0 && hits[0].score >= 10000 {
			o.skip("exact")
		}
		return hits
	}
	engine := a.localVectors()
	queries := engine.planner.queries(q)
	sets := engine.scoreQueries(ctx, capLane, queries, capabilityDocs(idx, kind))
	// Never return a stale snapshot after waiting for a query vector.
	live := c.index(a)
	groups := make([][]string, len(queries))
	byID := make(map[string]capabilityHit)
	var exact []string
	for i, query := range queries {
		lexical := live.search(query, kind, limit)
		o.toolHits(lexical)
		if len(lexical) > 0 && lexical[0].score >= 40 {
			groups[i] = append(groups[i], lexical[0].entry.ID)
			if lexical[0].score >= 10000 {
				exact = append(exact, lexical[0].entry.ID)
			}
		}
		if len(sets) > 0 {
			for _, id := range semanticIDs(sets[i], i > 0) {
				if entry, ok := live[id]; ok && entry.capabilityVersion == idx[id].capabilityVersion && entry.ephemeral == nil {
					o.add(id, vectorSource)
					groups[i] = append(groups[i], id)
					if _, ok := byID[id]; !ok {
						byID[id] = capabilityHit{entry: entry}
					}
				} else if o != nil {
					o.filtered++
				}
			}
		}
		for _, h := range lexical {
			groups[i] = append(groups[i], h.entry.ID)
			byID[h.entry.ID] = h
		}
	}
	// Prefer explicit names first, then cover independent intents. Retain
	// whole-query hits for cross-clause context and ambiguous pronouns.
	order := append(groups[1:], groups[0])
	var ranked []capabilityHit
	for _, id := range coverIntents(order, limit, exact...) {
		ranked = append(ranked, byID[id])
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

// Child lookups use the underlying Markdown store directly, never the
// semantic decorator or route analysis. No recursive plans, policy matches
// or access-count writes. The caller's scope, tier and graph options survive.
func (s *semanticMemory) notes(ctx context.Context, q string, opt memory.SearchOptions) []memory.SearchResult {
	o := observedRetrieval(ctx)
	if strings.TrimSpace(q) == "" || opt.IncludeInactive || opt.IncludeExpired || !opt.AsOf.IsZero() || ctx.Err() != nil {
		o.skip("unsupported_options")
		if ctx.Err() != nil {
			o.skip("cancelled")
		} else if strings.TrimSpace(q) == "" {
			o.skip("empty_query")
		}
		return nil
	}
	e := s.engine
	queries := e.planner.queries(q)
	if o != nil {
		o.queries = len(queries)
	}
	entries, docs := noteSnapshot(s.RuntimeStore, opt)
	if len(docs) == 0 {
		if entries == nil {
			o.skip("index_limit")
		} else {
			o.skip("empty_index")
		}
		return nil
	}
	groups := make([][]string, len(queries))
	lexical := map[string]memory.SearchResult{}
	if len(queries) > 1 {
		childCtx, cancel := context.WithTimeout(ctx, 40*time.Millisecond)
		defer cancel()
		opt.SkipAccessStats = true
		if opt.Limit <= 0 || opt.Limit > 3 {
			opt.Limit = 3
		}
		for i, sub := range queries[1:] {
			if childCtx.Err() != nil {
				break
			}
			hits, err := s.RuntimeStore.Recall(childCtx, memory.RecallRequest{Query: sub, Options: opt})
			if err != nil {
				continue
			}
			for _, hit := range hits {
				id := hit.Entry.ID
				if _, ok := entries[id]; !ok {
					continue
				}
				groups[i+1] = append(groups[i+1], id)
				lexical[id] = hit
				o.memoryHit(hit)
			}
		}
	}
	sets := e.scoreQueries(ctx, noteLane, queries, docs)
	if ctx.Err() != nil || len(sets) == 0 && len(lexical) == 0 {
		return nil
	}
	var observedIDs [maxIntentQueries][]string
	for i, scores := range sets {
		ids := semanticIDs(scores, i > 0)
		if o != nil {
			observedIDs[i] = ids
		}
		if len(groups[i]) > 0 {
			ids = append([]string{groups[i][0]}, ids...)
			groups[i] = groups[i][1:]
		}
		groups[i] = append(ids, groups[i]...)
	}
	// Recheck deletion, scope and content after waiting. Similarity never
	// becomes an explanation, graph edge, confidence or tool requirement.
	live, _ := noteSnapshot(s.RuntimeStore, opt)
	if o != nil {
		for _, ids := range observedIDs {
			for _, id := range ids {
				if v, ok := live[id]; ok && v.Content == entries[id].Content {
					o.add(id, vectorSource)
				} else {
					o.filtered++
				}
			}
		}
	}
	var out []memory.SearchResult
	for _, id := range coverIntents(append(groups[1:], groups[0]), 12) {
		if v, ok := live[id]; ok && v.Content == entries[id].Content {
			r := lexical[id]
			r.Entry = v
			out = append(out, r)
		}
	}
	return out
}

func (s *semanticMemory) Recall(ctx context.Context, r memory.RecallRequest) ([]memory.SearchResult, error) {
	o := observedRetrieval(ctx)
	base, err := s.RuntimeStore.Recall(ctx, r)
	if o != nil {
		if err != nil {
			o.skip("store_error")
		}
		for _, hit := range base {
			o.memoryHit(hit)
		}
	}
	if err != nil {
		return base, err
	}
	extra := s.notes(ctx, r.Query, r.Options)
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
	for _, hit := range extra {
		if v, ok := byID[hit.Entry.ID]; ok {
			add(v)
		} else {
			add(hit)
		}
	}
	for _, v := range base {
		add(v)
	}
	return out, nil
}

// Context evidence is separate from buildMemoryToolGate. Never run route
// policies or create tool requirements from a similarity match.
func (s *semanticMemory) supplementRoute(ctx context.Context, route *memory.RouteAnalysis, q string, opts memory.RouteOptions) {
	if s == nil || len(route.Entries) >= 12 {
		if s != nil {
			observedRetrieval(ctx).skip("route_full")
		}
		return
	}
	extra := s.notes(ctx, q, memory.SearchOptions{EntryFilter: opts.EntryFilter, IncludeGraph: true, GraphDepth: 1})
	for _, hit := range extra {
		v := hit.Entry
		if len(route.Entries) < 12 && !slices.ContainsFunc(route.Entries, func(x memory.Entry) bool { return v.ID == x.ID }) {
			route.Entries = append(route.Entries, v)
		}
	}
}
