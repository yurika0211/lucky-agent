package agent

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/yurika0211/luckyagent-tools/cron"
)

// AddCronJob creates a scheduled job through the same task builder and
// persistence path used by the cron tool. The caller supplies the parsed
// schedule so HTTP and the tool share one parser.
func (a *Agent) AddCronJob(id, name, description, mode, command string, metadata map[string]string, schedule cron.Schedule) error {
	if a == nil || a.cronEngine == nil {
		return fmt.Errorf("cron engine is not initialized")
	}
	if schedule == nil {
		return fmt.Errorf("schedule is required")
	}
	mode = strings.ToLower(strings.TrimSpace(mode))
	switch cronTaskMode(mode) {
	case cronTaskModeAgent, cronTaskModeShell:
	default:
		return fmt.Errorf("invalid cron mode %q (use shell or agent)", mode)
	}
	command = strings.TrimSpace(command)
	if command == "" {
		return fmt.Errorf("command is required")
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("id is required")
	}
	intentKey, meta := prepareCronIdentity(id, name, description, mode, command, metadata, schedule)
	if existing := findCronJobByIntent(a.cronEngine.ListJobs(), intentKey); existing != nil {
		return &cronExistingJob{job: existing}
	}
	if strings.TrimSpace(name) == "" {
		name = meta[cronMetaTitle]
	}
	if strings.TrimSpace(description) == "" {
		description = meta[cronMetaIntent]
	}
	task := a.buildCronTask(id, cronTaskMode(mode), command, meta)
	// A running engine can pick up an immediately-due job before AddJobWithMeta
	// returns. Do not execute it until flags and the initial save are complete.
	ready := make(chan struct{})
	var setupErr error
	defer close(ready)
	preparedTask := func() error {
		<-ready
		if setupErr != nil {
			return setupErr
		}
		return task()
	}
	if err := a.cronEngine.AddJobWithMeta(id, name, description, schedule, preparedTask, meta); err != nil {
		setupErr = err
		return err
	}
	if metadataBool(meta, "delete_after_run") {
		// RestoreJobState replaces counters, history, and NextRun. Only the
		// flag should change; save and restart keep it from job metadata.
		if err := a.cronEngine.SetDeleteAfterRun(id, true); err != nil {
			setupErr = err
			_ = a.cronEngine.RemoveJob(id)
			return err
		}
	}
	if setupErr = a.saveCronJobs(); setupErr != nil {
		_ = a.cronEngine.RemoveJob(id)
		return setupErr
	}
	if !a.cronEngine.IsRunning() {
		a.cronEngine.Start()
	}
	return nil
}

// PauseCronJob pauses a job and persists the change. The job is no longer due.
func (a *Agent) PauseCronJob(id string) error {
	if err := a.mutateCronJob(id, func(id string) error {
		if err := a.cronEngine.PauseJob(id); err != nil {
			return err
		}
		a.quiescePausedCronJobs()
		return nil
	}); err != nil {
		return err
	}
	if a.cronResults != nil {
		if err := a.cronResults.PauseTask(id); err != nil && !errors.Is(err, cron.ErrResultNotFound) {
			return err
		}
	}
	return nil
}

// ResumeCronJob resumes a job and persists the change.
func (a *Agent) ResumeCronJob(id string) error {
	if err := a.mutateCronJob(id, a.cronEngine.ResumeJob); err != nil {
		return err
	}
	if a.cronResults != nil {
		nextRun := time.Time{}
		if job, ok := a.cronEngine.GetJob(id); ok && job != nil {
			nextRun = job.NextRun
		}
		if err := a.cronResults.ResumeTask(id, nextRun); err != nil && !errors.Is(err, cron.ErrResultNotFound) {
			return err
		}
	}
	return nil
}

// RemoveCronJob removes a job and persists the change.
func (a *Agent) RemoveCronJob(id string) error {
	if a == nil || a.cronEngine == nil {
		return fmt.Errorf("cron engine is not initialized")
	}
	if a.cronResults != nil {
		a.cronResultMu.Lock()
		defer a.cronResultMu.Unlock()
	}
	if err := a.mutateCronJob(id, a.cronEngine.RemoveJob); err != nil {
		return err
	}
	if a.cronResults != nil {
		if err := a.cronResults.DeleteTask(id); err != nil && !errors.Is(err, cron.ErrResultNotFound) {
			return err
		}
	}
	return nil
}

func (a *Agent) mutateCronJob(id string, mutate func(string) error) error {
	if a == nil || a.cronEngine == nil {
		return fmt.Errorf("cron engine is not initialized")
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("id is required")
	}
	if err := mutate(id); err != nil {
		return err
	}
	return a.saveCronJobs()
}

func metadataBool(metadata map[string]string, key string) bool {
	value := strings.ToLower(strings.TrimSpace(metadata[key]))
	return value == "true" || value == "1" || value == "yes"
}
