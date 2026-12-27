package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yurika0211/luckyagent-runtime/config"
	"github.com/yurika0211/luckyagent-runtime/provider"
)

func TestActiveGoalReminderPrefersSessionBindingOverNewerLegacy(t *testing.T) {
	for _, location := range []string{"cwd", "allowed-root"} {
		t.Run(location, func(t *testing.T) {
			cwd := t.TempDir()
			boundRoot := cwd
			if location == "allowed-root" {
				boundRoot = t.TempDir()
			}
			cfg, err := config.NewManagerWithDir(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			c := cfg.Get()
			c.Tools.Filesystem.AllowedReadRoots = []string{boundRoot}
			cfg.SetConfig(c)
			a := &Agent{cfg: cfg}
			sess := newReminderTestSession(t, cwd)
			sess.ID = "sess-a"

			writeGoal := func(root, name, file, ids string, timestamp int64) {
				t.Helper()
				dir := filepath.Join(root, ".note", "goal-"+name)
				if err := os.MkdirAll(dir, 0o755); err != nil {
					t.Fatal(err)
				}
				path := filepath.Join(dir, file)
				if err := os.WriteFile(path, []byte("content-"+name), 0o644); err != nil {
					t.Fatal(err)
				}
				mod := time.Unix(timestamp, 0)
				if err := os.Chtimes(path, mod, mod); err != nil {
					t.Fatal(err)
				}
				if ids != "" {
					if err := os.WriteFile(filepath.Join(dir, goalSessionBindingFile), []byte(ids), 0o644); err != nil {
						t.Fatal(err)
					}
				}
			}
			writeGoal(boundRoot, "mine", "current.md", "sess-b, sess-a", 2000)
			writeGoal(boundRoot, "local-old", "goal.md", "sess-a", 1000)
			writeGoal(cwd, "legacy", "goal.md", "", 3000)
			writeGoal(cwd, "other", "goal.md", "sess-x", 4000)
			writeGoal(cwd, "z-old", "goal.md", "", 2500)

			got := a.activeGoalReminderForSession(sess)
			if !strings.HasPrefix(got, "当前会话绑定的目标") || !strings.Contains(got, ".note/goal-mine/current.md") ||
				!strings.Contains(got, "content-mine") || strings.Count(got, "content-") != 1 {
				t.Errorf("expected only the newest bound goal, got:\n%s", got)
			}
			manual := filepath.Join(cwd, "manual.md")
			if err := os.WriteFile(manual, []byte("## 明确用户目标\n- 展示目标。\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			t.Setenv("LUCKYAGENT_MANUAL_FILE", manual)
			planner := &contextPlanner{agent: a}
			messages := planner.withProjectRulesReminder(sess, []provider.Message{{Role: "user", Content: "continue"}})
			if len(messages) != 2 || messages[0].Role != "system" || strings.Count(messages[0].Content, "content-mine") != 1 ||
				strings.Count(messages[0].Content, "content-") != 1 || messages[1].Role != "user" {
				t.Error("expected one bound goal in the reminder immediately before the user turn")
			}

			sess.ID = "unlisted"
			got = a.activeGoalReminderForSession(sess)
			if !strings.HasPrefix(got, "当前目标") || !strings.Contains(got, "content-legacy") || strings.Count(got, "content-") != 1 {
				t.Errorf("expected only the legacy fallback, got:\n%s", got)
			}
		})
	}
}
