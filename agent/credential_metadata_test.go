package agent

import (
	"context"
	"github.com/yurika0211/luckyagent-runtime/credentials"
	"github.com/yurika0211/luckyagent-runtime/tool"
	"strings"
	"testing"
	"time"
)

func TestCredentialMetadataSessionGate(t *testing.T) {
	a, first, _ := phase1Agent(t)
	home := a.cfg.HomeDir()
	svc := tool.NewEphemeralCredentialTerminalToolService(home)
	svc.RegisterTools(a.tools)
	a.registerCredentialLookup()
	s, err := credentials.NewStore(home)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	if err = s.Put(ctx, "admin-demo", "generic", "", "SYNTHETIC_PRIVATE"); err != nil {
		t.Fatal(err)
	}
	s.Close()
	second := a.sessions.New()
	c := &capabilityTurn{session: second.ID}
	if _, ok := c.index(a)["tool:"+metadataTool]; !ok {
		t.Fatal("lookup missing")
	}
	query := map[string]any{"query": "admin"}
	f, _ := parseLookup(query)
	exec := tool.ExecutionContext{Context: ctx, SessionID: second.ID, Source: "http", AutoApprove: true}
	if _, err = a.findCredentialMetadata(exec, query); err == nil {
		t.Fatal("no approval")
	}
	for _, p := range []TurnScope{{Platform: "telegram"}, {Platform: "http", SenderID: "guest"}, {ChatType: "group"}} {
		if a.lookupAllowed(withPluginCallPolicy(ctx, LoopConfig{}, p, ""), second, "http", f) {
			t.Fatal("unbound actor")
		}
	}
	if a.lookupAllowed(withPluginCallPolicy(ctx, LoopConfig{DisabledTools: []string{terminalFactory}}, TurnScope{}, ""), second, "http", f) || a.lookupAllowed(ctx, second, "autonomy", f) {
		t.Fatal("policy bypass")
	}
	grant := &lookupApproval{owner: a, session: second, source: "http", home: home, filter: f}
	exec.Context = context.WithValue(ctx, metadataKey{}, grant)
	other, _, _ := phase1Agent(t)
	if _, err = other.findCredentialMetadata(exec, query); err == nil {
		t.Fatal("cross-connection approval")
	}
	exec.SessionID = first.ID
	if _, err = a.findCredentialMetadata(exec, query); err == nil {
		t.Fatal("cross-session approval")
	}
	exec.SessionID = second.ID
	if _, err = a.findCredentialMetadata(exec, map[string]any{"query": "admin", "scope": "other"}); err == nil {
		t.Fatal("scope substitution")
	}
	if _, err = a.findCredentialMetadata(exec, query); err != nil {
		t.Fatal(err)
	}
	if _, err = a.findCredentialMetadata(exec, query); err == nil {
		t.Fatal("replayed grant")
	}
	for _, decision := range []string{"deny", "allow"} {
		type outcome struct {
			out string
			err error
		}
		done := make(chan outcome, 1)
		go func() {
			r, err := a.executeToolWithSessionDetailedContext(ctx, metadataTool, `{"query":"admin"}`, true, second, "http")
			done <- outcome{r.Output, err}
		}()
		for len(a.hitl.list()) == 0 && ctx.Err() == nil {
			time.Sleep(time.Millisecond)
		}
		pending := a.hitl.list()
		if len(pending) != 1 || pending[0].SessionID != second.ID {
			t.Fatal("missing lookup approval")
		}
		if _, err = a.hitl.Resolve(pending[0].ID, decision, ""); err != nil {
			t.Fatal(err)
		}
		r := <-done
		if (r.err == nil) != (decision == "allow") || strings.Contains(r.out, "admin-demo") != (decision == "allow") || strings.Contains(r.out, "SYNTHETIC_PRIVATE") || len(svc.VisibleTools(second.ID)) != 0 {
			t.Fatal("unexpected result", r.err)
		}
	}
	if err = a.tools.SetPermissionOverride(metadataTool, tool.PermDeny); err != nil {
		t.Fatal(err)
	}
	if _, ok := c.index(a)["tool:"+metadataTool]; ok || a.lookupAllowed(ctx, second, "http", f) {
		t.Fatal("denied tool visible")
	}
}
