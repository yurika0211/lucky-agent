package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/yurika0211/luckyagent-runtime/config"
	"github.com/yurika0211/luckyagent-runtime/contextx"
	"github.com/yurika0211/luckyagent-runtime/credentials"
	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/session"
)

func TestCompactSessionUsesConfiguredEndpoint(t *testing.T) {
	const chatModel = "test-chat-model"
	tests := []struct {
		name              string
		model             string
		endpoint          config.ModelEndpointConfig
		migrateLegacy     bool
		setThroughManager bool
		omitChatProvider  bool
		wantPath          string
	}{
		{
			name: "same model with Chat Completions overlay", model: chatModel,
			endpoint: config.ModelEndpointConfig{Protocol: "chat_completions", ReasoningEffort: "none"},
			wantPath: "/chat/v1/chat/completions",
		},
		{
			name: "same model with omitted chat provider", model: chatModel,
			endpoint:         config.ModelEndpointConfig{Protocol: "chat_completions", ReasoningEffort: "none"},
			omitChatProvider: true,
			wantPath:         "/chat/v1/chat/completions",
		},
		{
			name: "same model with protocol-only override", model: chatModel,
			endpoint: config.ModelEndpointConfig{Protocol: "chat_completions"},
			wantPath: "/chat/v1/chat/completions",
		},
		{
			name: "same model with protocol and effort set through CLI config", model: chatModel,
			endpoint:          config.ModelEndpointConfig{Protocol: "chat_completions", ReasoningEffort: "none"},
			setThroughManager: true,
			wantPath:          "/chat/v1/chat/completions",
		},
		{
			name: "same model with only protocol set through CLI config", model: chatModel,
			endpoint:          config.ModelEndpointConfig{Protocol: "chat_completions"},
			setThroughManager: true,
			wantPath:          "/chat/v1/chat/completions",
		},
		{
			name: "same model with matching legacy chat connection and explicit effort", model: chatModel,
			endpoint: config.ModelEndpointConfig{
				Provider: "openai-compatible", APIBase: "/chat/v1", APIKey: "chat-test-key",
				Protocol: "chat_completions", ReasoningEffort: "none",
			},
			wantPath: "/chat/v1/chat/completions",
		},
		{
			name: "same model with Responses overlay", model: chatModel,
			endpoint: config.ModelEndpointConfig{Protocol: "responses", ReasoningEffort: "none"},
			wantPath: "/chat/v1/responses",
		},
		{
			name: "different model with Responses overlay and unused compact connection", model: "test-compact-model",
			endpoint: config.ModelEndpointConfig{
				Provider: "openai", APIBase: "/compact/v1", APIKey: "unused-inline-test-key",
				Protocol: "responses", ReasoningEffort: "none", ReasoningSummary: "concise",
				PromptCacheKey: "compact-test-cache",
				ExtraHeaders:   map[string]string{"X-Compact-Scope": "compact"},
			},
			wantPath: "/chat/v1/responses",
		},
		{
			name: "same model with auto effort", model: chatModel,
			endpoint: config.ModelEndpointConfig{Protocol: "responses", ReasoningEffort: "auto"},
			wantPath: "/chat/v1/responses",
		},
		{
			name: "legacy distinct model follows updated chat configuration", model: "test-legacy-compact-model",
			migrateLegacy: true,
			wantPath:      "/chat/v1/responses",
		},
		{
			name: "legacy chat address is ignored after explicitly setting effort", model: chatModel,
			migrateLegacy:     true,
			setThroughManager: true,
			endpoint:          config.ModelEndpointConfig{Protocol: "chat_completions", ReasoningEffort: "none"},
			wantPath:          "/chat/v1/chat/completions",
		},
		{
			name: "legacy chat address is ignored with an explicit compact credential reference", model: chatModel,
			migrateLegacy:     true,
			setThroughManager: true,
			endpoint: config.ModelEndpointConfig{
				Protocol: "chat_completions", ReasoningEffort: "none", CredentialRef: "compact-test",
				ExtraHeaders: map[string]string{"X-Compact-Scope": "compact"},
			},
			wantPath: "/chat/v1/chat/completions",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			requests := make(chan compactTestRequest, 8)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Errorf("decode request: %v", err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				select {
				case requests <- compactTestRequest{path: r.URL.Path, header: r.Header.Clone(), body: body}:
				default:
					t.Error("unexpected number of model requests")
				}
				w.Header().Set("Content-Type", "application/json")
				summary, _ := json.Marshal(validCompactSummaryText())
				if strings.HasSuffix(r.URL.Path, "/responses") {
					fmt.Fprintf(w, `{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":%s}]}]}`, summary)
					return
				}
				fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","content":%s},"finish_reason":"stop"}]}`, summary)
			}))
			defer server.Close()

			mgr, err := config.NewManagerWithDir(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			endpoint := tc.endpoint
			if endpoint.APIBase != "" {
				endpoint.APIBase = server.URL + endpoint.APIBase
			}
			if endpoint.CredentialRef != "" {
				store, err := credentials.NewStore(mgr.HomeDir())
				if err != nil {
					t.Fatal(err)
				}
				defer store.Close()
				if err := store.Put(t.Context(), endpoint.CredentialRef, "llm_api_key", "compact", "compact-test-secret"); err != nil {
					t.Fatal(err)
				}
			}
			cfg := mgr.Get()
			chatEndpoint := config.ModelEndpointConfig{
				Provider: "openai-compatible", APIBase: server.URL + "/chat/v1", APIKey: "chat-test-key",
				Protocol: "responses", ReasoningEffort: "high", ReasoningSummary: "detailed",
				PromptCacheKey: "chat-test-cache",
				ExtraHeaders:   map[string]string{"X-Chat-Scope": "chat"},
			}
			if tc.omitChatProvider {
				chatEndpoint.Provider = ""
			}
			wantEndpoint := endpoint
			if tc.migrateLegacy {
				cfg = loadMigratedModelOnlyCompact(t, mgr, chatModel, tc.model, chatEndpoint)
				if tc.setThroughManager {
					cfg = setCompactTestOptions(t, mgr, tc.model, endpoint)
				} else {
					wantEndpoint = chatEndpoint
				}
			} else if tc.setThroughManager {
				cfg = loadCompactEndpointSetThroughManager(t, mgr, chatModel, tc.model, chatEndpoint, endpoint)
			} else {
				cfg.Models.Active = map[config.ModelKind]string{config.ModelKindChat: chatModel, config.ModelKindCompact: tc.model}
				cfg.Models.Endpoints = map[config.ModelKind]config.ModelEndpointConfig{
					config.ModelKindChat: chatEndpoint, config.ModelKindCompact: endpoint,
				}
				cfg, err = config.Normalized(cfg)
				if err != nil {
					t.Fatal(err)
				}
				mgr.SetConfig(cfg)
			}
			if err := resolveConfiguredCredentials(mgr.HomeDir(), cfg); err != nil {
				t.Fatal(err)
			}
			registry := provider.NewRegistry()
			chat, err := buildConfiguredProvider(cfg, registry)
			if err != nil {
				t.Fatal(err)
			}
			// This test requires a committed LLM boundary. Give both candidates
			// room for all eight exchanges so a budget trim cannot manufacture
			// (or mask) savings before the routing assertions run.
			a := &Agent{cfg: mgr, contextEst: contextx.NewTokenEstimator(16000), registry: registry,
				contextWin: contextx.NewContextWindow(contextx.WindowConfig{MaxTokens: 16000, ReservedTokens: 512}),
				provider:   chat, activeModel: cfg.Model, activeAPIBase: cfg.APIBase}
			if got := a.resolveCompactProvider(a.baseProviderSnapshot()); !strings.HasPrefix(got.apiBase, server.URL+"/") {
				t.Fatalf("compact API base = %q, want loopback fixture", got.apiBase)
			}
			sess := session.NewSession("compact-endpoint", t.TempDir())
			for i := 0; i < 8; i++ {
				sess.AddMessage("user", fmt.Sprintf("Investigate turn %d. %s", i, strings.Repeat("example history payload ", 45)))
				sess.AddMessage("assistant", fmt.Sprintf("Findings for turn %d. %s", i, strings.Repeat("example history payload ", 45)))
			}
			if tc.migrateLegacy && tc.setThroughManager {
				before := sess.MessageCount()
				dryRun, err := a.CompactSessionWithOptions(t.Context(), sess, "manual", CompactSessionOptions{DryRun: true})
				if err != nil {
					t.Fatal(err)
				}
				if !dryRun.DryRun || dryRun.SummarySource != "llm" || dryRun.PostTokenEstimate >= dryRun.PreTokenEstimate ||
					sess.MessageCount() != before || session.IsCompactBoundary(sess.GetMessages()[before-1]) {
					t.Fatalf("dry-run = source %s, estimates %d -> %d, messages %d -> %d",
						dryRun.SummarySource, dryRun.PreTokenEstimate, dryRun.PostTokenEstimate, before, sess.MessageCount())
				}
				got := nextCompactTestRequest(t, requests)
				if got.path != tc.wantPath || got.body["model"] != tc.model || got.body["reasoning_effort"] != wantEndpoint.ReasoningEffort ||
					got.header.Get("Authorization") != "Bearer chat-test-key" ||
					got.header.Get("X-Chat-Scope") != "chat" || got.header.Get("X-Compact-Scope") != "" {
					t.Errorf("dry-run received unexpected request: path=%s, model=%v, effort=%v",
						got.path, got.body["model"], got.body["reasoning_effort"])
				}
			}

			result, err := a.CompactSession(t.Context(), sess, "manual")
			if err != nil {
				t.Fatal(err)
			}
			if result.SummarySource != "llm" || result.BoundaryID == "" || !session.IsCompactBoundary(sess.GetMessages()[sess.MessageCount()-1]) {
				t.Fatalf("compact did not write an LLM boundary: source=%s id=%s", result.SummarySource, result.BoundaryID)
			}
			if result.PostTokenEstimate >= result.PreTokenEstimate {
				t.Errorf("compact token estimate = %d -> %d, want a reduction", result.PreTokenEstimate, result.PostTokenEstimate)
			}
			got := nextCompactTestRequest(t, requests)
			if got.path != tc.wantPath || got.body["model"] != tc.model {
				t.Errorf("compact request = %s model=%v, want %s model=%s", got.path, got.body["model"], tc.wantPath, tc.model)
			}
			if got.header.Get("Authorization") != "Bearer chat-test-key" || got.header.Get("X-Chat-Scope") != "chat" ||
				got.header.Get("X-Compact-Scope") != "" {
				t.Errorf("compact request headers = %v", got.header)
			}
			if wantEndpoint.PromptCacheKey == "" {
				if _, present := got.body["prompt_cache_key"]; present {
					t.Errorf("unexpected compact cache key %v", got.body["prompt_cache_key"])
				}
			} else if got.body["prompt_cache_key"] != wantEndpoint.PromptCacheKey {
				t.Errorf("compact cache key = %v, want %s", got.body["prompt_cache_key"], wantEndpoint.PromptCacheKey)
			}
			wantEffort := wantEndpoint.ReasoningEffort
			if wantEffort == "auto" {
				wantEffort = ""
			}
			if wantEndpoint.Protocol == "responses" {
				reasoning, _ := got.body["reasoning"].(map[string]any)
				summary, _ := reasoning["summary"].(string)
				effort, _ := reasoning["effort"].(string)
				if effort != wantEffort || summary != wantEndpoint.ReasoningSummary || got.body["reasoning_effort"] != nil {
					t.Errorf("compact Responses reasoning = %v, top-level effort = %v", reasoning, got.body["reasoning_effort"])
				}
			} else {
				effort, _ := got.body["reasoning_effort"].(string)
				if effort != wantEffort || got.body["reasoning"] != nil {
					t.Errorf("compact Chat Completions effort = %v, reasoning = %v", got.body["reasoning_effort"], got.body["reasoning"])
				}
			}
			if tc.migrateLegacy && !tc.setThroughManager {
				return
			}

			chatSnapshot := a.providerSnapshotForProfile(a.baseProviderSnapshot(), RequestProfileChat)
			if _, err := chatSnapshot.provider.Chat(t.Context(), []provider.Message{{Role: "user", Content: "ordinary chat"}}); err != nil {
				t.Fatal(err)
			}
			got = nextCompactTestRequest(t, requests)
			if got.path != "/chat/v1/responses" || got.body["model"] != chatModel ||
				got.header.Get("Authorization") != "Bearer chat-test-key" || got.header.Get("X-Chat-Scope") != "chat" ||
				got.body["prompt_cache_key"] != "chat-test-cache" {
				t.Errorf("ordinary chat request after compact = %+v", got)
			}
		})
	}
}

func loadCompactEndpointSetThroughManager(t *testing.T, mgr *config.Manager, chatModel, compactModel string, chatEndpoint, compactEndpoint config.ModelEndpointConfig) *config.Config {
	t.Helper()
	const ref = "chat-test"
	store, err := credentials.NewStore(mgr.HomeDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.Put(t.Context(), ref, "llm_api_key", "chat", chatEndpoint.APIKey); err != nil {
		t.Fatal(err)
	}
	chatEndpoint.CredentialRef = ref
	chatEndpoint.APIKey = ""
	cfg := mgr.Get()
	cfg.Models.Active = map[config.ModelKind]string{config.ModelKindChat: chatModel}
	cfg.Models.Endpoints = map[config.ModelKind]config.ModelEndpointConfig{config.ModelKindChat: chatEndpoint}
	mgr.SetConfig(cfg)
	if err := mgr.Save(); err != nil {
		t.Fatal(err)
	}
	if err := mgr.Load(); err != nil {
		t.Fatal(err)
	}
	cfg = setCompactTestOptions(t, mgr, compactModel, compactEndpoint)
	endpoint := cfg.ModelEndpoint(config.ModelKindCompact)
	if endpoint.Provider != "openai" || endpoint.APIBase != "" || endpoint.CredentialRef != "" || endpoint.APIKey != "" {
		t.Fatal("fixture did not retain the default compact provider from normalization")
	}
	return cfg
}

func setCompactTestOptions(t *testing.T, mgr *config.Manager, compactModel string, compactEndpoint config.ModelEndpointConfig) *config.Config {
	t.Helper()
	for _, setting := range []struct{ key, value string }{
		{"models.active.compact", compactModel},
		{"models.endpoints.compact.protocol", compactEndpoint.Protocol},
		{"models.endpoints.compact.reasoning_effort", compactEndpoint.ReasoningEffort},
		{"models.endpoints.compact.credential_ref", compactEndpoint.CredentialRef},
	} {
		if setting.value != "" {
			if err := mgr.Set(setting.key, setting.value); err != nil {
				t.Fatal(err)
			}
		}
	}
	for name, value := range compactEndpoint.ExtraHeaders {
		if err := mgr.Set("models.endpoints.compact.extra_headers."+name, value); err != nil {
			t.Fatal(err)
		}
	}
	if err := mgr.Save(); err != nil {
		t.Fatal(err)
	}
	if err := mgr.Load(); err != nil {
		t.Fatal(err)
	}
	return mgr.Get()
}

func loadMigratedModelOnlyCompact(t *testing.T, mgr *config.Manager, chatModel, compactModel string, chatEndpoint config.ModelEndpointConfig) *config.Config {
	t.Helper()
	oldServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("compact request reached the previous chat host")
		w.WriteHeader(http.StatusBadRequest)
	}))
	t.Cleanup(oldServer.Close)
	const oldKey = "previous-chat-test-key"
	oldBase := oldServer.URL + "/old/v1"
	cfg := mgr.Get()
	cfg.LlmProvider.Name = chatEndpoint.Provider
	cfg.LlmProvider.Model = chatModel
	cfg.LlmProvider.BaseURL = oldBase
	cfg.LlmProvider.APIKey = oldKey
	cfg.LlmProvider.Protocol = "chat_completions"
	cfg.Context.CompactModel = compactModel
	mgr.SetConfig(cfg)
	if err := mgr.Save(); err != nil {
		t.Fatal(err)
	}
	cfg = mgr.Get()
	if err := cfg.SetModelSelection(config.ModelKindChat, chatModel, chatEndpoint); err != nil {
		t.Fatal(err)
	}
	mgr.SetConfig(cfg)
	if err := mgr.Save(); err != nil {
		t.Fatal(err)
	}
	if err := mgr.Load(); err != nil {
		t.Fatal(err)
	}
	cfg = mgr.Get()
	migrated := cfg.ModelEndpoint(config.ModelKindCompact)
	if migrated.APIBase != oldBase || migrated.APIKey != oldKey {
		t.Fatal("fixture did not preserve the migrated endpoint record")
	}
	return cfg
}

type compactTestRequest struct {
	path   string
	header http.Header
	body   map[string]any
}

func nextCompactTestRequest(t *testing.T, requests <-chan compactTestRequest) compactTestRequest {
	t.Helper()
	select {
	case request := <-requests:
		return request
	default:
		t.Fatal("expected model request")
		return compactTestRequest{}
	}
}

func TestCompactLegacySameModelReusesTurnProvider(t *testing.T) {
	for _, modernChat := range []bool{false, true} {
		t.Run(fmt.Sprintf("models.endpoints.chat=%t", modernChat), func(t *testing.T) {
			mgr, err := config.NewManagerWithDir(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			cfg := mgr.Get()
			cfg.Context.CompactModel = "same-model"
			if modernChat {
				cfg.Models.Active = map[config.ModelKind]string{config.ModelKindChat: "same-model"}
				cfg.Models.Endpoints = map[config.ModelKind]config.ModelEndpointConfig{
					config.ModelKindChat: {Provider: "openai-compatible", APIBase: "https://chat.test/v1"},
				}
			} else {
				cfg.LlmProvider.Model = "same-model"
				cfg.LlmProvider.BaseURL = "https://chat.test/v1"
			}
			cfg, err = config.Normalized(cfg)
			if err != nil {
				t.Fatal(err)
			}
			mgr.SetConfig(cfg)

			a := &Agent{cfg: mgr, registry: provider.NewRegistry()}
			turn := providerSnapshot{provider: &staticChatProvider{name: cfg.Provider}, model: cfg.Model, apiBase: cfg.APIBase}
			if got := a.resolveCompactProvider(turn); got.provider != turn.provider {
				t.Fatal("model-only compact replaced the same-model turn provider")
			}
		})
	}
}

func TestCompactLegacyModelUsesInjectedFactory(t *testing.T) {
	for _, name := range []string{"injected", "openai", "openai-compatible"} {
		t.Run(name, func(t *testing.T) {
			mgr, err := config.NewManagerWithDir(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			cfg := mgr.Get()
			cfg.LlmProvider.Name = name
			cfg.LlmProvider.Model = "chat"
			cfg.Context.CompactModel = "compact"
			cfg, err = config.Normalized(cfg)
			if err != nil {
				t.Fatal(err)
			}
			mgr.SetConfig(cfg)
			factoryProvider := &staticChatProvider{name: name}
			registry := provider.NewRegistry()
			factoryCalls := 0
			registry.RegisterFactory(name, func(cfg provider.Config) provider.Provider {
				factoryCalls++
				if cfg.LlmProvider.Model != "compact" {
					t.Errorf("injected factory model = %s, want compact", cfg.LlmProvider.Model)
				}
				return factoryProvider
			})
			a := &Agent{cfg: mgr, registry: registry}
			turn := providerSnapshot{provider: &staticChatProvider{name: name}, model: "chat"}
			if got := a.resolveCompactProvider(turn); factoryCalls != 1 || got.provider == turn.provider || got.model != "compact" {
				t.Fatal("model-only compact did not use the injected factory")
			}

			cfg.Models.Endpoints[config.ModelKindCompact] = config.ModelEndpointConfig{Provider: name, ReasoningEffort: "auto"}
			mgr.SetConfig(cfg)
			got := a.resolveCompactProvider(turn)
			if factoryCalls != 1 {
				t.Fatal("dedicated endpoint used the injected factory")
			}
			if name == "injected" && got.provider != turn.provider {
				t.Fatal("unsupported isolated provider replaced the injected turn provider")
			}
		})
	}
}

func TestCompactWithoutRegistryReusesTurnProvider(t *testing.T) {
	mgr, err := config.NewManagerWithDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg := mgr.Get()
	cfg.Models.Active = map[config.ModelKind]string{config.ModelKindCompact: "compact-model"}
	cfg.Models.Endpoints = map[config.ModelKind]config.ModelEndpointConfig{
		config.ModelKindCompact: {Protocol: "chat_completions", ReasoningEffort: "none"},
	}
	mgr.SetConfig(cfg)
	a := &Agent{cfg: mgr}
	turn := providerSnapshot{provider: &staticChatProvider{name: "injected"}, model: "chat-model"}
	if got := a.resolveCompactProvider(turn); got.provider != turn.provider || got.model != turn.model {
		t.Fatal("compact overrides replaced the injected provider without a registry")
	}
}

func TestCompactEndpointTimeoutLimitsSummaryCall(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	requestStarted := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case requestStarted <- struct{}{}:
		default:
		}
		select {
		case <-r.Context().Done():
		case <-ctx.Done():
		}
	}))
	defer server.Close()

	mgr, err := config.NewManagerWithDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg := mgr.Get()
	cfg.Models.Active = map[config.ModelKind]string{config.ModelKindCompact: "same-model"}
	cfg.Models.Endpoints = map[config.ModelKind]config.ModelEndpointConfig{
		config.ModelKindChat:    {Provider: "openai", APIBase: server.URL},
		config.ModelKindCompact: {TimeoutSeconds: 1},
	}
	cfg, err = config.Normalized(cfg)
	if err != nil {
		t.Fatal(err)
	}
	mgr.SetConfig(cfg)
	a := &Agent{cfg: mgr, registry: provider.NewRegistry()}
	turn := providerSnapshot{provider: &staticChatProvider{name: "openai"}, model: "same-model"}
	snap := a.resolveCompactProvider(turn)
	if snap.apiBase != server.URL {
		t.Fatalf("compact API base = %q, want loopback fixture", snap.apiBase)
	}
	_, err = a.chatCompactSummary(ctx, "compact transcript", snap, CompactSessionOptions{})
	if !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
		t.Fatalf("summary error = %v, parent error = %v, want endpoint deadline only", err, ctx.Err())
	}
	select {
	case <-requestStarted:
	default:
		t.Fatal("summary did not reach the compact endpoint")
	}
}
