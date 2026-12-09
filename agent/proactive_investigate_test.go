package agent

import (
	"testing"

	"github.com/yurika0211/luckyagent-runtime/provider"
)

func TestProactiveInvestigateRuntimeReadOnlyBlocksWriteTools(t *testing.T) {
	cfg := LoopConfig{MaxIterations: 12}
	applyProactiveInvestigateReadOnly(nil, "Investigate build failure", map[string]string{"proactive_mode": "investigate"}, &cfg)

	if cfg.MaxIterations != 4 {
		t.Fatalf("expected MaxIterations capped at 4, got %d", cfg.MaxIterations)
	}

	guard := newTurnToolGuard("Investigate build failure", cfg.DisabledTools, cfg.BlockedActions, "none")
	for _, blockedTool := range []string{"file_write", "file_patch", "file_edit", "terminal", "shell", "bash", "autonomy", "delegate_task"} {
		if _, blocked := guard.blockMessage(provider.ToolCall{Name: blockedTool}); !blocked {
			t.Fatalf("expected %s to be blocked by runtime guard in investigate mode", blockedTool)
		}
	}
	if reason, blocked := guard.blockMessage(provider.ToolCall{Name: "file_read"}); blocked {
		t.Fatalf("expected read-only tool file_read to remain allowed, blocked: %s", reason)
	}
}
