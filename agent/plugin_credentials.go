package agent

import (
	"context"
	"fmt"
	"sync/atomic"
	"time"

	plugins "github.com/yurika0211/luckyagent-plugins"
	"github.com/yurika0211/luckyagent-runtime/credentials"
	"github.com/yurika0211/luckyagent-runtime/session"
	"github.com/yurika0211/luckyagent-runtime/tool"
	toolkit "github.com/yurika0211/luckyagent-tools"
)

const pluginStatusPrefix = "plugin_credential_status_"

func pluginStatusName(name string) string { return pluginResourceName(pluginStatusPrefix + name) }

type brokerRunKey struct{}
type brokerRun struct{ life context.Context }

func beginCredentialRun(parent context.Context) (context.Context, context.CancelFunc) {
	ctx, end := toolkit.BeginCredentialRun(parent)
	return context.WithValue(ctx, brokerRunKey{}, &brokerRun{ctx}), end
}
func activeBrokerRun(ctx context.Context) *brokerRun {
	if ctx == nil || ctx.Err() != nil {
		return nil
	}
	run, _ := ctx.Value(brokerRunKey{}).(*brokerRun)
	if run == nil || run.life.Err() != nil {
		return nil
	}
	return run
}
func pluginPrincipal(ctx context.Context, source string) string {
	p := credentialSubject(ctx)
	if source == "cli" && p == "" {
		return "local-cli"
	}
	return p
}

// ResolvePluginGrant uses the installed snapshot, never caller-supplied policy.
func ResolvePluginGrant(home, name string) (credentials.PluginGrant, error) {
	var empty credentials.PluginGrant
	mgr, err := plugins.OpenHostManager(home)
	if err != nil {
		return empty, credentials.ErrRestricted
	}
	item, err := mgr.Get(name)
	if err != nil || !item.Entry.Enabled || !item.Entry.Trusted || item.Bundle == nil || item.Bundle.Manifest.Credential == nil {
		return empty, credentials.ErrRestricted
	}
	return installedGrant(item), nil
}
func installedGrant(item plugins.Installed) credentials.PluginGrant {
	r := item.Bundle.Manifest.Credential
	e := item.Entry
	return credentials.PluginGrant{Trusted: e.Trusted, Name: e.Name, Version: e.Version, Digest: e.Digest, Installed: e.InstalledAt, Scope: r.Scope, Service: r.Service, Field: r.Field, Purpose: r.Purpose, Permission: r.Permission}
}

type pluginApprovalKey struct{}
type pluginApproval struct {
	owner        *Agent
	run          *brokerRun
	expires      time.Time
	principal    string
	grant        credentials.PluginGrant
	home, source string
	name         string
	session      *session.Session
	used         atomic.Bool
}

// Resolve the native operation only from a trusted installation.
func (a *Agent) pluginApprovalFor(ctx context.Context, sess *session.Session, source, toolName string, args map[string]any) (*pluginApproval, error) {
	principal := pluginPrincipal(ctx, source)
	run := activeBrokerRun(ctx)
	current := a.currentPlugins()
	if run == nil || principal == "" || current == nil || !modelToolVisible(a.tools, toolName) {
		return nil, credentials.ErrRestricted
	}
	installed, ok := current.grants[toolName]
	if !ok || !a.lookupAllowed(ctx, sess, source, lookupFilter{kind: pluginLookupKind(installed)}) {
		return nil, credentials.ErrRestricted
	}
	if installed.IsGoogleOAuth() {
		if err := credentials.GoogleArguments(installed, toolName, args); err != nil {
			return nil, err
		}
	} else if installed.IsTencentMap() {
		if err := credentials.TencentMapArguments(tencentMapOperation(toolName), args); err != nil {
			return nil, err
		}
	} else if installed.IsNetEaseMail() {
		if err := credentials.NetEaseMailArguments(neteaseMailOperation(toolName), args); err != nil {
			return nil, err
		}
	} else if scope, _ := args["scope"].(string); len(args) != 1 || scope != installed.Scope || pluginStatusName(installed.Name) != toolName {
		return nil, credentials.ErrRestricted
	}
	home := a.cfg.HomeDir()
	g, err := ResolvePluginGrant(home, installed.Name)
	if err != nil || g != installed {
		return nil, credentials.ErrRestricted
	}
	s, err := credentials.NewStore(home)
	if err != nil {
		return nil, credentials.ErrRestricted
	}
	defer s.Close()
	pinned, err := s.PinPlugin(ctx, g.ForPrincipal(principal))
	if err != nil {
		return nil, credentials.ErrRestricted
	}
	return &pluginApproval{owner: a, run: run, expires: time.Now().Add(10 * time.Minute), principal: principal, home: home, source: source, name: toolName, session: sess, grant: pinned}, nil
}
func (a *Agent) pluginStatus(installed credentials.PluginGrant) *tool.Tool {
	return &tool.Tool{
		Name:        pluginStatusName(installed.Name),
		Description: fmt.Sprintf("Check the approved read-only service status for installed plugin %s in scope %s. No credentials or target arguments.", installed.Name, installed.Scope),
		Category:    pluginCategory, Permission: tool.PermApprove, RequiresContext: true, Enabled: true,
		Parameters: map[string]tool.Param{"scope": {Type: "string", Required: true, Description: "Exact approved scope"}},
		ContextDetailedHandler: func(ex tool.ExecutionContext, args map[string]any) (tool.ToolCallResult, error) {
			return a.callPluginStatus(installed, ex, args)
		},
		Handler: func(map[string]any) (string, error) { return "", credentials.ErrRestricted },
	}
}
func pluginLookupKind(installed credentials.PluginGrant) string {
	if installed.IsNetEaseMail() {
		return credentials.NetEaseMailKind
	}
	return "managed_http"
}
func (a *Agent) pluginInstallationCurrent(ctx context.Context, sess *session.Session, source, name, home string, installed credentials.PluginGrant) bool {
	current := a.currentPlugins()
	if current == nil || current.grants[name] != installed || !modelToolVisible(a.tools, name) ||
		!a.lookupAllowed(ctx, sess, source, lookupFilter{kind: pluginLookupKind(installed)}) {
		return false
	}
	g, err := ResolvePluginGrant(home, installed.Name)
	return err == nil && g == installed
}

func (a *Agent) consumePluginApproval(name string, installed credentials.PluginGrant, ex tool.ExecutionContext) (*pluginApproval, func() bool, error) {
	if ex.Context == nil || ex.Sandbox == nil || ex.Sandbox.Restricted() {
		return nil, nil, credentials.ErrRestricted
	}
	p, _ := ex.Context.Value(pluginApprovalKey{}).(*pluginApproval)
	if p == nil || p.owner != a || p.session == nil || p.session.ID != ex.SessionID || ex.UserID != "" ||
		p.source != ex.Source || p.home != a.cfg.HomeDir() || p.name != name || p.run == nil ||
		activeBrokerRun(ex.Context) != p.run || !time.Now().Before(p.expires) ||
		p.principal != pluginPrincipal(ex.Context, ex.Source) || !p.grant.SameInstallation(installed) ||
		!p.used.CompareAndSwap(false, true) {
		return nil, nil, credentials.ErrRestricted
	}
	verify := func() bool {
		return activeBrokerRun(ex.Context) == p.run && time.Now().Before(p.expires) &&
			a.pluginInstallationCurrent(ex.Context, p.session, ex.Source, name, p.home, installed)
	}
	return p, verify, nil
}

func (a *Agent) callPluginStatus(installed credentials.PluginGrant, ex tool.ExecutionContext, args map[string]any) (tool.ToolCallResult, error) {
	var out tool.ToolCallResult
	scope, _ := args["scope"].(string)
	if len(args) != 1 || scope != installed.Scope {
		return out, credentials.ErrRestricted
	}
	p, verify, err := a.consumePluginApproval(pluginStatusName(installed.Name), installed, ex)
	if err != nil {
		return out, err
	}
	store, err := credentials.NewStore(p.home)
	if err != nil {
		return out, credentials.ErrRestricted
	}
	defer store.Close()
	ok, err := store.PluginStatus(ex.Context, p.grant, verify)
	if err != nil {
		return out, credentials.ErrRestricted
	}
	return tool.ToolCallResult{Output: fmt.Sprintf(`{"ok":%t}`, ok)}, nil
}
