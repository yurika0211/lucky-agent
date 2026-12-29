package agent

import (
	"github.com/yurika0211/luckyagent-runtime/credentials"
	"github.com/yurika0211/luckyagent-runtime/tool"
)

const neteaseMailServer = "netease-mail.netease-mail"

var neteaseMailSpecs = func() map[string]credentials.NetEaseMailTool {
	out := map[string]credentials.NetEaseMailTool{}
	for _, spec := range credentials.NetEaseMailTools() {
		out[tool.MCPToolName(neteaseMailServer, spec.Name)] = spec
	}
	return out
}()

func neteaseMailOperation(name string) string { return neteaseMailSpecs[name].Name }
func (a *Agent) neteaseMailTool(name string, installed credentials.PluginGrant) *tool.Tool {
	spec := neteaseMailSpecs[name]
	return &tool.Tool{Name: name, Description: spec.Description, Category: pluginCategory, Source: credentials.NetEaseMailPlugin + ":host-broker",
		Permission: tool.PermApprove, RequiresContext: true, Enabled: true, Parameters: spec.Parameters,
		ContextDetailedHandler: func(ex tool.ExecutionContext, args map[string]any) (tool.ToolCallResult, error) {
			return a.callNetEaseMail(name, spec.Name, installed, ex, args)
		},
		Handler: func(map[string]any) (string, error) { return "", credentials.ErrRestricted },
	}
}
func (a *Agent) callNetEaseMail(name, operation string, installed credentials.PluginGrant, ex tool.ExecutionContext, args map[string]any) (tool.ToolCallResult, error) {
	var out tool.ToolCallResult
	if err := credentials.NetEaseMailArguments(operation, args); err != nil {
		return out, err
	}
	p, verify, err := a.consumePluginApproval(name, installed, ex)
	if err != nil {
		return out, err
	}
	store, err := credentials.NewStore(p.home)
	if err != nil {
		return out, credentials.ErrRestricted
	}
	defer store.Close()
	result, err := store.NetEaseMail(ex.Context, p.grant, operation, args, verify)
	if err != nil {
		return out, err
	}
	if !verify() {
		return out, credentials.ErrRestricted
	}
	return tool.ToolCallResult{Output: string(result)}, nil
}
