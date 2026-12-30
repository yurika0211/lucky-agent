package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yurika0211/luckyagent-runtime/openui"
	toolkit "github.com/yurika0211/luckyagent-tools"
)

func TestOpenUIFileSendChannelsAndValidation(t *testing.T) {
	payload := `{"file_name":"quarterly-report.pdf","mime_type":"application/pdf","file_size":2048,"file_url":"/api/v1/artifacts?path=workspace%2Fdeliverables%2F0123456789abcdef.pdf","deliverable_id":"0123456789abcdef"}`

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
		if delta.TreeID != "file-send-0123456789abcdef" {
			t.Fatalf("source %q tree_id = %q, want file-send-0123456789abcdef", source, delta.TreeID)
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
			`lang="zh-CN"`,
			"--bg", "--surface", "--text", "--text-muted", "--accent", "--clay", "--border",
			"var(--text-muted)",
			"background:transparent",
			"font-size:15px",
			"font-size:13px",
			"tabular-nums",
			"min-height:44px",
			".status:empty{display:none",
			"LuckyOpenUi", "createDeliverableLink", "downloadDeliverable", "prefers-color-scheme:dark",
			"quarterly-report.pdf", ">PDF<", "2.0 KB",
			"下载", "文件详情", "已下载", "操作未完成",
		} {
			if !strings.Contains(htmlDoc, want) {
				t.Fatalf("source %q html missing %q", source, want)
			}
		}
		for _, unwanted := range []string{
			">Deliverable<", "sendAction", "file_url", "file_path",
			".eyebrow",
			"ID 0123456789abcdef",

			"font-size:11px",
			"font-size:12px",
		} {
			if strings.Contains(htmlDoc, unwanted) {
				t.Fatalf("source %q html unexpectedly contains %q", source, unwanted)
			}
		}
		state, _ := node.Props["initial_state"].(map[string]any)
		if state == nil ||
			state["file_name"] != "quarterly-report.pdf" ||
			state["mime_type"] != "application/pdf" ||
			state["deliverable_id"] != "0123456789abcdef" ||
			state["file_url"] != nil {
			t.Fatalf("source %q initial_state unexpected: %#v", source, state)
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
		"file_url":       `/api/v1/artifacts?path=workspace%2Fdeliverables%2F0123456789abcdef.pdf`,
		"deliverable_id": `0123456789abcdef`,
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
	if state == nil || state["file_url"] != nil {
		t.Fatalf("unexpected file_url in widget, got %#v", state)
	}
}

func TestOpenUIFileSendToolResultPreservation(t *testing.T) {
	rawJSON := `{"file_name":"summary.md","mime_type":"text/markdown","file_size":128,"file_url":"/api/v1/artifacts?path=workspace%2Fdeliverables%2Ffedcba9876543210.md","deliverable_id":"fedcba9876543210"}`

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
	if seen[0].Type != ChatEventUIDelta || seen[0].UI == nil || seen[0].UI.TreeID != "file-send-fedcba9876543210" {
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

func TestFormatFileSendTypeBadge(t *testing.T) {
	tests := []struct {
		name     string
		fileName string
		mimeType string
		want     string
	}{
		{name: "pdf ext", fileName: "quarterly-report.pdf", mimeType: "application/octet-stream", want: "PDF"},
		{name: "apk ext", fileName: "builds/app-release.APK", mimeType: "", want: "APK"},
		{name: "md ext", fileName: "notes.md", mimeType: "", want: "MD"},
		{name: "markdown normalized", fileName: "README.markdown", mimeType: "", want: "MD"},
		{name: "jpeg normalized", fileName: "photo.jpeg", mimeType: "", want: "JPG"},
		{name: "htm normalized", fileName: "index.htm", mimeType: "", want: "HTML"},
		{name: "zip ext", fileName: "bundle.zip", mimeType: "", want: "ZIP"},
		{name: "csv ext", fileName: "metrics.csv", mimeType: "", want: "CSV"},
		{name: "json ext", fileName: "config.json", mimeType: "", want: "JSON"},
		{name: "html ext", fileName: "page.html", mimeType: "", want: "HTML"},
		{name: "txt ext", fileName: "log.txt", mimeType: "", want: "TXT"},
		{name: "png ext", fileName: "chart.png", mimeType: "", want: "PNG"},
		{name: "jpg ext", fileName: "cover.jpg", mimeType: "", want: "JPG"},
		{name: "windows path ext", fileName: `C:\deliverables\release.apk`, mimeType: "", want: "APK"},
		{name: "invalid long ext falls back to mime", fileName: "data.toolongext", mimeType: "application/pdf", want: "PDF"},
		{name: "invalid non-ascii ext falls back to mime", fileName: "report.文档", mimeType: "text/markdown", want: "MD"},
		{name: "invalid xss ext falls back to default", fileName: "evil.<script>", mimeType: "application/octet-stream", want: "文件"},
		{name: "dotfile falls back to mime", fileName: ".env", mimeType: "text/plain; charset=utf-8", want: "TXT"},
		{name: "trailing dot falls back to mime", fileName: "archive.", mimeType: "application/zip", want: "ZIP"},
		{name: "mime pdf", fileName: "deliverable", mimeType: "application/pdf", want: "PDF"},
		{name: "mime apk", fileName: "deliverable", mimeType: "application/vnd.android.package-archive", want: "APK"},
		{name: "mime markdown", fileName: "", mimeType: "text/markdown; charset=utf-8", want: "MD"},
		{name: "mime plain", fileName: "", mimeType: "text/plain", want: "TXT"},
		{name: "mime csv", fileName: "", mimeType: "text/csv", want: "CSV"},
		{name: "mime html", fileName: "", mimeType: "text/html", want: "HTML"},
		{name: "mime json", fileName: "", mimeType: "application/json", want: "JSON"},
		{name: "mime zip", fileName: "", mimeType: "application/zip", want: "ZIP"},
		{name: "unknown fallback", fileName: "deliverable", mimeType: "application/octet-stream", want: "文件"},
		{name: "empty fallback", fileName: "", mimeType: "", want: "文件"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := formatFileSendTypeBadge(tc.fileName, tc.mimeType); got != tc.want {
				t.Fatalf("formatFileSendTypeBadge(%q, %q) = %q, want %q", tc.fileName, tc.mimeType, got, tc.want)
			}
		})
	}
}

func TestFileSendFallbackForUnboundResults(t *testing.T) {
	for _, raw := range []string{
		"{", `{"file_name":"draft"}`,
		`{"file_name":"a","deliverable_id":"0123456789abcdef","file_url":"https://invalid.example/a"}`,
		`{"file_name":"a","deliverable_id":"0123456789abcdef","file_url":"/api/v1/artifacts?path=workspace%2Fdeliverables%2Ffedcba9876543210.pdf"}`,
	} {
		if delta, kept := takeOrBuildOpenUIDelta("file_send", raw, "ws"); delta != nil || kept != raw {
			t.Fatal("unbound delivery projected")
		}
	}
}

func TestFileSendRegistryReplay(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	dir := filepath.Join(home, ".luckyagent", "workspace")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(dir, "fixture.txt")
	if err := os.WriteFile(src, []byte("test"), 0600); err != nil {
		t.Fatal(err)
	}
	r := toolkit.NewRegistry()
	r.Register(toolkit.FileSendTool())
	raw, err := r.Call("file_send", map[string]any{"path": src})
	if err != nil {
		t.Fatal(err)
	}
	first, kept := takeOrBuildOpenUIDelta("file_send", raw, "android")
	replay, _ := takeOrBuildOpenUIDelta("file_send", raw, "android")
	if kept != raw || first == nil || replay == nil || replay.TreeID != first.TreeID {
		t.Fatal("invalid replay")
	}
	if strings.Contains(first.Nodes[0].Props["html"].(string), home) {
		t.Fatal("leaked path")
	}
	files, err := filepath.Glob(filepath.Join(dir, "deliverables", "*.txt"))
	if err != nil || len(files) != 1 {
		t.Fatalf("expected one staged file, got %d (%v)", len(files), err)
	}
}
