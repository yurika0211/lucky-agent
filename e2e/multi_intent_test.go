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

// A real launcher, real Aestus and opt-in loopback Qwen. The local provider
// forwards the original query unchanged. It may give the answer only after
// observing both the note and the loaded skill in this turn.
func TestLauncherMultiIntentRecall(t *testing.T) {
	if os.Getenv("LH_TEST_LOCAL_EMBEDDING") != "1" {
		t.Skip("requires local Qwen embedding server")
	}
	home := t.TempDir()
	skills := filepath.Join(home, ".luckyagent", "skills")
	for name, summary := range map[string]string{
		"rail-booking":     "Reserve a seat on a passenger train",
		"weather-forecast": "Check local rainfall and air temperature",
		"recipe-lookup":    "Look up cooking instructions for dishes",
	} {
		dir := filepath.Join(skills, name)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		text := fmt.Sprintf("---\nname: %s\ndescription: %s\n---\n# Test\nSynthetic guide %s 341.\n", name, summary, name)
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	const original = "新幹線の予約は何時？ 新幹線の切符を買いたい"
	const train = "The bullet train reservation departs at noon from Tokyo station."
	var round atomic.Int32
	var note, loaded atomic.Bool
	upstream := serveModel(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		if sessionRecapRequest(r) {
			writeCompletion(w, "Synthetic recap.")
			return
		}
		if completionReviewRequest(r) {
			writeCompletion(w, `{"status":"complete","reason":"observed fixture","evidence":["synthetic guide"]}`)
			return
		}
		body := requestBody(r)
		var req struct {
			Messages []struct{ Content json.RawMessage }
			Tools    []struct{ Function struct{ Name string } }
		}
		if err := json.Unmarshal(body, &req); err != nil || len(req.Messages) == 0 {
			http.Error(w, "request", 400)
			return
		}
		if len(req.Tools) == 0 {
			writeCompletion(w, `{"profile":"tool_task","confidence":0.99}`)
			return
		}
		names := map[string]bool{}
		for _, tool := range req.Tools {
			names[tool.Function.Name] = true
		}
		last := req.Messages[len(req.Messages)-1].Content
		switch round.Add(1) {
		case 1:
			note.Store(bytes.Contains(body, []byte(train)))
			if !names["capability_find"] {
				t.Error("missing capability discovery")
			}
			writeToolCompletion(w, "find", "capability_find", fmt.Sprintf(`{"type":"skill","query":%q,"limit":1}`, original))
		case 2:
			if !bytes.Contains(last, []byte("skill:rail-booking")) {
				writeCompletion(w, "Index not ready.")
				return
			}
			if !names["skill_load"] {
				t.Error("missing skill loader")
			}
			writeToolCompletion(w, "load", "skill_load", `{"ids":["skill:rail-booking"]}`)
		case 3:
			loaded.Store(bytes.Contains(last, []byte("Synthetic guide rail-booking 341")))
			if note.Load() && loaded.Load() {
				writeCompletion(w, "東京発は正午です。予約手順は rail-booking を参照。")
				return
			}
			writeCompletion(w, "No evidence.")
		default:
			writeCompletion(w, "Unexpected round.")
		}
	})
	cfg := chatConfig(upstream.URL+"/v1", "sk-e2e")
	cfg["skills"] = map[string]any{"dir": skills, "auto_enable": true}
	cfg["extra"] = map[string]string{"heartbeat.enabled": "false"}
	cfg["autonomy"] = map[string]bool{"enabled": false}
	cfg["agent"] = map[string]any{"auto_approve": false, "foreground": map[string]bool{"enabled": false}}
	writeConfig(t, home, cfg)
	srv := startServeWithEnv(t, home, "LH_CAPABILITY_ROUTING=true", "LH_LOCAL_EMBEDDING=true", "LH_MULTI_INTENT_RETRIEVAL=true")
	defer srv.stop(t)
	authorizeSandbox(t, srv, "dev")
	base := srv.baseURL() + "/api/v1"
	for _, s := range []string{"Tomorrow's weather forecast predicts heavy rain, bring an umbrella.", train, "The courier will deliver the shipment on Thursday."} {
		postJSON(t, base+"/memory", map[string]any{"content": s, "category": "fact"})
	}
	start := time.Now()
	for _, query := range []string{original, "新幹線の予約は何時 新幹線の切符を買いたい", "新幹線の予約は何時"} {
		for {
			res := getJSON(t, base+"/memory/recall?q="+url.QueryEscape(query))
			if strings.Contains(fmt.Sprint(res["results"]), train) {
				break
			}
			if time.Since(start) > 30*time.Second {
				t.Fatalf("missing noon evidence for %q", query)
			}
			time.Sleep(250 * time.Millisecond)
		}
	}
	for attempt := 1; attempt <= 5; attempt++ {
		round.Store(0)
		note.Store(false)
		loaded.Store(false)
		res := postJSON(t, base+"/chat/sync", map[string]any{"message": original, "auto_approve": false})
		if !note.Load() {
			t.Fatal("missing note in chat context")
		}
		if loaded.Load() {
			answer := fmt.Sprint(res["response"])
			for _, fact := range []string{"東京", "正午", "rail-booking"} {
				if !strings.Contains(answer, fact) {
					t.Fatalf("missing %s", fact)
				}
			}
			t.Logf("compound recall and skill loaded after %d chat attempts, elapsed=%s", attempt, time.Since(start))
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Fatal("missing rail-booking at rank 1 or skill_load evidence")
}
