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
	const pluginServer = "demo.srv"
	generation := newPluginRuntime()
	generation.mcpServers[pluginServer] = mcpclient.ServerConfig{URL: httpServer.URL}
	mgr := mcpclient.NewManager(host, nil)
	t.Cleanup(func() { _ = mgr.Close() })
	a := &Agent{plugins: generation, mcpClient: mgr}
	// Startup: host catalog merged with the plugin's, then dialed.
	if err := a.configurePluginMCP(); err != nil {
		t.Fatal(err)
	}
	if err := mgr.Start(context.Background()); err != nil {
		t.Fatal(err)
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
	a.cfg, a.soul = cfg, soul.Default()
	cloned := *cfg.Get()
	cloned.Model = "gpt-4o" // any reload, not an MCP edit
	if err := a.ApplyRuntimeConfig(&cloned); err != nil {
		t.Fatal(err)
	}
	servers := mgr.Configured().Servers
	if _, ok := servers[pluginServer]; !ok {
		t.Fatalf("config reload dropped the plugin MCP server: %v", servers)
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

// A config reload re-records which plugin servers are in the catalog. When the
// host takes a plugin server's name, a later plugin reload must not delete the
// host entry; when the host lets the name go, the plugin server comes back.
func TestApplyRuntimeConfigRecordsPluginMCPContribution(t *testing.T) {
	httpServer, _ := mcpFixtureServer(t)
	const name = "demo.srv"
	generation := newPluginRuntime()
	generation.mcpServers[name] = mcpclient.ServerConfig{URL: httpServer.URL}
	mgr := mcpclient.NewManager(mcpclient.Config{}, nil)
	t.Cleanup(func() { _ = mgr.Close() })
	a := &Agent{plugins: generation, mcpClient: mgr}
	if err := a.configurePluginMCP(); err != nil {
		t.Fatal(err)
	}
	if err := mgr.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	cfg := mcpReloadConfig(t, mcpclient.Config{})
	a.cfg, a.soul = cfg, soul.Default()

	hostOwned := *cfg.Get()
	hostOwned.MCP = mcpclient.Config{Servers: map[string]mcpclient.ServerConfig{name: {URL: httpServer.URL, TimeoutSeconds: 7}}}
	if err := a.ApplyRuntimeConfig(&hostOwned); err != nil {
		t.Fatal(err)
	}
	if got := mgr.Configured().Servers[name]; got.TimeoutSeconds != 7 {
		t.Fatalf("host entry did not win the name: %#v", got)
	}
	if _, ok := generation.mcpContributed[name]; ok {
		t.Fatal("plugin still recorded as contributing a name the host owns")
	}
	if _, ok := a.hostMCPCatalog(mgr.Configured(), generation).Servers[name]; !ok {
		t.Fatal("a plugin reload would delete the host entry")
	}

	released := *cfg.Get()
	released.MCP = mcpclient.Config{}
	if err := a.ApplyRuntimeConfig(&released); err != nil {
		t.Fatal(err)
	}
	if got, ok := mgr.Configured().Servers[name]; !ok || got.TimeoutSeconds != 0 {
		t.Fatalf("plugin server did not come back: %#v ok=%v", got, ok)
	}
	if _, ok := generation.mcpContributed[name]; !ok {
		t.Fatal("plugin contribution not recorded after the host released the name")
	}
}

func soulContent(s *soul.Soul) string {
	if s == nil {
		return ""
	}
	return s.Content
}
