package agent

import (
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yurika0211/luckyagent-runtime/config"
	"github.com/yurika0211/luckyagent-runtime/tool"
)

func TestSkillDirSnapshotSeesSettledFile(t *testing.T) {
	dir := t.TempDir()
	before := skillDirSnapshot(dir)
	if !before.exists {
		t.Fatal("missing dir")
	}
	path := filepath.Join(dir, "demo", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("name: demo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	after := skillDirSnapshot(dir)
	if after == before || after.digest == "" {
		t.Fatalf("snapshot did not change: %#v", after)
	}
}

func TestSkillWatchKeepsPreviousGenerationWhenReloadFails(t *testing.T) {
	home := t.TempDir()
	cfg, err := config.NewManagerWithDir(home)
	if err != nil {
		t.Fatal(err)
	}
	skills := filepath.Join(home, "skills")
	if err := os.MkdirAll(filepath.Join(skills, "keep"), 0o755); err != nil {
		t.Fatal(err)
	}
	body := []byte("# keep\n\nKeep.\n\n## Tools\n\n- `echo`: Echo\n")
	if err := os.WriteFile(filepath.Join(skills, "keep", "SKILL.md"), body, 0o644); err != nil {
		t.Fatal(err)
	}
	a, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	authorizeTestAgentSandbox(t, a)
	defer a.Close()
	if _, err := a.LoadSkills(skills); err != nil {
		t.Fatal(err)
	}
	if len(a.Skills()) != 1 {
		t.Fatalf("skills=%d", len(a.Skills()))
	}
	stop := a.StartSkillWatch(30 * time.Millisecond)
	defer stop()
	time.Sleep(50 * time.Millisecond)
	if err := os.WriteFile(filepath.Join(skills, "keep", "SKILL.md"), []byte("not a skill"), 0o644); err != nil {
		t.Fatal(err)
	}
	time.Sleep(120 * time.Millisecond)
	if got := len(a.Skills()); got != 1 || a.Skills()[0].Name != "keep" {
		t.Fatalf("generation replaced: %#v", a.Skills())
	}
}

func TestSkillWatchReloadsOnceAfterSettledSaves(t *testing.T) {
	dir := t.TempDir()
	writeTestSkill(t, dir, "keep")
	var reloads atomic.Int32
	a := &Agent{
		tools: tool.NewRegistry(),
		cfg:   skillWatchConfig(t, dir),
	}
	if _, err := a.LoadSkills(dir); err != nil {
		t.Fatal(err)
	}
	a.reloadSkillsForWatch = func() (int, error) {
		reloads.Add(1)
		return 1, nil
	}
	stop := a.StartSkillWatch(40 * time.Millisecond)
	defer stop()
	time.Sleep(60 * time.Millisecond)
	path := filepath.Join(dir, "keep", "SKILL.md")
	for i := 0; i < 3; i++ {
		if err := os.WriteFile(path, []byte("# keep\n\nwave\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		time.Sleep(15 * time.Millisecond)
	}
	time.Sleep(200 * time.Millisecond)
	if got := reloads.Load(); got != 1 {
		t.Fatalf("reloads=%d, want 1", got)
	}
}

func TestSkillWatchClearsRenamedTool(t *testing.T) {
	dir := t.TempDir()
	writeTestSkill(t, dir, "alpha")
	a := &Agent{tools: tool.NewRegistry(), cfg: skillWatchConfig(t, dir)}
	if _, err := a.LoadSkills(dir); err != nil {
		t.Fatal(err)
	}
	if _, ok := a.Tools().Get("skill_alpha_do"); !ok {
		t.Fatal("skill_alpha_do missing")
	}
	stop := a.StartSkillWatch(30 * time.Millisecond)
	defer stop()
	time.Sleep(50 * time.Millisecond)
	if err := os.RemoveAll(filepath.Join(dir, "alpha")); err != nil {
		t.Fatal(err)
	}
	writeTestSkill(t, dir, "beta")
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		_, old := a.Tools().Get("skill_alpha_do")
		_, next := a.Tools().Get("skill_beta_do")
		if !old && next {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	_, old := a.Tools().Get("skill_alpha_do")
	_, next := a.Tools().Get("skill_beta_do")
	t.Fatalf("rename not applied: old=%v next=%v", old, next)
}

func TestInFlightSkillCallKeepsHandlerCapturedBeforeReload(t *testing.T) {
	dirA := filepath.Join(t.TempDir(), "a")
	dirB := filepath.Join(t.TempDir(), "b")
	writeTestSkill(t, dirA, "alpha")
	writeTestSkill(t, dirB, "beta")
	a := &Agent{tools: tool.NewRegistry()}
	if _, err := a.LoadSkills(dirA); err != nil {
		t.Fatal(err)
	}
	handler, ok := a.Tools().Get("skill_alpha_do")
	if !ok || handler.Handler == nil {
		t.Fatal("handler missing")
	}
	started := make(chan struct{})
	release := make(chan struct{})
	done := make(chan struct{})
	go func() {
		close(started)
		<-release
		_, _ = handler.Handler(nil)
		close(done)
	}()
	<-started
	if _, err := a.LoadSkills(dirB); err != nil {
		t.Fatal(err)
	}
	if _, ok := a.Tools().Get("skill_alpha_do"); ok {
		t.Fatal("old tool still registered")
	}
	close(release)
	<-done
}

func skillWatchConfig(t *testing.T, dir string) *config.Manager {
	t.Helper()
	cfg, err := config.NewManagerWithDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	next := *cfg.Get()
	next.Skills.Dir = dir
	if err := cfg.Replace(&next); err != nil {
		t.Fatal(err)
	}
	return cfg
}
