package agent

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"time"

	"github.com/yurika0211/luckyagent-runtime/logger"
	"github.com/yurika0211/luckyagent-runtime/mcpclient"
)

// mcpRollbackTimeout bounds the best-effort undo of a failed reconcile. The
// undo runs even when the caller's context is already done.
const mcpRollbackTimeout = 30 * time.Second

// mergePluginMCP returns the desired MCP catalog: every host server plus the
// trusted servers of generation. A host entry always wins a name collision, as
// at startup, and the colliding plugin server is skipped. contributed names the
// plugin servers that made it into merged, which is the provenance needed to
// take exactly those back out later (see Agent.hostMCPCatalog).
//
// Config reload and plugin reload must both build their reconcileMCP target
// with this helper; passing host-only servers to reconcileMCP would disconnect
// the plugin servers.
func mergePluginMCP(host mcpclient.Config, generation *pluginRuntime) (merged mcpclient.Config, contributed map[string]struct{}) {
	merged = host.Clone()
	contributed = map[string]struct{}{}
	if generation == nil {
		return merged, contributed
	}
	for id, server := range generation.mcpServers {
		if _, exists := merged.Servers[id]; exists {
			logger.Warn("plugin MCP name conflicts with host config", "server", id)
			continue
		}
		if merged.Servers == nil {
			merged.Servers = map[string]mcpclient.ServerConfig{}
		}
		merged.Servers[id] = server
		contributed[id] = struct{}{}
	}
	return merged, contributed
}

// reconcileMCP applies a catalog with the methods published in runtime v0.3.14.
// Unchanged servers are not dialed. Connect keeps the last good session for
// that name. The result is all or nothing: when any connect or disconnect
// fails, what this call connected is disconnected, what it disconnected or
// replaced is reconnected with its previous configuration (best effort), and
// the previous catalog is restored. The error then describes the first failure
// and any rollback failure.
func reconcileMCP(ctx context.Context, m *mcpclient.Manager, next mcpclient.Config) error {
	if m == nil {
		return nil
	}
	next = next.Clone()
	if err := next.Validate(); err != nil {
		return err
	}
	previous := m.Configured()
	connect, disconnect := mcpDiff(previous.Servers, next.Servers)
	sort.Strings(connect)
	sort.Strings(disconnect)
	if err := m.Configure(next); err != nil {
		return err
	}
	// Connect first: a failed dial then leaves nothing to undo for the
	// servers that were going away.
	var applied []string
	fail := func(cause error) error {
		if rollbackErr := rollbackMCP(ctx, m, previous, applied); rollbackErr != nil {
			return errors.Join(cause, fmt.Errorf("MCP rollback incomplete: %w", rollbackErr))
		}
		return cause
	}
	for _, name := range connect {
		if err := m.Connect(ctx, name, next.Servers[name]); err != nil {
			return fail(err)
		}
		applied = append(applied, name)
	}
	for _, name := range disconnect {
		applied = append(applied, name)
		if err := m.Disconnect(ctx, name); err != nil {
			return fail(err)
		}
	}
	return nil
}

// rollbackMCP returns the touched servers to their state under previous and
// restores the previous catalog. It always runs to completion on its own
// bounded context.
func rollbackMCP(ctx context.Context, m *mcpclient.Manager, previous mcpclient.Config, touched []string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), mcpRollbackTimeout)
	defer cancel()
	var errs []error
	for i := len(touched) - 1; i >= 0; i-- {
		name := touched[i]
		if old, ok := previous.Servers[name]; ok && !old.Disabled {
			if err := m.Connect(ctx, name, old); err != nil {
				errs = append(errs, err)
			}
			continue
		}
		if err := m.Disconnect(ctx, name); err != nil {
			errs = append(errs, err)
		}
	}
	if err := m.Configure(previous); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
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
