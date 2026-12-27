package agent

import (
	"fmt"
	"strings"

	"github.com/yurika0211/luckyagent-runtime/logger"
	"github.com/yurika0211/luckyagent-tools/memory"
)

func (a *Agent) runContextMemoryHygieneHook() {
	if a == nil || a.cfg == nil || a.memory == nil {
		return
	}
	cfg := a.cfg.Get().Context
	if !cfg.MemoryHygieneBeforeContext {
		return
	}

	limit := cfg.MemoryHygieneMaxFindings
	if limit <= 0 {
		limit = 25
	}
	opts := memory.HygieneOptions{
		MinSeverity: cfg.MemoryHygieneMinSeverity,
		MaxFindings: limit,
	}

	action := strings.ToLower(strings.TrimSpace(cfg.MemoryHygieneAction))
	if action == "" {
		action = "quarantine"
	}

	var (
		report memory.HygieneReport
		err    error
	)
	switch action {
	case "audit", "scan", "dry_run", "dry-run":
		report = a.memory.AuditHygiene(opts)
	case "quarantine", "archive":
		report, err = a.memory.QuarantineDirty(opts)
	case "delete", "purge":
		report, err = a.memory.DeleteDirty(opts)
	default:
		logger.Warn("memory hygiene hook skipped invalid action", "action", action)
		return
	}
	if err != nil {
		logger.Warn("memory hygiene hook failed", "action", action, "error", err)
		return
	}
	if len(report.Findings) == 0 && report.Quarantined == 0 && report.Deleted == 0 {
		return
	}
	logger.Info("memory hygiene hook completed",
		"action", action,
		"scanned", report.Scanned,
		"findings", len(report.Findings),
		"quarantined", report.Quarantined,
		"deleted", report.Deleted,
	)
}

// Validate the decoded tool JSON before approval or execution. The backend
// treats an omitted filter as the whole vault and drops unusable list items.
// Never broaden an explicit batch or submit only part of a supersede group.
func validateMemoryBatch(name string, args map[string]any) error {
	action, _ := args["action"].(string)
	key := "ids"
	switch {
	case name == "memory_hygiene", name == "memory" && strings.EqualFold(strings.TrimSpace(action), "hygiene"):
		if raw, exists := args["dry_run"]; exists {
			if _, ok := raw.(bool); !ok {
				return fmt.Errorf("dry_run must be a boolean")
			}
		}
	case name == "remember", name == "memory" && strings.EqualFold(strings.TrimSpace(action), "remember"):
		if raw, exists := args["dry_run"]; exists && raw != false {
			return fmt.Errorf("remember does not support dry_run")
		}
		key = "supersedes"
	default:
		return nil
	}
	raw, exists := args[key]
	if !exists {
		return nil
	}
	ids, ok := raw.([]any)
	if ok && key == "supersedes" && len(ids) == 0 {
		// An optional empty supersedes list has no effect on append. The
		// supersede mode itself still requires IDs in the tool service.
		return nil
	}
	if !ok || len(ids) == 0 {
		return fmt.Errorf("%s must be a non-empty array of memory IDs", key)
	}
	for _, item := range ids {
		if id, ok := item.(string); !ok || strings.TrimSpace(id) == "" {
			return fmt.Errorf("%s must contain only non-empty memory IDs", key)
		}
	}
	return nil
}

func memoryHygieneMutates(name string, args map[string]any) bool {
	action, _ := args["action"].(string)
	if name == "memory" {
		if !strings.EqualFold(strings.TrimSpace(action), "hygiene") {
			return false
		}
		action, _ = args["operation"].(string)
	}
	if preview, _ := args["dry_run"].(bool); preview {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(action)) {
	case "quarantine", "archive", "delete", "purge", "restore":
		return true
	}
	return false
}
