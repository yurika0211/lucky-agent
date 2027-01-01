package agent

import (
	"encoding/json"
	"github.com/yurika0211/luckyagent-runtime/provider"
	"testing"
)

func TestNativeDelegationOrdinaryArguments(t *testing.T) {
	d := parseDelegationIntent("开个 subagent 写总结")
	if !d.requested {
		t.Fatal("missing delegation intent")
	}
	for _, cmd := range []string{"git log --grep=codex", "git log --grep='claude-code'", "rg -n 'gemini' README.md", "cat docs/copilot.md"} {
		args, _ := json.Marshal(map[string]string{"command": cmd})
		if _, blocked := d.block(provider.ToolCall{Name: "terminal", Arguments: string(args)}); blocked {
			t.Errorf("blocked ordinary data: %s", cmd)
		}
	}
}

func TestNativeDelegationStillGuardsExecutablePositions(t *testing.T) {
	for _, intent := range []string{"启动一个子代理", "please start a subagent", "不要启动子代理", "how to use subagent"} {
		d := parseDelegationIntent(intent)
		if !d.requested && !d.inspectOnly {
			t.Fatalf("fixture intent not recognized: %q", intent)
		}
		for _, cmd := range []string{"codex exec", "/usr/bin/claude-code", "env DEBUG=1 gemini", "npx @openai/codex", "rg --pre=codex x", "rg '--pre=codex' x", "rg -e -- --pre=codex x", "git -c core.pager=codex log", "git log --grep=example; codex", "cat docs/example | aider", "rg $(copilot) README", "cat docs/safe\nclaude", "sh -c 'codex exec'", "unknown-wrapper --mode=codex"} {
			raw, _ := json.Marshal(map[string]string{"command": cmd})
			if _, blocked := d.block(provider.ToolCall{Name: "terminal", Arguments: string(raw)}); !blocked {
				t.Errorf("unexpected approval of %q for %q", cmd, intent)
			}
		}
	}
}
