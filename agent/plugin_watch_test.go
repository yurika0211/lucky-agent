package agent

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	plugins "github.com/yurika0211/luckyagent-plugins"
	"github.com/yurika0211/luckyagent-runtime/tool"
)

func TestPluginReloadKeepsPreviousGenerationWhenBundleBreaks(t *testing.T) {
	cfg := pluginTestConfig(t)
	root := pluginFixture(t, map[string]string{
		"skills/review/SKILL.md": "---\nname: review\ndescription: Review changed code\n---\nInspect the requested code.",
	})
	mgr := installPluginFixture(t, cfg, root, false)
	a := &Agent{cfg: cfg, tools: tool.NewRegistry()}
	if err := a.preparePlugins(); err != nil {
		t.Fatal(err)
	}
	if err := a.registerPluginTools(); err != nil {
		t.Fatal(err)
	}
	if len(a.PluginCommands()) != 0 && !containsSkill(a, "fixture:review") {
		t.Fatal("plugin skill missing")
	}
	installed, err := mgr.Get("fixture")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(installed.Bundle.Root, ".lucky-plugin", "plugin.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := a.ReloadPlugins(); err == nil {
		t.Fatal("broken bundle replaced the generation")
	}
	if !containsSkill(a, "fixture:review") {
		t.Fatal("previous plugin skill disappeared")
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

func TestPluginWatchReloadsSettledInstall(t *testing.T) {
	cfg := pluginTestConfig(t)
	a := &Agent{cfg: cfg, tools: tool.NewRegistry()}
	if err := a.preparePlugins(); err != nil {
		t.Fatal(err)
	}
	stop := a.StartPluginWatch(30 * time.Millisecond)
	defer stop()
	time.Sleep(50 * time.Millisecond)
	root := pluginFixture(t, map[string]string{
		"skills/review/SKILL.md": "---\nname: review\ndescription: Review\n---\nSee the diff.",
	})
	installPluginFixture(t, cfg, root, false)
	deadline := time.Now().Add(700 * time.Millisecond)
	for time.Now().Before(deadline) {
		if containsSkill(a, "fixture:review") {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("settled install did not become visible")
}

func containsSkill(a *Agent, name string) bool {
	for _, skill := range a.Skills() {
		if skill != nil && skill.Name == name {
			return true
		}
	}
	return false
}
