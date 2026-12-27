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

func TestLauncherLegacyCredentialDiscovery(t *testing.T) {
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
	writeConfig(t, home, chatConfig(upstream.URL+"/v1", "sk-e2e"))
	srv := startServeWithEnv(t, home, "LH_CAPABILITY_ROUTING=true")
	defer srv.stop(t)
	authorizeSandbox(t, srv, "dev")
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
	url := srv.baseURL() + "/api/v1/approvals"
	for {
		select {
		case <-ctx.Done():
			t.Fatal("chat timeout", stage.Load(), count)
		case result := <-done:
			if result.code != 200 || count != 3 || stage.Load() < 8 {
				t.Fatal("incomplete chat", result.code, count, stage.Load())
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
			resp, err := http.Get(url)
			if err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != http.StatusOK {
				resp.Body.Close()
				t.Fatalf("approval GET status=%d stage=%d approvals=%d", resp.StatusCode, stage.Load(), count)
			}
			var pending struct{ Approvals []tool.PendingApproval }
			err = json.NewDecoder(resp.Body).Decode(&pending)
			resp.Body.Close()
			if err != nil {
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
				postJSON(t, url, map[string]any{"provider": p.Provider, "approval_id": p.ID, "decision": "allow"})
				count++
			}
		}
	}
}
