package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/yurika0211/luckyagent-runtime/provider"
)

// Protocol fixture only. The Agent does not implement a second Responses
// adapter, or infer support from a model name. See DeepSeek's Tool Calls guide.
func flashSearchFixture() map[string]any {
	return map[string]any{"type": "tool_search", "execution": "client", "description": "Search authorized tools by task.",
		"parameters": map[string]any{"type": "object", "properties": map[string]any{"query": map[string]any{"type": "string"}}, "required": []string{"query"}}}
}

// Probe the actual pinned HTTP serializer and parser against the documented
// object arguments. Never contact a real provider or send an authorization key.
func TestAppendFlashGatewayCompatibility(t *testing.T) {
	seen := make(chan bool, 3)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Tools []struct{ Type, Execution string }
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		native := false
		for _, op := range req.Tools {
			native = native || op.Type == "tool_search" && op.Execution == "client"
		}
		seen <- native
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"status":"completed","output":[{"type":"tool_search_call","id":"tsc_1","call_id":"search_1","execution":"client","status":"completed","arguments":{"query":"wire_mail_read"}}]}`)
	}))
	defer srv.Close()
	p := provider.NewOpenAIProvider(provider.Config{LlmProvider: provider.LlmProvider{BaseURL: srv.URL + "/v1", APIKey: "synthetic", Model: "deepseek-flash", Protocol: "responses"}})
	resp, err := p.(provider.FunctionCallingProvider).ChatWithOptions(context.Background(), []provider.Message{{Role: "user", Content: "synthetic"}}, provider.CallOptions{Tools: []map[string]any{capabilitySchema("capability_find"), flashSearchFixture()}})
	var native bool
	select {
	case native = <-seen:
	default:
		t.Fatal("Responses request did not reach local HTTP fixture")
	}
	calls := 0
	if resp != nil {
		calls = len(resp.ToolCalls)
	}
	t.Logf("runtime forwarded tool_search=%t parsed calls=%d decode_error=%t", native, calls, err != nil)
	if native || calls != 0 {
		t.Fatal("runtime search contract changed; reassess native routing and approval binding")
	}
}

// Size a hypothetical client-executed exact lookup using the same serialized
// initial input as the control. This is not a working provider call. It assumes
// one lookup returns exactly the desired tool and does not perform selection.
func estimateFlashSearchFixture(t *testing.T, a *Agent, firstInput json.RawMessage, schema []byte) {
	t.Helper()
	var items []json.RawMessage
	var toolSchema struct{ Function map[string]any }
	if json.Unmarshal(firstInput, &items) != nil || json.Unmarshal(schema, &toolSchema) != nil {
		t.Fatal("invalid projection fixture")
	}
	toolSchema.Function["type"] = "function"
	raw := func(x any) json.RawMessage {
		b, err := json.Marshal(x)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	search := flashSearchFixture()
	var totalBytes, totalEstimate int
	var previous []byte
	for i := 0; i < 3; i++ {
		if i == 1 {
			items = append(items, raw(map[string]any{"type": "tool_search_call", "call_id": "search_1", "execution": "client", "arguments": map[string]string{"query": "wire_mail_read"}}), raw(map[string]any{"type": "tool_search_output", "call_id": "search_1", "execution": "client", "tools": []any{toolSchema.Function}}))
		} else if i == 2 {
			items = append(items, raw(map[string]any{"type": "function_call", "call_id": "execute", "name": "wire_mail_read", "arguments": `{"folder":"test"}`}), raw(map[string]any{"type": "function_call_output", "call_id": "execute", "output": "fixture success"}))
		}
		input := raw(items)
		if i > 0 && !bytes.HasPrefix(input, previous[:len(previous)-1]) {
			t.Fatal("projection rewrote prior input")
		}
		previous = input
		body := raw(map[string]any{"model": "deepseek-flash", "tools": []any{search}, "input": input, "reasoning": map[string]any{"effort": "none"}})
		totalBytes += len(body)
		totalEstimate += a.contextEst.Estimate(string(body))
	}
	t.Logf("projection_only=flash-tool-search hypothetical_requests=3 total_body_bytes=%d total_estimated_body_tokens=%d", totalBytes, totalEstimate)
}
