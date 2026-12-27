package agent

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"

	"github.com/yurika0211/luckyagent-runtime/provider"
)

// Stored in the same fenced snapshot/delta as the responses. Continuations
// use the first slice's identity even if a fresh chat request resumes them.
type durableUsage struct {
	RunID      string               `json:"run_id,omitempty"`
	Total      *provider.TokenUsage `json:"total,omitempty"`
	Incomplete bool                 `json:"incomplete,omitempty"`
}

func (m durableUsage) clone() durableUsage {
	m.Total = assistantUsage(m.Total)
	return m
}

func (m *durableUsage) observe(resp *provider.Response) {
	if resp == nil || (resp.Usage == nil && resp.TokensUsed <= 0) {
		m.Incomplete = true
		return
	}
	if m.Total == nil {
		m.Total = &provider.TokenUsage{}
	}
	m.Total.AddResponse(resp)
}

// The pinned runtime ledger generates a unique ID on each append, even for a
// replay. Serialize commits per Agent and warm the bounded index once from the
// same two retained files as OpenUsageLedger. Do not rewrite older records.
type usageCommits struct {
	sync.Mutex
	keys  map[string]struct{}
	order []string
}

func (c *usageCommits) remember(key string) {
	if key == "" {
		return
	}
	if _, ok := c.keys[key]; ok {
		return
	}
	const maxKeys = 100000
	if len(c.order) >= maxKeys {
		for _, k := range c.order[:maxKeys/2] {
			delete(c.keys, k)
		}
		c.order = c.order[maxKeys/2:]
	}
	c.keys[key] = struct{}{}
	c.order = append(c.order, key)
}

func (c *usageCommits) load(home string) {
	c.keys = make(map[string]struct{})
	if home == "" {
		return
	}
	path := filepath.Join(home, "metrics", "usage.jsonl")
	for _, name := range []string{path + ".1", path} {
		f, err := os.Open(name)
		if err != nil {
			continue
		}
		scan := bufio.NewScanner(f)
		scan.Buffer(make([]byte, 64*1024), 1024*1024)
		for scan.Scan() {
			var h struct {
				ID string `json:"id"`
			}
			if json.Unmarshal(scan.Bytes(), &h) != nil {
				continue
			}
			if key, ok := ledgerRunKey(h.ID); ok {
				c.remember(key)
			}
		}
		f.Close()
	}
}
