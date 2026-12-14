package agent

import (
	"context"
	"testing"

	"github.com/yurika0211/luckyagent-runtime/config"
	"github.com/yurika0211/luckyagent-runtime/credentials"
	"github.com/yurika0211/luckyagent-runtime/provider"
)

// builtProviderConfig records what the effort rebuild handed to the provider
// builder for one call.
type builtProviderConfig struct {
	model, apiBase, apiKey, protocol, effort, header string
}

func captureEffortRebuilds(t *testing.T) *[]builtProviderConfig {
	t.Helper()
	var built []builtProviderConfig
	original := buildConfiguredProvider
	t.Cleanup(func() { buildConfiguredProvider = original })
	buildConfiguredProvider = func(c *config.Config, _ *provider.Registry) (provider.Provider, error) {
		built = append(built, builtProviderConfig{
			model:    c.Model,
			apiBase:  c.APIBase,
			apiKey:   c.APIKey,
			protocol: c.LlmProvider.Protocol,
			effort:   c.LlmProvider.ReasoningEffort,
			header:   c.ExtraHeaders["X-Org"],
		})
		return &foregroundProvider{chat: func(context.Context, []provider.Message) (*provider.Response, error) { return nil, nil }}, nil
	}
	return &built
}

// A routed snapshot (or one taken after a non-persisted switch) names a model
// that differs from config. Changing its reasoning effort must keep that model
// and its endpoint instead of rebuilding the configured default (#601).
func TestEffortRebuildKeepsSnapshotModelAndEndpoint(t *testing.T) {
	a, _, _ := foregroundHarness(t)
	loaded := a.cfg.Get()
	if err := loaded.SetModelSelection(config.ModelKindChat, "configured-default", config.ModelEndpointConfig{
		Provider:     "foreground-test",
		APIKey:       "chat-key",
		Protocol:     "responses",
		ExtraHeaders: map[string]string{"X-Org": "lucky"},
	}); err != nil {
		t.Fatal(err)
	}
	a.cfg.SetConfig(loaded)
	built := captureEffortRebuilds(t)

	vision := true
	snap := providerSnapshot{
		provider:      &foregroundProvider{},
		model:         "routed-model",
		apiBase:       "https://routed.example/v1",
		budget:        &modelRequestBudget{limit: 4096},
		requiredTools: []string{"read_file"},
		primaryVision: &vision,
	}
	cases := []struct {
		name   string
		effort string
		run    func() providerSnapshot
	}{
		{"chat profile", "low", func() providerSnapshot {
			return a.providerSnapshotForProfileSource(snap, RequestProfileChat, "explicit_chat")
		}},
		{"tool_task profile", "medium", func() providerSnapshot {
			return a.providerSnapshotForProfileSource(snap, RequestProfileToolTask, "")
		}},
		{"classifier", classifierEffort, func() providerSnapshot { return a.providerSnapshotForClassifier(snap) }},
	}
	for _, tc := range cases {
		*built = nil
		got := tc.run()
		if len(*built) != 1 {
			t.Fatalf("%s: rebuilds = %d, want 1", tc.name, len(*built))
		}
		want := builtProviderConfig{
			model:    "routed-model",
			apiBase:  "https://routed.example/v1",
			apiKey:   "chat-key",
			protocol: "responses",
			effort:   tc.effort,
			header:   "lucky",
		}
		if (*built)[0] != want {
			t.Errorf("%s: provider built with %+v, want %+v", tc.name, (*built)[0], want)
		}
		if got.provider == snap.provider {
			t.Errorf("%s: provider was not rebuilt", tc.name)
		}
		if got.model != snap.model || got.apiBase != snap.apiBase {
			t.Errorf("%s: snapshot labelled %q@%q, want %q@%q", tc.name, got.model, got.apiBase, snap.model, snap.apiBase)
		}
		if got.budget != snap.budget || len(got.requiredTools) != 1 || got.requiredTools[0] != "read_file" || got.primaryVision != snap.primaryVision {
			t.Errorf("%s: snapshot dropped turn metadata: budget=%v requiredTools=%v primaryVision=%v", tc.name, got.budget, got.requiredTools, got.primaryVision)
		}
	}
}

// The configured manager keeps only the credential reference. The rebuilt
// provider must resolve it like every other provider build, not send an empty
// key.
func TestEffortRebuildResolvesChatCredentialRef(t *testing.T) {
	a, _, _ := foregroundHarness(t)
	store, err := credentials.NewStore(a.cfg.HomeDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Put(context.Background(), "chat-main", "llm_api_key", "chat", "sk-from-store"); err != nil {
		_ = store.Close()
		t.Fatal(err)
	}
	_ = store.Close()

	loaded := a.cfg.Get()
	if err := loaded.SetModelSelection(config.ModelKindChat, "configured-default", config.ModelEndpointConfig{Provider: "foreground-test"}); err != nil {
		t.Fatal(err)
	}
	endpoint := loaded.Models.Endpoints[config.ModelKindChat]
	endpoint.APIKey, endpoint.CredentialRef = "", "chat-main"
	loaded.Models.Endpoints[config.ModelKindChat] = endpoint
	loaded.APIKey, loaded.LlmProvider.APIKey = "", ""
	a.cfg.SetConfig(loaded)
	built := captureEffortRebuilds(t)

	snap := providerSnapshot{provider: &foregroundProvider{}, model: "configured-default"}
	a.providerSnapshotForProfileSource(snap, RequestProfileToolTask, "")
	if len(*built) != 1 || (*built)[0].apiKey != "sk-from-store" {
		t.Fatalf("provider built with %+v, want the resolved credential", *built)
	}
}

// SwitchModel does not persist, so config still names the old model. Chat and
// tool_task turns and the classifier must still call the switched model.
func TestNonPersistedSwitchModelKeepsModelForLightweightTurns(t *testing.T) {
	a, _, _ := foregroundHarness(t)
	loaded := a.cfg.Get()
	if err := loaded.SetModelSelection(config.ModelKindChat, "old-model", config.ModelEndpointConfig{Provider: "foreground-test"}); err != nil {
		t.Fatal(err)
	}
	loaded.CustomModels = append(loaded.CustomModels, config.CustomModelInfo{ID: "new-model", Provider: "foreground-test"})
	a.cfg.SetConfig(loaded)
	built := captureEffortRebuilds(t)

	if err := a.SwitchModel("new-model"); err != nil {
		t.Fatalf("SwitchModel: %v", err)
	}
	base := a.baseProviderSnapshot()
	if base.model != "new-model" || a.cfg.Get().Model != "old-model" {
		t.Fatalf("after SwitchModel: active=%q configured=%q, want new-model/old-model", base.model, a.cfg.Get().Model)
	}

	*built = nil
	turns := []providerSnapshot{
		a.providerSnapshotForProfileSource(base, RequestProfileChat, ""),
		a.providerSnapshotForProfileSource(base, RequestProfileToolTask, ""),
		a.providerSnapshotForClassifier(base),
	}
	if len(*built) != len(turns) {
		t.Fatalf("rebuilds = %d, want %d", len(*built), len(turns))
	}
	for i, cfg := range *built {
		if cfg.model != "new-model" {
			t.Errorf("rebuild %d used model %q, want new-model", i, cfg.model)
		}
		if turns[i].model != "new-model" {
			t.Errorf("snapshot %d labelled %q, want new-model", i, turns[i].model)
		}
	}
}
