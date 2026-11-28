package wirenpc

import (
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/pkg/voice/tts"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

// StandIn is one active Stand-in (ADR-0066) as the Voice Session holds it: the
// session-scoped AI voice of an absent player's Character. It is not an Agent
// row; on the voice plane its id is the Character's id and its role is
// [voiceevent.AgentRoleStandIn].
type StandIn struct {
	// CharacterID is the Character's id, the Stand-in's id on the voice plane.
	CharacterID string
	// Name is the Character's name, the name the table addresses it by.
	Name string
	// Aliases are the Character's aliases that survived the activation rail
	// (standin.MatchNames): none is a common word or another routing name.
	Aliases []string
	// Voice is the Stand-in voice the GM set on the Character.
	Voice tts.Voice
	// DiscordUserID is the Character's player. That speaker never addresses the
	// Stand-in ([address.Agent.ExcludeSpeakerID]), and the Stand-in recalls only
	// exchanges that speaker took part in.
	DiscordUserID string
	// ActivatedAt is when the GM switched the Stand-in on.
	ActivatedAt time.Time
}

// StandInView is the authoritative set of active Stand-ins of the live Voice
// Session on a Campaign. The session Manager satisfies it; the roster is always
// reconciled to it, never to an event's payload.
type StandInView interface {
	ActiveStandIns(campaignID uuid.UUID) []StandIn
}

// standInSpec is the roster entry of an active Stand-in. It holds no Tool
// Grants, so its engine declares no Tools, and it is not Address-Only: once a
// speaker has opened it by name, that speaker's follow-ups continue into it like
// a Character NPC's. The persona and the model are set where its Replier is
// built ([rosterDepsForLive]).
func standInSpec(s StandIn) npcSpec {
	return npcSpec{
		agentID:   s.CharacterID,
		name:      s.Name,
		aliases:   s.Aliases,
		voice:     s.Voice,
		role:      voiceevent.AgentRoleStandIn,
		speakerID: s.DiscordUserID,
	}
}

// ApplyStandIns reconciles the roster's Stand-ins to active: one that is missing
// joins the Matcher and the Cast, one that is no longer active leaves both.
// Agents are never touched, and a Stand-in that is already held keeps its
// Replier and so its history. Applying the same set again changes nothing.
//
// The whole reconcile runs under the Roster lock, the Cast removal included: two
// reconciles may race (the reconnect seed against a bus event), and a removal
// that ran after the lock was released could drop the Replier a later reconcile
// had just put back.
func (r *Roster) ApplyStandIns(active []StandIn) {
	r.mu.Lock()
	defer r.mu.Unlock()
	want := make(map[string]struct{}, len(active))
	for _, s := range active {
		want[s.CharacterID] = struct{}{}
	}
	for id, spec := range r.specs {
		if spec.role != voiceevent.AgentRoleStandIn {
			continue
		}
		if _, ok := want[id]; !ok {
			r.removeLocked(id)
		}
	}
	for _, s := range active {
		if _, held := r.specs[s.CharacterID]; held || s.CharacterID == "" {
			continue // an id an Agent holds is left to the Agent, too
		}
		r.addLocked(standInSpec(s))
	}
}

// wireStandIns keeps the roster's Stand-ins equal to view for one live cycle: it
// reconciles on every [voiceevent.StandInChanged] and once at the start, so a
// mid-session Discord reconnect — which rebuilds the roster from the Agents
// alone — puts the active Stand-ins back. It returns the unsubscribe func. A nil
// view (the standalone paths) wires nothing.
//
// Like [wireMutes] it re-reads the view instead of trusting the event. The read
// and the reconcile are one step under a lock, so a slower reconcile can never
// overwrite a newer view with an older one.
func wireStandIns(bus *voiceevent.Bus, roster *Roster, view StandInView, campaignID uuid.UUID) func() {
	if view == nil {
		return func() {}
	}
	var mu sync.Mutex
	reconcile := func() {
		mu.Lock()
		defer mu.Unlock()
		roster.ApplyStandIns(view.ActiveStandIns(campaignID))
	}
	unsub := voiceevent.On(bus, func(voiceevent.StandInChanged) { reconcile() })
	reconcile()
	return unsub
}
