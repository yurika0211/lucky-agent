package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	plugins "github.com/yurika0211/luckyagent-plugins"
	"github.com/yurika0211/luckyagent-runtime/config"
	"github.com/yurika0211/luckyagent-runtime/credentials"
	"github.com/yurika0211/luckyagent-runtime/hook"
	"github.com/yurika0211/luckyagent-runtime/logger"
	"github.com/yurika0211/luckyagent-runtime/mcpclient"
	"github.com/yurika0211/luckyagent-runtime/tool"
	"gopkg.in/yaml.v3"
)

const pluginCategory tool.Category = "plugin"

type pluginContextKey struct{}

// pluginRuntime is one verified installation generation. A reload publishes a
// different pointer and does not mutate this one (except mcpContributed, see
// below).
//
// What a generation pin guarantees: a turn that enters through
// RunLoopWithSessionInput carries the generation it started with in its
// context, and plugin_agent resolves its instruction preset from that pointer,
// not from whatever was published since. It does not isolate everything else:
// the shared tool registry, native hooks and MCP connections are replaced
// globally on reload, so a running turn can lose a removed plugin's tools,
// hooks or MCP servers, and entry points other than RunLoopWithSessionInput
// read the current generation.
type pluginRuntime struct {
	grants   map[string]credentials.PluginGrant
	bundles  []*plugins.Bundle
	commands map[string]plugins.Prompt
	agents   map[string]plugins.Prompt
	trusted  map[string]bool
	skills   []*tool.SkillInfo
	digest   string
	// mcpServers holds this generation's trusted MCP servers by resource name.
	mcpServers map[string]mcpclient.ServerConfig
	// mcpContributed names the entries of mcpServers that were actually put
	// into the live MCP catalog (a host entry with the same name wins and is
	// not listed). Guarded by Agent.pluginMu; written once the catalog has been
	// applied.
	mcpContributed map[string]struct{}
}

func newPluginRuntime() *pluginRuntime {
	return &pluginRuntime{grants: map[string]credentials.PluginGrant{}, commands: map[string]plugins.Prompt{}, agents: map[string]plugins.Prompt{}, trusted: map[string]bool{}, mcpServers: map[string]mcpclient.ServerConfig{}}
}

func (a *Agent) currentPlugins() *pluginRuntime {
	if a == nil {
		return nil
	}
	a.pluginMu.RLock()
	defer a.pluginMu.RUnlock()
	return a.plugins
}

func (a *Agent) pluginsFrom(ctx context.Context) *pluginRuntime {
	if ctx != nil {
		if pinned, ok := ctx.Value(pluginContextKey{}).(*pluginRuntime); ok {
			return pinned
		}
	}
	return a.currentPlugins()
}

func withPluginGeneration(ctx context.Context, generation *pluginRuntime) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, pluginContextKey{}, generation)
}

func (a *Agent) preparePlugins() error {
	if a == nil || a.cfg == nil {
		return nil
	}
	root := filepath.Join(a.cfg.HomeDir(), "plugins")
	// Binding injected dependencies must not create runtime files. A normal
	// installation already has both directories; an absent root means no plugins.
	a.pluginMu.Lock()
	a.plugins = newPluginRuntime()
	a.pluginMu.Unlock()
	if _, err := os.Lstat(root); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	for _, dir := range []string{root, filepath.Join(root, "bundles")} {
		info, err := os.Lstat(dir)
		if err != nil {
			return fmt.Errorf("read plugin directory: %w", err)
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("plugin directory must be a real directory: %s", dir)
		}
	}
	next, err := a.loadPluginGeneration()
	if err != nil {
		return err
	}
	a.pluginMu.Lock()
	a.plugins = next
	a.pluginMu.Unlock()
	a.skillMu.Lock()
	a.pluginSkills = next.skills
	a.skillMu.Unlock()
	return nil
}

// pluginReloadTimeout bounds one reload, including MCP dials.
const pluginReloadTimeout = time.Minute

// ReloadPlugins builds the next generation from the installation index.
// Validation or publication failure leaves the current generation in place.
// Trust is read from the index entry for that digest and is never copied
// from the previous generation. A broken or tampered plugin is quarantined
// (logged and skipped), as at startup.
func (a *Agent) ReloadPlugins() error {
	return a.ReloadPluginsContext(context.Background())
}

// ReloadPluginsContext is ReloadPlugins bound to ctx. The reload is also tied
// to the Agent lifetime and bounded by pluginReloadTimeout: Close cancels it
// and waits for it to leave. Reloads are serialized.
func (a *Agent) ReloadPluginsContext(ctx context.Context) error {
	if a == nil || a.cfg == nil {
		return nil
	}
	a.ensureLifecycle()
	ctx, done, err := a.lifecycle.Admit(ctx)
	if err != nil {
		return err
	}
	defer done()
	ctx, cancel := context.WithTimeout(ctx, pluginReloadTimeout)
	defer cancel()
	a.resources.pluginReload.Lock()
	defer a.resources.pluginReload.Unlock()
	next, err := a.loadPluginGeneration()
	if err != nil {
		return err
	}
	return a.publishPluginGeneration(ctx, next)
}

func (a *Agent) loadPluginGeneration() (*pluginRuntime, error) {
	root := filepath.Join(a.cfg.HomeDir(), "plugins")
	if _, err := os.Lstat(root); os.IsNotExist(err) {
		return newPluginRuntime(), nil
	} else if err != nil {
		return nil, err
	}
	// The fingerprint is taken before reading so a change that lands while
	// loading is still seen as newer than this generation by the watcher.
	runtime := newPluginRuntime()
	runtime.digest = hostPluginFingerprint(a.cfg.HomeDir())
	mgr, err := plugins.OpenHostManager(a.cfg.HomeDir())
	if err != nil {
		return nil, err
	}
	installed, err := mgr.List()
	if err != nil {
		return nil, err
	}
	var skills []*tool.SkillInfo
	for _, item := range installed {
		if !item.Entry.Enabled {
			continue
		}
		if item.Error != "" || item.Bundle == nil {
			// A tampered or unreadable package must not take the runtime down
			// or block other plugins; it simply is not part of this generation.
			logger.Warn("plugin quarantined", "plugin", item.Entry.Name, "error", item.Error)
			continue
		}
		bundle := item.Bundle
		if err := validatePluginPrompts(bundle); err != nil {
			return nil, err
		}
		runtime.bundles = append(runtime.bundles, bundle)
		runtime.trusted[bundle.Manifest.Name] = item.Entry.Trusted
		for _, p := range bundle.Commands {
			runtime.commands[bundle.Manifest.Name+":"+p.Name] = p
		}
		for _, p := range bundle.Agents {
			runtime.agents[bundle.Manifest.Name+":"+p.Name] = p
		}
		for _, p := range bundle.Skills {
			info, loadErr := tool.NewSkillLoader(bundle.Root).WithCLIInspect(false, 0).Load(p.Path)
			if loadErr != nil {
				return nil, fmt.Errorf("plugin %s skill %s: %w", bundle.Manifest.Name, p.Name, loadErr)
			}
			info.Name = bundle.Manifest.Name + ":" + p.Name
			info.Aliases = nil
			if !item.Entry.Trusted {
				info.Tools = nil
			}
			skills = append(skills, info)
		}
		if item.Entry.Trusted {
			if bundle.Manifest.Credential != nil {
				grant := installedGrant(item)
				if grant.IsGoogleOAuth() {
					for name, spec := range googleManagedTools {
						if spec.plugin == grant.Name {
							runtime.grants[name] = grant
						}
					}
				} else if grant.IsTencentMap() {
					for name := range tencentMapSpecs {
						runtime.grants[name] = grant
					}
				} else if grant.IsNetEaseMail() {
					for name := range neteaseMailSpecs {
						runtime.grants[name] = grant
					}
				} else {
					runtime.grants[pluginStatusName(item.Entry.Name)] = grant
				}
			}
			for name, server := range bundle.MCPServers {
				// A bundle is not an authority to select an arbitrary host secret.
				// Host-configured HTTP MCP remains separate from plugin contributions.
				if server.CredentialRef != "" {
					continue
				}
				runtime.mcpServers[pluginResourceName(bundle.Manifest.Name+"."+name)] = mcpclient.ServerConfig{Transport: server.Transport, URL: server.URL, Command: server.Command, Args: server.Args, Env: server.Env, CWD: server.CWD, CredentialRef: server.CredentialRef, TimeoutSeconds: server.TimeoutSeconds, Disabled: server.Disabled}
			}
		}
	}
	runtime.skills = skills
	return runtime, nil
}

// publishPluginGeneration makes next the live generation. The MCP catalog is
// applied first and atomically (see reconcileMCP): when it fails nothing is
// published, so the catalog and the connected set cannot diverge. A later
// failure to publish the tools restores the previous generation, hooks, tools
// and MCP catalog.
func (a *Agent) publishPluginGeneration(ctx context.Context, next *pluginRuntime) error {
	if next == nil {
		next = newPluginRuntime()
	}
	previous := a.currentPlugins()
	var catalogBefore mcpclient.Config
	if a.mcpClient != nil {
		catalogBefore = a.mcpClient.Configured()
		desired, contributed := mergePluginMCP(a.hostMCPCatalog(catalogBefore, previous), next)
		if err := reconcileMCP(ctx, a.mcpClient, desired); err != nil {
			return fmt.Errorf("plugin MCP reload: %w", err)
		}
		a.recordPluginMCP(next, contributed)
	}
	a.pluginMu.Lock()
	a.plugins = next
	a.pluginMu.Unlock()
	a.skillMu.Lock()
	previousSkills := a.pluginSkills
	a.pluginSkills = next.skills
	a.skillMu.Unlock()
	if a.hooks != nil && a.cfg != nil {
		a.hooks.Reload(a.pluginHookConfig(a.cfg.Get()))
	}
	if err := a.registerPluginTools(); err != nil {
		a.pluginMu.Lock()
		a.plugins = previous
		a.pluginMu.Unlock()
		a.skillMu.Lock()
		a.pluginSkills = previousSkills
		a.skillMu.Unlock()
		if a.hooks != nil && a.cfg != nil {
			a.hooks.Reload(a.pluginHookConfig(a.cfg.Get()))
		}
		_ = a.registerPluginTools()
		if a.mcpClient != nil {
			if mcpErr := reconcileMCP(context.WithoutCancel(ctx), a.mcpClient, catalogBefore); mcpErr != nil {
				logger.Warn("plugin MCP catalog could not be restored", "error", mcpErr)
			}
		}
		return err
	}
	return nil
}

// recordPluginMCP records which of generation's MCP servers are in the live
// catalog.
func (a *Agent) recordPluginMCP(generation *pluginRuntime, contributed map[string]struct{}) {
	if generation == nil {
		return
	}
	a.pluginMu.Lock()
	generation.mcpContributed = contributed
	a.pluginMu.Unlock()
}

// hostMCPCatalog returns configured without the servers generation put there.
// Only recorded contributions are removed, so a host entry that shares a name
// with a plugin server is never touched.
func (a *Agent) hostMCPCatalog(configured mcpclient.Config, generation *pluginRuntime) mcpclient.Config {
	host := configured.Clone()
	if generation == nil {
		return host
	}
	a.pluginMu.RLock()
	defer a.pluginMu.RUnlock()
	for id := range generation.mcpContributed {
		delete(host.Servers, id)
	}
	return host
}

// configurePluginMCP merges the published generation's servers into the MCP
// manager's catalog without connecting. Used at construction.
func (a *Agent) configurePluginMCP() error {
	if a == nil || a.mcpClient == nil {
		return nil
	}
	generation := a.currentPlugins()
	merged, contributed := mergePluginMCP(a.hostMCPCatalog(a.mcpClient.Configured(), generation), generation)
	if err := a.mcpClient.Configure(merged); err != nil {
		return err
	}
	a.recordPluginMCP(generation, contributed)
	return nil
}

// Prompt metadata that changes execution policy must not silently be ignored.
// v0.1 supports inherited-model instruction presets, not foreign permission modes.
func validatePluginPrompts(bundle *plugins.Bundle) error {
	for _, p := range append(append([]plugins.Prompt(nil), bundle.Commands...), bundle.Agents...) {
		text := strings.ReplaceAll(p.Content, "\r\n", "\n")
		if !strings.HasPrefix(text, "---\n") {
			continue
		}
		end := strings.Index(text[4:], "\n---\n")
		if end < 0 {
			return fmt.Errorf("plugin %s prompt %s has unterminated frontmatter", bundle.Manifest.Name, p.Name)
		}
		var metadata map[string]any
		if err := yaml.Unmarshal([]byte(text[4:4+end]), &metadata); err != nil {
			return fmt.Errorf("plugin prompt %s: %w", p.Name, err)
		}
		for key := range metadata {
			switch key {
			case "name", "description", "argument-hint", "title", "author", "license", "tags":
			default:
				return fmt.Errorf("plugin %s prompt %s: metadata %s is not supported in v0.1", bundle.Manifest.Name, p.Name, key)
			}
		}
	}
	return nil
}

func (a *Agent) pluginHookConfig(c *config.Config) hook.Config {
	cfg := buildHookRuntimeConfig(c)
	generation := a.currentPlugins()
	if a == nil || generation == nil {
		return cfg
	}
	if !cfg.Enabled {
		cfg.PreToolUse = nil
		cfg.PostToolUse = nil
	}
	for _, b := range generation.bundles {
		if !generation.trusted[b.Manifest.Name] {
			continue
		}
		for _, h := range b.Hooks.PreToolUse {
			cfg.PreToolUse = append(cfg.PreToolUse, hook.Spec{Match: h.Match, Sources: h.Sources, Command: h.Command, Script: h.Script})
		}
		for _, h := range b.Hooks.PostToolUse {
			cfg.PostToolUse = append(cfg.PostToolUse, hook.Spec{Match: h.Match, Sources: h.Sources, Command: h.Command, Script: h.Script})
		}
		if len(b.Hooks.PreToolUse)+len(b.Hooks.PostToolUse) > 0 {
			cfg.Enabled = true
			cfg.FailClosed = true
		}
	}
	return cfg
}

func pluginResourceName(name string) string {
	if len(name) <= 64 {
		return name
	}
	digest := sha256.Sum256([]byte(name))
	return name[:47] + "_" + hex.EncodeToString(digest[:8])
}

func (a *Agent) registerPluginTools() error {
	generation := a.currentPlugins()
	if generation == nil || len(generation.bundles) == 0 {
		if a != nil && a.tools != nil {
			return a.tools.ReplaceCategory(pluginCategory, nil)
		}
		return nil
	}
	var tools []*tool.Tool
	var operations []string
	for name := range generation.grants {
		operations = append(operations, name)
	}
	sort.Strings(operations)
	for _, name := range operations {
		grant := generation.grants[name]
		if grant.IsGoogleOAuth() {
			tools = append(tools, a.googleManagedTool(name, grant))
		} else if grant.IsTencentMap() {
			tools = append(tools, a.tencentMapTool(name, grant))
		} else if grant.IsNetEaseMail() {
			tools = append(tools, a.neteaseMailTool(name, grant))
		} else {
			tools = append(tools, a.pluginStatus(grant))
		}
	}
	for _, skill := range generation.skills {
		for _, definition := range skill.Tools {
			handler, err := a.pluginSkillHandler(skill, definition)
			if err != nil {
				return err
			}
			id := strings.ReplaceAll(skill.Name, ":", "_")
			tools = append(tools, &tool.Tool{Name: pluginResourceName("plugin_" + id + "_" + definition.Name), Description: definition.Description, Category: pluginCategory, Source: skill.Name, Permission: tool.PermApprove, ContextDetailedHandler: handler, Handler: func(args map[string]any) (string, error) {
				result, err := handler(tool.ExecutionContext{Context: context.Background()}, args)
				return result.Output, err
			}, Enabled: true, Parameters: definition.Parameters, HiddenFromModel: !definition.ExposeToModel && definition.Name != "run"})
		}
	}
	tools = append(tools, &tool.Tool{Name: "plugin_info", Description: "List installed active plugins, namespaced commands and agent instruction presets.", Category: pluginCategory, Permission: tool.PermAuto, Handler: func(map[string]any) (string, error) {
		current := a.currentPlugins()
		if current == nil {
			return `{"plugins":[],"commands":[],"agents":[]}`, nil
		}
		names := make([]string, 0, len(current.bundles))
		for _, b := range current.bundles {
			names = append(names, b.Manifest.Name+"@"+b.Manifest.Version)
		}
		data, err := json.Marshal(map[string]any{"plugins": names, "commands": a.PluginCommands(), "agents": a.PluginAgents()})
		return string(data), err
	}})
	if len(generation.agents) > 0 {
		tools = append(tools, &tool.Tool{Name: "plugin_agent", Description: "Run an installed plugin's agent instruction preset in a separate child session. Inherits caller execution boundaries and host model; recursive delegation is disabled.", Category: pluginCategory, Permission: tool.PermApprove, Parameters: map[string]tool.Param{"name": {Type: "string", Required: true, Description: "Namespaced preset from plugin_info, e.g. starter:reviewer"}, "task": {Type: "string", Required: true, Description: "Concrete task; parent chat history is not copied"}}, ContextDetailedHandler: func(exec tool.ExecutionContext, args map[string]any) (tool.ToolCallResult, error) {
			name, _ := args["name"].(string)
			task, _ := args["task"].(string)
			result, err := a.runPluginAgent(exec, name, task)
			return tool.ToolCallResult{Output: result}, err
		}, Handler: func(map[string]any) (string, error) {
			return "", fmt.Errorf("plugin_agent requires a context-aware call with the parent turn policy")
		}})
	}
	modelNames := map[string]string{}
	for _, existing := range a.tools.List() {
		if existing.Category != pluginCategory {
			modelNames[tool.ToOpenAIName(existing.Name)] = existing.Name
		}
	}
	for _, candidate := range tools {
		modelName := tool.ToOpenAIName(candidate.Name)
		if previous, exists := modelNames[modelName]; exists {
			return fmt.Errorf("plugin tool %s conflicts with model tool name %s", candidate.Name, previous)
		}
		modelNames[modelName] = candidate.Name
	}
	if err := a.tools.ReplaceCategory(pluginCategory, tools); err != nil {
		return err
	}
	tool.NewSkillToolService(a.snapshotSkills()).RegisterReadTool(a.tools)
	return nil
}

func (a *Agent) PluginCommands() []string {
	return pluginNames(a.currentPlugins(), true)
}

func (a *Agent) PluginAgents() []string {
	return pluginNames(a.currentPlugins(), false)
}

func pluginNames(generation *pluginRuntime, commands bool) []string {
	var names []string
	if generation != nil {
		source := generation.agents
		if commands {
			source = generation.commands
		}
		for name := range source {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

func (a *Agent) HasPluginCommand(input string) bool {
	fields := strings.Fields(input)
	generation := a.currentPlugins()
	if generation == nil || len(fields) == 0 || !strings.HasPrefix(fields[0], "/") {
		return false
	}
	_, ok := generation.commands[strings.TrimPrefix(fields[0], "/")]
	return ok
}

func (a *Agent) expandPluginCommand(input UserTurnInput) UserTurnInput {
	input = input.Normalize()
	if !a.HasPluginCommand(input.OriginalText) {
		return input
	}
	generation := a.currentPlugins()
	fields := strings.Fields(input.OriginalText)
	name := strings.TrimPrefix(fields[0], "/")
	marker := "[Plugin command " + name + "]\n"
	if generation == nil || strings.Contains(input.RoutingText, marker) {
		return input
	}
	arguments := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(input.OriginalText), fields[0]))
	expanded := marker + plugins.ExpandCommand(generation.commands[name], arguments)
	original := strings.TrimSpace(input.OriginalText)
	if strings.Contains(input.RoutingText, original) {
		// Gateway reply context and delivery instructions surround the original
		// request. Expand only that request, preserving its enclosing context.
		input.RoutingText = strings.Replace(input.RoutingText, original, expanded, 1)
	} else {
		input.RoutingText = expanded + "\n\n[Turn context]\n" + input.RoutingText
	}
	return input.Normalize()
}

func (a *Agent) runPluginAgent(exec tool.ExecutionContext, name, task string) (string, error) {
	generation := a.pluginsFrom(exec.Context)
	if a == nil || generation == nil || a.sessions == nil {
		return "", fmt.Errorf("plugin runtime unavailable")
	}
	p, ok := generation.agents[name]
	if !ok {
		return "", fmt.Errorf("unknown plugin agent %q", name)
	}
	if strings.TrimSpace(exec.SessionID) == "" || strings.TrimSpace(task) == "" {
		return "", fmt.Errorf("plugin_agent requires a parent session and task")
	}
	policy, hasPolicy := pluginPolicyFromContext(exec.Context)
	if !hasPolicy {
		return "", fmt.Errorf("plugin_agent requires the parent turn execution policy")
	}
	parent, found := a.sessions.Get(exec.SessionID)
	if !found {
		return "", fmt.Errorf("plugin_agent parent session does not exist")
	}
	if policy.Config.SessionID != "" && policy.Config.SessionID != exec.SessionID {
		return "", fmt.Errorf("plugin_agent parent session does not match the turn policy")
	}
	role, _ := parent.AgentProfile()
	if policy.Depth >= 1 || strings.HasPrefix(role, "plugin-agent:") || strings.HasPrefix(exec.Source, "plugin-agent:") {
		return "", fmt.Errorf("recursive plugin agents are disabled")
	}
	if !exec.AutoApprove {
		return "", &tool.ApprovalRequiredError{Tool: "plugin_agent", Reason: "run a plugin agent instruction preset in a child session"}
	}
	ctx := pluginChildContext(exec.Context)
	cfg := policy.Config
	cfg.DisabledTools = append([]string(nil), policy.Config.DisabledTools...)
	cfg.Execution = nil
	cfg.Foreground = false
	cfg.Ephemeral = true
	// Approval for starting this child is one action. It must never enable
	// automatic approval for the child's subsequent tool calls.
	cfg.AutoApprove = policy.Config.AutoApprove
	cfg.emit = nil
	cfg.eventContext = nil
	if cfg.Source == "" {
		cfg.Source = exec.Source
	}
	if cfg.Sandbox == nil {
		cfg.Sandbox = exec.Sandbox
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, cfg.Timeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	child := a.sessions.NewWithTitle("plugin-agent:" + name)
	a.recordSessionOpen()
	child.SetCwd(parent.GetCwd())
	child.SetAgentProfile("plugin-agent:"+name, plugins.PromptBody(p.Content))
	cfg.SessionID = child.ID
	cfg.DisabledTools = append(cfg.DisabledTools, "plugin_agent", "subagent", "delegate_task", "delegate_parallel", "delegate_to_skill", "delegate_to_mcp", "autonomy", "collab", "cron", "create_ephemeral_credential_tool", "create_ephemeral_credential_terminal_tool")
	if a.tools != nil {
		for _, registered := range a.tools.List() {
			if registered == nil {
				continue
			}
			toolName := registered.Name
			if registered.Category == tool.CatDelegate || strings.HasPrefix(toolName, "delegate_") || strings.HasPrefix(toolName, "autonomy_") || strings.HasPrefix(toolName, "collab_") || strings.HasPrefix(toolName, "cron_") || strings.HasPrefix(toolName, "tmp_credential_") || strings.HasPrefix(toolName, "tmp_terminal_credential_") {
				cfg.DisabledTools = append(cfg.DisabledTools, toolName)
			}
		}
	}
	cfg.DisabledTools = normalizeToolNameList(cfg.DisabledTools)
	request := "[Plugin agent task]\nParent user request and constraints (remain binding):\n" + policy.UserRequest + "\n\nAssigned child task:\n" + strings.TrimSpace(task)
	input := TextUserTurnInput(request).WithScope(policy.Scope)
	ctx = withPluginCallPolicy(ctx, cfg, policy.Scope, policy.UserRequest)
	result, err := a.RunLoopWithSessionInput(ctx, child, input, cfg)
	if err != nil {
		return "", err
	}
	if result == nil {
		return "", fmt.Errorf("plugin agent returned no result")
	}
	return result.Response, nil
}
