package agent

import (
	"context"
	"errors"
	"net"
	"time"

	"github.com/yurika0211/luckyagent-runtime/logger"
)

// Only immutable local IDs cross the worker boundary. A foreground timeout
// doesn't cancel the HTTP request. Several calls can share a single batch.
type embeddingOwner struct {
	trace, call, query uint64
	tool, sampleDocs   bool
}

func (o *retrievalObservation) owner() embeddingOwner {
	if o == nil {
		return embeddingOwner{}
	}
	return embeddingOwner{o.trace, o.call, o.query, o.domain == "tool", o.queuedDocs%128 == 0}
}

func embeddingResult(err error) string {
	var timeout net.Error
	switch {
	case err == nil:
		return "success"
	case errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.Is(err, context.DeadlineExceeded) || errors.As(err, &timeout) && timeout.Timeout():
		return "request_timeout"
	case errors.Is(err, errEmbeddingShape):
		return "shape_mismatch"
	case errors.Is(err, errEmbeddingHTTP):
		return "http_error"
	default:
		return "transport_error"
	}
}

const embeddingBatchSize = 4

type embeddingBatchObservation struct {
	owners        [embeddingBatchSize]embeddingOwner
	count, size   int
	query, sample bool
	elapsed       time.Duration
	result        string
}

func observeBatch(batch []*embeddingJob, elapsed time.Duration, err error) embeddingBatchObservation {
	b := embeddingBatchObservation{query: batch[0].lane == queryLane, size: len(batch), elapsed: elapsed, result: embeddingResult(err)}
	for _, j := range batch {
		if j.owner.call == 0 {
			continue
		}
		b.sample = b.sample || b.query || j.owner.sampleDocs || err != nil
		if b.count == 0 || b.owners[b.count-1].call != j.owner.call {
			b.owners[b.count] = j.owner
			b.count++
		}
	}
	return b
}

func (b embeddingBatchObservation) emit() {
	if !b.sample {
		return
	}
	kind, domain := "index", "memory"
	if b.query {
		kind = "query"
	}
	if b.owners[0].tool {
		domain = "tool"
	}
	first := b.owners[0]
	args := []any{"batch_id", retrievalSequence.Add(1), "trace_id", first.trace, "call_id", first.call, "query_id", first.query}
	if b.count > 1 {
		var calls []uint64
		for _, owner := range b.owners[:b.count] {
			calls = append(calls, owner.call)
			if owner.tool != first.tool {
				domain = "mixed"
			}
		}
		args = append(args, "owner_calls", calls)
	}
	logger.Info("embedding batch", append(args, "domain", domain, "kind", kind, "items", b.size,
		"result", b.result, "request_us", b.elapsed.Microseconds())...)
}
