package agent

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/yurika0211/luckyagent-runtime/credentials"
	"github.com/yurika0211/luckyagent-runtime/tool"
)

func TestCredentialVectorIsolation(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(map[bool]string{true: "offline", false: "local"}[fail], func(t *testing.T) {
			fakeEmbedding(t, func(w http.ResponseWriter, r *http.Request) {
				if fail {
					w.WriteHeader(503)
					return
				}
				syntheticVector(w, r, func(input string) {
					if input != "umbrella" && input != "rain forecast" {
						t.Error("unexpected embedding input")
					}
				})
			})
			a, _ := embeddingFixture(t)
			home := t.TempDir()
			store, err := credentials.NewStore(home)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			ctx := context.Background()
			input := `{"recipe":{"alias":"personal","service":"rain","purpose":"forecast","host":"api.example.com","path":"/daily","method":"GET","auth_type":"api_key","scope":"default"},"value":"PRIVATE_SAMPLE"}`
			if err := store.ImportHTTP(ctx, "opaque-ref", []byte(input)); err != nil {
				t.Fatal(err)
			}
			other := strings.Replace(strings.Replace(input, "default", "restricted", 1), "forecast", "personal", 1)
			if err := store.ImportHTTP(ctx, "hidden", []byte(other)); err != nil {
				t.Fatal(err)
			}
			svc := tool.NewEphemeralCredentialToolService(home)
			registry := tool.NewRegistry()
			svc.RegisterTools(registry)
			factory, _ := registry.Get("create_ephemeral_credential_tool")
			search := func(ctx context.Context, q string) string {
				result, err := factory.ContextDetailedHandler(tool.ExecutionContext{Context: ctx, SessionID: "new-session"}, map[string]any{"search_service": q})
				if err != nil || strings.Contains(result.Output, "PRIVATE") || strings.Contains(result.Output, "hidden") {
					t.Fatal("unsafe lookup", err)
				}
				return result.Output
			}
			if search(ctx, "umbrella") != "[]" {
				t.Fatal("no ranker should use keywords only")
			}
			ranked := a.credentialRanking(ctx)
			_ = search(ranked, "umbrella")
			e := a.localVectors()
			e.wg.Wait()
			result := search(ranked, "umbrella")
			if strings.Contains(result, "opaque-ref") == fail || !strings.Contains(search(ranked, "rain"), "opaque-ref") || len(svc.VisibleTools("new-session")) != 0 {
				t.Fatal("ranking or fallback failed")
			}
			e.mu.Lock()
			defer e.mu.Unlock()
			if len(e.caches[capLane].values) != 0 || len(e.caches[noteLane].values) != 0 || !fail && len(e.caches[credentialLane].values) != 1 {
				t.Fatal("cache isolation")
			}
		})
	}
}
