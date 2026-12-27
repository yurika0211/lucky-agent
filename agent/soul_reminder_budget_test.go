package agent

import (
	"strings"
	"testing"

	"github.com/yurika0211/luckyagent-runtime/provider"
	"github.com/yurika0211/luckyagent-runtime/soul"
)

func TestSoulReminderUsesOnlyCompletePinnedPersona(t *testing.T) {
	sess := newReminderTestSession(t, t.TempDir())
	body := "Synthetic identity. " + strings.Repeat("短句。", 400) + "Keep this boundary."
	a := &Agent{soul: &soul.Soul{Content: body, FilePath: "/synthetic/SOUL.md"}}
	p := &contextPlanner{agent: a}
	for _, tc := range []struct {
		name, system string
		pinned       bool
	}{
		{"already pinned", "role\n\n" + body + "\n\npolicy", true},
		{"clipped", strings.TrimSuffix(body, "Keep this boundary.") + "...[truncated]", false},
		{"stale cache", "Previous identity", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := []provider.Message{
				{Role: "system", Content: tc.system},
				{Role: "assistant", Content: body},
				{Role: "user", Content: "current request"},
			}
			got := p.withProjectRulesReminder(sess, input)
			if len(got) != 4 || got[0].Content != tc.system || got[3].Content != "current request" {
				t.Fatal("changed system prompt or current request")
			}
			near := got[2]
			if near.Role != "system" || !strings.Contains(near.Content, soulReminderMarker) || !strings.Contains(near.Content, "Source: /synthetic/SOUL.md") {
				t.Fatal("lost near-user SOUL reminder or source")
			}
			if strings.Count(near.Content, body)+strings.Count(got[0].Content, body) != 1 {
				t.Fatal("expected exactly one complete SOUL across the system messages")
			}
			if tc.pinned && durableMessageTokens(got[2:3]) >= 100 {
				t.Fatal("already pinned persona should cost only a short cue")
			}
		})
	}
	// Refreshing a SOUL-only reminder must not count the about-to-be-removed
	// reminder itself as the stable prefix.
	got := p.withProjectRulesReminder(sess, []provider.Message{{Role: "user", Content: "request"}})
	got = p.withProjectRulesReminder(sess, got)
	if len(got) != 2 || !strings.Contains(got[0].Content, body) {
		t.Fatal("refresh discarded the only copy of the persona")
	}
}
