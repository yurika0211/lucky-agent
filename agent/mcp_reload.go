package agent

import (
	"context"
	"reflect"

	"github.com/yurika0211/luckyagent-runtime/logger"
	"github.com/yurika0211/luckyagent-runtime/mcpclient"
)

// reconcileMCP applies a catalog with the methods published in runtime v0.3.14.
// Unchanged servers are not dialed. A failed dial restores the previous catalog.
// Connect keeps the last good session for that name.
func reconcileMCP(m *mcpclient.Manager, next mcpclient.Config) error {
	if m == nil {
		return nil
	}
	next = next.Clone()
	if err := next.Validate(); err != nil {
		return err
	}
	previous := m.Configured()
	connect, disconnect := mcpDiff(previous.Servers, next.Servers)
	if err := m.Configure(next); err != nil {
		return err
	}
	var first error
	for _, name := range disconnect {
		if err := m.Disconnect(context.Background(), name); err != nil && first == nil {
			first = err
		}
	}
	for _, name := range connect {
		if err := m.Connect(context.Background(), name, next.Servers[name]); err != nil && first == nil {
			first = err
		}
	}
	if first != nil {
		_ = m.Configure(previous)
		return first
	}
	return nil
}

func mcpDiff(current, next map[string]mcpclient.ServerConfig) (connect, disconnect []string) {
	for name, cfg := range current {
		updated, ok := next[name]
		if !ok || updated.Disabled {
			disconnect = append(disconnect, name)
			continue
		}
		if !reflect.DeepEqual(cfg, updated) {
			connect = append(connect, name)
		}
	}
	for name, cfg := range next {
		if _, ok := current[name]; ok || cfg.Disabled {
			continue
		}
		connect = append(connect, name)
	}
	return connect, disconnect
}

// desiredMCPCatalog is the catalog the Manager should hold after a config
// reload: the host servers from config plus the servers contributed by the
// current plugin runtime. A host server wins a name collision, as at startup.
// Plugin servers live only in Manager.Configured(), never in config.json, so
// reconciling against host config alone would disconnect them.
func (a *Agent) desiredMCPCatalog(host mcpclient.Config) mcpclient.Config {
	return a.pluginMCPConfig(host)
}

func (a *Agent) reloadMCP(host mcpclient.Config) {
	if a == nil || a.mcpClient == nil {
		return
	}
	if err := reconcileMCP(a.mcpClient, a.desiredMCPCatalog(host)); err != nil {
		logger.Warn("MCP reload kept the previous catalog", "error", err)
	}
}
