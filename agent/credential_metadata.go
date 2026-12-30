package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"

	"github.com/yurika0211/luckyagent-runtime/credentials"
	"github.com/yurika0211/luckyagent-runtime/session"
	"github.com/yurika0211/luckyagent-runtime/tool"
)

const metadataTool = "credential_find"
const terminalFactory = "create_ephemeral_credential_terminal_tool"
const httpFactory = "create_ephemeral_credential_tool"

var errMetadataDenied = errors.New("credential metadata lookup unavailable for this session or scope")

type metadataKey struct{}
type lookupFilter struct{ query, scope, kind string }
type lookupApproval struct {
	owner        *Agent
	session      *session.Session
	source, home string
	filter       lookupFilter
	used         atomic.Bool
}

func parseLookup(args map[string]any) (lookupFilter, error) {
	for k, v := range args {
		if _, ok := v.(string); !ok || (k != "query" && k != "scope" && k != "kind") {
			return lookupFilter{}, errMetadataDenied
		}
	}
	q, _ := args["query"].(string)
	scope, _ := args["scope"].(string)
	kind, _ := args["kind"].(string)
	if kind == "" {
		kind = "generic"
	}
	q, scope, err := credentials.MetadataQuery(q, scope, kind)
	if err != nil {
		return lookupFilter{}, errors.New("use a short non-secret task description and an exact scope; no wildcards")
	}
	return lookupFilter{q, scope, kind}, nil
}

// Legacy credentials belong to the host vault, with no sender ACL. Only
// allow first-party interactive sessions with an explicit per-call decision.
// Do not infer ownership from an arbitrary channel ID or model argument.
func (a *Agent) lookupAllowed(ctx context.Context, sess *session.Session, source string, f lookupFilter) bool {
	if a == nil || a.sessions == nil || a.cfg == nil || sess == nil || sess.ID == "" || ctx == nil || ctx.Err() != nil || !validCredentialPrincipal(ctx) {
		return false
	}
	switch source {
	case "cli", "http", "ws", "websocket":
	default:
		return false
	}
	current, ok := a.sessions.Get(sess.ID)
	if !ok || current != sess {
		return false
	}
	factory := terminalFactory
	if f.kind == "managed_http" {
		factory = httpFactory
	} else if f.kind == credentials.NetEaseMailKind {
		factory = metadataTool
	}
	if !modelToolVisible(a.tools, metadataTool) || !modelToolVisible(a.tools, factory) {
		return false
	}
	if p, ok := pluginPolicyFromContext(ctx); ok {
		scope := p.Scope.Normalize()
		if p.Depth != 0 || (p.Config.Source != "" && p.Config.Source != source) || scope.IsGroup() || scope.SenderID != "" || scope.ChatID != "" || (scope.Platform != "" && scope.Platform != source) || (p.Config.SessionID != "" && p.Config.SessionID != sess.ID) {
			return false
		}
		for _, name := range []string{metadataTool, factory} {
			if toolNameInSet(makeToolNameSet(p.Config.DisabledTools), name) || p.Config.RestrictTools && !toolNameInSet(makeToolNameSet(p.Config.AllowedTools), name) {
				return false
			}
		}
	}
	return true
}

func (a *Agent) registerCredentialLookup() {
	if _, exists := a.tools.Get(metadataTool); exists {
		return
	}
	if !modelToolVisible(a.tools, terminalFactory) && !modelToolVisible(a.tools, httpFactory) {
		return
	}
	if factory, ok := a.tools.Get(terminalFactory); ok && factory.Category == tool.CatBuiltin && modelToolVisible(a.tools, terminalFactory) {
		wrapped := *factory
		wrapped.Description += " For unknown or failed references, discover the approved credential lookup by task keyword first. Never guess a reference or inspect credential storage."
		a.tools.Register(&wrapped)
	}
	a.tools.Register(&tool.Tool{Name: metadataTool, Category: tool.CatBuiltin, Source: "builtin", Permission: tool.PermApprove,
		Description: "Find a saved credential_ref before privileged terminal or authenticated HTTP work, or after a missing ref. One approved metadata lookup only. Never guess refs, inspect storage or pass secrets. Ask if missing or ambiguous. Use a bound native host plugin for managed_mail; create and run a temporary tool separately for legacy or managed_http profiles.",
		Parameters: map[string]tool.Param{
			"query": {Type: "string", Required: true, Description: "Short natural-language task or keyword matching a saved name or public alias, service or purpose. No passwords or tokens."},
			"kind":  {Type: "string", Default: "generic", Description: "generic for legacy terminal credentials, managed_http for HTTP profiles, managed_mail for NetEase host-broker credentials."},
			"scope": {Type: "string", Default: "default", Description: "Exact user-approved vault scope. No wildcard."},
		}, ContextDetailedHandler: a.findCredentialMetadata})
}

func (a *Agent) findCredentialMetadata(exec tool.ExecutionContext, args map[string]any) (tool.ToolCallResult, error) {
	var empty tool.ToolCallResult
	if exec.Context == nil {
		return empty, errMetadataDenied
	}
	grant, _ := exec.Context.Value(metadataKey{}).(*lookupApproval)
	f, err := parseLookup(args)
	if err != nil || grant == nil || grant.owner != a || grant.session == nil || exec.UserID != "" || exec.SessionID != grant.session.ID || exec.Source != grant.source || f != grant.filter || !grant.used.CompareAndSwap(false, true) || !a.lookupAllowed(exec.Context, grant.session, exec.Source, f) || grant.home != a.cfg.HomeDir() {
		return empty, errMetadataDenied
	}
	store, err := credentials.NewStore(grant.home)
	if err != nil {
		return empty, errMetadataDenied
	}
	defer store.Close()
	matches, err := store.FindMetadata(a.credentialRanking(exec.Context), f.query, f.scope, f.kind)
	if err != nil || !a.lookupAllowed(exec.Context, grant.session, exec.Source, f) {
		return empty, errMetadataDenied
	}
	next := "Ask the user which reference to use. Never guess or inspect storage."
	if len(matches) == 0 {
		next = "No authorized match. Ask for a public name or use request_credential with approval. Never guess or inspect storage."
	}
	if len(matches) == 1 {
		factory := terminalFactory
		if f.kind == "managed_http" {
			factory = httpFactory
		}
		if f.kind == credentials.NetEaseMailKind {
			next = "Metadata only. The local operator must bind this record to the trusted NetEase Mail plugin. Never create a temporary HTTP or terminal tool with this reference."
		} else {
			next = fmt.Sprintf("Metadata only. Confirm suitability. If %s is absent, use tool_load for its exact tool ID immediately before use. Creation and execution require separate approvals.", factory)
		}
	}
	b, _ := json.Marshal(map[string]any{"matches": matches, "next": next})
	return tool.ToolCallResult{Output: string(b)}, nil
}

func metadataReason(args map[string]any) string {
	f, err := parseLookup(args)
	if err != nil {
		return "凭据元数据查询不可用"
	}
	return strings.Join([]string{"仅向当前会话展示最多三条匹配的凭据名称和公开元数据，不授权使用。关键词", f.query, "类型", f.kind, "范围", f.scope}, " ")
}
