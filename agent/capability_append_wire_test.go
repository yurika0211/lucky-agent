package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yurika0211/luckyagent-runtime/config"
	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/session"
	"github.com/yurika0211/luckyagent-runtime/tool"
)

// Exercise the real Responses serializer. The local server scripts only the
// model's decisions. A shared HTTP prefix is not a provider cache-hit metric.
func TestCapabilityAppendResponsesWire(t *testing.T) {
	for _, appendMode := range []bool{false, true} {
		for _, chat := range []bool{false, true} {
			t.Run(fmt.Sprintf("append=%v/chat=%v", appendMode, chat), func(t *testing.T) {
				runCapabilityResponsesWire(t, appendMode, chat, "discover")
			})
		}
	}
}

func TestAppendExactWire(t *testing.T) {
	for _, path := range []string{"exact_load", "cold_execute"} {
		t.Run(path, func(t *testing.T) { runCapabilityResponsesWire(t, true, false, path) })
	}
}

func runCapabilityResponsesWire(t *testing.T, appendMode, chat bool, path string) {
	t.Helper()
	t.Setenv(capabilityRoutingEnv, "true")
	t.Setenv(appendModeEnv, fmt.Sprint(appendMode))
	t.Setenv(toolIntentGatingEnv, "off")
	t.Setenv("LH_CAPABILITY_CACHE_DIAGNOSTICS", "1")
	a, _ := routingFixture(398)
	var err error
	a.cfg, err = config.NewManagerWithDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a.gateway = tool.NewGateway(a.tools)
	authorizeTestAgentSandbox(t, a)
	executed := 0
	mail := &tool.Tool{
		Name:        "wire_mail_read",
		Description: "Synthetic read-only mailbox operation",
		Parameters:  map[string]tool.Param{"folder": {Type: "string", Required: true}},
		Handler: func(args map[string]any) (string, error) {
			if args["folder"] != "test" {
				return "", fmt.Errorf("unexpected folder")
			}
			executed++
			return "fixture success", nil
		},
	}
	a.tools.Register(mail)
	wantSchema, err := json.Marshal(mail.ToOpenAIFormat())
	if err != nil {
		t.Fatal(err)
	}

	action := provider.ToolCall{ID: "execute", Name: "wire_mail_read", Arguments: `{"folder":"test"}`}
	if appendMode {
		action.Name = appendExecuteName
		action.Arguments = `{"id":"tool:wire_mail_read","arguments":{"folder":"test"}}`
	}
	steps := []provider.ToolCall{
		{ID: "find", Name: "capability_find", Arguments: `{"query":"wire_mail_read","type":"tool","limit":1}`},
		{ID: "load", Name: "tool_load", Arguments: `{"ids":["tool:wire_mail_read"]}`},
		action,
	}
	switch path {
	case "exact_load":
		steps = steps[1:]
	case "cold_execute":
		probe := action
		probe.ID = "prepare"
		probe.Arguments = `{"id":"tool:wire_mail_read","arguments":{"folder":"must-never-execute"}}`
		steps = append([]provider.ToolCall{probe}, steps...)
	}
	prompt, profile, wantExecuted := "请查询这份记录。", "tool_task", 1
	if chat {
		prompt, profile, wantExecuted = "你好", "chat", 0
		steps = nil
	}
	type request struct {
		Input json.RawMessage
		Tools json.RawMessage
		body  []byte
	}
	var mu sync.Mutex
	var requests []request
	var classifierCalls, classifierBytes int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req request
		body, err := io.ReadAll(r.Body)
		if err != nil || r.URL.Path != "/v1/responses" || json.Unmarshal(body, &req) != nil {
			t.Error("unexpected Responses request")
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if len(req.Tools) == 0 {
			// Account for the independent profile classifier separately.
			classifierCalls++
			classifierBytes += len(body)
			json.NewEncoder(w).Encode(map[string]any{"status": "completed", "output_text": fmt.Sprintf(`{"profile":"%s","confidence":0.95}`, profile)})
			return
		}
		req.body = body
		turn := len(requests)
		// A scripted client learns from the actual receipt. On the old
		// implementation it must discover and load before submitting a fresh call.
		if path == "cold_execute" && turn == 1 && bytes.Contains(req.Input, []byte("ready on next model request")) {
			steps = []provider.ToolCall{steps[0], action}
		}
		requests = append(requests, req)
		if turn >= len(steps) {
			io.WriteString(w, `{"status":"completed","output_text":"done"}`)
			return
		}
		step := steps[turn]
		json.NewEncoder(w).Encode(map[string]any{
			"status": "completed",
			"output": []any{map[string]any{"type": "function_call", "call_id": step.ID, "name": step.Name, "arguments": step.Arguments}},
		})
	}))
	defer srv.Close()
	a.provider = provider.NewOpenAIProvider(provider.Config{LlmProvider: provider.LlmProvider{
		BaseURL: srv.URL + "/v1", APIKey: "synthetic", Model: "wire-fixture", Protocol: "responses",
	}})
	sess := session.NewSession("synthetic", t.TempDir())
	history := strings.Repeat("synthetic history record. ", 1280) + "end"
	sess.AddMessage("user", history)
	sess.AddMessage("assistant", "noted")
	cfg := phase1LoopConfig("native")
	cfg.MaxIterations, cfg.Timeout = 8, 20*time.Second
	result, err := a.RunLoopWithSession(context.Background(), sess, prompt, cfg)
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if result.Response != "done" || executed != wantExecuted || len(requests) != len(steps)+1 {
		t.Fatalf("requests=%d executed=%d state=%s", len(requests), executed, result.State)
	}
	if !bytes.Contains(requests[0].Input, []byte(history)) {
		t.Fatalf("synthetic history missing: input bytes=%d records=%d", len(requests[0].Input), bytes.Count(requests[0].Input, []byte("synthetic history record.")))
	}
	if !appendMode && !chat {
		estimateFlashSearchFixture(t, a, requests[0].Input, wantSchema)
	}
	var totalBytes, totalTokens, stableTransitions int
	for i, req := range requests {
		var defs []struct{ Name string }
		if err := json.Unmarshal(req.Tools, &defs); err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, d := range defs {
			names = append(names, d.Name)
		}
		want := []string{"capability_find", "tool_load"}
		if appendMode {
			want = []string{"capability_execute", "capability_find", "plugin_load", "skill_load", "tool_load"}
			if !bytes.Equal(requests[0].Tools, req.Tools) {
				t.Fatalf("append tools changed at request %d", i)
			}
		} else if i >= 2 {
			want = append(want, "wire_mail_read")
		}
		if !slices.Equal(names, want) {
			t.Fatalf("request %d tools=%v, want %v", i, names, want)
		}
		prefix := 0
		if i > 0 {
			prev := requests[i-1]
			if bytes.Equal(prev.Tools, req.Tools) {
				stableTransitions++
			}
			for prefix < min(len(prev.body), len(req.body)) && prev.body[prefix] == req.body[prefix] {
				prefix++
			}
			if len(prev.Input) < 2 || !bytes.HasPrefix(req.Input, prev.Input[:len(prev.Input)-1]) {
				t.Fatalf("request %d rewrote earlier input, common HTTP prefix=%d", i, prefix)
			}
			var input []struct {
				Type, Name, Output string
				CallID             string `json:"call_id"`
			}
			if err := json.Unmarshal(req.Input, &input); err != nil || len(input) < 2 {
				t.Fatal("invalid input sequence")
			}
			call, output := input[len(input)-2], input[len(input)-1]
			prior := steps[i-1]
			if call.Type != "function_call" || call.Name != prior.Name || call.CallID != prior.ID || output.Type != "function_call_output" || output.CallID != prior.ID {
				t.Fatalf("request %d lost call/result identity for %s", i, prior.Name)
			}
			if (prior.Name == "tool_load" || prior.ID == "prepare" && len(steps) == 2) && appendMode {
				var loaded []struct {
					ID, Dispatch string
					Schema       json.RawMessage
				}
				if err := json.Unmarshal([]byte(output.Output), &loaded); err != nil || len(loaded) != 1 ||
					loaded[0].ID != "tool:wire_mail_read" || loaded[0].Dispatch != appendExecuteName ||
					!bytes.Equal(loaded[0].Schema, wantSchema) {
					t.Fatal("loaded typed parameters missing from appended result")
				}
			}
			if i == len(steps) && !strings.Contains(output.Output, "fixture success") {
				t.Fatal("execution result missing")
			}
		}
		tokens := a.contextEst.Estimate(string(req.body))
		totalBytes += len(req.body)
		totalTokens += tokens
		t.Logf("request=%d input_at=%d tools_at=%d tools=%v tools_sha256=%x tools_bytes=%d body_bytes=%d common_body_prefix_bytes=%d estimated_body_tokens=%d", i, bytes.Index(req.body, req.Input), bytes.Index(req.body, req.Tools), names, sha256.Sum256(req.Tools), len(req.Tools), len(req.body), prefix, tokens)
	}
	t.Logf("history_bytes=%d total_body_bytes=%d total_estimated_body_tokens=%d stable_tool_transitions=%d/%d extra_classifier_calls=%d extra_classifier_bytes=%d", len(history), totalBytes, totalTokens, stableTransitions, len(requests)-1, classifierCalls, classifierBytes)
	if path == "cold_execute" && len(requests) != 3 {
		t.Fatalf("cold execute took %d requests, want 3", len(requests))
	}

}
