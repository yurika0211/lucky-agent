package agent

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yurika0211/luckyagent-runtime/credentials"
	"github.com/yurika0211/luckyagent-runtime/sandbox"
	"github.com/yurika0211/luckyagent-runtime/tool"
)

func TestGoogleManagedApprovalAndDispatch(t *testing.T) {
	const gmail = `{"name":"gmail-managed","version":"0.1.0","credential_requirement":{"kind":"managed_http","service":"gmail-managed","scope":"gmail-managed","field":"access_token","purpose":"gmail-read","permission":"google_gmail.read"}}`
	const calendar = `{"name":"google-calendar-managed","version":"0.1.0","credential_requirement":{"kind":"managed_http","service":"google-calendar-managed","scope":"google-calendar-managed","field":"access_token","purpose":"calendar-read","permission":"google_calendar.read"}}`
	for _, tc := range []struct {
		name, manifest, plugin, scope string
		valid, invalid                map[string]any
		afterApproval                 string
	}{
		{"google_gmail_messages", gmail, "gmail-managed", "gmail.readonly",
			map[string]any{"q": "is:unread", "limit": float64(50)}, map[string]any{"limit": float64(51)}, "unbind"},
		{"google_gmail_message", gmail, "gmail-managed", "gmail.readonly",
			map[string]any{"id": "a1B2"}, map[string]any{"id": "../messages"}, "cancel"},
		{"google_calendar_events", calendar, "google-calendar-managed", "calendar.readonly",
			map[string]any{"timeMin": "2026-01-01T00:00:00Z", "timeMax": "2026-02-01T00:00:00Z", "limit": float64(1)},
			map[string]any{"timeMin": "2026-01-01T00:00:00Z", "timeMax": "2026-02-02T00:00:00Z"}, "disable"},
		{"google_calendar_event", calendar, "google-calendar-managed", "calendar.readonly",
			map[string]any{"id": "event_1-A"}, map[string]any{"id": "event?fields=*"}, "rebind"},
	} {
		t.Run(tc.name+"/"+tc.afterApproval, func(t *testing.T) {
			a, sess, _ := phase1Agent(t)
			tool.NewEphemeralCredentialToolService(a.cfg.HomeDir()).RegisterTools(a.tools)
			a.registerCredentialLookup()
			root := t.TempDir()
			if err := os.WriteFile(filepath.Join(root, "plugin.json"), []byte(tc.manifest), 0600); err != nil {
				t.Fatal(err)
			}
			mgr := installPluginFixture(t, a.cfg, root, true)
			if err := a.preparePlugins(); err != nil {
				t.Fatal(err)
			}
			if err := a.registerPluginTools(); err != nil {
				t.Fatal(err)
			}
			registered, ok := a.tools.Get(tc.name)
			if !ok || registered.Name != tc.name || registered.Permission != tool.PermApprove || !registered.RequiresContext ||
				registered.ContextDetailedHandler == nil || !isBrokeredPluginTool(tc.name) || !requiresCredentialToolApproval(tc.name) {
				t.Fatal("missing native approval-gated Google tool")
			}
			if _, ok := a.tools.Get(pluginStatusName(tc.plugin)); ok {
				t.Fatal("Google grant exposed a generic status tool")
			}

			parent, stop := context.WithTimeout(WithCredentialPrincipal(t.Context(), "alice"), 10*time.Second)
			defer stop()
			// The restricted transport uses its own dialer. Stop any attempted
			// refresh or API connection before DNS, without replacing global HTTP state.
			parent = httptrace.WithClientTrace(parent, &httptrace.ClientTrace{GetConn: func(string) {
				t.Fatal("Google request reached the transport")
			}})
			ctx, end := beginCredentialRun(sandbox.WithSnapshot(parent, &sandbox.Snapshot{Mode: sandbox.ModeDev, Root: t.TempDir()}))
			defer end()
			s, err := credentials.NewStore(a.cfg.HomeDir())
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			grant, err := ResolvePluginGrant(a.cfg.HomeDir(), tc.plugin)
			if err != nil || !grant.IsGoogleOAuth() {
				t.Fatal("missing trusted Google grant", err)
			}
			const id = "google-fixture"
			data := `{"client_id":"123-test.apps.googleusercontent.com","client_secret":"SYNTHETIC_CLIENT","refresh_token":"SYNTHETIC_REFRESH","scope":"https://www.googleapis.com/auth/` + tc.scope + `"}`
			if err := s.ImportGoogleOAuth(ctx, id, grant, []byte(data)); err != nil {
				t.Fatal(err)
			}
			bind := func() {
				t.Helper()
				if err := s.BindPlugin(ctx, grant.ForPrincipal("alice"), id); err != nil {
					t.Fatal(err)
				}
			}

			prompts, dispatches := 0, 0
			allow := false
			ctx = withHITLEmitter(ctx, func(ev ChatEvent) {
				if ev.Type != ChatEventApprovalRequired {
					return
				}
				prompts++
				if !allow || prompts != 1 || ev.Approval == nil || ev.Approval.Action != credentialAction ||
					ev.Approval.Tool != tc.name || ev.Approval.SessionID != sess.ID {
					t.Fatal("unexpected approval prompt")
				}
				reason := ev.Approval.Reason
				expected, _ := json.Marshal(tc.valid)
				if !strings.Contains(reason, string(expected)) || !strings.Contains(reason, googleManagedTools[tc.name].description) || !strings.Contains(reason, "刷新 Google 授权") || strings.Contains(reason, "仅返回状态") || strings.Contains(reason, "SYNTHETIC_") {
					t.Fatal("missing disclosure or secret in prompt")
				}
				if len(a.PendingApprovalsFor(WithCredentialPrincipal(ctx, "bob"))) != 0 {
					t.Fatal("another principal could see the prompt")
				}
				if _, err := a.RespondApproval(ctx, "runtime", ev.Approval.RequestID, "allow"); err != nil {
					t.Fatal(err)
				}
			})
			// Interpose only at the registry boundary, after the real one-shot
			// approval has succeeded. The original handler must reject stale state.
			original := registered.ContextDetailedHandler
			registered.ContextDetailedHandler = func(ex tool.ExecutionContext, args map[string]any) (tool.ToolCallResult, error) {
				dispatches++
				op, _ := ex.Context.Value(actionKey{}).(*credentials.Action)
				if !allow || prompts != 1 || dispatches != 1 || op == nil || op.Plugin == nil || !op.Plugin.SameInstallation(grant) ||
					op.Operation != tc.name || op.Principal != "alice" || op.Caller != "http/"+tc.plugin || op.Credential != id ||
					op.Scope != tc.plugin || !maps.Equal(op.Parameters, tc.valid) {
					t.Fatal("dispatch did not preserve the exact approved Google action")
				}
				switch tc.afterApproval {
				case "unbind", "rebind":
					if err := s.UnbindPluginFor(ctx, tc.plugin, "alice"); err != nil {
						t.Fatal(err)
					}
					if tc.afterApproval == "rebind" {
						bind()
					}
				case "cancel":
					end()
				case "disable":
					if err := mgr.Enable(tc.plugin, false); err != nil {
						t.Fatal(err)
					}
				default:
					t.Fatal("missing invalidation")
				}
				return original(ex, args)
			}

			denied := func(c context.Context, args map[string]any) {
				t.Helper()
				raw, err := json.Marshal(args)
				if err != nil {
					t.Fatal(err)
				}
				out, err := a.executeToolWithSessionDetailedContext(c, tc.name, string(raw), true, sess, "http")
				if err == nil || out.Output != "" || (!errors.Is(err, credentials.ErrRestricted) && !errors.Is(err, credentials.ErrGoogleArguments) && !errors.Is(err, context.Canceled)) {
					t.Fatal("expected a local Google policy rejection")
				}
			}
			denied(ctx, tc.valid) // Import alone grants no access.
			bind()
			denied(WithCredentialPrincipal(ctx, "bob"), tc.valid)
			denied(ctx, tc.invalid)
			for _, key := range []string{"credential_ref", "url", "operation"} {
				extra := maps.Clone(tc.valid)
				extra[key] = "other"
				denied(ctx, extra)
			}
			if prompts != 0 || dispatches != 0 {
				t.Fatal("invalid call reached approval or dispatch")
			}
			allow = true
			denied(ctx, tc.valid)
			if prompts != 1 || dispatches != 1 {
				t.Fatal("valid call did not pass through both approval and dispatch")
			}
		})
	}
}
