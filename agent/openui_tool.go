package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"net/url"
	"strings"

	"github.com/yurika0211/luckyagent-runtime/openui"
	"github.com/yurika0211/luckyagent-runtime/tool"
)

const presentUIToolName = "present_ui"

const openUIMetadataKey = "openui_delta"

const (
	presentUISkillDescription    = "Show a catalog OpenUI tree in free chat. The argument is tree. For node rules, skill_read the openui skill first."
	presentUIFallbackDescription = "Show a catalog OpenUI tree in free chat. Pass tree as {tree_id, state (complete|waiting_input), nodes:[{id,type,props}]}. Allowed node types and required props: Table(columns,rows), Chart(kind: bar|line|area|pie|scatter, series), List(items), Actions(items; use state=waiting_input), Image(src), Svg(markup), Citation(source), Map(points), Markdown(text). Unknown types are dropped; follow the tool result on whether to also keep Markdown."
)

func (a *Agent) hasOpenUISkill() bool {
	if a == nil {
		return false
	}
	reg := a.SkillRegistry()
	for _, s := range a.snapshotSkills() {
		if s == nil || !strings.EqualFold(strings.TrimSpace(s.Name), "openui") {
			continue
		}
		if !s.Available {
			continue
		}
		if reg != nil {
			if meta, ok := reg.Get(s.Name); ok && meta.State != tool.SkillEnabled {
				continue
			}
		}
		return true
	}
	return false
}

func (a *Agent) presentUIDescription() string {
	if a.hasOpenUISkill() {
		return presentUISkillDescription
	}
	return presentUIFallbackDescription
}

func (a *Agent) registerPresentUITool() {
	if a == nil || a.tools == nil {
		return
	}
	a.tools.Register(&tool.Tool{
		Name:         presentUIToolName,
		Category:     tool.CatBuiltin,
		Enabled:      true,
		Permission:   tool.PermAuto,
		ParallelSafe: true,
		Description:  a.presentUIDescription(),
		Parameters: map[string]tool.Param{
			"tree": {
				Type:        "object",
				Required:    true,
				Description: "OpenUI delta: tree_id, state (complete or waiting_input), nodes[{id,type,props}].",
			},
		},
		// Source on the execution context selects the receipt. A plain Handler
		// call has no channel, so it keeps the Markdown receipt.
		ContextDetailedHandler: func(exec tool.ExecutionContext, args map[string]any) (tool.ToolCallResult, error) {
			note, err := presentUIResult(args["tree"], exec.Source)
			if err != nil {
				return tool.ToolCallResult{}, err
			}
			return tool.ToolCallResult{Output: note}, nil
		},
		Handler: func(args map[string]any) (string, error) {
			return presentUIResult(args["tree"], "")
		},
	})
}

func presentUIRaw(value any) (json.RawMessage, error) {
	switch tree := value.(type) {
	case nil:
		return nil, fmt.Errorf("present_ui requires tree")
	case string:
		text := strings.TrimSpace(tree)
		if text == "" {
			return nil, fmt.Errorf("present_ui requires tree")
		}
		return json.RawMessage(text), nil
	case json.RawMessage:
		if len(tree) == 0 {
			return nil, fmt.Errorf("present_ui requires tree")
		}
		return tree, nil
	default:
		raw, err := json.Marshal(tree)
		if err != nil {
			return nil, fmt.Errorf("present_ui tree: %w", err)
		}
		return raw, nil
	}
}

func presentUIResult(tree any, source string) (string, error) {
	raw, err := presentUIRaw(tree)
	if err != nil {
		return "", err
	}
	event, dropped, err := EmitUIDelta(raw)
	if err != nil {
		return "", err
	}
	if event == nil || event.UI == nil || len(event.UI.Nodes) == 0 {
		return presentUIRejected(dropped), nil
	}
	encoded, err := json.Marshal(event.UI)
	if err != nil {
		return "", err
	}
	note := fmt.Sprintf("OpenUI tree %s accepted (%d nodes, state %s).", event.UI.TreeID, len(event.UI.Nodes), event.UI.State)
	if len(dropped) > 0 {
		note += " Dropped: " + strings.Join(dropped, ", ") + "."
	}
	note += " " + presentUIFollowUp(source, event.UI.Nodes)
	note += " The tree is not a tool result the user must read."
	// The validated delta rides in a prefix the loop strips before the model sees the result.
	return openUIMetadataKey + ":" + string(encoded) + "\n" + note, nil
}

// presentUIFollowUp tells the model whether the accepted tree is already on
// screen. OpenUI clients must not redraw Table, Chart, or List in Markdown.
// Telegram, CLI, TUI, and any other channel still need that Markdown because
// they never render the catalog.
func presentUIFollowUp(source string, nodes []openui.Node) string {
	if !channelRendersOpenUI(source) {
		return "This channel has no OpenUI. Continue with the Markdown answer, including any table, chart, or list."
	}
	repeated := openUIRepeatedTypes(nodes)
	if len(repeated) == 0 {
		return "The tree is on screen. Continue with the Markdown answer for anything the tree does not show."
	}
	return "The tree is on screen. Do not repeat " + strings.Join(repeated, ", ") + " as Markdown. Keep only the conclusion and facts the tree does not show."
}

func channelRendersOpenUI(source string) bool {
	switch strings.ToLower(strings.TrimSpace(source)) {
	case "", "cli", "tui", "telegram", "qq", "qqofficial", "napcat", "onebot", "feishu", "lark", "weixin", "wechat":
		return false
	default:
		// Web, Android, and other app transports deliver ChatEventUIDelta.
		return true
	}
}

func openUIRepeatedTypes(nodes []openui.Node) []string {
	seen := map[string]bool{}
	var types []string
	for _, node := range nodes {
		if node.Type != "Table" && node.Type != "Chart" && node.Type != "List" {
			continue
		}
		if seen[node.Type] {
			continue
		}
		seen[node.Type] = true
		types = append(types, node.Type)
	}
	return types
}

func presentUIRejected(dropped []string) string {
	msg := "No catalog nodes remained. Answer in Markdown."
	if len(dropped) > 0 {
		msg = "Dropped " + strings.Join(dropped, ", ") + ". " + msg
	}
	return msg
}

// takeOpenUIDelta splits a present_ui handler result into a validated tree and
// the note returned to the model. Other tool results pass through unchanged.
func takeOpenUIDelta(toolName, result string) (*openui.Delta, string) {
	if strings.TrimSpace(toolName) != presentUIToolName {
		return nil, result
	}
	prefix, note, ok := strings.Cut(result, "\n")
	if !ok || !strings.HasPrefix(prefix, openUIMetadataKey+":") {
		return nil, result
	}
	raw := strings.TrimPrefix(prefix, openUIMetadataKey+":")
	var delta openui.Delta
	if err := json.Unmarshal([]byte(raw), &delta); err != nil || len(delta.Nodes) == 0 {
		return nil, note
	}
	return &delta, note
}

// takeOrBuildOpenUIDelta extracts a validated OpenUI delta for present_ui or
// builds a deliverable WebWidget card for file_send on OpenUI-capable channels.
// For file_send, the original result JSON is returned unchanged so attachment
// parsers and session history stay intact.
func takeOrBuildOpenUIDelta(toolName, result, source string) (*openui.Delta, string) {
	if delta, note := takeOpenUIDelta(toolName, result); delta != nil {
		return delta, note
	}
	if strings.TrimSpace(toolName) == "file_send" {
		if delta, ok := maybeBuildFileSendOpenUIDelta(result, source); ok {
			return delta, result
		}
	}
	return nil, result
}

type fileSendOpenUIPayload struct {
	FileName      string `json:"file_name"`
	MimeType      string `json:"mime_type"`
	FileSize      int64  `json:"file_size"`
	FileURL       string `json:"file_url"`
	DeliverableID string `json:"deliverable_id"`
}

// maybeBuildFileSendOpenUIDelta converts a file_send tool JSON output into a
// validated Clover-styled WebWidget delta on OpenUI-capable channels.
// Non-OpenUI channels (CLI, TUI, Telegram, QQ, Feishu, WeChat, empty) return
// (nil, false) to preserve their Markdown/attachment fallback.
func maybeBuildFileSendOpenUIDelta(rawResult string, source string) (*openui.Delta, bool) {
	if !channelRendersOpenUI(source) {
		return nil, false
	}
	trimmed := strings.TrimSpace(rawResult)
	if !strings.HasPrefix(trimmed, "{") {
		return nil, false
	}
	var payload fileSendOpenUIPayload
	if err := json.Unmarshal([]byte(trimmed), &payload); err != nil {
		return nil, false
	}
	fileName := strings.TrimSpace(payload.FileName)
	fileURL := sanitizeFileSendURL(payload.FileURL)
	deliverableID := strings.TrimSpace(payload.DeliverableID)
	if fileName == "" && fileURL == "" && deliverableID == "" {
		return nil, false
	}
	if fileName == "" {
		fileName = "deliverable"
	}
	mimeType := strings.TrimSpace(payload.MimeType)
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	sizeLabel := formatFileSendSize(payload.FileSize)
	treeID := fileSendTreeID(deliverableID, trimmed)
	initialState := map[string]any{
		"deliverable_id":  deliverableID,
		"file_name":       fileName,
		"mime_type":       mimeType,
		"file_size":       payload.FileSize,
		"file_size_label": sizeLabel,
		"file_url":        fileURL,
	}
	htmlDoc := buildFileSendCardHTML(initialState, fileName, mimeType, sizeLabel)
	candidate := openui.Delta{
		TreeID: treeID,
		State:  openui.StateComplete,
		Nodes: []openui.Node{
			{
				ID:     "file-send-card",
				Type:   "WebWidget",
				Policy: openui.PolicyInspect,
				Props: map[string]any{
					"initial_state":         initialState,
					"allow_actions":         true,
					"allow_external_images": false,
					"html":                  htmlDoc,
				},
			},
		},
	}
	rawDelta, err := json.Marshal(candidate)
	if err != nil {
		return nil, false
	}
	validated, _, err := openui.ValidateDelta(rawDelta)
	if err != nil || len(validated.Nodes) == 0 {
		return nil, false
	}
	return &validated, true
}

func sanitizeFileSendURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if strings.HasPrefix(trimmed, "/") && !strings.HasPrefix(trimmed, "//") {
		return trimmed
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return ""
	}
	switch strings.ToLower(strings.TrimSpace(parsed.Scheme)) {
	case "http", "https":
		return trimmed
	default:
		return ""
	}
}

func formatFileSendSize(size int64) string {
	if size < 0 {
		return "0 B"
	}
	if size < 1024 {
		return fmt.Sprintf("%d B", size)
	}
	units := []string{"KB", "MB", "GB"}
	val := float64(size) / 1024.0
	idx := 0
	for val >= 1024.0 && idx < len(units)-1 {
		val /= 1024.0
		idx++
	}
	return fmt.Sprintf("%.1f %s", val, units[idx])
}

func fileSendTreeID(deliverableID, rawResult string) string {
	if deliverableID != "" {
		var b strings.Builder
		for _, r := range deliverableID {
			switch {
			case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_':
				b.WriteRune(r)
			default:
				b.WriteByte('-')
			}
		}
		clean := strings.Trim(b.String(), "-")
		if clean != "" {
			return "file-send-" + clean
		}
	}
	sum := sha256.Sum256([]byte(rawResult))
	return "file-send-" + hex.EncodeToString(sum[:6])
}

func isASCIIAlnum(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')) {
			return false
		}
	}
	return true
}

func formatFileSendTypeBadge(fileName, mimeType string) string {
	trimmedName := strings.TrimSpace(fileName)
	if trimmedName != "" {
		base := trimmedName
		if idx := strings.LastIndexAny(base, `/\`); idx >= 0 {
			base = base[idx+1:]
		}
		if dot := strings.LastIndexByte(base, '.'); dot > 0 && dot < len(base)-1 {
			ext := strings.ToUpper(base[dot+1:])
			switch ext {
			case "JPEG":
				ext = "JPG"
			case "MARKDOWN":
				ext = "MD"
			case "HTM":
				ext = "HTML"
			}
			if len(ext) >= 1 && len(ext) <= 6 && isASCIIAlnum(ext) {
				return ext
			}
		}
	}

	mime := strings.ToLower(strings.TrimSpace(mimeType))
	if semi := strings.IndexByte(mime, ';'); semi >= 0 {
		mime = strings.TrimSpace(mime[:semi])
	}
	switch mime {
	case "application/pdf":
		return "PDF"
	case "application/vnd.android.package-archive":
		return "APK"
	case "text/markdown":
		return "MD"
	case "text/plain":
		return "TXT"
	case "text/csv":
		return "CSV"
	case "text/html":
		return "HTML"
	case "application/json":
		return "JSON"
	case "application/zip":
		return "ZIP"
	default:
		return "文件"
	}
}

func buildFileSendCardHTML(initialState map[string]any, fileName, mimeType, sizeLabel string) string {
	stateJSON, err := json.Marshal(initialState)
	if err != nil {
		stateJSON = []byte("{}")
	}
	safeStateJSON := strings.ReplaceAll(string(stateJSON), "</", "<\\/")
	escName := html.EscapeString(fileName)
	escTypeBadge := html.EscapeString(formatFileSendTypeBadge(fileName, mimeType))
	escSize := html.EscapeString(sizeLabel)

	return `<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<style>
:root{--bg:#f6f3ec;--surface:#fffdf9;--text:#1f241f;--text-muted:#5b6359;--accent:#3d6b4f;--clay:#b86b4b;--border:#ded8cb;}
*{box-sizing:border-box;}
body{margin:0;padding:0;background:transparent;color:var(--text);font-family:ui-sans-serif,system-ui,-apple-system,"PingFang SC","Noto Sans SC",sans-serif;font-size:13px;line-height:1.5;}
.card{background:var(--surface);border:1px solid var(--border);border-radius:12px;padding:14px 16px;display:flex;flex-direction:column;gap:12px;}
.header{display:flex;flex-direction:column;gap:6px;}
.title{font-family:ui-serif,Georgia,"Times New Roman",serif;font-size:15px;font-weight:600;line-height:1.4;color:var(--text);word-break:break-word;margin:0;}
.meta{display:flex;align-items:center;flex-wrap:wrap;gap:8px;font-size:13px;line-height:1.4;color:var(--text);}
.type-badge{display:inline-flex;align-items:center;padding:2px 8px;border-radius:6px;background:var(--bg);border:1px solid var(--border);color:var(--clay);font-size:13px;font-weight:600;letter-spacing:0.03em;}
.file-size{font-size:13px;font-variant-numeric:tabular-nums;color:var(--text-muted);}
.actions{display:flex;flex-wrap:wrap;gap:8px;}
.btn{appearance:none;font-family:inherit;font-size:13px;font-weight:500;line-height:1.2;min-height:40px;padding:8px 14px;border-radius:8px;cursor:pointer;border:1px solid var(--border);background:var(--surface);color:var(--text);display:inline-flex;align-items:center;justify-content:center;transition:opacity .15s ease;}
.btn:active{opacity:0.82;}
.btn-primary{background:var(--accent);border-color:var(--accent);color:var(--surface);font-weight:600;}
.btn-secondary{background:var(--bg);border-color:var(--border);color:var(--clay);}
.status{font-size:13px;line-height:1.45;color:var(--accent);word-break:break-all;}
.status:empty{display:none;}
</style>
</head>
<body>
<article class="card">
  <div class="header">
    <h1 class="title" id="file-name">` + escName + `</h1>
    <div class="meta">
      <span class="type-badge">` + escTypeBadge + `</span>
      <span class="file-size">` + escSize + `</span>
    </div>
  </div>
  <div class="actions">
    <button type="button" class="btn btn-primary" id="btn-download">下载文件</button>
    <button type="button" class="btn btn-secondary" id="btn-share">生成直链</button>
    <button type="button" class="btn" id="btn-inspect">查看详情</button>
  </div>
  <div class="status" id="status-line" aria-live="polite"></div>
</article>
<script id="file-send-state" type="application/json">` + safeStateJSON + `</script>
<script>
(function(){
  var raw = document.getElementById('file-send-state');
  var state = {};
  try { state = JSON.parse(raw ? raw.textContent : '{}') || {}; } catch (e) { state = {}; }
  var statusEl = document.getElementById('status-line');
  function setStatus(msg){ if (statusEl) { statusEl.textContent = msg || ''; } }
  function bridge(){ return window.LuckyOpenUi || null; }
  function invokeOrAction(method, params, actionId){
    var b = bridge();
    if (b && typeof b.invoke === 'function') {
      Promise.resolve(b.invoke(method, params)).then(function(res){
        if (res && typeof res.url === 'string' && res.url) {
          setStatus(res.url);
        } else {
          setStatus('已完成');
        }
      }).catch(function(err){
        setStatus(err && err.message ? err.message : '操作失败');
      });
      return;
    }
    if (b && typeof b.sendAction === 'function') {
      b.sendAction({ action_id: actionId, payload: params });
      setStatus('已发送请求');
      return;
    }
    setStatus('当前环境暂不可用');
  }
  document.getElementById('btn-download').addEventListener('click', function(){
    invokeOrAction('downloadDeliverable', { deliverable_id: state.deliverable_id || '', file_url: state.file_url || '', file_name: state.file_name || '' }, 'download_deliverable');
  });
  document.getElementById('btn-share').addEventListener('click', function(){
    invokeOrAction('createDeliverableLink', { deliverable_id: state.deliverable_id || '', file_url: state.file_url || '', file_name: state.file_name || '' }, 'create_deliverable_link');
  });
  document.getElementById('btn-inspect').addEventListener('click', function(){
    var b = bridge();
    if (b && typeof b.sendAction === 'function') {
      b.sendAction({ action_id: 'deliverable_inspect', payload: { deliverable_id: state.deliverable_id || '', file_name: state.file_name || '' } });
      setStatus('已发送请求');
    } else {
      setStatus('当前环境暂不可用');
    }
  });
})();
</script>
</body>
</html>`
}
