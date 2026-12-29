package agent

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync/atomic"

	plugins "github.com/yurika0211/luckyagent-plugins"
	"github.com/yurika0211/luckyagent-runtime/credentials"
	"github.com/yurika0211/luckyagent-runtime/session"
	"github.com/yurika0211/luckyagent-runtime/tool"
)

const pluginStatusTool = "plugin_credential_status"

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
	return credentials.PluginGrant{Name: e.Name, Version: e.Version, Digest: e.Digest, Installed: e.InstalledAt, Scope: r.Scope, Service: r.Service, Field: r.Field, Purpose: r.Purpose, Permission: r.Permission}
}

type pluginApprovalKey struct{}
type pluginApproval struct {
	owner        *Agent
	grant        credentials.PluginGrant
	home, source string
	session      *session.Session
	used         atomic.Bool
}

func (a *Agent) pluginApprovalFor(ctx context.Context, sess *session.Session, source string, args map[string]any) (*pluginApproval, error) {
	name, _ := args["plugin"].(string)
	scope, _ := args["scope"].(string)
	if len(args) != 2 || name == "" || scope == "" || !a.lookupAllowed(ctx, sess, source, lookupFilter{kind: "managed_http"}) || !modelToolVisible(a.tools, pluginStatusTool) {
		return nil, credentials.ErrRestricted
	}
	home := a.cfg.HomeDir()
	g, err := ResolvePluginGrant(home, name)
	if err != nil || scope != g.Scope || a.currentPlugins() == nil || a.currentPlugins().grants[name] != g {
		return nil, credentials.ErrRestricted
	}
	s, err := credentials.NewStore(home)
	if err != nil {
		return nil, credentials.ErrRestricted
	}
	defer s.Close()
	pinned, err := s.PinPlugin(ctx, g)
	if err != nil {
		return nil, credentials.ErrRestricted
	}
	return &pluginApproval{owner: a, home: home, source: source, session: sess, grant: pinned}, nil
}

func (a *Agent) pluginStatus() *tool.Tool {
	return &tool.Tool{Name: pluginStatusTool, Description: "Check the status of a trusted plugin's explicitly bound read-only service. Requires user approval for this call. Never supply a credential, URL or token.", Category: pluginCategory, Permission: tool.PermApprove, RequiresContext: true, Enabled: true, Parameters: map[string]tool.Param{"plugin": {Type: "string", Required: true, Description: "Exact installed plugin name"}, "scope": {Type: "string", Required: true, Description: "Exact approved scope"}}, ContextDetailedHandler: a.callPluginStatus, Handler: func(map[string]any) (string, error) { return "", credentials.ErrRestricted }}
}
func (a *Agent) callPluginStatus(ex tool.ExecutionContext, args map[string]any) (tool.ToolCallResult, error) {
	var out tool.ToolCallResult
	if ex.Context == nil || ex.Sandbox == nil || ex.Sandbox.Restricted() {
		return out, credentials.ErrRestricted
	}
	p, _ := ex.Context.Value(pluginApprovalKey{}).(*pluginApproval)
	if p == nil || p.owner != a || p.session == nil || p.session.ID != ex.SessionID || ex.UserID != "" || p.source != ex.Source || p.home != a.cfg.HomeDir() || len(args) != 2 || args["plugin"] != p.grant.Name || args["scope"] != p.grant.Scope || !p.used.CompareAndSwap(false, true) {
		return out, credentials.ErrRestricted
	}
	verify := func() bool {
		g, err := ResolvePluginGrant(p.home, p.grant.Name)
		current := a.currentPlugins()
		return err == nil && current != nil && current.grants[g.Name] == g && p.grant.SameInstallation(g) && modelToolVisible(a.tools, pluginStatusTool) && a.lookupAllowed(ex.Context, p.session, ex.Source, lookupFilter{kind: "managed_http"})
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
func grantReason(args map[string]any) string {
	name, _ := args["plugin"].(string)
	scope, _ := args["scope"].(string)
	return "Check the bound read-only service for " + strings.TrimSpace(name) + " in scope " + scope
}
