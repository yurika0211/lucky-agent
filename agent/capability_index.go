package agent

import (
	"cmp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/yurika0211/luckyagent-runtime/tool"
)

// The descriptor is the only part of an entry returned by discovery. Source
// pointers are generation identities, never serialized or accepted from a model.
type capabilityDescriptor struct {
	ID      string `json:"id"`
	Kind    string `json:"type"`
	Summary string `json:"summary"`
	Plugin  string `json:"plugin,omitempty"`
	Version string `json:"version,omitempty"`
	Loaded  bool   `json:"loaded"`
}

type capabilityVersion struct {
	registered   *tool.Tool
	skill        *tool.SkillInfo
	generation   *pluginRuntime
	scopedDigest string
}
type capabilityEntry struct {
	capabilityDescriptor
	capabilityVersion
	name, tags string
	ephemeral  map[string]any
}

func (e capabilityEntry) schema() map[string]any {
	if e.ephemeral == nil && e.registered != nil {
		return e.registered.ToOpenAIFormat()
	}
	return e.ephemeral
}

type capabilityIndex map[string]capabilityEntry

func briefCapability(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) > 140 {
		return string([]rune(s)[:139]) + "…"
	}
	return s
}

func (c *capabilityTurn) allows(name string) bool {
	return !toolNameInSet(c.disabled, name) && (!c.restricted || toolNameInSet(c.allowed, name))
}

func (c *capabilityTurn) index(a *Agent) capabilityIndex {
	idx := capabilityIndex{}
	generation := a.currentPlugins()
	owners := map[string]string{}
	if generation != nil {
		for _, bundle := range generation.bundles {
			m := bundle.Manifest
			if generation.trusted[m.Name] {
				owners[m.Name] = m.Version
			}
		}
	}
	// Ambiguous provider aliases cannot safely name either implementation.
	collisions := map[string]bool{}
	for _, t := range a.tools.ListModelVisible() {
		wire := tool.ToOpenAIName(t.Name)
		if c.isOperation(wire) || !c.allows(t.Name) || !modelToolVisible(a.tools, t.Name) || !modelToolVisible(a.tools, wire) {
			continue
		}
		id := "tool:" + wire
		if _, ok := idx[id]; ok || collisions[id] {
			collisions[id] = true
			delete(idx, id)
			continue
		}
		entry := capabilityEntry{name: wire, tags: t.Name + " " + string(t.Category) + " " + t.Source,
			capabilityDescriptor: capabilityDescriptor{ID: id, Kind: "tool", Summary: briefCapability(t.Description)},
			capabilityVersion:    capabilityVersion{registered: t}}
		// Route to the visible factory only. Its separately approved lookup
		// never contributes individual profiles to this shared index.
		if t.Category == tool.CatBuiltin {
			switch t.Name {
			case metadataTool:
				entry.tags += " terminal sudo admin password 凭据 密码 提权 管理员 终端 查找 别名"
			case terminalFactory:
				entry.tags += " terminal sudo admin password 凭据 密码 提权 管理员 终端"
				entry.Summary = "Create a session terminal tool after approved credential lookup. Never guess a ref or inspect storage."
			}
		}
		if t.Name == "create_ephemeral_credential_tool" && t.Category == tool.CatBuiltin {
			if _, ok := t.Parameters["search_service"]; ok {
				entry.tags += " OAuth 凭据 凭证 授权 查找 服务"
				entry.Summary = "Search approved HTTP credential recipes by service (search_service), or create a session tool with a separate approval."
			}
		}
		if t.Category == pluginCategory || t.Category == tool.CatMCP {
			entry.generation = generation
			owner, _, _ := strings.Cut(t.Source, ":")
			if t.Category == tool.CatMCP {
				owner, _, _ = strings.Cut(t.Source, ".")
			}
			if _, ok := owners[owner]; ok {
				entry.Plugin = owner
				entry.Version = owners[owner]
			} else if t.Category == pluginCategory && t.Source != "" {
				continue
			}
		}
		idx[id] = entry
	}
	for name, s := range a.scopedSchemas(c.session) {
		if !c.allows(name) || c.isOperation(name) {
			continue
		}
		registered, ok := a.tools.Get(name)
		if !ok {
			continue
		}
		fn, _ := s["function"].(map[string]any)
		description, _ := fn["description"].(string)
		id := "tool:" + name
		version := capabilityVersion{registered: registered}
		if c.appended {
			version.scopedDigest = appendSchemaDigest([]map[string]any{s})
		}
		idx[id] = capabilityEntry{name: name, ephemeral: s, capabilityVersion: version, capabilityDescriptor: capabilityDescriptor{ID: id, Kind: "tool", Summary: briefCapability(description)}}
	}
	if _, ok := idx["tool:skill_read"]; ok && c.allows("skill_load") {
		for _, skill := range a.snapshotSkills() {
			if skill == nil || !skill.Available || skill.Name == "" {
				continue
			}
			owner, _, plugin := strings.Cut(skill.Name, ":")
			var version string
			tags := strings.Join(skill.Aliases, " ")
			if !plugin {
				owner = ""
				if registry := a.SkillRegistry(); registry != nil {
					meta, ok := registry.Get(skill.Name)
					if !ok || meta.State != tool.SkillEnabled {
						continue
					}
					version = meta.Version
					var labels []string
					for k, v := range meta.Labels {
						labels = append(labels, k+" "+v)
					}
					slices.Sort(labels)
					tags += " " + strings.Join(labels, " ")
				}
			} else if _, ok := owners[owner]; !ok {
				continue
			}
			id := "skill:" + skill.Name
			if _, ok := idx[id]; ok || collisions[id] {
				collisions[id] = true
				delete(idx, id)
				continue
			}
			entry := capabilityEntry{name: skill.Name, tags: tags,
				capabilityDescriptor: capabilityDescriptor{ID: id, Kind: "skill", Plugin: owner, Version: version, Summary: briefCapability(cmp.Or(skill.Summary, skill.Description))},
				capabilityVersion:    capabilityVersion{skill: skill}}
			if plugin {
				entry.generation = generation
				entry.Version = owners[owner]
			}
			idx[id] = entry
		}
	}
	if _, ok := idx["tool:plugin_info"]; ok && c.allows("plugin_load") && generation != nil {
		for _, b := range generation.bundles {
			m := b.Manifest
			if _, ok := owners[m.Name]; !ok {
				continue
			}
			id := "plugin:" + m.Name
			idx[id] = capabilityEntry{name: m.Name, capabilityDescriptor: capabilityDescriptor{ID: id, Kind: "plugin", Summary: briefCapability(m.Description), Version: m.Version}, capabilityVersion: capabilityVersion{generation: generation}}
		}
	}
	return idx
}

func capabilityTerms(query string) []string {
	words := strings.FieldsFunc(strings.ToLower(query), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	seen := map[string]bool{}
	var terms []string
	add := func(term string) {
		if !seen[term] && len(terms) < 32 {
			terms = append(terms, term)
			seen[term] = true
		}
	}
	for _, word := range words {
		if len(word) < 3 {
			continue
		}
		add(word)
		runes := []rune(word)
		for i := 1; i < len(runes) && len(terms) < 32; i++ {
			if unicode.Is(unicode.Han, runes[i-1]) && unicode.Is(unicode.Han, runes[i]) {
				add(string(runes[i-1 : i+1]))
			}
		}
	}
	return terms
}

type capabilityHit struct {
	entry capabilityEntry
	score int
}

func (idx capabilityIndex) search(query, kind string, limit int) []capabilityHit {
	query = strings.ToLower(strings.TrimSpace(query))
	terms := capabilityTerms(query)
	hits := []capabilityHit{}
	for _, e := range idx {
		if kind != "all" && kind != e.Kind {
			continue
		}
		name := strings.ToLower(e.name)
		meta := strings.ToLower(e.tags + " " + e.Plugin + " " + e.Summary)
		score := 0
		switch {
		case name == query || strings.EqualFold(query, e.ID):
			score = 10000
		case query == "":
			score = 1
		case query == "terminal" && e.name == metadataTool && e.registered != nil && e.registered.Category == tool.CatBuiltin:
			score = 120
		case strings.Contains(name, query):
			score = 100
		case strings.Contains(meta, query):
			score = 40
		}
		for _, term := range terms {
			if strings.Contains(name, term) {
				score += 8
			} else if strings.Contains(meta, term) {
				score += 2
			}
		}
		if score > 0 {
			hits = append(hits, capabilityHit{e, score})
		}
	}
	slices.SortFunc(hits, func(i, j capabilityHit) int {
		if i.score != j.score {
			return cmp.Compare(j.score, i.score)
		}
		return cmp.Compare(i.entry.ID, j.entry.ID)
	})
	return hits[:min(limit, len(hits))]
}
