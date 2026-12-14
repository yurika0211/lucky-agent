package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yurika0211/luckyagent-runtime/session"
	"github.com/yurika0211/luckyagent-runtime/tool"
)

func TestInstalledSkillMutationRequiresExactApproval(t *testing.T) {
	root := t.TempDir()
	a := &Agent{skills: []*tool.SkillInfo{{Name: "review", Dir: root}}}
	key, reason := a.installedSkillMutation("file_patch", map[string]any{
		"path":    filepath.Join(root, "SKILL.md"),
		"match":   "old",
		"replace": "new",
	}, nil)
	if key == "" || reason == "" {
		t.Fatalf("missing mutation approval data: key=%q reason=%q", key, reason)
	}
	if !strings.Contains(reason, "review") || !strings.Contains(reason, "SKILL.md") {
		t.Fatalf("reason lacks reviewable target: %q", reason)
	}
	if a.skillMutationApprovalSeen(key) {
		t.Fatal("unapproved mutation was marked approved")
	}
	a.rememberSkillMutationApproval(key)
	if !a.skillMutationApprovalSeen(key) {
		t.Fatal("exact mutation approval was not remembered")
	}

	otherKey, _ := a.installedSkillMutation("file_patch", map[string]any{
		"path": filepath.Join(root, "other.md"), "match": "old", "replace": "new",
	}, nil)
	if otherKey == key {
		t.Fatal("different file mutation reused the same approval key")
	}
}

func TestUnapprovedSkillMutationLeavesFileUnchanged(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "SKILL.md")
	original := []byte("name: review\n")
	if err := os.WriteFile(path, original, 0o644); err != nil {
		t.Fatal(err)
	}
	a := &Agent{skills: []*tool.SkillInfo{{Name: "review", Dir: root}}, hitl: newHITLGate()}
	done := make(chan error, 1)
	go func() {
		_, err := a.executeToolWithSessionDetailedContext(context.Background(), "file_patch", mustJSON(map[string]any{
			"path": path, "match": "name: review", "replace": "name: changed",
			"fault": "line 1 parse error", "cause": "title drifted",
		}), true, nil)
		done <- err
	}()
	deadline := time.Now().Add(2 * time.Second)
	var pending []tool.PendingApproval
	for time.Now().Before(deadline) {
		pending = a.hitl.list()
		if len(pending) > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(pending) != 1 || !strings.Contains(pending[0].Reason, "line 1 parse error") || !strings.Contains(pending[0].Reason, "最小差异") {
		t.Fatalf("review prompt=%#v", pending)
	}
	if strings.Contains(pending[0].Reason, "sk-live-secret") {
		t.Fatalf("secret leaked: %s", pending[0].Reason)
	}
	if _, err := a.hitl.Resolve(pending[0].ID, "deny", ""); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err == nil {
		t.Fatal("denied mutation returned success")
	}
	body, err := os.ReadFile(path)
	if err != nil || string(body) != string(original) {
		t.Fatalf("file changed: %q err=%v", body, err)
	}
}

func TestExternalFailureDoesNotEditInstalledSkill(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "SKILL.md")
	original := []byte("name: review\n")
	if err := os.WriteFile(path, original, 0o644); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "remote-error.txt")
	a := &Agent{skills: []*tool.SkillInfo{{Name: "review", Dir: root}}}
	if key, reason := a.installedSkillMutation("file_write", map[string]any{
		"path": outside, "content": "changed", "error": "network timeout sk-live-secret",
	}, nil); key != "" || reason != "" {
		t.Fatalf("external failure was treated as a skill edit: %s %s", key, reason)
	}
	body, err := os.ReadFile(path)
	if err != nil || string(body) != string(original) {
		t.Fatalf("skill file changed: %q err=%v", body, err)
	}
}

func TestInstalledSkillMutationIgnoresReadsAndExternalPaths(t *testing.T) {
	root := t.TempDir()
	a := &Agent{skills: []*tool.SkillInfo{{Name: "review", Dir: root}}}
	if key, _ := a.installedSkillMutation("file_read", map[string]any{"path": filepath.Join(root, "SKILL.md")}, nil); key != "" {
		t.Fatal("file reads must not require skill mutation approval")
	}
	if key, _ := a.installedSkillMutation("file_write", map[string]any{"path": filepath.Join(t.TempDir(), "outside.md"), "content": "x"}, nil); key != "" {
		t.Fatal("external paths must not be treated as installed skill edits")
	}
}

// Regression for #602: the installed-skill gate must resolve a target the way
// the file tools will (expand ~, join a relative path onto the session cwd the
// registry injects as _cwd), otherwise those path forms skip the approval.
func TestInstalledSkillMutationResolvesPathsLikeFileTools(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	skills := filepath.Join(home, ".luckyagent", "skills")
	dir := filepath.Join(skills, "review")
	workspace := filepath.Join(home, "workspace")
	for _, d := range []string{filepath.Join(dir, "scripts"), workspace} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	a := &Agent{skills: []*tool.SkillInfo{{Name: "review", Dir: dir}}}
	gate := func(name string, args map[string]any, cwd string) string {
		var sc *tool.ShellContext
		if cwd != "" {
			sc = &tool.ShellContext{Cwd: cwd}
		}
		key, _ := a.installedSkillMutation(name, args, sc)
		return key
	}
	type gateCase struct {
		name string
		tool string
		args map[string]any
		cwd  string
	}
	for _, tc := range []gateCase{
		{"absolute", "file_write", map[string]any{"path": filepath.Join(dir, "SKILL.md")}, ""},
		{"tilde", "file_write", map[string]any{"path": "~/.luckyagent/skills/review/SKILL.md"}, ""},
		{"tilde move destination", "file_move", map[string]any{"src": filepath.Join(workspace, "a.md"), "dst": "~/.luckyagent/skills/review/SKILL.md"}, ""},
		{"session relative", "file_patch", map[string]any{"path": "review/SKILL.md"}, skills},
		{"session cwd with tilde", "file_write", map[string]any{"path": "review/SKILL.md"}, "~/.luckyagent/skills"},
		{"dot dot from session cwd", "file_delete", map[string]any{"path": "../.luckyagent/skills/review/SKILL.md"}, workspace},
		{"dot dot after tilde", "file_mkdir", map[string]any{"path": "~/workspace/../.luckyagent/skills/review/new"}, ""},
	} {
		if key := gate(tc.tool, tc.args, tc.cwd); key == "" {
			t.Errorf("%s: %s %v (cwd=%q) lands in the installed skill but skipped approval", tc.name, tc.tool, tc.args, tc.cwd)
		}
	}
	for _, tc := range []gateCase{
		{"tilde outside skills", "file_write", map[string]any{"path": "~/notes/SKILL.md"}, ""},
		{"session relative outside skills", "file_write", map[string]any{"path": "review/SKILL.md"}, workspace},
		{"dot dot escapes the skill", "file_write", map[string]any{"path": "../../outside.md"}, dir},
	} {
		if key := gate(tc.tool, tc.args, tc.cwd); key != "" {
			t.Errorf("%s: %s %v (cwd=%q) is outside installed skills but required approval", tc.name, tc.tool, tc.args, tc.cwd)
		}
	}

	// The same relative arguments name a different file under another cwd, so
	// one approval must not cover both.
	top := gate("file_write", map[string]any{"path": "SKILL.md"}, dir)
	nested := gate("file_write", map[string]any{"path": "SKILL.md"}, filepath.Join(dir, "scripts"))
	if top == "" || nested == "" || top == nested {
		t.Errorf("relative target approval keys: top=%q nested=%q", top, nested)
	}

	alias := filepath.Join(home, "alias")
	if err := os.Symlink(skills, alias); err != nil {
		t.Logf("symlink unavailable, skipping alias case: %v", err)
	} else if key := gate("file_write", map[string]any{"path": "~/alias/review/SKILL.md"}, ""); key == "" {
		t.Error("write through a symlinked alias of the skills dir skipped approval")
	}
}

// Regression for #602 at the execution entry point: AutoApprove still has to
// stop at the installed-skill approval when the target is spelled with ~, as a
// session-relative path, or with .. segments.
func TestInstalledSkillMutationGateUsesSessionCwd(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	skills := filepath.Join(home, ".luckyagent", "skills")
	dir := filepath.Join(skills, "review")
	workspace := filepath.Join(home, "workspace")
	for _, d := range []string{dir, workspace} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(dir, "SKILL.md")
	original := []byte("name: review\n")
	registry := tool.NewRegistry()
	registry.Register(tool.FileWriteTool())
	a := &Agent{
		tools:   registry,
		gateway: tool.NewGateway(registry),
		skills:  []*tool.SkillInfo{{Name: "review", Dir: dir}},
		hitl:    newHITLGate(),
	}
	for _, tc := range []struct{ name, cwd, path string }{
		{"tilde", workspace, "~/.luckyagent/skills/review/SKILL.md"},
		{"session relative", skills, "review/SKILL.md"},
		{"dot dot", workspace, "../.luckyagent/skills/review/SKILL.md"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(path, original, 0o644); err != nil {
				t.Fatal(err)
			}
			sess := session.NewSession("skill-guard", t.TempDir())
			sess.SetCwd(tc.cwd)
			done := make(chan error, 1)
			go func() {
				_, err := a.executeToolWithSessionDetailedContext(context.Background(), "file_write", mustJSON(map[string]any{
					"path": tc.path, "content": "name: changed\n",
				}), true, sess)
				done <- err
			}()
			var pending []tool.PendingApproval
			deadline := time.Now().Add(2 * time.Second)
			for len(pending) == 0 && time.Now().Before(deadline) {
				select {
				case err := <-done:
					body, _ := os.ReadFile(path)
					t.Fatalf("file_write %q (cwd=%q) ran without installed-skill approval: err=%v body=%q", tc.path, tc.cwd, err, body)
				default:
				}
				pending = a.hitl.list()
				time.Sleep(10 * time.Millisecond)
			}
			if len(pending) != 1 || !strings.Contains(pending[0].Reason, "review") {
				t.Fatalf("installed-skill approval prompt=%#v", pending)
			}
			if _, err := a.hitl.Resolve(pending[0].ID, "deny", ""); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err == nil {
				t.Fatal("denied mutation returned success")
			}
			if body, err := os.ReadFile(path); err != nil || string(body) != string(original) {
				t.Fatalf("installed skill changed: %q err=%v", body, err)
			}
		})
	}
}
