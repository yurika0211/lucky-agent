package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yurika0211/luckyagent-runtime/bootstrap"
	"github.com/yurika0211/luckyagent-runtime/config"
	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/session"
	"github.com/yurika0211/luckyagent-runtime/tool"
)

// streamApprovalProvider asks for one approval-gated tool call, then answers.
type streamApprovalProvider struct {
	mu    sync.Mutex
	calls int
}

func (p *streamApprovalProvider) Name() string    { return "stream-approval-test" }
func (p *streamApprovalProvider) Validate() error { return nil }
func (p *streamApprovalProvider) Chat(ctx context.Context, messages []provider.Message) (*provider.Response, error) {
	return p.ChatWithOptions(ctx, messages, provider.CallOptions{})
}
func (p *streamApprovalProvider) ChatWithOptions(_ context.Context, messages []provider.Message, _ provider.CallOptions) (*provider.Response, error) {
	if len(messages) > 0 && messages[0].Role == "system" && strings.Contains(messages[0].Content, "Classify the user's request") {
		return &provider.Response{Content: `{"profile":"tool_task","confidence":0.9}`}, nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	if p.calls == 1 {
		return &provider.Response{ToolCalls: []provider.ToolCall{{ID: "call-1", Name: "file_write", Arguments: `{"path":"a.txt"}`}}}, nil
	}
	return &provider.Response{Content: "done"}, nil
}
func (p *streamApprovalProvider) ChatStream(ctx context.Context, messages []provider.Message) (<-chan provider.StreamChunk, error) {
	return p.ChatStreamWithOptions(ctx, messages, provider.CallOptions{})
}
func (p *streamApprovalProvider) ChatStreamWithOptions(ctx context.Context, messages []provider.Message, opts provider.CallOptions) (<-chan provider.StreamChunk, error) {
	response, err := p.ChatWithOptions(ctx, messages, opts)
	if err != nil {
		return nil, err
	}
	ch := make(chan provider.StreamChunk, 2)
	if len(response.ToolCalls) > 0 {
		c := response.ToolCalls[0]
		ch <- provider.StreamChunk{ToolCallDeltas: []provider.StreamToolCallDelta{{Index: 0, ID: c.ID, Name: c.Name, Arguments: c.Arguments}}}
	} else {
		ch <- provider.StreamChunk{Content: response.Content}
	}
	ch <- provider.StreamChunk{Done: true}
	close(ch)
	return ch, nil
}

// Regression for #600: the non-foreground stream path must run tools with the
// ctx that carries the HITL emitter and the plugin call policy.
func TestStreamNonForegroundCarriesHITLEmitterAndPluginPolicy(t *testing.T) {
	for _, mode := range []string{"native", "simulated"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			cfg, err := config.NewManagerWithDir(root)
			if err != nil {
				t.Fatal(err)
			}
			if err := cfg.Set("stream_mode", mode); err != nil {
				t.Fatal(err)
			}
			sessionDir := filepath.Join(root, "sessions")
			// The session manager has no exported index close operation.
			if err := os.MkdirAll(filepath.Join(sessionDir, "index.db"), 0700); err != nil {
				t.Fatal(err)
			}
			sessions, err := session.NewManager(sessionDir)
			if err != nil {
				t.Fatal(err)
			}
			registry := tool.NewRegistry()
			var policyMu sync.Mutex
			executed, policySeen := 0, false
			registry.Register(&tool.Tool{
				Name: "file_write", Enabled: true, Permission: tool.PermAuto,
				ContextDetailedHandler: func(exec tool.ExecutionContext, _ map[string]any) (tool.ToolCallResult, error) {
					_, ok := pluginPolicyFromContext(exec.Context)
					policyMu.Lock()
					executed++
					policySeen = ok
					policyMu.Unlock()
					return tool.ToolCallResult{Output: "written"}, nil
				},
			})
			p := &streamApprovalProvider{}
			a, err := NewWithDependencies(Options{TakeOwnership: true}, &Dependencies{Config: cfg, Sessions: sessions, Provider: bootstrap.ProviderRuntime{Provider: p}, Support: bootstrap.SupportRuntime{Tools: registry}})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = a.Close() })
			authorizeTestAgentSandbox(t, a)
			sess := sessions.New()
			loopCfg := DefaultLoopConfig()
			loopCfg.MaxIterations, loopCfg.Timeout, loopCfg.AutoApprove = 4, 30*time.Second, false
			// Ephemeral turns bypass the foreground runner.
			loopCfg.Ephemeral = true
			events, err := a.ChatWithSessionStreamInputWithLoopConfig(context.Background(), sess.ID, TextUserTurnInput("write the file a.txt"), loopCfg)
			if err != nil {
				t.Fatal(err)
			}

			approvalEvents, polled := 0, 0
			var streamErr error
			deadline := time.After(20 * time.Second)
			poll := time.NewTicker(5 * time.Second)
			defer poll.Stop()
			for open := true; open; {
				select {
				case ev, ok := <-events:
					if !ok {
						open = false
						continue
					}
					switch ev.Type {
					case ChatEventApprovalRequired:
						if ev.Approval == nil || ev.Approval.RequestID == "" {
							t.Fatalf("approval event without request id: %+v", ev)
						}
						if ev.Approval.Tool != "file_write" {
							t.Fatalf("approval tool=%q, want file_write", ev.Approval.Tool)
						}
						approvalEvents++
						if _, err := a.hitl.Resolve(ev.Approval.RequestID, "allow", ""); err != nil {
							t.Fatal(err)
						}
					case ChatEventError:
						streamErr = ev.Err
					}
				case <-poll.C:
					// Without a streamed card the request waits for
					// hitl.DefaultTimeout. Release it so the turn can finish.
					if approvalEvents == 0 {
						for _, pending := range a.hitl.list() {
							if _, err := a.hitl.Resolve(pending.ID, "allow", ""); err == nil {
								polled++
							}
						}
					}
				case <-deadline:
					t.Fatalf("stream did not finish; approval events=%d polled=%d", approvalEvents, polled)
				}
			}
			if streamErr != nil {
				t.Fatalf("stream error: %v", streamErr)
			}
			if approvalEvents != 1 {
				t.Fatalf("approval events=%d, want 1 (resolved only by polling: %d)", approvalEvents, polled)
			}
			policyMu.Lock()
			defer policyMu.Unlock()
			if executed != 1 {
				t.Fatalf("file_write executed %d times, want 1", executed)
			}
			if !policySeen {
				t.Fatal("tool execution ctx is missing the plugin call policy")
			}
		})
	}
}
