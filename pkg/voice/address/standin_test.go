package address_test

import (
	"testing"
	"time"

	"github.com/MrWong99/Glyphoxa/pkg/voice/address"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

// kiraOwner is the Discord user Kira's Stand-in speaks for (ADR-0066): the one
// speaker who may never address it.
const kiraOwner = "player-kira"

// kira is a Stand-in routing candidate: a Player Character voiced while its
// player is away. Like a Character NPC it is not AddressOnly, so a conversation
// opened by name continues.
var kira = address.Agent{
	Target:           voiceevent.AddressTarget{AgentID: "pc-kira", AgentRole: voiceevent.AgentRoleStandIn, Name: "Kira"},
	ExcludeSpeakerID: kiraOwner,
}

// TestMatcher_StandInRoleAccepted pins that the Stand-in role is a valid roster
// role at both entry points (ADR-0066), while an unknown role still dies at
// wiring time — the fail-closed guard for the Butler GM gate (#280) is intact.
func TestMatcher_StandInRoleAccepted(t *testing.T) {
	m := address.NewMatcher(address.Config{Language: "en"}, butler, kira)
	assertIDs(t, m.TargetMatchFrom("player-1", "Kira, are you with us?"), "pc-kira")

	m = address.NewMatcher(address.Config{Language: "en"}, butler, bart)
	m.Add(kira)
	assertIDs(t, m.TargetMatchFrom("player-1", "Kira, are you with us?"), "pc-kira")

	assertPanics(t, "NewMatcher unknown role beside a stand-in", func() {
		address.NewMatcher(address.Config{Language: "en"}, kira, address.Agent{
			Target: voiceevent.AddressTarget{AgentID: "x", AgentRole: "stand-in", Name: "Hyphen"},
		})
	})
	assertPanics(t, "Add unknown role", func() {
		m := address.NewMatcher(address.Config{Language: "en"}, butler, kira)
		m.Add(address.Agent{Target: voiceevent.AddressTarget{AgentID: "x", AgentRole: "Standin", Name: "Titlecase"}})
	})
}

// TestMatcher_StandInNamedRoutesAndContinues pins that a Stand-in converses like
// a Character NPC: naming it routes, the SAME speaker's unnamed follow-up
// continues inside the window, another speaker's unnamed utterance does not, and
// the claim expires with the window.
func TestMatcher_StandInNamedRoutesAndContinues(t *testing.T) {
	clock := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	m := address.NewMatcher(address.Config{Language: "en", Clock: clock.now}, butler, bart, kira)

	assertIDs(t, m.TargetMatchFrom("player-1", "Kira, what do you make of this door?"), "pc-kira")
	clock.advance(5 * time.Second)
	assertIDs(t, m.TargetMatchFrom("player-1", "and what about the lock?"), "pc-kira")
	assertIDs(t, m.TargetMatchFrom("player-2", "I search the barrels instead"))

	clock.advance(address.DefaultContinuationWindow + time.Second)
	assertIDs(t, m.TargetMatchFrom("player-1", "and what about the hinges?"))
}

// TestMatcher_StandInExcludesOwnPlayer pins the own-player exclusion (ADR-0066):
// the player a Stand-in speaks for can never address it, and an unattributed
// final fails CLOSED — on both the speaker-aware and the plain entry — because
// it might be that player.
func TestMatcher_StandInExcludesOwnPlayer(t *testing.T) {
	m := address.NewMatcher(address.Config{Language: "en"}, butler, bart, kira)

	assertIDs(t, m.TargetMatchFrom(kiraOwner, "Kira, are you with us?"))
	assertIDs(t, m.TargetMatchFrom("", "Kira, are you with us?"))
	assertIDs(t, m.TargetMatch("Kira, are you with us?"))
	assertIDs(t, m.TargetMatchFrom("player-1", "Kira, are you with us?"), "pc-kira")
}

// TestMatcher_ExcludedStandInFreesCoNamedSlot pins that the exclusion happens
// BEFORE the MaxTargets cap (the #256 Butler-gate precedent): an excluded
// Stand-in named alongside an Agent must not take the single slot and route the
// utterance nowhere — for the own player and for an empty speaker alike.
func TestMatcher_ExcludedStandInFreesCoNamedSlot(t *testing.T) {
	m := address.NewMatcher(address.Config{Language: "en"}, butler, kira, bart)

	assertIDs(t, m.TargetMatchFrom(kiraOwner, "Kira and Bart, hello there"), "npc-bart")
	assertIDs(t, m.TargetMatchFrom("", "Kira and Bart, hello there"), "npc-bart")
	assertIDs(t, m.TargetMatch("Kira and Bart, hello there"), "npc-bart")
}

// TestMatcher_ExcludedStandInLeavesContinuationAlone pins that an excluded
// Stand-in is never recorded as last-addressed: the own player naming it does
// not steal the exchange they already hold with an Agent.
func TestMatcher_ExcludedStandInLeavesContinuationAlone(t *testing.T) {
	m := address.NewMatcher(address.Config{Language: "en"}, butler, bart, kira)

	assertIDs(t, m.TargetMatchFrom(kiraOwner, "Bart, pour me a drink"), "npc-bart")
	assertIDs(t, m.TargetMatchFrom(kiraOwner, "Kira, would say the same"))
	assertIDs(t, m.TargetMatchFrom(kiraOwner, "make it a strong one"), "npc-bart")
}

// TestMatcher_ButlerGateUnaffectedByStandIn pins that the Butler GM gate keys on
// the Butler role alone (#280): a Stand-in on the roster neither inherits the
// gate (any other speaker may address it) nor weakens it (a non-GM still cannot
// reach the Butler, the GM still can).
func TestMatcher_ButlerGateUnaffectedByStandIn(t *testing.T) {
	const gm = "gm-111"
	m := address.NewMatcher(address.Config{
		Language:     "en",
		ButlerGMGate: func(speakerID string) bool { return speakerID == gm },
	}, butler, bart, kira)

	assertIDs(t, m.TargetMatchFrom("player-1", "Glyphoxa, roll a d6"))
	assertIDs(t, m.TargetMatchFrom("", "Glyphoxa, roll a d6"))
	assertIDs(t, m.TargetMatchFrom(gm, "Glyphoxa, roll a d6"), "butler")
	assertIDs(t, m.TargetMatchFrom("player-1", "Kira, are you with us?"), "pc-kira")
	assertIDs(t, m.TargetMatchFrom(gm, "Kira, are you with us?"), "pc-kira")
	assertIDs(t, m.TargetMatchFrom("player-1", "Glyphoxa and Kira, hello there"), "pc-kira")
}
