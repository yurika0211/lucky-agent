package agent

import (
	"fmt"
	"os"
	"strings"

	"github.com/yurika0211/luckyagent-runtime/sandbox"
	"github.com/yurika0211/luckyagent-runtime/session"
	"github.com/yurika0211/luckyagent-runtime/tool"
)

// SandboxMode returns the persisted global execution mode, or ModeUnknown when
// runtime/security_mode.json is missing, unreadable, or invalid. There is no
// default mode: turns are refused until /set grants one. dev runs terminal
// commands as host sh -c; workspace-write and iso wrap terminal in an OS
// boundary. A command-text deny list is not that boundary.
func (a *Agent) SandboxMode() sandbox.Mode {
	mode, err := a.SandboxModeOrError()
	if err != nil {
		return sandbox.ModeUnknown
	}
	return mode
}

// SandboxModeOrError reports the authorised mode. A missing, unreadable, or
// invalid mode file is not dev.
func (a *Agent) SandboxModeOrError() (sandbox.Mode, error) {
	if a == nil || a.sandbox == nil {
		return sandbox.ModeUnknown, fmt.Errorf("%w: sandbox manager is unavailable", sandbox.ErrModeNotAuthorized)
	}
	return a.sandbox.CurrentMode()
}

func snapshotMode(snapshot *sandbox.Snapshot) sandbox.Mode {
	if snapshot == nil || !snapshot.Mode.Valid() {
		return sandbox.ModeUnknown
	}
	return snapshot.Mode
}

// SetSandboxMode changes the global mode for new turns and new background
// tasks. Existing tasks keep the snapshot captured when they started.
// Config reload must not call this. A trust upgrade or a wider sandbox root
// stays in security_mode.json until an explicit command applies it.
func (a *Agent) SetSandboxMode(raw string) error {
	if a == nil || a.sandbox == nil {
		return fmt.Errorf("sandbox manager is unavailable")
	}
	mode := sandbox.Mode(strings.ToLower(strings.TrimSpace(raw)))
	if !mode.Valid() {
		return fmt.Errorf("usage: /set dev|iso|workspace-write|status. dev is host sh -c with no OS jail; workspace-write and iso isolate terminal only")
	}
	return a.sandbox.Set(mode)
}

func (a *Agent) sandboxSnapshot(sess *session.Session) (*sandbox.Snapshot, error) {
	if a == nil || a.sandbox == nil {
		return nil, fmt.Errorf("%w: sandbox manager is unavailable", sandbox.ErrModeNotAuthorized)
	}
	mode, err := a.sandbox.CurrentMode()
	if err != nil {
		return nil, err
	}
	root := ""
	if sess != nil {
		root = strings.TrimSpace(sess.GetCwd())
	}
	if root == "" {
		if mode == sandbox.ModeIso || mode == sandbox.ModeWorkspaceWrite {
			return nil, fmt.Errorf("%s sandbox requires a session working directory; set the session cwd before starting the turn", mode)
		}
		root, _ = os.Getwd()
	}
	return sandbox.Prepare(mode, root)
}

func (a *Agent) applySandboxToolPolicy(cfg *LoopConfig, snapshot *sandbox.Snapshot) {
	if cfg == nil || snapshot == nil || !snapshot.Restricted() {
		return
	}
	// These tools run outside the shell process and therefore must be disabled
	// explicitly in restricted modes. Terminal itself is wrapped by bubblewrap.
	disabled := []string{
		"computer_observe", "computer_act",
		"web_search", "web_fetch", "http_request", "opencli",
		"cron",
		"autonomy", "autonomy_queue_add", "autonomy_queue_update", "autonomy_worker_spawn",
		"subagent",
	}
	if a.tools != nil {
		for _, item := range a.tools.ListEnabled() {
			if item == nil {
				continue
			}
			name := item.Name
			if item.Category == tool.CatMCP || (item.Category == pluginCategory && name != "plugin_info" && name != "plugin_agent") {
				disabled = append(disabled, name)
			}
			if strings.HasPrefix(name, "skill_") && strings.HasSuffix(name, "_run") {
				disabled = append(disabled, name)
			}
		}
	}
	cfg.DisabledTools = normalizeToolNameList(append(cfg.DisabledTools, disabled...))
}
