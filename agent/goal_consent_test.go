package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestUnboundGoalRequiresConsentAndUsableSessionID(t *testing.T) {
	t.Setenv("LUCKYAGENT_MANUAL_FILE", "")
	t.Setenv("LUCKYHARNESS_MANUAL_FILE", "")
	workspace := t.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, "AGENTS.md"), []byte("Synthetic project rules"), 0600); err != nil {
		t.Fatal(err)
	}
	sess := newReminderTestSession(t, workspace)
	sess.ID = "session-synthetic"
	a := &Agent{}
	for _, withManual := range []bool{false, true} {
		if withManual {
			manual := filepath.Join(workspace, "manual.md")
			if err := os.WriteFile(manual, []byte("## 明确用户目标\n先核对本轮目标。"), 0600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("LUCKYAGENT_MANUAL_FILE", manual)
		}
		got := a.projectRulesReminderForSession(sess)
		wantIDs := 0
		if withManual {
			wantIDs = 1
		}
		if strings.Count(got, "Current session ID: "+sess.ID) != wantIDs {
			t.Errorf("manual=%v: expected %d session IDs", withManual, wantIDs)
		}
		if withManual {
			if !strings.Contains(got, "未经用户明确确认") || !strings.Contains(got, "不得创建、修改或绑定") || !strings.Contains(got, "确认后可在") {
				t.Error("must require permission before goal setup with a valid ID")
			}
		} else if !strings.Contains(got, "未提供 Current session ID") || !strings.Contains(got, "不得创建或修改") || strings.Contains(got, "把上方 Current session ID 写入") {
			t.Error("workspace without a manual must not request use of a missing ID")
		}
		if _, err := os.Stat(filepath.Join(workspace, ".note")); !os.IsNotExist(err) {
			t.Fatal("building the reminder must not create goal files")
		}
	}
}
