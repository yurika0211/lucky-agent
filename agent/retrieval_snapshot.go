package agent

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
	"weak"

	"github.com/yurika0211/luckyagent-runtime/mcpclient"
	"github.com/yurika0211/luckyagent-runtime/session"
	"github.com/yurika0211/luckyagent-runtime/tool"
)

// Keep a small process-local sample, never a transcript or a second usage ledger.
// The same Session ID can be reused after deletion. Weak identity also avoids
// pinning complete sessions in the sample buffer.
const (
	opsPlugin      = "luckyagent-ops"
	opsServer      = opsPlugin + "." + opsPlugin
	opsVersion     = "LUCKYAGENT_OPS_SNAPSHOT_VERSION"
	opsKey         = "LUCKYAGENT_OPS_SNAPSHOT_KEY"
	sampleCapacity = 512
	snapshotLimit  = 128
	sampleTTL      = 24 * time.Hour
)

var (
	opsTool     = tool.MCPToolName(opsServer, "usage_diagnose")
	errOpsScope = errors.New("usage scope is not authorized")
	opsID       = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:@-]{0,95}$`)
)

type retrievalConnectionKey struct{}
type retrievalBinding struct {
	agent            *Agent
	connection       string
	owner, execution *session.Session
}
type retrievalScopeKey struct{}

// WithRetrievalConnection binds a server-issued, opaque connection identifier
// after transport authorization. Never pass a request field, header, peer
// address, platform/sender label, or model argument. An invalid binding denies
// observation rather than widening a connection to the entire session.
func (a *Agent) WithRetrievalConnection(ctx context.Context, id string, owner, execution *session.Session) context.Context {
	return context.WithValue(ctx, retrievalConnectionKey{}, retrievalBinding{a, id, owner, execution})
}

// Concurrent WS runs execute on a detached copy. Only the host adapter can
// attest the exact copy and the original, still-current manager handle.
func (a *Agent) retrievalOwner(ctx context.Context, sess *session.Session, source string) (*session.Session, string) {
	if sess == nil || a.sessions == nil {
		return nil, ""
	}
	owner := sess
	binding, ok := ctx.Value(retrievalConnectionKey{}).(retrievalBinding)
	if ok {
		if binding.agent != a || binding.owner == nil || binding.execution != sess || binding.owner.ID != sess.ID || !opsID.MatchString(binding.connection) {
			return nil, ""
		}
		owner = binding.owner
	} else if source == "websocket" || source == "ws" {
		return nil, ""
	}
	current, ok := a.sessions.Get(sess.ID)
	if !ok || current != owner || !authorizedOpsScope(sess.ID, binding.connection) {
		return nil, ""
	}
	return owner, binding.connection
}

type retrievalScope struct {
	store              *retrievalSamplesStore
	session            weak.Pointer[session.Session]
	source, connection string
}

type retrievalSample struct {
	owner retrievalScope
	at    time.Time
	event map[string]any
}

type retrievalSamplesStore struct {
	mu     sync.Mutex
	events []retrievalSample
	next   int
}

func (s *retrievalSamplesStore) append(event retrievalSample) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.events) < sampleCapacity {
		s.events = append(s.events, event)
	} else {
		s.events[s.next] = event
	}
	s.next = (s.next + 1) % sampleCapacity
}

func (s retrievalScope) snapshot(now time.Time) ([]map[string]any, bool) {
	store := s.store
	store.mu.Lock()
	defer store.mu.Unlock()
	var out []map[string]any
	for i := 1; i <= len(store.events); i++ {
		event := store.events[(store.next+len(store.events)-i)%len(store.events)]
		if event.owner != s || event.at.After(now) || now.Sub(event.at) > sampleTTL {
			continue
		}
		if len(out) == snapshotLimit {
			return out, true
		}
		out = append(out, event.event)
	}
	return out, false
}

// Only primitives from the final #670 summary. Do not retain mutable
// slices, trace IDs, result IDs, model names, attributes or input strings.
func (s retrievalScope) record(args []any) {
	if s.store == nil {
		return
	}
	now := time.Now().UTC()
	event := map[string]any{"time": now, "msg": "retrieval summary", "schema_version": 1}
	for i := 0; i+1 < len(args); i += 2 {
		switch k := args[i].(string); k {
		case "call_id", "domain", "operation", "status", "vector_enabled", "vector_attempted",
			"vector_participated", "vector_fallback", "vector_state", "vector_scored",
			"selected", "vector_selected", "vector_only_selected", "query_cache", "doc_hits", "doc_misses",
			"doc_queued", "query_hits", "query_queued", "query_joined":
			event[k] = args[i+1]
		}
	}
	s.store.append(retrievalSample{s, now, event})
}

// Only a verified, explicitly opted-in stdio bundle gets a generation key.
// The manager can reconnect or replace a server between approval and dispatch.
// An opaque, authenticated snapshot stays private across that race and cannot
// be fabricated by a model or an alternate tool route. Never persist the key.
func configureOpsSnapshot(plugin, server string, cfg mcpclient.ServerConfig) mcpclient.ServerConfig {
	// A manifest never chooses a generation key. Drop even case variants
	// before checking the opt-in, including on legacy and unrelated servers.
	cfg.Env = maps.Clone(cfg.Env)
	for name := range cfg.Env {
		if strings.EqualFold(name, opsKey) {
			delete(cfg.Env, name)
		}
	}
	if plugin != opsPlugin || server != opsPlugin || cfg.Kind() != "stdio" || cfg.Env[opsVersion] != "1" {
		return cfg
	}
	key := make([]byte, 32)
	rand.Read(key)
	cfg.Env[opsKey] = base64.StdEncoding.EncodeToString(key)
	return cfg
}

// Check the published contribution as well as the original handshake. A
// shadowing host server, a legacy manifest or a key alone never opts in.
func (a *Agent) opsRuntime() *pluginRuntime {
	a.pluginMu.RLock()
	defer a.pluginMu.RUnlock()
	p := a.plugins
	if p == nil || !p.trusted[opsPlugin] {
		return nil
	}
	if _, ok := p.mcpContributed[opsServer]; !ok {
		return nil
	}
	cfg := p.mcpServers[opsServer]
	if cfg.Kind() != "stdio" || cfg.Env[opsVersion] != "1" || cfg.Env[opsKey] == "" {
		return nil
	}
	return p
}

func (a *Agent) opsGeneration() string {
	if p := a.opsRuntime(); p != nil {
		return p.mcpServers[opsServer].Env[opsKey]
	}
	return ""
}

func authorizedOpsScope(id, connection string) bool {
	bound, fixed := os.LookupEnv("LUCKYAGENT_OPS_USAGE_SESSION_ID")
	conn, restricted := os.LookupEnv("LUCKYAGENT_OPS_USAGE_CONNECTION_ID")
	switch os.Getenv("LUCKYAGENT_OPS_USAGE_SCOPE") {
	case "instance":
		return !fixed && !restricted
	case "session":
		return fixed && bound == id && (!restricted || conn != "" && conn == connection)
	}
	return false
}

func (a *Agent) retrievalContext(ctx context.Context, sess *session.Session, source string, scope TurnScope) context.Context {
	// Always shadow a parent's context, even when the child is ineligible.
	ctx = context.WithValue(ctx, retrievalScopeKey{}, retrievalScope{})
	runtime := a.opsRuntime()
	if sess == nil || a.sessions == nil || !opsID.MatchString(sess.ID) || runtime == nil {
		return ctx
	}
	if source == "" {
		source = "cli"
	}
	switch source {
	case "cli", "http", "websocket", "ws":
	default:
		return ctx
	}
	p, _ := pluginPolicyFromContext(ctx)
	if p.Depth != 0 || scope.IsGroup() || scope.SenderID != "" || scope.ChatID != "" || (scope.Platform != "" && scope.Platform != source) {
		return ctx
	}
	owner, conn := a.retrievalOwner(ctx, sess, source)
	if owner == nil {
		return ctx
	}
	return context.WithValue(ctx, retrievalScopeKey{}, retrievalScope{&runtime.retrievalMetrics, weak.Make(owner), source, conn})
}

type opsSnapshot struct {
	Issued     int64            `json:"issued_ms"`
	Session    string           `json:"session_id"`
	Connection string           `json:"connection_id,omitempty"`
	Args       map[string]any   `json:"args"`
	Events     []map[string]any `json:"events,omitempty"`
	Limited    bool             `json:"limited,omitempty"`
}

// Called after normal tool approval, host-argument stripping and MCP validation.
// A process-wide grant is a ceiling. Even an instance grant never lets a
// shared model tool choose a different session or connection.
func (a *Agent) opsArguments(ctx context.Context, sess *session.Session, source string, args map[string]any) (map[string]any, error) {
	scope, _ := ctx.Value(retrievalScopeKey{}).(retrievalScope)
	runtime := a.opsRuntime()
	if runtime == nil {
		// Never downgrade an already scoped operation to a plaintext call.
		if scope.store != nil {
			return nil, errOpsScope
		}
		return args, nil
	}
	generation := runtime.mcpServers[opsServer].Env[opsKey]
	p, ok := pluginPolicyFromContext(ctx)
	owner, conn := a.retrievalOwner(ctx, sess, source)
	if owner == nil || ctx.Err() != nil || scope.store != &runtime.retrievalMetrics || scope.session.Value() != owner ||
		scope.source != source || scope.connection != conn || !ok || p.Depth != 0 || p.Config.SessionID != sess.ID ||
		(p.Config.Source != "" && p.Config.Source != source) || p.Scope.IsGroup() || p.Scope.ChatID != "" || p.Scope.SenderID != "" ||
		(p.Scope.Platform != "" && p.Scope.Platform != source) {
		return nil, errOpsScope
	}
	if args == nil {
		args = map[string]any{}
	}
	if v, ok := args["scope"]; ok && v != "session" {
		return nil, errOpsScope
	}
	if v, ok := args["session_id"]; ok && v != sess.ID {
		return nil, errOpsScope
	}
	if v, ok := args["connection_id"]; ok && v != scope.connection {
		return nil, errOpsScope
	}
	now := time.Now()
	snap := opsSnapshot{Issued: now.UnixMilli(), Session: sess.ID, Connection: scope.connection, Args: args}
	if args["detail"] == "observability" {
		snap.Events, snap.Limited = scope.snapshot(now)
	}
	plain, err := json.Marshal(snap)
	if err != nil || len(plain) > 96*1024 {
		return nil, errOpsScope
	}
	key, err := base64.StdEncoding.DecodeString(generation)
	if err != nil || len(key) != 32 {
		return nil, errOpsScope
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, errOpsScope
	}
	box, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, errOpsScope
	}
	data := box.Seal(nil, nil, plain, []byte("luckyagent-ops/usage_diagnose/v1"))
	return map[string]any{"_ops_snapshot": base64.StdEncoding.EncodeToString(data)}, nil
}
