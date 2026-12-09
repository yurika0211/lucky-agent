package agent

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/yurika0211/luckyagent-runtime/config"
	"github.com/yurika0211/luckyagent-runtime/session"
	"github.com/yurika0211/luckyagent-runtime/tool"
)

// BenchmarkPhase1FixedSessionLocal uses a new empty session on every
// iteration. Each sample loads no prior history, builds context, calls the
// fake provider once, and saves two messages. It does not run a tool. The
// history length stays at one user message plus one assistant message, so
// the sample does not mix a growing transcript into the number.
func BenchmarkPhase1FixedSessionLocal(b *testing.B) {
	a, _ := phase1BenchAgent(b)
	cfg := phase1LoopConfig("native")
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		sess := a.sessions.New()
		if _, err := a.RunLoopWithSession(ctx, sess, "你好", cfg); err != nil {
			b.Fatal(err)
		}
		if sess.MessageCount() != 2 {
			b.Fatalf("fixed session grew to %d messages", sess.MessageCount())
		}
	}
}

// BenchmarkPhase1GrowingSessionLocal appends one user message and one
// assistant message per iteration. The number includes history load, context
// build, one fake Chat, and session Save. It does not include tool execution.
// Do not compare it with BenchmarkPhase1FixedSessionLocal as one metric.
func BenchmarkPhase1GrowingSessionLocal(b *testing.B) {
	a, sess := phase1BenchAgent(b)
	cfg := phase1LoopConfig("native")
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := a.RunLoopWithSession(ctx, sess, "你好", cfg); err != nil {
			b.Fatal(err)
		}
	}
}

func phase1BenchAgent(b *testing.B) (*Agent, *session.Session) {
	b.Helper()
	root := b.TempDir()
	cfgMgr, err := config.NewManagerWithDir(root)
	if err != nil {
		b.Fatal(err)
	}
	mgr, err := session.NewManager(filepath.Join(root, "sessions"))
	if err != nil {
		b.Fatal(err)
	}
	registry := tool.NewRegistry()
	a := &Agent{cfg: cfgMgr, provider: &phase1ProbeProvider{}, sessions: mgr, tools: registry, gateway: tool.NewGateway(registry)}
	return a, mgr.New()
}
