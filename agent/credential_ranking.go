package agent

import (
	"context"
	"strconv"

	"github.com/yurika0211/luckyagent-runtime/credentials"
)

// Attach only after the factory approval. The runtime checks the session,
// scope, opt-in projection and generation before resolving a ranked result.
func (a *Agent) credentialRanking(ctx context.Context) context.Context {
	engine := a.localVectors()
	if engine == nil {
		return ctx
	}
	return credentials.WithRecipeRanker(ctx, func(ctx context.Context, q string, labels []string) int {
		obs, ctx := beginRetrieval(ctx, "credential_find", engine)
		defer func() { obs.finish(ctx.Err()) }()
		docs := make([]embeddingDoc, len(labels))
		for i, text := range labels {
			docs[i] = embeddingDoc{id: strconv.Itoa(i), text: text}
		}
		scores := engine.scores(ctx, credentialLane, q, docs)
		best, second, index := 0.0, 0.0, -1
		for i, d := range docs {
			score := scores[d.id]
			if score >= 0.8 {
				obs.add(d.id, vectorSource)
			}
			if score > best {
				second, best, index = best, score, i
			} else if score > second {
				second = score
			}
		}
		// A weak or ambiguous hit must never broaden metadata disclosure.
		if best < 0.8 || best-second < 0.05 || ctx.Err() != nil {
			return -1
		}
		obs.add(docs[index].id, selectedSource)
		return index
	})
}
