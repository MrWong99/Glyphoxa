package session_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/standin"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/wirenpc"
	"github.com/MrWong99/Glyphoxa/pkg/voice/agent"
	"github.com/MrWong99/Glyphoxa/pkg/voice/tts"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

// callLog is the ordered record the Stand-in fakes share, so a test can pin the
// order of effects across the notifier, the store and the bus.
type callLog struct {
	mu    sync.Mutex
	calls []string
}

func (l *callLog) add(s string) {
	l.mu.Lock()
	l.calls = append(l.calls, s)
	l.mu.Unlock()
}

func (l *callLog) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.calls)
}

// standInFake is an in-memory session.StandInStore: Characters, the readable
// entry verdict, and the voice_session_standin rows keyed by Character id.
type standInFake struct {
	log *callLog

	mu          sync.Mutex
	chars       map[uuid.UUID]storage.Character
	language    string
	unreadable  map[uuid.UUID]bool
	rows        map[uuid.UUID]struct{}
	refuse      bool // ActivateSessionStandIn reports allowed=false
	activateErr error
	charErr     error  // GetCharacter fails with it
	onActivate  func() // runs before the row write, outside the fake's lock
	deleteErr   error
	idsErr      error
	// onIDs, when set, runs twice around a SessionStandInIDs read, outside the
	// fake's lock: before the rows are read (read=false) and after (read=true).
	onIDs    func(read bool)
	deletes  []uuid.UUID
	cleared  []uuid.UUID
	idsReads int // SessionStandInIDs calls, failed ones included
}

func newStandInFake(log *callLog) *standInFake {
	return &standInFake{
		log:        log,
		chars:      map[uuid.UUID]storage.Character{},
		language:   "en",
		unreadable: map[uuid.UUID]bool{},
		rows:       map[uuid.UUID]struct{}{},
	}
}

func (f *standInFake) GetCharacter(_ context.Context, campaignID, id uuid.UUID) (storage.Character, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.charErr != nil {
		return storage.Character{}, f.charErr
	}
	c, ok := f.chars[id]
	if !ok || c.CampaignID != campaignID {
		return storage.Character{}, storage.ErrNotFound
	}
	return c, nil
}

func (f *standInFake) GetCampaign(_ context.Context, id uuid.UUID) (storage.Campaign, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return storage.Campaign{ID: id, Language: f.language}, nil
}

func (f *standInFake) CharacterEntryReadable(_ context.Context, _, characterID uuid.UUID) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return !f.unreadable[characterID], nil
}

func (f *standInFake) ActivateSessionStandIn(_ context.Context, _, _, characterID uuid.UUID) (bool, error) {
	f.mu.Lock()
	hook := f.onActivate
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.activateErr != nil {
		return false, f.activateErr
	}
	if f.refuse {
		return false, nil
	}
	f.rows[characterID] = struct{}{}
	f.log.add("row")
	return true, nil
}

func (f *standInFake) DeactivateSessionStandIn(_ context.Context, _, characterID uuid.UUID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deletes = append(f.deletes, characterID)
	if f.deleteErr != nil {
		return f.deleteErr
	}
	delete(f.rows, characterID)
	return nil
}

func (f *standInFake) ClearSessionStandIns(_ context.Context, sessionID uuid.UUID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cleared = append(f.cleared, sessionID)
	f.rows = map[uuid.UUID]struct{}{}
	f.log.add("clear")
	return nil
}

func (f *standInFake) SessionStandInIDs(context.Context, uuid.UUID) ([]uuid.UUID, error) {
	f.mu.Lock()
	hook := f.onIDs
	f.mu.Unlock()
	if hook != nil {
		hook(false)
		defer hook(true)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.idsReads++
	if f.idsErr != nil {
		return nil, f.idsErr
	}
	ids := make([]uuid.UUID, 0, len(f.rows))
	for id := range f.rows {
		ids = append(ids, id)
	}
	return ids, nil
}

func (f *standInFake) with(fn func(*standInFake)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

func (f *standInFake) reads() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.idsReads
}

func (f *standInFake) hasRow(id uuid.UUID) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.rows[id]
	return ok
}

func (f *standInFake) deleteCount(id uuid.UUID) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, d := range f.deletes {
		if d == id {
			n++
		}
	}
	return n
}

// fakeNotifier records the channel notices and can be made to fail.
type fakeNotifier struct {
	log *callLog

	mu      sync.Mutex
	err     error
	tenant  uuid.UUID
	channel string
	texts   []string
	// gate, when set, runs before a notice is recorded, outside the fake's lock:
	// a test parks one post there to hold its Stand-in op inside the Discord call.
	gate func(text string)
}

func (n *fakeNotifier) NotifyChannel(_ context.Context, tenantID uuid.UUID, channelID, text string) error {
	n.mu.Lock()
	gate := n.gate
	n.mu.Unlock()
	if gate != nil {
		gate(text)
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.err != nil {
		return n.err
	}
	n.tenant, n.channel = tenantID, channelID
	n.texts = append(n.texts, text)
	n.log.add("notice")
	return nil
}

func (n *fakeNotifier) posted() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Clone(n.texts)
}

// loggingScheduler is both the appearance indexer and the journal scheduler of
// the loop-exit order test.
type loggingScheduler struct {
	log *callLog
	mu  sync.Mutex
	ids []uuid.UUID
}

func (s *loggingScheduler) IndexSession(context.Context, uuid.UUID) error {
	s.log.add("appearance")
	return nil
}

func (s *loggingScheduler) JournalSession(_ context.Context, id uuid.UUID) error {
	s.mu.Lock()
	s.ids = append(s.ids, id)
	s.mu.Unlock()
	s.log.add("journal")
	return nil
}

// standInHarness is a live session with every Stand-in seam faked.
type standInHarness struct {
	t        *testing.T
	store    *fakeStore
	si       *standInFake
	notes    *fakeNotifier
	sched    *loggingScheduler
	log      *callLog
	mgr      *session.Manager
	bus      *voiceevent.Bus
	tenant   uuid.UUID
	campaign uuid.UUID
	session  storage.VoiceSession

	mu     sync.Mutex
	events []voiceevent.StandInChanged
	// viewAtEvent is what ActiveStandIns reported while each event was delivered:
	// the roster re-reads the view on the event, so the set must already be written.
	viewAtEvent [][]string
}

// newStandInHarness starts a session over the fakes. tweak edits the Deps before
// the Manager is built (drop a seam, add one).
func newStandInHarness(t *testing.T, tweak func(*session.Deps)) *standInHarness {
	t.Helper()
	return newStandInHarnessRunning(t, reRunnableRunner, tweak)
}

// newStandInHarnessRunning is [newStandInHarness] over a chosen loop runner.
func newStandInHarnessRunning(t *testing.T, run session.LoopRunner, tweak func(*session.Deps)) *standInHarness {
	t.Helper()
	log := &callLog{}
	h := &standInHarness{
		t:     t,
		store: newFakeStore(),
		si:    newStandInFake(log),
		notes: &fakeNotifier{log: log},
		sched: &loggingScheduler{log: log},
		log:   log,
		bus:   voiceevent.NewBus(),
	}
	deps := session.Deps{StandIns: h.si, StandInNotice: h.notes, Appearances: h.sched, Journals: h.sched}
	if tweak != nil {
		tweak(&deps)
	}
	h.mgr = session.NewManager(h.store, run,
		wirenpc.Config{Token: "test-token", Bus: h.bus}, nil, slog.New(slog.DiscardHandler), true, deps)
	h.mgr.SetStandInReconcileIntervalForTest(5 * time.Millisecond)
	h.tenant, h.campaign = uuid.New(), uuid.New()
	h.bus.Subscribe(func(e voiceevent.Event) {
		sc, ok := e.(voiceevent.StandInChanged)
		if !ok {
			return
		}
		view := h.activeIDs()
		h.mu.Lock()
		h.events = append(h.events, sc)
		h.viewAtEvent = append(h.viewAtEvent, view)
		h.mu.Unlock()
		log.add("event")
	})
	vs, err := h.mgr.Start(context.Background(), h.tenant, h.campaign, "")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	h.session = vs
	t.Cleanup(h.mgr.Shutdown)
	return h
}

// character seeds a Character that passes every activation check: the player's
// own consent, a voice, a readable entry and a name nobody else answers to.
func (h *standInHarness) character(name string, edit func(*storage.Character)) storage.Character {
	h.t.Helper()
	voice, err := storage.VoiceToJSON(tts.Voice{ProviderID: "elevenlabs", VoiceID: "voice-" + name})
	if err != nil {
		h.t.Fatalf("VoiceToJSON: %v", err)
	}
	c := storage.Character{
		ID:               uuid.New(),
		CampaignID:       h.campaign,
		Name:             name,
		DiscordUserID:    "player-" + name,
		StandInConsent:   true,
		StandInConsentBy: storage.StandInConsentByPlayer,
		StandInVoice:     voice,
	}
	if edit != nil {
		edit(&c)
	}
	h.si.with(func(f *standInFake) { f.chars[c.ID] = c })
	return c
}

func (h *standInHarness) set(id uuid.UUID, active bool) ([]string, error) {
	return h.mgr.SetStandIn(context.Background(), h.tenant, id.String(), active)
}

func (h *standInHarness) mustActivate(c storage.Character) {
	h.t.Helper()
	if _, err := h.set(c.ID, true); err != nil {
		h.t.Fatalf("activate %s: %v", c.Name, err)
	}
}

func (h *standInHarness) activeIDs() []string {
	var ids []string
	for _, s := range h.mgr.ActiveStandIns(h.campaign) {
		ids = append(ids, s.CharacterID)
	}
	return ids
}

func (h *standInHarness) seen() []voiceevent.StandInChanged {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.events)
}

// TestSetStandIn_RefusesInOrder pins the activation rail and its order: an
// unknown Character first, then consent, voice, the readable entry and the name.
// Nothing is announced for a refused activation.
func TestSetStandIn_RefusesInOrder(t *testing.T) {
	h := newStandInHarness(t, nil)
	h.store.agents = []storage.Agent{{ID: uuid.New(), Role: storage.AgentRoleCharacter, Name: "Bart", Aliases: []string{"Kira"}}}

	if _, err := h.mgr.SetStandIn(context.Background(), h.tenant, "not-a-uuid", true); !errors.Is(err, session.ErrCharacterNotInCampaign) {
		t.Fatalf("unparsable id = %v, want ErrCharacterNotInCampaign", err)
	}
	if _, err := h.set(uuid.New(), true); !errors.Is(err, session.ErrCharacterNotInCampaign) {
		t.Fatalf("unknown id = %v, want ErrCharacterNotInCampaign", err)
	}

	// Kira fails every check at once; each fix uncovers the next refusal.
	kira := h.character("Kira", func(c *storage.Character) {
		c.StandInConsent = false
		c.StandInVoice = nil
	})
	h.si.with(func(f *standInFake) { f.unreadable[kira.ID] = true })
	edit := func(fn func(*storage.Character)) {
		h.si.with(func(f *standInFake) {
			c := f.chars[kira.ID]
			fn(&c)
			f.chars[kira.ID] = c
		})
	}

	if _, err := h.set(kira.ID, true); !errors.Is(err, session.ErrStandInNoConsent) {
		t.Fatalf("no consent = %v, want ErrStandInNoConsent", err)
	}
	edit(func(c *storage.Character) { c.StandInConsent = true })
	if _, err := h.set(kira.ID, true); !errors.Is(err, session.ErrStandInVoiceless) {
		t.Fatalf("no voice = %v, want ErrStandInVoiceless", err)
	}
	voice, _ := storage.VoiceToJSON(tts.Voice{VoiceID: "v"})
	edit(func(c *storage.Character) { c.StandInVoice = voice })
	if _, err := h.set(kira.ID, true); !errors.Is(err, session.ErrStandInNoEntry) {
		t.Fatalf("no readable entry = %v, want ErrStandInNoEntry", err)
	}
	h.si.with(func(f *standInFake) { delete(f.unreadable, kira.ID) })
	if _, err := h.set(kira.ID, true); !errors.Is(err, session.ErrStandInNameCollision) {
		t.Fatalf("name equal to an Agent alias = %v, want ErrStandInNameCollision", err)
	}

	if got := h.notes.posted(); len(got) != 0 {
		t.Fatalf("refused activations posted %v, want no notice", got)
	}
	if got := h.activeIDs(); len(got) != 0 {
		t.Fatalf("active stand-ins after refusals = %v, want none", got)
	}
}

// TestSetStandIn_ConsentGivenByGMForAnAccountHolderIsRefused pins that the rail
// reads consent through Character.StandInAllowed, not the bare flag.
func TestSetStandIn_ConsentGivenByGMForAnAccountHolderIsRefused(t *testing.T) {
	h := newStandInHarness(t, nil)
	kira := h.character("Kira", func(c *storage.Character) {
		c.StandInConsentBy = storage.StandInConsentByGM
		c.PlayerHasAccount = true
	})
	if _, err := h.set(kira.ID, true); !errors.Is(err, session.ErrStandInNoConsent) {
		t.Fatalf("GM-given consent for an account holder = %v, want ErrStandInNoConsent", err)
	}
}

// TestSetStandIn_FailsClosedWithoutNotice pins that a Stand-in never goes live
// without its channel notice: no notifier, no store, a failing notifier, or a
// caller deadline that leaves no room to post all refuse and leave nothing behind.
func TestSetStandIn_FailsClosedWithoutNotice(t *testing.T) {
	t.Run("nil notifier", func(t *testing.T) {
		h := newStandInHarness(t, func(d *session.Deps) { d.StandInNotice = nil })
		kira := h.character("Kira", nil)
		if _, err := h.set(kira.ID, true); !errors.Is(err, session.ErrStandInNoticeFailed) {
			t.Fatalf("err = %v, want ErrStandInNoticeFailed", err)
		}
		if h.si.hasRow(kira.ID) {
			t.Fatal("a row was written without a notifier")
		}
	})
	t.Run("nil store", func(t *testing.T) {
		h := newStandInHarness(t, func(d *session.Deps) { d.StandIns = nil })
		if _, err := h.set(uuid.New(), true); !errors.Is(err, session.ErrStandInNoticeFailed) {
			t.Fatalf("err = %v, want ErrStandInNoticeFailed", err)
		}
		if got := h.notes.posted(); len(got) != 0 {
			t.Fatalf("posted %v without a store", got)
		}
	})
	t.Run("notifier error", func(t *testing.T) {
		h := newStandInHarness(t, nil)
		kira := h.character("Kira", nil)
		h.notes.err = errors.New("discord 500")
		if _, err := h.set(kira.ID, true); !errors.Is(err, session.ErrStandInNoticeFailed) {
			t.Fatalf("err = %v, want ErrStandInNoticeFailed", err)
		}
		if got := h.activeIDs(); len(got) != 0 {
			t.Fatalf("active = %v, want none", got)
		}
		if h.si.hasRow(kira.ID) {
			t.Fatal("a row was written although the notice failed")
		}
		if got := h.seen(); len(got) != 0 {
			t.Fatalf("events = %v, want none", got)
		}
	})
	t.Run("no time left to post", func(t *testing.T) {
		h := newStandInHarness(t, nil)
		kira := h.character("Kira", nil)
		// The writes that follow the notice keep their own budget; a caller with
		// less than that left cannot be shown a notice it would then have to honour.
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if _, err := h.mgr.SetStandIn(ctx, h.tenant, kira.ID.String(), true); !errors.Is(err, session.ErrStandInNoticeFailed) {
			t.Fatalf("err = %v, want ErrStandInNoticeFailed", err)
		}
		if got := h.notes.posted(); len(got) != 0 {
			t.Fatalf("posted %v, want nothing", got)
		}
	})
}

// TestSetStandIn_ActivatesNoticeRowSetEvent pins the success order — the notice
// is out before the row, the set is written before the event — and that a second
// activation is a quiet no-op.
func TestSetStandIn_ActivatesNoticeRowSetEvent(t *testing.T) {
	h := newStandInHarness(t, nil)
	h.store.agents = []storage.Agent{{ID: uuid.New(), Role: storage.AgentRoleCharacter, Name: "Bart", Aliases: []string{"Barkeep"}}}
	kira := h.character("Kira", func(c *storage.Character) { c.Aliases = []string{"Barkeep", "Ki-Ki"} })
	before := time.Now()

	ids, err := h.set(kira.ID, true)
	if err != nil {
		t.Fatalf("activate: %v", err)
	}
	if want := []string{kira.ID.String()}; !slices.Equal(ids, want) {
		t.Fatalf("ids = %v, want %v", ids, want)
	}
	if got, want := h.log.snapshot(), []string{"notice", "row", "event"}; !slices.Equal(got, want) {
		t.Fatalf("effect order = %v, want %v", got, want)
	}
	if got, want := h.notes.posted(), []string{standin.NoticeOn("Kira")}; !slices.Equal(got, want) {
		t.Fatalf("notices = %q, want %q", got, want)
	}
	if h.notes.tenant != h.tenant || h.notes.channel != "444555666" {
		t.Fatalf("notice went to tenant %s channel %q, want the session's", h.notes.tenant, h.notes.channel)
	}

	events := h.seen()
	if len(events) != 1 {
		t.Fatalf("events = %+v, want one", events)
	}
	e := events[0]
	if e.CharacterID != kira.ID.String() || e.Name != "Kira" || !e.Active || e.Reason != voiceevent.StandInReasonGM || e.SessionID != h.session.ID.String() {
		t.Fatalf("event = %+v, want Kira active by the GM in this session", e)
	}
	if want := []string{kira.ID.String()}; !slices.Equal(h.viewAtEvent[0], want) {
		t.Fatalf("view while the event was delivered = %v, want %v", h.viewAtEvent[0], want)
	}

	active := h.mgr.ActiveStandIns(h.campaign)
	if len(active) != 1 {
		t.Fatalf("ActiveStandIns = %+v, want one", active)
	}
	s := active[0]
	if s.Name != "Kira" || s.DiscordUserID != "player-Kira" || s.Voice.VoiceID != "voice-Kira" {
		t.Fatalf("stand-in = %+v, want Kira's name, player and voice", s)
	}
	if want := []string{"Ki-Ki"}; !slices.Equal(s.Aliases, want) {
		t.Fatalf("aliases = %v, want %v (the one an Agent answers to is dropped)", s.Aliases, want)
	}
	if s.ActivatedAt.Before(before) {
		t.Fatalf("ActivatedAt = %v, want at or after %v", s.ActivatedAt, before)
	}
	if got := h.mgr.ActiveStandIns(uuid.New()); len(got) != 0 {
		t.Fatalf("ActiveStandIns of another campaign = %+v, want none", got)
	}
	if got, ok := h.mgr.StandInCampaign(kira.ID); !ok || got != h.campaign {
		t.Fatalf("StandInCampaign = %s, %v, want the session's campaign", got, ok)
	}
	if _, ok := h.mgr.StandInCampaign(uuid.New()); ok {
		t.Fatal("StandInCampaign resolved a Character with no stand-in")
	}

	ids, err = h.set(kira.ID, true)
	if err != nil {
		t.Fatalf("second activate: %v", err)
	}
	if want := []string{kira.ID.String()}; !slices.Equal(ids, want) {
		t.Fatalf("second activate ids = %v, want %v", ids, want)
	}
	if got := h.notes.posted(); len(got) != 1 {
		t.Fatalf("notices after a second activate = %q, want still one", got)
	}
	if got := h.seen(); len(got) != 1 {
		t.Fatalf("events after a second activate = %d, want still one", len(got))
	}
}

// TestSetStandIn_SecondStandInCannotTakeAnActiveName pins that the names of the
// stand-ins already live are taken too.
func TestSetStandIn_SecondStandInCannotTakeAnActiveName(t *testing.T) {
	h := newStandInHarness(t, nil)
	h.mustActivate(h.character("Kira", func(c *storage.Character) { c.Aliases = []string{"Red"} }))
	red := h.character("Red", nil)
	if _, err := h.set(red.ID, true); !errors.Is(err, session.ErrStandInNameCollision) {
		t.Fatalf("name equal to an active stand-in's alias = %v, want ErrStandInNameCollision", err)
	}
}

// TestSetStandIn_ConsentLostAfterNoticeRetracts pins the notice-then-refusal
// path: the store is the last word on consent, and the notice that already went
// out is taken back.
func TestSetStandIn_ConsentLostAfterNoticeRetracts(t *testing.T) {
	h := newStandInHarness(t, nil)
	kira := h.character("Kira", nil)
	h.si.with(func(f *standInFake) { f.refuse = true })

	if _, err := h.set(kira.ID, true); !errors.Is(err, session.ErrStandInNoConsent) {
		t.Fatalf("err = %v, want ErrStandInNoConsent", err)
	}
	if got, want := h.notes.posted(), []string{standin.NoticeOn("Kira"), standin.NoticeRetract("Kira")}; !slices.Equal(got, want) {
		t.Fatalf("notices = %q, want %q", got, want)
	}
	if got := h.activeIDs(); len(got) != 0 {
		t.Fatalf("active = %v, want none", got)
	}
	if got := h.seen(); len(got) != 0 {
		t.Fatalf("events = %+v, want none", got)
	}

	// A store fault after the notice retracts as well and is reported as itself.
	boom := errors.New("pg down")
	h.si.with(func(f *standInFake) { f.refuse, f.activateErr = false, boom })
	if _, err := h.set(kira.ID, true); !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the store error", err)
	}
	if got := h.notes.posted(); len(got) != 4 || got[3] != standin.NoticeRetract("Kira") {
		t.Fatalf("notices = %q, want a second retraction", got)
	}
}

// TestSetStandIn_DeactivateSurvivesAFailedDelete pins that stepping back never
// waits on the database: the set and the event go first, and the row is retried.
func TestSetStandIn_DeactivateSurvivesAFailedDelete(t *testing.T) {
	h := newStandInHarness(t, nil)
	// The reconcile watch would heal the row on its own; park it so the retry
	// under test is the GM's.
	h.si.with(func(f *standInFake) { f.idsErr = errors.New("parked") })
	kira := h.character("Kira", nil)
	h.mustActivate(kira)
	h.si.with(func(f *standInFake) { f.deleteErr = errors.New("pg down") })

	ids, err := h.set(kira.ID, false)
	if err != nil {
		t.Fatalf("deactivate with a failing delete = %v, want success", err)
	}
	if len(ids) != 0 {
		t.Fatalf("ids = %v, want none", ids)
	}
	if got := h.activeIDs(); len(got) != 0 {
		t.Fatalf("active = %v, want none", got)
	}
	events := h.seen()
	if len(events) != 2 || events[1].Active || events[1].Reason != voiceevent.StandInReasonGM || events[1].CharacterID != kira.ID.String() {
		t.Fatalf("events = %+v, want a GM deactivation second", events)
	}
	if len(h.viewAtEvent[1]) != 0 {
		t.Fatalf("view while the deactivation was delivered = %v, want empty", h.viewAtEvent[1])
	}
	if got := h.notes.posted(); len(got) != 2 || got[1] != standin.NoticeOff("Kira", voiceevent.StandInReasonGM) {
		t.Fatalf("notices = %q, want the step-back notice second", got)
	}
	if !h.si.hasRow(kira.ID) {
		t.Fatal("test setup: the failing delete should have left the row")
	}

	h.si.with(func(f *standInFake) { f.deleteErr = nil })
	if _, err := h.set(kira.ID, false); err != nil {
		t.Fatalf("second deactivate: %v", err)
	}
	if h.si.hasRow(kira.ID) {
		t.Fatal("the second deactivate did not re-issue the delete")
	}
	if got := h.seen(); len(got) != 2 {
		t.Fatalf("events after the second deactivate = %d, want still two", len(got))
	}
	if got := h.notes.posted(); len(got) != 2 {
		t.Fatalf("notices after the second deactivate = %q, want still two", got)
	}
}

// TestStandIn_StepsBackWhenThePlayerSpeaks pins the auto-deactivation: the
// Character's own player saying something real ends the Stand-in; anyone else,
// speech from before the activation, and a wordless final do not.
func TestStandIn_StepsBackWhenThePlayerSpeaks(t *testing.T) {
	h := newStandInHarness(t, nil)
	kira := h.character("Kira", nil)
	finn := h.character("Finn", nil)
	activated := time.Now()
	h.mustActivate(kira)
	h.mustActivate(finn)
	final := func(e voiceevent.STTFinal) {
		t.Helper()
		if !h.mgr.PublishToCampaign(h.campaign, e) {
			t.Fatal("no live session to publish into")
		}
	}

	// The decision is made on the publisher's goroutine, so it is read directly:
	// nothing here waits on a clock for something NOT to happen.
	now := time.Now()
	for name, e := range map[string]voiceevent.STTFinal{
		"another player":          {At: now, SpeechEndAt: now, SpeakerID: "player-Bart", Text: "Kira, are you there?"},
		"speech from before":      {At: now, SpeechEndAt: activated.Add(-time.Second), SpeakerID: "player-Kira", Text: "be right back"},
		"a final from before":     {At: activated.Add(-time.Second), SpeakerID: "player-Kira", Text: "really, right back"},
		"a wordless final":        {At: now, SpeechEndAt: now, SpeakerID: "player-Kira", Text: "… —"},
		"the unattributed lane":   {At: now, SpeechEndAt: now, Text: "an unattributed lane"},
		"nobody's player at all":  {At: now, SpeechEndAt: now, SpeakerID: "player-Nobody", Text: "Finn?"},
		"empty text from a known": {At: now, SpeechEndAt: now, SpeakerID: "player-Finn", Text: ""},
	} {
		if got := h.mgr.StandInsHeardForTest(h.tenant, e); len(got) != 0 {
			t.Errorf("%s would step back %v, want nobody", name, got)
		}
		final(e)
	}
	if got := h.mgr.StandInsHeardForTest(h.tenant, voiceevent.STTFinal{At: now, SpeechEndAt: now, SpeakerID: "player-Kira", Text: "I'm back"}); !slices.Equal(got, []string{kira.ID.String()}) {
		t.Fatalf("Kira's player speaking would step back %v, want Kira", got)
	}

	now = time.Now()
	final(voiceevent.STTFinal{At: now, SpeechEndAt: now, SpeakerID: "player-Kira", Text: "I'm back"})
	waitFor(t, 2*time.Second, func() bool { return slices.Equal(h.activeIDs(), []string{finn.ID.String()}) })
	waitFor(t, 2*time.Second, func() bool { return len(h.notes.posted()) == 3 })

	events := h.seen()
	if last := events[len(events)-1]; last.Active || last.Reason != voiceevent.StandInReasonPlayerSpoke || last.CharacterID != kira.ID.String() {
		t.Fatalf("last event = %+v, want Kira's player_spoke deactivation", last)
	}
	if got := h.notes.posted()[2]; got != standin.NoticeOff("Kira", voiceevent.StandInReasonPlayerSpoke) {
		t.Fatalf("notice = %q, want the player-is-here wording", got)
	}
	waitFor(t, 2*time.Second, func() bool { return !h.si.hasRow(kira.ID) })
}

// TestStandIn_ReconcilesToTheStore pins that the rows are authoritative for
// removal: a withdrawn row ends the Stand-in within a tick, a read fault changes
// nothing, and a row nobody holds is deleted.
func TestStandIn_ReconcilesToTheStore(t *testing.T) {
	h := newStandInHarness(t, nil)
	kira := h.character("Kira", nil)
	h.mustActivate(kira)

	// A read fault hides a withdrawal: nothing may change.
	h.si.with(func(f *standInFake) {
		f.idsErr = errors.New("pg down")
		delete(f.rows, kira.ID)
	})
	// Three failed reads later the watch has demonstrably looked and left it alone.
	failedFrom := h.si.reads()
	waitFor(t, 2*time.Second, func() bool { return h.si.reads() >= failedFrom+3 })
	if got := h.activeIDs(); len(got) != 1 {
		t.Fatalf("active during a failing reconcile read = %v, want Kira still live", got)
	}

	h.si.with(func(f *standInFake) { f.idsErr = nil })
	waitFor(t, 2*time.Second, func() bool { return len(h.activeIDs()) == 0 })
	waitFor(t, 2*time.Second, func() bool { return len(h.notes.posted()) == 2 })
	events := h.seen()
	if last := events[len(events)-1]; last.Active || last.Reason != voiceevent.StandInReasonWithdrawn || last.CharacterID != kira.ID.String() {
		t.Fatalf("last event = %+v, want a withdrawn deactivation", last)
	}
	if got := h.notes.posted()[1]; got != standin.NoticeOff("Kira", voiceevent.StandInReasonWithdrawn) {
		t.Fatalf("notice = %q, want the switched-off wording", got)
	}
	if n := h.si.deleteCount(kira.ID); n != 0 {
		t.Fatalf("deletes for a row that was already gone = %d, want 0", n)
	}

	// A row no stand-in holds is a leftover of a failed delete.
	finn := h.character("Finn", nil)
	h.mustActivate(finn)
	stray := uuid.New()
	h.si.with(func(f *standInFake) { f.rows[stray] = struct{}{} })
	waitFor(t, 2*time.Second, func() bool { return !h.si.hasRow(stray) })
	if got := h.activeIDs(); len(got) != 1 || got[0] != finn.ID.String() {
		t.Fatalf("active after the stray row was removed = %v, want Finn untouched", got)
	}
}

// TestStandIn_ReconcileHealsAFailedDeleteWithNoStandInLeft pins that a row left
// by a failed delete does not outlive the fault just because the set is empty.
func TestStandIn_ReconcileHealsAFailedDeleteWithNoStandInLeft(t *testing.T) {
	h := newStandInHarness(t, nil)
	kira := h.character("Kira", nil)
	h.mustActivate(kira)
	h.si.with(func(f *standInFake) { f.deleteErr = errors.New("pg down") })
	if _, err := h.set(kira.ID, false); err != nil {
		t.Fatalf("deactivate: %v", err)
	}
	h.si.with(func(f *standInFake) { f.deleteErr = nil })
	waitFor(t, 2*time.Second, func() bool { return !h.si.hasRow(kira.ID) })
}

// TestStandIn_SayAndDirectFollowTheStandIn pins the GM controls: /say and
// /direct reach an active Stand-in, refuse it once it stepped back, and a
// directive never outlives the Stand-in it was whispered to.
func TestStandIn_SayAndDirectFollowTheStandIn(t *testing.T) {
	h := newStandInHarness(t, nil)
	kira := h.character("Kira", nil)
	id := kira.ID.String()
	ctx := context.Background()

	if err := h.mgr.SayAs(ctx, h.tenant, id, "hello"); !errors.Is(err, session.ErrAgentNotInCampaign) {
		t.Fatalf("SayAs before activation = %v, want ErrAgentNotInCampaign", err)
	}
	if err := h.mgr.DirectAs(ctx, h.tenant, id, "lie", 0); !errors.Is(err, session.ErrAgentNotInCampaign) {
		t.Fatalf("DirectAs before activation = %v, want ErrAgentNotInCampaign", err)
	}

	h.mustActivate(kira)
	var mu sync.Mutex
	var spoken []voiceevent.SpeakRequested
	h.bus.Subscribe(func(e voiceevent.Event) {
		if sr, ok := e.(voiceevent.SpeakRequested); ok {
			mu.Lock()
			spoken = append(spoken, sr)
			mu.Unlock()
		}
	})
	if err := h.mgr.SayAs(ctx, h.tenant, id, "I check the door."); err != nil {
		t.Fatalf("SayAs on an active stand-in: %v", err)
	}
	mu.Lock()
	if len(spoken) != 1 {
		t.Fatalf("SpeakRequested = %+v, want one", spoken)
	}
	got := spoken[0]
	mu.Unlock()
	want := voiceevent.AddressTarget{AgentID: id, AgentRole: voiceevent.AgentRoleStandIn, Name: "Kira"}
	if got.Target != want || got.Text != "I check the door." {
		t.Fatalf("SpeakRequested = %+v, want target %+v", got, want)
	}

	if err := h.mgr.DirectAs(ctx, h.tenant, id, "Kira distrusts the priest", 0); err != nil {
		t.Fatalf("DirectAs on an active stand-in: %v", err)
	}
	if got := h.mgr.Directive(ctx, id, false); got != "Kira distrusts the priest" {
		t.Fatalf("Directive = %q, want the note", got)
	}

	if _, err := h.set(kira.ID, false); err != nil {
		t.Fatalf("deactivate: %v", err)
	}
	if err := h.mgr.SayAs(ctx, h.tenant, id, "hello"); !errors.Is(err, session.ErrAgentNotInCampaign) {
		t.Fatalf("SayAs after deactivation = %v, want ErrAgentNotInCampaign", err)
	}
	if err := h.mgr.DirectAs(ctx, h.tenant, id, "lie", 0); !errors.Is(err, session.ErrAgentNotInCampaign) {
		t.Fatalf("DirectAs after deactivation = %v, want ErrAgentNotInCampaign", err)
	}

	h.mustActivate(kira)
	if got := h.mgr.Directive(ctx, id, false); got != "" {
		t.Fatalf("Directive after reactivation = %q, want none (the note died with the stand-in)", got)
	}
}

// TestStandIn_IsNeverAMuteTarget pins that mute-all and mute-one never see a
// Stand-in: it is not an Agent.
func TestStandIn_IsNeverAMuteTarget(t *testing.T) {
	h := newStandInHarness(t, nil)
	bart := storage.Agent{ID: uuid.New(), Role: storage.AgentRoleCharacter, Name: "Bart"}
	h.store.agents = []storage.Agent{bart}
	kira := h.character("Kira", nil)
	h.mustActivate(kira)

	ids, err := h.mgr.SetAllMute(context.Background(), h.tenant, true)
	if err != nil {
		t.Fatalf("SetAllMute: %v", err)
	}
	if want := []string{bart.ID.String()}; !slices.Equal(ids, want) {
		t.Fatalf("muted ids = %v, want only the Agent %v", ids, want)
	}
	if h.mgr.Muted(kira.ID.String()) {
		t.Fatal("the stand-in reads as muted after mute-all")
	}
	if _, err := h.mgr.SetAgentMute(context.Background(), h.tenant, kira.ID.String(), true); !errors.Is(err, session.ErrAgentNotInCampaign) {
		t.Fatalf("muting a stand-in = %v, want ErrAgentNotInCampaign", err)
	}
}

// TestStandIn_SessionEndClearsRowsAndSchedulesTheJournal pins the loop exit: the
// read model is emptied and the Session Journal is enqueued after the appearance
// index (both read the drained transcript).
func TestStandIn_SessionEndClearsRowsAndSchedulesTheJournal(t *testing.T) {
	h := newStandInHarness(t, nil)
	kira := h.character("Kira", nil)
	h.mustActivate(kira)

	if _, err := h.mgr.Stop(context.Background(), h.tenant); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if h.si.hasRow(kira.ID) {
		t.Fatal("the stand-in row outlived the session")
	}
	h.si.with(func(f *standInFake) {
		if len(f.cleared) != 1 || f.cleared[0] != h.session.ID {
			t.Errorf("cleared = %v, want this session once", f.cleared)
		}
	})
	if len(h.sched.ids) != 1 || h.sched.ids[0] != h.session.ID {
		t.Fatalf("journal scheduled for %v, want this session once", h.sched.ids)
	}
	calls := h.log.snapshot()
	ap, jo := slices.Index(calls, "appearance"), slices.Index(calls, "journal")
	if ap < 0 || jo < 0 || jo < ap {
		t.Fatalf("loop-exit order = %v, want the journal after the appearance index", calls)
	}
	if got := h.mgr.ActiveStandIns(h.campaign); len(got) != 0 {
		t.Fatalf("ActiveStandIns after the session ended = %+v, want none", got)
	}
	if got := h.notes.posted(); len(got) != 1 {
		t.Fatalf("notices = %q, want no step-back notice for a session that simply ended", got)
	}
}

// TestSetStandIn_SessionEndingUnderTheActivationLeavesNoRow pins the last
// revalidation: a session that ends between the notice and the set write gets no
// Stand-in, no event, and no row that outlives it.
func TestSetStandIn_SessionEndingUnderTheActivationLeavesNoRow(t *testing.T) {
	h := newStandInHarness(t, nil)
	kira := h.character("Kira", nil)
	h.si.with(func(f *standInFake) {
		f.onActivate = func() {
			if _, err := h.mgr.Stop(context.Background(), h.tenant); err != nil {
				t.Errorf("Stop: %v", err)
			}
		}
	})

	if _, err := h.set(kira.ID, true); !errors.Is(err, session.ErrNoActiveSession) {
		t.Fatalf("err = %v, want ErrNoActiveSession", err)
	}
	if h.si.hasRow(kira.ID) {
		t.Fatal("the row written after the session ended was not deleted")
	}
	if got := h.si.deleteCount(kira.ID); got != 1 {
		t.Fatalf("row deletes = %d, want 1", got)
	}
	// The notice was already in the channel: it is taken back (ADR-0066).
	if got, want := h.notes.posted(), []string{standin.NoticeOn("Kira"), standin.NoticeRetract("Kira")}; !slices.Equal(got, want) {
		t.Fatalf("notices = %q, want %q", got, want)
	}
	if got := h.seen(); len(got) != 0 {
		t.Fatalf("events = %+v, want none", got)
	}
	if got := h.mgr.ActiveStandIns(h.campaign); len(got) != 0 {
		t.Fatalf("active = %+v, want none", got)
	}
}

// TestSetStandIn_StoreFaultInTheChecksAnnouncesNothing pins that a store error
// before the notice is reported as itself — not as a missing Character — and
// that nothing is posted or written.
func TestSetStandIn_StoreFaultInTheChecksAnnouncesNothing(t *testing.T) {
	h := newStandInHarness(t, nil)
	kira := h.character("Kira", nil)
	boom := errors.New("pg down")
	h.si.with(func(f *standInFake) { f.charErr = boom })

	_, err := h.set(kira.ID, true)
	if !errors.Is(err, boom) || errors.Is(err, session.ErrCharacterNotInCampaign) {
		t.Fatalf("err = %v, want the store error", err)
	}
	if got := h.notes.posted(); len(got) != 0 {
		t.Fatalf("notices = %q, want none", got)
	}
	if h.si.hasRow(kira.ID) || len(h.activeIDs()) != 0 {
		t.Fatal("a failed check left a stand-in behind")
	}
}

// TestSetStandIn_NoSession pins the idle refusal on both verbs.
func TestSetStandIn_NoSession(t *testing.T) {
	mgr, _ := muteManager(t, newFakeStore())
	for _, active := range []bool{true, false} {
		if _, err := mgr.SetStandIn(context.Background(), uuid.New(), uuid.NewString(), active); !errors.Is(err, session.ErrNoActiveSession) {
			t.Fatalf("SetStandIn(active=%v) while idle = %v, want ErrNoActiveSession", active, err)
		}
	}
}

// fakeSpeakerMemory is a marker agent.MemoryRecaller for the wiring test.
type fakeSpeakerMemory struct{ speaker string }

func (fakeSpeakerMemory) Recall(context.Context, string, string) agent.Memory { return agent.Memory{} }

// TestDepsStandIn_ThreadOntoTheLoopConfig pins what the voice wiring reads: the
// Manager as the Stand-in view, and the two Stand-in recallers.
func TestDepsStandIn_ThreadOntoTheLoopConfig(t *testing.T) {
	runner := newBlockingRunner()
	facts := fakeFactsRecaller{}
	mgr := newManagerDeps(t, newFakeStore(), runner.run, true, session.Deps{
		StandInFacts:  facts,
		StandInMemory: func(id string) agent.MemoryRecaller { return fakeSpeakerMemory{speaker: id} },
	})
	if _, err := mgr.Start(context.Background(), uuid.New(), uuid.New(), ""); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(mgr.Shutdown)
	<-runner.started

	cfg := runner.cfg()
	if cfg.StandIns != wirenpc.StandInView(mgr) {
		t.Errorf("cfg.StandIns = %v, want the Manager", cfg.StandIns)
	}
	if cfg.StandInFacts != facts {
		t.Errorf("cfg.StandInFacts = %v, want the Deps recaller", cfg.StandInFacts)
	}
	if cfg.StandInMemory == nil {
		t.Fatal("cfg.StandInMemory is nil")
	}
	if got := cfg.StandInMemory("42"); got != (fakeSpeakerMemory{speaker: "42"}) {
		t.Errorf("cfg.StandInMemory(42) = %v, want the Deps func's recaller", got)
	}
}

// TestStandInControlFailureRoundtrip pins that the six Stand-in refusals cross
// the claim plane and come back as the same sentinel.
func TestStandInControlFailureRoundtrip(t *testing.T) {
	for _, sentinel := range []error{
		session.ErrCharacterNotInCampaign,
		session.ErrStandInNoConsent,
		session.ErrStandInVoiceless,
		session.ErrStandInNoEntry,
		session.ErrStandInNameCollision,
		session.ErrStandInNoticeFailed,
	} {
		encoded := session.EncodeControlFailure(fmt.Errorf("wrap: %w", sentinel))
		got, ok := session.DecodeControlFailure(encoded)
		if !ok || !errors.Is(got, sentinel) {
			t.Errorf("roundtrip(%v) = (%v, %v) via %q, want the sentinel back", sentinel, got, ok, encoded)
		}
	}
}

// TestClaimLoop_DispatchesStandInControl pins the worker side of the relay: a
// 'standin' control row runs Manager.SetStandIn and finishes with the active
// set; a refusal finishes failed with a decodable code.
func TestClaimLoop_DispatchesStandInControl(t *testing.T) {
	h := newStandInHarness(t, nil)
	// The harness session was started directly; hand the Tenant back so the claim
	// loop can start its own through the intent.
	if _, err := h.mgr.Stop(context.Background(), h.tenant); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	istore := newFakeIntentStore()
	loop := session.NewClaimLoop(istore, h.mgr, "worker-test", slog.New(slog.DiscardHandler),
		session.ClaimLoopConfig{Poll: time.Millisecond, Heartbeat: time.Millisecond, Expiry: 30 * time.Second})
	intent := istore.add(h.tenant, h.campaign)
	loop.TickForTest(context.Background())
	waitFor(t, time.Second, func() bool { return istore.get(intent.ID).Status == storage.VoiceIntentLive })

	kira := h.character("Kira", nil)
	mute := h.character("Mute", func(c *storage.Character) { c.StandInConsent = false })

	on := istore.addControl(storage.VoiceSessionControl{
		IntentID: intent.ID, TenantID: h.tenant,
		Kind: storage.VoiceControlStandIn, AgentID: kira.ID.String(), Muted: true,
	})
	refused := istore.addControl(storage.VoiceSessionControl{
		IntentID: intent.ID, TenantID: h.tenant,
		Kind: storage.VoiceControlStandIn, AgentID: mute.ID.String(), Muted: true,
	})
	waitFor(t, 2*time.Second, func() bool {
		return istore.getControl(on.ID).Status == storage.VoiceControlDone &&
			istore.getControl(refused.ID).Status == storage.VoiceControlFailed
	})
	if got, want := istore.getControl(on.ID).ResultIDs, []string{kira.ID.String()}; !slices.Equal(got, want) {
		t.Fatalf("result ids = %v, want %v", got, want)
	}
	if got := h.activeIDs(); len(got) != 1 {
		t.Fatalf("active after the control = %v, want Kira", got)
	}
	sentinel, ok := session.DecodeControlFailure(istore.getControl(refused.ID).LastError)
	if !ok || !errors.Is(sentinel, session.ErrStandInNoConsent) {
		t.Fatalf("refused control last_error = %q, want a code for ErrStandInNoConsent", istore.getControl(refused.ID).LastError)
	}

	off := istore.addControl(storage.VoiceSessionControl{
		IntentID: intent.ID, TenantID: h.tenant,
		Kind: storage.VoiceControlStandIn, AgentID: kira.ID.String(), Muted: false,
	})
	waitFor(t, 2*time.Second, func() bool { return istore.getControl(off.ID).Status == storage.VoiceControlDone })
	if got := istore.getControl(off.ID).ResultIDs; len(got) != 0 {
		t.Fatalf("result ids after switching off = %v, want none", got)
	}
	if got := h.activeIDs(); len(got) != 0 {
		t.Fatalf("active after switching off = %v, want none", got)
	}
	istore.requestStop(intent.ID)
	loop.DrainForTest()
}

// TestIntentControlSetStandIn_RelaysToWorker pins the requester side: a 'standin'
// row carrying the Character id and the wanted state, and the worker's active set
// or typed refusal handed back.
func TestIntentControlSetStandIn_RelaysToWorker(t *testing.T) {
	ic, store, tenantID := newControlIntentControl(t, time.Second)
	var written storage.VoiceSessionControl
	store.onControlCreate = func(c *storage.VoiceSessionControl) {
		written = *c
		now := time.Now()
		c.Status = storage.VoiceControlDone
		c.ResultIDs = []string{"char-1"}
		c.EndedAt = &now
	}
	ids, err := ic.SetStandIn(context.Background(), tenantID, "char-1", true)
	if err != nil {
		t.Fatalf("SetStandIn: %v", err)
	}
	if want := []string{"char-1"}; !slices.Equal(ids, want) {
		t.Fatalf("ids = %v, want %v", ids, want)
	}
	if written.Kind != storage.VoiceControlStandIn || written.AgentID != "char-1" || !written.Muted || written.TenantID != tenantID {
		t.Fatalf("written control = %+v, want a standin row switching char-1 on", written)
	}

	store.onControlCreate = func(c *storage.VoiceSessionControl) {
		now := time.Now()
		c.Status = storage.VoiceControlFailed
		c.LastError = session.EncodeControlFailure(session.ErrStandInNoticeFailed)
		c.EndedAt = &now
	}
	if _, err := ic.SetStandIn(context.Background(), tenantID, "char-1", true); !errors.Is(err, session.ErrStandInNoticeFailed) {
		t.Fatalf("err = %v, want ErrStandInNoticeFailed decoded", err)
	}
}
