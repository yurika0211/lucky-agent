package agent

import (
	"context"
	"errors"
	"strings"

	sdk "github.com/yurika0211/aestus/memory"
	"github.com/yurika0211/aestus/memory/resource"
)

// ResourceTextIndex binds the optional Aestus ResourceQuery.Text lane. The
// trusted host supplies both the registry and per-version authorization.
// No registry is inferred from the vault, and no originals are requested.
func (a *Agent) ResourceTextIndex(r *resource.Registry, permit resource.Permit) sdk.ResourceIndex {
	if a == nil || a.localVectors() == nil || r == nil || permit == nil {
		return nil
	}
	return &descriptionIndex{a.localVectors(), r, permit}
}

type descriptionIndex struct {
	engine   *localEmbedding
	registry *resource.Registry
	permit   resource.Permit
}

func (i *descriptionIndex) Search(ctx context.Context, q string, refs []resource.Ref) (results map[resource.Ref]float64, err error) {
	o, ctx := beginRetrieval(ctx, "resource", i.engine)
	defer func() { o.finish(err) }()
	remaining := int64(256 << 10)
	docs := []embeddingDoc{}
	allowed := map[string]resource.Ref{}
	for _, ref := range refs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if remaining <= 0 {
			break
		}
		if !ref.Valid() || !i.permit(ref, resource.MetadataOnly) || !i.permit(ref, resource.Description) {
			continue
		}
		id := ref.ID + "\x00" + ref.Version
		if _, seen := allowed[id]; seen {
			continue
		}
		a, n, err := i.registry.DescribeBounded(ref, i.permit, remaining)
		remaining -= n
		if err != nil {
			continue
		}
		var texts []string
		for _, f := range a.Fragments {
			if f.Kind == "summary" && strings.TrimSpace(f.Text) != "" {
				texts = append(texts, f.Text)
			}
		}
		if len(texts) == 0 {
			continue
		}
		allowed[id] = ref
		docs = append(docs, embeddingDoc{id, strings.Join(texts, "\n")})
	}
	if len(docs) == 0 {
		o.skip("empty_index")
		return nil, ctx.Err()
	}
	sets := i.engine.scoreQueries(ctx, resourceLane, i.engine.planner.queries(q), docs)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if len(sets) == 0 {
		return nil, errors.New("local description index unavailable")
	}
	out := map[resource.Ref]float64{}
	for n, scores := range sets {
		for _, id := range semanticIDs(scores, n > 0) {
			ref := allowed[id]
			if i.permit(ref, resource.MetadataOnly) && i.permit(ref, resource.Description) {
				o.add(id, vectorSource)
				o.add(id, selectedSource)
				out[ref] = max(out[ref], scores[id])
			}
		}
	}
	return out, nil
}
