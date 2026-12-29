package agent

import (
	"context"
	"fmt"
	toolkit "github.com/yurika0211/luckyagent-tools"
	"path/filepath"
	"sync/atomic"
	"time"

	plugins "github.com/yurika0211/luckyagent-plugins"
	"github.com/yurika0211/luckyagent-runtime/credentials"
	"github.com/yurika0211/luckyagent-runtime/session"
	"github.com/yurika0211/luckyagent-runtime/tool"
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
	mgr, err := plugins.NewManager(filepath.Join(home, "plugins"))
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
	session      *session.Session
	used         atomic.Bool
}

// Resolve only an operation installed by the host. The tool takes no
// plugin identifier, credential reference, URL or request data.
func (a *Agent) pluginApprovalFor(ctx context.Context, sess *session.Session, source, toolName string, args map[string]any) (*pluginApproval, error) {
	scope, _ := args["scope"].(string)
	principal := pluginPrincipal(ctx, source)
	run := activeBrokerRun(ctx)
	current := a.currentPlugins()
	if run == nil || principal == "" || current == nil || len(args) != 1 || scope == "" || !a.lookupAllowed(ctx, sess, source, lookupFilter{kind: "managed_http"}) || !modelToolVisible(a.tools, toolName) {
		return nil, credentials.ErrRestricted
	}
	installed, ok := current.grants[toolName]
	if !ok || scope != installed.Scope || pluginStatusName(installed.Name) != toolName {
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
	return &pluginApproval{owner: a, run: run, expires: time.Now().Add(10 * time.Minute), principal: principal, home: home, source: source, session: sess, grant: pinned}, nil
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
func (a *Agent) callPluginStatus(installed credentials.PluginGrant, ex tool.ExecutionContext, args map[string]any) (tool.ToolCallResult, error) {
	var out tool.ToolCallResult
	if ex.Context == nil || ex.Sandbox == nil || ex.Sandbox.Restricted() {
		return out, credentials.ErrRestricted
	}
	p, _ := ex.Context.Value(pluginApprovalKey{}).(*pluginApproval)
	if p == nil || p.owner != a || p.session == nil || p.session.ID != ex.SessionID || ex.UserID != "" || p.source != ex.Source || p.home != a.cfg.HomeDir() || p.run == nil || activeBrokerRun(ex.Context) != p.run || !time.Now().Before(p.expires) || p.principal != pluginPrincipal(ex.Context, ex.Source) || !p.grant.SameInstallation(installed) || len(args) != 1 || args["scope"] != p.grant.Scope || !p.used.CompareAndSwap(false, true) {
		return out, credentials.ErrRestricted
	}
	name := pluginStatusName(installed.Name)
	verify := func() bool {
		current := a.currentPlugins()
		g, err := ResolvePluginGrant(p.home, installed.Name)
		return err == nil && current != nil && current.grants[name] == installed && g == installed && activeBrokerRun(ex.Context) == p.run && time.Now().Before(p.expires) && modelToolVisible(a.tools, name) && a.lookupAllowed(ex.Context, p.session, ex.Source, lookupFilter{kind: "managed_http"})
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
