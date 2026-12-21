package planchat

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/billing/billingtest"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/theme"
	"github.com/MrWong99/Glyphoxa/internal/themegen"
	"github.com/MrWong99/Glyphoxa/pkg/voice/llm"
)

type stubThemeGen struct {
	draft      themegen.Draft
	err        error
	calls      int
	lastTID    uuid.UUID
	lastIn     themegen.Input
	sawMetered bool
}

func (s *stubThemeGen) Generate(ctx context.Context, tenantID uuid.UUID, in themegen.Input) (themegen.Draft, error) {
	s.calls++
	s.lastTID = tenantID
	s.lastIn = in
	_, s.sawMetered = themegen.MeteringFrom(ctx)
	if s.err != nil {
		return themegen.Draft{}, s.err
	}
	return s.draft, nil
}

type toolOutcome struct {
	name  string
	isErr bool
}

type draftCollectEvents struct {
	collectEvents
	drafts   []themegen.Draft
	outcomes []toolOutcome
}

func (d *draftCollectEvents) Tool(name string, isErr bool) {
	d.collectEvents.Tool(name, isErr)
	d.outcomes = append(d.outcomes, toolOutcome{name: name, isErr: isErr})
}

func (d *draftCollectEvents) ThemeDraft(draft themegen.Draft) {
	d.drafts = append(d.drafts, draft)
}

func TestProposeTheme_PlanningThreadEmitsTransientDraftAndPersistsProseOnly(t *testing.T) {
	t.Parallel()
	campaignID := uuid.New()
	tenantID := uuid.New()
	st := newFakeStore(campaignID)

	svgPayload := `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 100 100"><rect width="100" height="100" fill="#101820"/></svg>`
	rawManifest := json.RawMessage(`{"schema_version":1,"name":"Harbour Mist","description":"Foggy coastal lantern light.","mode":"dark","seeds":{"background":"#101820","foreground":"#eef4f8","primary":"#2b6cb0","primaryForeground":"#ffffff","accent":"#d69e2e"}}`)
	gen := &stubThemeGen{
		draft: themegen.Draft{
			ManifestJSON: rawManifest,
			Manifest: theme.Manifest{
				SchemaVersion: 1,
				Name:          "Harbour Mist",
				Description:   "Foggy coastal lantern light.",
				Mode:          theme.ModeDark,
				Seeds: theme.Seeds{
					Background:        "#101820",
					Foreground:        "#eef4f8",
					Primary:           "#2b6cb0",
					PrimaryForeground: "#ffffff",
					Accent:            "#d69e2e",
				},
			},
			Assets: []themegen.DraftAsset{{
				Surface:     theme.SurfaceApp,
				Filename:    "app.svg",
				ContentType: theme.ContentTypeSVG,
				Data:        []byte(svgPayload),
				SHA256:      "abc123",
			}},
		},
	}

	provider := &scriptedProvider{scripts: [][]llm.StreamEvent{
		// Round 1: Butler invokes propose_theme.
		{
			{Type: llm.EventToolCall, ToolCall: llm.ToolCall{
				ID:    "tc-1",
				Name:  "propose_theme",
				Input: json.RawMessage(`{"prompt":"Foggy harbour lanterns","mode":"dark","wallpaper_mode":"svg"}`),
			}},
			{Type: llm.EventDone},
		},
		// Round 2: Butler replies in prose inviting the GM to preview/save.
		{
			{Type: llm.EventText, Text: "I drafted Harbour Mist for you — click Preview to try it or Save & Apply when ready."},
			{Type: llm.EventDone},
		},
	}}

	eng := NewEngine(st, nil, &fakeSearcher{}, &fakeWriter{}, &fakeRecapper{}, billingtest.Recording(&billingtest.Usage{}), nil, nil,
		WithProviderFactory(func(_, _ string) (llm.Provider, error) { return provider, nil }),
		WithThemeGenerator(gen),
	)

	ev := &draftCollectEvents{}
	camp := storage.Campaign{ID: campaignID, TenantID: tenantID, Name: "Ghosts of Saltmarsh", System: "D&D 5e"}
	res, err := eng.Exchange(context.Background(), tenantID, camp, st.thread.ID, "Design a theme for this campaign", ev)
	if err != nil {
		t.Fatalf("Exchange: %v", err)
	}

	// Verify propose_theme was declared on the LLM request and called with campaign context.
	if !slices.Contains(declaredToolNames(provider.reqs[0]), "propose_theme") {
		t.Fatalf("propose_theme not declared to LLM: %v", declaredToolNames(provider.reqs[0]))
	}
	if gen.calls != 1 || gen.lastTID != tenantID {
		t.Fatalf("gen calls=%d tid=%s, want 1/%s", gen.calls, gen.lastTID, tenantID)
	}
	if gen.lastIn.CampaignName != "Ghosts of Saltmarsh" || gen.lastIn.CampaignSystem != "D&D 5e" {
		t.Errorf("campaign context not forwarded: %+v", gen.lastIn)
	}
	if !gen.sawMetered {
		t.Error("expected exchange metering recorder injected via themegen.WithMetering")
	}

	// Verify transient ThemeDraft emitted to stream sink.
	if len(ev.drafts) != 1 || ev.drafts[0].Manifest.Name != "Harbour Mist" {
		t.Fatalf("expected 1 transient ThemeDraft event, got %+v", ev.drafts)
	}

	// Verify planning_messages persists ONLY prose (never raw manifest JSON or SVG XML).
	if strings.Contains(res.AssistantMessage.Content, "<svg") || strings.Contains(res.AssistantMessage.Content, `"schema_version"`) {
		t.Errorf("persisted assistant message leaked draft payload: %q", res.AssistantMessage.Content)
	}
	for _, m := range st.messages {
		if strings.Contains(m.Content, "<svg") || strings.Contains(m.Content, `"schema_version"`) {
			t.Errorf("stored planning_message leaked draft payload: %q", m.Content)
		}
	}
}

func TestProposeTheme_WithheldForGuestsAndVoiceCalls(t *testing.T) {
	t.Parallel()

	t.Run("guest exchange never sees propose_theme", func(t *testing.T) {
		t.Parallel()
		campaignID := uuid.New()
		tenantID := uuid.New()
		st := newFakeStore(campaignID)
		gen := &stubThemeGen{}
		provider := &scriptedProvider{scripts: [][]llm.StreamEvent{{
			{Type: llm.EventText, Text: "Hello."},
			{Type: llm.EventDone},
		}}}
		eng := NewEngine(st, nil, &fakeSearcher{}, &fakeWriter{}, &fakeRecapper{}, billingtest.Recording(&billingtest.Usage{}), nil, nil,
			WithProviderFactory(func(_, _ string) (llm.Provider, error) { return provider, nil }),
			WithThemeGenerator(gen),
		)
		ctx := WithoutThemeDrafts(context.Background())
		if _, err := eng.Exchange(ctx, tenantID, storage.Campaign{ID: campaignID}, st.thread.ID, "Make a theme", &draftCollectEvents{}); err != nil {
			t.Fatalf("Exchange: %v", err)
		}
		if slices.Contains(declaredToolNames(provider.reqs[0]), "propose_theme") {
			t.Fatalf("guest exchange must not declare propose_theme: %v", declaredToolNames(provider.reqs[0]))
		}
		if strings.Contains(systemPrompt(t, provider.reqs[0]), "propose_theme") {
			t.Error("guest exchange prompt must not mention propose_theme")
		}
	})

	t.Run("planning voice call never sees propose_theme", func(t *testing.T) {
		t.Parallel()
		campaignID := uuid.New()
		tenantID := uuid.New()
		st := newFakeStore(campaignID)
		gen := &stubThemeGen{}
		provider := &scriptedProvider{scripts: [][]llm.StreamEvent{{
			{Type: llm.EventText, Text: "Spoken reply."},
			{Type: llm.EventDone},
		}}}
		eng := NewEngine(st, nil, &fakeSearcher{}, &fakeWriter{}, &fakeRecapper{}, billingtest.Recording(&billingtest.Usage{}), nil, nil,
			WithProviderFactory(func(_, _ string) (llm.Provider, error) { return provider, nil }),
			WithThemeGenerator(gen),
		)
		if _, err := eng.VoiceExchange(context.Background(), tenantID, storage.Campaign{ID: campaignID}, st.thread.ID, "Make a theme", &collectEvents{}, VoiceOptions{}); err != nil {
			t.Fatalf("VoiceExchange: %v", err)
		}
		if slices.Contains(declaredToolNames(provider.reqs[0]), "propose_theme") {
			t.Fatalf("Planning Call must not declare propose_theme: %v", declaredToolNames(provider.reqs[0]))
		}
		if strings.Contains(systemPrompt(t, provider.reqs[0]), "propose_theme") {
			t.Error("Planning Call prompt must not mention propose_theme")
		}
	})
}

func TestProposeTheme_PerExchangeCap(t *testing.T) {
	t.Parallel()
	campaignID := uuid.New()
	tenantID := uuid.New()
	st := newFakeStore(campaignID)

	gen := &stubThemeGen{
		draft: themegen.Draft{
			ManifestJSON: json.RawMessage(`{"schema_version":1,"name":"Draft","mode":"dark","seeds":{"background":"#101820","foreground":"#eef4f8","primary":"#2b6cb0","primaryForeground":"#ffffff","accent":"#d69e2e"}}`),
			Manifest: theme.Manifest{
				SchemaVersion: 1,
				Name:          "Draft",
				Mode:          theme.ModeDark,
				Seeds: theme.Seeds{
					Background: "#101820", Foreground: "#eef4f8",
					Primary: "#2b6cb0", PrimaryForeground: "#ffffff", Accent: "#d69e2e",
				},
			},
		},
	}

	// Model attempts 3 propose_theme calls across 3 rounds; the 3rd must be
	// refused by the per-exchange cap without calling gen.Generate again.
	provider := &scriptedProvider{scripts: [][]llm.StreamEvent{
		{
			{Type: llm.EventToolCall, ToolCall: llm.ToolCall{ID: "tc-1", Name: "propose_theme", Input: json.RawMessage(`{"prompt":"First"}`)}},
			{Type: llm.EventDone},
		},
		{
			{Type: llm.EventToolCall, ToolCall: llm.ToolCall{ID: "tc-2", Name: "propose_theme", Input: json.RawMessage(`{"prompt":"Second"}`)}},
			{Type: llm.EventDone},
		},
		{
			{Type: llm.EventToolCall, ToolCall: llm.ToolCall{ID: "tc-3", Name: "propose_theme", Input: json.RawMessage(`{"prompt":"Third"}`)}},
			{Type: llm.EventDone},
		},
		{
			{Type: llm.EventText, Text: "Here are the two theme drafts I prepared for you."},
			{Type: llm.EventDone},
		},
	}}

	eng := NewEngine(st, nil, &fakeSearcher{}, &fakeWriter{}, &fakeRecapper{}, billingtest.Recording(&billingtest.Usage{}), nil, nil,
		WithProviderFactory(func(_, _ string) (llm.Provider, error) { return provider, nil }),
		WithThemeGenerator(gen),
	)

	ev := &draftCollectEvents{}
	if _, err := eng.Exchange(context.Background(), tenantID, storage.Campaign{ID: campaignID, TenantID: tenantID}, st.thread.ID, "Give me lots of themes", ev); err != nil {
		t.Fatalf("Exchange: %v", err)
	}
	if gen.calls != maxProposeThemePerExchange {
		t.Fatalf("gen.calls = %d, want capped at %d", gen.calls, maxProposeThemePerExchange)
	}
	if len(ev.drafts) != maxProposeThemePerExchange {
		t.Fatalf("emitted drafts = %d, want %d", len(ev.drafts), maxProposeThemePerExchange)
	}
	// Verify the 3rd tool invocation reported an error result.
	if len(ev.outcomes) != 3 || ev.outcomes[0].isErr || ev.outcomes[1].isErr || !ev.outcomes[2].isErr {
		t.Fatalf("unexpected tool outcomes: %+v (want [ok, ok, err])", ev.outcomes)
	}
}

func declaredToolNames(req llm.Request) []string {
	out := make([]string, 0, len(req.Tools))
	for _, d := range req.Tools {
		out = append(out, d.Name)
	}
	return out
}
