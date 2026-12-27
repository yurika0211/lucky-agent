//go:build e2e

package e2e

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Exercises the release dependency graph in a separate loopback-only process.
// The chat endpoint is scripted locally. Only embeddings use the real model.
func TestLauncherLocalSemanticRecall(t *testing.T) {
	if os.Getenv("LH_TEST_LOCAL_EMBEDDING") != "1" {
		t.Skip("requires local Qwen embedding server")
	}
	home := t.TempDir()
	path := filepath.Join(home, "fixture.txt")
	if err := os.WriteFile(path, []byte("synthetic receipt 341"), 0600); err != nil {
		t.Fatal(err)
	}
	var stage atomic.Int32
	upstream := serveModel(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		if sessionRecapRequest(r) {
			writeCompletion(w, "Synthetic receipt.")
			return
		}
		if completionReviewRequest(r) {
			writeCompletion(w, `{"status":"complete","reason":"read synthetic file","evidence":["synthetic receipt 341"]}`)
			return
		}
		body := requestBody(r)
		var req struct {
			Tools []struct{ Function struct{ Name string } }
		}
		if err := json.Unmarshal(body, &req); err != nil {
			t.Error(err)
			http.Error(w, "request", 400)
			return
		}
		if len(req.Tools) == 0 {
			writeCompletion(w, `{"profile":"tool_task","confidence":0.95}`)
			return
		}
		names := map[string]bool{}
		for _, v := range req.Tools {
			names[v.Function.Name] = true
		}
		switch stage.Add(1) {
		case 1:
			if !names["capability_find"] || names["file_read"] {
				t.Errorf("unexpected initial schemas %d", len(names))
			}
			writeToolCompletion(w, "discover", "capability_find", `{"type":"tool","query":"file_read","limit":1}`)
		case 2:
			if !names["tool_load"] || !bytes.Contains(body, []byte("tool:file_read")) {
				t.Error("no discovery result")
			}
			writeToolCompletion(w, "load", "tool_load", `{"ids":["tool:file_read"]}`)
		case 3:
			if !names["file_read"] {
				t.Error("loaded schema missing")
			}
			writeToolCompletion(w, "read", "file_read", fmt.Sprintf(`{"path":%q}`, path))
		default:
			if !bytes.Contains(body, []byte("synthetic receipt 341")) {
				t.Error("missing tool observation")
			}
			writeCompletion(w, "receipt verified")
		}
	})
	writeConfig(t, home, chatConfig(upstream.URL+"/v1", "sk-e2e"))
	srv := startServeWithEnv(t, home, "LH_CAPABILITY_ROUTING=true", "LH_LOCAL_EMBEDDING=true")
	defer srv.stop(t)
	authorizeSandbox(t, srv, "dev")
	base := srv.baseURL() + "/api/v1"
	const text = "Tomorrow's weather forecast predicts heavy rain, bring an umbrella."
	postJSON(t, base+"/memory", map[string]any{"content": text, "category": "fact"})
	endpoint := base + "/memory/recall?q=" + url.QueryEscape("明天的降水概率是多少")
	start := time.Now()
	first := getJSON(t, endpoint)
	firstElapsed := time.Since(start)
	if firstElapsed > time.Second || first["count"] != float64(0) {
		t.Fatalf("unexpected cold path %s, count=%v", firstElapsed, first["count"])
	}
	for {
		time.Sleep(200 * time.Millisecond)
		result := getJSON(t, endpoint)
		if result["count"] == float64(1) && strings.Contains(fmt.Sprint(result["results"]), text) {
			break
		}
		if time.Since(start) > 20*time.Second {
			t.Fatal("no semantic result after index warmup")
		}
	}
	t.Logf("HTTP cold fallback=%s ready=%s", firstElapsed, time.Since(start))
	result := postJSON(t, base+"/chat/sync", map[string]any{"message": "Check the synthetic receipt using the available capabilities", "auto_approve": true})
	if result["response"] != "receipt verified" || stage.Load() != 4 {
		t.Fatalf("incomplete tool workflow, rounds=%d", stage.Load())
	}
}
