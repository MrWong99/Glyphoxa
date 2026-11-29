package wirenpc_test

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/standin"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/transcript"
	"github.com/MrWong99/Glyphoxa/internal/wirenpc"
	"github.com/MrWong99/Glyphoxa/pkg/voice/llm"
	"github.com/MrWong99/Glyphoxa/pkg/voice/tts"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

// The test in this file is the one place where the three halves of a Stand-in
// (ADR-0066) run against each other instead of against a fake of each other:
// the REAL session Manager (the rails, the set, the watch), the REAL voice loop
// from wirenpc.Run down (roster, Matcher, Cast, Replier, the Conversation's
// reactors), and the REAL transcript Relay (the marked line). Only the edges are
// faked: Discord, the model, the synthesizer and the database.

// sessionStore is an in-memory session.Store for one session.
type sessionStore struct {
	mu       sync.Mutex
	sessions map[uuid.UUID]storage.VoiceSession
	agents   []storage.Agent
}

func (s *sessionStore) GetDeploymentConfig(context.Context, uuid.UUID) (storage.DeploymentConfig, error) {
	return storage.DeploymentConfig{GuildID: "111222333", VoiceChannelID: "444555666"}, nil
}

func (s *sessionStore) CreateVoiceSession(_ context.Context, campaignID uuid.UUID) (storage.VoiceSession, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	vs := storage.VoiceSession{ID: uuid.New(), CampaignID: campaignID, Status: storage.VoiceSessionRunning, StartedAt: time.Now()}
	s.sessions[vs.ID] = vs
	return vs, nil
}

func (s *sessionStore) CloseVoiceSession(_ context.Context, id uuid.UUID, status storage.VoiceSessionStatus, lineCount int, _ *string) (storage.VoiceSession, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	vs := s.sessions[id]
	vs.Status, vs.LineCount = status, lineCount
	s.sessions[id] = vs
	return vs, nil
}

func (s *sessionStore) ReconcileOrphanedVoiceSessions(context.Context) (int64, error) { return 0, nil }

func (s *sessionStore) ListAgents(context.Context, uuid.UUID) ([]storage.Agent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.agents), nil
}

func (s *sessionStore) GetTenantSpendCaps(context.Context, uuid.UUID) (storage.SpendCaps, error) {
	return storage.SpendCaps{}, storage.ErrNotFound
}

// standInRows is an in-memory session.StandInStore.
type standInRows struct {
	mu    sync.Mutex
	chars map[uuid.UUID]storage.Character
	rows  map[uuid.UUID]struct{}
}

func (f *standInRows) GetCharacter(_ context.Context, campaignID, id uuid.UUID) (storage.Character, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.chars[id]
	if !ok || c.CampaignID != campaignID {
		return storage.Character{}, storage.ErrNotFound
	}
	return c, nil
}

func (f *standInRows) GetCampaign(_ context.Context, id uuid.UUID) (storage.Campaign, error) {
	return storage.Campaign{ID: id, Language: "en"}, nil
}

func (f *standInRows) CharacterEntryReadable(context.Context, uuid.UUID, uuid.UUID) (bool, error) {
	return true, nil
}

func (f *standInRows) ActivateSessionStandIn(_ context.Context, _, _, characterID uuid.UUID) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rows[characterID] = struct{}{}
	return true, nil
}

func (f *standInRows) DeactivateSessionStandIn(_ context.Context, _, characterID uuid.UUID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.rows, characterID)
	return nil
}

func (f *standInRows) ClearSessionStandIns(context.Context, uuid.UUID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rows = map[uuid.UUID]struct{}{}
	return nil
}

func (f *standInRows) SessionStandInIDs(context.Context, uuid.UUID) ([]uuid.UUID, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ids := make([]uuid.UUID, 0, len(f.rows))
	for id := range f.rows {
		ids = append(ids, id)
	}
	return ids, nil
}

// channelNotices records what was posted into the session's channel.
type channelNotices struct {
	mu    sync.Mutex
	texts []string
}

func (n *channelNotices) NotifyChannel(_ context.Context, _ uuid.UUID, _, text string) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.texts = append(n.texts, text)
	return nil
}

func (n *channelNotices) posted() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Clone(n.texts)
}

// oneLineLLM answers every request with one fixed line and records the requests.
type oneLineLLM struct {
	line string
	mu   sync.Mutex
	reqs []llm.Request
}

func (p *oneLineLLM) Complete(_ context.Context, req llm.Request) (<-chan llm.StreamEvent, error) {
	p.mu.Lock()
	p.reqs = append(p.reqs, req)
	p.mu.Unlock()
	ch := make(chan llm.StreamEvent, 2)
	ch <- llm.StreamEvent{Type: llm.EventText, Text: p.line}
	ch <- llm.StreamEvent{Type: llm.EventDone, StopReason: "end_turn"}
	close(ch)
	return ch, nil
}

func (p *oneLineLLM) systemPrompts() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var b strings.Builder
	for _, r := range p.reqs {
		for _, m := range r.Messages {
			if m.Role == llm.RoleSystem {
				b.WriteString(m.Text)
			}
		}
	}
	return b.String()
}

// voiceLog is a synthesizer that records which voice spoke which sentence.
type voiceLog struct {
	mu    sync.Mutex
	spoke map[string][]string
}

func (v *voiceLog) Synthesize(_ context.Context, req tts.SynthesizeRequest) (<-chan tts.AudioChunk, error) {
	v.mu.Lock()
	if v.spoke == nil {
		v.spoke = map[string][]string{}
	}
	v.spoke[req.Voice.VoiceID] = append(v.spoke[req.Voice.VoiceID], req.Sentence)
	v.mu.Unlock()
	ch := make(chan tts.AudioChunk)
	close(ch)
	return ch, nil
}

func (v *voiceLog) AudioMarkupPrompt(tts.Voice) string { return "" }

func (v *voiceLog) by(voiceID string) []string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return slices.Clone(v.spoke[voiceID])
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("never happened: %s", what)
}

// TestStandIn_EndToEnd follows one Stand-in through its whole life: the GM
// switches it on, another player says its name, it answers in its own voice and
// the answer lands in the transcript marked as a Stand-in's; a Discord reconnect
// rebuilds the roster and it is still there; its player speaks and it is gone.
func TestStandIn_EndToEnd(t *testing.T) {
	const (
		kiraPlayer  = "900000000000000001"
		otherPlayer = "900000000000000002"
		reply       = "I would wait for the others."
	)
	model := &oneLineLLM{line: reply}
	voices := &voiceLog{}
	cycles := wirenpc.ServeCyclesWithoutDiscord(t, model, voices)

	log := slog.New(slog.DiscardHandler)
	processBus := voiceevent.NewBus()
	registry := session.NewRegistry()
	relay := transcript.NewRelay(processBus, registry, nil, log)
	t.Cleanup(relay.CloseStreams)

	tenant, campaign := uuid.New(), uuid.New()
	kiraVoice, err := storage.VoiceToJSON(tts.Voice{ProviderID: "elevenlabs", VoiceID: "voice-kira"})
	if err != nil {
		t.Fatalf("VoiceToJSON: %v", err)
	}
	kira := storage.Character{
		ID: uuid.New(), CampaignID: campaign, Name: "Kira", Aliases: []string{"Kiki"},
		DiscordUserID:  kiraPlayer,
		StandInConsent: true, StandInConsentBy: storage.StandInConsentByPlayer,
		StandInVoice: kiraVoice,
	}
	rows := &standInRows{chars: map[uuid.UUID]storage.Character{kira.ID: kira}, rows: map[uuid.UUID]struct{}{}}
	notices := &channelNotices{}
	store := &sessionStore{sessions: map[uuid.UUID]storage.VoiceSession{}}

	run := func(ctx context.Context, cfg wirenpc.Config) error {
		return wirenpc.RunWithNPCsForTest(ctx, cfg, "Bart")
	}
	mgr := session.NewManager(store, run, wirenpc.Config{Token: "test-token", Bus: processBus}, nil, log, true,
		session.Deps{Registry: registry, StandIns: rows, StandInNotice: notices})
	t.Cleanup(mgr.Shutdown)

	vs, err := mgr.Start(context.Background(), tenant, campaign, "")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	sessionID := vs.ID.String()
	kiraID := kira.ID.String()
	cycle := cycles.Next(t)

	// Before the GM switches it on, the name reaches nobody.
	if id, _ := cycle.Routes(otherPlayer, "Kira, what do you think?"); id != "" {
		t.Fatalf("before activation the name routed to %q, want nobody", id)
	}

	// 1. Activation: rails, notice, row, set, event — and the event reaches the
	// live roster.
	ids, err := mgr.SetStandIn(context.Background(), tenant, kiraID, true)
	if err != nil {
		t.Fatalf("SetStandIn(on): %v", err)
	}
	if !slices.Equal(ids, []string{kiraID}) {
		t.Fatalf("active ids = %v, want Kira", ids)
	}
	if got := notices.posted(); !slices.Equal(got, []string{standin.NoticeOn("Kira")}) {
		t.Fatalf("notices = %q, want the activation notice", got)
	}
	if id, role := cycle.Routes(otherPlayer, "Kira, what do you think?"); id != kiraID || role != voiceevent.AgentRoleStandIn {
		t.Fatalf("after activation the name routed to (%q, %q), want the Stand-in", id, role)
	}
	if id, _ := cycle.Routes(kiraPlayer, "Kira, what do you think?"); id == kiraID {
		t.Fatal("the Character's own player can address their Stand-in")
	}
	if id, _ := cycle.Routes("", "Kira, what do you think?"); id == kiraID {
		t.Fatal("speech attributed to nobody reached the Stand-in")
	}

	// 2. An addressed utterance: the Stand-in answers, in its own voice, and the
	// line in the transcript is marked as a Stand-in's.
	cycle.Hear(otherPlayer, "turn-1", "Kira, what do you think?")
	standInLine := func() (transcript.Line, bool) {
		for _, l := range relay.View(sessionID).Lines {
			if l.Kind == transcript.KindStandIn {
				return l, true
			}
		}
		return transcript.Line{}, false
	}
	eventually(t, "a transcript line of kind standin", func() bool {
		l, ok := standInLine()
		return ok && strings.Contains(l.Text, reply)
	})
	line, _ := standInLine()
	if line.Who != "Kira" || line.Tag != "Stand-in" || line.SpeakerID != "" {
		t.Errorf("stand-in line = %+v, want who Kira, tag Stand-in, no human speaker", line)
	}
	eventually(t, "the reply spoken in the Stand-in's voice", func() bool {
		return slices.ContainsFunc(voices.by("voice-kira"), func(s string) bool { return strings.Contains(s, reply) })
	})
	if got := voices.by("npc-Bart"); len(got) != 0 {
		t.Errorf("the NPC spoke %q for an utterance addressed to the Stand-in", got)
	}
	if prompts := model.systemPrompts(); !strings.Contains(prompts, "You are standing in for Kira") {
		t.Errorf("the model was not asked as the Stand-in; system prompts:\n%s", prompts)
	}

	// 3. A Discord reconnect rebuilds the roster from the Agents alone. The
	// Stand-in is put back from the Manager's set, and no second notice is posted.
	cycle.Drop()
	cycle = cycles.Next(t)
	if id, role := cycle.Routes(otherPlayer, "Kira, are you still there?"); id != kiraID || role != voiceevent.AgentRoleStandIn {
		t.Fatalf("after a reconnect the name routed to (%q, %q), want the Stand-in", id, role)
	}
	if got := notices.posted(); len(got) != 1 {
		t.Fatalf("notices after a reconnect = %q, want still only the activation notice", got)
	}

	// 4. The player is back: their first words step the Stand-in out of the
	// roster, the read model and the channel.
	cycle.Hear(kiraPlayer, "turn-2", "Sorry, I'm back.")
	eventually(t, "the Stand-in leaving the live roster", func() bool {
		id, _ := cycle.Routes(otherPlayer, "Kira, what do you think?")
		return id == ""
	})
	if got := mgr.ActiveStandIns(campaign); len(got) != 0 {
		t.Fatalf("ActiveStandIns after the player spoke = %+v, want none", got)
	}
	eventually(t, "the step-back notice", func() bool {
		return slices.Contains(notices.posted(), standin.NoticeOff("Kira", voiceevent.StandInReasonPlayerSpoke))
	})
	eventually(t, "the read-model row being deleted", func() bool {
		ids, _ := rows.SessionStandInIDs(context.Background(), vs.ID)
		return len(ids) == 0
	})
	// A second address goes unanswered: no further Stand-in line.
	before := len(voices.by("voice-kira"))
	cycle.Hear(otherPlayer, "turn-3", "Kira, what do you think?")
	if id, _ := cycle.Routes(otherPlayer, "Kira, what do you think?"); id != "" {
		t.Fatalf("after stepping back the name routed to %q, want nobody", id)
	}
	if got := len(voices.by("voice-kira")); got != before {
		t.Errorf("the Stand-in spoke %d more sentence(s) after it stepped back", got-before)
	}
}
