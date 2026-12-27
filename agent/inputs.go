package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/yurika0211/luckyagent-runtime/bootstrap"
	"github.com/yurika0211/luckyagent-runtime/config"
	"github.com/yurika0211/luckyagent-runtime/contextx"
	"github.com/yurika0211/luckyagent-runtime/embedder"
	"github.com/yurika0211/luckyagent-runtime/gateway"
	"github.com/yurika0211/luckyagent-runtime/hook"
	"github.com/yurika0211/luckyagent-runtime/mcpclient"
	"github.com/yurika0211/luckyagent-runtime/metrics"
	"github.com/yurika0211/luckyagent-runtime/proactive"
	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/rag"
	"github.com/yurika0211/luckyagent-runtime/sandbox"
	"github.com/yurika0211/luckyagent-runtime/session"
	"github.com/yurika0211/luckyagent-runtime/soul"
	"github.com/yurika0211/luckyagent-runtime/tool"
	"github.com/yurika0211/luckyagent-tools/autonomy"
	"github.com/yurika0211/luckyagent-tools/collab"
	"github.com/yurika0211/luckyagent-tools/computer"
	"github.com/yurika0211/luckyagent-tools/cron"
	"github.com/yurika0211/luckyagent-tools/memory"
	"github.com/yurika0211/luckyagent-tools/multimodal"
	taskstore "github.com/yurika0211/luckyagent-tools/task"
)

// Options controls core execution resources. Configuration schema and backend
// defaults remain in the runtime module; callers supply prepared components.
type Options struct {
	ContextCacheSize int
	TakeOwnership    bool
}

// Inputs supplies prepared capabilities to an Agent. Config, Provider, Sessions
// and Tools are required. All other capabilities are optional.
type Inputs struct {
	Config   *config.Manager
	Provider provider.Provider
	Sessions *session.Manager
	Tools    *tool.Registry

	ProviderRegistry *provider.Registry
	ModelCatalog     *provider.ModelCatalog
	TokenStore       *provider.TokenStore

	Soul           *soul.Soul
	Templates      *soul.TemplateManager
	Memory         memory.Runtime
	ContextWindow  *contextx.ContextWindow
	TokenEstimator *contextx.TokenEstimator

	RAG            *rag.RAGManager
	RAGPersistence *rag.Persistence
	StreamIndexer  *rag.StreamIndexer
	Embedders      *embedder.Registry

	ToolServices   *tool.Services
	ToolGateway    *tool.Gateway
	Delegate       *tool.DelegateManager
	Metrics        *metrics.Metrics
	MediaProcessor *multimodal.Processor
	MCP            *mcpclient.Manager
	Gateway        *gateway.GatewayManager
	Sandbox        *sandbox.Manager

	Tasks            taskstore.Store
	CollabRegistry   *collab.Registry
	CollabManager    *collab.DelegateManager
	ProactiveStore   *proactive.Store
	ProactiveRuntime *proactive.RuntimeService
	Cron             *cron.Engine
	CronStore        *cron.Store
	CronResults      *cron.ResultStore
	Autonomy         *autonomy.AutonomyKit
	Computer         *computer.Manager

	// CloseResources releases the supplied resources when ownership is transferred.
	// Required when Options.TakeOwnership is true. The caller keeps ownership
	// on construction failure and whenever TakeOwnership is false.
	CloseResources func() error
}

func validateInputs(in *Inputs) error {
	if in == nil {
		return fmt.Errorf("agent components are required")
	}
	checks := []struct {
		name    string
		missing bool
	}{
		{"configuration", in.Config == nil},
		{"provider", in.Provider == nil},
		{"sessions", in.Sessions == nil},
		{"tools", in.Tools == nil},
	}
	for _, check := range checks {
		if check.missing {
			return fmt.Errorf("agent dependency %s is required", check.name)
		}
	}
	return nil
}

// NewWithInputs binds prepared capabilities without opening backends or
// starting background services. Ownership transfers only on success.
func NewWithInputs(opts Options, in *Inputs) (*Agent, error) {
	if err := validateInputs(in); err != nil {
		return nil, err
	}
	if opts.TakeOwnership && in.CloseResources == nil {
		return nil, fmt.Errorf("agent dependency CloseResources is required when taking ownership")
	}
	c := in.Config.Get()
	cacheSize := opts.ContextCacheSize
	if cacheSize <= 0 {
		cacheSize = 64
	}
	local := embeddingFromEnv()
	store := withSemanticMemory(in.Memory.Store, local)
	retrieval, _ := store.(*semanticMemory)
	resources := &RuntimeResources{
		localEmbedding:   local,
		noteRetrieval:    retrieval,
		Config:           in.Config,
		Provider:         in.Provider,
		ProviderRegistry: in.ProviderRegistry,
		ModelCatalog:     in.ModelCatalog,
		TokenStore:       in.TokenStore,
		Soul:             in.Soul,
		Templates:        in.Templates,
		Memory:           wrapRecallTimeout(capMemoryStore(store, DefaultMaxMemoryNoteBytes), DefaultMemoryRecallTimeout),
		ShortTerms:       in.Memory.ShortTerm,
		MidTerm:          in.Memory.Summaries,
		Sessions:         in.Sessions,
		Tools:            in.Tools,
		ToolServices:     in.ToolServices,
		ToolGateway:      in.ToolGateway,
		Delegate:         in.Delegate,
		Hooks:            hook.NewRunner(buildHookRuntimeConfig(c)),
		Gateway:          in.Gateway,
		MCP:              in.MCP,
		ContextWindow:    in.ContextWindow,
		TokenEstimator:   in.TokenEstimator,
		RAG:              in.RAG,
		RAGPersistence:   in.RAGPersistence,
		StreamIndexer:    in.StreamIndexer,
		Embedders:        in.Embedders,
		CollabRegistry:   in.CollabRegistry,
		CollabManager:    in.CollabManager,
		Metrics:          in.Metrics,
		MediaProcessor:   in.MediaProcessor,
		Tasks:            in.Tasks,
		ProactiveStore:   in.ProactiveStore,
		ProactiveRuntime: in.ProactiveRuntime,
		Cron:             in.Cron,
		CronStore:        in.CronStore,
		CronResults:      in.CronResults,
		Autonomy:         in.Autonomy,
		Computer:         in.Computer,
		Sandbox:          in.Sandbox,
	}
	if resources.ToolGateway == nil {
		resources.ToolGateway = tool.NewGateway(resources.Tools)
	}
	if resources.ContextWindow == nil {
		resources.ContextWindow = contextx.NewContextWindow(contextx.WindowConfig{
			MaxTokens: bootstrap.ContextTokensFor(c), ReservedTokens: bootstrap.ReservedTokensFor(c), Strategy: contextx.TrimLowPriority,
		})
	}
	if resources.TokenEstimator == nil {
		resources.TokenEstimator = contextx.NewTokenEstimator(resources.ContextWindow.Config().MaxTokens)
	}
	if resources.Metrics == nil {
		resources.Metrics = metrics.NewMetrics()
	}
	if opts.TakeOwnership {
		resources.AddReleaseHook(in.CloseResources)
	}

	if local != nil {
		resources.prependReleaseHook(local.close)
	}
	a := &Agent{
		resources:            resources,
		cfg:                  resources.Config,           // compat-copy
		mcpClient:            resources.MCP,              // compat-copy
		soul:                 resources.Soul,             // compat-copy
		tmplMgr:              resources.Templates,        // compat-copy
		provider:             resources.Provider,         // compat-copy
		registry:             resources.ProviderRegistry, // compat-copy
		catalog:              resources.ModelCatalog,     // compat-copy
		tokenStore:           resources.TokenStore,       // compat-copy
		memory:               resources.Memory,           // compat-copy
		shortTerms:           resources.ShortTerms,       // compat-copy
		midTerm:              resources.MidTerm,          // compat-copy
		sessions:             resources.Sessions,         // compat-copy
		tools:                resources.Tools,            // compat-copy
		toolServices:         resources.ToolServices,     // compat-copy
		gateway:              resources.ToolGateway,      // compat-copy
		hitl:                 newHITLGate(),
		hooks:                resources.Hooks,          // compat-copy
		msgGateway:           resources.Gateway,        // compat-copy
		delegate:             resources.Delegate,       // compat-copy
		contextWin:           resources.ContextWindow,  // compat-copy
		contextEst:           resources.TokenEstimator, // compat-copy
		ragManager:           resources.RAG,            // compat-copy
		ragPersist:           resources.RAGPersistence, // compat-copy
		streamIndexer:        resources.StreamIndexer,  // compat-copy
		embedderReg:          resources.Embedders,      // compat-copy
		collabReg:            resources.CollabRegistry, // compat-copy
		collabMgr:            resources.CollabManager,  // compat-copy
		metrics:              resources.Metrics,        // compat-copy
		toolMetrics:          newToolDurationMetrics(),
		proactiveStore:       resources.ProactiveStore,   // compat-copy
		proactiveRuntime:     resources.ProactiveRuntime, // compat-copy
		cronEngine:           resources.Cron,             // compat-copy
		cronStore:            resources.CronStore,        // compat-copy
		cronResults:          resources.CronResults,      // compat-copy
		cronResultExecutions: make(map[string]string),
		cronResultPayloads:   make(map[string]cronNotificationPayload),
		autonomy:             resources.Autonomy, // compat-copy
		computerMgr:          resources.Computer, // compat-copy
		sandbox:              resources.Sandbox,  // compat-copy
		contextCache:         newContextMessageCache(cacheSize),
		mediaProcessor:       resources.MediaProcessor, // compat-copy
		taskStore:            resources.Tasks,          // compat-copy
		autoCompactFailures:  make(map[string]int),
		activeModel:          c.Model,
		activeAPIBase:        c.APIBase,
	}

	if err := a.preparePlugins(); err != nil {
		return nil, fmt.Errorf("prepare plugins: %w", err)
	}
	a.hooks.Reload(a.pluginHookConfig(c))
	if err := a.configurePluginMCP(); err != nil {
		return nil, fmt.Errorf("configure plugin MCP: %w", err)
	}

	if a.toolServices != nil {
		if backend, ok := a.memory.(memory.ToolBackend); ok {
			a.toolServices.Memory = tool.NewMemoryToolService(backend)
		}
	}
	a.bindOptionalToolServices()
	a.registerContextHistoryTool()
	a.registerCredentialLookup()
	a.registerPresentUITool()
	a.registerStoryModeTool()
	if err := a.registerPluginTools(); err != nil {
		return nil, fmt.Errorf("register plugin tools: %w", err)
	}

	a.bindOptionalExecutionServices()
	a.recaps = newRecapService()
	a.lifecycle = newResourceOwner(a.releaseOwnedResources)
	sessions := a.sessions
	home := ""
	if a.cfg != nil {
		home = a.cfg.HomeDir()
	}
	a.lifecycle.persist = func(ctx context.Context) error {
		return flushCloseState(ctx, sessions, home)
	}

	return a, nil
}

// flushCloseState writes the session store, then reopens each foreground
// queue file and flushes it. The queue file holds the checkpoint and the
// operation ledger. Reopen does not claim a task and does not mark a
// cancelled task Done.
func flushCloseState(ctx context.Context, sessions *session.Manager, home string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if sessions != nil {
		if err := sessions.SaveAll(); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	dir := filepath.Join(home, "runtime", "foreground")
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) || home == "" {
			return nil
		}
		return fmt.Errorf("read foreground queue dir: %w", err)
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		q := autonomy.NewTaskQueue(8)
		if _, err := q.EnablePersistence(filepath.Join(dir, entry.Name())); err != nil {
			return fmt.Errorf("foreground queue %s: %w", entry.Name(), err)
		}
		if err := q.Persist(); err != nil {
			return fmt.Errorf("foreground queue %s: %w", entry.Name(), err)
		}
	}
	return nil
}
