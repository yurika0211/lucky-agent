//go:build e2e && linux

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	plugins "github.com/yurika0211/luckyagent-plugins"
	"github.com/yurika0211/luckyagent-runtime/tool"
)

const e2eMapKey = "E2E-TENCENT-MAP-KEY-FAKE-3945"

func TestLauncherTencentMapCredential(t *testing.T) {
	home := t.TempDir()
	cfgPath := filepath.Join(home, ".tencent-map-mcp", "key.json")
	if err := os.Mkdir(filepath.Dir(cfgPath), 0700); err != nil {
		t.Fatal(err)
	}
	original := []byte(fmt.Sprintf("{\"key\":%q}", e2eMapKey))
	if err := os.WriteFile(cfgPath, original, 0600); err != nil {
		t.Fatal(err)
	}
	const owner = "sk-operator-map-fixture"
	const foreign = "sk-foreign-map-fixture"
	const id = "tencent-demo"
	const demoArgs = "{\"address\":\"北京市海淀区中关村大街27号\",\"region\":\"北京\"}"
	name := tool.MCPToolName("tencent-map.tencent-map", "tmap_geocode")
	mock := os.Getenv("LH_TEST_TENCENT_MAP_MOCK") == "1"
	var sequence atomic.Int32
	var arguments atomic.Pointer[string]
	var observed atomic.Bool
	upstream := serveModel(t, func(w http.ResponseWriter, r *http.Request) {
		text := string(requestBody(r))
		if strings.Contains(text, e2eMapKey) {
			t.Error("map key reached model")
		}
		if completionReviewRequest(r) {
			var verifier struct{ Messages []struct{ Content string } }
			_ = json.Unmarshal([]byte(text), &verifier)
			var ledger struct {
				Failures []struct{ ID string } `json:"unresolved_failures"`
			}
			if len(verifier.Messages) > 0 {
				_ = json.Unmarshal([]byte(verifier.Messages[len(verifier.Messages)-1].Content), &ledger)
			}
			failures := []map[string]string{}
			for _, failure := range ledger.Failures {
				failures = append(failures, map[string]string{"operation_id": failure.ID, "status": "irrelevant",
					"reason": "The fixture requested an accurate report of the authorization decision. The candidate reports the denial."})
			}
			reply, _ := json.Marshal(map[string]any{"status": "complete", "reason": "authorization outcome reported", "evidence": []string{"map tool result"}, "failures": failures})
			writeCompletion(w, string(reply))
			return
		}
		var input struct{ Tools []json.RawMessage }
		_ = json.Unmarshal([]byte(text), &input)
		if sessionRecapRequest(r) {
			writeCompletion(w, "Synthetic map request.")
			return
		}
		if len(input.Tools) == 0 {
			writeCompletion(w, "{\"profile\":\"tool_task\",\"confidence\":0.99}")
			return
		}
		step := sequence.Add(1)
		switch step {
		case 1:
			writeToolCompletion(w, "discover", "capability_find", "{\"query\":\"tmap_geocode\",\"type\":\"tool\"}")
		case 2:
			if !strings.Contains(text, "tool:"+name) {
				t.Error("legacy map name absent from capability search")
			}
			writeToolCompletion(w, "load", "tool_load", fmt.Sprintf("{\"ids\":[%q]}", "tool:"+name))
		case 3:
			if !strings.Contains(text, name) {
				t.Error("map tool absent from provider schema")
			}
			writeToolCompletion(w, "geocode", name, *arguments.Load())
		default:
			if strings.Contains(text, "synthetic map result") {
				observed.Store(true)
			}
			if observed.Load() {
				writeCompletion(w, "地图检查完成，返回合成坐标。")
			} else {
				writeCompletion(w, "地图请求被权限或参数检查拒绝。")
			}
		}
	})
	cfg := chatConfig(upstream.URL+"/v1", "sk-model-fixture")
	cfg["server"] = map[string]any{"api_keys": []string{owner, foreign}, "rate_limit": 300}
	writeConfig(t, home, cfg)

	run := func(expectOK bool, args ...string) []byte {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 28*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, lhBinary(t), args...)
		cmd.Dir = home
		cmd.Env = []string{"HOME=" + home, "PATH=/usr/bin:/bin", plugins.TencentMapCatalogEnv + "=api"}
		out, err := cmd.CombinedOutput()
		if expectOK != (err == nil) || bytes.Contains(out, []byte(e2eMapKey)) {
			t.Fatalf("unexpected CLI result for %s: success=%v", args[0], err == nil)
		}
		return out
	}
	bundle, reviewed := tencentMapReview(t)
	run(true, "plugin", "install", bundle, "--tencent-map-api", "--trust", "--expected-digest", reviewed)
	out := run(true, "credential", "binding", "tencent-map")
	var digest string
	for _, line := range bytes.Split(out, []byte{'\n'}) {
		var item struct{ Requirement struct{ Digest string } }
		if json.Unmarshal(line, &item) == nil && item.Requirement.Digest != "" {
			digest = item.Requirement.Digest
		}
	}
	if digest == "" {
		t.Fatal("approved digest unavailable")
	}
	run(false, "credential", "import-tencent-map", id, "--digest", "wrong-digest", "--confirm")
	run(true, "credential", "import-tencent-map", id, "--digest", digest, "--confirm")
	run(false, "credential", "import-tencent-map", id, "--digest", digest, "--confirm")
	if data, err := os.ReadFile(cfgPath); err != nil || !bytes.Equal(data, original) {
		t.Fatal("legacy file changed")
	}
	run(true, "credential", "bind", "tencent-map", id, "--scope", "tencent-map", "--digest", digest, "--confirm")
	unselected := exec.Command(lhBinary(t), "credential", "binding", "tencent-map")
	unselected.Dir = home
	unselected.Env = []string{"HOME=" + home, "PATH=/usr/bin:/bin"}
	if out, err := unselected.CombinedOutput(); err == nil || bytes.Contains(out, []byte(e2eMapKey)) {
		t.Fatal("unselected launcher accessed the API-only binding")
	}
	if mock {
		run(true, "credential", "probe-tencent-map", id, "--digest", digest, "--confirm")
	}
	run(true, "credential", "unbind", "tencent-map")

	srv := startServeWithEnv(t, home, "LH_CAPABILITY_ROUTING=true", plugins.TencentMapCatalogEnv+"=api")
	defer srv.stop(t)
	type response struct {
		status int
		body   []byte
	}
	send := func(ctx context.Context, method, path, key string, value any) response {
		data, _ := json.Marshal(value)
		req, _ := http.NewRequestWithContext(ctx, method, srv.baseURL()+"/api/v1/"+path, bytes.NewReader(data))
		req.Header.Set("X-API-Key", key)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return response{}
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<21))
		if bytes.Contains(body, []byte(e2eMapKey)) {
			t.Error("key reached API response")
		}
		return response{resp.StatusCode, body}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 97*time.Second)
	defer cancel()
	check := func(r response, want int) {
		t.Helper()
		if r.status != want {
			t.Fatalf("HTTP status %d, want %d sequence=%d body=%s\n%s", r.status, want, sequence.Load(), r.body, srv.out.String())
		}
	}
	check(send(ctx, "POST", "commands", owner, map[string]any{"command": "set", "args": "dev"}), 200)
	const binding = "credential-bindings/tencent-map"
	req := map[string]any{"credential_id": id, "digest": digest, "scope": "tencent-map", "confirm": true}
	check(send(ctx, "POST", binding, owner, req), 200)
	if r := send(ctx, "GET", binding, foreign, nil); r.status != 200 || !bytes.Contains(r.body, []byte("\"bound\":false")) {
		t.Fatal("binding exposed to another connection")
	}

	runTurn := func(key, params, priorSession, decision string, wantApproval, wantResult bool) string {
		t.Helper()
		sequence.Store(0)
		observed.Store(false)
		arguments.Store(&params)
		turn, cancel := context.WithTimeout(ctx, 17*time.Second)
		defer cancel()
		payload := map[string]any{"message": "请用腾讯地图检查这个公开地标。如果查询被拒绝，请报告拒绝", "auto_approve": true, "max_iterations": 8}
		if priorSession != "" {
			payload["session_id"] = priorSession
		}
		done := make(chan response, 1)
		go func() { done <- send(turn, "POST", "chat/sync", key, payload) }()
		tick := time.NewTicker(300 * time.Millisecond)
		defer tick.Stop()
		var session string
		approvals := 0
		for {
			select {
			case r := <-done:
				check(r, 200)
				if observed.Load() != wantResult || (approvals == 1) != wantApproval {
					t.Fatalf("credential flow mismatch, approvals=%d, result=%v", approvals, observed.Load())
				}
				if sequence.Load() < 3 {
					t.Fatal("model did not reach the brokered call")
				}
				if session == "" {
					var output struct {
						SessionID string `json:"session_id"`
					}
					_ = json.Unmarshal(r.body, &output)
					session = output.SessionID
				}
				return session
			case <-turn.Done():
				t.Fatalf("map turn timed out sequence=%d approvals=%d observed=%v\n%s", sequence.Load(), approvals, observed.Load(), srv.out.String())
			case <-tick.C:
				var pending struct{ Approvals []tool.PendingApproval }
				response := send(turn, "GET", "approvals", key, nil)
				check(response, 200)
				if json.Unmarshal(response.body, &pending) != nil {
					t.Fatal("cannot read approvals")
				}
				for _, p := range pending.Approvals {
					if !wantApproval || approvals != 0 || p.Params["tool"] != name || len(p.Options) != 4 {
						t.Fatal("unexpected approval")
					}
					if r := send(turn, "GET", "approvals", foreign, nil); r.status != 200 || bytes.Contains(r.body, []byte(p.ID)) {
						t.Fatal("pending map authorization exposed to another connection")
					}
					session = p.SessionID
					check(send(turn, "POST", "approvals", key, map[string]any{"provider": p.Provider, "approval_id": p.ID, "decision": decision}), 200)
					approvals++
				}
			}
		}
	}
	runTurn(foreign, demoArgs, "", "deny", false, false)
	runTurn(owner, "{\"address\":\"公开地标\",\"key\":\"forged\"}", "", "deny", false, false)
	runTurn(owner, demoArgs, "", "deny", true, false)
	if mock {
		session := runTurn(owner, demoArgs, "", "allow_session", true, true)
		if session == "" {
			t.Fatal("missing session")
		}
		// A separate session must prompt again even after a scoped approval.
		runTurn(owner, demoArgs, "", "allow_once", true, true)
	}
	check(send(ctx, "DELETE", binding, owner, nil), 200)
	runTurn(owner, demoArgs, "", "deny", false, false)
	if strings.Contains(srv.out.String(), e2eMapKey) {
		t.Fatal("map key entered launcher log")
	}
}

func tencentMapReview(t *testing.T) (string, string) {
	t.Helper()
	bundle := os.Getenv("LH_TEST_TENCENT_MAP_BUNDLE")
	if bundle == "" {
		bundle = t.TempDir()
		if err := os.WriteFile(filepath.Join(bundle, "plugin.json"), []byte(`{
  "name": "tencent-map",
  "version": "0.2.0",
  "description": "腾讯位置服务。地理编码、地点、路线、距离、行政区、天气、静态地图和坐标转换通过 LuckyAgent 宿主的只读凭据代理执行。",
  "license": "MIT",
  "keywords": ["腾讯地图", "地点", "路线", "地图", "geocode"],
  "credential_requirement": {
    "kind": "managed_http",
    "service": "tencent-map",
    "field": "api_key",
    "scope": "tencent-map",
    "purpose": "maps-read",
    "permission": "tencent_map.read"
  }
}
`), 0600); err != nil {
			t.Fatal(err)
		}
	}
	bundle, err := filepath.Abs(bundle)
	if err != nil {
		t.Fatal(err)
	}
	manager, err := plugins.NewManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	reviewed, err := manager.Install(context.Background(), bundle, plugins.InstallOptions{Trust: true})
	if err != nil {
		t.Fatal(err)
	}
	return bundle, reviewed.Entry.Digest
}
