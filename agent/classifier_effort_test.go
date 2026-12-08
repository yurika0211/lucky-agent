package agent

import (
	"context"
	"testing"

	"github.com/yurika0211/luckyagent-runtime/config"
	"github.com/yurika0211/luckyagent-runtime/provider"
)

// The classifier answers one label from a short prompt, and its call lands
// before the first token of every turn (#550). It must therefore run at the
// cheapest effort instead of paying the turn's configured one.
func TestClassifierRunsAtLowReasoningEffort(t *testing.T) {
	a, _, cfg := foregroundHarness(t)
	cfg.Foreground = false
	cfg.Execution = nil

	loaded := a.cfg.Get()
	loaded.LlmProvider.Name = "foreground-test"
	loaded.LlmProvider.ReasoningEffort = "high"
	a.cfg.SetConfig(loaded)

	var efforts []string
	var endpointEfforts []string
	original := buildConfiguredProvider
	t.Cleanup(func() { buildConfiguredProvider = original })
	buildConfiguredProvider = func(c *config.Config, _ *provider.Registry) (provider.Provider, error) {
		efforts = append(efforts, c.LlmProvider.ReasoningEffort)
		if c.Models.Endpoints != nil {
			endpointEfforts = append(endpointEfforts, c.Models.Endpoints[config.ModelKindChat].ReasoningEffort)
		}
		return &foregroundProvider{chat: func(context.Context, []provider.Message) (*provider.Response, error) {
			return &provider.Response{Content: `{"profile":"chat","confidence":0.9}`}, nil
		}}, nil
	}

	snapshot := providerSnapshot{provider: &foregroundProvider{chat: func(context.Context, []provider.Message) (*provider.Response, error) {
		return nil, nil
	}}}
	decision := a.classifyRequestProfileWithModel(context.Background(), intentRoutingInput{Text: "这段日志和预期不一致"}, cfg, snapshot)
	if decision.Profile != RequestProfileChat || decision.Source != intentModelSource {
		t.Fatalf("decision = %+v", decision)
	}
	if len(efforts) != 1 || efforts[0] != classifierEffort {
		t.Fatalf("classifier efforts = %v, want [%s]", efforts, classifierEffort)
	}
	if len(endpointEfforts) != 1 || endpointEfforts[0] != classifierEffort {
		t.Fatalf("classifier endpoint efforts = %v, want [%s]", endpointEfforts, classifierEffort)
	}

	// The turn keeps its own effort: tool_task is medium, not the classifier's.
	efforts, endpointEfforts = nil, nil
	a.providerSnapshotForProfileSource(snapshot, RequestProfileToolTask, "deterministic_tool_intent")
	if len(efforts) != 1 || efforts[0] != "medium" {
		t.Fatalf("turn efforts = %v, want [medium]", efforts)
	}

	// An injected provider that does not match the configured name is kept as
	// is, so tests and embedders never get a silent network provider.
	efforts = nil
	foreign := providerSnapshot{provider: &foregroundProvider{chat: func(context.Context, []provider.Message) (*provider.Response, error) { return nil, nil }}}
	loaded = a.cfg.Get()
	loaded.LlmProvider.Name = "some-other-provider"
	a.cfg.SetConfig(loaded)
	if got := a.providerSnapshotForClassifier(foreign); got.provider != foreign.provider {
		t.Fatal("classifier replaced a foreign provider")
	}
	if len(efforts) != 0 {
		t.Fatalf("rebuilt a foreign provider: %v", efforts)
	}
}
