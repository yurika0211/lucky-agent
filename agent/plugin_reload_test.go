package agent

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	plugins "github.com/yurika0211/luckyagent-plugins"
	"github.com/yurika0211/luckyagent-runtime/config"
	"github.com/yurika0211/luckyagent-runtime/mcpclient"
	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/tool"
)

// mcpEchoServer serves one MCP tool "echo" that answers with text.
func mcpEchoServer(t *testing.T, text string) string {
	t.Helper()
	server := mcp.NewServer(&mcp.Implementation{Name: "reload-test", Version: "1"}, nil)
	server.AddTool(&mcp.Tool{Name: "echo", InputSchema: map[string]any{"type": "object"}}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}, nil
	})
	h := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{Stateless: true}))
	t.Cleanup(h.Close)
	return h.URL
}

// deadMCPURL is an address nothing listens on, so dialing it fails fast.
func deadMCPURL(t *testing.T) string {
	t.Helper()
	h := httptest.NewServer(http.NotFoundHandler())
	url := h.URL
	h.Close()
	return url
}

func pluginMCPFixture(t *testing.T, servers map[string]string) string {
	t.Helper()
	var parts []string
	for name, url := range servers {
		parts = append(parts, fmt.Sprintf("%q:{\"type\":\"http\",\"url\":%q}", name, url))
	}
	return pluginFixture(t, map[string]string{".mcp.json": "{\"mcpServers\":{" + strings.Join(parts, ",") + "}}"})
}

func upgradePluginFixture(t *testing.T, mgr *plugins.Manager, root string) {
	t.Helper()
	if _, err := mgr.Install(context.Background(), root, plugins.InstallOptions{Trust: true, Replace: true}); err != nil {
		t.Fatal(err)
	}
}

func callPluginMCP(t *testing.T, a *Agent, server string) (string, error) {
	t.Helper()
	return a.Tools().CallWithContext(tool.MCPToolName(server, "echo"), nil, tool.ExecutionContext{Context: context.Background(), AutoApprove: true})
}

func newPluginMCPAgent(t *testing.T, cfg *config.Manager) *Agent {
	t.Helper()
	a, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	authorizeTestAgentSandbox(t, a)
	return a
}

func TestPluginReloadFailedMCPLeavesNothingConnectedOrPublished(t *testing.T) {
	cfg := pluginTestConfig(t)
	oneURL := mcpEchoServer(t, "one")
	twoURL := mcpEchoServer(t, "two")
	mgr := installPluginFixture(t, cfg, pluginMCPFixture(t, map[string]string{"docs": oneURL}), true)
	a := newPluginMCPAgent(t, cfg)
	if out, err := callPluginMCP(t, a, "fixture.docs"); err != nil || out != "one" {
		t.Fatalf("startup server: %q %v", out, err)
	}
	before := a.currentPlugins()

	// docs is replaced by a new URL (dialed first, succeeds), extra is new and
	// fine, zbad fails last. Everything the reconcile did must be undone.
	upgradePluginFixture(t, mgr, pluginMCPFixture(t, map[string]string{"docs": twoURL, "extra": twoURL, "zbad": deadMCPURL(t)}))
	if err := a.ReloadPlugins(); err == nil {
		t.Fatal("reload with an unreachable MCP server succeeded")
	}
	if a.currentPlugins() != before {
		t.Fatal("failed reload published the new generation")
	}
	if out, err := callPluginMCP(t, a, "fixture.docs"); err != nil || out != "one" {
		t.Fatalf("replaced server was not restored to its previous configuration: %q %v", out, err)
	}
	if _, err := callPluginMCP(t, a, "fixture.extra"); err == nil {
		t.Fatal("server connected by the failed reload is still callable")
	}
	if _, ok := a.Tools().Get(tool.MCPToolName("fixture.extra", "echo")); ok {
		t.Fatal("server connected by the failed reload still has a tool")
	}
	catalog := a.mcpClient.Configured().Servers
	if _, ok := catalog["fixture.extra"]; ok || catalog["fixture.docs"].URL != oneURL {
		t.Fatalf("catalog was not restored: %+v", catalog)
	}
	// catalog == connected set: every connected server is in the catalog.
	for _, status := range a.MCPAdmin().Status() {
		if status.State != "connected" {
			continue
		}
		if _, ok := catalog[status.Name]; !ok {
			t.Fatalf("server %s is connected but not in the catalog", status.Name)
		}
	}
}

func TestPluginReloadRemovedMCPServerIsDisconnected(t *testing.T) {
	cfg := pluginTestConfig(t)
	mgr := installPluginFixture(t, cfg, pluginMCPFixture(t, map[string]string{"docs": mcpEchoServer(t, "one")}), true)
	a := newPluginMCPAgent(t, cfg)
	if err := mgr.Remove("fixture"); err != nil {
		t.Fatal(err)
	}
	if err := a.ReloadPlugins(); err != nil {
		t.Fatal(err)
	}
	if _, err := callPluginMCP(t, a, "fixture.docs"); err == nil {
		t.Fatal("uninstalled plugin's MCP server is still callable")
	}
	if _, ok := a.mcpClient.Configured().Servers["fixture.docs"]; ok {
		t.Fatal("uninstalled plugin's MCP server is still in the catalog")
	}
}

func TestPluginReloadKeepsHostMCPServerWithSameName(t *testing.T) {
	cfg := pluginTestConfig(t)
	hostURL := mcpEchoServer(t, "host")
	c := cfg.Get()
	c.MCP = mcpclient.Config{Servers: map[string]mcpclient.ServerConfig{"fixture.docs": {URL: hostURL}}}
	cfg.SetConfig(c)
	mgr := installPluginFixture(t, cfg, pluginMCPFixture(t, map[string]string{"docs": mcpEchoServer(t, "plugin")}), true)
	a := newPluginMCPAgent(t, cfg)
	if out, err := callPluginMCP(t, a, "fixture.docs"); err != nil || out != "host" {
		t.Fatalf("host entry must win at startup: %q %v", out, err)
	}
	upgradePluginFixture(t, mgr, pluginMCPFixture(t, map[string]string{"docs": mcpEchoServer(t, "plugin v2")}))
	if err := a.ReloadPlugins(); err != nil {
		t.Fatal(err)
	}
	if got := a.mcpClient.Configured().Servers["fixture.docs"].URL; got != hostURL {
		t.Fatalf("hot reload replaced the host server: %q", got)
	}
	if out, err := callPluginMCP(t, a, "fixture.docs"); err != nil || out != "host" {
		t.Fatalf("host server lost after upgrade: %q %v", out, err)
	}
	if err := mgr.Remove("fixture"); err != nil {
		t.Fatal(err)
	}
	if err := a.ReloadPlugins(); err != nil {
		t.Fatal(err)
	}
	if out, err := callPluginMCP(t, a, "fixture.docs"); err != nil || out != "host" {
		t.Fatalf("host server lost after uninstall: %q %v", out, err)
	}
}

func TestMergePluginMCPHostWinsAndReportsContribution(t *testing.T) {
	host := mcpclient.Config{Servers: map[string]mcpclient.ServerConfig{"p.a": {URL: "http://host"}, "other": {URL: "http://other"}}}
	generation := newPluginRuntime()
	generation.mcpServers["p.a"] = mcpclient.ServerConfig{URL: "http://plugin-a"}
	generation.mcpServers["p.b"] = mcpclient.ServerConfig{URL: "http://plugin-b"}
	merged, contributed := mergePluginMCP(host, generation)
	if merged.Servers["p.a"].URL != "http://host" || merged.Servers["p.b"].URL != "http://plugin-b" || merged.Servers["other"].URL != "http://other" {
		t.Fatalf("merged: %+v", merged.Servers)
	}
	if _, ok := contributed["p.a"]; ok || len(contributed) != 1 {
		t.Fatalf("contributed: %v", contributed)
	}
	if host.Servers["p.b"].URL != "" {
		t.Fatal("host catalog was mutated")
	}
	if merged, _ := mergePluginMCP(host, nil); len(merged.Servers) != 2 {
		t.Fatal("nil generation must leave the host catalog alone")
	}
}

func TestReconcileMCPStopsOnCanceledContext(t *testing.T) {
	m := mcpclient.NewManager(mcpclient.Config{}, nil)
	defer m.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	next := mcpclient.Config{Servers: map[string]mcpclient.ServerConfig{"late": {URL: mcpEchoServer(t, "x")}}}
	if err := reconcileMCP(ctx, m, next); err == nil {
		t.Fatal("canceled reconcile succeeded")
	}
	if _, ok := m.Configured().Servers["late"]; ok {
		t.Fatal("canceled reconcile left the new catalog configured")
	}
}

func TestPluginQuarantineKeepsStartupAndReloadAlive(t *testing.T) {
	cfg := pluginTestConfig(t)
	root := pluginFixture(t, map[string]string{"commands/Review.md": "---\ndescription: Review\n---\nbody"})
	mgr := installPluginFixture(t, cfg, root, false)
	installed, err := mgr.Get("fixture")
	if err != nil {
		t.Fatal(err)
	}
	a, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if !a.HasPluginCommand("/fixture:Review") {
		t.Fatal("plugin missing before tampering")
	}
	if err := os.WriteFile(filepath.Join(installed.Bundle.Root, ".lucky-plugin", "plugin.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := a.ReloadPlugins(); err != nil {
		t.Fatalf("one tampered plugin rejected the whole reload: %v", err)
	}
	if a.HasPluginCommand("/fixture:Review") {
		t.Fatal("tampered plugin stayed active")
	}
	b, err := New(cfg)
	if err != nil {
		t.Fatalf("one tampered plugin makes agent construction fail: %v", err)
	}
	defer b.Close()
	if b.HasPluginCommand("/fixture:Review") {
		t.Fatal("tampered plugin was loaded at startup")
	}
}

func TestPluginReloadKeepsPreviousGenerationWhenPromptValidationFails(t *testing.T) {
	cfg := pluginTestConfig(t)
	mgr := installPluginFixture(t, cfg, pluginFixture(t, map[string]string{
		"skills/review/SKILL.md": "---\nname: review\ndescription: Review changed code\n---\nInspect the requested code.",
	}), false)
	a := &Agent{cfg: cfg, tools: tool.NewRegistry()}
	if err := a.preparePlugins(); err != nil {
		t.Fatal(err)
	}
	before := a.currentPlugins()
	if _, err := mgr.Install(context.Background(), pluginFixture(t, map[string]string{
		"commands/Bad.md": "---\npermission_mode: bypass\n---\nbody",
	}), plugins.InstallOptions{Replace: true}); err != nil {
		t.Fatal(err)
	}
	if err := a.ReloadPlugins(); err == nil {
		t.Fatal("reload accepted a prompt with execution-policy metadata")
	}
	if a.currentPlugins() != before || !containsSkill(a, "fixture:review") {
		t.Fatal("failed validation replaced the previous generation")
	}
}

// providerContextProbe runs fn inside the turn, with the context the turn
// passes to the provider.
type providerContextProbe struct {
	pluginRecordingProvider
	fn func(ctx context.Context)
}

func (p *providerContextProbe) ChatWithOptions(ctx context.Context, messages []provider.Message, opts provider.CallOptions) (*provider.Response, error) {
	p.fn(ctx)
	return p.pluginRecordingProvider.ChatWithOptions(ctx, messages, opts)
}

func TestPluginRunLoopPinsGenerationForPluginAgent(t *testing.T) {
	cfg := pluginTestConfig(t)
	mgr := installPluginFixture(t, cfg, pluginFixture(t, map[string]string{"agents/reviewer.md": "---\ndescription: reviewer\n---\nReview."}), false)
	a, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	authorizeTestAgentSandbox(t, a)
	probe := &providerContextProbe{}
	var pinned, current *pluginRuntime
	probe.fn = func(ctx context.Context) {
		if err := mgr.Remove("fixture"); err != nil {
			t.Error(err)
		}
		if err := a.ReloadPlugins(); err != nil {
			t.Error(err)
		}
		pinned, current = a.pluginsFrom(ctx), a.currentPlugins()
	}
	a.providerMu.Lock()
	a.provider = probe
	a.providerMu.Unlock()
	sess := a.Sessions().New()
	loopCfg := DefaultLoopConfig()
	loopCfg.SessionID = sess.ID
	loopCfg.MaxIterations = 1
	if _, err := a.RunLoopWithSessionInput(context.Background(), sess, TextUserTurnInput("hello"), loopCfg); err != nil {
		t.Fatal(err)
	}
	if pinned == nil || current == nil {
		t.Fatal("probe did not run")
	}
	if _, ok := pinned.agents["fixture:reviewer"]; !ok {
		t.Fatal("the turn did not keep the generation it started with")
	}
	if _, ok := current.agents["fixture:reviewer"]; ok {
		t.Fatal("reload inside the turn did not publish a new generation")
	}
}

func goroutineStacks(substr string) bool {
	buf := make([]byte, 1<<20)
	buf = buf[:runtime.Stack(buf, true)]
	return strings.Contains(string(buf), substr)
}

func pluginPollerGoroutines() int {
	buf := make([]byte, 1<<20)
	buf = buf[:runtime.Stack(buf, true)]
	return strings.Count(string(buf), "pollPlugins")
}

func TestPluginWatchStopWaitsForPoller(t *testing.T) {
	cfg := pluginTestConfig(t)
	a := &Agent{cfg: cfg, tools: tool.NewRegistry()}
	if err := a.preparePlugins(); err != nil {
		t.Fatal(err)
	}
	a.ensureLifecycle()
	// Park the poller inside a reload: it cannot exit until the lock is freed.
	a.resources.pluginReload.Lock()
	unlocked := false
	defer func() {
		if !unlocked {
			a.resources.pluginReload.Unlock()
		}
	}()
	stop := a.StartPluginWatch(5 * time.Millisecond)
	installPluginFixture(t, cfg, pluginFixture(t, map[string]string{"commands/Review.md": "---\ndescription: r\n---\nbody"}), false)
	deadline := time.Now().Add(30 * time.Second)
	for !goroutineStacks("ReloadPluginsContext") {
		if time.Now().After(deadline) {
			t.Fatal("poller never started a reload")
		}
		time.Sleep(5 * time.Millisecond)
	}
	returned := make(chan struct{})
	go func() {
		stop()
		close(returned)
	}()
	select {
	case <-returned:
		t.Fatal("stop returned while the poller goroutine was still running")
	case <-time.After(100 * time.Millisecond):
	}
	a.resources.pluginReload.Unlock()
	unlocked = true
	select {
	case <-returned:
	case <-time.After(30 * time.Second):
		t.Fatal("stop did not return after the poller left")
	}
	if n := pluginPollerGoroutines(); n != 0 {
		t.Fatalf("%d poller goroutines still running", n)
	}
	stop() // idempotent
}

func TestAgentCloseStopsPluginWatch(t *testing.T) {
	a, err := New(pluginTestConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	_ = a.StartPluginWatch(5 * time.Millisecond)
	deadline := time.Now().Add(30 * time.Second)
	for pluginPollerGoroutines() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("poller did not start")
		}
		time.Sleep(time.Millisecond)
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	if n := pluginPollerGoroutines(); n != 0 {
		t.Fatalf("Close returned with %d poller goroutines still running", n)
	}
	// A watch started after Close must not leave a goroutine behind either.
	stop := a.StartPluginWatch(5 * time.Millisecond)
	stop()
	if n := pluginPollerGoroutines(); n != 0 {
		t.Fatalf("watch after Close left %d poller goroutines", n)
	}
}
