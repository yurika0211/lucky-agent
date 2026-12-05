package agent

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/yurika0211/luckyagent-runtime/config"
	"github.com/yurika0211/luckyagent-runtime/session"
	"github.com/yurika0211/luckyagent-runtime/tool"
)

func BenchmarkPhase1OrdinaryLoopLocal(b *testing.B) {
	root := b.TempDir()
	cfgMgr, err := config.NewManagerWithDir(root)
	if err != nil {
		b.Fatal(err)
	}
	mgr, err := session.NewManager(filepath.Join(root, "sessions"))
	if err != nil {
		b.Fatal(err)
	}
	probe := &phase1ProbeProvider{}
	registry := tool.NewRegistry()
	a := &Agent{cfg: cfgMgr, provider: probe, sessions: mgr, tools: registry, gateway: tool.NewGateway(registry)}
	sess := mgr.New()
	cfg := phase1LoopConfig("native")
	ctx := context.Background()
	if _, err := a.RunLoopWithSession(ctx, sess, "你好", cfg); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := a.RunLoopWithSession(ctx, sess, "你好", cfg); err != nil {
			b.Fatal(err)
		}
	}
}
