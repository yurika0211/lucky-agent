package agent

import (
	"context"
	toolkit "github.com/yurika0211/luckyagent-tools"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yurika0211/luckyagent-runtime/config"
	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/session"
	"github.com/yurika0211/luckyagent-runtime/tool"
	taskstore "github.com/yurika0211/luckyagent-tools/task"
)

func TestLoopStateString(t *testing.T) {
	tests := []struct {
		state    LoopState
		expected string
	}{
		{StateReason, "Reason"},
		{StateAct, "Act"},
		{StateObserve, "Observe"},
		{StateDone, "Done"},
	}
	for _, tt := range tests {
		if got := tt.state.String(); got != tt.expected {
			t.Errorf("LoopState(%d).String() = %q, want %q", tt.state, got, tt.expected)
		}
	}
}

func TestDefaultLoopConfig(t *testing.T) {
	cfg := DefaultLoopConfig()
	if cfg.MaxIterations != 10 {
		t.Errorf("expected 10 iterations, got %d", cfg.MaxIterations)
	}
	if cfg.AutoApprove != false {
		t.Error("expected AutoApprove false by default")
	}
	if cfg.RepeatToolCallLimit != 3 {
		t.Errorf("expected repeat limit 3, got %d", cfg.RepeatToolCallLimit)
	}
	if cfg.ToolOnlyIterationLimit != 3 {
		t.Errorf("expected tool-only iteration limit 3, got %d", cfg.ToolOnlyIterationLimit)
	}
	if cfg.DuplicateFetchLimit != 1 {
		t.Errorf("expected duplicate fetch limit 1, got %d", cfg.DuplicateFetchLimit)
	}
}

func TestAppendEphemeralToolSchemasUsesSessionScope(t *testing.T) {
	service := tool.NewEphemeralCredentialToolService(t.TempDir())
	registry := tool.NewRegistry()
	service.RegisterTools(registry)
	factory, ok := registry.Get("create_ephemeral_credential_tool")
	if !ok {
		t.Fatal("temporary tool factory was not registered")
	}
	run, finish := toolkit.BeginCredentialRun(context.Background())
	defer finish()
	created, err := factory.ContextDetailedHandler(tool.ExecutionContext{Context: run, SessionID: "session-a"}, map[string]any{
		"credential_ref": "ref-1",
		"name":           "temporary",
		"description":    "temporary test tool",
		"url_template":   "https://example.com/resource",
	})
	if err != nil {
		t.Fatal(err)
	}
	name := ""
	for _, field := range strings.Fields(created.Output) {
		if strings.HasPrefix(field, "tool_name=") {
			name = strings.TrimPrefix(field, "tool_name=")
		}
	}
	if name == "" {
		t.Fatalf("temporary tool name missing: %s", created.Output)
	}

	a := &Agent{toolServices: &tool.Services{Ephemeral: service}}
	opts := a.appendEphemeralToolSchemas(provider.CallOptions{}, "session-a")
	if len(opts.Tools) != 1 || functionToolNameFromSchema(opts.Tools[0]) != name {
		t.Fatalf("session-a tools = %#v", opts.Tools)
	}
	a.tools = registry
	a.provider = &requestCaptureProvider{}
	for _, id := range []string{"session-a", "session-b"} {
		cfg, initial := capabilityFixture(t, "调用 "+name, a, LoopConfig{SessionID: id})
		if _, err := a.chatLoopIteration(context.Background(), nil, initial, false, cfg.turn.Provider); err != nil {
			t.Fatal(err)
		}
		if toolNamesIn(a.provider.(*requestCaptureProvider).opts.Tools)[name] != (id == "session-a") {
			t.Fatalf("session %s temporary schema mismatch", id)
		}
		if _, blocked := a.modelCallBlocked(nil, provider.ToolCall{Name: name}, id); blocked != (id != "session-a") {
			t.Fatalf("session %s execution scope mismatch", id)
		}
		_, found := cfg.capabilities.index(a)["tool:"+name]
		if found != (id == "session-a") {
			t.Fatalf("temporary tool visible in %s: %v", id, found)
		}
	}
	if other := a.appendEphemeralToolSchemas(provider.CallOptions{}, "session-b"); len(other.Tools) != 0 {
		t.Fatalf("session-b unexpectedly saw tools: %#v", other.Tools)
	}
	t.Setenv(capabilityRoutingEnv, "false")
	cfg := LoopConfig{SessionID: "session-a", turn: &TurnContext{Provider: a.providerSnapshotForTurn("你好")}}
	a.applyIntentToolGating(&cfg, "你好")
	legacy := a.buildLoopCallOptions("你好", cfg)
	for _, want := range []bool{true, false} {
		if !want {
			service.RevokeSession("session-a")
		}
		if _, err := a.chatLoopIteration(context.Background(), nil, legacy, false, cfg.turn.Provider); err != nil {
			t.Fatal(err)
		}
		if toolNamesIn(a.provider.(*requestCaptureProvider).opts.Tools)[name] != want {
			t.Fatal("legacy visibility after revoke")
		}
	}
}

func TestEmitChatToolResultEventRetainsFullResultAndMemoryTrace(t *testing.T) {
	events := make(chan ChatEvent, 2)
	result := "prefix-" + strings.Repeat("full tool output ", 100) + "-suffix"
	emitChatToolResultEvent(events, "terminal", result, map[string]any{
		"memory_trace": map[string]any{"source": "test"},
	}, 1500*time.Millisecond)

	toolEvent := <-events
	if toolEvent.Type != ChatEventToolResult || toolEvent.Result != result || !strings.Contains(toolEvent.Content, result) {
		t.Fatalf("tool result event did not retain full output: %#v", toolEvent)
	}
	if toolEvent.Duration != 1500*time.Millisecond {
		t.Fatalf("tool result duration = %s", toolEvent.Duration)
	}
	traceEvent := <-events
	if traceEvent.Name != chatEventMemoryTraceName || !strings.Contains(traceEvent.Result, `"source":"test"`) {
		t.Fatalf("memory trace event = %#v", traceEvent)
	}
}

func TestComputerObserveOnlyBatch(t *testing.T) {
	if !computerObserveOnlyBatch([]provider.ToolCall{{Name: "computer_observe"}}) {
		t.Fatal("expected a single computer_observe call to be observation-only")
	}
	if computerObserveOnlyBatch([]provider.ToolCall{{Name: "computer_observe"}, {Name: "computer_act"}}) {
		t.Fatal("expected mixed observe/act batch not to be observation-only")
	}
	if !computerObserveOnlyBatch([]provider.ToolCall{{Name: "computer_observe"}, {Name: "terminal"}}) {
		t.Fatal("expected observe plus unrelated tools to remain observation-only")
	}
	state := newLoopRuntimeState()
	if state.trackComputerObservationLoop([]provider.ToolCall{{Name: "computer_observe"}}, 2) {
		t.Fatal("first observation should not stop the loop")
	}
	if !state.trackComputerObservationLoop([]provider.ToolCall{{Name: "computer_observe"}}, 2) {
		t.Fatal("second consecutive observation should stop the loop")
	}
	if state.trackComputerObservationLoop([]provider.ToolCall{{Name: "computer_act"}}, 2) {
		t.Fatal("an action should reset observation-only tracking")
	}
	state = newLoopRuntimeState()
	for i := 0; i < 19; i++ {
		if state.trackComputerObservationLoop([]provider.ToolCall{{Name: "computer_observe"}}, 20) {
			t.Fatalf("observe batch %d should not stop with limit 20", i+1)
		}
	}
	if !state.trackComputerObservationLoop([]provider.ToolCall{{Name: "computer_observe"}}, 20) {
		t.Fatal("20th consecutive observation should stop the loop with limit 20")
	}
	streamState := &streamConvergenceState{}
	if streamState.trackComputerObservationLoop([]provider.ToolCall{{Name: "computer_observe"}}, 2) {
		t.Fatal("stream first observation should not stop the loop")
	}
	if !streamState.trackComputerObservationLoop([]provider.ToolCall{{Name: "computer_observe"}}, 2) {
		t.Fatal("stream second observation should stop the loop")
	}
}

func TestComputerActDirectiveForcesActionAfterActionIntent(t *testing.T) {
	calls := []provider.ToolCall{{
		Name:      "computer_observe",
		Arguments: `{"format":"image","reason":"Get a frame, then click the taskbar icon."}`,
	}}
	messages := appendComputerActDirective(nil, calls)
	if !hasPendingComputerActDirective(messages) {
		t.Fatal("expected a pending computer_act directive")
	}
	base := provider.CallOptions{Tools: []map[string]any{
		{"function": map[string]any{"name": "computer_observe"}},
		{"function": map[string]any{"name": "computer_act"}},
	}}
	prepared := prepareLoopCallOptions(messages, base, false)
	if forcedToolChoiceName(prepared.ToolChoice) != "computer_act" {
		t.Fatalf("expected computer_act to be forced, got %#v", prepared.ToolChoice)
	}
	if len(prepared.Tools) != 1 || functionToolNameFromSchema(prepared.Tools[0]) != "computer_act" {
		t.Fatalf("expected only computer_act to remain available, got %#v", prepared.Tools)
	}
	messages = append(messages, provider.Message{Role: "assistant", ToolCalls: []provider.ToolCall{{Name: "computer_act"}}})
	if hasPendingComputerActDirective(messages) {
		t.Fatal("computer_act should clear the pending directive")
	}
}

func TestStreamConvergenceRequiresWaitForDelegatedTasks(t *testing.T) {
	state := &streamConvergenceState{}
	state.rememberToolCallResult("subagent", `{"action":"delegate"}`, `{"task_id":"task-1"}`, 0)
	if !state.hasPendingDelegateTasks() {
		t.Fatal("expected delegated task to require collection")
	}
	state.rememberToolCallResult("subagent", `{"action":"status"}`, `{"task_id":"task-1","status":"completed"}`, 0)
	if _, blocked := state.pendingDelegateWaitMessage(); !blocked {
		t.Fatal("task_status must not replace an explicit wait_for_tasks call")
	}
	state.rememberToolCallResult("subagent", `{"action":"wait"}`, `{"all_terminal":true,"tasks":[{"task_id":"task-1","status":"completed"}]}`, 0)
	if state.hasPendingDelegateTasks() {
		t.Fatal("expected terminal wait result to clear delegated task")
	}
}

func TestStreamConvergenceDoesNotBlockOnBackgroundDelegate(t *testing.T) {
	state := &streamConvergenceState{}
	state.rememberToolCallResult("subagent", `{"action":"delegate","background":true}`, `{"task_id":"task-bg","background":true}`, 0)
	if state.hasPendingDelegateTasks() {
		t.Fatal("background delegate must release the current answer")
	}
	if _, blocked := state.pendingDelegateWaitMessage(); blocked {
		t.Fatal("background delegate must not force wait_for_tasks")
	}
	state.rememberToolCallResult("subagent", `{"action":"wait"}`, `{"all_terminal":true,"tasks":[{"task_id":"task-bg","status":"completed"}]}`, 0)
	if _, ok := state.backgroundDelegateTaskIDs["task-bg"]; ok {
		t.Fatal("terminal wait should clear background task tracking")
	}
}

func TestContainsComputerToolCall(t *testing.T) {
	if containsComputerUseToolCall([]provider.ToolCall{{Name: "terminal"}, {Name: "file_read"}}) {
		t.Fatal("did not expect a non-computer batch to be marked as desktop control")
	}
	if !containsComputerUseToolCall([]provider.ToolCall{{Name: "terminal"}, {Name: "computer_observe"}}) {
		t.Fatal("expected mixed terminal/observe batch to be marked as desktop control")
	}
	if !containsComputerUseToolCall([]provider.ToolCall{{Name: "computer_act"}}) {
		t.Fatal("expected computer_act batch to be marked as desktop control")
	}
}

func TestFilterFunctionTools(t *testing.T) {
	tools := []map[string]any{
		{"type": "function", "function": map[string]any{"name": "autonomy"}},
		{"type": "function", "function": map[string]any{"name": "terminal"}},
	}

	got := filterFunctionTools(tools, []string{"autonomy"})
	if len(got) != 1 {
		t.Fatalf("expected one tool after filtering, got %d", len(got))
	}
	if functionToolNameFromSchema(got[0]) != "terminal" {
		t.Fatalf("expected terminal tool to remain, got %#v", got[0])
	}
}

func TestFilterFunctionToolsResolvesOpenAICompatibleName(t *testing.T) {
	tools := []map[string]any{
		{"type": "function", "function": map[string]any{"name": "demo_echo"}},
		{"type": "function", "function": map[string]any{"name": "terminal"}},
	}

	got := filterFunctionTools(tools, []string{"demo.echo"})
	if len(got) != 1 || functionToolNameFromSchema(got[0]) != "terminal" {
		t.Fatalf("expected dotted disabled name to hide its model alias, got %#v", got)
	}
}

func TestNormalizeToolChoiceForToolsDropsUnavailableForcedTool(t *testing.T) {
	choice := map[string]any{
		"type": "function",
		"function": map[string]any{
			"name": "skill_read",
		},
	}
	tools := []map[string]any{
		{"type": "function", "function": map[string]any{"name": "web_search"}},
	}

	if got := normalizeToolChoiceForTools(choice, tools); got != "auto" {
		t.Fatalf("expected auto after forced tool is unavailable, got %#v", got)
	}
	if got := normalizeToolChoiceForTools(choice, nil); got != "none" {
		t.Fatalf("expected none without tools, got %#v", got)
	}
}

func TestApplySimpleTaskLoopTuningDefaults(t *testing.T) {
	loopCfg := LoopConfig{
		MaxIterations:          10,
		Timeout:                60 * time.Second,
		RepeatToolCallLimit:    3,
		ToolOnlyIterationLimit: 3,
	}

	applySimpleTaskLoopTuning(&loopCfg, "check workspace files", config.AgentLoopConfig{})

	if loopCfg.MaxIterations != 3 {
		t.Fatalf("expected max iterations to be reduced to 3, got %d", loopCfg.MaxIterations)
	}
	if loopCfg.Timeout != 25*time.Second {
		t.Fatalf("expected timeout to be reduced to 25s, got %s", loopCfg.Timeout)
	}
	if loopCfg.RepeatToolCallLimit != 2 {
		t.Fatalf("expected repeat tool call limit to be reduced to 2, got %d", loopCfg.RepeatToolCallLimit)
	}
	if loopCfg.ToolOnlyIterationLimit != 2 {
		t.Fatalf("expected tool-only iteration limit to be reduced to 2, got %d", loopCfg.ToolOnlyIterationLimit)
	}
}

func TestApplySimpleTaskLoopTuningConfigurable(t *testing.T) {
	loopCfg := LoopConfig{
		MaxIterations:          10,
		Timeout:                60 * time.Second,
		RepeatToolCallLimit:    8,
		ToolOnlyIterationLimit: 7,
	}
	agentCfg := config.AgentLoopConfig{
		SimpleLocalInspection: config.SimpleLocalInspectionConfig{
			MaxIterations:          5,
			TimeoutSeconds:         12,
			RepeatToolCallLimit:    4,
			ToolOnlyIterationLimit: 6,
		},
	}

	applySimpleTaskLoopTuning(&loopCfg, "check workspace files", agentCfg)

	if loopCfg.MaxIterations != 5 {
		t.Fatalf("expected max iterations 5, got %d", loopCfg.MaxIterations)
	}
	if loopCfg.Timeout != 12*time.Second {
		t.Fatalf("expected timeout 12s, got %s", loopCfg.Timeout)
	}
	if loopCfg.RepeatToolCallLimit != 4 {
		t.Fatalf("expected repeat tool call limit 4, got %d", loopCfg.RepeatToolCallLimit)
	}
	if loopCfg.ToolOnlyIterationLimit != 6 {
		t.Fatalf("expected tool-only iteration limit 6, got %d", loopCfg.ToolOnlyIterationLimit)
	}
}

func TestExtractRequiredToolNames(t *testing.T) {
	reg := tool.NewRegistry()
	reg.Register(&tool.Tool{Name: "file_read", Enabled: true})
	reg.Register(&tool.Tool{Name: "current_time", Enabled: true})
	reg.Register(&tool.Tool{Name: "terminal", Enabled: true})

	a := &Agent{tools: reg}
	got := a.extractRequiredToolNames("请必须调用 file_read 和 current_time，最后不要用 terminal")

	if len(got) != 2 {
		t.Fatalf("expected file_read and current_time only, got %d (%v)", len(got), got)
	}
	if got[0] != "file_read" || got[1] != "current_time" {
		t.Fatalf("unexpected order: %v", got)
	}
}

func TestExtractRequiredToolNamesIgnoresDomainMentions(t *testing.T) {
	reg := tool.NewRegistry()
	reg.Register(&tool.Tool{Name: "cron", Enabled: true})
	reg.Register(&tool.Tool{Name: "rag_search", Enabled: true})

	a := &Agent{tools: reg}
	if got := a.extractRequiredToolNames("列出 cron 任务，但不要暂停或删除任何任务。"); len(got) != 0 {
		t.Fatalf("expected cron domain mention not to force a tool, got %v", got)
	}
	if got := a.extractRequiredToolNames("必须调用 rag_search 搜索记忆"); len(got) != 1 || got[0] != "rag_search" {
		t.Fatalf("expected explicit rag_search mention, got %v", got)
	}
}

func TestShouldForceSearchSynthesis(t *testing.T) {
	if shouldForceSearchSynthesis(1, 2) {
		t.Fatal("should not force synthesis with insufficient evidence")
	}
	if shouldForceSearchSynthesis(2, 1) {
		t.Fatal("should not force synthesis with insufficient tool-only iterations")
	}
	if !shouldForceSearchSynthesis(2, 2) {
		t.Fatal("expected synthesis to be forced")
	}
}

func TestIsUsefulSearchEvidence(t *testing.T) {
	if !isUsefulSearchEvidence("web_search", "Results for: 四川大学 食堂\n\n1. Test") {
		t.Fatal("expected non-empty search results to count as evidence")
	}
	if isUsefulSearchEvidence("web_search", "No results found for '四川大学 食堂' (all search sources failed)") {
		t.Fatal("expected no-results output not to count as evidence")
	}
	if isUsefulSearchEvidence("terminal", "Results for: 四川大学 食堂") {
		t.Fatal("non-search tools should not count as search evidence")
	}
}

func TestCompactToolResultForContext(t *testing.T) {
	long := "Results for: test\n\n" + strings.Repeat("x", 5000) + "TAIL-EVIDENCE"
	got := compactToolResultForContext("web_search", long)
	if len([]rune(got)) > 2400 {
		t.Fatalf("web_search result exceeds its rune budget: %d", len([]rune(got)))
	}
	if len(got) >= len(long) {
		t.Fatal("expected web_search result to be compacted")
	}
	if !strings.Contains(got, "omitted for context") && !strings.Contains(got, "middle omitted for context") {
		t.Fatal("expected an omission marker")
	}
	if !strings.Contains(got, "Results for: test") {
		t.Fatal("expected head of result to be preserved")
	}
	if !strings.Contains(got, "TAIL-EVIDENCE") {
		t.Fatal("expected tail of result to be preserved")
	}
}

func TestNormalizedToolTarget(t *testing.T) {
	args := `{"url":"https://Example.com/path#frag","max_chars":5000}`
	got := normalizedToolTarget("web_fetch", args)
	if got != "https://example.com/path" {
		t.Fatalf("unexpected normalized target: %q", got)
	}
	if normalizedToolTarget("web_search", args) != "" {
		t.Fatal("non-web_fetch tool should not have target")
	}
}

func TestExecuteToolMaybeDedupSkipsDuplicateFetch(t *testing.T) {
	a := &Agent{}
	repeats := map[string]int{"https://example.com/path": 2}
	last := map[string]string{"https://example.com/path": "Fetched content"}
	out, err := a.executeToolMaybeDedup("web_fetch", `{"url":"https://example.com/path"}`, true, nil, repeats, last, 1)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(out, "Skipped duplicate web_fetch") {
		t.Fatalf("expected duplicate skip message, got %q", out)
	}
	if !strings.Contains(out, "Fetched content") {
		t.Fatalf("expected cached content to be reused, got %q", out)
	}
}

func TestToolCallSignatureCanonicalizesArguments(t *testing.T) {
	sig1 := toolCallSignature("web_fetch", `{"url":"https://example.com","max_chars":500}`)
	sig2 := toolCallSignature("web_fetch", `{"max_chars":500,"url":"https://example.com"}`)
	if sig1 != sig2 {
		t.Fatalf("expected canonical signatures to match, got %q vs %q", sig1, sig2)
	}
}

func TestBuildFinalAnswerRAGDocument(t *testing.T) {
	source, title, content, ok := buildFinalAnswerRAGDocument(
		"请总结一下 LuckyAgent 的 RAG 设计",
		"结论：当前已经有 SQLite 持久化，但资料沉淀链路还不统一。",
	)
	if !ok {
		t.Fatal("expected document to be built")
	}
	if !strings.HasPrefix(source, "conversation/final/") {
		t.Fatalf("expected conversation final source, got %q", source)
	}
	if title != "请总结一下 LuckyAgent 的 RAG 设计" {
		t.Fatalf("unexpected title: %q", title)
	}
	if !strings.Contains(content, "Final Answer:\n结论：当前已经有 SQLite 持久化") {
		t.Fatalf("expected final answer content, got %q", content)
	}
	if !strings.Contains(content, "User Request:\n请总结一下 LuckyAgent 的 RAG 设计") {
		t.Fatalf("expected user request context, got %q", content)
	}
}

func TestBuildFinalAnswerRAGDocumentSkipsEmptyAnswer(t *testing.T) {
	source, title, content, ok := buildFinalAnswerRAGDocument("hello", "   ")
	if ok {
		t.Fatalf("expected empty answer to be skipped, got source=%q title=%q content=%q", source, title, content)
	}
}

func TestAppendRunningTaskNotice(t *testing.T) {
	store, err := taskstore.NewFileStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	if _, err := store.Create(taskstore.Record{
		ID:          "task-running",
		Status:      taskstore.StatusRunning,
		Description: "still running",
	}); err != nil {
		t.Fatalf("Create running task: %v", err)
	}
	if _, err := store.Create(taskstore.Record{
		ID:          "task-done",
		Status:      taskstore.StatusCompleted,
		Description: "done",
	}); err != nil {
		t.Fatalf("Create completed task: %v", err)
	}
	a := &Agent{taskStore: store}
	got := a.appendRunningTaskNotice("base answer")
	if !strings.Contains(got, "base answer") || !strings.Contains(got, "task-running") {
		t.Fatalf("expected running task notice, got %q", got)
	}
	if strings.Contains(got, "task-done") {
		t.Fatalf("completed task should not be included, got %q", got)
	}
}

func TestSaveFinalAnswerDocument(t *testing.T) {
	cfg, err := config.NewManagerWithDir(t.TempDir())
	if err != nil {
		t.Fatalf("NewManagerWithDir() error = %v", err)
	}

	a := &Agent{cfg: cfg}
	err = a.saveFinalAnswerDocument(
		"session-123",
		"请总结一下当前项目的持久化设计",
		"结论：当前已经有 session、memory 和 RAG 持久化。",
	)
	if err != nil {
		t.Fatalf("saveFinalAnswerDocument() error = %v", err)
	}

	dir := filepath.Join(cfg.HomeDir(), "knowledge", "final_answers")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir() error = %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected 1 saved document, got %d", len(entries))
	}

	data, err := os.ReadFile(filepath.Join(dir, entries[0].Name()))
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	text := string(data)
	if !strings.Contains(text, "# 请总结一下当前项目的持久化设计") {
		t.Fatalf("expected title in document, got %q", text)
	}
	if !strings.Contains(text, "## Final Answer") {
		t.Fatalf("expected final answer section, got %q", text)
	}
	if !strings.Contains(text, "## User Request") {
		t.Fatalf("expected user request section, got %q", text)
	}
	if !strings.Contains(text, "- Session ID: session-123") {
		t.Fatalf("expected session id in document, got %q", text)
	}
}

func TestUpdateShellContextUsesSessionCwdAndEnv(t *testing.T) {
	baseDir := t.TempDir()
	subDir := filepath.Join(baseDir, "child")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatalf("mkdir subdir: %v", err)
	}

	sess := session.NewSession("test", t.TempDir())
	sess.SetCwd(baseDir)
	sess.SetEnv("OLD_KEY", "old")

	a := &Agent{}
	a.updateShellContext(sess, `cd child && export GREETING="hello world" && unset OLD_KEY`, "")

	if got := sess.GetCwd(); got != subDir {
		t.Fatalf("expected cwd %q, got %q", subDir, got)
	}
	env := sess.GetEnv()
	if env["GREETING"] != "hello world" {
		t.Fatalf("expected GREETING to be unquoted, got %q", env["GREETING"])
	}
	if _, ok := env["OLD_KEY"]; ok {
		t.Fatal("expected OLD_KEY to be removed")
	}
}

func TestNegatedWriteDoesNotDropLaterRead(t *testing.T) {
	reg := tool.NewRegistry()
	for _, name := range []string{"file_read", "file_write", "ask_user", "subagent"} {
		reg.Register(&tool.Tool{Name: name, Enabled: true})
	}
	a := &Agent{tools: reg}
	got := a.extractRequiredToolNames(`严格按顺序做，不要解释。
第一轮只调用一次 file_read，读取 internal/gateway/telegram/handler.go。
不要调用 file_write、ask_user、subagent。`)
	if len(got) != 1 || got[0] != "file_read" {
		t.Fatalf("file_read must stay required, got %v", got)
	}

	got = a.extractRequiredToolNames("先不要用 file_write。必须调用 file_read")
	if len(got) != 1 || got[0] != "file_read" {
		t.Fatalf("later file_read dropped, got %v", got)
	}
}

func TestEnglishNegationDoesNotDropLaterRequiredTool(t *testing.T) {
	reg := tool.NewRegistry()
	for _, name := range []string{"terminal", "file_read", "file_write", "current_time"} {
		reg.Register(&tool.Tool{Name: name, Enabled: true})
	}
	a := &Agent{tools: reg}

	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{name: "period after another tool", input: "Don't use terminal. Must call file_read", expected: "file_read"},
		{name: "period before use", input: "Never call file_write. Use file_read.", expected: "file_read"},
		{name: "implicit sentence boundary", input: "Do not call file_write. call file_read", expected: "file_read"},
		{name: "same tool mentioned twice", input: "Don't use file_read. Now call file_read for real.", expected: "file_read"},
		{name: "comma does not end negation", input: "Never call file_write, use file_read. Must call current_time", expected: "current_time"},
		{name: "comma keeps negation", input: "Don't call file_read, use file_write. Must call current_time", expected: "current_time"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := a.extractRequiredToolNames(tt.input)
			if tt.expected == "" {
				if len(got) != 0 {
					t.Fatalf("expected no required tools, got %v", got)
				}
				return
			}
			if len(got) != 1 || got[0] != tt.expected {
				t.Fatalf("expected %s only, got %v", tt.expected, got)
			}
		})
	}
}

func TestEnglishNegationSpansCommaSeparatedToolList(t *testing.T) {
	reg := tool.NewRegistry()
	for _, name := range []string{"file_read", "file_write"} {
		reg.Register(&tool.Tool{Name: name, Enabled: true})
	}
	a := &Agent{tools: reg}

	got := a.extractRequiredToolNames("Don't call file_read, file_write")
	if len(got) != 0 {
		t.Fatalf("comma-separated negated tool list must stay negated, got %v", got)
	}
}
