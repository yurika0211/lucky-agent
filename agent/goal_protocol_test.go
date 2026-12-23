package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/session"
	"github.com/yurika0211/luckyagent-runtime/tool"
)

func writeGoalFixture(t *testing.T, ws, target, goal, current string) {
	t.Helper()
	dir := filepath.Join(ws, ".note", "goal-"+target)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if goal != "" {
		if err := os.WriteFile(filepath.Join(dir, "goal.md"), []byte(goal), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if current != "" {
		if err := os.WriteFile(filepath.Join(dir, "current.md"), []byte(current), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestGoalSnapshotMissingWhenNoFiles(t *testing.T) {
	ws := t.TempDir()
	snap := LoadGoalSnapshot(ws, "demo")
	if snap.Status != GoalStatusMissing {
		t.Fatalf("status = %s, want missing", snap.Status)
	}
	if !strings.Contains(GoalSetupPrompt(snap), "目标简称") {
		t.Fatalf("setup prompt should ask for target: %s", GoalSetupPrompt(snap))
	}
}

func TestGoalSnapshotReadyReadsDiskFreshEachTurn(t *testing.T) {
	ws := t.TempDir()
	writeGoalFixture(t, ws, "demo", "整体目标A", "本轮目标A")
	snap := LoadGoalSnapshot(ws, "demo")
	if snap.Status != GoalStatusReady {
		t.Fatalf("status = %s issues=%v", snap.Status, snap.Issues)
	}
	if snap.GoalPath != ".note/goal-demo/goal.md" || snap.CurrentPath != ".note/goal-demo/current.md" {
		t.Fatalf("relative paths = %q %q", snap.GoalPath, snap.CurrentPath)
	}
	if snap.GoalContent != "整体目标A" || snap.CurrentContent != "本轮目标A" {
		t.Fatalf("content mismatch: %+v", snap)
	}
	firstHash := snap.CurrentHash
	writeGoalFixture(t, ws, "demo", "整体目标A", "本轮目标B")
	next := LoadGoalSnapshot(ws, "demo")
	if next.CurrentContent != "本轮目标B" || next.CurrentHash == firstHash {
		t.Fatalf("snapshot was not re-read from disk: %+v", next)
	}
	header := RenderGoalHeader(next)
	for _, want := range []string{goalHeaderMarker, "整体目标A", "本轮目标B", ".note/goal-demo/goal.md", ".note/goal-demo/current.md"} {
		if !strings.Contains(header, want) {
			t.Fatalf("header missing %q:\n%s", want, header)
		}
	}
}

func TestGoalSnapshotInvalidOnDamagedFiles(t *testing.T) {
	ws := t.TempDir()
	writeGoalFixture(t, ws, "demo", "整体目标", "   \n")
	snap := LoadGoalSnapshot(ws, "demo")
	if snap.Status != GoalStatusInvalid {
		t.Fatalf("empty current status = %s, want invalid", snap.Status)
	}
	if !strings.Contains(GoalInvalidPrompt(snap), "current.md") {
		t.Fatalf("invalid prompt missing file name: %s", GoalInvalidPrompt(snap))
	}
	if err := os.WriteFile(filepath.Join(ws, ".note", "goal-demo", "current.md"), []byte{0xff, 0xfe}, 0o644); err != nil {
		t.Fatal(err)
	}
	if snap := LoadGoalSnapshot(ws, "demo"); snap.Status != GoalStatusInvalid {
		t.Fatalf("invalid utf8 status = %s, want invalid", snap.Status)
	}
}

func TestGoalHeaderNotDuplicated(t *testing.T) {
	snap := GoalSnapshot{
		Status:         GoalStatusReady,
		GoalPath:       ".note/goal-demo/goal.md",
		CurrentPath:    ".note/goal-demo/current.md",
		GoalContent:    "整体",
		CurrentContent: "本轮",
	}
	once := ApplyGoalHeader("模型正文", snap)
	if strings.Count(once, goalHeaderMarker) != 1 || !strings.HasSuffix(once, "模型正文") {
		t.Fatalf("unexpected header application: %q", once)
	}
	twice := ApplyGoalHeader(once, snap)
	if twice != once {
		t.Fatalf("header duplicated: %q", twice)
	}
	modelWritten := "【目标｜系统生成】\n整体目标（.note/goal-demo/goal.md）：整体\n本轮目标（.note/goal-demo/current.md）：本轮\n模型正文"
	if got := ApplyGoalHeader(modelWritten, snap); got != modelWritten {
		t.Fatalf("model-written header duplicated: %q", got)
	}
}

func TestProtectedGoalContextInjectedBeforeCurrentUserMessage(t *testing.T) {
	snap := GoalSnapshot{
		Status:         GoalStatusReady,
		GoalPath:       ".note/goal-demo/goal.md",
		CurrentPath:    ".note/goal-demo/current.md",
		GoalContent:    "整体",
		CurrentContent: "本轮",
	}
	ctx := withGoalSnapshot(context.Background(), snap)
	messages := []provider.Message{
		{Role: "system", Content: "stable prefix"},
		{Role: "user", Content: "old question"},
		{Role: "assistant", Content: "old answer"},
		{Role: "user", Content: "new question"},
	}
	got := injectProtectedGoalContext(ctx, messages)
	if len(got) != 5 {
		t.Fatalf("messages = %d, want 5", len(got))
	}
	if got[0].Content != "stable prefix" || got[1].Content != "old question" || got[2].Content != "old answer" {
		t.Fatalf("stable prefix/history reordered: %+v", got)
	}
	if got[3].Role != "system" || !strings.Contains(got[3].Content, goalContextMarker) ||
		!strings.Contains(got[3].Content, "整体") || !strings.Contains(got[3].Content, "本轮") {
		t.Fatalf("goal block not injected before current user: %+v", got[3])
	}
	if got[4].Content != "new question" {
		t.Fatalf("current user message moved: %+v", got)
	}
	if again := injectProtectedGoalContext(ctx, got); len(again) != len(got) {
		t.Fatalf("goal block injected twice")
	}
}

func TestUpdateCurrentGoalBacksUpAndCollidesSafely(t *testing.T) {
	ws := t.TempDir()
	now := time.Date(2026, 12, 24, 1, 2, 3, 0, time.UTC)
	writeGoalFixture(t, ws, "demo", "整体", "第一版")
	backup, err := UpdateCurrentGoal(ws, "demo", "第二版", now)
	if err != nil {
		t.Fatal(err)
	}
	if backup != ".note/goal-demo/current-20261224-010203.md" {
		t.Fatalf("backup = %q", backup)
	}
	assertFileContent(t, filepath.Join(ws, backup), "第一版")
	assertFileContent(t, filepath.Join(ws, ".note", "goal-demo", "current.md"), "第二版")

	backup2, err := UpdateCurrentGoal(ws, "demo", "第三版", now)
	if err != nil {
		t.Fatal(err)
	}
	if backup2 != ".note/goal-demo/current-20261224-010203-2.md" {
		t.Fatalf("colliding backup = %q", backup2)
	}
	assertFileContent(t, filepath.Join(ws, backup2), "第二版")
	assertFileContent(t, filepath.Join(ws, ".note", "goal-demo", "current.md"), "第三版")
}

func TestUpdateOverallGoalRequiresConfirmation(t *testing.T) {
	ws := t.TempDir()
	writeGoalFixture(t, ws, "demo", "原始整体目标", "本轮")
	if _, err := UpdateOverallGoal(ws, "demo", "被篡改的整体目标", false, time.Now()); !errors.Is(err, ErrGoalConfirmationRequired) {
		t.Fatalf("unconfirmed error = %v", err)
	}
	assertFileContent(t, filepath.Join(ws, ".note", "goal-demo", "goal.md"), "原始整体目标")
	backup, err := UpdateOverallGoal(ws, "demo", "用户确认后的目标", true, time.Date(2026, 12, 24, 1, 2, 3, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if backup == "" {
		t.Fatal("confirmed update should keep a backup")
	}
	assertFileContent(t, filepath.Join(ws, backup), "原始整体目标")
	assertFileContent(t, filepath.Join(ws, ".note", "goal-demo", "goal.md"), "用户确认后的目标")
}

func TestConcurrentGoalUpdatesKeepBackupsUnique(t *testing.T) {
	ws := t.TempDir()
	writeGoalFixture(t, ws, "demo", "整体", "初始")
	now := time.Date(2026, 12, 24, 1, 2, 3, 0, time.UTC)
	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := UpdateCurrentGoal(ws, "demo", "并发版本-"+string(rune('A'+i)), now)
			errs <- err
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	dir := filepath.Join(ws, ".note", "goal-demo")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	backups := 0
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "current-20261224-010203") {
			backups++
		}
		if strings.HasSuffix(entry.Name(), ".tmp") {
			t.Fatalf("leftover temp file: %s", entry.Name())
		}
	}
	if backups != workers {
		t.Fatalf("backups = %d, want %d", backups, workers)
	}
	data, err := os.ReadFile(filepath.Join(dir, "current.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(data), "并发版本-") {
		t.Fatalf("final content corrupted: %q", string(data))
	}
}

func TestGoalTargetRejectsTraversal(t *testing.T) {
	if _, err := UpdateCurrentGoal(t.TempDir(), "../escape", "x", time.Now()); !errors.Is(err, ErrGoalInvalidTarget) {
		t.Fatalf("traversal error = %v", err)
	}
}

func assertFileContent(t *testing.T, path, want string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != want {
		t.Fatalf("%s = %q, want %q", path, string(data), want)
	}
}

func TestGoalSetupTurnInjectsSetupInstructions(t *testing.T) {
	snap := GoalSnapshot{Status: GoalStatusMissing, WorkspaceDir: t.TempDir()}
	ctx := withGoalSetupTurn(withGoalSnapshot(context.Background(), snap))
	messages := []provider.Message{
		{Role: "system", Content: "stable"},
		{Role: "assistant", Content: GoalSetupPrompt(snap)},
		{Role: "user", Content: "整体目标：修好登录；简称 login"},
	}
	got := injectProtectedGoalContext(ctx, messages)
	if len(got) != 4 {
		t.Fatalf("messages = %d, want 4", len(got))
	}
	if !strings.Contains(got[2].Content, goalSetupCtxMarker) || !strings.Contains(got[2].Content, "goal_setup") {
		t.Fatalf("setup instruction missing: %+v", got[2])
	}
	if got[3].Content != "整体目标：修好登录；简称 login" {
		t.Fatalf("current user message moved: %+v", got[3])
	}
	// Without the setup-turn marker (a fresh task turn) the missing snapshot
	// must not be injected as a normal answering context.
	if unchanged := injectProtectedGoalContext(withGoalSnapshot(context.Background(), snap), messages); len(unchanged) != len(messages) {
		t.Fatalf("missing snapshot injected without setup turn")
	}
}

func newGoalTestSession(t *testing.T) *session.Session {
	t.Helper()
	mgr, err := session.NewManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return mgr.New()
}

func TestIsGoalSetupConfirmationTurn(t *testing.T) {
	sess := newGoalTestSession(t)
	if err := sess.AddProviderMessageWithError(provider.Message{Role: "assistant", Content: GoalSetupPrompt(GoalSnapshot{})}); err != nil {
		t.Fatal(err)
	}
	if !isGoalSetupConfirmationTurn(sess) {
		t.Fatal("setup prompt should enable confirmation turn")
	}
	if err := sess.AddProviderMessageWithError(provider.Message{Role: "user", Content: "确认整体目标"}); err != nil {
		t.Fatal(err)
	}
	if isGoalSetupConfirmationTurn(sess) {
		t.Fatal("user reply must not be treated as setup prompt")
	}
}

func TestInitializeGoalCreatesAndRefusesOverwrite(t *testing.T) {
	ws := t.TempDir()
	if err := InitializeGoal(ws, "demo", "整体", "本轮"); err != nil {
		t.Fatal(err)
	}
	snap := LoadGoalSnapshot(ws, "demo")
	if snap.Status != GoalStatusReady || snap.GoalContent != "整体" || snap.CurrentContent != "本轮" {
		t.Fatalf("initialized snapshot = %+v", snap)
	}
	if err := InitializeGoal(ws, "demo", "覆盖整体", "覆盖本轮"); err == nil {
		t.Fatal("existing goal files must not be overwritten")
	}
	assertFileContent(t, filepath.Join(ws, ".note", "goal-demo", "goal.md"), "整体")
	ws2 := t.TempDir()
	writeGoalFixture(t, ws2, "damaged", "", "本轮")
	if err := InitializeGoal(ws2, "damaged", "整体", "本轮"); err == nil {
		t.Fatal("damaged directory must not be silently initialized over")
	}
}

func TestGoalLifecycleObserverAndUnsubscribe(t *testing.T) {
	a := &Agent{}
	var events []AgentLifecycleEvent
	unsubscribe := a.AddLifecycleObserver(func(_ context.Context, payload AgentLifecyclePayload) {
		events = append(events, payload.Event)
		if payload.Event == LifecycleEventBeforeTurn && !payload.HasGoal {
			t.Error("goal snapshot missing from lifecycle payload")
		}
	})
	snap := GoalSnapshot{Status: GoalStatusReady, GoalContent: "整体", CurrentContent: "本轮"}
	ctx := withGoalSnapshot(context.Background(), snap)
	a.emitAgentLifecycle(ctx, "sess-1", "cli", LifecycleEventSessionStart)
	a.emitAgentLifecycle(ctx, "sess-1", "cli", LifecycleEventBeforeTurn)
	a.emitAgentLifecycle(ctx, "sess-1", "cli", LifecycleEventBeforeModel)
	a.emitAgentLifecycle(ctx, "sess-1", "cli", LifecycleEventTurnEnd)
	want := []AgentLifecycleEvent{LifecycleEventSessionStart, LifecycleEventBeforeTurn, LifecycleEventBeforeModel, LifecycleEventTurnEnd}
	if len(events) != len(want) {
		t.Fatalf("events = %v, want %v", events, want)
	}
	for i := range want {
		if events[i] != want[i] {
			t.Fatalf("event[%d] = %s, want %s", i, events[i], want[i])
		}
	}
	unsubscribe()
	a.emitAgentLifecycle(ctx, "sess-1", "cli", LifecycleEventTurnEnd)
	if len(events) != len(want) {
		t.Fatalf("observer still firing after unsubscribe: %v", events)
	}
}

func TestGoalLatestUserConfirmsOverall(t *testing.T) {
	sess := newGoalTestSession(t)
	if err := sess.AddProviderMessageWithError(provider.Message{Role: "user", Content: "帮我修一下登录"}); err != nil {
		t.Fatal(err)
	}
	if goalLatestUserConfirmsOverall(sess) {
		t.Fatal("ordinary task text must not confirm overall-goal change")
	}
	if err := sess.AddProviderMessageWithError(provider.Message{Role: "assistant", Content: "好的"}); err != nil {
		t.Fatal(err)
	}
	if goalLatestUserConfirmsOverall(sess) {
		t.Fatal("assistant message must not confirm")
	}
	if err := sess.AddProviderMessageWithError(provider.Message{Role: "user", Content: "我确认修改整体目标：先修登录"}); err != nil {
		t.Fatal(err)
	}
	if !goalLatestUserConfirmsOverall(sess) {
		t.Fatal("explicit user confirmation should be accepted")
	}
}

func TestGoalToolHandlersSetupUpdateAndConfirmation(t *testing.T) {
	ws := t.TempDir()
	mgr, err := session.NewManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a := &Agent{sessions: mgr}
	a.SetGoalProtocol(GoalProtocolConfig{Enabled: true, WorkspaceDir: ws})
	sess := mgr.New()
	sess.SetCwd(ws)
	exec := tool.ExecutionContext{SessionID: sess.ID}
	if _, err := a.handleGoalSetupTool(exec, map[string]any{"target": "demo", "goal": "整体目标", "current": "第一轮"}); err != nil {
		t.Fatalf("setup tool: %v", err)
	}
	assertFileContent(t, filepath.Join(ws, ".note", "goal-demo", "goal.md"), "整体目标")
	assertFileContent(t, filepath.Join(ws, ".note", "goal-demo", "current.md"), "第一轮")

	if _, err := a.handleGoalUpdateCurrentTool(exec, map[string]any{"content": "第二轮"}); err != nil {
		t.Fatalf("update current tool: %v", err)
	}
	assertFileContent(t, filepath.Join(ws, ".note", "goal-demo", "current.md"), "第二轮")

	if err := sess.AddProviderMessageWithError(provider.Message{Role: "user", Content: "帮我继续"}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.handleGoalUpdateOverallTool(exec, map[string]any{"content": "篡改", "confirmed": true}); !errors.Is(err, ErrGoalConfirmationRequired) {
		t.Fatalf("overall without user confirmation err = %v", err)
	}
	assertFileContent(t, filepath.Join(ws, ".note", "goal-demo", "goal.md"), "整体目标")
	if err := sess.AddProviderMessageWithError(provider.Message{Role: "user", Content: "我确认修改整体目标为：新目标"}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.handleGoalUpdateOverallTool(exec, map[string]any{"content": "新目标", "confirmed": true}); err != nil {
		t.Fatalf("overall with confirmation: %v", err)
	}
	assertFileContent(t, filepath.Join(ws, ".note", "goal-demo", "goal.md"), "新目标")
}
