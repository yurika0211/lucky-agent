package agent

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
	"weak"

	"github.com/yurika0211/luckyagent-runtime/mcpclient"
	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/session"
	"github.com/yurika0211/luckyagent-runtime/tool"
)

func snapshotGrant(t *testing.T) {
	t.Helper()
	t.Setenv("LUCKYAGENT_OPS_USAGE_SCOPE", "instance")
	for _, key := range []string{"LUCKYAGENT_OPS_USAGE_SESSION_ID", "LUCKYAGENT_OPS_USAGE_CONNECTION_ID"} {
		t.Setenv(key, "")
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("LH_RETRIEVAL_TRACE_EVERY", "1")
}

func snapshotContext(a *Agent, s *session.Session, connection string) context.Context {
	ctx := context.Background()
	if connection != "" {
		ctx = a.WithRetrievalConnection(ctx, connection, s, s)
	}
	ctx = a.retrievalContext(ctx, s, "http", TurnScope{})
	return withPluginCallPolicy(ctx, LoopConfig{SessionID: s.ID, Source: "http"}, TurnScope{}, "")
}

func TestRetrievalSnapshotACL(t *testing.T) {
	snapshotGrant(t)
	sessions, err := session.NewManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a := &Agent{sessions: sessions, plugins: newPluginRuntime()}
	cfg := mcpclient.ServerConfig{Transport: "stdio", Env: map[string]string{"LUCKYAGENT_OPS_SNAPSHOT_VERSION": "1"}}
	a.plugins.trusted[opsPlugin] = true
	a.plugins.mcpContributed = map[string]struct{}{opsServer: {}}
	a.plugins.mcpServers[opsServer] = configureOpsSnapshot(opsPlugin, opsPlugin, cfg)
	if a.opsGeneration() == "" || cfg.Env[opsKey] != "" || configureOpsSnapshot("other", opsPlugin, cfg).Env[opsKey] != "" {
		t.Fatal("generation boundary")
	}
	s := sessions.New()
	ctx := snapshotContext(a, s, "conn-A")
	if _, err := a.opsArguments(ctx, s, "http", nil); err != nil {
		t.Fatal(err)
	}
	deny := func(c context.Context, handle *session.Session, source string, args map[string]any) {
		t.Helper()
		if _, err := a.opsArguments(c, handle, source, args); !errors.Is(err, errOpsScope) {
			t.Fatal("unbound access")
		}
	}
	deny(ctx, s, "ws", nil)
	deny(ctx, session.NewSession(s.ID, t.TempDir()), "http", nil)
	deny(ctx, s, "http", map[string]any{"scope": "instance"})
	deny(ctx, s, "http", map[string]any{"session_id": sessions.New().ID})
	deny(ctx, s, "http", map[string]any{"connection_id": "conn-B"})
	deny(pluginChildContext(ctx), s, "http", nil)
	deny(a.retrievalContext(ctx, s, "http", TurnScope{ChatID: "group"}), s, "http", nil)
	deny(a.retrievalContext(ctx, s, "http", TurnScope{SenderID: "other"}), s, "http", nil)
	deny(a.retrievalContext(a.WithRetrievalConnection(ctx, "../bad", s, s), s, "http", TurnScope{}), s, "http", nil)
	deny(snapshotContext(a, s, ""), s, "http", map[string]any{"connection_id": "conn-A"})
	copy := session.NewSession(s.ID, "")
	ws := a.WithRetrievalConnection(context.Background(), "ws-a", s, copy)
	ws = a.retrievalContext(ws, copy, "websocket", TurnScope{})
	ws = withPluginCallPolicy(ws, LoopConfig{Source: "websocket", SessionID: s.ID}, TurnScope{}, "")
	if _, err := a.opsArguments(ws, copy, "websocket", nil); err != nil {
		t.Fatal(err)
	}
	deny(ws, s, "websocket", nil)
	deny(a.WithRetrievalConnection(ws, "ws-b", s, copy), copy, "websocket", nil)
	deny(a.retrievalContext(context.Background(), s, "websocket", TurnScope{}), s, "websocket", nil)
	t.Setenv("LUCKYAGENT_OPS_USAGE_SCOPE", "session")
	t.Setenv("LUCKYAGENT_OPS_USAGE_SESSION_ID", s.ID)
	t.Setenv("LUCKYAGENT_OPS_USAGE_CONNECTION_ID", "conn-B")
	deny(ctx, s, "http", nil)
	deny(snapshotContext(a, s, ""), s, "http", nil)
	if _, err := a.opsArguments(snapshotContext(a, s, "conn-B"), s, "http", nil); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LUCKYAGENT_OPS_USAGE_SCOPE", "")
	deny(ctx, s, "http", nil)
}

func TestRetrievalSnapshotConcurrency(t *testing.T) {
	snapshotGrant(t)
	var store retrievalSamplesStore
	sess := session.NewSession("session", t.TempDir())
	s := retrievalScope{&store, weak.Make(sess), "http", "a"}
	now := time.Now()
	store.append(retrievalSample{s, now.Add(-sampleTTL - time.Second), nil})
	store.append(retrievalSample{s, now.Add(time.Second), nil})
	if rows, _ := s.snapshot(now); len(rows) != 0 {
		t.Fatal("stale/future data")
	}
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			owner := s
			if i%2 != 0 {
				owner.connection = "b"
			}

			for range 128 {
				o := &retrievalObservation{scope: owner, operation: "recall", domain: "memory", query: 1, started: time.Now()}
				o.add("CANARY", vectorSource)
				o.add("CANARY", selectedSource)
				o.emit(slog.New(slog.DiscardHandler), nil)
				owner.snapshot(time.Now())
			}
		})
	}
	wg.Wait()
	if len(store.events) != sampleCapacity {
		t.Fatal("unbounded store")
	}
	for range snapshotLimit + 1 {
		s.record([]any{"domain", "tool", "secret", "CANARY"})
	}
	rows, partial := s.snapshot(time.Now())
	if len(rows) != snapshotLimit || !partial {
		t.Fatal("unbounded snapshot")
	}
	for _, r := range rows {
		if r["domain"] != "tool" || r["secret"] != nil {
			t.Fatal("foreign or raw event")
		}
	}
	other := s
	other.connection = "unknown"
	if rows, _ := other.snapshot(time.Now()); len(rows) != 0 {
		t.Fatal("foreign connection")
	}
}

// Opt in with a reviewed source checkout. Only the temporary test host is
// populated. No user home, production plugin directory or live provider.
func TestRetrievalSnapshotOpsStdio(t *testing.T) {
	root := os.Getenv("LH_TEST_OPS_ROOT")
	if root == "" {
		t.Skip("set LH_TEST_OPS_ROOT to the reviewed luckyagent-ops checkout")
	}
	snapshotGrant(t)
	cfg := pluginTestConfig(t)
	t.Setenv("HOME", cfg.HomeDir())
	t.Setenv("LUCKYAGENT_HOME", cfg.HomeDir())
	fakeEmbedding(t, func(w http.ResponseWriter, r *http.Request) { syntheticVector(w, r, func(string) {}) })
	installPluginFixture(t, cfg, root, true)
	a := newPluginMCPAgent(t, cfg)
	if a.opsGeneration() == "" {
		t.Fatal("plugin did not negotiate the bridge")
	}
	s := a.sessions.New()
	ctx := snapshotContext(a, s, "conn-A")
	diagnose := func(c context.Context, s *session.Session) map[string]any {
		t.Helper()
		out, err := a.executeToolWithSessionDetailedContext(c, opsTool, `{"detail":"observability","_ops_snapshot":"CANARY"}`, true, s, "http")
		if err != nil {
			t.Fatalf("stdio diagnostic failed: %v", err)
		}
		if strings.Contains(out.Output, "CANARY") || strings.Contains(out.Output, a.opsGeneration()) {
			t.Fatal("private data returned")
		}
		m, ok := out.Metadata["mcp_result"].(map[string]any)
		if !ok {
			t.Fatal("no MCP result")
		}
		data, ok := m["structuredContent"].(map[string]any)
		if !ok {
			t.Fatal("no structured output")
		}
		return data
	}
	assertMissing := func(data map[string]any) {
		t.Helper()
		q := data["quality"].(map[string]any)["observability"].(map[string]any)
		if q["status"] != "missing_source" {
			t.Fatal("foreign or fabricated observations")
		}
	}
	assertMissing(diagnose(ctx, s))
	a.tools.Register(&tool.Tool{Name: "forecast", Enabled: true, Description: "CANARY rain"})
	config, opts := capabilityFixture(t, "hello", a, LoopConfig{SessionID: s.ID, Source: "http"})
	config.capabilities.recordSent(opts)
	for range 2 {
		if _, err := a.runCapability(ctx, pluginCallPolicy{Config: config}, "capability_find", `{"query":"umbrella","type":"tool","limit":2}`, true, s, "http"); err != nil {
			t.Fatal(err)
		}
		waitVectors(t, a.localVectors())
	}
	o, _ := beginRetrieval(ctx, "recall", a.localVectors())
	o.reason = "incomplete"
	o.finish(context.DeadlineExceeded)
	data := diagnose(ctx, s)
	raw, _ := json.Marshal(data["totals"])
	obs := data["totals"].(map[string]any)["observability"].(map[string]any)
	find := obs["capability_find"].(map[string]any)
	if find["events"] != float64(2) || find["vector_participated"] != float64(1) || find["vector_only_selected"] != float64(1) || find["vector_fallback"] != float64(1) || find["query_hits"] != float64(1) {
		t.Fatalf("wrong search counters: %s", raw)
	}
	if obs["memory_retrieval"].(map[string]any)["vector_participated"] != nil {
		t.Fatal("unknown participation counted")
	}
	assertMissing(diagnose(snapshotContext(a, s, "conn-B"), s))
	other := a.sessions.New()
	assertMissing(diagnose(snapshotContext(a, other, "conn-A"), other))
	if _, err := a.executeToolWithSessionDetailedContext(ctx, opsTool, `{"scope":"instance"}`, true, s, "http"); !errors.Is(err, errOpsScope) {
		t.Fatal("approved instance escalation")
	}
	testSnapshotTurn(t, a, false)
	testSnapshotTurn(t, a, true)
}

// Drive both first-party chat paths with the same deterministic provider.
// The diagnostic call must survive real tool selection, approval, gateway,
// SDK/stdio framing and delivery back to the next model request.
type snapshotProvider struct {
	pluginRecordingProvider
	seen bool
}

func (p *snapshotProvider) ChatWithOptions(ctx context.Context, msgs []provider.Message, opts provider.CallOptions) (*provider.Response, error) {
	if isIntentClassifyCall(msgs) {
		return &provider.Response{Content: `{"profile":"tool_task","confidence":0.95}`}, nil
	}
	for _, m := range msgs {
		if m.Role == "tool" {
			p.seen = strings.Contains(m.Content, "agent_session_snapshot") && strings.Contains(m.Content, "vector_only_selected")
			return &provider.Response{Content: "Done."}, nil
		}
	}
	return &provider.Response{ToolCalls: []provider.ToolCall{{ID: "snapshot-test", Name: opsTool, Arguments: `{"detail":"observability"}`}}}, nil
}

func (p *snapshotProvider) ChatStreamWithOptions(ctx context.Context, msgs []provider.Message, opts provider.CallOptions) (<-chan provider.StreamChunk, error) {
	r, _ := p.ChatWithOptions(ctx, msgs, opts)
	ch := make(chan provider.StreamChunk, 2)
	if len(r.ToolCalls) > 0 {
		call := r.ToolCalls[0]
		ch <- provider.StreamChunk{ToolCallDeltas: []provider.StreamToolCallDelta{{ID: call.ID, Name: call.Name, Arguments: call.Arguments}}}
	}
	ch <- provider.StreamChunk{Content: r.Content, Done: true}
	close(ch)
	return ch, nil
}

func testSnapshotTurn(t *testing.T, a *Agent, stream bool) {
	t.Helper()
	t.Setenv(capabilityRoutingEnv, "false")
	p := &snapshotProvider{}
	a.provider = p
	s := a.sessions.New()
	// Seed a prior observation under the exact same synthetic host handle.
	seed := snapshotContext(a, s, "connection")
	o, _ := beginRetrieval(seed, "context", nil)
	o.finish(nil)
	ctx, cancel := context.WithTimeout(a.WithRetrievalConnection(context.Background(), "connection", s, s), 15*time.Second)
	defer cancel()
	cfg := DefaultLoopConfig()
	cfg.Source = "http"
	cfg.AutoApprove = true
	cfg.MaxIterations = 3
	input := TextUserTurnInput("Use " + opsTool + " to check retrieval metrics.")
	if stream {
		ch, err := a.ChatWithSessionStreamForSession(ctx, s, input, cfg)
		if err != nil {
			t.Fatal(err)
		}
		for range ch {
		}
	} else if _, err := a.RunLoopWithSessionInput(ctx, s, input, cfg); err != nil {
		t.Fatal(err)
	}
	if !p.seen {
		t.Fatalf("no diagnostic in provider follow-up, stream=%v", stream)
	}
}
