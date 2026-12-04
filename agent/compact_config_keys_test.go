package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/yurika0211/luckyagent-runtime/config"
)

// #531 gap 1: the agent used to read these six keys only from Config.Extra, so
// a key written through `lh config set` could be invisible to compaction.
func TestCompactSettingsReadsFormalContextFields(t *testing.T) {
	m, err := config.NewManagerWithDir(t.TempDir())
	if err != nil {
		t.Fatalf("NewManagerWithDir: %v", err)
	}
	for key, value := range map[string]string{
		"context.compact_keep_tokens":             "20000",
		"context.compact_precompute_lead_tokens":  "80000",
		"context.compact_precompute_max_failures": "3",
		"context.compact_cache_margin_seconds":    "45",
		"context.compact_background":              "false",
		"context.compact_chunk_fallback":          "false",
	} {
		if err := m.Set(key, value); err != nil {
			t.Fatalf("Set(%s): %v", key, err)
		}
	}
	if err := m.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}

	a := &Agent{cfg: m}
	got := a.compactSettings()

	if got.KeepTokens != 20000 {
		t.Fatalf("KeepTokens = %d, want 20000", got.KeepTokens)
	}
	if got.LeadTokens != 80000 {
		t.Fatalf("LeadTokens = %d, want 80000", got.LeadTokens)
	}
	if got.MaxFailures != 3 {
		t.Fatalf("MaxFailures = %d, want 3", got.MaxFailures)
	}
	if got.CacheMargin.Seconds() != 45 {
		t.Fatalf("CacheMargin = %v, want 45s", got.CacheMargin)
	}
	if got.Background {
		t.Fatalf("Background = true, want false")
	}
	if got.ChunkFallback {
		t.Fatalf("ChunkFallback = true, want false")
	}
}

func TestCompactSettingsKeepsExtraCompatibility(t *testing.T) {
	cfg := config.DefaultConfig()
	if cfg.Extra == nil {
		cfg.Extra = map[string]string{}
	}
	// A config.json written before #531 only has these keys in the catch-all map.
	cfg.Extra["context.compact_keep_tokens"] = "18000"
	cfg.Extra["context.compact_background"] = "false"

	m, err := config.NewManagerWithDir(t.TempDir())
	if err != nil {
		t.Fatalf("NewManagerWithDir: %v", err)
	}
	m.SetConfig(cfg)
	if err := m.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(m.HomeDir(), "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	delete(doc, "context")
	rewritten, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(m.HomeDir(), "config.json"), rewritten, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := m.Load(); err != nil {
		t.Fatal(err)
	}

	a := &Agent{cfg: m}
	got := a.compactSettings()

	if got.KeepTokens != 18000 {
		t.Fatalf("KeepTokens = %d, want 18000 from Extra fallback", got.KeepTokens)
	}
	if got.Background {
		t.Fatalf("Background = true, want false from Extra fallback")
	}
}

func TestCompactSettingsPrefersFormalFieldOverExtra(t *testing.T) {
	cfg := config.DefaultConfig()
	if cfg.Extra == nil {
		cfg.Extra = map[string]string{}
	}
	cfg.Context.CompactKeepTokens = 30000
	cfg.Extra["context.compact_keep_tokens"] = "18000"

	m, err := config.NewManagerWithDir(t.TempDir())
	if err != nil {
		t.Fatalf("NewManagerWithDir: %v", err)
	}
	m.SetConfig(cfg)
	if err := m.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}
	// Save writes every normalized default. Rewrite the file so only the one
	// formal knob the user set is present, which is what a source bit means.
	raw, err := os.ReadFile(filepath.Join(m.HomeDir(), "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	doc["context"] = map[string]any{"compact_keep_tokens": 30000}
	rewritten, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(m.HomeDir(), "config.json"), rewritten, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := m.Load(); err != nil {
		t.Fatal(err)
	}

	a := &Agent{cfg: m}
	if got := a.compactSettings().KeepTokens; got != 30000 {
		t.Fatalf("KeepTokens = %d, want the formal field value 30000", got)
	}
}

// A formal value equal to the built-in default is still an explicit setting.
// Leftover Extra must not replace it, and using_default must not list it.
func TestCompactSettingsExplicitDefaultBeatsExtra(t *testing.T) {
	home := t.TempDir()
	raw := []byte(`{"extra":{"context.compact_keep_tokens":"18000","context.compact_background":"false"},"context":{"compact_keep_tokens":15000,"compact_background":true}}`)
	if err := os.WriteFile(filepath.Join(home, "config.json"), raw, 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	m, err := config.NewManagerWithDir(home)
	if err != nil {
		t.Fatalf("NewManagerWithDir: %v", err)
	}
	if err := m.Load(); err != nil {
		t.Fatalf("Load: %v", err)
	}
	present := compactFieldsPresent(home)
	if !present.KeepTokens || !present.Background {
		t.Fatalf("loaded explicit defaults were not marked present: %+v", present)
	}
	if present.PrecomputeLeadTokens {
		t.Fatal("an absent formal field was marked present")
	}

	a := &Agent{cfg: m}
	got := a.compactSettings()
	if got.KeepTokens != 15000 {
		t.Fatalf("KeepTokens = %d, want explicit default 15000, Extra must not override it", got.KeepTokens)
	}
	if !got.Background {
		t.Fatal("Background was overridden by Extra false")
	}
}

func TestCompactSettingsDefaultsWithoutConfig(t *testing.T) {
	a := &Agent{}
	got := a.compactSettings()
	if got.KeepTokens != defaultCompactKeepTokens || got.LeadTokens != defaultCompactPrecomputeLeadTokens {
		t.Fatalf("nil config = %+v, want built-in defaults", got)
	}
}