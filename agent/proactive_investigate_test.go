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

	if cfg.MaxIterations != 8 {
		t.Fatalf("expected MaxIterations capped at 8, got %d", cfg.MaxIterations)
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
		Name: "custom_external_tool", Permission: tool.PermAuto, Category: tool.CatMCP,
		ParallelSafe: true, Enabled: true,
	})
	reg.Register(&tool.Tool{
		Name: "file_read", Permission: tool.PermAuto, Category: tool.CatBuiltin,
		ParallelSafe: false, Enabled: true,
	})
	a := &Agent{tools: reg}
	cfg := LoopConfig{}
	applyProactiveInvestigateReadOnly(a, "[MODE: investigate — READ-ONLY] check", nil, &cfg)

	disabled := strings.Join(cfg.DisabledTools, ",")
	if !strings.Contains(disabled, "custom_mutator_xyz") {
		t.Fatalf("expected PermApprove tool disabled by capability, got %v", cfg.DisabledTools)
	}
	if !strings.Contains(disabled, "custom_external_tool") {
		t.Fatalf("expected non-builtin tool disabled by capability, got %v", cfg.DisabledTools)
	}
	if strings.Contains(disabled, "file_read") {
		t.Fatalf("expected PermAuto builtin file_read allowed, got %v", cfg.DisabledTools)
	}
}

func TestProactiveInvestigateWhitelistOmitsUnknownGrepSearch(t *testing.T) {
	for _, name := range []string{"file_read", "file_list", "rag_search"} {
		if !proactiveInvestigateReadOnlyWhitelist[name] {
			t.Fatalf("expected %s in the investigate read-only whitelist", name)
		}
	}
	if proactiveInvestigateReadOnlyWhitelist["grep_search"] {
		t.Fatal("grep_search is not a real tool and must stay out of the whitelist")
	}
	if len(proactiveInvestigateReadOnlyWhitelist) != 3 {
		t.Fatalf("whitelist = %#v, want only file_read, file_list, rag_search", proactiveInvestigateReadOnlyWhitelist)
	}

	reg := tool.NewRegistry()
	for _, name := range []string{"file_read", "file_list", "rag_search", "grep_search"} {
		reg.Register(&tool.Tool{
			Name: name, Permission: tool.PermAuto, Category: tool.CatBuiltin, Enabled: true,
		})
	}
	a := &Agent{tools: reg}
	cfg := LoopConfig{}
	applyProactiveInvestigateReadOnly(a, "[MODE: investigate — READ-ONLY] check", nil, &cfg)
	disabled := "," + strings.Join(cfg.DisabledTools, ",") + ","
	for _, name := range []string{"file_read", "file_list", "rag_search"} {
		if strings.Contains(disabled, ","+name+",") {
			t.Fatalf("expected %s to stay enabled, disabled=%v", name, cfg.DisabledTools)
		}
	}
	if !strings.Contains(disabled, ",grep_search,") {
		t.Fatalf("expected unknown grep_search to be disabled, got %v", cfg.DisabledTools)
	}

	msgs, err := buildInitialDurableMessages(t.Context(), a, nil, UserTurnInput{
		Message: provider.Message{Role: "user", Content: "[MODE: investigate — READ-ONLY] check"},
	}, LoopConfig{}, providerSnapshot{}, true)
	if err != nil {
		t.Fatalf("buildInitialDurableMessages: %v", err)
	}
	if len(msgs) == 0 || msgs[0].Role != "system" {
		t.Fatalf("expected investigate system prompt, got %#v", msgs)
	}
	prompt := msgs[0].Content
	if strings.Contains(prompt, "grep_search") {
		t.Fatalf("investigate prompt still names grep_search: %s", prompt)
	}
	for _, name := range []string{"file_read", "file_list", "rag_search"} {
		if !strings.Contains(prompt, name) {
			t.Fatalf("investigate prompt missing %s: %s", name, prompt)
		}
	}
}
