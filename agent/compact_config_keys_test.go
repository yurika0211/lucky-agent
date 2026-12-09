package agent

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/yurika0211/luckyagent-runtime/config"
	"github.com/yurika0211/luckyagent-runtime/contextx"
	"github.com/yurika0211/luckyagent-runtime/session"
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
	// Even after an unrelated Save() writes default formal fields, Extra fallback
	// must still apply when the formal fields are at their defaults.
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

	a := &Agent{cfg: m}
	if got := a.compactSettings().KeepTokens; got != 30000 {
		t.Fatalf("KeepTokens = %d, want the formal field value 30000", got)
	}
}

// #531: Set() updates in-memory config without Save(); compactSettings() must
// reflect it immediately without reading config.json from disk.
func TestCompactSettingsInMemorySetWithoutSave(t *testing.T) {
	m, err := config.NewManagerWithDir(t.TempDir())
	if err != nil {
		t.Fatalf("NewManagerWithDir: %v", err)
	}
	if err := m.Set("context.compact_keep_tokens", "20000"); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if err := m.Set("context.compact_background", "false"); err != nil {
		t.Fatalf("Set: %v", err)
	}

	a := &Agent{cfg: m}
	got := a.compactSettings()
	if got.KeepTokens != 20000 {
		t.Fatalf("KeepTokens = %d, want 20000 immediately after Set without Save", got.KeepTokens)
	}
	if got.Background {
		t.Fatal("Background = true, want false immediately after Set without Save")
	}
}

func TestCompactSettingsDefaultsWithoutConfig(t *testing.T) {
	a := &Agent{}
	got := a.compactSettings()
	if got.KeepTokens != defaultCompactKeepTokens || got.LeadTokens != defaultCompactPrecomputeLeadTokens {
		t.Fatalf("nil config = %+v, want built-in defaults", got)
	}
}

// #531 Acceptance 1: Set("context.compact_keep_tokens", "20000") (both
// in-memory without Save and after Save/Load) causes compactSession to retain
// ~20000 tail tokens rather than the default 15000.
func TestCompactSettingsEndToEndKeepTokens(t *testing.T) {
	est := contextx.NewTokenEstimator(200000)
	win := contextx.NewContextWindow(contextx.WindowConfig{MaxTokens: 200000, ReservedTokens: 4096})
	buildSession := func(dir string) *session.Session {
		sess := session.NewSession("compact-keep-tokens-e2e", dir)
		// Keep each message below session DefaultBlobThreshold (<= ~2.7KB)
		// while accumulating ~55k tokens across 40 turns so compaction
		// genuinely compresses ~35-40k tokens and keeps ~15k vs ~20k tail tokens.
		pad := strings.Repeat("token budget verification payload ", 80)
		for i := 0; i < 40; i++ {
			sess.AddMessage("user", fmt.Sprintf("turn-%02d user request: %s", i, pad))
			sess.AddMessage("assistant", fmt.Sprintf("turn-%02d assistant reply: %s", i, pad))
		}
		return sess
	}

	// 1. Baseline with default KeepTokens (15000).
	defaultMgr, err := config.NewManagerWithDir(t.TempDir())
	if err != nil {
		t.Fatalf("NewManagerWithDir: %v", err)
	}
	defaultAgent := &Agent{cfg: defaultMgr, contextEst: est, contextWin: win}
	defaultSess := buildSession(t.TempDir())
	if _, err := defaultAgent.CompactSessionWithOptions(context.Background(), defaultSess, "manual", CompactSessionOptions{ForceLocal: true}); err != nil {
		t.Fatalf("default CompactSessionWithOptions: %v", err)
	}
	_, defaultTail, _ := session.CompactSegments(defaultSess.GetMessages())
	defaultTailTokens := estimateProviderMessages(est, defaultTail)
	if defaultTailTokens > 15500 {
		t.Fatalf("baseline retained %d tokens, expected <= ~15000", defaultTailTokens)
	}

	// 2. In-memory Set("context.compact_keep_tokens", "20000") WITHOUT Save().
	home := t.TempDir()
	mgr, err := config.NewManagerWithDir(home)
	if err != nil {
		t.Fatalf("NewManagerWithDir: %v", err)
	}
	if err := mgr.Set("context.compact_keep_tokens", "20000"); err != nil {
		t.Fatalf("Set: %v", err)
	}
	inMemAgent := &Agent{cfg: mgr, contextEst: est, contextWin: win}
	inMemSess := buildSession(t.TempDir())
	if _, err := inMemAgent.CompactSessionWithOptions(context.Background(), inMemSess, "manual", CompactSessionOptions{ForceLocal: true}); err != nil {
		t.Fatalf("in-memory Set CompactSessionWithOptions: %v", err)
	}
	_, inMemTail, _ := session.CompactSegments(inMemSess.GetMessages())
	inMemTailTokens := estimateProviderMessages(est, inMemTail)
	if inMemTailTokens <= 15500 || inMemTailTokens > 20500 {
		t.Fatalf("in-memory Set retained %d tokens, want ~20000 (> 15500 and <= 20500)", inMemTailTokens)
	}

	// 3. After Save() and Load() into a fresh Manager.
	if err := mgr.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}
	reloadedMgr, err := config.NewManagerWithDir(home)
	if err != nil {
		t.Fatalf("NewManagerWithDir reload: %v", err)
	}
	if err := reloadedMgr.Load(); err != nil {
		t.Fatalf("Load: %v", err)
	}
	reloadedAgent := &Agent{cfg: reloadedMgr, contextEst: est, contextWin: win}
	reloadedSess := buildSession(t.TempDir())
	if _, err := reloadedAgent.CompactSessionWithOptions(context.Background(), reloadedSess, "manual", CompactSessionOptions{ForceLocal: true}); err != nil {
		t.Fatalf("reloaded CompactSessionWithOptions: %v", err)
	}
	_, reloadedTail, _ := session.CompactSegments(reloadedSess.GetMessages())
	reloadedTailTokens := estimateProviderMessages(est, reloadedTail)
	if reloadedTailTokens <= 15500 || reloadedTailTokens > 20500 {
		t.Fatalf("reloaded Set retained %d tokens, want ~20000 (> 15500 and <= 20500)", reloadedTailTokens)
	}
}
