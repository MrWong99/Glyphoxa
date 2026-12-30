package transcript

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/pkg/voice/orchestrator"
	"github.com/MrWong99/Glyphoxa/pkg/voice/tts"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

// fakeSessions is a settable Resolve source modelling ONE live Voice Session
// (#487): the relay/chunker attribute a stamped event to it when its SessionID
// matches and the session is active.
type fakeSessions struct {
	id       uuid.UUID
	campaign uuid.UUID
	active   bool
}

func (f *fakeSessions) Resolve(id uuid.UUID) (storage.VoiceSession, bool) {
	if !f.active || id != f.id {
		return storage.VoiceSession{}, false
	}
	return storage.VoiceSession{ID: f.id, CampaignID: f.campaign}, true
}

// multiSessions resolves any of a fixed set of live Voice Sessions by id — the
// registry stand-in for the #487 two-session isolation tests.
type multiSessions struct {
	live map[uuid.UUID]storage.VoiceSession
}

func newMultiSessions(vss ...storage.VoiceSession) *multiSessions {
	m := &multiSessions{live: map[uuid.UUID]storage.VoiceSession{}}
	for _, vs := range vss {
		m.live[vs.ID] = vs
	}
	return m
}

func (m *multiSessions) Resolve(id uuid.UUID) (storage.VoiceSession, bool) {
	vs, ok := m.live[id]
	return vs, ok
}

func at(sec int) time.Time {
	return time.Date(2026, 6, 27, 18, 0, sec, 0, time.UTC)
}

// fwd bridges a test's session bus onto a fresh process bus, stamping every event
// with fs's session id (mirrors voiceevent.Forward and the Manager wiring, #487):
// the relay/chunker subscribe to the returned process bus, while test bodies keep
// publishing unstamped events on the session bus.
func fwd(t *testing.T, sessBus *voiceevent.Bus, fs *fakeSessions) *voiceevent.Bus {
	t.Helper()
	proc := voiceevent.NewBus()
	t.Cleanup(voiceevent.Forward(sessBus, proc, fs.id.String()))
	return proc
}

// liveRelay returns a relay wired to a bus with one active session.
func liveRelay(t *testing.T) (*voiceevent.Bus, *Relay, *fakeSessions, string) {
	t.Helper()
	bus := voiceevent.NewBus()
	fs := &fakeSessions{id: uuid.New(), active: true}
	r := NewRelay(fwd(t, bus, fs), fs, nil, nil)
	return bus, r, fs, fs.id.String()
}

func TestKindFor(t *testing.T) {
	cases := map[string]Kind{
		"gm":        KindGM,
		"player":    KindPlayer,
		"butler":    KindButler,
		"character": KindNPC,
		"standin":   KindStandIn,
		"":          KindNPC, // any other Agent role
	}
	for role, want := range cases {
		if got := kindFor(role); got != want {
			t.Errorf("kindFor(%q) = %q, want %q", role, got, want)
		}
	}
}

// TestProjection_LinesAndOrder feeds one turn (human → routed → two reply
// sentences → end) and asserts the projected lines: an anonymous human lane and
// a coalesced NPC reply, in order.
func TestProjection_LinesAndOrder(t *testing.T) {
	bus, r, _, id := liveRelay(t)

	bus.Publish(voiceevent.STTFinal{At: at(1), Text: "Hello Bart", TurnID: "t1"})
	bus.Publish(voiceevent.AddressRouted{
		At: at(2), Text: "Hello Bart", TurnID: "t1",
		Target: voiceevent.AddressTarget{AgentID: "bart", AgentRole: "character", Name: "Bart"},
	})
	bus.Publish(voiceevent.TTSInvoked{At: at(3), Sentence: "Well met.", TurnID: "t1"})
	bus.Publish(voiceevent.FirstAudio{At: at(3), TurnID: "t1"})
	bus.Publish(voiceevent.TTSInvoked{At: at(4), Sentence: "What'll it be?", TurnID: "t1"})
	bus.Publish(voiceevent.FirstAudio{At: at(4), TurnID: "t1"})
	bus.Publish(voiceevent.TurnEnded{At: at(5), TurnID: "t1", Reason: voiceevent.TurnEndBarge})

	v := r.View(id)
	if len(v.Lines) != 2 {
		t.Fatalf("got %d lines, want 2: %+v", len(v.Lines), v.Lines)
	}
	human := v.Lines[0]
	if human.Who != "Player / DM" || human.Kind != KindPlayer || human.Tag != "" || human.Text != "Hello Bart" {
		t.Errorf("human line = %+v", human)
	}
	npc := v.Lines[1]
	if npc.Who != "Bart" || npc.Kind != KindNPC || npc.Tag != "NPC" {
		t.Errorf("npc line meta = %+v", npc)
	}
	if npc.Text != "Well met. What'll it be?" {
		t.Errorf("npc coalesced text = %q, want %q", npc.Text, "Well met. What'll it be?")
	}
}

// TestProjection_SpeakerID is #278: an STTFinal carrying a SpeakerID projects a
// human Line stamped with that snowflake AND tees it onto the persisted op — while
// the rendering (who / Kind / Tag) is UNTOUCHED ("Player / DM", player, no pill):
// attribution is #281's slice, this only threads the id through.
func TestProjection_SpeakerID(t *testing.T) {
	bus := voiceevent.NewBus()
	fs := &fakeSessions{id: uuid.New(), active: true}
	store := newFakeLineStore()
	r := NewRelay(fwd(t, bus, fs), fs, store, nil)

	bus.Publish(voiceevent.STTFinal{At: at(1), Text: "Hello", TurnID: "t1", SpeakerID: "111"})

	v := r.View(fs.id.String())
	if len(v.Lines) != 1 {
		t.Fatalf("got %d lines, want 1: %+v", len(v.Lines), v.Lines)
	}
	l := v.Lines[0]
	if l.SpeakerID != "111" {
		t.Errorf("Line.SpeakerID = %q, want 111", l.SpeakerID)
	}
	// Rendering untouched — attribution is #281, not this slice.
	if l.Who != "Player / DM" || l.Kind != KindPlayer || l.Tag != "" {
		t.Errorf("rendering changed: who=%q kind=%q tag=%q, want Player / DM / player / \"\"", l.Who, l.Kind, l.Tag)
	}

	if _, err := r.Finalize(context.Background(), fs.id); err != nil {
		t.Fatalf("Finalize: %v", err)
	}
	got, _ := store.ListTranscriptLines(context.Background(), fs.id)
	if len(got) != 1 {
		t.Fatalf("persisted %d lines, want 1", len(got))
	}
	if got[0].SpeakerDiscordUserID != "111" {
		t.Errorf("persisted SpeakerDiscordUserID = %q, want 111", got[0].SpeakerDiscordUserID)
	}
}

// TestProjection_EmptySpeakerID is #278: an unattributed STTFinal (empty SpeakerID)
// leaves Line.SpeakerID "" and persists it empty — the pre-#278 anonymous path,
// byte-identical.
func TestProjection_EmptySpeakerID(t *testing.T) {
	bus := voiceevent.NewBus()
	fs := &fakeSessions{id: uuid.New(), active: true}
	store := newFakeLineStore()
	r := NewRelay(fwd(t, bus, fs), fs, store, nil)

	bus.Publish(voiceevent.STTFinal{At: at(1), Text: "Silent", TurnID: "t1"})

	if l := r.View(fs.id.String()).Lines[0]; l.SpeakerID != "" {
		t.Errorf("Line.SpeakerID = %q, want \"\" (unattributed)", l.SpeakerID)
	}
	if _, err := r.Finalize(context.Background(), fs.id); err != nil {
		t.Fatalf("Finalize: %v", err)
	}
	got, _ := store.ListTranscriptLines(context.Background(), fs.id)
	if got[0].SpeakerDiscordUserID != "" {
		t.Errorf("persisted SpeakerDiscordUserID = %q, want \"\"", got[0].SpeakerDiscordUserID)
	}
}

// TestProjection_MuteFrame pins the mute relay (#211): a MuteChanged projects a
// "mute" frame carrying agent_id + muted, and the frame rides the ring so a
// Last-Event-ID reconnect replays it (no snapshot change — the reload truth is
// GetSession).
func TestProjection_MuteFrame(t *testing.T) {
	bus, r, _, id := liveRelay(t)

	bus.Publish(voiceevent.MuteChanged{At: at(1), AgentID: "bart", Muted: true})

	frames := r.Frames(id, 0)
	var mute *Frame
	for i := range frames {
		if frames[i].Event == "mute" {
			mute = &frames[i]
			break
		}
	}
	if mute == nil {
		t.Fatalf("no mute frame emitted; frames: %+v", frames)
	}
	var payload struct {
		AgentID string `json:"agent_id"`
		Muted   bool   `json:"muted"`
	}
	if err := json.Unmarshal(mute.Data, &payload); err != nil {
		t.Fatalf("mute frame payload: %v", err)
	}
	if payload.AgentID != "bart" || !payload.Muted {
		t.Fatalf("mute frame payload = %+v, want {bart true}", payload)
	}

	// An unmute rides the ring too.
	bus.Publish(voiceevent.MuteChanged{At: at(2), AgentID: "bart", Muted: false})
	frames = r.Frames(id, 0)
	unmutes := 0
	for _, f := range frames {
		if f.Event == "mute" {
			unmutes++
		}
	}
	if unmutes != 2 {
		t.Fatalf("mute frames on the ring = %d, want 2 (mute + unmute)", unmutes)
	}

	// The mute frame does NOT change the transcript snapshot lines.
	if v := r.View(id); len(v.Lines) != 0 {
		t.Fatalf("mute frame added %d transcript lines, want 0 (reload truth is GetSession)", len(v.Lines))
	}
}

// TestProjection_SceneFrame pins the Scene relay (ADR-0072): a SceneChanged
// projects a "scene" frame with exactly the keys scene_id, name, agent_ids and
// off_scene_agent_ids, the lists always arrays (never null), and no
// transcript line.
func TestProjection_SceneFrame(t *testing.T) {
	bus, r, _, id := liveRelay(t)

	bus.Publish(voiceevent.SceneChanged{At: at(1), SceneID: "s1", Name: "The pub",
		AgentIDs: []string{"bart"}, OffAgentIDs: []string{"greta", "oz"}, HasBackdrop: true, BackdropRev: "rev123"})
	bus.Publish(voiceevent.SceneChanged{At: at(2)}) // ended, nil slices

	var scenes []map[string]json.RawMessage
	for _, f := range r.Frames(id, 0) {
		if f.Event != "scene" {
			continue
		}
		var m map[string]json.RawMessage
		if err := json.Unmarshal(f.Data, &m); err != nil {
			t.Fatalf("scene frame payload: %v", err)
		}
		scenes = append(scenes, m)
	}
	if len(scenes) != 2 {
		t.Fatalf("scene frames = %d, want 2", len(scenes))
	}
	want := `{"agent_ids":["bart"],"backdrop_rev":"rev123","has_backdrop":true,"name":"The pub","off_scene_agent_ids":["greta","oz"],"scene_id":"s1"}`
	if got := mustCanon(t, scenes[0]); got != want {
		t.Fatalf("scene frame = %s, want %s", got, want)
	}
	wantEnded := `{"agent_ids":[],"backdrop_rev":"","has_backdrop":false,"name":"","off_scene_agent_ids":[],"scene_id":""}`
	if got := mustCanon(t, scenes[1]); got != wantEnded {
		t.Fatalf("ended scene frame = %s, want %s", got, wantEnded)
	}
	if v := r.View(id); len(v.Lines) != 0 {
		t.Fatalf("scene frame added %d transcript lines, want 0", len(v.Lines))
	}
}

// mustCanon re-marshals a decoded object with sorted keys.
func mustCanon(t *testing.T, m map[string]json.RawMessage) string {
	t.Helper()
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return string(b)
}

// TestProjection_SpendCapFrame pins the spend-cap relay (#130): a SpendCapReached
// projects a "spendcap" frame carrying the level, the frame rides the ring for a
// Last-Event-ID reconnect, and it does NOT change the transcript snapshot lines
// (the reload truth is GetSession).
func TestProjection_SpendCapFrame(t *testing.T) {
	bus, r, _, id := liveRelay(t)

	bus.Publish(voiceevent.SpendCapReached{At: at(1), Level: voiceevent.SpendCapSoft})
	bus.Publish(voiceevent.SpendCapReached{At: at(2), Level: voiceevent.SpendCapHard})

	frames := r.Frames(id, 0)
	var levels []string
	for _, f := range frames {
		if f.Event != "spendcap" {
			continue
		}
		var p spendcapFrame
		if err := json.Unmarshal(f.Data, &p); err != nil {
			t.Fatalf("spendcap frame payload: %v", err)
		}
		levels = append(levels, p.Level)
	}
	if len(levels) != 2 || levels[0] != "soft" || levels[1] != "hard" {
		t.Fatalf("spendcap frame levels = %v, want [soft hard]", levels)
	}

	if v := r.View(id); len(v.Lines) != 0 {
		t.Fatalf("spendcap frame added %d transcript lines, want 0 (reload truth is GetSession)", len(v.Lines))
	}
}

// TestProjection_RecordingFrame pins the recording SSE relay: a
// RecordingStateChanged projects a "recording" frame carrying recording_id,
// active, and RFC3339 started_at (omitted when !Active), rides the ring for
// Last-Event-ID replay, adds no transcript line, and is dropped by
// guestFilterFrame for Campaign Guests.
func TestProjection_RecordingFrame(t *testing.T) {
	bus, r, _, id := liveRelay(t)

	recID := uuid.New().String()
	started := time.Date(2026, 6, 27, 18, 5, 10, 0, time.UTC)

	bus.Publish(voiceevent.RecordingStateChanged{
		At:          started,
		RecordingID: recID,
		Active:      true,
		StartedAt:   started,
	})
	bus.Publish(voiceevent.RecordingStateChanged{
		At:          started.Add(30 * time.Second),
		RecordingID: recID,
		Active:      false,
	})

	var frames []Frame
	for _, f := range r.Frames(id, 0) {
		if f.Event == "recording" {
			frames = append(frames, f)
		}
	}
	if len(frames) != 2 {
		t.Fatalf("recording frames = %d, want 2", len(frames))
	}

	var m0, m1 map[string]json.RawMessage
	if err := json.Unmarshal(frames[0].Data, &m0); err != nil {
		t.Fatalf("unmarshal active recording frame: %v", err)
	}
	wantActive := fmt.Sprintf(`{"active":true,"recording_id":%q,"started_at":"2026-06-27T18:05:10Z"}`, recID)
	if got := mustCanon(t, m0); got != wantActive {
		t.Fatalf("active recording frame = %s, want %s", got, wantActive)
	}

	if err := json.Unmarshal(frames[1].Data, &m1); err != nil {
		t.Fatalf("unmarshal stopped recording frame: %v", err)
	}
	wantStopped := fmt.Sprintf(`{"active":false,"recording_id":%q}`, recID)
	if got := mustCanon(t, m1); got != wantStopped {
		t.Fatalf("stopped recording frame = %s, want %s", got, wantStopped)
	}

	// Campaign Guests must never receive recording frames.
	for i, f := range frames {
		if _, keep := guestFilterFrame(f); keep {
			t.Errorf("recording frame %d passed guestFilterFrame, want dropped", i)
		}
	}

	if v := r.View(id); len(v.Lines) != 0 {
		t.Fatalf("recording frame added %d transcript lines, want 0 (reload truth is GetSession)", len(v.Lines))
	}
}

// connFrame is the decoded payload of a "connection" SSE frame.
type connFrame struct {
	State  string `json:"state"`
	Detail string `json:"detail"`
}

// connectionFrames extracts and decodes the "connection" frames from a ring dump.
func connectionFrames(t *testing.T, frames []Frame) []connFrame {
	t.Helper()
	var out []connFrame
	for _, f := range frames {
		if f.Event != "connection" {
			continue
		}
		var c connFrame
		if err := json.Unmarshal(f.Data, &c); err != nil {
			t.Fatalf("connection frame payload: %v", err)
		}
		out = append(out, c)
	}
	return out
}

// TestProjection_ConnectionState is #123 (AC3): connecting→connected while active
// emits two "connection" frames onto the ring and the live View reflects the latest
// state; a fatal {failed} frame — published by the loop while the session is STILL
// active (before the Manager clears the slot) — rides the ring too, carrying the
// readable reason, so the Session screen flips to failed without a reload.
func TestProjection_ConnectionState(t *testing.T) {
	bus, r, fs, id := liveRelay(t)

	bus.Publish(voiceevent.ConnectionStateChanged{At: at(1), State: voiceevent.ConnectionConnecting})
	bus.Publish(voiceevent.ConnectionStateChanged{At: at(2), State: voiceevent.ConnectionConnected})

	conns := connectionFrames(t, r.Frames(id, 0))
	if len(conns) != 2 {
		t.Fatalf("connection frames = %d, want 2 (connecting + connected)", len(conns))
	}
	if conns[0].State != "connecting" || conns[1].State != "connected" {
		t.Errorf("connection frame states = %q/%q, want connecting/connected", conns[0].State, conns[1].State)
	}
	if v := r.View(id); v.Connection != "connected" {
		t.Errorf("View().Connection = %q, want connected", v.Connection)
	}

	// The {failed} event arrives while the session is still active.
	if _, active := fs.Resolve(fs.id); !active {
		t.Fatal("precondition: session must still be active when {failed} is published")
	}
	detail := "invalid_bot_token: wirenpc: open gateway: websocket: close 4004: Authentication failed"
	bus.Publish(voiceevent.ConnectionStateChanged{At: at(3), State: voiceevent.ConnectionFailed, Detail: detail})

	conns = connectionFrames(t, r.Frames(id, 0))
	if len(conns) == 0 {
		t.Fatal("no connection frames after failed")
	}
	last := conns[len(conns)-1]
	if last.State != "failed" || last.Detail != detail {
		t.Errorf("failed connection frame = %+v, want failed with detail %q", last, detail)
	}
	if v := r.View(id); v.Connection != "failed" {
		t.Errorf("View().Connection = %q, want failed", v.Connection)
	}
}

// TestProjection_ButlerKind checks the butler role maps to the butler kind + tag.
func TestProjection_ButlerKind(t *testing.T) {
	bus, r, _, id := liveRelay(t)
	bus.Publish(voiceevent.AddressRouted{
		At: at(1), TurnID: "t1",
		Target: voiceevent.AddressTarget{AgentID: "butler", AgentRole: "butler", Name: "Butler"},
	})
	bus.Publish(voiceevent.TTSInvoked{At: at(2), Sentence: "At your service.", TurnID: "t1"})

	v := r.View(id)
	if len(v.Lines) != 1 {
		t.Fatalf("got %d lines, want 1", len(v.Lines))
	}
	if l := v.Lines[0]; l.Kind != KindButler || l.Tag != "Butler" || l.Who != "Butler" {
		t.Errorf("butler line = %+v", l)
	}
}

// TestTypingAndStatus asserts the server-side typing/status derivation: live +
// listening while idle-between-turns, "<Name> is speaking…" mid-reply, back to
// listening on turn end, and idle once the session stops.
func TestTypingAndStatus(t *testing.T) {
	bus, r, fs, id := liveRelay(t)

	// First event opens the session → live + listening.
	bus.Publish(voiceevent.STTFinal{At: at(1), Text: "Hi", TurnID: "t1"})
	if v := r.View(id); v.Status != "live" || !v.Typing.Active || v.Typing.Label != listenLabel {
		t.Fatalf("after STT: status=%q typing=%+v", v.Status, v.Typing)
	}

	// Mid-reply → "<Name> is speaking…".
	bus.Publish(voiceevent.AddressRouted{
		At: at(2), TurnID: "t1",
		Target: voiceevent.AddressTarget{AgentRole: "character", Name: "Bart"},
	})
	bus.Publish(voiceevent.TTSInvoked{At: at(3), Sentence: "Aye.", TurnID: "t1"})
	if v := r.View(id); !v.Typing.Active || v.Typing.Label != "Bart is speaking…" {
		t.Fatalf("mid-reply typing=%+v", v.Typing)
	}

	// Turn end → back to listening.
	bus.Publish(voiceevent.TurnEnded{At: at(4), TurnID: "t1", Reason: voiceevent.TurnEndBarge})
	if v := r.View(id); v.Typing.Label != listenLabel {
		t.Fatalf("post-turn typing=%+v", v.Typing)
	}

	// Session stops (the Manager's finalizer Closes the projection) → idle,
	// inactive typing, no lines (#487: end is explicit, not a Snapshot flip).
	if _, err := r.Finalize(context.Background(), fs.id); err != nil {
		t.Fatalf("Finalize: %v", err)
	}
	if v := r.View(id); v.Status != "idle" || v.Typing.Active || len(v.Lines) != 0 {
		t.Fatalf("idle view=%+v", v)
	}
}

// TestTyping_StructuredState pins the wire the web console localizes from
// (#695): beside the English label, a status frame names WHAT the indicator
// means ("listening" / "speaking") and, when an Agent speaks, WHO. The label
// stays as the fallback for a client that predates the fields, and an idle
// frame carries neither — so its bytes are unchanged.
func TestTyping_StructuredState(t *testing.T) {
	bus, r, fs, id := liveRelay(t)

	bus.Publish(voiceevent.STTFinal{At: at(1), Text: "Hi", TurnID: "t1"})
	if v := r.View(id); v.Typing.State != TypingListening || v.Typing.Who != "" || v.Typing.Label != listenLabel {
		t.Fatalf("listening typing=%+v", v.Typing)
	}

	bus.Publish(voiceevent.AddressRouted{
		At: at(2), TurnID: "t1",
		Target: voiceevent.AddressTarget{AgentRole: "character", Name: "Bart"},
	})
	bus.Publish(voiceevent.TTSInvoked{At: at(3), Sentence: "Aye.", TurnID: "t1"})
	if v := r.View(id); v.Typing.State != TypingSpeaking || v.Typing.Who != "Bart" || v.Typing.Label != "Bart is speaking…" {
		t.Fatalf("speaking typing=%+v", v.Typing)
	}

	// The frames carry the same fields under their wire names.
	var listening, speaking bool
	for _, f := range r.Frames(id, 0) {
		if f.Event != "status" {
			continue
		}
		var s struct {
			Typing struct {
				State string `json:"state"`
				Who   string `json:"who"`
				Label string `json:"label"`
			} `json:"typing"`
		}
		if err := json.Unmarshal(f.Data, &s); err != nil {
			t.Fatalf("status frame %s: %v", f.Data, err)
		}
		switch s.Typing.State {
		case "listening":
			listening = s.Typing.Who == "" && s.Typing.Label == listenLabel
		case "speaking":
			speaking = s.Typing.Who == "Bart" && s.Typing.Label == "Bart is speaking…"
		}
	}
	if !listening || !speaking {
		t.Fatalf("status frames: listening=%v speaking=%v, want both with state+who+label", listening, speaking)
	}

	// Idle: no state, no who — the terminal frame's bytes are what they were.
	// The replay half of attach is the frames read above; only Finalize's
	// frame arrives on the channel.
	sub, _ := r.attach(id, 0)
	defer r.detach(sub)
	if _, err := r.Finalize(context.Background(), fs.id); err != nil {
		t.Fatalf("Finalize: %v", err)
	}
	// The ring is torn down by Finalize, so the frame is read where a client
	// reads it: on an attached subscriber, past everything already buffered.
	select {
	case f := <-sub.ch:
		if got, want := string(f.Data), `{"status":"idle","typing":{"active":false,"label":""}}`; f.Event != "status" || got != want {
			t.Fatalf("terminal frame = %s %s, want status %s", f.Event, got, want)
		}
	case <-time.After(time.Second):
		t.Fatal("no terminal frame after Finalize")
	}
}

// TestReplayAfterLastEventID checks the ring buffer replays only frames after a
// cursor, in monotonic seq order — the Last-Event-ID reconnect contract.
func TestReplayAfterLastEventID(t *testing.T) {
	bus, r, _, id := liveRelay(t)
	bus.Publish(voiceevent.STTFinal{At: at(1), Text: "one", TurnID: "t1"})
	bus.Publish(voiceevent.STTFinal{At: at(2), Text: "two", TurnID: "t2"})

	all := r.Frames(id, 0)
	if len(all) < 3 { // status(open) + 2 lines
		t.Fatalf("got %d frames, want >=3: %+v", len(all), all)
	}
	for i := 1; i < len(all); i++ {
		if all[i].Seq <= all[i-1].Seq {
			t.Fatalf("frames not monotonic: %d then %d", all[i-1].Seq, all[i].Seq)
		}
	}

	// Replay after the first frame returns the strict suffix.
	cursor := all[0].Seq
	after := r.Frames(id, cursor)
	if len(after) != len(all)-1 {
		t.Fatalf("replay after %d returned %d frames, want %d", cursor, len(after), len(all)-1)
	}
	for _, f := range after {
		if f.Seq <= cursor {
			t.Errorf("replay leaked frame seq %d <= cursor %d", f.Seq, cursor)
		}
	}

	// Last frame is the "two" line.
	last := all[len(all)-1]
	if last.Event != "line" {
		t.Fatalf("last frame event = %q", last.Event)
	}
	var l Line
	if err := json.Unmarshal(last.Data, &l); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if l.Text != "two" {
		t.Errorf("last line text = %q, want two", l.Text)
	}
}

// TestRelay_TwoSessionsNoCrossTalk is the #487 relay isolation invariant: two
// live sessions publishing interleaved events project into SEPARATE line buffers
// — each View shows only its own session's lines, with no cross-session leakage.
// (Replaces the old single-active rollover test — sessions now coexist rather
// than one replacing another.)
func TestRelay_TwoSessionsNoCrossTalk(t *testing.T) {
	sessA := storage.VoiceSession{ID: uuid.New(), CampaignID: uuid.New()}
	sessB := storage.VoiceSession{ID: uuid.New(), CampaignID: uuid.New()}
	busA, busB := voiceevent.NewBus(), voiceevent.NewBus()
	proc := voiceevent.NewBus()
	t.Cleanup(voiceevent.Forward(busA, proc, sessA.ID.String()))
	t.Cleanup(voiceevent.Forward(busB, proc, sessB.ID.String()))
	r := NewRelay(proc, newMultiSessions(sessA, sessB), nil, nil)

	// Interleave the two sessions' human lines.
	busA.Publish(voiceevent.STTFinal{At: at(1), Text: "a-one", TurnID: "t1"})
	busB.Publish(voiceevent.STTFinal{At: at(2), Text: "b-one", TurnID: "t1"})
	busA.Publish(voiceevent.STTFinal{At: at(3), Text: "a-two", TurnID: "t2"})
	busB.Publish(voiceevent.STTFinal{At: at(4), Text: "b-two", TurnID: "t2"})

	va := r.View(sessA.ID.String())
	if len(va.Lines) != 2 || va.Lines[0].Text != "a-one" || va.Lines[1].Text != "a-two" {
		t.Errorf("session A view = %+v, want only a-one/a-two (no B leakage)", va.Lines)
	}
	vb := r.View(sessB.ID.String())
	if len(vb.Lines) != 2 || vb.Lines[0].Text != "b-one" || vb.Lines[1].Text != "b-two" {
		t.Errorf("session B view = %+v, want only b-one/b-two (no A leakage)", vb.Lines)
	}
}

// TestTyping_CleanNPCReplyClearsWithoutHumanAudio is W1's regression, driven
// through the REAL orchestrator Replier: after a clean NPC
// reply, with NO further human audio, the typing label must return to listening.
// It used to stay "<NPC> is speaking…" until somebody next made a sound, because a
// clean turn published no terminal event.
func TestTyping_CleanNPCReplyClearsWithoutHumanAudio(t *testing.T) {
	bus, r, _, id := liveRelay(t)
	ttsStage := orchestrator.NewTTS(bus, oneChunkSynth{})
	reply := func(_ context.Context, _ voiceevent.AddressRouted, dispatch func(orchestrator.Reply) error) error {
		if err := dispatch(orchestrator.Reply{Sentence: "Aye."}); err != nil {
			return err
		}
		return dispatch(orchestrator.Reply{Sentence: "What'll it be?"})
	}
	// No barge-in floor here (that wiring is package-internal); the floor path's
	// terminal is pinned in the orchestrator's own tests.
	replier := orchestrator.NewStreamReplier(ttsStage, reply, nil)
	ended := make(chan voiceevent.TurnEnded, 4)
	t.Cleanup(voiceevent.On(bus, func(e voiceevent.TurnEnded) { ended <- e }))
	t.Cleanup(replier.Bind(t.Context(), bus))

	bus.Publish(voiceevent.STTFinal{At: at(1), Text: "Bart, a drink?", TurnID: "t1"})
	bus.Publish(voiceevent.AddressRouted{
		At: at(2), TurnID: "t1", Text: "Bart, a drink?",
		Target: voiceevent.AddressTarget{AgentID: "bart", AgentRole: "character", Name: "Bart"},
	})
	select {
	case e := <-ended:
		if e.Reason != voiceevent.TurnEndCompleted {
			t.Fatalf("terminal reason = %q, want completed", e.Reason)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the clean NPC turn never published a terminal event")
	}

	v := r.View(id)
	if !v.Typing.Active || v.Typing.Label != listenLabel {
		t.Fatalf("typing after a clean NPC reply = %+v, want %q with no further human audio", v.Typing, listenLabel)
	}
	// The reply really did show as speaking first, then cleared.
	sawSpeaking := false
	for _, f := range r.Frames(id, 0) {
		if f.Event == "status" && strings.Contains(string(f.Data), "Bart is speaking") {
			sawSpeaking = true
		}
	}
	if !sawSpeaking {
		t.Fatal("the reply never showed \"Bart is speaking…\" — the test proves nothing")
	}
}

// oneChunkSynth synthesizes every sentence as one audio chunk.
type oneChunkSynth struct{}

func (oneChunkSynth) Synthesize(context.Context, tts.SynthesizeRequest) (<-chan tts.AudioChunk, error) {
	ch := make(chan tts.AudioChunk, 1)
	ch <- tts.AudioChunk{}
	close(ch)
	return ch, nil
}

func (oneChunkSynth) AudioMarkupPrompt(tts.Voice) string { return "" }

// TestTyping_ClearsAfterCleanTurn (FIX 1): even before the turn's terminal event
// arrives, a following human utterance returns typing to listening.
func TestTyping_ClearsAfterCleanTurn(t *testing.T) {
	bus, r, _, id := liveRelay(t)
	bus.Publish(voiceevent.STTFinal{At: at(1), Text: "hi", TurnID: "t1"})
	bus.Publish(voiceevent.AddressRouted{
		At: at(2), TurnID: "t1",
		Target: voiceevent.AddressTarget{AgentRole: "character", Name: "Bart"},
	})
	bus.Publish(voiceevent.TTSInvoked{At: at(3), Sentence: "Aye.", TurnID: "t1"})
	// The turn is still in flight (no TurnEnded yet).
	if v := r.View(id); v.Typing.Label != "Bart is speaking…" {
		t.Fatalf("mid-reply typing=%+v", v.Typing)
	}
	// A new human turn must clear the stuck speaking label.
	bus.Publish(voiceevent.STTFinal{At: at(4), Text: "again", TurnID: "t2"})
	if v := r.View(id); !v.Typing.Active || v.Typing.Label != listenLabel {
		t.Fatalf("typing did not return to listening after clean turn: %+v", v.Typing)
	}
}

// TestTyping_ClearsOnSpeechStart (round 3, live-validated): the stale
// "<NPC> is speaking…" label clears the moment a human starts talking
// (VADSpeechStart fires before STTFinal), not only on the next finalized line.
func TestTyping_ClearsOnSpeechStart(t *testing.T) {
	bus, r, _, id := liveRelay(t)
	bus.Publish(voiceevent.AddressRouted{
		At: at(1), TurnID: "t1",
		Target: voiceevent.AddressTarget{AgentRole: "character", Name: "Bart"},
	})
	bus.Publish(voiceevent.TTSInvoked{At: at(2), Sentence: "Aye.", TurnID: "t1"})
	if v := r.View(id); v.Typing.Label != "Bart is speaking…" {
		t.Fatalf("pre-speech typing=%+v", v.Typing)
	}
	// Clean turn (no TurnEnded); the human opens their mouth.
	bus.Publish(voiceevent.VADSpeechStart{At: at(3)})
	if v := r.View(id); !v.Typing.Active || v.Typing.Label != listenLabel {
		t.Fatalf("typing not cleared on speech start: %+v", v.Typing)
	}
}

// TestLateTTSInvoked_DoesNotClobber (FIX 2): a barge can deliver a sentence
// after TurnEnded; it must not recreate the turn with a zero target and overwrite
// the finalized coalesced reply.
func TestLateTTSInvoked_DoesNotClobber(t *testing.T) {
	bus, r, _, id := liveRelay(t)
	bus.Publish(voiceevent.STTFinal{At: at(1), Text: "hello", TurnID: "t1"})
	bus.Publish(voiceevent.AddressRouted{
		At: at(2), TurnID: "t1",
		Target: voiceevent.AddressTarget{AgentRole: "character", Name: "Bart"},
	})
	bus.Publish(voiceevent.TTSInvoked{At: at(3), Sentence: "Well met.", TurnID: "t1"})
	bus.Publish(voiceevent.FirstAudio{At: at(3), TurnID: "t1"})
	bus.Publish(voiceevent.TTSInvoked{At: at(4), Sentence: "Sit.", TurnID: "t1"})
	bus.Publish(voiceevent.TurnEnded{At: at(5), TurnID: "t1", Reason: voiceevent.TurnEndBarge})
	before := r.View(id)

	bus.Publish(voiceevent.TTSInvoked{At: at(6), Sentence: "LATE", TurnID: "t1"})
	after := r.View(id)

	if len(after.Lines) != len(before.Lines) {
		t.Fatalf("late TTS changed line count: before %d after %d", len(before.Lines), len(after.Lines))
	}
	agent := after.Lines[1]
	if agent.Who != "Bart" || agent.Text != "Well met. Sit." {
		t.Fatalf("late TTS clobbered the finalized reply: %+v", agent)
	}
	if after.Typing.Label != listenLabel {
		t.Fatalf("typing changed after a dropped late sentence: %+v", after.Typing)
	}
}

// TestSupersededTurnFinalizedByTerminalEvent (#443): a turn cut by a
// different-target floor supersession now gets a TurnEnded{superseded}; the
// relay must finalize its line on that terminal event — a late sentence from
// the cut turn is dropped instead of clobbering — exactly like a barge, with no
// TTL/rollover reliance.
func TestSupersededTurnFinalizedByTerminalEvent(t *testing.T) {
	bus, r, _, id := liveRelay(t)
	bus.Publish(voiceevent.STTFinal{At: at(1), Text: "Bart, hold the door", TurnID: "t1"})
	bus.Publish(voiceevent.AddressRouted{
		At: at(2), TurnID: "t1",
		Target: voiceevent.AddressTarget{AgentRole: "character", Name: "Bart"},
	})
	bus.Publish(voiceevent.TTSInvoked{At: at(3), Sentence: "I shall.", TurnID: "t1"})
	bus.Publish(voiceevent.TurnEnded{At: at(4), TurnID: "t1", Reason: voiceevent.TurnEndSuperseded})
	before := r.View(id)

	bus.Publish(voiceevent.TTSInvoked{At: at(5), Sentence: "LATE", TurnID: "t1"})
	after := r.View(id)

	if len(after.Lines) != len(before.Lines) {
		t.Fatalf("late TTS after a superseded terminal changed line count: before %d after %d", len(before.Lines), len(after.Lines))
	}
	agent := after.Lines[1]
	if agent.Who != "Bart" || agent.Text != "I shall." {
		t.Fatalf("late TTS clobbered the superseded turn's finalized line: %+v", agent)
	}
}

// TestRingEviction_Lossless (FIX 3): subBuffer <= ringCap guarantees a lagged
// drop is replayable from the ring. Emitting past the cap keeps a contiguous
// suffix (no gap) so a reconnect resumes losslessly within the retained window.
func TestRingEviction_Lossless(t *testing.T) {
	if subBuffer > ringCap {
		t.Fatalf("subBuffer(%d) must be <= ringCap(%d) for lossless lagged replay", subBuffer, ringCap)
	}
	bus, r, _, id := liveRelay(t)
	for i := 0; i < ringCap+100; i++ {
		bus.Publish(voiceevent.STTFinal{At: at(i), Text: fmt.Sprintf("%d", i), TurnID: fmt.Sprintf("t%d", i)})
	}
	all := r.Frames(id, 0)
	if len(all) != ringCap {
		t.Fatalf("ring kept %d frames, want %d", len(all), ringCap)
	}
	for i := 1; i < len(all); i++ {
		if all[i].Seq != all[i-1].Seq+1 {
			t.Fatalf("gap in retained ring at %d: %d then %d", i, all[i-1].Seq, all[i].Seq)
		}
	}
}

// TestPublish_DoesNotBlockOnLaggedSubscriber (FIX 5): the synchronous bus must
// never stall on a slow SSE client — flooding a never-read subscriber past
// subBuffer signals it lagged and Publish returns promptly.
func TestPublish_DoesNotBlockOnLaggedSubscriber(t *testing.T) {
	bus, r, _, id := liveRelay(t)
	bus.Publish(voiceevent.STTFinal{At: at(0), Text: "warm", TurnID: "w"}) // sets activeID
	s, _ := r.attach(id, 0)                                                // never read s.ch

	done := make(chan struct{})
	go func() {
		for i := 0; i < subBuffer+50; i++ {
			bus.Publish(voiceevent.STTFinal{At: at(i), Text: "x", TurnID: fmt.Sprintf("f%d", i)})
		}
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Publish blocked on a lagged (never-read) subscriber")
	}
	select {
	case <-s.lagged:
	case <-time.After(time.Second):
		t.Fatal("a lagged subscriber was never signalled")
	}
}

// TestFinalize_DeliversTerminalIdleFrame is issue #144: when a session ends (the
// Manager calls Finalize at every loop exit — Stop, self-exit, Shutdown), an
// attached SSE subscriber receives a terminal `status: idle` frame on the
// existing channel, and the session's live state is then torn down (#487: a
// reconnect falls back to the persisted snapshot). Without the frame the open
// EventSource just goes quiet and the screen shows "Live" forever.
func TestFinalize_DeliversTerminalIdleFrame(t *testing.T) {
	bus, r, fs, id := liveRelay(t)
	bus.Publish(voiceevent.STTFinal{At: at(1), Text: "hello", TurnID: "t1"})

	s, _ := r.attach(id, 0)
	defer r.detach(s)

	if _, err := r.Finalize(context.Background(), fs.id); err != nil {
		t.Fatalf("Finalize: %v", err)
	}

	select {
	case f := <-s.ch:
		if f.Event != "status" {
			t.Fatalf("terminal frame event = %q, want status", f.Event)
		}
		var st status
		if err := json.Unmarshal(f.Data, &st); err != nil {
			t.Fatalf("unmarshal terminal frame: %v", err)
		}
		if st.Status != "idle" || st.Typing.Active {
			t.Fatalf("terminal frame = %+v, want idle with inactive typing", st)
		}
	case <-time.After(time.Second):
		t.Fatal("no terminal frame delivered to the attached subscriber after Finalize")
	}

	// The session's live state is torn down after Finalize (#487): View reads idle
	// and the ring is gone (a reconnect falls back to the persisted snapshot).
	if v := r.View(id); v.Status != "idle" {
		t.Fatalf("View after Finalize = %q, want idle", v.Status)
	}
	if got := r.Frames(id, 0); got != nil {
		t.Fatalf("session ring still has %d frames after Finalize, want none (state torn down)", len(got))
	}
}

// TestFinalize_OtherSessionDoesNotPolluteBuffer (#144): a Finalize for a session
// the relay never rolled over to (e.g. a session that produced zero bus events)
// must NOT inject an idle frame into the CURRENT session's buffer — its
// subscribers would see their live session spuriously flip idle.
func TestFinalize_OtherSessionDoesNotPolluteBuffer(t *testing.T) {
	bus, r, _, id := liveRelay(t)
	bus.Publish(voiceevent.STTFinal{At: at(1), Text: "hello", TurnID: "t1"})

	s, _ := r.attach(id, 0)
	defer r.detach(s)
	before := len(r.Frames(id, 0))

	if _, err := r.Finalize(context.Background(), uuid.New()); err != nil {
		t.Fatalf("Finalize: %v", err)
	}

	select {
	case f := <-s.ch:
		t.Fatalf("live subscriber received a frame for another session's end: %+v", f)
	case <-time.After(50 * time.Millisecond):
	}
	if got := len(r.Frames(id, 0)); got != before {
		t.Fatalf("buffer grew from %d to %d frames on another session's Finalize", before, got)
	}
}

// TestDropWhenIdle checks events with no active session are dropped.
func TestDropWhenIdle(t *testing.T) {
	bus := voiceevent.NewBus()
	fs := &fakeSessions{id: uuid.New(), active: false}
	r := NewRelay(fwd(t, bus, fs), fs, nil, nil)
	bus.Publish(voiceevent.STTFinal{At: at(1), Text: "ignored", TurnID: "t1"})
	if got := r.Frames(fs.id.String(), 0); got != nil {
		t.Errorf("idle relay buffered %d frames", len(got))
	}
}

// TestView_ZeroLinesMarshalsEmptyArray is #248: a live session that has produced
// no transcript lines yet must serve "lines":[] — never null — because the
// Session screen reads lines.length straight off the snapshot JSON.
func TestView_ZeroLinesMarshalsEmptyArray(t *testing.T) {
	_, r, _, id := liveRelay(t)

	b, err := json.Marshal(r.View(id))
	if err != nil {
		t.Fatalf("marshal View: %v", err)
	}
	if !strings.Contains(string(b), `"lines":[]`) {
		t.Errorf("zero-line live View marshals %s, want \"lines\":[]", b)
	}
}

// TestProjection_StandInKind pins the Stand-in line (ADR-0066): a turn routed to
// a Stand-in projects a line under the bare Character name with its own Kind and
// pill — the marking lives there, never in the name — and drives the typing
// indicator like any other speaking voice.
func TestProjection_StandInKind(t *testing.T) {
	bus, r, _, id := liveRelay(t)
	bus.Publish(voiceevent.AddressRouted{
		At: at(1), TurnID: "t1",
		Target: voiceevent.AddressTarget{AgentID: uuid.New().String(), AgentRole: voiceevent.AgentRoleStandIn, Name: "Kira"},
	})
	bus.Publish(voiceevent.TTSInvoked{At: at(2), Sentence: "I check the door.", TurnID: "t1"})

	v := r.View(id)
	if len(v.Lines) != 1 {
		t.Fatalf("got %d lines, want 1", len(v.Lines))
	}
	if l := v.Lines[0]; l.Kind != KindStandIn || l.Tag != "Stand-in" || l.Who != "Kira" {
		t.Errorf("stand-in line = %+v, want kind standin / tag Stand-in / who Kira", l)
	}
	want := Typing{Active: true, Label: "Kira is speaking…", State: TypingSpeaking, Who: "Kira"}
	if v.Typing != want {
		t.Errorf("typing = %+v, want %+v", v.Typing, want)
	}
}

// TestProjection_StandInFrame pins the stand-in relay (ADR-0066): a
// StandInChanged — stamped by Forward like every session event — projects a
// "standin" frame carrying character_id, name, active and reason, rides the
// ring for a Last-Event-ID reconnect, and changes no transcript line (the
// reload truth is GetSession.standin_character_ids).
func TestProjection_StandInFrame(t *testing.T) {
	bus, r, _, id := liveRelay(t)

	bus.Publish(voiceevent.StandInChanged{
		At: at(1), CharacterID: "char-1", Name: "Kira", Active: true, Reason: voiceevent.StandInReasonGM,
	})
	bus.Publish(voiceevent.StandInChanged{
		At: at(2), CharacterID: "char-1", Name: "Kira", Active: false, Reason: voiceevent.StandInReasonPlayerSpoke,
	})

	type payload struct {
		CharacterID string `json:"character_id"`
		Name        string `json:"name"`
		Active      bool   `json:"active"`
		Reason      string `json:"reason"`
	}
	var got []payload
	for _, f := range r.Frames(id, 0) {
		if f.Event != "standin" {
			continue
		}
		var p payload
		if err := json.Unmarshal(f.Data, &p); err != nil {
			t.Fatalf("standin frame payload: %v", err)
		}
		got = append(got, p)
	}
	want := []payload{
		{CharacterID: "char-1", Name: "Kira", Active: true, Reason: "gm"},
		{CharacterID: "char-1", Name: "Kira", Active: false, Reason: "player_spoke"},
	}
	if len(got) != len(want) {
		t.Fatalf("standin frames = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("standin frame %d = %+v, want %+v", i, got[i], want[i])
		}
	}
	if v := r.View(id); len(v.Lines) != 0 {
		t.Fatalf("standin frame added %d transcript lines, want 0", len(v.Lines))
	}
}
