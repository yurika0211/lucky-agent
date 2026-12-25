package agent

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/yurika0211/luckyagent-runtime/openui"
)

func TestOpenUIFileSendChannelsAndValidation(t *testing.T) {
	payload := `{"file_name":"quarterly-report.pdf","mime_type":"application/pdf","file_size":2048,"file_url":"/api/v1/artifacts?path=workspace%2Fdeliverables%2Fdlv-1.pdf","deliverable_id":"dlv-1"}`

	for _, source := range []string{"", "cli", "tui", "telegram", "qq", "feishu", "lark", "weixin", "wechat"} {
		if delta, ok := maybeBuildFileSendOpenUIDelta(payload, source); ok || delta != nil {
			t.Fatalf("expected non-OpenUI source %q to skip WebWidget delta, got %#v", source, delta)
		}
	}

	for _, source := range []string{"ws", "http", "android", "web"} {
		delta, ok := maybeBuildFileSendOpenUIDelta(payload, source)
		if !ok || delta == nil {
			t.Fatalf("expected OpenUI source %q to produce WebWidget delta", source)
		}
		if delta.TreeID != "file-send-dlv-1" {
			t.Fatalf("source %q tree_id = %q, want file-send-dlv-1", source, delta.TreeID)
		}
		if delta.State != openui.StateComplete {
			t.Fatalf("source %q state = %q, want %q", source, delta.State, openui.StateComplete)
		}
		if len(delta.Nodes) != 1 {
			t.Fatalf("source %q nodes = %d, want 1", source, len(delta.Nodes))
		}
		node := delta.Nodes[0]
		if node.Type != "WebWidget" || node.Policy != openui.PolicyInspect {
			t.Fatalf("unexpected node type/policy: %#v", node)
		}
		if allow, _ := node.Props["allow_actions"].(bool); !allow {
			t.Fatalf("expected allow_actions=true, got %#v", node.Props["allow_actions"])
		}
		if ext, exists := node.Props["allow_external_images"].(bool); !exists || ext {
			t.Fatalf("expected allow_external_images=false, got %#v", node.Props["allow_external_images"])
		}
		htmlDoc, _ := node.Props["html"].(string)
		for _, want := range []string{
			"--bg", "--surface", "--text", "--accent", "--clay", "--border",
			"LuckyOpenUi", "createDeliverableLink", "downloadDeliverable", "sendAction",
			"quarterly-report.pdf", "application/pdf", "2.0 KB",
		} {
			if !strings.Contains(htmlDoc, want) {
				t.Fatalf("source %q html missing %q", source, want)
			}
		}

		raw, err := json.Marshal(delta)
		if err != nil {
			t.Fatalf("marshal delta: %v", err)
		}
		validated, dropped, err := openui.ValidateDelta(raw)
		if err != nil || len(dropped) != 0 || len(validated.Nodes) != 1 {
			t.Fatalf("ValidateDelta failed: err=%v dropped=%v nodes=%d", err, dropped, len(validated.Nodes))
		}
	}
}

func TestOpenUIFileSendXSSEscapingAndURLSanitization(t *testing.T) {
	malicious := map[string]any{
		"file_name":      `"><script>alert(1)</script><img src=x onerror=alert(2)>.pdf`,
		"mime_type":      `text/html<script>`,
		"file_size":      512,
		"file_url":       `javascript:alert(document.cookie)`,
		"deliverable_id": `id-"<script>`,
	}
	raw, err := json.Marshal(malicious)
	if err != nil {
		t.Fatal(err)
	}

	delta, ok := maybeBuildFileSendOpenUIDelta(string(raw), "ws")
	if !ok || delta == nil || len(delta.Nodes) != 1 {
		t.Fatalf("expected validated delta, got ok=%t delta=%#v", ok, delta)
	}
	props := delta.Nodes[0].Props
	htmlDoc, _ := props["html"].(string)
	for _, forbidden := range []string{
		`<script>alert(1)</script>`,
		`<img src=x onerror=alert(2)>`,
		`javascript:alert(document.cookie)`,
	} {
		if strings.Contains(htmlDoc, forbidden) {
			t.Fatalf("unescaped/unsafe substring %q found in html", forbidden)
		}
	}
	if !strings.Contains(htmlDoc, `&lt;script&gt;alert(1)&lt;/script&gt;`) {
		t.Fatalf("expected HTML-escaped filename in html, got:\n%s", htmlDoc)
	}
	state, _ := props["initial_state"].(map[string]any)
	if state == nil || state["file_url"] != "" {
		t.Fatalf("expected unsafe javascript: file_url to be cleared, got %#v", state)
	}
}

func TestOpenUIFileSendToolResultPreservation(t *testing.T) {
	rawJSON := `{"file_name":"summary.md","mime_type":"text/markdown","file_size":128,"file_url":"/api/v1/artifacts?path=workspace%2Fdeliverables%2Fsummary.md","deliverable_id":"dlv-99"}`

	delta, kept := takeOrBuildOpenUIDelta("file_send", rawJSON, "ws")
	if delta == nil || len(delta.Nodes) != 1 {
		t.Fatalf("expected WebWidget delta for ws file_send, got %#v", delta)
	}
	if kept != rawJSON {
		t.Fatalf("expected original JSON result preserved, got %q", kept)
	}

	events := make(chan ChatEvent, 4)
	emitChatToolResultEventForSource(events, "ws", "file_send", rawJSON, nil, 15*time.Millisecond)
	close(events)

	var seen []ChatEvent
	for evt := range events {
		seen = append(seen, evt)
	}
	if len(seen) != 2 {
		t.Fatalf("expected 2 events (UIDelta + ToolResult), got %d: %#v", len(seen), seen)
	}
	if seen[0].Type != ChatEventUIDelta || seen[0].UI == nil || seen[0].UI.TreeID != "file-send-dlv-99" {
		t.Fatalf("unexpected first event: %#v", seen[0])
	}
	if seen[1].Type != ChatEventToolResult || seen[1].Result != rawJSON {
		t.Fatalf("expected ChatEventToolResult to retain raw JSON, got %#v", seen[1])
	}

	tgDelta, tgKept := takeOrBuildOpenUIDelta("file_send", rawJSON, "telegram")
	if tgDelta != nil || tgKept != rawJSON {
		t.Fatalf("expected telegram to skip OpenUI delta and keep JSON, got delta=%#v kept=%q", tgDelta, tgKept)
	}
}
