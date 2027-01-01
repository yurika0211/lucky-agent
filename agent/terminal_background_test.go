package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yurika0211/luckyagent-runtime/metrics"
	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/sandbox"
	"github.com/yurika0211/luckyagent-runtime/session"
	"github.com/yurika0211/luckyagent-runtime/tool"
	"github.com/yurika0211/luckyagent-runtime/turn"
	toolkit "github.com/yurika0211/luckyagent-tools"
)

func TestBackgroundTerminalStartReturnsTaskIDWithoutKill(t *testing.T) {
	a, sess := newBackgroundTerminalAgent(t)

	start := time.Now()
	started := runNamedTool(t, a, sess, "terminal", map[string]any{
		"command":    "sleep 2",
		"background": true,
		"timeout":    1,
	})
	if time.Since(start) > time.Second {
		t.Fatalf("background start took %s", time.Since(start))
	}
	if started.Result == "" || strings.HasPrefix(started.Result, "Error:") {
		t.Fatalf("start = %s", started.Result)
	}
	id := backgroundTerminalTaskID(started.Result)
	if id == "" || !strings.Contains(started.Result, "background terminal started") {
		t.Fatalf("missing task_id in %q", started.Result)
	}
	t.Cleanup(func() { killBackgroundTask(t, a, sess, id) })

	time.Sleep(1200 * time.Millisecond)
	snap := runNamedTool(t, a, sess, "terminal_output", map[string]any{"task_id": id, "timeout": 0})
	if !strings.Contains(snap.Result, "state=running") {
		t.Fatalf("background sleep was killed inside the foreground timeout window: %s", snap.Result)
	}
}

func TestBackgroundTerminalOutputWaitDoesNotKill(t *testing.T) {
	a, sess := newBackgroundTerminalAgent(t)
	started := runNamedTool(t, a, sess, "terminal", map[string]any{
		"command":    "sleep 2",
		"background": true,
	})
	id := backgroundTerminalTaskID(started.Result)
	if id == "" {
		t.Fatalf("missing task_id in %q", started.Result)
	}
	t.Cleanup(func() { killBackgroundTask(t, a, sess, id) })

	start := time.Now()
	snap := runNamedTool(t, a, sess, "terminal_output", map[string]any{"task_id": id, "timeout": 1})
	if time.Since(start) > 3*time.Second {
		t.Fatalf("wait overran: %s", time.Since(start))
	}
	if !strings.Contains(snap.Result, "state=running") {
		t.Fatalf("wait killed or finished early: %s", snap.Result)
	}
}

func TestBackgroundTerminalKillStopsTask(t *testing.T) {
	a, sess := newBackgroundTerminalAgent(t)
	started := runNamedTool(t, a, sess, "terminal", map[string]any{
		"command":    "sleep 30",
		"background": true,
	})
	id := backgroundTerminalTaskID(started.Result)
	if id == "" {
		t.Fatalf("missing task_id in %q", started.Result)
	}
	killed := runNamedTool(t, a, sess, "terminal_kill", map[string]any{"task_id": id})
	if !strings.Contains(killed.Result, "state=killed") && !strings.Contains(killed.Result, "state=exited") {
		t.Fatalf("kill = %s", killed.Result)
	}
	snap := runNamedTool(t, a, sess, "terminal_output", map[string]any{"task_id": id, "timeout": 0})
	if strings.Contains(snap.Result, "state=running") {
		t.Fatalf("task still running after kill: %s", snap.Result)
	}
}

func TestForegroundTerminalStillTimesOut(t *testing.T) {
	a, sess := newBackgroundTerminalAgent(t)
	start := time.Now()
	fg := runNamedTool(t, a, sess, "terminal", map[string]any{
		"command": "sleep 30",
		"timeout": 1,
	})
	if !strings.Contains(fg.Result, "timed out after 1 seconds") {
		t.Fatalf("foreground timeout = %s", fg.Result)
	}
	if time.Since(start) > 8*time.Second {
		t.Fatalf("foreground kill returned too slowly: %s", time.Since(start))
	}
}

func TestBackgroundTerminalCompleteNotifiesSession(t *testing.T) {
	a, sess := newBackgroundTerminalAgent(t)
	var mu sync.Mutex
	var pushedSession, pushed string
	a.SetSessionEventSink(func(sessionID, content string) {
		mu.Lock()
		pushedSession = sessionID
		pushed = content
		mu.Unlock()
	})

	started := runNamedTool(t, a, sess, "terminal", map[string]any{
		"command":    "printf bg-done\\n",
		"background": true,
	})
	id := backgroundTerminalTaskID(started.Result)
	if id == "" {
		t.Fatalf("missing task_id in %q", started.Result)
	}

	deadline := time.Now().Add(3 * time.Second)
	var gotSession, got string
	for time.Now().Before(deadline) {
		mu.Lock()
		gotSession, got = pushedSession, pushed
		mu.Unlock()
		if strings.Contains(got, id) && (strings.Contains(got, "exited") || strings.Contains(got, "killed")) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if gotSession != sess.ID || !strings.Contains(got, id) {
		t.Fatalf("push = session %q content %q", gotSession, got)
	}
	reloaded, ok := a.sessions.Get(sess.ID)
	if !ok {
		t.Fatal("session missing")
	}
	messages := reloaded.GetMessages()
	if len(messages) == 0 || messages[len(messages)-1].Role != "assistant" || !strings.Contains(messages[len(messages)-1].Content, id) {
		t.Fatalf("messages = %#v", messages)
	}
}

func TestBackgroundTerminalMetricsSplitFromForeground(t *testing.T) {
	a, sess := newBackgroundTerminalAgent(t)
	bg := runNamedTool(t, a, sess, "terminal", map[string]any{
		"command":    "printf bg\\n",
		"background": true,
	})
	id := backgroundTerminalTaskID(bg.Result)
	if id != "" {
		t.Cleanup(func() { killBackgroundTask(t, a, sess, id) })
	}
	fg := runNamedTool(t, a, sess, "terminal", map[string]any{
		"command": "printf fg\\n",
		"timeout": 5,
	})
	_ = fg
	// Execution already recorded both calls. A second batch record would double-count.
	snap := a.ToolDurationSnapshot()
	if snap["terminal_background"].Calls != 1 {
		t.Fatalf("background calls = %#v", snap["terminal_background"])
	}
	if snap["terminal"].Calls != 1 {
		t.Fatalf("foreground calls = %#v", snap["terminal"])
	}
	prom := a.ToolMetricsPrometheus()
	if !strings.Contains(prom, `lh_tool_calls_by_name_total{tool="terminal_background",result="success"} 1`) {
		t.Fatalf("missing background series in:\n%s", prom)
	}
	if !strings.Contains(prom, `lh_tool_calls_by_name_total{tool="terminal",result="success"} 1`) {
		t.Fatalf("missing foreground series in:\n%s", prom)
	}
}

func TestToolMetricsNameSplitsBackgroundTerminal(t *testing.T) {
	if got := toolMetricsName("terminal", `{"command":"sleep 1","background":true}`, "task_id=shell-1\nbackground terminal started\n", 8*time.Millisecond); got != "terminal_background" {
		t.Fatalf("background name = %q", got)
	}
	if got := toolMetricsName("terminal", `{"command":"ls"}`, "ok", 40*time.Millisecond); got != "terminal" {
		t.Fatalf("foreground name = %q", got)
	}
	if got := toolMetricsName("web_search", `{"background":true}`, "", 12*time.Second); got != "web_search" {
		t.Fatalf("non-terminal name = %q", got)
	}
}

func newBackgroundTerminalAgent(t *testing.T) (*Agent, *session.Session) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("process-group signals are unix-only")
	}
	registry := tool.NewRegistry()
	tool.RegisterBuiltinTools(registry)
	sessions, err := session.NewManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sess := sessions.New()
	a := &Agent{
		tools:       registry,
		gateway:     tool.NewGateway(registry),
		sessions:    sessions,
		toolMetrics: newToolDurationMetrics(),
		metrics:     metrics.NewMetrics(),
	}
	a.installBackgroundTerminalNotify()
	authorizeTestAgentSandbox(t, a)
	t.Cleanup(func() { _ = a.Close() })
	return a, sess
}

func runNamedTool(t *testing.T, a *Agent, sess *session.Session, name string, args map[string]any) executedToolCall {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := a.sandboxSnapshot(sess)
	if err != nil {
		t.Fatal(err)
	}
	defer snap.Close()
	ctx := sandbox.WithSnapshot(context.Background(), snap)
	results := a.executeToolCallsOrderedContext(ctx, []provider.ToolCall{{
		ID:        name + "-1",
		Name:      name,
		Arguments: string(raw),
	}}, true, sess, map[string]int{}, map[string]string{}, 0, false)
	if len(results) != 1 {
		t.Fatalf("%s results = %d", name, len(results))
	}
	return results[0]
}

func killBackgroundTask(t *testing.T, a *Agent, sess *session.Session, id string) {
	t.Helper()
	if id == "" {
		return
	}
	_ = runNamedTool(t, a, sess, "terminal_kill", map[string]any{"task_id": id})
}

func TestBackgroundTerminalSnapshotsDelegatesToShellBackgroundList(t *testing.T) {
	var nilAgent *Agent
	if got := nilAgent.BackgroundTerminalSnapshots(); got != nil {
		t.Fatalf("expected nil from nil Agent, got %#v", got)
	}

	a := &Agent{}
	got := a.BackgroundTerminalSnapshots()
	want := toolkit.ShellBackgroundList()
	if len(got) != len(want) {
		t.Fatalf("snapshots len = %d, want %d", len(got), len(want))
	}
}

func TestBackgroundTerminalNoticeWithoutReadingLogs(t *testing.T) {
	a, first := newBackgroundTerminalAgent(t)
	second := a.sessions.New()
	messages := make(chan string, 2)
	a.SetSessionEventSink(func(id, content string) { messages <- id + " " + content })
	// A completion signal must work even when the model has not loaded
	// terminal_output. No registry call or session polling is required.
	outTool, _ := a.tools.Get("terminal_output")
	old := outTool.ContextDetailedHandler
	outTool.ContextDetailedHandler = func(exec tool.ExecutionContext, args map[string]any) (tool.ToolCallResult, error) {
		t.Error("observer called terminal_output")
		return old(exec, args)
	}
	firstStart := runNamedTool(t, a, first, "terminal", map[string]any{"command": "printf private-log; sleep 1; exit 7", "background": true})
	secondStart := runNamedTool(t, a, second, "terminal", map[string]any{"command": "printf other-log; exit 0", "background": true})
	firstID, secondID := backgroundTerminalTaskID(firstStart.Result), backgroundTerminalTaskID(secondStart.Result)
	if firstID == "" || secondID == "" || firstID == secondID {
		t.Fatal(firstStart.Result, secondStart.Result)
	}
	seen := map[string]bool{}
	for range 2 {
		select {
		case msg := <-messages:
			if strings.Contains(msg, "-log") || len(msg) > 200 {
				t.Fatal("raw data in notice", msg)
			}
			switch {
			case strings.HasPrefix(msg, first.ID+" ") && strings.Contains(msg, firstID) && strings.Contains(msg, "failed, exit_code=7"):
				seen[firstID] = true
			case strings.HasPrefix(msg, second.ID+" ") && strings.Contains(msg, secondID) && strings.Contains(msg, "exit_code=0"):
				seen[secondID] = true
			default:
				t.Fatal(msg)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("no notice")
		}
	}
	if len(seen) != 2 {
		t.Fatal(seen)
	}
}

func TestUnloadedTerminalCannotReportSuccess(t *testing.T) {
	c := &capabilityTurn{}
	for _, name := range []string{"terminal", "terminal_output", "mcp_whisper_whisper_transcribe"} {
		out, blocked := c.checkCall(&Agent{}, name)
		msg := observedToolMessage("test", executedToolCall{ToolCall: provider.ToolCall{Name: name}, Result: out}, out)
		if !blocked || msg.Status != "error" || !toolResultFailed(out) || backgroundTerminalTaskID(out) != "" {
			t.Fatalf("%s: %q %#v", name, out, msg.Status)
		}
	}
	if toolResultFailed("example: Tool not loaded in this request.") {
		t.Fatal("ordinary text misclassified")
	}
}

// A terminal path is not a deliverable. Verify the file after exit, then
// exercise the real file_send staging and existing OpenUI attachment binding.
func TestBackgroundTerminalVerifiedDelivery(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	dir := filepath.Join(home, ".luckyagent", "workspace")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	a, sess := newBackgroundTerminalAgent(t)
	res := runNamedTool(t, a, sess, "terminal", map[string]any{
		"background": true, "workdir": dir,
		"command": "printf 'verified' > result.txt; printf 'imaginary.txt'",
	})
	id := backgroundTerminalTaskID(res.Result)
	done, summary, err := toolkit.TerminalSession(sess.ID).Watch(id)
	if err != nil {
		t.Fatal(res.Result, err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("command timeout")
	}
	if code := summary().ExitCode; code == nil || *code != 0 {
		t.Fatal(summary())
	}
	src := filepath.Join(dir, "result.txt")
	content, err := os.ReadFile(src)
	if err != nil || string(content) != "verified" {
		t.Fatal(err, string(content))
	}
	r := toolkit.NewRegistry()
	r.Register(toolkit.FileSendTool())
	if _, err := r.Call("file_send", map[string]any{"path": filepath.Join(dir, "imaginary.txt")}); err == nil {
		t.Fatal("unverified output accepted")
	}
	raw, err := r.Call("file_send", map[string]any{"path": src})
	if err != nil {
		t.Fatal(err)
	}
	card, _ := takeOrBuildOpenUIDelta("file_send", raw, "android")
	if card == nil || !strings.HasPrefix(card.TreeID, "file-send-") {
		t.Fatal("missing bound attachment")
	}
	files, err := filepath.Glob(filepath.Join(dir, "deliverables", "*.txt"))
	if err != nil || len(files) != 1 {
		t.Fatal(files, err)
	}
	staged, err := os.ReadFile(files[0])
	if err != nil || string(staged) != "verified" {
		t.Fatal("unexpected attachment")
	}
}

func TestTerminalOutputReadStatusIgnoresCommandLog(t *testing.T) {
	a, owner := newBackgroundTerminalAgent(t)
	started := runNamedTool(t, a, owner, "terminal", map[string]any{
		"command": "printf 'example: command timed out'; exit 7", "background": true,
	})
	id := backgroundTerminalTaskID(started.Result)
	if id == "" {
		t.Fatalf("missing task id: %s", started.Result)
	}
	args := map[string]any{"task_id": id, "offset": 0, "limit": 128, "timeout": 3}
	read := runNamedTool(t, a, owner, "terminal_output", args)
	var page toolkit.ShellBackgroundOutputChunk
	if err := json.Unmarshal([]byte(read.Result), &page); err != nil || page.TaskID != id || page.Chunk != "example: command timed out" || page.ExitCode == nil || *page.ExitCode != 7 {
		t.Fatalf("unexpected log page: %s (%v)", read.Result, err)
	}
	history := observedToolMessage("test-run", read, read.Result)
	events := make(chan ChatEvent, 1)
	emitObservedToolResult(events, "cli", read)
	live := <-events
	if history.Status != "ok" || live.ToolStatus != "ok" || history.Content != read.Result || live.Result != read.Result {
		t.Errorf("successful page read: history=%s live=%s, process exit=%d", history.Status, live.ToolStatus, *page.ExitCode)
	}
	foreign := runNamedTool(t, a, a.sessions.New(), "terminal_output", args)
	if _, _, status := toolObservation(foreign); status == "ok" || strings.Contains(foreign.Result, page.Chunk) {
		t.Fatalf("foreign read returned status %s: %s", status, foreign.Result)
	}
	stat := a.ToolDurationSnapshot()["terminal_output"]
	if stat.Calls != 1 || stat.Failures != 1 {
		t.Errorf("read metrics: successes=%d failures=%d", stat.Calls, stat.Failures)
	}

	var progress evidenceWindow
	progress.observe(a, read)
	if !progress.Novel {
		t.Fatal("successful log page did not count as evidence")
	}

	// Persist a real read receipt and reconstruct it as durable replay does.
	snap, err := a.sandboxSnapshot(owner)
	if err != nil {
		t.Fatal(err)
	}
	defer snap.Close()
	ctx := sandbox.WithSnapshot(context.Background(), snap)
	result, err := a.executeToolWithSessionDetailedContext(ctx, read.ToolCall.Name, read.ToolCall.Arguments, true, owner)
	if err != nil {
		t.Fatal(err)
	}
	detail, err := (durableToolEvidence{Result: result}).encode(nil)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := restoreDurableEvidence(turn.DurableOperation{Detail: detail}, read.ToolCall.Arguments, nil)
	if err != nil {
		t.Fatal(err)
	}
	replayed := restored.observation(read.ToolCall)
	if replayed.observationStatus() != "ok" || replayed.Result != read.Result {
		t.Fatal("durable replay lost the successful read receipt or log page")
	}
}
