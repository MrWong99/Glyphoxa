package bundle

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
)

func fullBundle() *Bundle {
	end := time.Date(2026, 7, 10, 21, 0, 0, 0, time.UTC)
	reason := "gm_ended"
	return &Bundle{
		FormatVersion: FormatVersion,
		ExportedAt:    time.Date(2026, 7, 10, 20, 0, 0, 0, time.UTC),
		Campaign: Campaign{
			Name:       "The Prancing Pony",
			System:     "D&D 5e",
			Language:   "de",
			RecapStyle: "Write in playful rhyming riddles.",
			Agents: []Agent{
				{
					ID:          "a1",
					Role:        "butler",
					Name:        "Glyphoxa",
					Title:       "Majordomo",
					Persona:     "Helpful.",
					Voice:       json.RawMessage(`{"provider_voice":"barb"}`),
					AddressOnly: true,
					Aliases:     []string{"Butler"},
					Grants: []Grant{
						{ToolName: "roll_dice", Config: json.RawMessage(`{"max":20}`)},
					},
				},
			},
			Nodes: []Node{
				{ID: "n1", Type: "npc", Name: "Barliman", Body: "Innkeeper.", GMPrivate: true, AgentID: "a1"},
				{ID: "n2", Type: "character", Name: "Frodo", Body: "Carries more than he says."},
			},
			Edges: []Edge{
				{From: "n1", To: "a1", Type: "is"},
			},
			Characters: []Character{
				{
					Name: "Frodo", Aliases: []string{"Mr. Underhill"}, DiscordUserID: "123",
					// v4 (ADR-0066): entry ref, stand-in voice, informational consent.
					NodeID: "n2", StandInVoice: json.RawMessage(`{"provider_voice":"frodo"}`), StandInConsent: true,
				},
			},
			PlanningThreads: []PlanningThread{
				{Title: "session prep", Messages: []PlanningMessage{
					{Role: "user", Content: "What did we leave hanging?"},
					{Role: "assistant", Content: "The cellar door."},
				}},
				// v6 (ADR-0074): a thread with the open-call mark.
				{Title: "table talk", OpenCallSpeech: true, Messages: []PlanningMessage{
					{Role: "user", Content: "Who guards the docks?"},
				}},
			},
			History: &History{
				Sessions: []Session{
					{
						ID:        "s1",
						StartedAt: time.Date(2026, 7, 10, 19, 0, 0, 0, time.UTC),
						EndedAt:   &end,
						Status:    "ended",
						LineCount: 1,
						EndReason: &reason,
						Lines: []Line{
							{LineID: "l1", Seq: 1, Who: "player", Tag: "Frodo", Kind: "speech", TS: end, Text: "Hi", SpeakerDiscordUserID: "123"},
						},
						Chunks: []Chunk{
							{Content: "Hi there", SpeakerDiscordUserIDs: []string{"123"}, ParticipatedAgentIDs: []string{"a1"}, ExcludedAgentIDs: []string{"a1"}, RecallExcluded: true, StartedAt: end},
						},
						Journal: []JournalEntry{
							{DiscordUserID: "123", WasAt: "the common room", Wanted: "a quiet table", LastDid: "ordered ale", CreatedAt: end},
						},
					},
				},
			},
		},
	}
}

func TestEncodeDecodeRoundTrip(t *testing.T) {
	orig := fullBundle()
	var buf bytes.Buffer
	if err := Encode(&buf, orig); err != nil {
		t.Fatalf("Encode: %v", err)
	}
	got, err := Decode(&buf)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	// Compare via canonical compact JSON: MarshalIndent reindents embedded
	// json.RawMessage (Voice, Grant.Config), which is a whitespace-only
	// difference, so DeepEqual on the raw bytes is too strict.
	if a, b := compact(t, orig), compact(t, got); a != b {
		t.Fatalf("round-trip mismatch:\norig=%s\ngot =%s", a, b)
	}
}

func compact(t *testing.T, b *Bundle) string {
	t.Helper()
	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestDecodeAcceptsPlainJSON(t *testing.T) {
	orig := fullBundle()
	raw, err := json.Marshal(orig)
	if err != nil {
		t.Fatal(err)
	}
	got, err := Decode(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("Decode plain JSON: %v", err)
	}
	if !reflect.DeepEqual(orig, got) {
		t.Fatal("plain-JSON decode mismatch")
	}
}

func TestCheckVersionErrors(t *testing.T) {
	if err := CheckVersion(FormatVersion); err != nil {
		t.Fatalf("current version should be ok, got %v", err)
	}
	if err := CheckVersion(FormatVersion + 1); !errors.Is(err, ErrNewerFormat) {
		t.Fatalf("want ErrNewerFormat, got %v", err)
	}
	if err := CheckVersion(0); !errors.Is(err, ErrUnsupportedFormat) {
		t.Fatalf("want ErrUnsupportedFormat, got %v", err)
	}
}

// newerVersionJSON is a bundle one format version ahead of this build, with an
// optional extra top-level member. Derived from FormatVersion so the next bump
// does not turn these into tests of a version this build supports.
func newerVersionJSON(extra string) []byte {
	return fmt.Appendf(nil,
		`{"format_version":%d,"exported_at":"2026-07-10T20:00:00Z",%s"campaign":{"name":"x","system":"y","language":"de","agents":[]}}`,
		FormatVersion+1, extra)
}

// assertNamesBothVersions checks the refusal names the bundle's version and
// this build's (ADR-0053 §7).
func assertNamesBothVersions(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, ErrNewerFormat) {
		t.Fatalf("want ErrNewerFormat, got %v", err)
	}
	want := fmt.Sprintf("format_version %d; this build supports %d", FormatVersion+1, FormatVersion)
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("message must mention both versions (%q), got %q", want, err)
	}
}

func TestDecodeNewerVersionMessage(t *testing.T) {
	_, err := Decode(bytes.NewReader(newerVersionJSON("")))
	assertNamesBothVersions(t, err)
}

// TestCheckVersionAcceptsEveryShippedFormat: v10 is current, and
// every older format still imports — each bump was omitempty additions only.
func TestCheckVersionAcceptsEveryShippedFormat(t *testing.T) {
	if FormatVersion != 10 {
		t.Fatalf("FormatVersion = %d, want 10", FormatVersion)
	}
	for v := 1; v <= 10; v++ {
		if err := CheckVersion(v); err != nil {
			t.Errorf("CheckVersion(%d) = %v, want nil", v, err)
		}
	}
}

// TestDecodeOlderVersionStillImports is #547's AC: bumping the format must not
// orphan yesterday's backups. Every v2 addition is omitempty, so a v1 bundle is a
// valid v2 bundle with those sections absent — and a backup format that refuses
// last year's backup is not a backup format.
func TestDecodeOlderVersionStillImports(t *testing.T) {
	raw := []byte(`{"format_version":1,"exported_at":"2026-07-10T20:00:00Z","campaign":{"name":"x","system":"y","language":"de","agents":[]}}`)
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	if _, err := zw.Write(raw); err != nil {
		t.Fatalf("gzip: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	b, err := Decode(bytes.NewReader(gz.Bytes()))
	if err != nil {
		t.Fatalf("a v1 bundle must still import: %v", err)
	}
	if b.FormatVersion != 1 {
		t.Errorf("format_version = %d, want the bundle's own", b.FormatVersion)
	}
	if len(b.Campaign.Maps) != 0 || len(b.Campaign.Boards) != 0 || len(b.Campaign.PlanningThreads) != 0 {
		t.Error("a v1 bundle should carry no v2/v3 sections")
	}
}

func TestDecodeNewerVersionWithNewFieldStillRefused(t *testing.T) {
	// A bundle from the NEXT format adds fields unknown to this build. The
	// version gate must fire BEFORE strict unknown-field decoding, so an old
	// build tells the operator "format is newer", not a cryptic unknown-field
	// error.
	_, err := Decode(bytes.NewReader(newerVersionJSON(`"new_section":{"x":1},`)))
	assertNamesBothVersions(t, err)
}

func TestDecodeOlderVersionUnsupported(t *testing.T) {
	raw := []byte(`{"format_version":0,"exported_at":"2026-07-10T20:00:00Z","campaign":{"name":"x","system":"y","language":"de","agents":[]}}`)
	_, err := Decode(bytes.NewReader(raw))
	if !errors.Is(err, ErrUnsupportedFormat) {
		t.Fatalf("want ErrUnsupportedFormat, got %v", err)
	}
}

func TestDecodeRejectsUnknownField(t *testing.T) {
	raw := []byte(`{"format_version":1,"exported_at":"2026-07-10T20:00:00Z","campaign":{"name":"x","system":"y","language":"de","agents":[]},"secret_ciphertext":"boom"}`)
	_, err := Decode(bytes.NewReader(raw))
	if err == nil {
		t.Fatal("expected unknown-field rejection")
	}
	if errors.Is(err, ErrNewerFormat) || errors.Is(err, ErrUnsupportedFormat) || errors.Is(err, ErrTooLarge) {
		t.Fatalf("unexpected sentinel for unknown field: %v", err)
	}
}

func TestDecodeRejectsNestedUnknownField(t *testing.T) {
	// Secrets would hide inside a nested object (e.g. an agent's provider
	// binding). DisallowUnknownFields must reject at any depth, not just top level.
	raw := []byte(`{"format_version":1,"exported_at":"2026-07-10T20:00:00Z","campaign":{"name":"x","system":"y","language":"de","agents":[{"id":"a1","role":"npc","name":"Bob","voice_provider_config_id":"secret"}]}}`)
	_, err := Decode(bytes.NewReader(raw))
	if err == nil {
		t.Fatal("expected nested unknown-field rejection")
	}
	if errors.Is(err, ErrNewerFormat) || errors.Is(err, ErrUnsupportedFormat) || errors.Is(err, ErrTooLarge) {
		t.Fatalf("unexpected sentinel for nested unknown field: %v", err)
	}
}

func TestDecodeTooLarge(t *testing.T) {
	orig := decodeLimit
	decodeLimit = 32
	defer func() { decodeLimit = orig }()
	raw := []byte(`{"format_version":1,"exported_at":"2026-07-10T20:00:00Z","campaign":{"name":"padpadpadpadpadpad","system":"y","language":"de","agents":[]}}`)
	_, err := Decode(bytes.NewReader(raw))
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("want ErrTooLarge, got %v", err)
	}
}

func TestFilenameSlug(t *testing.T) {
	cases := map[string]string{
		"The Prancing Pony": "the-prancing-pony.glyphoxa.json.gz",
		"!!!":               "campaign.glyphoxa.json.gz",
		"":                  "campaign.glyphoxa.json.gz",
		"  Hello, World!  ": "hello-world.glyphoxa.json.gz",
	}
	for in, want := range cases {
		if got := Filename(in); got != want {
			t.Errorf("Filename(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDecodeHandWrittenMinimalBundle(t *testing.T) {
	raw := `{
  "format_version": 1,
  "exported_at": "2026-07-10T20:00:00Z",
  "campaign": {
    "name": "Tiny",
    "system": "D&D 5e",
    "language": "en",
    "agents": [
      {"id": "n1", "role": "npc", "name": "Bob"}
    ]
  }
}`
	b, err := Decode(bytes.NewReader([]byte(raw)))
	if err != nil {
		t.Fatalf("Decode hand-written: %v", err)
	}
	if b.Campaign.Name != "Tiny" || len(b.Campaign.Agents) != 1 || b.Campaign.Agents[0].ID != "n1" {
		t.Fatalf("unexpected decode: %+v", b)
	}
}
