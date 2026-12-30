package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"sync"
	"time"
)

// intentCacheSource marks a decision reused from the classifier cache instead
// of a fresh model call.
const intentCacheSource = "model_cache"

// intentCacheTTL bounds how long a classifier decision may be reused. Ten
// minutes matches the point where recent conversation has usually moved on.
const intentCacheTTL = 10 * time.Minute

// intentCacheMaxEntries bounds memory. One entry is a profile, a rating and a
// timestamp; eviction is oldest-first.
const intentCacheMaxEntries = 256

type intentCacheEntry struct {
	profile    RequestProfile
	confidence float32
	stored     time.Time
}

// intentDecisionCache memoizes classifier decisions by routing context. It is
// a pure speed layer: a miss costs nothing beyond the call that would have
// happened anyway, and every entry is keyed by the full rendered context, so a
// different question, history, or task state never reuses a decision.
type intentDecisionCache struct {
	mu      sync.Mutex
	entries map[string]intentCacheEntry
	order   []string
}

func newIntentDecisionCache() *intentDecisionCache {
	return &intentDecisionCache{entries: make(map[string]intentCacheEntry, intentCacheMaxEntries)}
}

// Different providers or routed endpoints can serve different classifiers
// under the same model name. Keep the endpoint and input out of stored keys.
func intentCacheKey(snapshot providerSnapshot, effort, rendered string) string {
	sum := sha256.Sum256([]byte(snapshot.name() + "\x00" + snapshot.apiBase + "\x00" + snapshot.model + "\x00" + effort + "\x00" + rendered))
	return hex.EncodeToString(sum[:16])
}

func (c *intentDecisionCache) get(key string, now time.Time) (intentCacheEntry, bool) {
	if c == nil {
		return intentCacheEntry{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok {
		return intentCacheEntry{}, false
	}
	if now.Sub(entry.stored) > intentCacheTTL {
		delete(c.entries, key)
		// Don't let a stale FIFO slot evict a later refresh of the same key.
		if i := slices.Index(c.order, key); i >= 0 {
			c.order = slices.Delete(c.order, i, i+1)
		}
		return intentCacheEntry{}, false
	}
	return entry, true
}

func (c *intentDecisionCache) put(key string, entry intentCacheEntry, now time.Time) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.entries[key]; !exists {
		if len(c.order) >= intentCacheMaxEntries {
			oldest := c.order[0]
			c.order = c.order[1:]
			delete(c.entries, oldest)
		}
		c.order = append(c.order, key)
	}
	entry.stored = now
	c.entries[key] = entry
}

// intentCache returns the per-agent cache, created on first use so no
// constructor has to know about it.
func (a *Agent) intentCache() *intentDecisionCache {
	if a == nil {
		return nil
	}
	a.intentCacheOnce.Do(func() { a.intentCacheValue = newIntentDecisionCache() })
	return a.intentCacheValue
}

// intentCacheable reports whether a decision may be remembered. Only decisions
// from the configured provider are cached: an injected provider belongs to the
// caller (tests, embedders) and may answer differently on every call.
func intentCacheable(snapshot, classifier providerSnapshot) bool {
	return classifier.provider != nil && classifier.provider != snapshot.provider
}
