package agent

import (
	"context"
	"github.com/yurika0211/luckyagent-runtime/credentials"
	"github.com/yurika0211/luckyagent-runtime/tool"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCredentialActionApproval(t *testing.T) {
	a, sess, _ := phase1Agent(t)
	store, err := credentials.NewStore(a.cfg.HomeDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx, cancel := context.WithTimeout(WithCredentialPrincipal(context.Background(), "device-a"), 6*time.Second)
	defer cancel()
	if err = store.Put(ctx, "demo", "generic", "default", "SYNTHETIC_PRIVATE"); err != nil {
		t.Fatal(err)
	}
	args := map[string]any{"credential_ref": "demo", "command_template": "true"}
	authorize := func(decision string, auto bool) {
		t.Helper()
		scoped, e := a.actionContext(ctx, sess, "http", terminalFactory, args, nil)
		if e != nil {
			t.Fatal(e)
		}
		done := make(chan bool, 1)
		go func() {
			ok, _, err := a.gateToolApproval(scoped, sess.ID, terminalFactory, args, auto)
			done <- ok && err == nil
		}()
		if decision != "" {
			for len(a.hitl.list()) == 0 {
				select {
				case <-time.After(5 * time.Millisecond):
				case <-ctx.Done():
					t.Fatal("missing approval")
				case <-done:
					t.Fatal("unapproved automatic execution")
				}
			}
			p := a.hitl.list()[0]
			if len(a.PendingApprovalsFor(ctx)) != 1 || len(a.PendingApprovalsFor(WithCredentialPrincipal(ctx, "foreign"))) != 0 {
				t.Fatal("cross-principal prompt")
			}
			if len(p.Options) != 4 {
				t.Fatal("options")
			}
			if _, e := a.RespondApprovalWithInput(context.Background(), "runtime", p.ID, decision, ""); e == nil {
				t.Fatal("foreign principal")
			}
			if _, e := a.RespondApprovalWithInput(ctx, "runtime", p.ID, decision, ""); e != nil {
				t.Fatal(e)
			}
		}
		select {
		case result := <-done:
			if result != (decision != "deny") {
				t.Fatal("wrong result", decision)
			}
		case <-ctx.Done():
			t.Fatal("unexpected prompt")
		}
	}
	authorize("allow", true)
	authorize("allow_session", false)
	authorize("", true)
	sess = a.sessions.New()
	authorize("allow_always", true)
	sess = a.sessions.New()
	authorize("", false)
	args["command_template"] = "false"
	authorize("deny", true)
	args["command_template"] = "true"
	rules, err := store.Rules(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rules {
		if err = store.RevokeRule(ctx, r.ID); err != nil {
			t.Fatal(err)
		}
	}
	authorize("deny", true)
}
func TestPluginGrantTrustedSnapshot(t *testing.T) {
	cfg := pluginTestConfig(t)
	root := t.TempDir()
	doc := `{"name":"demo","version":"1.0.0","credential_requirement":{"kind":"managed_http","service":"calendar","purpose":"events","permission":"http.read_status","field":"access_token","scope":"work"}}`
	if err := os.WriteFile(filepath.Join(root, "plugin.json"), []byte(doc), 0600); err != nil {
		t.Fatal(err)
	}
	mgr := installPluginFixture(t, cfg, root, true)
	g, err := ResolvePluginGrant(cfg.HomeDir(), "demo")
	if err != nil || g.Scope != "work" {
		t.Fatal(err)
	}
	if err = mgr.Enable("demo", false); err != nil {
		t.Fatal(err)
	}
	if _, err = ResolvePluginGrant(cfg.HomeDir(), "demo"); err == nil {
		t.Fatal("disabled plugin accepted")
	}
}

func TestCredentialApprovedParamsStayFrozen(t *testing.T) {
	a, sess, _ := phase1Agent(t)
	s, err := credentials.NewStore(a.cfg.HomeDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := WithCredentialPrincipal(context.Background(), "synthetic")
	if s.Put(ctx, "fixture", "generic", "default", "SYNTHETIC") != nil {
		t.Fatal("fixture")
	}
	args := map[string]any{"credential_ref": "fixture", "command_template": "true"}
	scoped, err := a.actionContext(ctx, sess, "http", terminalFactory, args, nil)
	if err != nil {
		t.Fatal(err)
	}
	op := scoped.Value(actionKey{}).(*credentials.Action)
	if err = s.Remember(ctx, *op, "allow_session"); err != nil {
		t.Fatal(err)
	}
	args["_cwd"] = "/synthetic"
	args["_env"] = map[string]string{"TEST": "synthetic"}
	if ok, err := s.RuleDecision(ctx, *op); err != nil || !ok {
		t.Fatal("shell metadata mutated the approved action")
	}
}

func TestCredentialPluginDispatchIdentity(t *testing.T) {
	a, sess, _ := phase1Agent(t)
	http := tool.NewEphemeralCredentialToolService(a.cfg.HomeDir())
	http.RegisterTools(a.tools)
	a.registerCredentialLookup()
	root := t.TempDir()
	doc := `{"name":"demo","version":"1.0.0","credential_requirement":{"kind":"managed_http","service":"calendar","purpose":"events","permission":"http.read_status","field":"access_token","scope":"work"}}`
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
	s, err := credentials.NewStore(a.cfg.HomeDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	parent := WithCredentialPrincipal(context.Background(), "alice")
	ctx, end := beginCredentialRun(parent)
	defer end()
	profile := `{"recipe":{"alias":"agenda","service":"calendar","purpose":"events","host":"api.example.com","path":"/list","method":"GET","auth_type":"bearer","scope":"work"},"value":"SYNTHETIC_PRIVATE"}`
	if s.ImportHTTP(ctx, "agenda", []byte(profile)) != nil {
		t.Fatal("fixture")
	}
	name := pluginStatusName("demo")
	g, err := ResolvePluginGrant(a.cfg.HomeDir(), "demo")
	if err != nil {
		t.Fatal(err)
	}
	args := map[string]any{"scope": "work"}
	check := func(c context.Context, name string, params map[string]any, want bool) {
		t.Helper()
		p, err := a.pluginApprovalFor(c, sess, "http", name, params)
		if (err == nil) != want {
			t.Fatal("dispatch", name, want)
		}
		if want {
			scoped, err := a.actionContext(c, sess, "http", name, params, p)
			if err != nil {
				t.Fatal(err)
			}
			op := scoped.Value(actionKey{}).(*credentials.Action)
			if op.Credential != "agenda" || op.Operation != "http.read_status" || op.Caller != "http/demo" {
				t.Fatal("grant did not come from binding")
			}
			if err = s.Remember(c, *op, "allow_session"); err != nil {
				t.Fatal(err)
			}
		}
	}
	check(ctx, name, args, false)
	if s.BindPlugin(ctx, g.ForPrincipal("alice"), "agenda") != nil {
		t.Fatal("bind")
	}
	check(ctx, name, args, true)
	check(parent, name, args, false)
	check(WithCredentialPrincipal(ctx, "bob"), name, args, false)
	check(ctx, pluginStatusName("other"), args, false)
	for _, k := range []string{"credential_id", "credential_ref", "plugin", "method", "url", "operation"} {
		check(ctx, name, map[string]any{"scope": "work", k: "guessed"}, false)
	}
	if err = mgr.Enable("demo", false); err != nil {
		t.Fatal(err)
	}
	check(ctx, name, args, false)
	end()
	if activeBrokerRun(context.WithoutCancel(ctx)) != nil {
		t.Fatal("stale broker run")
	}
}
