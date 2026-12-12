package agent

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/yurika0211/luckyagent-runtime/config"
	"github.com/yurika0211/luckyagent-runtime/mcpclient"
	"github.com/yurika0211/luckyagent-runtime/soul"
)

func TestApplyRuntimeConfigReloadsChangedSoul(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "SOUL.md")
	if err := os.WriteFile(path, []byte("first persona"), 0o644); err != nil {
		t.Fatal(err)
	}
	loaded, err := soul.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	seen := soulStamp{path: path, modTime: info.ModTime(), size: info.Size(), exists: true}
	home := t.TempDir()
	cfg, err := config.NewManagerWithDir(home)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Set("provider", "openai")
	cfg.Set("api_key", "sk-test")
	cfg.Set("model", "gpt-3.5-turbo")
	cfg.Set("soul_path", path)
	a := &Agent{cfg: cfg, soul: loaded, soulFile: seen}
	time.Sleep(20 * time.Millisecond)
	if err := os.WriteFile(path, []byte("second persona"), 0o644); err != nil {
		t.Fatal(err)
	}
	next := cfg.Get()
	cloned := *next
	if err := a.ApplyRuntimeConfig(&cloned); err != nil {
		t.Fatal(err)
	}
	if got := a.Soul(); got == nil || got.Content != "second persona" {
		t.Fatalf("soul=%q", soulContent(got))
	}
}

func TestApplyRuntimeConfigLeavesUnchangedMCPSession(t *testing.T) {
	var hits atomic.Int32
	server := mcp.NewServer(&mcp.Implementation{Name: "fixture", Version: "1"}, nil)
	server.AddTool(&mcp.Tool{Name: "echo", InputSchema: map[string]any{"type": "object"}}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, nil
	})
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(httpServer.Close)
	mgr := mcpclient.NewManager(mcpclient.Config{Servers: map[string]mcpclient.ServerConfig{"keep": {URL: httpServer.URL}}}, nil)
	t.Cleanup(func() { _ = mgr.Close() })
	if err := mgr.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	ref := mgr.Tools()[0].Ref
	before := hits.Load()
	home := t.TempDir()
	cfg, err := config.NewManagerWithDir(home)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Set("provider", "openai")
	cfg.Set("api_key", "sk-test")
	cfg.Set("model", "gpt-3.5-turbo")
	current := *cfg.Get()
	current.MCP = mcpclient.Config{Servers: map[string]mcpclient.ServerConfig{"keep": {URL: httpServer.URL}}}
	if err := cfg.Replace(&current); err != nil {
		t.Fatal(err)
	}
	a := &Agent{cfg: cfg, mcpClient: mgr, soul: soul.Default()}
	cloned := *cfg.Get()
	if err := a.ApplyRuntimeConfig(&cloned); err != nil {
		t.Fatal(err)
	}
	if hits.Load() != before {
		t.Fatalf("unchanged MCP server dialed again: %d -> %d", before, hits.Load())
	}
	if _, err := mgr.CallTool(context.Background(), ref, nil); err != nil {
		t.Fatalf("session lost: %v", err)
	}
}

func soulContent(s *soul.Soul) string {
	if s == nil {
		return ""
	}
	return s.Content
}
