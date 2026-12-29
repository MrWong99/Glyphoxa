package bundle

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// capsBundle is a small valid bundle every case mutates one field of.
func capsBundle() *Bundle {
	return &Bundle{FormatVersion: 1, Campaign: Campaign{
		Name: "C", System: "dnd5e", Language: "en",
		Agents: []Agent{{ID: "a", Role: "butler", Name: "Butler", Aliases: []string{"B"},
			Grants: []Grant{{ToolName: "dice", Config: json.RawMessage(`{}`)}}}},
		Nodes:      []Node{{ID: "n", Type: "npc", Name: "N", Body: "b", Aspects: []Aspect{{Key: "k", Value: "v"}}, Tags: []string{"t"}}},
		Edges:      []Edge{{From: "n", To: "n", Type: "knows", Note: "x"}},
		Characters: []Character{{Name: "P", Aliases: []string{"p"}, DiscordUserID: "1"}},
		Maps:       []Map{{ID: "m", Name: "M", Pins: []Pin{{NodeID: "n", LabelOverride: "l"}}}},
		Boards:     []Board{{Name: "B", NodeIDs: []string{"n"}}},
		PlanningThreads: []PlanningThread{{Title: "T", Messages: []PlanningMessage{
			{Role: "user", Content: "q"}, {Role: "assistant", Content: "a"}}}},
		History: &History{Sessions: []Session{{ID: "s", EndReason: new(string),
			Lines:       []Line{{LineID: "l", Who: "w", Tag: "t", Kind: "gm", Text: "x", SpeakerDiscordUserID: "1"}},
			Chunks:      []Chunk{{Content: "c", SpeakerDiscordUserIDs: []string{"1"}, ParticipatedAgentIDs: []string{"a"}}},
			Appearances: []Appearance{{NodeID: "n", LineID: "l"}},
			Journal:     []JournalEntry{{CharacterDiscordUserID: "1", DiscordUserID: "1", WasAt: "w", Wanted: "w", LastDid: "l"}},
		}}},
	}}
}

func TestValidateCaps_AcceptsValidBundle(t *testing.T) {
	if err := ValidateCaps(capsBundle()); err != nil {
		t.Fatal(err)
	}
}

func TestValidateCaps_EveryCappedField(t *testing.T) {
	long := func(n int) string { return strings.Repeat("é", n) } // runes, not bytes
	many := func(n int) []string { return make([]string, n) }
	cases := []struct {
		field string
		mut   func(b *Campaign)
	}{
		{"campaign.name", func(c *Campaign) { c.Name = long(129) }},
		{"campaign.system", func(c *Campaign) { c.System = long(129) }},
		{"campaign.language", func(c *Campaign) { c.Language = long(36) }},
		{"campaign.recap_style", func(c *Campaign) { c.RecapStyle = long(2001) }},
		{"agents[0].name", func(c *Campaign) { c.Agents[0].Name = long(129) }},
		{"agents[0].title", func(c *Campaign) { c.Agents[0].Title = long(129) }},
		{"agents[0].persona", func(c *Campaign) { c.Agents[0].Persona = long(8001) }},
		{"agents[0].voice", func(c *Campaign) { c.Agents[0].Voice = json.RawMessage(`"` + strings.Repeat("v", 5000) + `"`) }},
		{"agents[0].aliases", func(c *Campaign) { c.Agents[0].Aliases = many(17) }},
		{"agents[0].aliases[0]", func(c *Campaign) { c.Agents[0].Aliases[0] = long(65) }},
		{"nodes[0].name", func(c *Campaign) { c.Nodes[0].Name = long(201) }},
		{"nodes[0].body", func(c *Campaign) { c.Nodes[0].Body = long(100001) }},
		{"nodes[0].aspects", func(c *Campaign) { c.Nodes[0].Aspects = make([]Aspect, 65) }},
		{"nodes[0].aspects[0].key", func(c *Campaign) { c.Nodes[0].Aspects[0].Key = long(65) }},
		{"nodes[0].aspects[0].value", func(c *Campaign) { c.Nodes[0].Aspects[0].Value = long(2049) }},
		{"nodes[0].tags", func(c *Campaign) { c.Nodes[0].Tags = many(33) }},
		{"nodes[0].tags[0]", func(c *Campaign) { c.Nodes[0].Tags[0] = long(65) }},
		{"edges[0].note", func(c *Campaign) { c.Edges[0].Note = long(321) }},
		{"maps[0].name", func(c *Campaign) { c.Maps[0].Name = long(257) }},
		{"maps[0].content_type", func(c *Campaign) { c.Maps[0].ContentType = long(65) }},
		{"maps[0].pins[0].label_override", func(c *Campaign) { c.Maps[0].Pins[0].LabelOverride = long(257) }},
		{"boards[0].name", func(c *Campaign) { c.Boards[0].Name = long(129) }},
		{"characters[0].name", func(c *Campaign) { c.Characters[0].Name = long(129) }},
		{"characters[0].aliases", func(c *Campaign) { c.Characters[0].Aliases = many(17) }},
		{"characters[0].aliases[0]", func(c *Campaign) { c.Characters[0].Aliases[0] = long(65) }},
		{"characters[0].standin_voice", func(c *Campaign) {
			c.Characters[0].StandInVoice = json.RawMessage(`"` + strings.Repeat("v", 5000) + `"`)
		}},
		{"planning_threads[0].title", func(c *Campaign) { c.PlanningThreads[0].Title = long(257) }},
		{"planning_threads[0].messages[0].content", func(c *Campaign) { c.PlanningThreads[0].Messages[0].Content = long(4097) }},
		{"planning_threads[0].messages[1].content", func(c *Campaign) { c.PlanningThreads[0].Messages[1].Content = long(32001) }},
		{"history.sessions[0].lines[0].text", func(c *Campaign) { c.History.Sessions[0].Lines[0].Text = long(16001) }},
		{"history.sessions[0].lines[0].who", func(c *Campaign) { c.History.Sessions[0].Lines[0].Who = long(129) }},
		{"history.sessions[0].lines[0].tag", func(c *Campaign) { c.History.Sessions[0].Lines[0].Tag = long(129) }},
		{"history.sessions[0].chunks[0].content", func(c *Campaign) { c.History.Sessions[0].Chunks[0].Content = long(32001) }},
		{"history.sessions[0].journal[0].was_at", func(c *Campaign) { c.History.Sessions[0].Journal[0].WasAt = long(4097) }},
		{"history.sessions[0].journal[0].wanted", func(c *Campaign) { c.History.Sessions[0].Journal[0].Wanted = long(4097) }},
		{"history.sessions[0].journal[0].last_did", func(c *Campaign) { c.History.Sessions[0].Journal[0].LastDid = long(4097) }},
		{"agents[0].grants[0].tool_name", func(c *Campaign) { c.Agents[0].Grants[0].ToolName = long(129) }},
		{"agents[0].grants[0].config", func(c *Campaign) {
			c.Agents[0].Grants[0].Config = json.RawMessage(`"` + strings.Repeat("v", 8191) + `"`)
		}},
		// Stored verbatim, so capped too, though no request field writes them.
		{"agents[0].grants", func(c *Campaign) { c.Agents[0].Grants = make([]Grant, 65) }},
		{"boards[0].node_ids", func(c *Campaign) { c.Boards[0].NodeIDs = many(1001) }},
		{"characters[0].discord_user_id", func(c *Campaign) { c.Characters[0].DiscordUserID = long(65) }},
		{"history.sessions[0].end_reason", func(c *Campaign) { r := long(513); c.History.Sessions[0].EndReason = &r }},
		{"history.sessions[0].lines[0].line_id", func(c *Campaign) { c.History.Sessions[0].Lines[0].LineID = long(65) }},
		{"history.sessions[0].lines[0].kind", func(c *Campaign) { c.History.Sessions[0].Lines[0].Kind = long(65) }},
		{"history.sessions[0].lines[0].speaker_discord_user_id", func(c *Campaign) {
			c.History.Sessions[0].Lines[0].SpeakerDiscordUserID = long(65)
		}},
		{"history.sessions[0].chunks[0].speaker_discord_user_ids", func(c *Campaign) {
			c.History.Sessions[0].Chunks[0].SpeakerDiscordUserIDs = many(65)
		}},
		{"history.sessions[0].chunks[0].speaker_discord_user_ids[0]", func(c *Campaign) {
			c.History.Sessions[0].Chunks[0].SpeakerDiscordUserIDs[0] = long(65)
		}},
		{"history.sessions[0].chunks[0].participated_agent_ids", func(c *Campaign) {
			c.History.Sessions[0].Chunks[0].ParticipatedAgentIDs = many(65)
		}},
		{"history.sessions[0].chunks[0].excluded_agent_ids", func(c *Campaign) {
			c.History.Sessions[0].Chunks[0].ExcludedAgentIDs = many(65)
		}},
		{"history.sessions[0].appearances[0].line_id", func(c *Campaign) {
			c.History.Sessions[0].Appearances[0].LineID = long(65)
		}},
		{"history.sessions[0].journal[0].discord_user_id", func(c *Campaign) {
			c.History.Sessions[0].Journal[0].DiscordUserID = long(65)
		}},
		{"history.sessions[0].journal[0].character_discord_user_id", func(c *Campaign) {
			c.History.Sessions[0].Journal[0].CharacterDiscordUserID = long(65)
		}},
		{"theme.builtin_id", func(c *Campaign) {
			c.Theme = &Theme{BuiltinID: long(65)}
		}},
		{"theme.manifest", func(c *Campaign) {
			c.Theme = &Theme{Manifest: json.RawMessage(`"` + strings.Repeat("m", 65537) + `"`)}
		}},
		{"theme.assets", func(c *Campaign) {
			c.Theme = &Theme{Assets: make([]ThemeAsset, 4)}
		}},
		{"theme.assets[0].surface", func(c *Campaign) {
			c.Theme = &Theme{Assets: []ThemeAsset{{Surface: long(33)}}}
		}},
		{"theme.assets[0].filename", func(c *Campaign) {
			c.Theme = &Theme{Assets: []ThemeAsset{{Filename: long(129)}}}
		}},
		{"theme.assets[0].content_type", func(c *Campaign) {
			c.Theme = &Theme{Assets: []ThemeAsset{{ContentType: long(65)}}}
		}},
	}
	for _, tc := range cases {
		b := capsBundle()
		tc.mut(&b.Campaign)
		err := ValidateCaps(b)
		if !errors.Is(err, ErrInvalidBundle) {
			t.Errorf("%s: err = %v, want ErrInvalidBundle", tc.field, err)
			continue
		}
		if !strings.Contains(err.Error(), tc.field+" ") {
			t.Errorf("%s: error %q does not name the field", tc.field, err)
		}
	}
	// A value exactly at its cap passes (runes, not bytes).
	b := capsBundle()
	b.Campaign.Nodes[0].Name = long(200)
	if err := ValidateCaps(b); err != nil {
		t.Fatalf("at cap: %v", err)
	}
	// What the RPC accepts, an export carries and the import takes back: a
	// grant and a Discord id at their request Field Caps.
	b = capsBundle()
	b.Campaign.Agents[0].Grants[0].ToolName = long(128)
	b.Campaign.Agents[0].Grants[0].Config = json.RawMessage(`"` + strings.Repeat("é", 8190) + `"`)
	b.Campaign.Characters[0].DiscordUserID = long(64)
	b.Campaign.History.Sessions[0].Journal[0].CharacterDiscordUserID = long(64)
	if err := ValidateCaps(b); err != nil {
		t.Fatalf("at the RPC caps: %v", err)
	}
	// A nested grant config near the RPC cap survives Encode indentation ->
	// Decode -> ValidateCaps because indentation is compacted before counting.
	b = capsBundle()
	items := make([]string, 0, 500)
	for i := range 500 {
		items = append(items, fmt.Sprintf(`"item-%03d"`, i))
	}
	b.Campaign.Agents[0].Grants[0].Config = json.RawMessage(`{"a":[` + strings.Join(items, ",") + `]}`)
	var wire bytes.Buffer
	if err := Encode(&wire, b); err != nil {
		t.Fatalf("Encode: %v", err)
	}
	decoded, err := Decode(&wire)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if len(string(decoded.Campaign.Agents[0].Grants[0].Config)) <= 8192 {
		t.Fatalf("expected indented decoded config to exceed 8192 bytes to exercise compaction (got %d)",
			len(string(decoded.Campaign.Agents[0].Grants[0].Config)))
	}
	if err := ValidateCaps(decoded); err != nil {
		t.Fatalf("round-tripped nested grant config failed ValidateCaps: %v", err)
	}
}

func TestValidateCaps_HistoryLineTooLong(t *testing.T) {
	b := capsBundle()
	b.Campaign.History.Sessions[0].Lines[0].Text = strings.Repeat("a", 16001)
	if err := ValidateCaps(b); !errors.Is(err, ErrInvalidBundle) {
		t.Fatalf("err = %v", err)
	}
}

func TestValidateCaps_TooManySessions(t *testing.T) {
	b := capsBundle()
	b.Campaign.History.Sessions = make([]Session, 501)
	err := ValidateCaps(b)
	if !errors.Is(err, ErrInvalidBundle) || !strings.Contains(err.Error(), "sessions") {
		t.Fatalf("err = %v", err)
	}
	b.Campaign.History.Sessions = make([]Session, 500)
	if err := ValidateCaps(b); err != nil {
		t.Fatalf("500 sessions: %v", err)
	}
}
