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
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Build and run the pinned launcher against two local fixtures. Neither
// endpoint uses the operator's server, vault, credentials or model.
func TestLauncherRetrievalObservation(t *testing.T) {
	const note = "CANARY_note: The train departs at noon."
	const query = "新幹線の予約は何時？ 新幹線の切符を買いたい"
	home := t.TempDir()
	skills := filepath.Join(home, ".luckyagent", "skills")
	dir := filepath.Join(skills, "rail-booking")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	text := "---\nname: rail-booking\ndescription: Reserve a passenger train seat\n---\n# Test\nCANARY_guide\n"
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	var requests, round atomic.Int32
	embeddings := serveModel(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		var req struct{ Input []string }
		if json.NewDecoder(r.Body).Decode(&req) != nil {
			w.WriteHeader(400)
			return
		}
		var data []map[string]any
		for n, s := range req.Input {
			vector := []int{-1, -1}
			switch {
			case strings.Contains(s, "noon") || strings.Contains(s, "何時") && !strings.Contains(s, "切符"):
				vector = []int{1, 0}
			case strings.Contains(s, "rail-booking") || strings.Contains(s, "切符") && !strings.Contains(s, "何時"):
				vector = []int{0, 1}
			}
			data = append(data, map[string]any{"index": n, "embedding": vector})
		}
		json.NewEncoder(w).Encode(map[string]any{"data": data, "model": "CANARY_model"})
	})
	var srv *runningServer
	ready := make(chan struct{})
	upstream := serveModel(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		if sessionRecapRequest(r) {
			writeCompletion(w, "Test recap.")
			return
		}
		if completionReviewRequest(r) {
			writeCompletion(w, `{"status":"complete","reason":"evidence present","evidence":["guide"]}`)
			return
		}
		body := requestBody(r)
		var req struct {
			Messages []struct{ Content json.RawMessage }
			Tools    []struct{ Function struct{ Name string } }
		}
		if json.Unmarshal(body, &req) != nil || len(req.Messages) == 0 {
			w.WriteHeader(400)
			return
		}
		if len(req.Tools) == 0 {
			writeCompletion(w, `{"profile":"tool_task","confidence":0.99}`)
			return
		}
		if bytes.Contains(body, []byte("vector_state")) || bytes.Contains(body, []byte("vector_only_selected")) {
			t.Error("telemetry sent to provider")
		}
		last := req.Messages[len(req.Messages)-1].Content
		switch round.Add(1) {
		case 1:
			if !bytes.Contains(body, []byte(note)) {
				t.Error("missing real memory evidence")
			}
			writeToolCompletion(w, "CANARY_cold", "capability_find", fmt.Sprintf(`{"query":%q,"type":"skill","limit":2}`, query))
		case 2:
			<-ready
			until := time.Now().Add(3 * time.Second)
			for !strings.Contains(srv.out.String(), "domain=tool kind=index") && time.Now().Before(until) {
				time.Sleep(10 * time.Millisecond)
			}
			writeToolCompletion(w, "CANARY_warm", "capability_find", fmt.Sprintf(`{"query":%q,"type":"skill","limit":1}`, query))
		case 3:
			if !bytes.Contains(last, []byte("skill:rail-booking")) {
				t.Error("no selected skill")
			}
			writeToolCompletion(w, "CANARY_load", "skill_load", `{"ids":["skill:rail-booking"]}`)
		default:
			if !bytes.Contains(last, []byte("CANARY_guide")) {
				t.Error("missing loaded guidance")
			}
			writeCompletion(w, "Noon. Use rail-booking.")
		}
	})
	cfg := chatConfig(upstream.URL+"/v1", "sk-e2e")
	cfg["skills"] = map[string]any{"dir": skills, "auto_enable": true}
	cfg["extra"] = map[string]string{"heartbeat.enabled": "false"}
	cfg["autonomy"] = map[string]bool{"enabled": false}
	cfg["agent"] = map[string]any{"auto_approve": false, "foreground": map[string]bool{"enabled": false}}
	writeConfig(t, home, cfg)
	srv = startServeWithEnv(t, home, "LH_LOCAL_EMBEDDING=true", "LH_EMBEDDING_URL="+embeddings.URL+"/CANARY_path",
		"LH_EMBEDDING_MODEL=CANARY_model", "LH_EMBEDDING_DIMS=2", "LH_EMBEDDING_REVISION=CANARY_rev",
		"LH_MULTI_INTENT_RETRIEVAL=true", "LH_CAPABILITY_ROUTING=true")
	close(ready)
	defer srv.stop(t)
	authorizeSandbox(t, srv, "dev")
	base := srv.baseURL() + "/api/v1"
	postJSON(t, base+"/memory", map[string]any{"content": note, "category": "fact"})
	recall := base + "/memory/recall?q=" + url.QueryEscape(query)
	if got := getJSON(t, recall); got["count"] != float64(0) {
		t.Fatal("cold index returned a hit")
	}
	until := time.Now().Add(5 * time.Second)
	for !strings.Contains(fmt.Sprint(getJSON(t, recall)["results"]), note) {
		if time.Now().After(until) {
			t.Fatal("index unavailable")
		}
		time.Sleep(20 * time.Millisecond)
	}
	result := postJSON(t, base+"/chat/sync", map[string]any{"message": query, "auto_approve": false})
	if round.Load() != 4 || result["response"] != "Noon. Use rail-booking." {
		t.Fatalf("unexpected chat workflow, rounds=%d", round.Load())
	}

	var finds, loads, batches, contextHits, recallHits int
	trace := regexp.MustCompile(`\btrace_id=([0-9]+)`)
	var chatTrace string
	for _, line := range strings.Split(srv.out.String(), "\n") {
		if !strings.Contains(line, "retrieval summary") && !strings.Contains(line, "embedding batch") && !strings.Contains(line, "capability load") {
			continue
		}
		if strings.Contains(line, "CANARY") || strings.Contains(line, "新幹線") || strings.Contains(line, "rail-booking") {
			t.Fatal("private data in retrieval events")
		}
		if strings.Contains(line, "embedding batch") {
			batches++
			continue
		}
		if strings.Contains(line, "operation=recall") {
			if strings.Contains(line, "vector_only_selected=1") {
				recallHits++
			}
			continue
		}
		id := trace.FindString(line)
		if id == "" {
			t.Fatal("missing trace")
		}
		if chatTrace == "" {
			chatTrace = id
		}
		if chatTrace != id {
			t.Error("lost chat correlation")
		}
		switch {
		case strings.Contains(line, "operation=context"):
			if strings.Contains(line, "vector_only_selected=1") {
				contextHits++
			}
		case strings.Contains(line, "operation=capability_find"):
			finds++
			if !strings.Contains(line, "intents=2") || !strings.Contains(line, "query_cache=hit") ||
				finds == 1 && !strings.Contains(line, "index_state=cold") ||
				finds == 2 && !strings.Contains(line, "vector_only_selected=1") {
				t.Error("incorrect tool source")
			}
		case strings.Contains(line, "operation=skill_load") && strings.Contains(line, "status=ok"):
			loads++
		}
	}
	t.Logf("rounds=%d finds=%d loads=%d recall_hits=%d context_hits=%d batches=%d requests=%d", round.Load(), finds, loads, recallHits, contextHits, batches, requests.Load())
	if finds != 2 || loads != 1 || recallHits < 1 || contextHits < 1 || batches != int(requests.Load()) || batches == 0 {
		t.Fatal("wrong telemetry counts")
	}
}
