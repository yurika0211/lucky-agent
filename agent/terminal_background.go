package agent

import (
	"fmt"
	"strings"
	"time"

	"github.com/yurika0211/luckyagent-runtime/logger"
	"github.com/yurika0211/luckyagent-runtime/tool"
	toolkit "github.com/yurika0211/luckyagent-tools"
)

// BackgroundTerminalSnapshots returns only sessionless task summaries for legacy callers.
func (a *Agent) BackgroundTerminalSnapshots() []toolkit.ShellBackgroundTaskSummary {
	if a == nil {
		return nil
	}
	return toolkit.ShellBackgroundList()
}

// installBackgroundTerminalNotify wraps the published terminal handler so a
// background start returns immediately, then a watcher notifies the current
// session when the process exits or is killed. Production registration in
// bindOptionalToolServices calls this after RegisterCoreTools.
func (a *Agent) installBackgroundTerminalNotify() {
	if a == nil || a.tools == nil {
		return
	}
	current, ok := a.tools.Get("terminal")
	if !ok || current == nil {
		return
	}
	a.ensureBackgroundTerminalWatch()
	if current.ContextDetailedHandler != nil {
		inner := current.ContextDetailedHandler
		current.ContextDetailedHandler = func(exec tool.ExecutionContext, args map[string]any) (tool.ToolCallResult, error) {
			result, err := inner(exec, args)
			a.watchBackgroundTerminalStart(exec.SessionID, args, result.Output, err)
			return result, err
		}
		return
	}
	if current.Handler == nil {
		return
	}
	inner := current.Handler
	current.Handler = func(args map[string]any) (string, error) {
		out, err := inner(args)
		a.watchBackgroundTerminalStart("", args, out, err)
		return out, err
	}
}

func (a *Agent) ensureBackgroundTerminalWatch() {
	if a == nil {
		return
	}
	a.backgroundTerminalOnce.Do(func() {
		a.backgroundTerminalStop = make(chan struct{})
	})
}

func (a *Agent) watchBackgroundTerminalStart(sessionID string, args map[string]any, output string, err error) {
	if a == nil || err != nil || !terminalBackgroundRequested(args) {
		return
	}
	taskID := backgroundTerminalTaskID(output)
	if taskID == "" {
		return
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return
	}
	done, summary, watchErr := toolkit.TerminalSession(sessionID).Watch(taskID)
	if watchErr != nil {
		return
	}
	a.ensureBackgroundTerminalWatch()
	a.backgroundTerminalWG.Add(1)
	go func() {
		defer a.backgroundTerminalWG.Done()
		select {
		case <-a.backgroundTerminalStop:
			return
		case <-done:
		}
		if err := a.deliverSessionNotice(sessionID, formatBackgroundTerminalNotice(summary())); err != nil {
			logger.Debug("background terminal notice skipped", "session_id", sessionID, "task_id", taskID, "error", err)
		}
	}()
}

func formatBackgroundTerminalNotice(s toolkit.ShellBackgroundTaskSummary) string {
	outcome := "exit unconfirmed"
	switch {
	case s.State == "killed":
		outcome = "cancelled"
	case s.ExitCode != nil && *s.ExitCode != 0:
		outcome = fmt.Sprintf("failed, exit_code=%d", *s.ExitCode)
	case s.ExitCode != nil && *s.ExitCode == 0:
		outcome = "exit_code=0"
	}
	return fmt.Sprintf("Background terminal %s %s (%s, %d bytes).", s.TaskID, s.State, outcome, s.TotalBytes)
}

func (a *Agent) stopBackgroundTerminalWatchers() {
	if a == nil {
		return
	}
	a.ensureBackgroundTerminalWatch()
	a.backgroundTerminalStopOnce.Do(func() {
		if a.backgroundTerminalStop != nil {
			close(a.backgroundTerminalStop)
		}
	})
	done := make(chan struct{})
	go func() {
		a.backgroundTerminalWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
	}
}

func terminalBackgroundRequested(args map[string]any) bool {
	if args == nil {
		return false
	}
	switch v := args["background"].(type) {
	case bool:
		return v
	case string:
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "1", "true", "yes":
			return true
		}
	case float64:
		return v != 0
	}
	return false
}
