package agent

import (
	"strings"

	"github.com/yurika0211/luckyagent-runtime/config"
)

// providerSnapshotForProfile applies the lightweight profile to the primary
// request provider while preserving the configured fallback nodes. Each
// fallback therefore keeps its own configured reasoning_effort.
func (a *Agent) providerSnapshotForProfile(snapshot providerSnapshot, profile RequestProfile) providerSnapshot {
	return a.providerSnapshotForProfileSource(snapshot, profile, "")
}

func (a *Agent) providerSnapshotForProfileSource(snapshot providerSnapshot, profile RequestProfile, source string) providerSnapshot {
	if a == nil || a.cfg == nil || a.registry == nil || !snapshot.valid() {
		return snapshot
	}
	if profile != RequestProfileChat && profile != RequestProfileToolTask {
		return snapshot
	}
	effort := "medium"
	if profile == RequestProfileChat && (source == "explicit_chat" || source == "empty_input") {
		effort = "low"
	}
	return a.providerSnapshotWithEffort(snapshot, effort)
}

// classifierEffort is the reasoning effort the request-profile classifier runs
// with. It answers one label from a short prompt, and thinking longer about it
// does not change the label while it does delay the first token of every turn.
// Measured on the intent eval set: low effort kept 42/42 labels and cut the
// classifier from p50 2.6s to 2.1s and p95 from 3.8s to 3.1s (#550).
const classifierEffort = "low"

// providerSnapshotForClassifier returns the snapshot the classifier should
// call. Without this the classifier paid the turn's configured reasoning
// effort to decide whether the turn gets a cheaper one.
func (a *Agent) providerSnapshotForClassifier(snapshot providerSnapshot) providerSnapshot {
	if a == nil || a.cfg == nil || a.registry == nil || !snapshot.valid() {
		return snapshot
	}
	return a.providerSnapshotWithEffort(snapshot, classifierEffort)
}

// Cache hits and effort rebuilds must agree on whether this snapshot
// belongs to the configured provider or to an embedding caller.
func (snapshot providerSnapshot) matchesConfiguredProvider(name string) bool {
	name = strings.TrimSpace(name)
	return name == "" || strings.EqualFold(strings.TrimSpace(snapshot.name()), name)
}

// providerSnapshotWithEffort rebuilds the primary provider with a different
// reasoning effort. It is the only place that changes effort, so the profile
// and classifier paths cannot drift apart. The rebuild targets the snapshot's
// model and API base: a non-persisted SwitchModel or a ModelRouter route exists
// only in the snapshot, not in config (#601). Credentials, protocol, headers
// and the configured fallback nodes come from the configured chat endpoint;
// each fallback keeps its own configured reasoning_effort.
func (a *Agent) providerSnapshotWithEffort(snapshot providerSnapshot, effort string) providerSnapshot {
	current := a.cfg.Get()
	// Keep injected/test providers intact. Rebuilding from config here would
	// silently replace a caller-provided provider (and can turn a local test
	// double into a real network call). Production providers are rebuilt only
	// when the snapshot matches the configured provider kind.
	if !snapshot.matchesConfiguredProvider(current.LlmProvider.Name) {
		return snapshot
	}
	tuned := config.Clone(current)
	if err := resolveConfiguredCredentials(a.cfg.HomeDir(), tuned); err != nil {
		return snapshot
	}
	if model := strings.TrimSpace(snapshot.model); model != "" {
		tuned.Model, tuned.LlmProvider.Model = model, model
		if tuned.Models.Active != nil {
			tuned.Models.Active[config.ModelKindChat] = model
		}
	}
	apiBase := strings.TrimSpace(snapshot.apiBase)
	if apiBase != "" {
		tuned.APIBase, tuned.LlmProvider.BaseURL = apiBase, apiBase
	}
	tuned.LlmProvider.ReasoningEffort = effort
	if tuned.Models.Endpoints != nil {
		endpoint := tuned.Models.Endpoints[config.ModelKindChat]
		endpoint.ReasoningEffort = effort
		if apiBase != "" {
			endpoint.APIBase = apiBase
		}
		tuned.Models.Endpoints[config.ModelKindChat] = endpoint
	}
	p, err := buildConfiguredProvider(tuned, a.registry)
	if err != nil || p == nil {
		return snapshot
	}
	// Only the provider changes. Model, API base, budget, required tools and
	// primary vision still describe this turn.
	tunedSnapshot := snapshot
	tunedSnapshot.provider = wrapProviderWithMiddleware(p, current)
	return tunedSnapshot
}
