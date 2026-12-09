package agent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/yurika0211/luckyagent-runtime/config"
	"github.com/yurika0211/luckyagent-runtime/sandbox"
	"github.com/yurika0211/luckyagent-runtime/session"
	"github.com/yurika0211/luckyagent-runtime/tool"
)

// cronTaskRuntime owns the execution dependencies of a scheduled task. Result
// delivery is supplied separately so task closures do not retain the Agent.
type cronTaskRuntime struct {
	loop           *Loop
	sessions       *session.Manager
	cfg            *config.Manager
	gateway        *tool.Gateway
	prepareSandbox func() (*sandbox.Snapshot, error)
	notify         func(map[string]string, cronNotificationPayload) error
}

func cronExecutionSessionID(jobID string) string {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return fmt.Sprintf("cron-exec-%s-%d", jobID, time.Now().UnixNano())
	}
	return "cron-exec-" + hex.EncodeToString(buf[:])
}

func (r cronTaskRuntime) buildTask(id string, mode cronTaskMode, command string, metadata map[string]string) func() error {
	return func() error {
		fmt.Printf("\n⏰ [cron:%s] %s\n", id, command)

		switch mode {
		case cronTaskModeAgent:
			runCfg := DefaultLoopConfig()
			if r.cfg != nil {
				cfg := r.cfg.Get()
				ApplyAgentLoopConfig(&runCfg, cfg.Agent)
			}
			runCfg.AutoApprove = true
			runCfg.Foreground = false
			runCfg.Ephemeral = true
			runCfg.DisabledTools = append(runCfg.DisabledTools, cronAgentDisabledTools...)

			// session_id names the chat this job belongs to and where a notification
			// may be delivered. Each agent trigger runs in a fresh ephemeral
			// session backed by a temporary directory so the previous command,
			// tool results, and reply stay out of the next model request, out
			// of that chat, and off r.sessions.Dir().
			sessionID := strings.TrimSpace(metadata["session_id"])
			var sess *session.Session
			if sessionID != "" && r.sessions != nil {
				// A private id keeps the transcript out of the user's session
				// list, and a private temp dir prevents Save() from writing
				// cron-exec-* files into r.sessions.Dir(). The loop still needs
				// a real session so tool history survives inside this one trigger.
				if tmpDir, err := os.MkdirTemp("", "lucky-agent-cron-*"); err == nil {
					defer os.RemoveAll(tmpDir)
					sess = session.NewSession(cronExecutionSessionID(id), tmpDir)
					sess.Title = "cron-" + id
				}
			}
			result, err := r.loop.Run(context.Background(), sess, TextUserTurnInput(command), runCfg)
			if err != nil {
				notificationErr := r.notify(metadata, cronNotificationPayload{
					JobID:     id,
					Mode:      mode.String(),
					Command:   command,
					Outcome:   "failed",
					RawResult: err.Error(),
				})
				return combineCronTaskAndNotificationError(err, notificationErr)
			}
			if out := strings.TrimSpace(result.Response); out != "" {
				fmt.Println(out)
				if err := r.notify(metadata, cronNotificationPayload{
					JobID:     id,
					Mode:      mode.String(),
					Command:   command,
					Outcome:   "succeeded",
					RawResult: out,
				}); err != nil {
					return &cronDeliveryError{err: err}
				}
			}
			return nil

		default:
			if r.gateway == nil {
				return fmt.Errorf("gateway is not initialized")
			}
			var sbCtx context.Context = context.Background()
			if r.prepareSandbox == nil {
				return fmt.Errorf("%w: sandbox manager is unavailable", sandbox.ErrModeNotAuthorized)
			}
			snap, sbErr := r.prepareSandbox()
			if sbErr != nil {
				notificationErr := r.notify(metadata, cronNotificationPayload{
					JobID:     id,
					Mode:      mode.String(),
					Command:   command,
					Outcome:   "failed",
					RawResult: sbErr.Error(),
				})
				return combineCronTaskAndNotificationError(sbErr, notificationErr)
			}
			defer snap.Close()
			sbCtx = sandbox.WithSnapshot(sbCtx, snap)
			res, err := r.gateway.ExecuteWithContext("terminal", map[string]any{
				"command": command,
				"timeout": 300,
			}, "", tool.ExecutionContext{
				Context: sbCtx,
				Source:  "cron",
				Sandbox: snap,
			})
			if err != nil {
				notificationErr := r.notify(metadata, cronNotificationPayload{
					JobID:     id,
					Mode:      mode.String(),
					Command:   command,
					Outcome:   "failed",
					RawResult: err.Error(),
				})
				return combineCronTaskAndNotificationError(err, notificationErr)
			}
			if res != nil && strings.Contains(res.Output, "[exit code:") {
				taskErr := errors.New("shell command exited with non-zero status")
				notificationErr := r.notify(metadata, cronNotificationPayload{
					JobID:     id,
					Mode:      mode.String(),
					Command:   command,
					Outcome:   "failed",
					RawResult: taskErr.Error(),
				})
				return combineCronTaskAndNotificationError(taskErr, notificationErr)
			}
			if res != nil && strings.TrimSpace(res.Output) != "" {
				out := strings.TrimSpace(res.Output)
				fmt.Println(out)
				if err := r.notify(metadata, cronNotificationPayload{
					JobID:     id,
					Mode:      mode.String(),
					Command:   command,
					Outcome:   "succeeded",
					RawResult: out,
				}); err != nil {
					return &cronDeliveryError{err: err}
				}
			}
			return nil
		}
	}
}
