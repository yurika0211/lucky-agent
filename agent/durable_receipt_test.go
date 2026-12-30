package agent

import (
	"errors"
	"testing"

	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/turn"
	"github.com/yurika0211/luckyagent-tools/autonomy"
)

func TestDurableGuardReceipt(t *testing.T) {
	call := provider.ToolCall{ID: "first", Name: "terminal", Arguments: "{}"}
	for _, denied := range []bool{true, false} {
		e := durableToolEvidence{Arguments: "redacted", GuardDenied: denied, SchemaQueued: denied}
		e.Result.Output = "Error: tool_schema_queued"
		e.Result.Metadata = map[string]any{"schema_queued": true, "guard_denied": true}
		data, err := e.encode(nil)
		if err != nil {
			t.Fatal(err)
		}
		got, err := restoreDurableEvidence(turn.DurableOperation{Detail: data}, call.Arguments, nil)
		if err != nil {
			t.Fatal(err)
		}
		obs := got.observation(call)
		if obs.ToolCall.ID != call.ID || obs.Result != e.Result.Output || got.Arguments != e.Arguments || obs.schemaQueued != denied || obs.guardDenied != denied {
			t.Fatalf("incorrect restored guard decision: %+v", obs)
		}
	}
	old, err := restoreDurableEvidence(turn.DurableOperation{Output: "plain"}, "original", nil)
	if err != nil || old.Result.Output != "plain" || old.Arguments != "original" || old.GuardDenied || old.SchemaQueued {
		t.Fatalf("legacy receipt: %+v, %v", old, err)
	}
	if _, err := restoreDurableEvidence(turn.DurableOperation{Detail: []byte("{")}, "", nil); !errors.Is(err, autonomy.ErrBlocked) {
		t.Fatalf("corrupt receipt should block replay: %v", err)
	}
}
