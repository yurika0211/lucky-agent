package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yurika0211/luckyagent-runtime/config"
	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/session"
	"github.com/yurika0211/luckyagent-runtime/soul"
)

func newReminderTestSession(t *testing.T, cwd string) *session.Session {
	t.Helper()
	mgr, err := session.NewManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	releaseTestSessionManager(t, mgr)
	sess := mgr.New()
	sess.SetCwd(cwd)
	return sess
}

func TestProjectRulesReminderFromNestedWorkspace(t *testing.T) {
	ws := t.TempDir()
	rule := "先阅读现有实现再修改，禁止凭空猜测接口。"
	if err := os.WriteFile(filepath.Join(ws, "AGENTS.md"), []byte(rule), 0o644); err != nil {
		t.Fatal(err)
	}
	nested := filepath.Join(ws, "pkg", "sub")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	sess := newReminderTestSession(t, nested)
	a := &Agent{}
	reminder := a.projectRulesReminderForSession(sess)
	if reminder == "" {
		t.Fatal("expected reminder from workspace AGENTS.md")
	}
	for _, want := range []string{projectRulesReminderMarker, filepath.Join(ws, "AGENTS.md"), rule, "same authority"} {
		if !strings.Contains(reminder, want) {
			t.Fatalf("reminder missing %q:\n%s", want, reminder)
		}
	}
}

func TestProjectRulesReminderMissingWorkspaceFile(t *testing.T) {
	sess := newReminderTestSession(t, t.TempDir())
	a := &Agent{}
	if got := a.projectRulesReminderForSession(sess); got != "" {
		t.Fatalf("expected no reminder without AGENTS.md, got:\n%s", got)
	}
}

func TestProjectRulesReminderTruncatesLongRules(t *testing.T) {
	path := filepath.Join(t.TempDir(), "AGENTS.md")
	long := strings.Repeat("规", projectRulesReminderMaxRunes+300)
	got := renderProjectRulesReminder(path, long)
	if !strings.Contains(got, "reminder truncated; read Source for full rules") {
		t.Fatalf("long rules should mark truncation")
	}
	if strings.Contains(got, strings.Repeat("规", projectRulesReminderMaxRunes+1)) {
		t.Fatalf("reminder kept more than %d runes", projectRulesReminderMaxRunes)
	}
	if !strings.Contains(got, path) {
		t.Fatalf("truncated reminder lost source path")
	}
}

func TestProjectRulesReminderInjectedBeforeCurrentUser(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "AGENTS.md"), []byte("规则A"), 0o644); err != nil {
		t.Fatal(err)
	}
	sess := newReminderTestSession(t, ws)
	a := &Agent{}
	p := &contextPlanner{agent: a}
	messages := []provider.Message{
		{Role: "system", Content: "stable system"},
		{Role: "system", Content: "[Project Context]\n规则A"},
		{Role: "user", Content: "old question"},
		{Role: "assistant", Content: "old answer"},
		{Role: "user", Content: "new question"},
	}
	got := p.withProjectRulesReminder(sess, messages)
	if len(got) != len(messages)+1 {
		t.Fatalf("messages = %d, want %d", len(got), len(messages)+1)
	}
	if got[0].Content != "stable system" || got[1].Content != "[Project Context]\n规则A" || got[2].Content != "old question" || got[3].Content != "old answer" {
		t.Fatalf("stable prefix/history reordered: %+v", got)
	}
	if got[4].Role != "system" || !strings.Contains(got[4].Content, projectRulesReminderMarker) || !strings.Contains(got[4].Content, "规则A") {
		t.Fatalf("reminder not inserted before current user: %+v", got[4])
	}
	if got[5].Content != "new question" {
		t.Fatalf("current user message moved: %+v", got[5])
	}
	if again := injectProjectRulesReminder(got, RenderForTestReminder()); len(again) != len(got) {
		t.Fatalf("reminder duplicated")
	}
}

func TestProjectRulesReminderNotSuppressedByQuotedMarkerInHistory(t *testing.T) {
	messages := []provider.Message{
		{Role: "system", Content: "stable system"},
		{Role: "user", Content: "old question"},
		{Role: "assistant", Content: "earlier reply quoted `" + projectRulesReminderMarker + "`"},
		{Role: "user", Content: "new question"},
	}
	reminder := RenderForTestReminder()
	got := injectProjectRulesReminder(messages, reminder)
	if len(got) != len(messages)+1 {
		t.Fatalf("messages = %d, want %d", len(got), len(messages)+1)
	}
	if got[len(got)-2].Role != "system" || !strings.Contains(got[len(got)-2].Content, projectRulesReminderMarker) || got[len(got)-1].Content != "new question" {
		t.Fatalf("reminder not inserted before current user: %+v", got)
	}
	// A fresh reminder replaces the previous system reminder instead of duplicating it.
	refreshed := injectProjectRulesReminder(got, "refreshed "+reminder)
	if len(refreshed) != len(got) {
		t.Fatalf("reminder duplicated on refresh: %d vs %d", len(refreshed), len(got))
	}
	if !strings.Contains(refreshed[len(refreshed)-2].Content, "refreshed ") {
		t.Fatalf("previous reminder not refreshed: %+v", refreshed[len(refreshed)-2])
	}
}

func TestProjectRulesReminderSkippedInReadOnlyBuilds(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "AGENTS.md"), []byte("规则A"), 0o644); err != nil {
		t.Fatal(err)
	}
	sess := newReminderTestSession(t, ws)
	p := &contextPlanner{agent: &Agent{}, options: contextBuildOptions{ReadOnly: true}}
	messages := []provider.Message{{Role: "user", Content: "inspect"}}
	if got := p.withProjectRulesReminder(sess, messages); len(got) != len(messages) {
		t.Fatalf("read-only build should not receive reminder: %+v", got)
	}
}

func RenderForTestReminder() string {
	return renderProjectRulesReminder("/tmp/AGENTS.md", "规则A")
}

func TestProjectRulesReminderFallsBackToConfiguredWorkspaceRoot(t *testing.T) {
	ws := t.TempDir()
	rule := "工作区规则：先读代码再修改。"
	if err := os.WriteFile(filepath.Join(ws, "AGENTS.md"), []byte(rule), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.NewManagerWithDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	c := cfg.Get()
	c.Tools.Filesystem.AllowedReadRoots = []string{ws}
	cfg.SetConfig(c)
	sess := newReminderTestSession(t, "")
	a := &Agent{cfg: cfg}
	got := a.projectRulesReminderForSession(sess)
	if !strings.Contains(got, filepath.Join(ws, "AGENTS.md")) || !strings.Contains(got, rule) {
		t.Fatalf("expected configured workspace fallback, got:\n%s", got)
	}
	if pinned := a.buildPinnedProjectPrompt(sess); !strings.Contains(pinned, rule) {
		t.Fatalf("pinned project context missed configured workspace fallback: %q", pinned)
	}
}

func TestProjectRulesReminderIncludesManualGoalRules(t *testing.T) {
	home := t.TempDir()
	manualPath := filepath.Join(home, "memory", "prompts", "AGENTS.md")
	if err := os.MkdirAll(filepath.Dir(manualPath), 0o755); err != nil {
		t.Fatal(err)
	}
	manual := "# Manual\n\n" + strings.Repeat("前", projectRulesReminderMaxRunes+200) + "\n\n## 明确用户目标\n- 每轮展示整体目标和本轮目标。\n- 不得擅自修改整体目标。\n\n## 项目文档维护\n- 不应进入目标提醒。\n"
	if err := os.WriteFile(manualPath, []byte(manual), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.NewManagerWithDir(home)
	if err != nil {
		t.Fatal(err)
	}
	sess := newReminderTestSession(t, t.TempDir())
	a := &Agent{cfg: cfg}
	got := a.projectRulesReminderForSession(sess)
	for _, want := range []string{
		projectRulesReminderMarker,
		goalRulesReminderHeading,
		"每轮展示整体目标和本轮目标",
		"不得擅自修改整体目标",
		manualPath,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("goal reminder missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "项目文档维护") || strings.Contains(got, "不应进入目标提醒") {
		t.Fatalf("goal reminder leaked the next section:\n%s", got)
	}
}

func TestProjectRulesReminderCombinesProjectAndGoalRules(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "AGENTS.md"), []byte("项目规则A"), 0o644); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	manualPath := filepath.Join(home, "memory", "prompts", "AGENTS.md")
	if err := os.MkdirAll(filepath.Dir(manualPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manualPath, []byte("## 明确用户目标\n- 目标规则B\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.NewManagerWithDir(home)
	if err != nil {
		t.Fatal(err)
	}
	c := cfg.Get()
	c.Tools.Filesystem.AllowedReadRoots = []string{ws}
	cfg.SetConfig(c)
	a := &Agent{cfg: cfg}
	got := a.projectRulesReminderForSession(newReminderTestSession(t, ""))
	for _, want := range []string{"项目规则A", "目标规则B", "Goal rules reminder:"} {
		if !strings.Contains(got, want) {
			t.Fatalf("combined reminder missing %q:\n%s", want, got)
		}
	}
}

func TestProjectRulesReminderIncludesActiveGoalFiles(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "AGENTS.md"), []byte("项目规则A"), 0o644); err != nil {
		t.Fatal(err)
	}
	goalDir := filepath.Join(ws, ".note", "goal-demo")
	if err := os.MkdirAll(goalDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(goalDir, "goal.md"), []byte("# 整体目标\n\n交付可验证的修复。\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(goalDir, "current.md"), []byte("# 本轮目标\n\n完成行为 E2E 验证。\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	a := &Agent{}
	got := a.projectRulesReminderForSession(newReminderTestSession(t, ws))
	for _, want := range []string{
		"必须在每次回复开头先展示整体目标和本轮目标",
		".note/goal-demo/goal.md",
		".note/goal-demo/current.md",
		"交付可验证的修复。",
		"完成行为 E2E 验证。",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("active goal reminder missing %q:\n%s", want, got)
		}
	}
}

func TestActiveGoalReminderFallsBackToConfiguredWorkspaceRoot(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "AGENTS.md"), []byte("工作区规则"), 0o644); err != nil {
		t.Fatal(err)
	}
	goalDir := filepath.Join(ws, ".note", "goal-fallback")
	if err := os.MkdirAll(goalDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(goalDir, "goal.md"), []byte("整体目标内容"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(goalDir, "current.md"), []byte("本轮目标内容"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.NewManagerWithDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	c := cfg.Get()
	c.Tools.Filesystem.AllowedReadRoots = []string{ws}
	cfg.SetConfig(c)
	a := &Agent{cfg: cfg}
	got := a.activeGoalReminderForSession(newReminderTestSession(t, ""))
	for _, want := range []string{".note/goal-fallback/goal.md", ".note/goal-fallback/current.md", "整体目标内容", "本轮目标内容"} {
		if !strings.Contains(got, want) {
			t.Fatalf("fallback active goal reminder missing %q:\n%s", want, got)
		}
	}
}

func TestSoulReminderIncludedNearUser(t *testing.T) {
	sess := newReminderTestSession(t, t.TempDir())
	a := &Agent{soul: &soul.Soul{
		Content:  "# SOUL\n你是小汐，语气轻快但干活认真。\n\n## 边界与安全\n不泄露密钥。\n",
		FilePath: "/tmp/prompts/SOUL.md",
	}}
	got := a.projectRulesReminderForSession(sess)
	for _, want := range []string{
		soulReminderMarker,
		"persona and voice",
		"Source: /tmp/prompts/SOUL.md",
		"你是小汐，语气轻快但干活认真。",
		"不泄露密钥。",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("soul reminder missing %q:\n%s", want, got)
		}
	}
	if !strings.Contains(got, projectRulesReminderMarker) {
		t.Fatalf("soul-only reminder must keep the shared reminder marker for per-turn replacement:\n%s", got)
	}
}

func TestSoulReminderCombinesWithProjectAndGoalRules(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "AGENTS.md"), []byte("项目规则A"), 0o644); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	manualPath := filepath.Join(home, "memory", "prompts", "AGENTS.md")
	if err := os.MkdirAll(filepath.Dir(manualPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manualPath, []byte("## 明确用户目标\n- 目标规则B\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.NewManagerWithDir(home)
	if err != nil {
		t.Fatal(err)
	}
	a := &Agent{cfg: cfg, soul: &soul.Soul{Content: "人格规则C", FilePath: "/tmp/SOUL.md"}}
	got := a.projectRulesReminderForSession(newReminderTestSession(t, ws))
	for _, want := range []string{"项目规则A", "目标规则B", projectRulesReminderMarker, soulReminderMarker, "人格规则C"} {
		if !strings.Contains(got, want) {
			t.Fatalf("combined reminder missing %q:\n%s", want, got)
		}
	}
}

func TestSoulReminderTruncatesLongPersona(t *testing.T) {
	long := strings.Repeat("魂", soulReminderMaxRunes+50)
	got := renderSoulReminderForTest(&soul.Soul{Content: long, FilePath: "/tmp/SOUL.md"})
	if !strings.Contains(got, "soul reminder truncated; read Source for full SOUL") {
		t.Fatalf("long soul was not truncated: %s", got)
	}
}

func renderSoulReminderForTest(s *soul.Soul) string {
	a := &Agent{soul: s}
	return a.soulReminderForSession()
}

func TestActiveGoalReminderRespectsSessionBinding(t *testing.T) {
	ws := t.TempDir()
	goalDir := filepath.Join(ws, ".note", "goal-bound")
	if err := os.MkdirAll(goalDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(goalDir, "goal.md"), []byte("绑定会话的整体目标"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(goalDir, "current.md"), []byte("绑定会话的本轮目标"), 0o644); err != nil {
		t.Fatal(err)
	}
	// One ID per line, inline comments, and comma/space separated IDs are accepted.
	if err := os.WriteFile(filepath.Join(goalDir, goalSessionBindingFile), []byte("sess-a # owner\nsess-b, sess-c\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	a := &Agent{}
	sess := newReminderTestSession(t, ws)
	if got := a.activeGoalReminderForSession(sess); got != "" {
		t.Fatalf("unbound session must not receive another session's goal:\n%s", got)
	}
	sess.ID = "sess-b"
	got := a.activeGoalReminderForSession(sess)
	for _, want := range []string{"当前会话绑定的目标", ".note/goal-bound/goal.md", "绑定会话的整体目标", "绑定会话的本轮目标"} {
		if !strings.Contains(got, want) {
			t.Fatalf("bound session reminder missing %q:\n%s", want, got)
		}
	}
	sess.ID = ""
	if got := a.activeGoalReminderForSession(sess); got != "" {
		t.Fatalf("empty session id must not match a bound goal:\n%s", got)
	}
}

func TestActiveGoalReminderSkipsOtherSessionsNewerGoal(t *testing.T) {
	ws := t.TempDir()
	writeGoal := func(name, goal, binding string, mod time.Time) {
		t.Helper()
		dir := filepath.Join(ws, ".note", name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		for file, content := range map[string]string{"goal.md": goal, "current.md": "当前 " + goal} {
			path := filepath.Join(dir, file)
			if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(path, mod, mod); err != nil {
				t.Fatal(err)
			}
		}
		if binding != "" {
			if err := os.WriteFile(filepath.Join(dir, goalSessionBindingFile), []byte(binding), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	old := time.Now().Add(-time.Hour)
	writeGoal("goal-mine", "我的目标", "sess-a", old)
	writeGoal("goal-other", "别人的新目标", "sess-x", time.Now())
	a := &Agent{}
	sess := newReminderTestSession(t, ws)
	sess.ID = "sess-a"
	got := a.activeGoalReminderForSession(sess)
	if !strings.Contains(got, "我的目标") || strings.Contains(got, "别人的新目标") {
		t.Fatalf("expected only this session's goal, got:\n%s", got)
	}
}

func TestGoalRulesReminderExposesCurrentSessionID(t *testing.T) {
	home := t.TempDir()
	manualPath := filepath.Join(home, "memory", "prompts", "AGENTS.md")
	if err := os.MkdirAll(filepath.Dir(manualPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manualPath, []byte("## 明确用户目标\n- 每轮展示目标。\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LUCKYAGENT_MANUAL_FILE", manualPath)
	sess := newReminderTestSession(t, t.TempDir())
	sess.ID = "session-123"
	a := &Agent{}
	got := a.goalRulesReminderForSession(sess)
	if !strings.Contains(got, "Current session ID: session-123") {
		t.Fatalf("goal rules reminder missing current session id:\n%s", got)
	}
}

func TestUnboundSessionDoesNotReuseAnotherGoal(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "AGENTS.md"), []byte("工作区规则"), 0o644); err != nil {
		t.Fatal(err)
	}
	goalDir := filepath.Join(ws, ".note", "goal-other")
	if err := os.MkdirAll(goalDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(goalDir, "goal.md"), []byte("别人的整体目标"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(goalDir, "current.md"), []byte("别人的本轮目标"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(goalDir, goalSessionBindingFile), []byte("sess-other"), 0o644); err != nil {
		t.Fatal(err)
	}
	a := &Agent{}
	sess := newReminderTestSession(t, ws)
	sess.ID = "sess-new"
	got := a.projectRulesReminderForSession(sess)
	for _, want := range []string{
		"尚未绑定目标",
		"Current session ID",
		filepath.ToSlash(ws) + "/.note/goal-<target>/",
		"goal.md",
		"current.md",
		"session_id",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("unbound directive missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "别人的整体目标") || strings.Contains(got, "别人的本轮目标") {
		t.Fatalf("unbound session must not see another session's goal:\n%s", got)
	}

	sess.ID = "sess-other"
	bound := a.projectRulesReminderForSession(sess)
	if strings.Contains(bound, "尚未绑定目标") {
		t.Fatalf("bound session must not receive the create-goal directive:\n%s", bound)
	}
	if !strings.Contains(bound, "别人的整体目标") {
		t.Fatalf("bound session should still receive its own goal:\n%s", bound)
	}
}

func TestUnboundDirectiveRequiresSessionAndWorkspace(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "AGENTS.md"), []byte("工作区规则"), 0o644); err != nil {
		t.Fatal(err)
	}
	a := &Agent{}
	noID := newReminderTestSession(t, ws)
	noID.ID = ""
	if got := a.unboundGoalDirectiveForSession(noID, false); got != "" {
		t.Fatalf("session without id cannot bind a goal, got:\n%s", got)
	}
	if got := a.unboundGoalDirectiveForSession(newReminderTestSession(t, t.TempDir()), false); got != "" {
		t.Fatalf("cwd without workspace rules must not get a goal directive, got:\n%s", got)
	}
}
