package agent

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/yurika0211/luckyagent-runtime/credentials"
	"github.com/yurika0211/luckyagent-runtime/tool"
)

func TestNetEaseMailNativeDispatchAndBinding(t *testing.T) {
	a, sess, _ := phase1Agent(t)
	http := tool.NewEphemeralCredentialToolService(a.cfg.HomeDir())
	http.RegisterTools(a.tools)
	a.registerCredentialLookup()
	root := t.TempDir()
	doc := `{"name":"netease-mail","version":"0.2.0","credential_requirement":{"kind":"managed_mail","service":"netease-mail","purpose":"inbox-read","scope":"netease-mail","field":"client_code","permission":"netease_mail.read"}}`
	if err := os.WriteFile(filepath.Join(root, "plugin.json"), []byte(doc), 0600); err != nil {
		t.Fatal(err)
	}
	mgr := installPluginFixture(t, a.cfg, root, true)
	if err := a.preparePlugins(); err != nil {
		t.Fatal(err)
	}
	if err := a.registerPluginTools(); err != nil {
		t.Fatal(err)
	}
	ctx, end := beginCredentialRun(WithCredentialPrincipal(context.Background(), "alice"))
	defer end()
	s, err := credentials.NewStore(a.cfg.HomeDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.PutConfirmed(ctx, "mail-fixture", credentials.NetEaseMailKind, credentials.NetEaseMailScope,
		[]byte(`{"account":"synthetic@163.com","client_code":"TEST123456789012"}`)); err != nil {
		t.Fatal(err)
	}
	g, err := ResolvePluginGrant(a.cfg.HomeDir(), credentials.NetEaseMailPlugin)
	if err != nil || !g.IsNetEaseMail() {
		t.Fatal("missing trusted grant", err)
	}
	names := map[string]string{}
	for name, spec := range neteaseMailSpecs {
		names[spec.Name] = name
		installed, ok := a.tools.Get(name)
		if !ok || installed.Permission != tool.PermApprove || !installed.RequiresContext || !isBrokeredPluginTool(name) || !requiresCredentialToolApproval(name) {
			t.Fatal("native tool not gated", name)
		}
		if _, err := installed.Handler(map[string]any{}); err == nil {
			t.Fatal("legacy handler bypass")
		}
		if _, err := installed.ContextDetailedHandler(tool.ExecutionContext{Context: ctx, SessionID: sess.ID, Source: "http"}, map[string]any{}); err == nil {
			t.Fatal("missing context approval accepted")
		}
	}
	if len(names) != 3 {
		t.Fatal("unexpected native tool count")
	}
	status := names[credentials.NetEaseMailStatus]
	if _, err := a.pluginApprovalFor(ctx, sess, "http", status, map[string]any{}); err == nil {
		t.Fatal("unbound call passed")
	}
	if err := s.BindPlugin(ctx, g.ForPrincipal("alice"), "mail-fixture"); err != nil {
		t.Fatal(err)
	}
	for op, params := range map[string]map[string]any{
		credentials.NetEaseMailStatus: {},
		credentials.NetEaseMailSearch: {"query": "report", "unread_only": true, "limit": float64(5)},
		credentials.NetEaseMailRead:   {"uid": float64(20), "uidvalidity": float64(77), "max_chars": float64(100)},
	} {
		name := names[op]
		p, err := a.pluginApprovalFor(ctx, sess, "http", name, params)
		if err != nil {
			t.Fatal(err)
		}
		scoped, err := a.actionContext(ctx, sess, "http", name, params, p)
		if err != nil {
			t.Fatal(err)
		}
		approval := scoped.Value(actionKey{}).(*credentials.Action)
		if approval.Operation != op || approval.Scope != credentials.NetEaseMailScope || approval.Credential != "mail-fixture" || approval.Caller != "http/netease-mail" {
			t.Fatal("wrong operation binding")
		}
		if err := s.Remember(ctx, *approval, "allow_session"); err != nil {
			t.Fatal(err)
		}
		if allowed, err := s.RuleDecision(ctx, *approval); err != nil || !allowed {
			t.Fatal("scoped rule rejected", err)
		}
		changed := *approval
		changed.Session = "new-epoch"
		if allowed, err := s.RuleDecision(ctx, changed); err != nil || allowed {
			t.Fatal("session rule escaped", err)
		}
		if _, err := a.pluginApprovalFor(WithCredentialPrincipal(ctx, "bob"), sess, "http", name, params); err == nil {
			t.Fatal("foreign principal")
		}
	}
	for _, bad := range []map[string]any{{"credential_ref": "guessed"}, {"host": "example.test"}, {"account": "guessed"}} {
		if _, err := a.pluginApprovalFor(ctx, sess, "http", status, bad); err == nil {
			t.Fatal("arbitrary fields accepted")
		}
	}
	if err := mgr.Enable(credentials.NetEaseMailPlugin, false); err != nil {
		t.Fatal(err)
	}
	if _, err := a.pluginApprovalFor(ctx, sess, "http", status, map[string]any{}); err == nil {
		t.Fatal("disabled plugin approved")
	}
	end()
	if activeBrokerRun(context.WithoutCancel(ctx)) != nil {
		t.Fatal("expired run")
	}
}

func TestNetEaseMailSecureCredentialForm(t *testing.T) {
	args := map[string]any{"id": "personal-mail", "kind": credentials.NetEaseMailKind, "scope": credentials.NetEaseMailScope, "prompt": "untrusted"}
	fields, err := credentialFormFields(args)
	if err != nil || fields.kind != credentials.NetEaseMailKind || fields.prompt == "untrusted" {
		t.Fatal("form was not specialized", err)
	}
	args["bind"] = "chat"
	if _, err := credentialFormFields(args); err == nil {
		t.Fatal("mail bound as model secret")
	}
	delete(args, "bind")
	args["scope"] = "default"
	if _, err := credentialFormFields(args); err == nil {
		t.Fatal("mail allowed arbitrary scope")
	}
}
