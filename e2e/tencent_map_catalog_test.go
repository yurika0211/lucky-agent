//go:build e2e && linux

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	plugins "github.com/yurika0211/luckyagent-plugins"
)

func TestLauncherTencentMapCatalogIsolation(t *testing.T) {
	home := t.TempDir()
	const key = "synthetic-catalog-verification-key"
	cfg := chatConfig("http://127.0.0.1:1/v1", "synthetic-model-key")
	cfg["server"] = map[string]any{"api_keys": []string{key}, "rate_limit": 300}
	writeConfig(t, home, cfg)
	oldBundle := legacyTencentMapFixture(t)
	newBundle, newDigest := tencentMapReview(t)
	previous := os.Getenv("LH_TEST_LEGACY_LAUNCHER")
	if previous == "" {
		previous = lhBinary(t)
	}
	run := func(binary string, profile bool, args ...string) []byte {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, binary, args...)
		cmd.Dir = home
		cmd.Env = []string{"HOME=" + home, "PATH=" + os.Getenv("PATH")}
		if profile {
			cmd.Env = append(cmd.Env, plugins.TencentMapCatalogEnv+"=api")
		}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("command %s failed: %v\n%s", args[0], err, out)
		}
		return out
	}
	run(previous, false, "plugin", "install", oldBundle, "--trust")
	index := filepath.Join(home, ".luckyagent/plugins/index.json")
	original, err := os.ReadFile(index)
	if err != nil {
		t.Fatal(err)
	}
	checkSharedIndex := func() {
		t.Helper()
		current, err := os.ReadFile(index)
		if err != nil || !bytes.Equal(current, original) {
			t.Fatal("ordinary installation index changed")
		}
	}
	older := startServeBinary(t, previous, home)
	oldStopped := false
	defer func() {
		if !oldStopped {
			older.stop(t)
		}
	}()
	legacy, err := apiMapNames(older, key)
	if err != nil || len(legacy) != 13 {
		t.Fatalf("legacy Tencent Map absent: %v", err)
	}
	out := run(lhBinary(t), true, "plugin", "list", "--json")
	if bytes.Contains(out, []byte("tencent-map")) {
		t.Fatal("uninstalled API catalog selected the shared plugin")
	}

	// The legacy process keeps watching its shared index while the operator
	// installs into the API profile. Only one CLI serve can hold this home.
	run(lhBinary(t), true, "plugin", "install", newBundle, "--tencent-map-api", "--trust", "--expected-digest", newDigest)
	if os.Getenv("LH_TEST_LEGACY_LAUNCHER") != "" {
		time.Sleep(12 * time.Second) // cross two legacy plugin-watch polls
	}
	checkSharedIndex()
	if names, err := apiMapNames(older, key); err != nil || !reflect.DeepEqual(names, legacy) {
		t.Fatalf("legacy tools or permissions changed after API catalog update: %v", err)
	}
	older.stop(t)
	oldStopped = true

	api := startServeWithEnv(t, home, plugins.TencentMapCatalogEnv+"=api")
	apiStopped := false
	defer func() {
		if !apiStopped {
			api.stop(t)
		}
	}()
	waitMapNames(t, api, key, legacy)

	// API management operations may disable and reenable only the private slot.
	run(lhBinary(t), true, "plugin", "disable", "tencent-map")
	waitMapNames(t, api, key, nil)
	run(lhBinary(t), true, "plugin", "enable", "tencent-map")
	waitMapNames(t, api, key, legacy)
	checkSharedIndex()

	// Recovery does not require restoring the index or discarding the private bundle.
	api.stop(t)
	apiStopped = true
	rollbackBinary := os.Getenv("LH_TEST_ROLLBACK_LAUNCHER")
	if rollbackBinary == "" {
		rollbackBinary = previous
	}
	rollback := startServeBinary(t, rollbackBinary, home)
	defer rollback.stop(t)
	if names, err := apiMapNames(rollback, key); err != nil || !reflect.DeepEqual(names, legacy) {
		t.Fatalf("rolled-back API cannot use the same legacy catalog: %v", err)
	}
	checkSharedIndex()
}

func apiMapNames(server *runningServer, key string) (map[string]string, error) {
	req, err := http.NewRequest("GET", server.baseURL()+"/api/v1/tools", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-API-Key", key)
	client := http.Client{Timeout: 3 * time.Second}
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, errors.New("tool metadata unavailable")
	}
	var output struct {
		Tools []struct {
			Name       string
			Permission string
		}
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 2<<20)).Decode(&output); err != nil {
		return nil, err
	}
	result := map[string]string{}
	for _, item := range output.Tools {
		if strings.HasPrefix(item.Name, "mcp_tencent-map_tencent-map_tmap_") {
			result[item.Name] = item.Permission
		}
	}
	return result, nil
}

func waitMapNames(t *testing.T, server *runningServer, key string, expected map[string]string) {
	t.Helper()
	deadline := time.Now().Add(26 * time.Second)
	for time.Now().Before(deadline) {
		names, err := apiMapNames(server, key)
		if err == nil && len(names) == len(expected) {
			for name, permission := range names {
				if _, found := expected[name]; !found {
					t.Fatal("API catalog changed a legacy tool name")
				}
				if permission != "approve" {
					t.Fatal("API broker tools lost the approval policy")
				}
			}
			return
		}
		time.Sleep(350 * time.Millisecond)
	}
	t.Fatalf("selected catalog did not expose %d tools", len(expected))
}

func legacyTencentMapFixture(t *testing.T) string {
	t.Helper()
	if path := os.Getenv("LH_TEST_LEGACY_TENCENT_MAP_BUNDLE"); path != "" {
		return path
	}
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 required for local MCP fixture")
	}
	dir := t.TempDir()
	manifest := map[string]any{
		"name": "tencent-map", "version": "0.1.1",
		"mcpServers": map[string]any{
			"tencent-map": map[string]any{
				"type": "stdio", "command": python, "args": []string{"$" + "{LUCKY_PLUGIN_ROOT}/fixture.py"},
			},
		},
	}
	data, _ := json.Marshal(manifest)
	if err := os.WriteFile(filepath.Join(dir, "plugin.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	script := `import json,sys
for line in sys.stdin:
    msg=json.loads(line)
    if 'id' not in msg:
        continue
    method=msg['method']
    if method=='initialize':
        result={'protocolVersion':msg['params']['protocolVersion'],'capabilities':{'tools':{}},'serverInfo':{'name':'fixture','version':'0.1.1'}}
    elif method=='tools/list':
        names = ('status', 'geocode', 'reverse_geocode', 'search', 'suggest', 'place_detail',
                 'direction', 'distance', 'ip_location', 'district', 'weather', 'static_map', 'coord_convert')
        result={'tools':[{'name':'tmap_'+name,'description':'Synthetic legacy Tencent Map',
                          'inputSchema':{'type':'object','properties':{}}} for name in names]}
    else:
        result={'content':[{'type':'text','text':'synthetic legacy result'}]}
    print(json.dumps({'jsonrpc':'2.0','id':msg['id'],'result':result}),flush=True)
`
	if err := os.WriteFile(filepath.Join(dir, "fixture.py"), []byte(script), 0600); err != nil {
		t.Fatal(err)
	}
	return dir
}
