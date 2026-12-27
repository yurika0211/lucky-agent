package agent

import (
	"context"
	"fmt"
	"testing"

	"github.com/yurika0211/luckyagent-runtime/config"
	"github.com/yurika0211/luckyagent-runtime/embedder"
	"github.com/yurika0211/luckyagent-runtime/rag"
	"github.com/yurika0211/luckyagent-tools/memory"
)

// lookupBenchTopics gives the synthetic entries varied wording so the store
// does not merge them.
var lookupBenchTopics = []string{"构建脚本", "CI 日志", "protoc 版本", "数据库迁移", "发布流程", "测试夹具", "配置文件", "缓存目录"}

func lookupBenchAgent(b *testing.B, entries int) *Agent {
	b.Helper()
	mgr, err := config.NewManagerWithDir(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	if err := mgr.Set("api_key", "test"); err != nil {
		b.Fatal(err)
	}
	a, err := New(mgr)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = a.Close() })
	if a.ContextMemory() == nil {
		b.Fatal("no context memory")
	}
	a.ragManager = rag.NewRAGManager(embedder.NewMockEmbedder(32), rag.DefaultRAGConfig())
	for i := range entries {
		topic := lookupBenchTopics[i%len(lookupBenchTopics)]
		content := fmt.Sprintf("笔记 %d：%s 在第 %d 个场景下需要先检查第 %d 项", i, topic, i/len(lookupBenchTopics), i%97)
		if _, err := a.WriteMemory(context.Background(), memory.RememberRequest{Content: content, Category: "project", Tier: memory.TierLong, Importance: .6}); err != nil {
			b.Fatal(err)
		}
		if _, err := a.ragManager.IndexText(fmt.Sprintf("doc-%d", i), topic, content); err != nil {
			b.Fatal(err)
		}
	}
	return a
}

// BenchmarkContextLookups times the two lookups the prefetch overlaps with
// the request-profile classifier, at several store sizes. The RAG numbers
// use the mock embedder, so they leave out the query embedding call that a
// real embedder makes; lh_context_rag_search_seconds includes it.
func BenchmarkContextLookups(b *testing.B) {
	for _, n := range []int{100, 1000} {
		a := lookupBenchAgent(b, n)
		planner := newContextPlanner(a, defaultContextBuildOptions())
		b.Run(fmt.Sprintf("memory_route/entries=%d", n), func(b *testing.B) {
			for b.Loop() {
				planner.lookupMemoryRoute(context.Background(), prefetchQuery, TurnScope{})
			}
		})
		b.Run(fmt.Sprintf("rag_search/docs=%d", n), func(b *testing.B) {
			for b.Loop() {
				if _, err := planner.lookupRAG(context.Background(), prefetchQuery); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
