package presence

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/cache"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// setActiveCall records one SetActiveCampaign invocation for assertions.
type setActiveCall struct {
	discordUserID string
	campaignID    uuid.UUID
}

// fakeSessionStore is a configurable in-memory SessionStore for the /glyphoxa
// command unit tests (no DB). A nil *storage.Campaign pointer field models the
// ErrNotFound "absent" state so the resolution order can be driven precisely.
type fakeSessionStore struct {
	list       []storage.Campaign
	listErr    error
	byID       map[uuid.UUID]storage.Campaign
	byIDErr    error
	forUser    *storage.Campaign
	forUserErr error
	setErr     error
	setCalls   []setActiveCall
}

func (f *fakeSessionStore) ListCampaignsInTenant(_ context.Context, _ uuid.UUID) ([]storage.Campaign, error) {
	return f.list, f.listErr
}

func (f *fakeSessionStore) GetCampaign(_ context.Context, id uuid.UUID) (storage.Campaign, error) {
	if f.byIDErr != nil {
		return storage.Campaign{}, f.byIDErr
	}
	c, ok := f.byID[id]
	if !ok {
		return storage.Campaign{}, storage.ErrNotFound
	}
	return c, nil
}

func (f *fakeSessionStore) SetActiveCampaign(_ context.Context, discordUserID string, campaignID uuid.UUID) error {
	f.setCalls = append(f.setCalls, setActiveCall{discordUserID, campaignID})
	return f.setErr
}

func (f *fakeSessionStore) GetActiveCampaignForUserInTenant(_ context.Context, _ uuid.UUID, _ string) (storage.Campaign, error) {
	if f.forUserErr != nil {
		return storage.Campaign{}, f.forUserErr
	}
	if f.forUser == nil {
		return storage.Campaign{}, storage.ErrNotFound
	}
	return *f.forUser, nil
}

// tenantCampaignStore is a SessionStore whose campaign lists AND durable selections
// are keyed by Tenant — so a dispatch test can prove a command sees ONLY the
// invoking Tenant's campaigns (#490). GetCampaign resolves across all Tenants (the
// live-session step re-checks the Tenant itself).
type tenantCampaignStore struct {
	byTenant map[uuid.UUID][]storage.Campaign
	setCalls []setActiveCall
}

func (s *tenantCampaignStore) ListCampaignsInTenant(_ context.Context, tenantID uuid.UUID) ([]storage.Campaign, error) {
	return s.byTenant[tenantID], nil
}
func (s *tenantCampaignStore) GetCampaign(_ context.Context, id uuid.UUID) (storage.Campaign, error) {
	for _, list := range s.byTenant {
		for _, c := range list {
			if c.ID == id {
				return c, nil
			}
		}
	}
	return storage.Campaign{}, storage.ErrNotFound
}
func (s *tenantCampaignStore) SetActiveCampaign(_ context.Context, discordUserID string, campaignID uuid.UUID) error {
	s.setCalls = append(s.setCalls, setActiveCall{discordUserID, campaignID})
	return nil
}
func (s *tenantCampaignStore) GetActiveCampaignForUserInTenant(_ context.Context, _ uuid.UUID, _ string) (storage.Campaign, error) {
	return storage.Campaign{}, storage.ErrNotFound
}

// twoTenantRegistry builds a Registry whose Gate routes guildA→tenantA and
// guildB→tenantB, with operatorID a GM in BOTH.
func twoTenantRegistry(store SessionStore) *Registry {
	gate := NewGate(
		gmInTenants{tenantA: {operatorID: {}}, tenantB: {operatorID: {}}},
		fakeTenants{"gA": tenantA, "gB": tenantB},
	)
	reg := NewRegistry(gate, nil)
	reg.Register(UseCommand(store))
	return reg
}

// TestUseSameCommandTwoTenantsActsOnOwnData pins #490 test (7): the SAME
// /glyphoxa use command invoked in two Tenants' Guilds acts on the correct Tenant's
// campaign — even when both Tenants have a campaign of the identical name.
func TestUseSameCommandTwoTenantsActsOnOwnData(t *testing.T) {
	aCamp := campaignIn(tenantA, "Shared Name")
	bCamp := campaignIn(tenantB, "Shared Name")
	store := &tenantCampaignStore{byTenant: map[uuid.UUID][]storage.Campaign{
		tenantA: {aCamp},
		tenantB: {bCamp},
	}}
	reg := twoTenantRegistry(store)
	ctx := context.Background()

	use := func(guild string) {
		reg.dispatch(ctx, "glyphoxa use", &Interaction{
			guildID: guild, userID: operatorID,
			opts: fakeOpts{s: map[string]string{"campaign": "Shared Name"}},
			resp: &fakeResponder{},
		})
	}
	use("gA")
	use("gB")

	if len(store.setCalls) != 2 {
		t.Fatalf("SetActiveCampaign calls = %d, want 2", len(store.setCalls))
	}
	if store.setCalls[0].campaignID != aCamp.ID {
		t.Errorf("guild A selected %s, want tenant A's campaign %s", store.setCalls[0].campaignID, aCamp.ID)
	}
	if store.setCalls[1].campaignID != bCamp.ID {
		t.Errorf("guild B selected %s, want tenant B's campaign %s", store.setCalls[1].campaignID, bCamp.ID)
	}
}

// TestUseForeignCampaignUUIDNotMatched pins #490 test (6): a pasted campaign UUID
// belonging to ANOTHER Tenant is not matchable — /glyphoxa use in Tenant A cannot
// select Tenant B's campaign by id (it never appears in the tenant-scoped list), so
// nothing is set and the GM gets the graceful "no match" reply.
func TestUseForeignCampaignUUIDNotMatched(t *testing.T) {
	aCamp := campaignIn(tenantA, "Alpha")
	bCamp := campaignIn(tenantB, "Bravo")
	store := &tenantCampaignStore{byTenant: map[uuid.UUID][]storage.Campaign{
		tenantA: {aCamp},
		tenantB: {bCamp},
	}}
	reg := twoTenantRegistry(store)

	resp := &fakeResponder{}
	// Invoked in Guild A, but naming Tenant B's campaign UUID.
	reg.dispatch(context.Background(), "glyphoxa use", &Interaction{
		guildID: "gA", userID: operatorID,
		opts: fakeOpts{s: map[string]string{"campaign": bCamp.ID.String()}},
		resp: resp,
	})

	if len(store.setCalls) != 0 {
		t.Fatalf("a foreign campaign UUID was selected: %+v, want none", store.setCalls)
	}
	if len(resp.replies) != 1 || !resp.replies[0].ephemeral || !strings.Contains(resp.replies[0].content, "No campaign matches") {
		t.Errorf("reply = %+v, want an ephemeral no-match", resp.replies)
	}
}

// startCall records the (tenant, campaign, voice channel) a Start was driven with.
type startCall struct {
	tenantID       uuid.UUID
	campaignID     uuid.UUID
	voiceChannelID string
}

// fakeVoice is a configurable VoiceControl for the start/end command tests.
// tenantID is the Tenant its live session belongs to (#488): Active/Stop are
// Tenant-keyed, so a query for a different Tenant misses. The zero value (uuid.Nil)
// matches ANY query tenant, so the pre-#490 success tests keep passing unchanged.
type fakeVoice struct {
	snap       storage.VoiceSession
	active     bool
	tenantID   uuid.UUID
	startVS    storage.VoiceSession
	startErr   error
	started    *startCall
	stopVS     storage.VoiceSession
	stopErr    error
	stopCalled bool
}

func (f *fakeVoice) Start(_ context.Context, tenantID, campaignID uuid.UUID, voiceChannelID string) (storage.VoiceSession, error) {
	f.started = &startCall{tenantID, campaignID, voiceChannelID}
	if f.startErr != nil {
		return storage.VoiceSession{}, f.startErr
	}
	return f.startVS, nil
}

func (f *fakeVoice) Stop(_ context.Context, tenantID uuid.UUID) (storage.VoiceSession, error) {
	if f.tenantID != uuid.Nil && tenantID != f.tenantID {
		return storage.VoiceSession{}, session.ErrNoActiveSession
	}
	f.stopCalled = true
	return f.stopVS, f.stopErr
}

func (f *fakeVoice) Active(_ context.Context, tenantID uuid.UUID) (storage.VoiceSession, bool, error) {
	if !f.active || (f.tenantID != uuid.Nil && tenantID != f.tenantID) {
		return storage.VoiceSession{}, false, nil
	}
	return f.snap, true, nil
}

// campaign builds a Campaign in tenantA — the Tenant that testGuild resolves to in
// the dispatch tests (see testRegistry), so a dispatched command's ic.TenantID()
// matches the campaign's Tenant. Cross-tenant tests build campaigns in tenantB
// explicitly.
func campaign(name string) storage.Campaign {
	return campaignIn(tenantA, name)
}

func campaignIn(tenantID uuid.UUID, name string) storage.Campaign {
	return storage.Campaign{ID: uuid.New(), TenantID: tenantID, Name: name}
}

// dispatchAs runs one interaction through the registry as the given user with
// the given string options, returning the recorded responder.
func dispatchAs(reg *Registry, key, userID string, opts map[string]string) *fakeResponder {
	resp := &fakeResponder{}
	ic := &Interaction{guildID: testGuild, userID: userID, opts: fakeOpts{s: opts}, resp: resp}
	reg.dispatch(context.Background(), key, ic)
	return resp
}

func TestUseSetsActiveCampaignByName(t *testing.T) {
	lost := campaign("Lost Mine")
	store := &fakeSessionStore{list: []storage.Campaign{campaign("Curse of Strahd"), lost}}
	reg := testRegistry(testGuild, operatorID)
	reg.Register(UseCommand(store))

	// Case-insensitive free-text name resolves.
	resp := dispatchAs(reg, "glyphoxa use", operatorID, map[string]string{"campaign": "lost mine"})

	if len(store.setCalls) != 1 {
		t.Fatalf("SetActiveCampaign calls = %d, want 1", len(store.setCalls))
	}
	if store.setCalls[0].discordUserID != operatorID || store.setCalls[0].campaignID != lost.ID {
		t.Errorf("SetActiveCampaign = %+v, want operator %s + campaign %s", store.setCalls[0], operatorID, lost.ID)
	}
	if len(resp.replies) != 1 || !resp.replies[0].ephemeral || !strings.Contains(resp.replies[0].content, "Lost Mine") {
		t.Errorf("reply = %+v, want one ephemeral naming the campaign", resp.replies)
	}
}

func TestUseResolvesByUUIDValue(t *testing.T) {
	lost := campaign("Lost Mine")
	store := &fakeSessionStore{list: []storage.Campaign{lost}}
	reg := testRegistry(testGuild, operatorID)
	reg.Register(UseCommand(store))

	// The autocomplete choice value is the campaign UUID.
	dispatchAs(reg, "glyphoxa use", operatorID, map[string]string{"campaign": lost.ID.String()})

	if len(store.setCalls) != 1 || store.setCalls[0].campaignID != lost.ID {
		t.Fatalf("SetActiveCampaign = %+v, want campaign %s", store.setCalls, lost.ID)
	}
}

func TestUseUnknownCampaign(t *testing.T) {
	store := &fakeSessionStore{list: []storage.Campaign{campaign("Lost Mine")}}
	reg := testRegistry(testGuild, operatorID)
	reg.Register(UseCommand(store))

	resp := dispatchAs(reg, "glyphoxa use", operatorID, map[string]string{"campaign": "Nonexistent"})

	if len(store.setCalls) != 0 {
		t.Errorf("SetActiveCampaign called %d times for an unknown campaign, want 0", len(store.setCalls))
	}
	if len(resp.replies) != 1 || !resp.replies[0].ephemeral || !strings.Contains(resp.replies[0].content, "Nonexistent") {
		t.Errorf("reply = %+v, want one ephemeral error naming the input", resp.replies)
	}
}

func TestUseAutocompleteListsAndFilters(t *testing.T) {
	strahd := campaign("Curse of Strahd")
	lost := campaign("Lost Mine")
	store := &fakeSessionStore{list: []storage.Campaign{strahd, lost}}
	cmd := UseCommand(store)

	// Empty focus lists all; each choice DISPLAYS the name, CARRIES the UUID value.
	all, err := cmd.Autocomplete(context.Background(), &Autocomplete{})
	if err != nil {
		t.Fatalf("autocomplete all: %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("empty-focus choices = %d, want 2", len(all))
	}
	got := all[0].(discord.AutocompleteChoiceString)
	if got.Name != "Curse of Strahd" || got.Value != strahd.ID.String() {
		t.Errorf("choice 0 = %+v, want name 'Curse of Strahd' value %s", got, strahd.ID)
	}

	// A typed substring filters case-insensitively.
	filtered := campaignChoices(store.list, "lost")
	if len(filtered) != 1 || filtered[0].(discord.AutocompleteChoiceString).Value != lost.ID.String() {
		t.Errorf("filtered choices = %+v, want only Lost Mine", filtered)
	}
}

func TestStartSuccessUsesResolvedCampaign(t *testing.T) {
	lost := campaign("Lost Mine")
	store := &fakeSessionStore{forUser: &lost}
	voice := &fakeVoice{startVS: storage.VoiceSession{ID: uuid.New(), CampaignID: lost.ID}}
	reg := testRegistry(testGuild, operatorID)
	reg.Register(StartCommand(store, voice))

	resp := dispatchAs(reg, "glyphoxa start", operatorID, nil)

	if voice.started == nil || voice.started.tenantID != lost.TenantID || voice.started.campaignID != lost.ID {
		t.Fatalf("Start called with %+v, want tenant %s campaign %s", voice.started, lost.TenantID, lost.ID)
	}
	if voice.started.voiceChannelID != "" {
		t.Errorf("Start voiceChannelID = %q, want \"\" (the guild's default voice channel)", voice.started.voiceChannelID)
	}
	if resp.deferred == nil {
		t.Error("start did not Defer before the slow work")
	}
	// The confirmation is ephemeral: the first followup after Defer(true) inherits
	// ephemerality in the real client, and no AC requires a public reply.
	if len(resp.followups) != 1 || !resp.followups[0].ephemeral || !strings.Contains(resp.followups[0].content, "Lost Mine") {
		t.Errorf("followup = %+v, want one ephemeral confirmation naming the campaign", resp.followups)
	}
}

func TestStartAlreadyActive(t *testing.T) {
	lost := campaign("Lost Mine")
	store := &fakeSessionStore{forUser: &lost}
	voice := &fakeVoice{startErr: session.ErrSessionActive}
	reg := testRegistry(testGuild, operatorID)
	reg.Register(StartCommand(store, voice))

	resp := dispatchAs(reg, "glyphoxa start", operatorID, nil)

	if len(resp.followups) != 1 || !resp.followups[0].ephemeral {
		t.Fatalf("already-active reply = %+v, want one ephemeral error", resp.followups)
	}
	if !strings.Contains(strings.ToLower(resp.followups[0].content), "already running") {
		t.Errorf("already-active reply = %q, want a clear 'already active' message", resp.followups[0].content)
	}
}

// A Planning Call holds the Tenant's one voice presence (ADR-0074). The reply
// names it and where to end it, because `/glyphoxa end` — what the
// already-running reply recommends — does not end a Planning Call.
func TestStartWhilePlanningCallRuns(t *testing.T) {
	lost := campaign("Lost Mine")
	store := &fakeSessionStore{forUser: &lost}
	voice := &fakeVoice{startErr: session.ErrPlanningCallActive}
	reg := testRegistry(testGuild, operatorID)
	reg.Register(StartCommand(store, voice))

	resp := dispatchAs(reg, "glyphoxa start", operatorID, nil)

	if len(resp.followups) != 1 || !resp.followups[0].ephemeral {
		t.Fatalf("planning-call reply = %+v, want one ephemeral error", resp.followups)
	}
	got := resp.followups[0].content
	if !strings.Contains(got, "planning call") || !strings.Contains(got, "Planning view") {
		t.Errorf("planning-call reply = %q, want it to name the planning call and the web app's Planning view", got)
	}
	if strings.Contains(got, "/glyphoxa end") {
		t.Errorf("planning-call reply = %q, must not recommend /glyphoxa end: it does not end a Planning Call", got)
	}
}

func TestStartNoActiveCampaign(t *testing.T) {
	// No live session and no durable selection → fail with the run-/use hint (the
	// slash surface has no most-recently-created fallback, ADR-0009).
	store := &fakeSessionStore{}
	voice := &fakeVoice{}
	reg := testRegistry(testGuild, operatorID)
	reg.Register(StartCommand(store, voice))

	resp := dispatchAs(reg, "glyphoxa start", operatorID, nil)

	if voice.started != nil {
		t.Error("Start was driven despite no resolvable campaign")
	}
	if len(resp.followups) != 1 || !resp.followups[0].ephemeral || !strings.Contains(resp.followups[0].content, "use") {
		t.Errorf("reply = %+v, want one ephemeral hint to run /glyphoxa use", resp.followups)
	}
}

func TestStartDiscordNotConfigured(t *testing.T) {
	lost := campaign("Lost Mine")
	store := &fakeSessionStore{forUser: &lost}
	voice := &fakeVoice{startErr: session.ErrDiscordNotConfigured}
	reg := testRegistry(testGuild, operatorID)
	reg.Register(StartCommand(store, voice))

	resp := dispatchAs(reg, "glyphoxa start", operatorID, nil)

	if len(resp.followups) != 1 || !resp.followups[0].ephemeral {
		t.Fatalf("not-configured reply = %+v, want one ephemeral error", resp.followups)
	}
	got := resp.followups[0].content
	if !strings.Contains(got, "voice channel") || !strings.Contains(got, "channel:") {
		t.Errorf("not-configured reply = %q, want a voice-channel hint naming channel:", got)
	}
	if strings.Contains(strings.ToLower(got), "discord isn't set up") {
		t.Errorf("not-configured reply = %q, must not claim Discord isn't set up when the slash command ran in a linked server", got)
	}
}

func TestStartChannelResolutionPrecedence(t *testing.T) {
	lost := campaign("Lost Mine")

	t.Run("registers optional voice channel option", func(t *testing.T) {
		cmd := StartCommand(&fakeSessionStore{}, &fakeVoice{})
		if len(cmd.Options) != 1 {
			t.Fatalf("options = %d, want 1", len(cmd.Options))
		}
		opt, ok := cmd.Options[0].(discord.ApplicationCommandOptionChannel)
		if !ok {
			t.Fatalf("option 0 type = %T, want ApplicationCommandOptionChannel", cmd.Options[0])
		}
		if opt.Name != "channel" || opt.Required {
			t.Errorf("option = %+v, want optional name 'channel'", opt)
		}
		if len(opt.ChannelTypes) != 1 || opt.ChannelTypes[0] != discord.ChannelTypeGuildVoice {
			t.Errorf("channel types = %v, want [ChannelTypeGuildVoice]", opt.ChannelTypes)
		}
	})

	t.Run("explicit channel option overrides invoker current voice channel", func(t *testing.T) {
		store := &fakeSessionStore{forUser: &lost}
		voice := &fakeVoice{startVS: storage.VoiceSession{ID: uuid.New(), CampaignID: lost.ID}}
		reg := testRegistry(testGuild, operatorID)
		reg.Register(StartCommand(store, voice))

		resp := &fakeResponder{}
		reg.dispatch(context.Background(), "glyphoxa start", &Interaction{
			guildID:        testGuild,
			userID:         operatorID,
			voiceChannelID: "555555555",
			opts: fakeOpts{c: map[string]discord.ResolvedChannel{
				"channel": {ID: snowflake.ID(777777777), Type: discord.ChannelTypeGuildVoice, Name: "Tavern"},
			}},
			resp: resp,
		})

		if voice.started == nil || voice.started.voiceChannelID != "777777777" {
			t.Fatalf("Start = %+v, want explicit channel 777777777", voice.started)
		}
	})

	t.Run("non-voice channel option is refused without calling Start", func(t *testing.T) {
		store := &fakeSessionStore{forUser: &lost}
		voice := &fakeVoice{startVS: storage.VoiceSession{ID: uuid.New(), CampaignID: lost.ID}}
		reg := testRegistry(testGuild, operatorID)
		reg.Register(StartCommand(store, voice))

		resp := &fakeResponder{}
		reg.dispatch(context.Background(), "glyphoxa start", &Interaction{
			guildID: testGuild,
			userID:  operatorID,
			opts: fakeOpts{c: map[string]discord.ResolvedChannel{
				"channel": {ID: snowflake.ID(888888888), Type: discord.ChannelTypeGuildText, Name: "general"},
			}},
			resp: resp,
		})

		if voice.started != nil {
			t.Fatalf("Start called for non-voice channel: %+v", voice.started)
		}
		if len(resp.replies) != 1 || !resp.replies[0].ephemeral || !strings.Contains(strings.ToLower(resp.replies[0].content), "voice channel") {
			t.Errorf("replies = %+v, want ephemeral refusal asking for a voice channel", resp.replies)
		}
	})

	t.Run("invoker current voice channel is used when no channel option is supplied", func(t *testing.T) {
		store := &fakeSessionStore{forUser: &lost}
		voice := &fakeVoice{startVS: storage.VoiceSession{ID: uuid.New(), CampaignID: lost.ID}}
		reg := testRegistry(testGuild, operatorID)
		reg.Register(StartCommand(store, voice))

		resp := &fakeResponder{}
		reg.dispatch(context.Background(), "glyphoxa start", &Interaction{
			guildID:        testGuild,
			userID:         operatorID,
			voiceChannelID: "555555555",
			resp:           resp,
		})

		if voice.started == nil || voice.started.voiceChannelID != "555555555" {
			t.Fatalf("Start = %+v, want invoker voice channel 555555555", voice.started)
		}
	})
}

func TestInvokerVoiceChannelFromCache(t *testing.T) {
	guildID := snowflake.MustParse(testGuild)
	otherGuildID := snowflake.MustParse(otherGuild)
	userID := snowflake.MustParse(operatorID)
	wantChan := snowflake.ID(1476280943785283616)
	otherChan := snowflake.ID(999999999999999999)

	cl := &bot.Client{Caches: cache.New(cache.WithCaches(cache.FlagVoiceStates))}
	putVoiceState(cl, guildID, wantChan, userID)
	putVoiceState(cl, otherGuildID, otherChan, userID)

	payload := `{
		"id": "1", "application_id": "2", "type": 2, "token": "t", "version": 1,
		"guild_id": "` + testGuild + `",
		"member": {"user": {"id": "` + operatorID + `", "username": "gm"}},
		"data": {"id": "3", "name": "glyphoxa", "type": 1,
			"options": [{"type": 1, "name": "start"}]}
	}`
	var aci discord.ApplicationCommandInteraction
	if err := json.Unmarshal([]byte(payload), &aci); err != nil {
		t.Fatalf("unmarshal interaction: %v", err)
	}

	e := &events.ApplicationCommandInteractionCreate{
		GenericEvent:                  events.NewGenericEvent(cl, 0, 0),
		ApplicationCommandInteraction: aci,
	}
	if got := invokerVoiceChannel(e); got != wantChan.String() {
		t.Errorf("invokerVoiceChannel = %q, want %q", got, wantChan.String())
	}

	// Synthetic event with nil GenericEvent must not panic and returns "".
	noClientEvent := &events.ApplicationCommandInteractionCreate{ApplicationCommandInteraction: aci}
	if got := invokerVoiceChannel(noClientEvent); got != "" {
		t.Errorf("invokerVoiceChannel(nil GenericEvent) = %q, want \"\"", got)
	}
}

func TestEndSuccess(t *testing.T) {
	voice := &fakeVoice{stopVS: storage.VoiceSession{ID: uuid.New()}}
	reg := testRegistry(testGuild, operatorID)
	reg.Register(EndCommand(voice))

	resp := dispatchAs(reg, "glyphoxa end", operatorID, nil)

	if !voice.stopCalled {
		t.Fatal("Stop was not called")
	}
	if resp.deferred == nil {
		t.Error("end did not Defer before the slow work")
	}
	// Ephemeral confirmation (see TestStartSuccessUsesResolvedCampaign).
	if len(resp.followups) != 1 || !resp.followups[0].ephemeral {
		t.Errorf("followup = %+v, want one ephemeral confirmation", resp.followups)
	}
}

func TestEndNoneRunning(t *testing.T) {
	voice := &fakeVoice{stopErr: session.ErrNoActiveSession}
	reg := testRegistry(testGuild, operatorID)
	reg.Register(EndCommand(voice))

	resp := dispatchAs(reg, "glyphoxa end", operatorID, nil)

	if len(resp.followups) != 1 || !resp.followups[0].ephemeral {
		t.Fatalf("none-running reply = %+v, want one ephemeral error", resp.followups)
	}
	if !strings.Contains(strings.ToLower(resp.followups[0].content), "no voice session") {
		t.Errorf("none-running reply = %q, want a clear 'none running' message", resp.followups[0].content)
	}
}

// TestStartIntentPending covers the #491-residual (#492): in split/worker mode a
// Start that queues an intent but is not claimed within the budget returns
// ErrIntentPending — a retryable state, not a failure — so the operator gets a
// clear "not claimed yet, try again" message, never the generic error.
func TestStartIntentPending(t *testing.T) {
	lost := campaign("Lost Mine")
	store := &fakeSessionStore{forUser: &lost}
	voice := &fakeVoice{startErr: session.ErrIntentPending}
	reg := testRegistry(testGuild, operatorID)
	reg.Register(StartCommand(store, voice))

	resp := dispatchAs(reg, "glyphoxa start", operatorID, nil)

	if len(resp.followups) != 1 || !resp.followups[0].ephemeral {
		t.Fatalf("pending reply = %+v, want one ephemeral message", resp.followups)
	}
	if !strings.Contains(strings.ToLower(resp.followups[0].content), "try again") {
		t.Errorf("pending reply = %q, want a retryable 'not claimed yet' hint", resp.followups[0].content)
	}
}

// TestStartIntentCancelled covers the #491-residual (#492): a Start cancelled
// before any worker claimed it reports a distinct, clear outcome.
func TestStartIntentCancelled(t *testing.T) {
	lost := campaign("Lost Mine")
	store := &fakeSessionStore{forUser: &lost}
	voice := &fakeVoice{startErr: session.ErrIntentCancelled}
	reg := testRegistry(testGuild, operatorID)
	reg.Register(StartCommand(store, voice))

	resp := dispatchAs(reg, "glyphoxa start", operatorID, nil)

	if len(resp.followups) != 1 || !resp.followups[0].ephemeral {
		t.Fatalf("cancelled reply = %+v, want one ephemeral message", resp.followups)
	}
	if !strings.Contains(strings.ToLower(resp.followups[0].content), "cancel") {
		t.Errorf("cancelled reply = %q, want a clear 'cancelled' message", resp.followups[0].content)
	}
}

// TestEndStopPending covers the #491-residual (#492): in split/worker mode an end
// whose stop the worker has not yet confirmed within the budget returns
// ErrStopPending — a retryable state, reported as such rather than generically.
func TestEndStopPending(t *testing.T) {
	voice := &fakeVoice{stopErr: session.ErrStopPending}
	reg := testRegistry(testGuild, operatorID)
	reg.Register(EndCommand(voice))

	resp := dispatchAs(reg, "glyphoxa end", operatorID, nil)

	if len(resp.followups) != 1 || !resp.followups[0].ephemeral {
		t.Fatalf("stop-pending reply = %+v, want one ephemeral message", resp.followups)
	}
	if !strings.Contains(strings.ToLower(resp.followups[0].content), "try again") {
		t.Errorf("stop-pending reply = %q, want a retryable hint", resp.followups[0].content)
	}
}

// TestSessionOps_TimeoutReadsAsTakingLonger (S7): the slash budget used to equal
// the claim plane's 30s stop budget, so the command's own ctx usually expired
// first and the GM got the generic failure instead of the "taking longer"
// reply. The budget now outlasts the plane's, and a deadline that still wins
// is answered the same friendly way.
func TestSessionOps_TimeoutReadsAsTakingLonger(t *testing.T) {
	plane := session.NewIntentControl(nil, nil, session.IntentControlConfig{})
	if sessionOpTimeout <= plane.StopBudget() || sessionOpTimeout <= plane.StartBudget() {
		t.Fatalf("sessionOpTimeout %s must outlast the claim plane's start/stop budgets (%s/%s)",
			sessionOpTimeout, plane.StartBudget(), plane.StopBudget())
	}

	end := &fakeVoice{stopErr: context.DeadlineExceeded}
	reg := testRegistry(testGuild, operatorID)
	reg.Register(EndCommand(end))
	resp := dispatchAs(reg, "glyphoxa end", operatorID, nil)
	if len(resp.followups) != 1 || !strings.Contains(resp.followups[0].content, "taking longer") {
		t.Errorf("end on a deadline = %+v, want the 'taking longer' reply", resp.followups)
	}

	c := campaign("Lost Mine")
	store := &fakeSessionStore{forUser: &c}
	start := &fakeVoice{startErr: context.DeadlineExceeded}
	reg = testRegistry(testGuild, operatorID)
	reg.Register(StartCommand(store, start))
	resp = dispatchAs(reg, "glyphoxa start", operatorID, nil)
	if len(resp.followups) != 1 || !strings.Contains(resp.followups[0].content, "taking longer") {
		t.Errorf("start on a deadline = %+v, want the 'taking longer' reply", resp.followups)
	}
}

// TestEndForeignTenantSessionRefused pins the cross-tenant guard (#490): the
// Manager is single-active, so a GM in Tenant A must NOT stop a live session that
// belongs to Tenant B — end refuses and never calls Stop.
func TestEndForeignTenantSessionRefused(t *testing.T) {
	foreign := campaignIn(tenantB, "Tenant B session")
	// The live session belongs to tenantB; end runs as tenantA. Stop is Tenant-keyed
	// (#488), so a tenantA end reports ErrNoActiveSession — it can never stop it.
	voice := &fakeVoice{active: true, tenantID: tenantB, snap: storage.VoiceSession{CampaignID: foreign.ID}}
	reg := testRegistry(testGuild, operatorID) // testGuild → tenantA
	reg.Register(EndCommand(voice))

	resp := dispatchAs(reg, "glyphoxa end", operatorID, nil)

	if voice.stopCalled {
		t.Fatal("end stopped a foreign Tenant's live session")
	}
	if len(resp.followups) != 1 || !resp.followups[0].ephemeral {
		t.Fatalf("reply = %+v, want one ephemeral refusal", resp.followups)
	}
}

func TestSessionCommandsRefusedForNonGM(t *testing.T) {
	lost := campaign("Lost Mine")
	store := &fakeSessionStore{list: []storage.Campaign{lost}, forUser: &lost}
	voice := &fakeVoice{}
	reg := testRegistry(testGuild, operatorID) // only operatorID is allowlisted
	reg.Register(UseCommand(store), StartCommand(store, voice), EndCommand(voice))

	for _, key := range []string{"glyphoxa use", "glyphoxa start", "glyphoxa end"} {
		resp := dispatchAs(reg, key, strangerID, map[string]string{"campaign": "Lost Mine"})
		if len(resp.replies) != 1 || !resp.replies[0].ephemeral {
			t.Errorf("%s by non-GM: reply = %+v, want one ephemeral denial", key, resp.replies)
		}
	}
	if len(store.setCalls) != 0 || voice.started != nil || voice.stopCalled {
		t.Errorf("a non-GM reached a handler: set=%d start=%v stop=%v", len(store.setCalls), voice.started, voice.stopCalled)
	}
}

func TestResolveActiveCampaignOrder(t *testing.T) {
	live := campaign("Live Session Campaign")
	selected := campaign("Selected Campaign")
	ctx := context.Background()

	// (1) A live Voice Session wins even over a durable selection.
	s1 := &fakeSessionStore{
		byID:    map[uuid.UUID]storage.Campaign{live.ID: live},
		forUser: &selected,
	}
	v1 := &fakeVoice{active: true, snap: storage.VoiceSession{CampaignID: live.ID}}
	if c, err := resolveActiveCampaign(ctx, s1, v1, tenantA, operatorID); err != nil || c.ID != live.ID {
		t.Errorf("step 1: got %s, %v; want live session campaign %s", c.ID, err, live.ID)
	}

	// (2) No live session → the operator's durable selection.
	s2 := &fakeSessionStore{forUser: &selected}
	if c, err := resolveActiveCampaign(ctx, s2, &fakeVoice{}, tenantA, operatorID); err != nil || c.ID != selected.ID {
		t.Errorf("step 2: got %s, %v; want selection %s", c.ID, err, selected.ID)
	}

	// (3) No session and no selection → FAIL (no most-recently-created fallback on
	// the slash surface, ADR-0009).
	if _, err := resolveActiveCampaign(ctx, &fakeSessionStore{}, &fakeVoice{}, tenantA, operatorID); err != ErrNoActiveCampaign {
		t.Errorf("no session + no selection: err = %v, want ErrNoActiveCampaign", err)
	}
}

// TestResolveActiveCampaignLiveSessionForeignTenant pins #490 test (8): with the
// manager still single-active (#488 unmerged), a live Voice Session belonging to
// ANOTHER Tenant must NOT pin this Tenant's Active Campaign onto the foreign
// campaign. Step 1 counts the live session only when its campaign is in THIS Tenant;
// otherwise it falls through to the durable selection.
func TestResolveActiveCampaignLiveSessionForeignTenant(t *testing.T) {
	ctx := context.Background()
	foreignLive := campaignIn(tenantB, "Tenant B live") // running session's campaign, other Tenant
	mine := campaign("My durable pick")                 // tenantA durable selection

	store := &fakeSessionStore{
		byID:    map[uuid.UUID]storage.Campaign{foreignLive.ID: foreignLive},
		forUser: &mine,
	}
	voice := &fakeVoice{active: true, tenantID: tenantB, snap: storage.VoiceSession{CampaignID: foreignLive.ID}}

	c, err := resolveActiveCampaign(ctx, store, voice, tenantA, operatorID)
	if err != nil || c.ID != mine.ID {
		t.Errorf("got %s, %v; want the tenant-A durable selection %s (foreign live session ignored)", c.ID, err, mine.ID)
	}
}

// TestGlyphoxaUseEndToEnd routes a real grouped `/glyphoxa use` JSON interaction
// through HandleCommand (the disgo listener), proving the wiring from a live
// event to SetActiveCampaign + reply — the same harness the #102 grouped test
// pins.
func TestGlyphoxaUseEndToEnd(t *testing.T) {
	lost := campaign("Lost Mine")
	store := &fakeSessionStore{list: []storage.Campaign{lost}}
	reg := testRegistry(testGuild, operatorID)
	reg.Register(UseCommand(store))

	payload := `{
		"id": "1", "application_id": "2", "type": 2, "token": "t", "version": 1,
		"guild_id": "` + testGuild + `",
		"member": {"user": {"id": "` + operatorID + `", "username": "gm"}},
		"data": {"id": "3", "name": "glyphoxa", "type": 1,
			"options": [{"type": 1, "name": "use", "options": [{"type": 3, "name": "campaign", "value": "Lost Mine"}]}]}
	}`
	var aci discord.ApplicationCommandInteraction
	if err := json.Unmarshal([]byte(payload), &aci); err != nil {
		t.Fatalf("unmarshal grouped interaction: %v", err)
	}

	var reply discord.MessageCreate
	e := &events.ApplicationCommandInteractionCreate{
		ApplicationCommandInteraction: aci,
		Respond: func(_ discord.InteractionResponseType, data discord.InteractionResponseData, _ ...rest.RequestOpt) error {
			reply = data.(discord.MessageCreate)
			return nil
		},
	}
	reg.HandleCommand(e)

	if len(store.setCalls) != 1 || store.setCalls[0].campaignID != lost.ID {
		t.Fatalf("SetActiveCampaign = %+v, want campaign %s", store.setCalls, lost.ID)
	}
	if !strings.Contains(reply.Content, "Lost Mine") {
		t.Errorf("reply = %q, want a confirmation naming the campaign", reply.Content)
	}
}

// TestGlyphoxaUseAutocompleteEndToEnd routes a real grouped `/glyphoxa use`
// AUTOCOMPLETE JSON interaction through HandleAutocomplete: disgo flattens the
// subcommand into AutocompleteInteractionData.SubCommandName + Focused option, so
// this pins that flattening (against a disgo upgrade) for a grouped autocomplete
// — #213's e2e only covers a FLAT autocomplete. It asserts the focused substring
// filters the campaigns and each choice carries the campaign UUID as its value.
func TestGlyphoxaUseAutocompleteEndToEnd(t *testing.T) {
	lost := campaign("Lost Mine")
	store := &fakeSessionStore{list: []storage.Campaign{campaign("Curse of Strahd"), lost}}
	reg := testRegistry(testGuild, operatorID)
	reg.Register(UseCommand(store))

	payload := `{
		"id": "1", "application_id": "2", "type": 4, "token": "t", "version": 1,
		"guild_id": "` + testGuild + `",
		"member": {"user": {"id": "` + operatorID + `", "username": "gm"}},
		"data": {"id": "3", "name": "glyphoxa",
			"options": [{"type": 1, "name": "use", "options": [{"type": 3, "name": "campaign", "value": "lost", "focused": true}]}]}
	}`
	var ai discord.AutocompleteInteraction
	if err := json.Unmarshal([]byte(payload), &ai); err != nil {
		t.Fatalf("unmarshal grouped autocomplete: %v", err)
	}

	var got discord.AutocompleteResult
	e := &events.AutocompleteInteractionCreate{
		AutocompleteInteraction: ai,
		Respond: func(_ discord.InteractionResponseType, data discord.InteractionResponseData, _ ...rest.RequestOpt) error {
			got = data.(discord.AutocompleteResult)
			return nil
		},
	}
	reg.HandleAutocomplete(e)

	if len(got.Choices) != 1 {
		t.Fatalf("grouped autocomplete choices = %+v, want only the 'lost' match", got.Choices)
	}
	c := got.Choices[0].(discord.AutocompleteChoiceString)
	if c.Name != "Lost Mine" || c.Value != lost.ID.String() {
		t.Errorf("choice = %+v, want name 'Lost Mine' value %s", c, lost.ID)
	}
}
