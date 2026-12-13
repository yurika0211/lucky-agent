package agent

import (
	"strings"
	"testing"

	"github.com/yurika0211/luckyagent-runtime/sandbox"
)

func TestRestrictedSandboxModesUseTheSessionWorkspace(t *testing.T) {
	root := t.TempDir()
	for _, mode := range []sandbox.Mode{sandbox.ModeWorkspaceWrite} {
		snapshot, err := sandbox.Prepare(mode, root)
		if err != nil {
			t.Fatal(err)
		}
		if !snapshot.Restricted() || snapshot.Root != root || snapshot.OriginalRoot != root {
			t.Fatalf("mode %q did not preserve the workspace: %+v", mode, snapshot)
		}
		snapshot.Close()
	}
}

func TestSandboxModeMissingFileDoesNotPrepareHost(t *testing.T) {
	home := t.TempDir()
	mgr, err := sandbox.NewManager(home)
	if err != nil {
		t.Fatal(err)
	}
	a := &Agent{sandbox: mgr}
	if mode, err := a.SandboxModeOrError(); err == nil || mode != sandbox.ModeUnknown {
		t.Fatalf("missing mode = %s err=%v", mode, err)
	}
	if _, err := a.sandboxSnapshot(nil); err == nil {
		t.Fatal("missing mode prepared a snapshot")
	}
	if err := mgr.Set(sandbox.ModeDev); err != nil {
		t.Fatal(err)
	}
	snap, err := a.sandboxSnapshot(nil)
	if err != nil || snap == nil || snap.Mode != sandbox.ModeDev {
		t.Fatalf("explicit dev = %+v err=%v", snap, err)
	}
}

func TestSandboxModePromptNamesHostShellForDev(t *testing.T) {
	dev := sandboxModePrompt(sandbox.ModeDev)
	if !strings.Contains(dev, "host sh -c") || !strings.Contains(dev, "No OS jail") || !strings.Contains(dev, "not a sandbox") {
		t.Fatalf("dev prompt does not name the host shell: %s", dev)
	}
	restricted := sandboxModePrompt(sandbox.ModeWorkspaceWrite)
	if !strings.Contains(restricted, "OS jail") || strings.Contains(restricted, "host sh -c") {
		t.Fatalf("workspace-write prompt lost the boundary: %s", restricted)
	}
	unknown := sandboxModePrompt(sandbox.ModeUnknown)
	if !strings.Contains(unknown, "not authorized") || strings.Contains(unknown, "dev.") || strings.Contains(unknown, "host sh -c") {
		t.Fatalf("unknown mode prompt claims a default: %s", unknown)
	}
	prompt := (&Agent{}).buildSystemPromptWithOptions(nil, systemPromptOptions{OmitProjectContext: true})
	if !strings.Contains(prompt, "Execution boundary: not authorized") {
		t.Fatal("standing prompt without a mode file must not claim dev")
	}
}

func authorizeTestAgentSandbox(t *testing.T, a *Agent) {
	t.Helper()
	if a.sandbox == nil {
		mgr, err := sandbox.NewManager(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		a.sandbox = mgr
	}
	if err := a.sandbox.Set(sandbox.ModeDev); err != nil {
		t.Fatal(err)
	}
}
