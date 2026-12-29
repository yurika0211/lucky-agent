package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"

	plugins "github.com/yurika0211/luckyagent-plugins"
	"github.com/yurika0211/luckyagent-runtime/credentials"
	"github.com/yurika0211/luckyagent-runtime/tool"
	"github.com/yurika0211/luckyagent-tools/sandbox"
)

const tencentMapServer = "tencent-map.tencent-map"

var tencentMapSpecs = func() map[string]credentials.TencentMapTool {
	out := map[string]credentials.TencentMapTool{}
	for _, spec := range credentials.TencentMapTools() {
		out[tool.MCPToolName(tencentMapServer, spec.Name)] = spec
	}
	return out
}()

func isTencentMapBrokerTool(name string) bool {
	operation := tencentMapOperation(name)
	return plugins.UsesTencentMapAPICatalog() && operation != "" && operation != credentials.TencentMapStatus
}

func tencentMapOperation(name string) string {
	return tencentMapSpecs[name].Name
}

func (a *Agent) tencentMapTool(name string, installed credentials.PluginGrant) *tool.Tool {
	spec := tencentMapSpecs[name]
	handler := func(ex tool.ExecutionContext, args map[string]any) (tool.ToolCallResult, error) {
		if spec.Name == credentials.TencentMapStatus {
			return a.tencentMapStatus(name, installed, ex, args)
		}
		return a.callTencentMap(name, spec.Name, installed, ex, args)
	}
	return &tool.Tool{
		Name: name, Description: spec.Description, Category: pluginCategory, Source: credentials.TencentMapPlugin + ":host-broker",
		Permission: tool.PermApprove, RequiresContext: true, Enabled: true, Parameters: spec.Parameters,
		ContextDetailedHandler: handler, Handler: func(map[string]any) (string, error) { return "", credentials.ErrRestricted },
	}
}

func (a *Agent) tencentMapStatus(name string, installed credentials.PluginGrant, ex tool.ExecutionContext, args map[string]any) (tool.ToolCallResult, error) {
	var out tool.ToolCallResult
	if ex.Context == nil || ex.Sandbox == nil || ex.Sandbox.Restricted() || ex.UserID != "" || len(args) != 0 || activeBrokerRun(ex.Context) == nil {
		return out, credentials.ErrRestricted
	}
	sess, ok := a.sessions.Get(ex.SessionID)
	principal := pluginPrincipal(ex.Context, ex.Source)
	home := a.cfg.HomeDir()
	if !ok || principal == "" || !a.pluginInstallationCurrent(ex.Context, sess, ex.Source, name, home, installed) {
		return out, credentials.ErrRestricted
	}
	store, err := credentials.NewStore(home)
	if err != nil {
		return out, credentials.ErrRestricted
	}
	defer store.Close()
	g := installed.ForPrincipal(principal)
	state, err := store.PluginBindingState(ex.Context, g)
	if err != nil {
		return out, credentials.ErrRestricted
	}
	bound := store.PluginBound(ex.Context, g)
	data, _ := json.Marshal(map[string]any{"state": state, "bound": bound, "service": credentials.TencentMapPlugin})
	return tool.ToolCallResult{Output: string(data)}, nil
}

func (a *Agent) callTencentMap(name, operation string, installed credentials.PluginGrant, ex tool.ExecutionContext, args map[string]any) (tool.ToolCallResult, error) {
	var out tool.ToolCallResult
	p, verify, err := a.consumePluginApproval(name, installed, ex)
	if err != nil {
		return out, err
	}
	store, err := credentials.NewStore(p.home)
	if err != nil {
		return out, credentials.ErrRestricted
	}
	defer store.Close()
	result, err := store.TencentMap(ex.Context, p.grant, operation, args, verify)
	if err != nil || !verify() {
		if err == nil {
			err = credentials.ErrRestricted
		}
		return out, err
	}
	if len(result.PNG) == 0 {
		return tool.ToolCallResult{Output: string(result.Data)}, nil
	}
	out.Output = "已获取腾讯地图 PNG。"
	if name, ok := args["saveTo"].(string); ok {
		saved, err := saveTencentMap(ex.Context, ex.Sandbox.Root, name, result.PNG)
		if err != nil {
			return tool.ToolCallResult{}, err
		}
		data, _ := json.Marshal(map[string]any{"savedTo": saved, "bytes": len(result.PNG), "contentType": "image/png"})
		out.Output = string(data)
	}
	out.Observations = []tool.Observation{{Kind: "image", MimeType: "image/png", ImageData: result.PNG}}
	return out, nil
}

func saveTencentMap(ctx context.Context, dir, name string, data []byte) (string, error) {
	if ctx.Err() != nil || !filepath.IsAbs(dir) || filepath.Base(name) != name || filepath.Ext(name) != ".png" {
		return "", credentials.ErrRestricted
	}
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil || resolved != filepath.Clean(dir) || sandbox.CheckStorage(resolved, false) != nil {
		return "", credentials.ErrRestricted
	}
	expected, err := os.Stat(resolved)
	if err != nil {
		return "", credentials.ErrRestricted
	}
	root, err := os.OpenRoot(resolved)
	if err != nil {
		return "", credentials.ErrRestricted
	}
	defer root.Close()
	got, err := root.Stat(".")
	if err != nil || !os.SameFile(expected, got) {
		return "", credentials.ErrRestricted
	}
	file, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return "", credentials.ErrRestricted
	}
	_, writeErr := file.Write(data)
	closeErr := file.Close()
	if writeErr != nil || closeErr != nil || ctx.Err() != nil {
		_ = root.Remove(name)
		return "", credentials.ErrRestricted
	}
	return filepath.Join(resolved, name), nil
}
