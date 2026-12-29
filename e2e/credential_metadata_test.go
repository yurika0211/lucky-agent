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
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yurika0211/luckyagent-runtime/credentials"
	"github.com/yurika0211/luckyagent-runtime/tool"
)

func TestLauncherLegacyCredentialDiscovery(t *testing.T) { runCredentialDiscovery(t, false) }
func TestLauncherScopedCredentialApprovals(t *testing.T) { runCredentialDiscovery(t, true) }

func runCredentialDiscovery(t *testing.T, authenticated bool) {
	home := t.TempDir()
	const secret = "SYNTHETIC_PRIVATE_483"
	const factory = "create_ephemeral_credential_terminal_tool"
	const lookup = "credential_find"
	store, err := credentials.NewStore(filepath.Join(home, ".luckyagent"))
	if err != nil {
		t.Fatal(err)
	}
	if err = store.Put(context.Background(), "admin-demo", "generic", "default", secret); err != nil {
		t.Fatal(err)
	}
	if err = store.Put(context.Background(), "admin-hidden", "generic", "other", "OTHER_PRIVATE"); err != nil {
		t.Fatal(err)
	}
	store.Close()
	fixture := filepath.Join(home, ".luckyagent", "runtime", "synthetic-boundary")
	if err := os.WriteFile(fixture, []byte("demo"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(fixture, filepath.Join(home, "demo-link")); err != nil {
		t.Fatal(err)
	}
	var stage atomic.Int32
	tmp := regexp.MustCompile(`tmp_terminal_credential_[a-f0-9]+`)
	upstream := serveModel(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		body := string(requestBody(r))
		if strings.Contains(body, secret) || strings.Contains(body, "admin-hidden") || strings.Contains(body, "OTHER_PRIVATE") {
			t.Error("private data reached model")
		}
		if completionReviewRequest(r) {
			writeCompletion(w, `{"status":"complete","reason":"operation completed","evidence":["mediated-ok"]}`)
			return
		}
		var envelope struct{ Tools []json.RawMessage }
		_ = json.Unmarshal([]byte(body), &envelope)
		if len(envelope.Tools) == 0 || sessionRecapRequest(r) {
			writeCompletion(w, "summary")
			return
		}
		n := stage.Add(1)
		call := func(name, args string) { writeToolCompletion(w, fmt.Sprintf("step%d", n), name, args) }
		switch n {
		case 1:
			call("capability_find", `{"query":"terminal","type":"tool"}`)
		case 2:
			if !strings.Contains(body, "tool:"+lookup) || !strings.Contains(body, "tool:"+factory) {
				t.Error("terminal discovery missing credential tools")
			}
			call("tool_load", `{"ids":["tool:credential_find"]}`)
		case 3:
			call(lookup, `{"query":"admin"}`)
		case 4:
			if !strings.Contains(body, "admin-demo") || !strings.Contains(body, "immediately before use") {
				t.Error("no legacy result")
				http.Error(w, "fixture stopped", 401)
				return
			}
			call("tool_load", `{"ids":["tool:create_ephemeral_credential_terminal_tool"]}`)
		case 5:
			call(factory, `{"name":"demo-check","description":"Check synthetic input","credential_ref":"admin-demo","command_template":"test -n \"$DEMO_ADMIN\" && test ! -r \"$HOME/demo-link\" && printf mediated-ok","env_name":"DEMO_ADMIN","ttl_seconds":60}`)
		case 6:
			name := tmp.FindString(body)
			if name == "" {
				t.Error("missing session tool")
				http.Error(w, "fixture stopped", 401)
				return
			}
			call("tool_load", fmt.Sprintf(`{"ids":["tool:%s"]}`, name))
		case 7:
			if name := tmp.FindString(body); name != "" {
				call(name, "{}")
			} else {
				http.Error(w, "missing wrapper", 401)
			}
		default:
			writeCompletion(w, "The synthetic terminal check completed and returned mediated-ok.")
		}
	})
	cfg := chatConfig(upstream.URL+"/v1", "sk-e2e")
	const owner = "synthetic-owner"
	const foreign = "synthetic-other"
	if authenticated {
		cfg["server"] = map[string]any{"api_keys": []string{owner, foreign}, "rate_limit": 300}
	}
	writeConfig(t, home, cfg)
	srv := startServeWithEnv(t, home, "LH_CAPABILITY_ROUTING=true")
	defer srv.stop(t)
	request := func(method, path, key string, body any) []byte {
		t.Helper()
		b, _ := json.Marshal(body)
		req, _ := http.NewRequest(method, srv.baseURL()+"/api/v1/"+path, bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		if authenticated {
			req.Header.Set("X-API-Key", key)
		}
		resp, e := http.DefaultClient.Do(req)
		if e != nil {
			t.Fatal(e)
		}
		defer resp.Body.Close()
		result, e := io.ReadAll(resp.Body)
		if e != nil || resp.StatusCode != 200 || bytes.Contains(result, []byte(secret)) {
			t.Fatalf("failed %s %s (%d)", method, path, resp.StatusCode)
		}
		return result
	}
	request("POST", "commands", owner, map[string]string{"command": "set", "args": "dev"})
	run := func(key string, want int, remember bool) {
		t.Helper()
		stage.Store(0)
		data, _ := json.Marshal(map[string]any{"message": "Use the saved admin credential for a terminal demo check. Report the result.", "auto_approve": true, "max_iterations": 12})
		type response struct {
			code int
			data []byte
		}
		done := make(chan response, 1)
		ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
		defer cancel()
		go func() {
			req, _ := http.NewRequestWithContext(ctx, "POST", srv.baseURL()+"/api/v1/chat/sync", bytes.NewReader(data))
			req.Header.Set("Content-Type", "application/json")
			if authenticated {
				req.Header.Set("X-API-Key", key)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				done <- response{}
				return
			}
			defer resp.Body.Close()
			b, _ := io.ReadAll(resp.Body)
			done <- response{resp.StatusCode, b}
		}()
		count := 0
		var sid string

		for {
			select {
			case <-ctx.Done():
				t.Fatal("chat timeout", stage.Load(), count)
			case result := <-done:
				if result.code != 200 || count != want || stage.Load() < 8 {
					t.Fatal("incomplete chat", result.code, count, stage.Load(), want, remember)
				}
				messages := readSessionMessages(t, home, sid)
				verified := false
				for _, m := range messages {
					content := fmt.Sprint(m["content"])
					if strings.Contains(content, secret) || strings.Contains(content, "admin-hidden") {
						t.Fatal("private data in history")
					}
					if m["role"] == "tool" && tmp.MatchString(fmt.Sprint(m["name"])) && strings.Contains(content, "mediated-ok") {
						verified = true
					}
				}
				if !verified || strings.Contains(srv.out.String(), secret) {
					t.Fatal("mediation or redaction failed")
				}
				return
			// Leave room for setup, chat and all three approval POSTs in the
			// shared 60-request window even when the full 35s deadline is used.
			case <-time.After(750 * time.Millisecond):
				var pending struct{ Approvals []tool.PendingApproval }
				if err := json.Unmarshal(request("GET", "approvals", key, nil), &pending); err != nil {
					t.Fatal(err)
				}
				for _, p := range pending.Approvals {
					name, _ := p.Params["tool"].(string)
					if count == 0 {
						sid = p.SessionID
					}
					if sid == "" || p.SessionID != sid || count > 2 || count == 0 && name != lookup || count == 1 && name != factory || count == 2 && !tmp.MatchString(name) {
						t.Fatal("unexpected approval", count, name)
					}
					decision := "allow"
					if authenticated {
						other := foreign
						if key == foreign {
							other = owner
						}
						if bytes.Contains(request("GET", "approvals", other, nil), []byte(p.ID)) {
							t.Fatal("foreign request exposed")
						}
						if count > 0 {
							if len(p.Options) != 4 {
								t.Fatal("missing credential choices")
							}
							if remember {
								decision = "allow_always"
							}
						}
					}
					request("POST", "approvals", key, map[string]any{"provider": p.Provider, "approval_id": p.ID, "decision": decision})
					count++
				}
			}
		}
	}

	run(owner, 3, authenticated)
	if authenticated {
		run(owner, 1, false)
		run(foreign, 3, false)
		var saved struct{ Rules []credentials.Rule }
		if bytes.Contains(request("GET", "credential-rules", foreign, nil), []byte("admin-demo")) {
			t.Fatal("cross-principal rule leak")
		}
		if err := json.Unmarshal(request("GET", "credential-rules", owner, nil), &saved); err != nil || len(saved.Rules) != 2 {
			t.Fatal("expected two exact grants")
		}
		for _, rule := range saved.Rules {
			request("DELETE", "credential-rules", owner, map[string]string{"id": rule.ID})
		}
		run(owner, 3, false)
	}
}
