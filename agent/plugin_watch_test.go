package agent

import (
	"context"
	"testing"
	"time"

	plugins "github.com/yurika0211/luckyagent-plugins"
	"github.com/yurika0211/luckyagent-runtime/tool"
)

func TestPluginPreparedGenerationExposesSkill(t *testing.T) {
	cfg := pluginTestConfig(t)
	root := pluginFixture(t, map[string]string{
		"skills/review/SKILL.md": "---\nname: review\ndescription: Review changed code\n---\nInspect the requested code.",
	})
	installPluginFixture(t, cfg, root, false)
	a := &Agent{cfg: cfg, tools: tool.NewRegistry()}
	if err := a.preparePlugins(); err != nil {
		t.Fatal(err)
	}
	if err := a.registerPluginTools(); err != nil {
		t.Fatal(err)
	}
	if !containsSkill(a, "fixture:review") {
		t.Fatal("plugin skill missing")
	}
}

func TestPluginReloadDropsRemovedToolsAndDoesNotInheritTrust(t *testing.T) {
	cfg := pluginTestConfig(t)
	root := pluginFixture(t, map[string]string{
		"skills/check/SKILL.md": "# check\n\nCheck.\n\n## Tools\n\n- `echo`: Echo\n",
	})
	mgr := installPluginFixture(t, cfg, root, true)
	a := &Agent{cfg: cfg, tools: tool.NewRegistry()}
	if err := a.preparePlugins(); err != nil || a.registerPluginTools() != nil {
		t.Fatal("prepare")
	}
	if _, ok := a.Tools().Get("plugin_fixture_check_echo"); !ok {
		t.Fatal("trusted tool missing")
	}
	if err := mgr.Remove("fixture"); err != nil {
		t.Fatal(err)
	}
	if err := a.ReloadPlugins(); err != nil {
		t.Fatal(err)
	}
	if _, ok := a.Tools().Get("plugin_fixture_check_echo"); ok {
		t.Fatal("removed plugin tool stayed registered")
	}
	again := pluginFixture(t, map[string]string{
		"skills/check/SKILL.md": "# check\n\nCheck.\n\n## Tools\n\n- `echo`: Echo\n",
	})
	if _, err := mgr.Install(context.Background(), again, plugins.InstallOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := a.ReloadPlugins(); err != nil {
		t.Fatal(err)
	}
	if _, ok := a.Tools().Get("plugin_fixture_check_echo"); ok {
		t.Fatal("untrusted reinstall inherited executable tools")
	}
	if !containsSkill(a, "fixture:check") {
		t.Fatal("untrusted skill text missing")
	}
}

func TestPluginReloadLeavesInFlightRunOnPreviousGeneration(t *testing.T) {
	cfg := pluginTestConfig(t)
	root := pluginFixture(t, map[string]string{
		"commands/Review.md": "---\ndescription: Review\n---\nOLD",
	})
	mgr := installPluginFixture(t, cfg, root, false)
	a := &Agent{cfg: cfg, tools: tool.NewRegistry()}
	if err := a.preparePlugins(); err != nil {
		t.Fatal(err)
	}
	ctx := withPluginGeneration(context.Background(), a.currentPlugins())
	if !a.HasPluginCommand("/fixture:Review") {
		t.Fatal("command missing")
	}
	if err := mgr.Remove("fixture"); err != nil {
		t.Fatal(err)
	}
	if err := a.ReloadPlugins(); err != nil {
		t.Fatal(err)
	}
	if a.HasPluginCommand("/fixture:Review") {
		t.Fatal("new generation still advertises the removed command")
	}
	pinned := a.pluginsFrom(ctx)
	if pinned == nil || pinned.commands["fixture:Review"].Content == "" || pinned.commands["fixture:Review"].Content == a.currentPlugins().commands["fixture:Review"].Content && len(a.currentPlugins().commands) != 0 {
		t.Fatal("in-flight generation changed")
	}
	if _, ok := pinned.commands["fixture:Review"]; !ok {
		t.Fatal("in-flight generation lost the command")
	}
}

func TestPluginPollerDebouncesAChangeUntilItSettles(t *testing.T) {
	p := &pluginPoller{interval: time.Second, last: "a"}
	t0 := time.Unix(1000, 0)
	steps := []struct {
		at      time.Duration
		current string
		reload  bool
	}{
		{0, "a", false},                       // unchanged
		{time.Second, "b", false},             // first sighting starts the window
		{2 * time.Second, "c", false},         // still moving: window restarts
		{2500 * time.Millisecond, "c", false}, // settled but window not over
		{3 * time.Second, "c", true},          // settled for a full interval
	}
	for i, step := range steps {
		if got := p.observe(step.current, t0.Add(step.at)); got != step.reload {
			t.Fatalf("step %d: reload=%v, want %v", i, got, step.reload)
		}
	}
	p.settled("c")
	if p.observe("c", t0.Add(4*time.Second)) {
		t.Fatal("reloaded again for a fingerprint already handled")
	}
	if p.observe("b", t0.Add(5*time.Second)); p.observe("a", t0.Add(6*time.Second)) {
		t.Fatal("a change that reverted before settling reloaded")
	}
}

func TestPluginWatchReloadsSettledInstall(t *testing.T) {
	cfg := pluginTestConfig(t)
	a := &Agent{cfg: cfg, tools: tool.NewRegistry()}
	if err := a.preparePlugins(); err != nil {
		t.Fatal(err)
	}
	stop := a.StartPluginWatch(10 * time.Millisecond)
	defer stop()
	// The baseline is the published generation, so it does not matter whether
	// the install lands before or after the first tick.
	root := pluginFixture(t, map[string]string{
		"skills/review/SKILL.md": "---\nname: review\ndescription: Review\n---\nSee the diff.",
	})
	installPluginFixture(t, cfg, root, false)
	// No timing assumption: wait for the outcome, failing only after a bound
	// far beyond any scheduling delay.
	deadline := time.Now().Add(30 * time.Second)
	for !containsSkill(a, "fixture:review") {
		if time.Now().After(deadline) {
			t.Fatal("settled install did not become visible")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func containsSkill(a *Agent, name string) bool {
	for _, skill := range a.Skills() {
		if skill != nil && skill.Name == name {
			return true
		}
	}
	return false
}
