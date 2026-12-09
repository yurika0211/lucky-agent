package agent

import (
	"errors"
	"strings"
	"testing"

	orchautonomy "github.com/yurika0211/luckyagent-orchestrator/autonomy"
	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/tool"
	"github.com/yurika0211/luckyagent-runtime/turn"
	"github.com/yurika0211/luckyagent-tools/autonomy"
)

func TestProactiveInvestigateRuntimeReadOnlyBlocksWriteTools(t *testing.T) {
	cfg := LoopConfig{MaxIterations: 12}
	applyProactiveInvestigateReadOnly(nil, "Investigate build failure", map[string]string{"proactive_mode": "investigate"}, &cfg)

	if cfg.MaxIterations != 3 {
		t.Fatalf("expected MaxIterations capped at 3, got %d", cfg.MaxIterations)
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

type brokenSnapshotExecution struct {
	turn.DurableExecution
}

func (brokenSnapshotExecution) Snapshot() (*turn.DurableTask, error) {
	return nil, errors.New("snapshot store unavailable")
}

func TestAdmitProactiveModelCallFailsClosedOnSnapshotError(t *testing.T) {
	q := orchautonomy.NewTaskQueue(4)
	kit := orchautonomy.NewAutonomyKit(orchautonomy.AutonomyConfig{}, nil)
	_ = q
	a := &Agent{autonomy: kit}
	cfg := LoopConfig{
		Execution: &runtimeProactiveExecution{
			DurableExecution: brokenSnapshotExecution{},
			taskID:           "tq-1",
			agent:            a,
		},
	}
	err := a.admitProactiveModelCall(cfg, &durableCheckpoint{ExecutionGeneration: 1}, 100, nil)
	if !errors.Is(err, autonomy.ErrBlocked) {
		t.Fatalf("expected ErrBlocked when Snapshot fails, got %v", err)
	}
}

func TestCapabilityBasedInvestigateDisablesMutatingTools(t *testing.T) {
	reg := tool.NewRegistry()
	reg.Register(&tool.Tool{
		Name: "custom_mutator_xyz", Permission: tool.PermApprove, Category: tool.CatBuiltin,
		ParallelSafe: false, Enabled: true,
	})
	reg.Register(&tool.Tool{
		Name: "custom_nonparallel_builtin", Permission: tool.PermAuto, Category: tool.CatBuiltin,
		ParallelSafe: false, Enabled: true,
	})
	reg.Register(&tool.Tool{
		Name: "custom_safe_reader", Permission: tool.PermAuto, Category: tool.CatBuiltin,
		ParallelSafe: true, Enabled: true,
	})
	a := &Agent{tools: reg}
	cfg := LoopConfig{}
	applyProactiveInvestigateReadOnly(a, "[MODE: investigate — READ-ONLY] check", nil, &cfg)

	disabled := strings.Join(cfg.DisabledTools, ",")
	if !strings.Contains(disabled, "custom_mutator_xyz") {
		t.Fatalf("expected PermApprove tool disabled by capability, got %v", cfg.DisabledTools)
	}
	if !strings.Contains(disabled, "custom_nonparallel_builtin") {
		t.Fatalf("expected non-ParallelSafe tool disabled by capability, got %v", cfg.DisabledTools)
	}
	if strings.Contains(disabled, "custom_safe_reader") {
		t.Fatalf("expected PermAuto+ParallelSafe builtin reader allowed, got %v", cfg.DisabledTools)
	}
}
