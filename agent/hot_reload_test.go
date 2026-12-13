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
	plugins "github.com/yurika0211/luckyagent-plugins"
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

// mcpFixtureServer serves one "echo" tool over streamable HTTP and counts the
// requests it receives, so a test can tell a redial from an untouched session.
func mcpFixtureServer(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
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
	return httpServer, &hits
}

func mcpReloadConfig(t *testing.T, host mcpclient.Config) *config.Manager {
	t.Helper()
	cfg, err := config.NewManagerWithDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg.Set("provider", "openai")
	cfg.Set("api_key", "sk-test")
	cfg.Set("model", "gpt-3.5-turbo")
	current := *cfg.Get()
	current.MCP = host
	if err := cfg.Replace(&current); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestApplyRuntimeConfigLeavesUnchangedMCPSession(t *testing.T) {
	httpServer, hits := mcpFixtureServer(t)
	host := mcpclient.Config{Servers: map[string]mcpclient.ServerConfig{"keep": {URL: httpServer.URL}}}
	mgr := mcpclient.NewManager(host, nil)
	t.Cleanup(func() { _ = mgr.Close() })
	if err := mgr.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	ref := mgr.Tools()[0].Ref
	before := hits.Load()
	cfg := mcpReloadConfig(t, host)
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

// Plugin MCP servers exist only in Manager.Configured(), never in config.json.
// A config reload (a model switch, say) must not reconcile them away.
func TestApplyRuntimeConfigKeepsTrustedPluginMCPServer(t *testing.T) {
	httpServer, hits := mcpFixtureServer(t)
	host := mcpclient.Config{Servers: map[string]mcpclient.ServerConfig{"keep": {URL: httpServer.URL}}}
	a := &Agent{plugins: &pluginRuntime{
		bundles: []*plugins.Bundle{
			{Manifest: plugins.Manifest{Name: "demo"}, MCPServers: map[string]plugins.MCPServer{"srv": {URL: httpServer.URL}}},
			{Manifest: plugins.Manifest{Name: "untrusted"}, MCPServers: map[string]plugins.MCPServer{"srv": {URL: httpServer.URL}}},
		},
		trusted: map[string]bool{"demo": true},
	}}
	const pluginServer = "demo.srv"
	// Startup: host catalog merged with the plugin's, then dialed.
	mgr := mcpclient.NewManager(a.pluginMCPConfig(host), nil)
	t.Cleanup(func() { _ = mgr.Close() })
	if err := mgr.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, ok := mgr.Configured().Servers[pluginServer]; !ok {
		t.Fatalf("startup catalog lacks the plugin server: %v", mgr.Configured().Servers)
	}
	var pluginRef mcpclient.ToolRef
	for _, d := range mgr.Tools() {
		if d.Ref.Server == pluginServer {
			pluginRef = d.Ref
		}
	}
	if pluginRef.Server == "" {
		t.Fatal("plugin MCP server did not connect")
	}
	before := hits.Load()

	cfg := mcpReloadConfig(t, host)
	a.cfg, a.mcpClient, a.soul = cfg, mgr, soul.Default()
	cloned := *cfg.Get()
	cloned.Model = "gpt-4o" // any reload, not an MCP edit
	if err := a.ApplyRuntimeConfig(&cloned); err != nil {
		t.Fatal(err)
	}
	servers := mgr.Configured().Servers
	if _, ok := servers[pluginServer]; !ok {
		t.Fatalf("config reload dropped the plugin MCP server: %v", servers)
	}
	if _, ok := servers["untrusted.srv"]; ok {
		t.Fatal("an untrusted plugin's MCP server entered the catalog")
	}
	if _, ok := servers["keep"]; !ok {
		t.Fatal("config reload dropped the host MCP server")
	}
	if hits.Load() != before {
		t.Fatalf("unchanged servers were dialed again: %d -> %d", before, hits.Load())
	}
	if _, err := mgr.CallTool(context.Background(), pluginRef, nil); err != nil {
		t.Fatalf("plugin session lost: %v", err)
	}
}

func TestDesiredMCPCatalogHostWinsNameCollision(t *testing.T) {
	a := &Agent{plugins: &pluginRuntime{
		bundles: []*plugins.Bundle{{Manifest: plugins.Manifest{Name: "demo"}, MCPServers: map[string]plugins.MCPServer{"srv": {URL: "http://plugin.example"}}}},
		trusted: map[string]bool{"demo": true},
	}}
	host := mcpclient.Config{Servers: map[string]mcpclient.ServerConfig{"demo.srv": {URL: "http://host.example"}}}
	got := a.desiredMCPCatalog(host).Servers
	if len(got) != 1 || got["demo.srv"].URL != "http://host.example" {
		t.Fatalf("host server did not win: %#v", got)
	}
	if host.Servers["demo.srv"].URL != "http://host.example" || len(host.Servers) != 1 {
		t.Fatal("desiredMCPCatalog mutated its input")
	}
}

func soulContent(s *soul.Soul) string {
	if s == nil {
		return ""
	}
	return s.Content
}
