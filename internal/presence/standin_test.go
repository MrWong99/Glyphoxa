package presence

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/disgoorg/disgo/discord"
	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// fakeStandIner is a StandInControl for the /standin command tests: it records
// the SetStandIn calls and reports whether a session is active.
type fakeStandIner struct {
	active     bool
	tenantID   uuid.UUID
	campaignID uuid.UUID
	err        error
	calls      []standInCall
}

type standInCall struct {
	id     string
	active bool
}

func (f *fakeStandIner) Active(_ context.Context, tenantID uuid.UUID) (storage.VoiceSession, bool, error) {
	if !f.active || tenantID != f.tenantID {
		return storage.VoiceSession{}, false, nil
	}
	return storage.VoiceSession{CampaignID: f.campaignID}, true, nil
}

func (f *fakeStandIner) SetStandIn(_ context.Context, _ uuid.UUID, id string, active bool) ([]string, error) {
	f.calls = append(f.calls, standInCall{id, active})
	return nil, f.err
}

// fakeCharacters is the CharacterLister and StandInLister of the tests: chars
// is the Campaign's roster, standins the ones with a live Stand-in. It records
// the Campaign each read was asked for.
type fakeCharacters struct {
	chars    []storage.Character
	standins []storage.Character
	err      error
	asked    []uuid.UUID
}

func (f *fakeCharacters) ListCharacters(_ context.Context, campaignID uuid.UUID) ([]storage.Character, error) {
	f.asked = append(f.asked, campaignID)
	return f.chars, f.err
}

func (f *fakeCharacters) ActiveStandInCharacters(_ context.Context, campaignID uuid.UUID) ([]storage.Character, error) {
	f.asked = append(f.asked, campaignID)
	return f.standins, f.err
}

func standInIC(resp *fakeResponder, character string, off bool) *Interaction {
	opts := fakeOpts{s: map[string]string{"character": character}, b: map[string]bool{}}
	if off {
		opts.b["off"] = true
	}
	return &Interaction{guildID: testGuild, userID: operatorID, opts: opts, resp: resp}
}

// TestStandInCommand_IsFlatGMOnlyWithAutocomplete pins the command shape
// (ADR-0066, on the ADR-0010 GM-only surface): a flat /standin with a required
// autocompleted character and an optional off switch.
func TestStandInCommand_IsFlatGMOnlyWithAutocomplete(t *testing.T) {
	cmd := StandInCommand(&fakeStandIner{}, &fakeCharacters{}, nil)
	if cmd.Path != "standin" || !cmd.GMOnly || cmd.Autocomplete == nil {
		t.Fatalf("StandInCommand shape = {path %q GMOnly %v autocomplete %v}, want GM-only flat /standin with autocomplete", cmd.Path, cmd.GMOnly, cmd.Autocomplete != nil)
	}
	if len(cmd.Options) != 2 || cmd.Options[0].OptionName() != "character" || cmd.Options[1].OptionName() != "off" {
		t.Fatalf("options = %+v, want character then off", cmd.Options)
	}
}

// TestStandInCommand_LocalPathDefersThenActivates: activation reads, posts a
// channel notice and writes, so even the local path Defers before anything
// else. The Character is found by exact name and passed on by its id.
func TestStandInCommand_LocalPathDefersThenActivates(t *testing.T) {
	kira := storage.Character{ID: uuid.New(), Name: "Kira"}
	mgr := &fakeStandIner{active: true, campaignID: uuid.New()}
	chars := &fakeCharacters{chars: []storage.Character{kira, {ID: uuid.New(), Name: "Borin"}}}
	pool := &fakePool{live: true}
	resp := &fakeResponder{}

	if err := StandInCommand(mgr, chars, pool).Handle(context.Background(), standInIC(resp, " kira ", false)); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if resp.deferred == nil || !*resp.deferred {
		t.Fatal("local /standin did not Defer(true)")
	}
	if len(resp.replies) != 0 {
		t.Fatalf("a deferred handler must not CreateMessage; replies = %+v", resp.replies)
	}
	if len(mgr.calls) != 1 || mgr.calls[0] != (standInCall{kira.ID.String(), true}) {
		t.Fatalf("SetStandIn calls = %+v, want one {%s true}", mgr.calls, kira.ID)
	}
	if len(pool.standInCalls) != 0 {
		t.Fatalf("local path relayed %+v, want the local Manager only", pool.standInCalls)
	}
	if len(chars.asked) != 1 || chars.asked[0] != mgr.campaignID {
		t.Fatalf("characters read for %v, want the live session's campaign %s", chars.asked, mgr.campaignID)
	}
	if len(resp.followups) != 1 || !resp.followups[0].ephemeral || !strings.Contains(resp.followups[0].content, "Kira") || !strings.Contains(resp.followups[0].content, "on") {
		t.Fatalf("confirmation = %+v, want an ephemeral one naming Kira", resp.followups)
	}
}

// TestStandInCommand_OffDeactivates: off:true sends the Stand-in home, picked
// by id as the autocomplete delivers it.
func TestStandInCommand_OffDeactivates(t *testing.T) {
	kira := storage.Character{ID: uuid.New(), Name: "Kira"}
	mgr := &fakeStandIner{active: true, campaignID: uuid.New()}
	resp := &fakeResponder{}

	if err := StandInCommand(mgr, &fakeCharacters{chars: []storage.Character{kira}}, nil).Handle(context.Background(), standInIC(resp, kira.ID.String(), true)); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(mgr.calls) != 1 || mgr.calls[0] != (standInCall{kira.ID.String(), false}) {
		t.Fatalf("SetStandIn calls = %+v, want one {%s false}", mgr.calls, kira.ID)
	}
	if len(resp.followups) != 1 || !strings.Contains(resp.followups[0].content, "off") {
		t.Fatalf("confirmation = %+v, want the switched-off wording", resp.followups)
	}
}

// TestStandInCommand_SessionOnAnotherWorker: the local Manager holds no session
// but the pool does — Defer, relay through the claim plane, confirm.
func TestStandInCommand_SessionOnAnotherWorker(t *testing.T) {
	kira := storage.Character{ID: uuid.New(), Name: "Kira"}
	mgr := &fakeStandIner{}
	pool := &fakePool{live: true, campaignID: uuid.New()}
	chars := &fakeCharacters{chars: []storage.Character{kira}}
	resp := &fakeResponder{}

	if err := StandInCommand(mgr, chars, pool).Handle(context.Background(), standInIC(resp, kira.ID.String(), false)); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if resp.deferred == nil || !*resp.deferred {
		t.Fatal("cross-pod /standin did not Defer(true)")
	}
	if len(mgr.calls) != 0 {
		t.Fatalf("cross-pod path drove the LOCAL manager: %+v", mgr.calls)
	}
	if len(pool.standInCalls) != 1 || pool.standInCalls[0] != (standInCall{kira.ID.String(), true}) {
		t.Fatalf("pool relay calls = %+v, want one {%s true}", pool.standInCalls, kira.ID)
	}
	if len(chars.asked) != 1 || chars.asked[0] != pool.campaignID {
		t.Fatalf("characters read for %v, want the pool session's campaign %s", chars.asked, pool.campaignID)
	}
	if len(resp.followups) != 1 || !resp.followups[0].ephemeral || !strings.Contains(resp.followups[0].content, "Kira") {
		t.Fatalf("confirmation = %+v, want an ephemeral one naming Kira", resp.followups)
	}
}

// TestStandInCommand_NoSessionAnywhere: the guard, answered on the deferred
// placeholder, with no roster read and no write.
func TestStandInCommand_NoSessionAnywhere(t *testing.T) {
	for name, pool := range map[string]PoolControl{"all mode": nil, "idle pool": &fakePool{}} {
		t.Run(name, func(t *testing.T) {
			mgr := &fakeStandIner{}
			chars := &fakeCharacters{}
			resp := &fakeResponder{}
			if err := StandInCommand(mgr, chars, pool).Handle(context.Background(), standInIC(resp, "Kira", false)); err != nil {
				t.Fatalf("Handle: %v", err)
			}
			if len(resp.followups) != 1 || resp.followups[0].content != noSessionReply {
				t.Fatalf("reply = %+v, want the no-session guard", resp.followups)
			}
			if len(mgr.calls) != 0 || len(chars.asked) != 0 {
				t.Fatalf("idle handler acted: calls %+v, reads %v", mgr.calls, chars.asked)
			}
		})
	}
}

// TestStandInCommand_UnknownOrAmbiguousCharacter: a name nobody has, an id from
// elsewhere and a name two Characters share are each refused without a write.
func TestStandInCommand_UnknownOrAmbiguousCharacter(t *testing.T) {
	chars := &fakeCharacters{chars: []storage.Character{
		{ID: uuid.New(), Name: "Kira"}, {ID: uuid.New(), Name: "Twin"}, {ID: uuid.New(), Name: "twin"},
	}}
	for input, want := range map[string]string{
		"Nobody":            "No character",
		uuid.New().String(): "No character",
		"Kir":               "No character",
		"Twin":              "more than one",
	} {
		mgr := &fakeStandIner{active: true}
		resp := &fakeResponder{}
		if err := StandInCommand(mgr, chars, nil).Handle(context.Background(), standInIC(resp, input, false)); err != nil {
			t.Fatalf("%q: Handle: %v", input, err)
		}
		if len(mgr.calls) != 0 {
			t.Errorf("%q: SetStandIn called: %+v", input, mgr.calls)
		}
		if len(resp.followups) != 1 || !strings.Contains(resp.followups[0].content, want) {
			t.Errorf("%q: reply = %+v, want one containing %q", input, resp.followups, want)
		}
	}
}

// TestStandInCommand_RosterReadFailureIsReturned: a failed Character read goes
// back to the Registry for its generic reply and log.
func TestStandInCommand_RosterReadFailureIsReturned(t *testing.T) {
	boom := errors.New("db: connection reset")
	err := StandInCommand(&fakeStandIner{active: true}, &fakeCharacters{err: boom}, nil).Handle(context.Background(), standInIC(&fakeResponder{}, "Kira", false))
	if !errors.Is(err, boom) {
		t.Fatalf("Handle = %v, want the read failure", err)
	}
}

// standInRefusals is every refusal a Stand-in activation can come back with and
// a fragment of the remedy the GM must be told.
var standInRefusals = []struct {
	err  error
	want string
}{
	{session.ErrCharacterNotInCampaign, "isn't part of the running session's campaign"},
	{session.ErrStandInNoConsent, "hasn't allowed"},
	{session.ErrStandInVoiceless, "no stand-in voice"},
	{session.ErrStandInNoEntry, "wiki entry"},
	// The Character, not the NPC: the live session keeps its NPCs' start names.
	{session.ErrStandInNameCollision, "Rename the character"},
	{session.ErrStandInNoticeFailed, "notice"},
}

// TestStandInCommand_RefusalsNameTheRemedy: each of the six refusals reaches
// the GM as its own next step on BOTH paths — never the generic failure, never
// a claim of success, and never logged as an unexpected error.
func TestStandInCommand_RefusalsNameTheRemedy(t *testing.T) {
	kira := storage.Character{ID: uuid.New(), Name: "Kira"}
	chars := &fakeCharacters{chars: []storage.Character{kira}}
	seen := map[string]error{}
	for _, tc := range standInRefusals {
		wrapped := fmt.Errorf("wrapped: %w", tc.err)
		paths := map[string]Command{
			"local":     StandInCommand(&fakeStandIner{active: true, err: wrapped}, chars, nil),
			"cross-pod": StandInCommand(&fakeStandIner{}, chars, &fakePool{live: true, standInErr: wrapped}),
		}
		for path, cmd := range paths {
			t.Run(tc.err.Error()+"/"+path, func(t *testing.T) {
				var logs bytes.Buffer
				resp := &fakeResponder{}
				ic := standInIC(resp, "Kira", false)
				ic.log = slog.New(slog.NewTextHandler(&logs, nil))
				if err := cmd.Handle(context.Background(), ic); err != nil {
					t.Fatalf("Handle: %v", err)
				}
				if len(resp.followups) != 1 {
					t.Fatalf("followups = %+v, want one", resp.followups)
				}
				got := resp.followups[0].content
				if got == controlFailedReply || got == standInConfirmation("Kira", true) || !strings.Contains(got, tc.want) {
					t.Fatalf("reply = %q, want its own remedy containing %q", got, tc.want)
				}
				if prev, dup := seen[got]; dup && !errors.Is(prev, tc.err) {
					t.Errorf("%v and %v share the reply %q", prev, tc.err, got)
				}
				seen[got] = tc.err
				if logs.Len() != 0 {
					t.Errorf("an expected refusal was logged: %s", logs.String())
				}
			})
		}
	}
}

// TestStandInCommand_UnexpectedFailureAndPending: anything else is the generic
// failure; an unconfirmed relay keeps the honest not-confirmed wording.
func TestStandInCommand_UnexpectedFailureAndPending(t *testing.T) {
	kira := storage.Character{ID: uuid.New(), Name: "Kira"}
	chars := &fakeCharacters{chars: []storage.Character{kira}}
	boom := errors.New("session: record stand-in: db down")
	for name, tc := range map[string]struct {
		cmd  Command
		want string
	}{
		"local":     {StandInCommand(&fakeStandIner{active: true, err: boom}, chars, nil), controlFailedReply},
		"cross-pod": {StandInCommand(&fakeStandIner{}, chars, &fakePool{live: true, standInErr: boom}), controlFailedReply},
		"pending":   {StandInCommand(&fakeStandIner{}, chars, &fakePool{live: true, standInErr: session.ErrControlPending}), "not confirmed"},
		"ended":     {StandInCommand(&fakeStandIner{active: true, err: session.ErrNoActiveSession}, chars, nil), noSessionReply},
	} {
		resp := &fakeResponder{}
		if err := tc.cmd.Handle(context.Background(), standInIC(resp, "Kira", false)); err != nil {
			t.Fatalf("%s: Handle: %v", name, err)
		}
		if len(resp.followups) != 1 || !strings.Contains(resp.followups[0].content, tc.want) || strings.Contains(resp.followups[0].content, "db down") {
			t.Errorf("%s: reply = %+v, want %q without the raw error", name, resp.followups, tc.want)
		}
	}
}

// TestStandInCommand_AutocompleteOffersTheCampaignsCharacters: every Character
// of the live session's Campaign whose name starts with what the GM typed,
// name shown and id as the value; nothing without a session.
func TestStandInCommand_AutocompleteOffersTheCampaignsCharacters(t *testing.T) {
	kira := storage.Character{ID: uuid.New(), Name: "Kira"}
	chars := &fakeCharacters{chars: []storage.Character{{ID: uuid.New(), Name: "Borin"}, kira}}
	mgr := &fakeStandIner{active: true, campaignID: uuid.New()}

	choices, err := StandInCommand(mgr, chars, nil).Autocomplete(context.Background(), sayAC("ki"))
	if err != nil {
		t.Fatalf("Autocomplete: %v", err)
	}
	if got := choiceNames(choices); len(got) != 1 || got[0] != "Kira="+kira.ID.String() {
		t.Fatalf("choices = %v, want only Kira with her id", got)
	}
	if len(chars.asked) != 1 || chars.asked[0] != mgr.campaignID {
		t.Fatalf("characters read for %v, want the live session's campaign", chars.asked)
	}

	choices, err = StandInCommand(&fakeStandIner{}, chars, nil).Autocomplete(context.Background(), sayAC(""))
	if err != nil || len(choices) != 0 {
		t.Fatalf("idle autocomplete = %v, %v; want nothing", choices, err)
	}
}

// TestWithStandIns_SayReachesAnActiveStandIn: a Stand-in is no Agent row, so
// the plain roster refuses it; wrapped, /say finds it by name, sees the voice
// the GM gave it, and CALLS SayAs with the Character id.
func TestWithStandIns_SayReachesAnActiveStandIn(t *testing.T) {
	bart := storage.Agent{ID: uuid.New(), Name: "Bart", Voice: testVoice}
	campaign := uuid.New()
	kira := storage.Character{ID: uuid.New(), CampaignID: campaign, Name: "Kira", Aliases: []string{"Kiki"}, StandInVoice: testVoice}
	base := &fakeLister{agents: []storage.Agent{bart}}
	standins := &fakeCharacters{standins: []storage.Character{kira}}

	sayer := &fakeSayer{active: true, campaignID: campaign}
	resp := &fakeResponder{}
	if err := SayCommand(sayer, base, nil).Handle(context.Background(), sayIC(resp, "hello", "Kira")); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(sayer.calls) != 0 {
		t.Fatalf("the plain roster reached a stand-in: %+v", sayer.calls)
	}

	for _, as := range []string{"Kira", "kiki", kira.ID.String()} {
		sayer = &fakeSayer{active: true, campaignID: campaign}
		resp = &fakeResponder{}
		if err := SayCommand(sayer, WithStandIns(base, standins), nil).Handle(context.Background(), sayIC(resp, "hello", as)); err != nil {
			t.Fatalf("as %q: Handle: %v", as, err)
		}
		if len(sayer.calls) != 1 || sayer.calls[0] != (sayCall{kira.ID.String(), "hello"}) {
			t.Fatalf("as %q: SayAs calls = %+v, want one for the Character id %s", as, sayer.calls, kira.ID)
		}
		if len(resp.replies) != 1 || resp.replies[0].content != "Speaking as Kira." {
			t.Fatalf("as %q: reply = %+v, want the success confirmation, not the voiceless refusal", as, resp.replies)
		}
	}
	if got := standins.asked[len(standins.asked)-1]; got != campaign {
		t.Fatalf("stand-ins read for %s, want the session's campaign %s", got, campaign)
	}

	// Agents keep working through the wrapper, and the cross-pod relay carries
	// the Character id too.
	pool := &fakePool{live: true, campaignID: campaign}
	resp = &fakeResponder{}
	if err := SayCommand(&fakeSayer{}, WithStandIns(base, standins), pool).Handle(context.Background(), sayIC(resp, "hello", "Kira")); err != nil {
		t.Fatalf("cross-pod Handle: %v", err)
	}
	if len(pool.sayCalls) != 1 || pool.sayCalls[0].id != kira.ID.String() {
		t.Fatalf("cross-pod say calls = %+v, want one for %s", pool.sayCalls, kira.ID)
	}
	sayer = &fakeSayer{active: true, campaignID: campaign}
	if err := SayCommand(sayer, WithStandIns(base, standins), nil).Handle(context.Background(), sayIC(&fakeResponder{}, "hello", "Bart")); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(sayer.calls) != 1 || sayer.calls[0].agentID != bart.ID.String() {
		t.Fatalf("SayAs calls = %+v, want Bart", sayer.calls)
	}
}

// TestWithStandIns_DirectResolvesAnActiveStandIn: /direct steers a Stand-in
// like any NPC.
func TestWithStandIns_DirectResolvesAnActiveStandIn(t *testing.T) {
	kira := storage.Character{ID: uuid.New(), Name: "Kira", StandInVoice: testVoice}
	mgr := &fakeDirector{active: true, tenantID: tenantA, campaignID: uuid.New()}
	resp := &fakeResponder{}
	lister := WithStandIns(&fakeLister{}, &fakeCharacters{standins: []storage.Character{kira}})

	if err := DirectCommand(mgr, lister, nil).Handle(context.Background(), directIC(resp, tenantA, "Kira", "stay quiet", 2)); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(mgr.calls) != 1 || mgr.calls[0] != (directCall{kira.ID.String(), "stay quiet", 2}) {
		t.Fatalf("DirectAs calls = %+v, want one for the Character id %s", mgr.calls, kira.ID)
	}
	if len(resp.replies) != 1 || resp.replies[0].content != directConfirmation("Kira", "stay quiet", 2) {
		t.Fatalf("reply = %+v, want the directing confirmation", resp.replies)
	}
}

// TestWithStandIns_AutocompleteAndMute: the wrapped roster offers the Stand-in
// to /say's autocomplete; the mute command, which is handed the plain roster,
// neither offers nor resolves it.
func TestWithStandIns_AutocompleteAndMute(t *testing.T) {
	bart := storage.Agent{ID: uuid.New(), Name: "Bart", Voice: testVoice}
	kira := storage.Character{ID: uuid.New(), Name: "Kira", StandInVoice: testVoice}
	base := &fakeLister{agents: []storage.Agent{bart}}
	wrapped := WithStandIns(base, &fakeCharacters{standins: []storage.Character{kira}})

	choices, err := SayCommand(&fakeSayer{active: true}, wrapped, nil).Autocomplete(context.Background(), sayAC(""))
	if err != nil {
		t.Fatalf("say Autocomplete: %v", err)
	}
	if got := choiceNames(choices); len(got) != 2 || got[0] != "Bart="+bart.ID.String() || got[1] != "Kira="+kira.ID.String() {
		t.Fatalf("say choices = %v, want Bart then the stand-in Kira", got)
	}

	muter := &fakeMuter{active: true}
	choices, err = MuteCommand(muter, base, nil).Autocomplete(context.Background(), muteAC(""))
	if err != nil {
		t.Fatalf("mute Autocomplete: %v", err)
	}
	if got := choiceNames(choices); len(got) != 1 || got[0] != "Bart="+bart.ID.String() {
		t.Fatalf("mute choices = %v, want Bart only", got)
	}
	if err := MuteCommand(muter, base, nil).Handle(context.Background(), muteIC(&fakeResponder{}, "Kira")); err != nil {
		t.Fatalf("mute Handle: %v", err)
	}
	if len(muter.agentCalls) != 0 {
		t.Fatalf("mute reached a stand-in: %+v", muter.agentCalls)
	}
}

// TestWithStandIns_ReadFailures: either read failing fails the roster read.
func TestWithStandIns_ReadFailures(t *testing.T) {
	boom := errors.New("db: connection reset")
	if _, err := WithStandIns(&fakeLister{err: boom}, &fakeCharacters{}).ListAgents(context.Background(), uuid.New()); !errors.Is(err, boom) {
		t.Errorf("agent read failure = %v, want it returned", err)
	}
	if _, err := WithStandIns(&fakeLister{}, &fakeCharacters{err: boom}).ListAgents(context.Background(), uuid.New()); !errors.Is(err, boom) {
		t.Errorf("stand-in read failure = %v, want it returned", err)
	}
}

// choiceNames renders autocomplete choices as "name=value", in order.
func choiceNames(choices []discord.AutocompleteChoice) []string {
	out := make([]string, 0, len(choices))
	for _, c := range choices {
		s := c.(discord.AutocompleteChoiceString)
		out = append(out, s.Name+"="+s.Value)
	}
	return out
}

// TestStandInRefusalReply_NameCollisionDoesNotSendTheGMToTheNPC: renaming the
// colliding NPC changes the database but not the running session's roster, so a
// reply that offers it walks the GM into a Stand-in that is announced and never
// answers. The remedy that works now is renaming the Character.
func TestStandInRefusalReply_NameCollisionDoesNotSendTheGMToTheNPC(t *testing.T) {
	reply, ok := standInRefusalReply(session.ErrStandInNameCollision)
	if !ok {
		t.Fatal("no reply for a name collision")
	}
	if strings.Contains(reply, "Rename one of them") {
		t.Errorf("reply still offers renaming either side: %q", reply)
	}
	for _, want := range []string{"Rename the character", "next session"} {
		if !strings.Contains(reply, want) {
			t.Errorf("reply %q does not say %q", reply, want)
		}
	}
}
