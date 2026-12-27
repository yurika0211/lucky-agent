package agent

import (
	"testing"

	"github.com/yurika0211/luckyagent-runtime/provider"
)

func TestProjectRulesReminderPreservesSystemDocuments(t *testing.T) {
	original := []provider.Message{
		{Role: "system", Content: "Keep this policy. Examples can contain " + projectRulesReminderMarker + "."},
		{Role: "system", Content: projectRulesReminderMarker + "\nDocument quoting the marker."},
		{Role: "user", Content: projectRulesReminderMarker},
		{Role: "assistant", Content: projectRulesReminderMarker},
		{Role: "tool", Content: projectRulesReminderMarker},
		{Role: "user", Content: "current request"},
	}
	old := renderProjectRulesReminder("AGENTS.md", "v1")
	fresh := renderProjectRulesReminder("AGENTS.md", "v2")
	got := injectProjectRulesReminder(injectProjectRulesReminder(original, old), fresh)
	if len(got) != len(original)+1 {
		t.Fatalf("got %d messages, want %d, preserving system documents", len(got), len(original)+1)
	}
	for i, want := range original[:len(original)-1] {
		if got[i].Role != want.Role || got[i].Content != want.Content {
			t.Fatalf("message %d changed", i)
		}
	}
	if got[len(got)-2].Content != fresh || got[len(got)-1].Content != "current request" {
		t.Fatal("the refreshed reminder must immediately precede the current request")
	}
}
