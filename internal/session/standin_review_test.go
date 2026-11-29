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

// TestStandIn_UnreadableConsentFailsClosed: a store fault on the consent
// re-read is not a lapse by itself, but consent that stays unreadable for
// standInMaxFailedReads passes in a row withdraws the Stand-in — a player who
// switched consent off during an outage is not spoken for until it ends. The
// row survives the fault and is removed once the store reads again.
func TestStandIn_UnreadableConsentFailsClosed(t *testing.T) {
	for name, fault := range map[string]func(f *standInFake){
		"character read": func(f *standInFake) { f.charErr = errors.New("pg down") },
		"row read":       func(f *standInFake) { f.idsErr = errors.New("pg down") },
	} {
		t.Run(name, func(t *testing.T) {
			h := newStandInHarness(t, nil)
			kira := h.character("Kira", nil)
			h.mustActivate(kira)

			h.si.with(fault)
			waitFor(t, 2*time.Second, func() bool { return len(h.activeIDs()) == 0 })
			waitFor(t, 2*time.Second, func() bool {
				return slices.Contains(h.notes.posted(), standin.NoticeOff("Kira", voiceevent.StandInReasonWithdrawn))
			})
			if last := h.lastEvent(); last.Active || last.Reason != voiceevent.StandInReasonWithdrawn {
				t.Fatalf("last event = %+v, want a withdrawn deactivation", last)
			}
			if !h.si.hasRow(kira.ID) {
				t.Fatal("the row was deleted while the store was failing")
			}

			h.si.with(func(f *standInFake) { f.charErr, f.idsErr = nil, nil })
			waitFor(t, 2*time.Second, func() bool { return !h.si.hasRow(kira.ID) })
		})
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
// a slow Discord post, a second Stand-in's player speaking and the GM switching a
// third one off must each publish their deactivation at once. The event is the
// only trigger of the roster reconcile and the floor cut. (A withdrawal:
// [TestStandIn_WithdrawalDoesNotWaitBehindAnotherOpsIO].)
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

// deactivated reports whether a deactivation of id for reason has been published.
func (h *standInHarness) deactivated(id uuid.UUID, reason string) func() bool {
	return func() bool {
		for _, e := range h.seen() {
			if !e.Active && e.CharacterID == id.String() && e.Reason == reason {
				return true
			}
		}
		return false
	}
}

// queueRedundantOn sets up the overtaken switch-on: Kira and Finn are live, Finn's
// switch-off is parked inside its step-back notice (so it holds the Stand-in op
// lock), and a second "on" for the already live Kira is queued behind it. It
// returns Kira, the queued op's result and the func releasing the parked notice.
func queueRedundantOn(t *testing.T, h *standInHarness) (kira storage.Character, on <-chan error, release func()) {
	t.Helper()
	kira, finn := h.character("Kira", nil), h.character("Finn", nil)
	h.mustActivate(kira)
	h.mustActivate(finn)
	parked, release := h.parkNotice(standin.NoticeOff("Finn", voiceevent.StandInReasonGM))
	go func() { _, _ = h.set(finn.ID, false) }()
	<-parked

	done := make(chan error, 1)
	go func() { _, err := h.set(kira.ID, true); done <- err }() // changes nothing: Kira is live
	time.Sleep(50 * time.Millisecond)                           // queued behind Finn's op
	return kira, done, release
}

// assertSteppedBackForGood: after the overtaken "on" has run, Kira is off, her
// row is gone, she was announced once, and nothing was reported as withdrawn.
func assertSteppedBackForGood(t *testing.T, h *standInHarness, kira storage.Character, on <-chan error) {
	t.Helper()
	select {
	case err := <-on:
		if err != nil {
			t.Fatalf("the overtaken switch-on: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the queued switch-on never returned")
	}
	waitFor(t, 2*time.Second, func() bool { return !h.si.hasRow(kira.ID) })
	time.Sleep(100 * time.Millisecond) // 20 reconcile intervals
	if slices.Contains(h.activeIDs(), kira.ID.String()) {
		t.Fatalf("active = %v: the stand-in came back on after it stepped back", h.activeIDs())
	}
	if h.si.hasRow(kira.ID) {
		t.Fatal("the stepped-back stand-in has a row again")
	}
	announced := 0
	for _, text := range h.notes.posted() {
		if text == standin.NoticeOn("Kira") {
			announced++
		}
	}
	if announced != 1 {
		t.Fatalf("Kira was announced %d times, want once: %q", announced, h.notes.posted())
	}
	for _, e := range h.seen() {
		if e.Reason == voiceevent.StandInReasonWithdrawn {
			t.Fatalf("a withdrawal that never happened was reported: %+v", e)
		}
	}
}

// TestSetStandIn_OffAfterAQueuedRedundantOnWins: a switch-on that changed nothing
// when the GM issued it (the Stand-in was live) must not turn into an activation
// because it waited behind another op while a LATER switch-off took the Stand-in
// down. The GM's last word was "off".
func TestSetStandIn_OffAfterAQueuedRedundantOnWins(t *testing.T) {
	h := newStandInHarness(t, nil)
	kira, on, release := queueRedundantOn(t, h)

	off := make(chan []string, 1)
	go func() { ids, _ := h.set(kira.ID, false); off <- ids }() // issued strictly later
	waitFor(t, 2*time.Second, h.deactivated(kira.ID, voiceevent.StandInReasonGM))
	release()

	assertSteppedBackForGood(t, h, kira, on)
	select {
	case ids := <-off:
		if slices.Contains(ids, kira.ID.String()) {
			t.Fatalf("the switch-off answered with %v: the stand-in it switched off is in it", ids)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the switch-off never returned")
	}
}

// TestSetStandIn_PlayerSpeakingAfterAQueuedRedundantOnWins is the same race with
// the player's first word instead of the GM's switch-off: the AI must not start
// voicing a player who is back.
func TestSetStandIn_PlayerSpeakingAfterAQueuedRedundantOnWins(t *testing.T) {
	h := newStandInHarness(t, nil)
	kira, on, release := queueRedundantOn(t, h)

	now := time.Now()
	h.mgr.PublishToCampaign(h.campaign, voiceevent.STTFinal{At: now, SpeechEndAt: now, SpeakerID: "player-Kira", Text: "I'm back"})
	waitFor(t, 2*time.Second, h.deactivated(kira.ID, voiceevent.StandInReasonPlayerSpoke))
	release()

	assertSteppedBackForGood(t, h, kira, on)
	waitFor(t, 2*time.Second, func() bool {
		return slices.Contains(h.notes.posted(), standin.NoticeOff("Kira", voiceevent.StandInReasonPlayerSpoke))
	})
}

// TestStandIn_WithdrawalDoesNotWaitBehindAnotherOpsIO: the reconcile pass that
// finds a Stand-in's row gone takes it out of the roster without waiting for the
// Stand-in op lock, so a withdrawal is not held up by another op's Discord post.
func TestStandIn_WithdrawalDoesNotWaitBehindAnotherOpsIO(t *testing.T) {
	h := newStandInHarness(t, nil)
	finn, vex := h.character("Finn", nil), h.character("Vex", nil)
	h.mustActivate(finn)
	h.mustActivate(vex)
	parked, release := h.parkNotice(standin.NoticeOff("Finn", voiceevent.StandInReasonGM))
	finnOff := make(chan error, 1)
	go func() { _, err := h.set(finn.ID, false); finnOff <- err }()
	<-parked

	// Consent is withdrawn elsewhere: storage deletes the row.
	h.si.with(func(f *standInFake) { delete(f.rows, vex.ID) })
	waitFor(t, time.Second, h.deactivated(vex.ID, voiceevent.StandInReasonWithdrawn)) // 200 reconcile intervals
	if got := h.activeIDs(); len(got) != 0 {
		t.Fatalf("active while Finn's notice is still in flight = %v, want none", got)
	}
	select {
	case err := <-finnOff:
		t.Fatalf("Finn's op returned (%v) before its notice was released: the test parked nothing", err)
	default:
	}

	release()
	// The slow part still runs once the lock is free.
	waitFor(t, 2*time.Second, func() bool {
		return slices.Contains(h.notes.posted(), standin.NoticeOff("Vex", voiceevent.StandInReasonWithdrawn))
	})
}

// TestStandIn_LapsedConsentRemovesTheOnlyStandInsRow: when the Stand-in whose
// consent lapsed is the only one, no later reconcile pass reads the rows — the
// pass that steps it back must delete its row itself.
func TestStandIn_LapsedConsentRemovesTheOnlyStandInsRow(t *testing.T) {
	h := newStandInHarness(t, nil)
	kira := h.character("Kira", func(c *storage.Character) { c.StandInConsentBy = storage.StandInConsentByGM })
	h.mustActivate(kira)

	h.editCharacter(kira.ID, func(c *storage.Character) { c.PlayerHasAccount = true })
	waitFor(t, 2*time.Second, h.deactivated(kira.ID, voiceevent.StandInReasonWithdrawn))
	time.Sleep(100 * time.Millisecond) // 20 reconcile intervals
	if got := h.activeIDs(); len(got) != 0 {
		t.Fatalf("active = %v, want the lapsed stand-in gone", got)
	}
	if h.si.hasRow(kira.ID) {
		t.Fatal("the lapsed stand-in kept its row")
	}
	if n := h.si.deleteCount(kira.ID); n != 1 {
		t.Fatalf("row deletes = %d, want exactly one, from the pass that stepped it back", n)
	}
}

// TestStandIn_CharacterGoneWithItsRowLeftStepsBack: a live Stand-in whose
// Character can no longer be read (deleted) has no consent behind it, even when
// its row is still there — in the database the delete cascades to the row, but
// the consent re-read must not depend on that.
func TestStandIn_CharacterGoneWithItsRowLeftStepsBack(t *testing.T) {
	h := newStandInHarness(t, nil)
	kira := h.character("Kira", nil)
	h.mustActivate(kira)

	h.si.with(func(f *standInFake) { delete(f.chars, kira.ID) })
	waitFor(t, 2*time.Second, h.deactivated(kira.ID, voiceevent.StandInReasonWithdrawn))
	waitFor(t, 2*time.Second, func() bool { return !h.si.hasRow(kira.ID) })
	if got := h.activeIDs(); len(got) != 0 {
		t.Fatalf("active = %v, want the stand-in of the deleted Character gone", got)
	}
}

// TestStandIn_SparedStandInKeepsItsRow pins the second half of a deactivation
// that dropped nothing because the Stand-in it finds is not the one it was
// decided for (it was switched back on since): the row and the "on" notice are
// that activation's. Deleting the row would have the reconcile watch report a
// withdrawal that never happened and take a live Stand-in down.
func TestStandIn_SparedStandInKeepsItsRow(t *testing.T) {
	h := newStandInHarness(t, nil)
	kira := h.character("Kira", nil)
	h.mustActivate(kira)

	notThisOne := func(wirenpc.StandIn) bool { return false }
	h.mgr.DeactivateStandInForTest(h.tenant, kira.ID, voiceevent.StandInReasonPlayerSpoke, notThisOne)

	time.Sleep(100 * time.Millisecond) // 20 reconcile intervals
	if !slices.Equal(h.activeIDs(), sortedIDs(kira.ID)) {
		t.Fatalf("active = %v, want the spared stand-in still live", h.activeIDs())
	}
	if !h.si.hasRow(kira.ID) || h.si.deleteCount(kira.ID) != 0 {
		t.Fatalf("row present = %v after %d deletes, want the spared stand-in's row untouched",
			h.si.hasRow(kira.ID), h.si.deleteCount(kira.ID))
	}
	if got := h.notes.posted(); !slices.Equal(got, []string{standin.NoticeOn("Kira")}) {
		t.Fatalf("notices = %q, want only the activation's", got)
	}
	for _, e := range h.seen() {
		if !e.Active {
			t.Fatalf("a deactivation was published for the spared stand-in: %+v", e)
		}
	}
}

// TestStandIn_ReconcileSparesAStandInSwitchedBackOnDuringItsRead: the reconcile
// pass decides without the Stand-in op lock, so a switch-off and a new switch-on
// can both land between its snapshot of the set and its drop. The row it missed
// was the OLD Stand-in's; the new one has its own and must stay.
func TestStandIn_ReconcileSparesAStandInSwitchedBackOnDuringItsRead(t *testing.T) {
	h := newStandInHarness(t, nil)
	kira := h.character("Kira", nil)
	h.mustActivate(kira)

	var once sync.Once
	raced := make(chan struct{})
	h.si.with(func(f *standInFake) {
		armed := false
		f.onIDs = func(read bool) {
			if !read {
				once.Do(func() {
					armed = true
					if _, err := h.set(kira.ID, false); err != nil { // the read finds no row
						t.Errorf("switch off: %v", err)
					}
				})
				return
			}
			if armed {
				armed = false
				if _, err := h.set(kira.ID, true); err != nil { // live again before the pass acts
					t.Errorf("switch back on: %v", err)
				}
				close(raced)
			}
		}
	})
	<-raced
	time.Sleep(100 * time.Millisecond) // 20 reconcile intervals

	if !slices.Equal(h.activeIDs(), sortedIDs(kira.ID)) || !h.si.hasRow(kira.ID) {
		t.Fatalf("active = %v, row = %v: the stand-in switched back on was taken down", h.activeIDs(), h.si.hasRow(kira.ID))
	}
	for _, e := range h.seen() {
		if e.Reason == voiceevent.StandInReasonWithdrawn {
			t.Fatalf("a withdrawal that never happened was reported: %+v", e)
		}
	}
}
