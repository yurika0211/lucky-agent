package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/sandbox"
	toolkit "github.com/yurika0211/luckyagent-tools"
)

func setupWorkspaceLockGuardTestEnv(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	locksPath := filepath.Join(home, ".luckyagent", "workspace_locks.json")
	toolkit.SetWorkspaceLocksPathForTest(locksPath)
	t.Cleanup(func() { toolkit.SetWorkspaceLocksPathForTest("") })

	workspace := filepath.Join(home, ".luckyagent", "workspace")
	if err := os.MkdirAll(workspace, 0o700); err != nil {
		t.Fatalf("mkdir workspace: %v", err)
	}
	return workspace
}

func TestWorkspaceLockGuardBlocksMutatingFileOps(t *testing.T) {
	workspace := setupWorkspaceLockGuardTestEnv(t)

	lockedDir := filepath.Join(workspace, "protected")
	if err := os.MkdirAll(lockedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	lockedFile := filepath.Join(lockedDir, "spec.md")
	if err := os.WriteFile(lockedFile, []byte("frozen\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	unlockedFile := filepath.Join(workspace, "scratch.md")
	if err := os.WriteFile(unlockedFile, []byte("editable\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := toolkit.AddWorkspaceLock("protected", "release freeze", "reviewer"); err != nil {
		t.Fatalf("AddWorkspaceLock: %v", err)
	}

	// Even in ModeDev, locked workspace paths must still block mutations at the guard layer.
	guard := newTurnToolGuard("update the workspace files", nil, nil, sandbox.ModeDev)

	blockedCalls := []struct {
		name string
		args string
	}{
		{name: "file_write", args: `{"path":"protected/spec.md","content":"overwrite"}`},
		{name: "file_patch", args: `{"path":"protected/spec.md","match":"frozen","replace":"changed"}`},
		{name: "file_delete", args: `{"path":"protected/spec.md"}`},
		{name: "file_mkdir", args: `{"path":"protected/nested"}`},
		{name: "file_move", args: `{"src":"protected/spec.md","dst":"moved.md"}`},
		{name: "file_move", args: `{"src":"scratch.md","dst":"protected/moved.md"}`},
	}

	for _, tc := range blockedCalls {
		msg, blocked := guard.blockMessage(provider.ToolCall{Name: tc.name, Arguments: tc.args})
		if !blocked || !strings.Contains(msg, "locked") || !strings.Contains(msg, "release freeze") {
			t.Fatalf("expected %s(%s) to be blocked with lock reason, got blocked=%t msg=%q", tc.name, tc.args, blocked, msg)
		}
	}

	if msg, blocked := guard.blockMessage(provider.ToolCall{
		Name:      "file_read",
		Arguments: `{"path":"protected/spec.md"}`,
	}); blocked {
		t.Fatalf("expected file_read on locked path to succeed, got blocked=%t msg=%q", blocked, msg)
	}

	if msg, blocked := guard.blockMessage(provider.ToolCall{
		Name:      "file_write",
		Arguments: `{"path":"scratch.md","content":"ok"}`,
	}); blocked {
		t.Fatalf("expected file_write on unlocked sibling to succeed, got blocked=%t msg=%q", blocked, msg)
	}

	if err := toolkit.RemoveWorkspaceLock("protected"); err != nil {
		t.Fatalf("RemoveWorkspaceLock: %v", err)
	}
	if msg, blocked := guard.blockMessage(provider.ToolCall{
		Name:      "file_write",
		Arguments: `{"path":"protected/spec.md","content":"unlocked"}`,
	}); blocked {
		t.Fatalf("expected unlocked path to allow file_write, got blocked=%t msg=%q", blocked, msg)
	}
}
