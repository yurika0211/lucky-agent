package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/yurika0211/luckyagent-tools/memory"
)

func TestHygieneExplicitBatchCannotBecomeUnrestricted(t *testing.T) {
	a := memoryCapAgent(t, DefaultMaxMemoryNoteBytes)
	for _, ids := range []string{"[]", "null", `[" "]`, `["valid",7]`, `"one,two"`} {
		input := `{"action":"hygiene","operation":"quarantine","dry_run":true,"ids":` + ids + "}"
		if _, err := a.executeToolWithSessionDetailed("memory", input, true, nil); err == nil || !strings.Contains(err.Error(), "ids") {
			t.Errorf("bad ids %s reached the backend: %v", ids, err)
		}
	}
	for _, input := range []string{
		`{"action":"hygiene","operation":"quarantine","dry_run":"true"}`,
		`{"action":"remember","mode":"supersede","dry_run":true,"content":"synthetic"}`,
		`{"action":"remember","mode":"supersede","supersedes":["one",null],"content":"synthetic"}`,
	} {
		if _, err := a.executeToolWithSessionDetailed("memory", input, true, nil); err == nil || !strings.Contains(err.Error(), "dry_run") && !strings.Contains(err.Error(), "supersedes") {
			t.Errorf("invalid batch accepted: %v", err)
		}
	}
	for _, op := range []string{"quarantine", "archive", "delete", "purge", "restore"} {
		if !requiresInteractiveApproval("memory", map[string]any{"action": "hygiene", "operation": op}) || !requiresInteractiveApproval("memory_hygiene", map[string]any{"action": op}) {
			t.Errorf("missing interactive approval for %q", op)
		}
		if requiresInteractiveApproval("memory", map[string]any{"action": "hygiene", "operation": op, "dry_run": true}) {
			t.Errorf("preview was treated as a mutation: %s", op)
		}
	}
}

func TestMemoryToolBatchPreviewAndSupersede(t *testing.T) {
	a := memoryCapAgent(t, DefaultMaxMemoryNoteBytes)
	ctx := context.Background()
	var ids []string
	for _, value := range []string{"amber", "jade", "silver"} {
		res, err := a.WriteMemory(ctx, memory.RememberRequest{Category: "fact", Content: "synthetic atlas " + value, Tier: memory.TierMedium, Importance: .65})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, res.ID)
	}
	preview := fmt.Sprintf(`{"action":"hygiene","operation":"quarantine","dry_run":true,"ids":[%q,%q]}`, ids[0], ids[1])
	out, err := a.executeToolWithSessionDetailed("memory", preview, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	var report memory.HygieneReport
	if err := json.Unmarshal([]byte(out.Output), &report); err != nil || report.Scanned != 2 || !report.DryRun || report.Quarantined != 0 {
		t.Fatalf("preview=%s err=%v", out.Output, err)
	}
	batch := func(old string) (detailedToolExecutionResult, error) {
		input := fmt.Sprintf(`{"action":"remember","mode":"supersede","format":"json","content":"synthetic atlas violet","category":"fact","supersedes":[%q,%q]}`, ids[0], old)
		return a.executeToolWithSessionDetailed("memory", input, true, nil)
	}
	count := a.memory.Count()
	if _, err := batch("missing"); err == nil || !strings.Contains(err.Error(), "upsert_state") || a.memory.Count() != count {
		t.Fatalf("partial write or missing hint: %v", err)
	}
	for _, id := range ids {
		e, err := a.memory.Get(id)
		if err != nil || e.Status != "active" {
			t.Fatalf("partial state transition: %v", err)
		}
	}
	out, err = batch(ids[1])
	if err != nil {
		t.Fatal(err)
	}
	var saved struct {
		ID         string
		Superseded []string
	}
	if err = json.Unmarshal([]byte(out.Output), &saved); err != nil || saved.ID == "" || len(saved.Superseded) != 2 {
		t.Fatalf("batch=%s err=%v", out.Output, err)
	}
	results, err := a.RecallMemory(ctx, memory.RecallRequest{Query: "atlas", Options: memory.SearchOptions{SkipAccessStats: true, Limit: 10}})
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]bool{}
	for _, hit := range results {
		found[hit.Entry.ID] = true
	}
	if found[ids[0]] || found[ids[1]] || !found[ids[2]] || !found[saved.ID] {
		t.Fatalf("unexpected recall set: %v", found)
	}
	for i, id := range ids[:2] {
		e, err := a.memory.Get(id)
		if err != nil || e.Status != "superseded" || e.Content != "synthetic atlas "+[]string{"amber", "jade"}[i] {
			t.Fatalf("lost history: %+v %v", e, err)
		}
	}
}

func TestHygieneTargetedQuarantineAndRestore(t *testing.T) {
	a := memoryCapAgent(t, DefaultMaxMemoryNoteBytes)
	var ids []string
	for _, value := range []string{"v2.3.1", "v3.4.1"} {
		saved, err := a.WriteMemory(context.Background(), memory.RememberRequest{Category: "fact", Content: "synthetic latest version: " + value, Tier: memory.TierLong, Importance: .6})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, saved.ID)
	}
	call := func(operation string, preview bool) memory.HygieneReport {
		t.Helper()
		input := fmt.Sprintf(`{"action":"hygiene","operation":%q,"ids":[%q],"dry_run":%t}`, operation, ids[0], preview)
		out, err := a.executeToolWithSessionDetailed("memory", input, true, nil)
		if err != nil {
			t.Fatal(err)
		}
		var report memory.HygieneReport
		if err := json.Unmarshal([]byte(out.Output), &report); err != nil {
			t.Fatal(err)
		}
		return report
	}
	check := func(status string) {
		t.Helper()
		for i, id := range ids {
			want := status
			if i == 1 {
				want = "active"
			}
			entry, err := a.memory.Get(id)
			if err != nil || entry.Status != want || entry.Content != "synthetic latest version: "+[]string{"v2.3.1", "v3.4.1"}[i] {
				t.Fatalf("entry=%+v expected status %s err=%v", entry, want, err)
			}
		}
	}
	if r := call("quarantine", true); !r.DryRun || len(r.Findings) != 1 || r.Findings[0].ID != ids[0] || r.Findings[0].Reason != "stale_snapshot" {
		t.Fatalf("preview=%+v", r)
	}
	check("active")
	if r := call("quarantine", false); r.Quarantined != 1 {
		t.Fatalf("quarantine=%+v", r)
	}
	check("archived")
	if r := call("restore", false); r.Restored != 1 {
		t.Fatalf("restore=%+v", r)
	}
	check("active")
}
