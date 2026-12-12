package agent

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/yurika0211/luckyagent-runtime/config"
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
