package session_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/standin"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/wirenpc"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

// editCharacter rewrites a seeded Character in place, as a web edit would.
func (h *standInHarness) editCharacter(id uuid.UUID, fn func(*storage.Character)) {
	h.si.with(func(f *standInFake) {
		c := f.chars[id]
		fn(&c)
		f.chars[id] = c
	})
}

func (h *standInHarness) lastEvent() voiceevent.StandInChanged {
	h.t.Helper()
	events := h.seen()
	if len(events) == 0 {
		h.t.Fatal("no StandInChanged was published")
	}
	return events[len(events)-1]
}

// TestStandIn_GMGivenConsentLapsesWhenThePlayerGetsAnAccount pins the ADR-0066
// sentence "the moment that person gets an account, GM-given consent stops
// counting" for a Stand-in that is ALREADY live: no account-creation path
// touches the Stand-in rows, so the hosting worker re-reads the consent rule on
// its reconcile tick, steps the Stand-in back as withdrawn, and removes its row.
func TestStandIn_GMGivenConsentLapsesWhenThePlayerGetsAnAccount(t *testing.T) {
	h := newStandInHarness(t, nil)
	kira := h.character("Kira", func(c *storage.Character) { c.StandInConsentBy = storage.StandInConsentByGM })
	finn := h.character("Finn", nil) // the player's own consent: an account changes nothing
	h.mustActivate(kira)
	h.mustActivate(finn)

	// The GM adds the player as a guest, or the player signs in: a users row now
	// exists for Kira's Discord id. Nothing else changes; the row stays.
	h.editCharacter(kira.ID, func(c *storage.Character) { c.PlayerHasAccount = true })
	h.editCharacter(finn.ID, func(c *storage.Character) { c.PlayerHasAccount = true })

	waitFor(t, 2*time.Second, func() bool { return slices.Equal(h.activeIDs(), []string{finn.ID.String()}) })
	if last := h.lastEvent(); last.Active || last.Reason != voiceevent.StandInReasonWithdrawn || last.CharacterID != kira.ID.String() {
		t.Fatalf("last event = %+v, want Kira withdrawn", last)
	}
	waitFor(t, 2*time.Second, func() bool { return !h.si.hasRow(kira.ID) })
	waitFor(t, 2*time.Second, func() bool {
		return slices.Contains(h.notes.posted(), standin.NoticeOff("Kira", voiceevent.StandInReasonWithdrawn))
	})
	if !h.si.hasRow(finn.ID) {
		t.Fatal("a Stand-in on the player's own consent lost its row when the player got an account")
	}
}

// TestStandIn_ReconcileKeepsAStandInWhoseCharacterCannotBeRead: a store fault on
// the consent re-read changes nothing — the same posture as a failed row read.
func TestStandIn_ReconcileKeepsAStandInWhoseCharacterCannotBeRead(t *testing.T) {
	h := newStandInHarness(t, nil)
	kira := h.character("Kira", nil)
	h.mustActivate(kira)

	h.si.with(func(f *standInFake) { f.charErr = errors.New("pg down") })
	from := h.si.reads()
	waitFor(t, 2*time.Second, func() bool { return h.si.reads() >= from+3 })
	if got := h.activeIDs(); len(got) != 1 {
		t.Fatalf("active while the Character cannot be read = %v, want Kira still live", got)
	}
	if !h.si.hasRow(kira.ID) {
		t.Fatal("the row was deleted on a store fault")
	}
}

// TestSetStandIn_ReactivatingALapsedStandInWithdrawsIt: the quiet "already on"
// answer must not vouch for a Stand-in whose consent no longer holds.
func TestSetStandIn_ReactivatingALapsedStandInWithdrawsIt(t *testing.T) {
	h := newStandInHarness(t, nil)
	kira := h.character("Kira", func(c *storage.Character) { c.StandInConsentBy = storage.StandInConsentByGM })
	h.mustActivate(kira)
	// Park the reconcile watch so the path under test is the GM's second click.
	h.si.with(func(f *standInFake) { f.idsErr = errors.New("parked") })
	h.editCharacter(kira.ID, func(c *storage.Character) { c.PlayerHasAccount = true })

	if _, err := h.set(kira.ID, true); !errors.Is(err, session.ErrStandInNoConsent) {
		t.Fatalf("re-activating a lapsed stand-in = %v, want ErrStandInNoConsent", err)
	}
	if got := h.activeIDs(); len(got) != 0 {
		t.Fatalf("active = %v, want the lapsed stand-in gone", got)
	}
	if h.si.hasRow(kira.ID) {
		t.Fatal("the lapsed stand-in kept its row")
	}
	if last := h.lastEvent(); last.Active || last.Reason != voiceevent.StandInReasonWithdrawn {
		t.Fatalf("last event = %+v, want a withdrawn deactivation", last)
	}
}

// parkNotice makes the notifier park on the first notice equal to text. It
// returns a channel closed once that post is in flight and the func releasing it.
func (h *standInHarness) parkNotice(text string) (parked <-chan struct{}, release func()) {
	in, out := make(chan struct{}), make(chan struct{})
	var once, releaseOnce sync.Once
	h.notes.mu.Lock()
	h.notes.gate = func(got string) {
		if got != text {
			return
		}
		first := false
		once.Do(func() { first = true; close(in) })
		if first {
			<-out
		}
	}
	h.notes.mu.Unlock()
	release = func() { releaseOnce.Do(func() { close(out) }) }
	h.t.Cleanup(release)
	return in, release
}

// TestStandIn_StepBackDoesNotWaitBehindAnotherOpsIO pins the roster drop and the
// floor cut against the OTHER Stand-in ops of the session: while one op is inside
// a slow Discord post, a second Stand-in's player speaking, its withdrawal, and
// the GM switching a third one off must each publish their deactivation at once.
// The event is the only trigger of the roster reconcile and the floor cut.
func TestStandIn_StepBackDoesNotWaitBehindAnotherOpsIO(t *testing.T) {
	h := newStandInHarness(t, nil)
	kira, finn, mira, vex := h.character("Kira", nil), h.character("Finn", nil), h.character("Mira", nil), h.character("Vex", nil)
	for _, c := range []storage.Character{kira, finn, mira, vex} {
		h.mustActivate(c)
	}

	// The GM switches Finn off; that op now sits in its step-back notice.
	parked, release := h.parkNotice(standin.NoticeOff("Finn", voiceevent.StandInReasonGM))
	finnOff := make(chan error, 1)
	go func() { _, err := h.set(finn.ID, false); finnOff <- err }()
	<-parked

	deactivated := func(id uuid.UUID, reason string) func() bool {
		return func() bool {
			for _, e := range h.seen() {
				if !e.Active && e.CharacterID == id.String() && e.Reason == reason {
					return true
				}
			}
			return false
		}
	}

	// Kira's player speaks.
	now := time.Now()
	if !h.mgr.PublishToCampaign(h.campaign, voiceevent.STTFinal{At: now, SpeechEndAt: now, SpeakerID: "player-Kira", Text: "I'm back"}) {
		t.Fatal("no live session to publish into")
	}
	waitFor(t, 2*time.Second, deactivated(kira.ID, voiceevent.StandInReasonPlayerSpoke))

	// The GM switches Mira off from the other surface.
	miraOff := make(chan error, 1)
	go func() { _, err := h.set(mira.ID, false); miraOff <- err }()
	waitFor(t, 2*time.Second, deactivated(mira.ID, voiceevent.StandInReasonGM))

	if got := h.activeIDs(); !slices.Equal(got, sortedIDs(vex.ID)) {
		t.Fatalf("active while Finn's notice is still in flight = %v, want only Vex", got)
	}
	select {
	case err := <-finnOff:
		t.Fatalf("Finn's op returned (%v) before its notice was released: the test parked nothing", err)
	default:
	}

	release()
	for _, ch := range []chan error{finnOff, miraOff} {
		select {
		case err := <-ch:
			if err != nil {
				t.Fatalf("switching off: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("a switch-off never returned")
		}
	}
	// The slow halves still ran, in full: every row is gone and every notice posted.
	for _, c := range []storage.Character{kira, finn, mira} {
		waitFor(t, 2*time.Second, func() bool { return !h.si.hasRow(c.ID) })
	}
	waitFor(t, 2*time.Second, func() bool {
		got := h.notes.posted()
		return slices.Contains(got, standin.NoticeOff("Kira", voiceevent.StandInReasonPlayerSpoke)) &&
			slices.Contains(got, standin.NoticeOff("Mira", voiceevent.StandInReasonGM)) &&
			slices.Contains(got, standin.NoticeOff("Finn", voiceevent.StandInReasonGM))
	})
	if !h.si.hasRow(vex.ID) {
		t.Fatal("the untouched stand-in lost its row")
	}
}

func sortedIDs(ids ...uuid.UUID) []string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		out = append(out, id.String())
	}
	slices.Sort(out)
	return out
}

// TestSetStandIn_OffQueuedBehindItsOwnActivationStillWins: a switch-off that
// arrives while the same Character's activation is still in flight finds nothing
// to drop yet. It must not be lost — and it must not delete the row from under a
// Stand-in that then stays live.
func TestSetStandIn_OffQueuedBehindItsOwnActivationStillWins(t *testing.T) {
	h := newStandInHarness(t, nil)
	kira := h.character("Kira", nil)
	parked, release := h.parkNotice(standin.NoticeOn("Kira"))

	on := make(chan error, 1)
	go func() { _, err := h.set(kira.ID, true); on <- err }()
	<-parked
	off := make(chan error, 1)
	go func() { _, err := h.set(kira.ID, false); off <- err }()
	// Give the switch-off time to find the set empty and queue behind the activation.
	time.Sleep(20 * time.Millisecond)
	release()
	for _, ch := range []chan error{on, off} {
		select {
		case err := <-ch:
			if err != nil {
				t.Fatalf("op: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("an op never returned")
		}
	}
	// Whichever way the two interleaved, the set and the rows must agree.
	live := len(h.activeIDs()) == 1
	if live != h.si.hasRow(kira.ID) {
		t.Fatalf("stand-in live = %v but row present = %v", live, h.si.hasRow(kira.ID))
	}
	if live {
		t.Fatal("the switch-off issued after the activation was lost")
	}
}

// rosterRunner is a loop runner that reports the routing names of the roster it
// "loaded", as wirenpc.Run does before its first cycle, then serves until stopped.
func rosterRunner(names ...string) session.LoopRunner {
	return func(ctx context.Context, cfg wirenpc.Config) error {
		if cfg.OnRosterLoaded != nil {
			cfg.OnRosterLoaded(names)
		}
		<-ctx.Done()
		return ctx.Err()
	}
}

// TestSetStandIn_NameRailChecksTheLiveRosterNames pins the rail against what the
// Matcher actually holds. The roster is a session-start snapshot, so after the
// GM follows the refusal's advice and renames the colliding NPC in the web app,
// the database says "Kyra" while the live Matcher still routes "Kira" to the
// NPC — a Stand-in activated then would be announced and never answer.
func TestSetStandIn_NameRailChecksTheLiveRosterNames(t *testing.T) {
	h := newStandInHarnessRunning(t, rosterRunner("Kira", "the Fox", "Bart"), nil)
	// The database AFTER the mid-session rename: no Agent is called Kira any more.
	h.store.agents = []storage.Agent{
		{ID: uuid.New(), Role: storage.AgentRoleCharacter, Name: "Kyra"},
		{ID: uuid.New(), Role: storage.AgentRoleCharacter, Name: "Bart"},
	}
	kira := h.character("Kira", nil)
	waitFor(t, 2*time.Second, func() bool { return len(h.mgr.LiveRosterNamesForTest(h.tenant)) == 3 })

	if _, err := h.set(kira.ID, true); !errors.Is(err, session.ErrStandInNameCollision) {
		t.Fatalf("activating a name the live Matcher routes to an NPC = %v, want ErrStandInNameCollision", err)
	}
	if got := h.notes.posted(); len(got) != 0 {
		t.Fatalf("a refused activation posted %q", got)
	}
	if h.si.hasRow(kira.ID) || len(h.activeIDs()) != 0 {
		t.Fatal("a refused activation left a stand-in behind")
	}

	// An alias the live roster holds is dropped, not refused.
	fox := h.character("Vex", func(c *storage.Character) { c.Aliases = []string{"The Fox", "Vexy"} })
	h.mustActivate(fox)
	if got := h.mgr.ActiveStandIns(h.campaign); len(got) != 1 || !slices.Equal(got[0].Aliases, []string{"Vexy"}) {
		t.Fatalf("stand-in = %+v, want the alias a live NPC answers to dropped", got)
	}

	// The database names still count: /say and /direct resolve through them.
	kyra := h.character("Kyra", nil)
	if _, err := h.set(kyra.ID, true); !errors.Is(err, session.ErrStandInNameCollision) {
		t.Fatalf("activating a name an Agent row holds = %v, want ErrStandInNameCollision", err)
	}
}

// TestSetStandIn_OffOnAnAgentIDLeavesItsDirectiveAlone: the directive set is
// shared with the Character NPCs, and switching off takes any parsable id.
func TestSetStandIn_OffOnAnAgentIDLeavesItsDirectiveAlone(t *testing.T) {
	h := newStandInHarness(t, nil)
	bart := seedAgents(h.store, 1)[0]
	ctx := context.Background()
	if err := h.mgr.DirectAs(ctx, h.tenant, bart.ID.String(), "Bart lies about the key.", 0); err != nil {
		t.Fatalf("DirectAs: %v", err)
	}
	if _, err := h.set(bart.ID, false); err != nil {
		t.Fatalf("SetStandIn(off) on an Agent id: %v", err)
	}
	if got := h.mgr.Directive(ctx, bart.ID.String(), false); got != "Bart lies about the key." {
		t.Fatalf("the NPC's directive after a stand-in switch-off on its id = %q, want it untouched", got)
	}
}

// TestSetStandIn_RefusesACharacterBoundToNobody: the speaker guard that keeps a
// Stand-in from answering its own player — and unattributed speech — hangs on
// the Character's Discord id. Without one there is nobody who consented and no
// guard, so the activation is refused.
func TestSetStandIn_RefusesACharacterBoundToNobody(t *testing.T) {
	h := newStandInHarness(t, nil)
	finn := h.character("Finn", func(c *storage.Character) {
		c.DiscordUserID = ""
		c.StandInConsentBy = storage.StandInConsentByGM
	})
	if _, err := h.set(finn.ID, true); !errors.Is(err, session.ErrStandInNoConsent) {
		t.Fatalf("activating an unbound Character = %v, want ErrStandInNoConsent", err)
	}
	if got := h.notes.posted(); len(got) != 0 {
		t.Fatalf("a refused activation posted %q", got)
	}
}

// TestStandIn_WatchEndsWhenTheLoopExitsOnItsOwn: a loop that dies by itself never
// has its run context cancelled, so stopping the watch at loop exit is the only
// thing that ends the reconcile ticker and the transcript subscription.
func TestStandIn_WatchEndsWhenTheLoopExitsOnItsOwn(t *testing.T) {
	runner := newFailingRunner(errors.New("gateway closed"))
	h := newStandInHarnessRunning(t, runner.run, nil)
	kira := h.character("Kira", nil)
	h.mustActivate(kira)
	from := h.si.reads()
	waitFor(t, 2*time.Second, func() bool { return h.si.reads() > from }) // the watch is ticking

	runner.fail()
	waitFor(t, 5*time.Second, func() bool { return !h.mgr.AnyActive() })

	// 40 reconcile intervals: a watch that survived the loop would have read 40 times.
	settled := h.si.reads()
	time.Sleep(200 * time.Millisecond)
	if got := h.si.reads(); got != settled {
		t.Fatalf("the reconcile watch read the rows %d more times after the session was over", got-settled)
	}
}

// TestStandIn_EndWindowHoldsNoStandIn: a session in its end window is gone for
// the voice wiring — its Stand-ins must not be re-seeded into a roster, nor
// resolve a Campaign for the facts recaller.
func TestStandIn_EndWindowHoldsNoStandIn(t *testing.T) {
	fin := &gatedFinalizer{entered: make(chan struct{}), release: make(chan struct{})}
	h := newStandInHarness(t, func(d *session.Deps) { d.Transcript = fin })
	h.mgr.SetEndTimeoutForTest(2 * time.Second)
	kira := h.character("Kira", nil)
	h.mustActivate(kira)

	stopped := make(chan struct{})
	go func() { _, _ = h.mgr.Stop(context.Background(), h.tenant); close(stopped) }()
	<-fin.entered // as.ended is set; the active slot is still held

	if got := h.mgr.ActiveStandIns(h.campaign); len(got) != 0 {
		t.Errorf("ActiveStandIns during the end window = %+v, want none", got)
	}
	if _, ok := h.mgr.StandInCampaign(kira.ID); ok {
		t.Error("StandInCampaign resolved a stand-in of a session in its end window")
	}
	close(fin.release)
	<-stopped
}

// TestSetStandIn_NoticeSaysWhoseConsentItIs: a Stand-in running on GM-given
// consent is not announced as something its player allowed.
func TestSetStandIn_NoticeSaysWhoseConsentItIs(t *testing.T) {
	h := newStandInHarness(t, nil)
	h.mustActivate(h.character("Kira", nil))
	h.mustActivate(h.character("Finn", func(c *storage.Character) { c.StandInConsentBy = storage.StandInConsentByGM }))

	want := []string{standin.NoticeOnFor("Kira", false), standin.NoticeOnFor("Finn", true)}
	if got := h.notes.posted(); !slices.Equal(got, want) {
		t.Fatalf("notices = %q, want %q", got, want)
	}
	if want[0] == standin.NoticeOnFor("Kira", true) {
		t.Fatal("the two notices do not differ; the test proves nothing")
	}
}
