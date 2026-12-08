package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yurika0211/luckyagent-runtime/tool"
)

func TestPresentUIKeepsTableAndStripsTreeFromModelNote(t *testing.T) {
	a := &Agent{tools: tool.NewRegistry()}
	a.registerPresentUITool()
	registered, ok := a.tools.Get(presentUIToolName)
	if !ok || registered.Handler == nil {
		t.Fatal("present_ui was not registered")
	}
	out, err := registered.Handler(map[string]any{
		"tree": map[string]any{
			"tree_id": "compare",
			"state":   "complete",
			"nodes": []any{
				map[string]any{"id": "tbl", "type": "Table", "props": map[string]any{"columns": []any{"name"}, "rows": []any{[]any{"a"}}}},
				map[string]any{"id": "bad", "type": "Carousel", "props": map[string]any{"items": []any{}}},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	delta, note := takeOpenUIDelta(presentUIToolName, out)
	if delta == nil || len(delta.Nodes) != 1 || delta.Nodes[0].Type != "Table" || delta.State != "complete" {
		t.Fatalf("delta=%#v", delta)
	}
	if strings.Contains(note, "tree_id") || strings.Contains(note, openUIMetadataKey) {
		t.Fatalf("model note still contains the tree: %s", note)
	}
	if _, plain := takeOpenUIDelta("file_read", out); plain != out {
		t.Fatal("other tools must keep their result")
	}
}

func writeOpenUISkillFixture(t *testing.T, skillsDir string) {
	t.Helper()
	openuiDir := filepath.Join(skillsDir, "openui")
	if err := os.MkdirAll(openuiDir, 0755); err != nil {
		t.Fatalf("mkdir openui skill: %v", err)
	}
	if err := os.WriteFile(filepath.Join(openuiDir, "SKILL.md"), []byte("# openui\n\nOpenUI catalog policy.\n"), 0644); err != nil {
		t.Fatalf("write openui SKILL.md: %v", err)
	}
}

func TestPresentUIDescriptionPointsAtOpenUISkill(t *testing.T) {
	a := &Agent{
		tools: tool.NewRegistry(),
		skills: []*tool.SkillInfo{
			{Name: "openui", Available: true},
		},
	}
	a.registerPresentUITool()
	registered, ok := a.tools.Get(presentUIToolName)
	if !ok {
		t.Fatal("present_ui was not registered")
	}
	desc := registered.Description
	for _, want := range []string{"tree", "skill_read", "openui"} {
		if !strings.Contains(desc, want) {
			t.Fatalf("description missing %q: %s", want, desc)
		}
	}
	for _, absent := range []string{
		"OpenUI policy:",
		"Do not invent Box",
		"values.window",
		"bar|line|area|pie|scatter",
	} {
		if strings.Contains(desc, absent) {
			t.Fatalf("description still contains policy text %q: %s", absent, desc)
		}
	}
}

func TestOpenUIPolicyStaysOutOfInjectedContext(t *testing.T) {
	a := &Agent{
		tools: tool.NewRegistry(),
		skills: []*tool.SkillInfo{
			{Name: "openui", Available: true},
		},
	}
	a.registerPresentUITool()
	registered, ok := a.tools.Get(presentUIToolName)
	if !ok {
		t.Fatal("present_ui was not registered")
	}
	policy := a.buildToolPolicyPromptBlock()
	for _, label := range []struct {
		name string
		text string
	}{
		{"tool description", registered.Description},
		{"tool policy", policy},
	} {
		for _, absent := range []string{
			"OpenUI policy:",
			"Do not invent Box",
			"bar|line|area|pie|scatter",
			"values.window",
			"Table: columns, rows",
		} {
			if strings.Contains(label.text, absent) {
				t.Fatalf("%s still contains policy text %q", label.name, absent)
			}
		}
	}
	if !strings.Contains(policy, "openui") || !strings.Contains(policy, "present_ui") {
		t.Fatalf("tool policy should point at the openui skill: %s", policy)
	}
}

func assertOpenUIFallbackGuidance(t *testing.T, a *Agent, label string) {
	t.Helper()
	registered, ok := a.tools.Get(presentUIToolName)
	if !ok {
		t.Fatalf("%s: present_ui was not registered", label)
	}
	desc := registered.Description
	policy := a.buildToolPolicyPromptBlock()

	for _, absent := range []string{"skill_read", "Read the openui skill"} {
		if strings.Contains(desc, absent) {
			t.Fatalf("%s: fallback tool description must not contain %q: %s", label, absent, desc)
		}
		if strings.Contains(policy, absent) {
			t.Fatalf("%s: fallback tool policy must not contain %q: %s", label, absent, policy)
		}
	}
	for _, want := range []string{"tree_id", "nodes", "Table", "Chart", "bar|line|area|pie|scatter", "List", "Actions"} {
		if !strings.Contains(desc, want) {
			t.Fatalf("%s: fallback tool description missing %q: %s", label, want, desc)
		}
	}
	for _, want := range []string{"present_ui", "Table", "Chart", "List", "Actions"} {
		if !strings.Contains(policy, want) {
			t.Fatalf("%s: fallback tool policy missing %q: %s", label, want, policy)
		}
	}
}

func TestPresentUIFallbackWhenOpenUISkillMissing(t *testing.T) {
	t.Run("nil skills", func(t *testing.T) {
		a := &Agent{tools: tool.NewRegistry()}
		a.registerPresentUITool()
		assertOpenUIFallbackGuidance(t, a, "nil skills")
	})

	t.Run("empty skills dir", func(t *testing.T) {
		emptyDir := t.TempDir()
		a := &Agent{tools: tool.NewRegistry()}
		a.registerPresentUITool()
		if _, err := a.LoadSkills(emptyDir); err != nil {
			t.Fatalf("LoadSkills(empty): %v", err)
		}
		assertOpenUIFallbackGuidance(t, a, "empty skills dir")
	})
}

func TestPresentUIFallbackWhenOpenUISkillDisabledOrUnhealthy(t *testing.T) {
	t.Run("disabled in skill registry", func(t *testing.T) {
		skillsDir := t.TempDir()
		writeOpenUISkillFixture(t, skillsDir)

		a := &Agent{tools: tool.NewRegistry()}
		a.registerPresentUITool()
		if _, err := a.LoadSkills(skillsDir); err != nil {
			t.Fatalf("LoadSkills: %v", err)
		}
		registered, _ := a.tools.Get(presentUIToolName)
		if !strings.Contains(registered.Description, "skill_read") {
			t.Fatalf("expected skill_read guidance when openui skill is enabled, got: %s", registered.Description)
		}

		if err := a.SkillRegistry().Disable("openui"); err != nil {
			t.Fatalf("Disable(openui): %v", err)
		}
		a.registerPresentUITool()
		assertOpenUIFallbackGuidance(t, a, "disabled skill")
	})

	t.Run("unhealthy skill info", func(t *testing.T) {
		a := &Agent{
			tools: tool.NewRegistry(),
			skills: []*tool.SkillInfo{
				{Name: "openui", Available: false},
			},
		}
		a.registerPresentUITool()
		assertOpenUIFallbackGuidance(t, a, "unhealthy skill")
	})

	t.Run("load skills refreshes present_ui description", func(t *testing.T) {
		withOpenUI := t.TempDir()
		writeOpenUISkillFixture(t, withOpenUI)
		withoutOpenUI := t.TempDir()

		a := &Agent{tools: tool.NewRegistry()}
		a.registerPresentUITool()
		assertOpenUIFallbackGuidance(t, a, "before LoadSkills")

		if _, err := a.LoadSkills(withOpenUI); err != nil {
			t.Fatalf("LoadSkills(withOpenUI): %v", err)
		}
		registered, _ := a.tools.Get(presentUIToolName)
		if !strings.Contains(registered.Description, "skill_read") {
			t.Fatalf("expected LoadSkills to switch present_ui to skill_read, got: %s", registered.Description)
		}

		if _, err := a.LoadSkills(withoutOpenUI); err != nil {
			t.Fatalf("LoadSkills(withoutOpenUI): %v", err)
		}
		assertOpenUIFallbackGuidance(t, a, "after LoadSkills(withoutOpenUI)")
	})
}

func TestPresentUIEmptyTreeStaysMarkdown(t *testing.T) {
	a := &Agent{tools: tool.NewRegistry()}
	a.registerPresentUITool()
	registered, ok := a.tools.Get(presentUIToolName)
	if !ok {
		t.Fatal("present_ui was not registered")
	}
	out, err := registered.Handler(map[string]any{
		"tree": map[string]any{
			"tree_id": "t1",
			"nodes":   []any{map[string]any{"id": "x", "type": "Carousel", "props": map[string]any{"items": []any{}}}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	delta, note := takeOpenUIDelta(presentUIToolName, out)
	if delta != nil {
		t.Fatalf("expected no tree, got %#v", delta)
	}
	if !strings.Contains(note, "Markdown") {
		t.Fatalf("note=%s", note)
	}
}

func TestPresentUIReceiptFollowsChannel(t *testing.T) {
	a := &Agent{tools: tool.NewRegistry()}
	a.registerPresentUITool()
	registered, ok := a.tools.Get(presentUIToolName)
	if !ok || registered.ContextDetailedHandler == nil {
		t.Fatal("present_ui context handler was not registered")
	}
	tree := map[string]any{
		"tree_id": "memory-recall-quality",
		"state":   "complete",
		"nodes": []any{
			map[string]any{"id": "lib", "type": "Table", "props": map[string]any{"columns": []any{"name"}, "rows": []any{[]any{"a"}}}},
			map[string]any{"id": "probes", "type": "Table", "props": map[string]any{"columns": []any{"q"}, "rows": []any{[]any{"b"}}}},
			map[string]any{"id": "src", "type": "Citation", "props": map[string]any{"source": "recall"}},
		},
	}
	cases := []struct {
		source       string
		wantRepeat   bool
		wantMarkdown bool
	}{
		{source: "http", wantRepeat: true},
		{source: "websocket", wantRepeat: true},
		{source: "android", wantRepeat: true},
		{source: "telegram", wantMarkdown: true},
		{source: "cli", wantMarkdown: true},
		{source: "tui", wantMarkdown: true},
		{source: "qq", wantMarkdown: true},
		{source: "", wantMarkdown: true},
	}
	for _, tc := range cases {
		result, err := registered.ContextDetailedHandler(tool.ExecutionContext{Source: tc.source}, map[string]any{"tree": tree})
		if err != nil {
			t.Fatalf("source %q: %v", tc.source, err)
		}
		_, note := takeOpenUIDelta(presentUIToolName, result.Output)
		if strings.Contains(note, "Continue with the Markdown answer.") {
			t.Fatalf("source %q still uses the unconditional receipt: %s", tc.source, note)
		}
		if tc.wantRepeat {
			if !strings.Contains(note, "on screen") || !strings.Contains(note, "Do not repeat Table") {
				t.Fatalf("source %q note=%s", tc.source, note)
			}
			if strings.Contains(note, "Do not repeat Citation") || strings.Contains(note, "no OpenUI") {
				t.Fatalf("source %q over-blocked non-tabular nodes: %s", tc.source, note)
			}
		}
		if tc.wantMarkdown {
			if !strings.Contains(note, "no OpenUI") || !strings.Contains(note, "Markdown") {
				t.Fatalf("source %q note=%s", tc.source, note)
			}
			if strings.Contains(note, "Do not repeat") {
				t.Fatalf("source %q dropped the markdown table: %s", tc.source, note)
			}
		}
	}

	plain, err := registered.Handler(map[string]any{"tree": tree})
	if err != nil {
		t.Fatal(err)
	}
	_, plainNote := takeOpenUIDelta(presentUIToolName, plain)
	if !strings.Contains(plainNote, "no OpenUI") {
		t.Fatalf("handler without a channel must keep markdown: %s", plainNote)
	}
}

func TestPresentUIOpenUIChannelKeepsMarkdownForNonTabularTree(t *testing.T) {
	a := &Agent{tools: tool.NewRegistry()}
	a.registerPresentUITool()
	registered, _ := a.tools.Get(presentUIToolName)
	result, err := registered.ContextDetailedHandler(tool.ExecutionContext{Source: "android"}, map[string]any{
		"tree": map[string]any{
			"tree_id": "pick",
			"state":   "waiting_input",
			"nodes": []any{
				map[string]any{"id": "choices", "type": "Actions", "props": map[string]any{"items": []any{"a", "b"}}},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, note := takeOpenUIDelta(presentUIToolName, result.Output)
	if strings.Contains(note, "Do not repeat") || !strings.Contains(note, "on screen") || !strings.Contains(note, "Markdown") {
		t.Fatalf("note=%s", note)
	}
}
