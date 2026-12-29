package agent

import (
	"os"
	"path/filepath"
	"testing"

	plugins "github.com/yurika0211/luckyagent-plugins"
	"github.com/yurika0211/luckyagent-runtime/tool"
)

func TestTencentMapBrokerGateIsScopedToAPI(t *testing.T) {
	name := tool.MCPToolName(tencentMapServer, "tmap_geocode")
	status := tool.MCPToolName(tencentMapServer, "tmap_status")
	t.Setenv(plugins.TencentMapCatalogEnv, "")
	if isBrokeredPluginTool(name) {
		t.Fatal("legacy MCP was routed into the broker without a deployment scope")
	}
	t.Setenv(plugins.TencentMapCatalogEnv, "api")
	if !requiresCredentialToolApproval(name) || isBrokeredPluginTool(status) {
		t.Fatal("API data must use the credential gate and status must remain separate")
	}
}

func TestTencentMapPrivateIndexAffectsOnlyAPIWatcher(t *testing.T) {
	home := t.TempDir()
	t.Setenv(plugins.TencentMapCatalogEnv, "")
	shared := hostPluginFingerprint(home)
	profile := plugins.TencentMapAPIRoot(home)
	if err := os.MkdirAll(profile, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv(plugins.TencentMapCatalogEnv, "api")
	before := hostPluginFingerprint(home)
	if err := os.WriteFile(filepath.Join(profile, "index.json"), []byte("{\"version\":1,\"entries\":[]}"), 0600); err != nil {
		t.Fatal(err)
	}
	if before == hostPluginFingerprint(home) {
		t.Fatal("API watcher missed an isolated catalog change")
	}
	t.Setenv(plugins.TencentMapCatalogEnv, "")
	if shared != hostPluginFingerprint(home) {
		t.Fatal("private catalog changed the shared watch fingerprint")
	}
}
