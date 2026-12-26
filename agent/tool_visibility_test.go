package agent

import (
	"context"
	"slices"
	"testing"

	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/tool"
)

func TestModelVisibilityFinalRequest(t *testing.T) {
	a, p := requestBudgetAgent(6000), &requestCaptureProvider{}
	a.provider, a.tools = p, tool.NewRegistry()
	a.tools.Register(&tool.Tool{Name: "subagent"})
	hidden := &tool.Tool{Name: "internal", Enabled: true, HiddenFromModel: true}
	a.tools.Register(hidden)
	a.tools.Register(&tool.Tool{Name: "disabled"})
	if err := a.tools.Disable("disabled"); err != nil {
		t.Fatal(err)
	}
	a.tools.Register(&tool.Tool{Name: "denied", Enabled: true, Permission: tool.PermDeny})
	input := "调用 internal 和 disabled 和 denied 和 subagent"
	if got := a.extractRequiredToolNames(input); !slices.Equal(got, []string{"subagent"}) {
		t.Errorf("required %v", got)
	}
	opts := a.buildLoopCallOptions(input, LoopConfig{})
	opts.Tools = append(opts.Tools, hidden.ToOpenAIFormat())
	opts.ToolChoice = map[string]any{"type": "function", "function": map[string]any{"name": "internal"}}
	msgs := []provider.Message{{Role: "user", Content: input}}
	if _, err := a.chatLoopIteration(context.Background(), msgs, opts, false, a.providerSnapshotForTurn(input)); err != nil {
		t.Fatal(err)
	}
	if len(p.opts.Tools) != 1 || !toolNamesIn(p.opts.Tools)["subagent"] || forcedToolChoiceName(p.opts.ToolChoice) != "" {
		t.Fatalf("sent %v choice=%v", toolNamesFromSchemas(p.opts.Tools), p.opts.ToolChoice)
	}
	if _, blocked := a.modelCallBlocked(nil, provider.ToolCall{Name: hidden.Name}, ""); !blocked {
		t.Fatal("hidden call allowed")
	}
	if a.tools.Count() != 4 || len(a.tools.ListModelVisible()) != 2 {
		t.Fatal("registry mutated")
	}
}
