package session

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"
	"unicode"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/standin"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/wirenpc"
	"github.com/MrWong99/Glyphoxa/pkg/voice/safego"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

// Stand-in track (ADR-0066): the GM lets an AI voice an absent player's
// Character for the rest of the Voice Session. A Stand-in is not an Agent — it
// has no agents row and no Agent Role; on the voice plane its id is the
// Character's id. The set of active Stand-ins is session-local and volatile
// (like the mute set), and the Manager IS the view the voice wiring reads it
// through ([wirenpc.StandInView]).
//
// Every rail is enforced here, in the handler, never by a model: consent, a
// voice, a readable wiki entry, and a name Address Detection can tell apart.
// And a Stand-in never goes live without the channel notice that says an AI is
// about to speak for a player — every path that cannot post it fails closed.
//
// The voice_session_standin rows are the read model other processes see, and
// they are AUTHORITATIVE FOR REMOVAL: a withdrawal (consent off, rebind, guest
// removed, Character deleted) deletes the row where it happens, and the hosting
// worker reconciles its set to the table every standInReconcileInterval. Nothing
// is relayed on withdrawal.

// Stand-in refusals the RPC layer and the slash command map to GM-actionable
// text. They cross the claim plane as fail codes (controlFailCodes).
var (
	// ErrCharacterNotInCampaign: the id names no Character of the session's Campaign.
	ErrCharacterNotInCampaign = errors.New("session: character is not in this campaign")
	// ErrStandInNoConsent: Stand-in Consent does not hold
	// ([storage.Character.StandInAllowed]), or the Character is bound to no
	// Discord user, so there is nobody who could have given it.
	ErrStandInNoConsent = errors.New("session: the player has not allowed a stand-in")
	// ErrStandInVoiceless: the GM has set no Stand-in voice on the Character.
	ErrStandInVoiceless = errors.New("session: the stand-in has no voice")
	// ErrStandInNoEntry: the Character has no wiki entry a Stand-in may read — it
	// is unlinked, or the entry is GM-private. One sentinel for both.
	ErrStandInNoEntry = errors.New("session: the character has no readable wiki entry")
	// ErrStandInNameCollision: the Character's name is an everyday word or already
	// the name or alias of an Agent — in the database or in the live session's
	// roster, which keeps its session-start names — or of another active Stand-in.
	ErrStandInNameCollision = errors.New("session: the character's name cannot be used as an address")
	// ErrStandInNoticeFailed: the channel notice could not be posted, so the
	// Stand-in was not started. Also what a process with no notifier or no
	// Stand-in store answers.
	ErrStandInNoticeFailed = errors.New("session: the stand-in notice could not be posted")
)

// StandInStore is the storage surface of the Stand-in track. It is an OPTIONAL
// Deps seam, deliberately separate from [Store]: a Manager without it refuses
// every activation. main.go adapts *storage.Store (CharacterEntryReadable reads
// through the prompt-facing KG view, so a GM-private entry is not readable).
type StandInStore interface {
	GetCharacter(ctx context.Context, campaignID, id uuid.UUID) (storage.Character, error)
	GetCampaign(ctx context.Context, id uuid.UUID) (storage.Campaign, error)
	CharacterEntryReadable(ctx context.Context, campaignID, characterID uuid.UUID) (bool, error)
	ActivateSessionStandIn(ctx context.Context, campaignID, sessionID, characterID uuid.UUID) (bool, error)
	DeactivateSessionStandIn(ctx context.Context, sessionID, characterID uuid.UUID) error
	ClearSessionStandIns(ctx context.Context, sessionID uuid.UUID) error
	SessionStandInIDs(ctx context.Context, sessionID uuid.UUID) ([]uuid.UUID, error)
}

// StandInNotifier posts a Stand-in notice into the session's channel, with
// mentions disabled.
type StandInNotifier interface {
	NotifyChannel(ctx context.Context, tenantID uuid.UUID, channelID, text string) error
}

// JournalScheduler schedules the Session Journal of an ended Voice Session
// (ADR-0066). Like [AppearanceIndexer] it only enqueues; the work runs on the
// job runner.
type JournalScheduler interface {
	JournalSession(ctx context.Context, sessionID uuid.UUID) error
}

const (
	// standInReconcileInterval is how often a session with Stand-ins re-reads its
	// rows. It is the upper bound on how long a withdrawn Stand-in keeps speaking.
	standInReconcileInterval = 5 * time.Second
	// standInMaxFailedReads is how many reconcile passes in a row may fail to
	// read the consent behind the live Stand-ins before they are withdrawn
	// anyway. A withdrawal the store cannot confirm then takes at most
	// standInMaxFailedReads × standInReconcileInterval (plus the read budgets)
	// to reach the session, instead of lasting as long as the outage.
	standInMaxFailedReads = 3
	// standInNoticeTimeout bounds one notice post.
	standInNoticeTimeout = 2 * time.Second
	// standInWriteTimeout bounds one read-model read or write.
	standInWriteTimeout = 2 * time.Second
)

// SetStandIn switches the Stand-in of the Character with characterID on or off
// in this session and returns the resulting sorted set of active Character ids.
//
// Switching on is refused, in this order, with ErrCharacterNotInCampaign,
// ErrStandInNoConsent, ErrStandInVoiceless, ErrStandInNoEntry and
// ErrStandInNameCollision; then the notice is posted (ErrStandInNoticeFailed),
// and only then is the row written — where the store has the last word on
// consent. A second activation of a live Stand-in changes and announces nothing —
// and stays nothing if a deactivation takes the Stand-in down while it waits its
// turn: the later word wins.
//
// A Character bound to no Discord user is refused as ErrStandInNoConsent: nobody
// can have consented, and the speaker guard that keeps a Stand-in from answering
// its own player and unattributed speech hangs on that id.
//
// Switching off always succeeds for a parsable id: the set and the event come
// first — at once, whatever other Stand-in op is in flight — then the row delete
// (retried by the reconcile watch if it fails) and the notice.
func (l *LiveSession) SetStandIn(ctx context.Context, characterID string, active bool) ([]string, error) {
	if err := l.revalidate(nil); err != nil {
		return nil, err
	}
	if !active {
		id, err := uuid.Parse(characterID)
		if err != nil {
			return nil, ErrCharacterNotInCampaign
		}
		l.m.deactivateStandIn(l.as, id, voiceevent.StandInReasonGM, nil)
		return l.standInIDs()
	}
	// Fail closed: a Stand-in must never be live without its notice.
	if l.m.standIns == nil || l.m.standInNotice == nil {
		return nil, ErrStandInNoticeFailed
	}

	as := l.as
	id, err := uuid.Parse(characterID)
	if err != nil {
		return nil, ErrCharacterNotInCampaign
	}
	characterID = id.String() // the canonical form is the voice-plane id and the set key

	// How often this Character's Stand-in had been dropped when the op was ISSUED.
	// A drop does not wait for standInMu, so one can overtake this op while it
	// queues below; it was asked for later and must win.
	var dropsAtEntry uint64
	if err := l.revalidate(func() { dropsAtEntry = as.standInDrops[characterID] }); err != nil {
		return nil, err
	}

	// Held to the end, so the checks, the notice and the writes of two Stand-in
	// ops of this session never interleave. A deactivation's roster drop does NOT
	// wait for it ([Manager.dropStandIn]); mute ops serialize on pubMu.
	as.standInMu.Lock()
	defer as.standInMu.Unlock()

	c, err := l.m.standIns.GetCharacter(ctx, as.campaignID, id)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, ErrCharacterNotInCampaign
	}
	if err != nil {
		return nil, fmt.Errorf("session: load character for stand-in: %w", err)
	}

	var (
		held      bool
		overtaken bool
		ids       []string
		others    []wirenpc.StandIn
		live      []string
	)
	if err := l.revalidate(func() {
		_, held = as.standIns[characterID]
		overtaken = as.standInDrops[characterID] != dropsAtEntry
		ids = standInIDsLocked(as.standIns)
		for _, s := range as.standIns {
			others = append(others, s)
		}
		live = as.rosterNames
	}); err != nil {
		return nil, err
	}
	if overtaken {
		// The Stand-in was switched off, its player spoke, or it was withdrawn
		// AFTER this op was issued. Activating now would undo that — and an "on"
		// for a Stand-in that was live when issued was never meant to start one.
		return ids, nil
	}
	consented := c.StandInAllowed() && c.DiscordUserID != ""
	if held {
		if consented {
			return ids, nil
		}
		// Consent lapsed under a live Stand-in (the player got an account since a
		// GM-given consent). "Already on" must not vouch for it: withdraw it now
		// instead of leaving it to the next reconcile tick.
		l.m.withdrawStandInLocked(as, id)
		return nil, ErrStandInNoConsent
	}
	if !consented {
		return nil, ErrStandInNoConsent
	}
	voice, err := storage.VoiceFromJSON(c.StandInVoice)
	if err != nil {
		return nil, fmt.Errorf("session: decode stand-in voice: %w", err)
	}
	if voice.VoiceID == "" {
		return nil, ErrStandInVoiceless
	}
	readable, err := l.m.standIns.CharacterEntryReadable(ctx, as.campaignID, id)
	if err != nil {
		return nil, fmt.Errorf("session: read character entry for stand-in: %w", err)
	}
	if !readable {
		return nil, ErrStandInNoEntry
	}
	agents, err := l.m.store.ListAgents(ctx, as.campaignID)
	if err != nil {
		return nil, fmt.Errorf("session: list agents for stand-in: %w", err)
	}
	campaign, err := l.m.standIns.GetCampaign(ctx, as.campaignID)
	if err != nil {
		return nil, fmt.Errorf("session: load campaign for stand-in: %w", err)
	}
	// Taken names are a UNION. The Agent rows are what /say and /direct resolve a
	// target through; the live roster names are what Address Detection routes on —
	// a session-start snapshot the rows drift away from on any mid-session rename.
	// A Stand-in whose name the live Matcher already routes to an NPC would be
	// announced and never answer, so both must be clear.
	taken := append([]string(nil), live...)
	for _, a := range agents {
		taken = append(taken, a.Name)
		taken = append(taken, a.Aliases...)
	}
	for _, s := range others {
		taken = append(taken, s.Name)
		taken = append(taken, s.Aliases...)
	}
	kept, err := standin.MatchNames(c.Name, c.Aliases, taken, campaign.Language)
	if err != nil {
		return nil, ErrStandInNameCollision
	}

	// The notice goes out BEFORE anything is written. Its budget leaves room for
	// the writes that follow: a caller whose deadline would cut those is refused
	// here, before the table has been told anything.
	noticeTimeout := standInNoticeTimeout
	if deadline, ok := ctx.Deadline(); ok {
		noticeTimeout = min(noticeTimeout, time.Until(deadline)-standInWriteTimeout)
	}
	if noticeTimeout <= 0 {
		return nil, ErrStandInNoticeFailed
	}
	noticeCtx, cancelNotice := context.WithTimeout(ctx, noticeTimeout)
	// The notice names whose consent this is: it must not claim the player allowed
	// it when the GM did so for a player without an account.
	notice := standin.NoticeOnFor(c.Name, c.StandInConsentBy == storage.StandInConsentByGM)
	err = l.m.standInNotice.NotifyChannel(noticeCtx, as.tenantID, as.channelID, notice)
	cancelNotice()
	if err != nil {
		l.m.log.Warn("post stand-in notice", "err", err, "voice_session", as.sessionID, "character", id)
		return nil, ErrStandInNoticeFailed
	}

	// The notice is out, so the writes are no longer the caller's to cancel.
	detached := context.WithoutCancel(ctx)
	writeCtx, cancelWrite := context.WithTimeout(detached, standInWriteTimeout)
	allowed, err := l.m.standIns.ActivateSessionStandIn(writeCtx, as.campaignID, as.sessionID, id)
	cancelWrite()
	if err != nil {
		l.m.standInNotify(as, standin.NoticeRetract(c.Name))
		return nil, fmt.Errorf("session: record stand-in: %w", err)
	}
	if !allowed {
		// Consent was withdrawn between the read above and the row: the store has
		// the last word.
		l.m.standInNotify(as, standin.NoticeRetract(c.Name))
		return nil, ErrStandInNoConsent
	}

	// The set write and its event are one step under standInPubMu, so this
	// activation's event can never be delivered after the event of a deactivation
	// that dropped the Stand-in again.
	as.standInPubMu.Lock()
	err = l.revalidate(func() {
		as.standIns[characterID] = wirenpc.StandIn{
			CharacterID:   characterID,
			Name:          c.Name,
			Aliases:       kept,
			Voice:         voice,
			DiscordUserID: c.DiscordUserID,
			ActivatedAt:   time.Now(),
		}
		ids = standInIDsLocked(as.standIns)
	})
	if err == nil {
		// AFTER the set write: the roster re-reads the view on the event and
		// ignores the payload.
		as.bus.Publish(voiceevent.StandInChanged{
			At: time.Now(), CharacterID: characterID, Name: c.Name, Active: true, Reason: voiceevent.StandInReasonGM,
		})
	}
	as.standInPubMu.Unlock()
	if err != nil {
		// The session ended under the activation; its row must not outlive it, and
		// the notice that is already in the channel is taken back.
		l.m.deleteStandInRow(as, id)
		l.m.standInNotify(as, standin.NoticeRetract(c.Name))
		return nil, err
	}
	return ids, nil
}

// standInIDs is the sorted set of this session's active Stand-in Character ids.
func (l *LiveSession) standInIDs() ([]string, error) {
	var ids []string
	if err := l.revalidate(func() { ids = standInIDsLocked(l.as.standIns) }); err != nil {
		return nil, err
	}
	return ids, nil
}

// SetStandIn routes to [LiveSession.SetStandIn] on tenantID's session; no session
// for that Tenant is ErrNoActiveSession.
func (m *Manager) SetStandIn(ctx context.Context, tenantID uuid.UUID, characterID string, active bool) ([]string, error) {
	l := m.Live(tenantID)
	if l == nil {
		return nil, ErrNoActiveSession
	}
	return l.SetStandIn(ctx, characterID, active)
}

// ActiveStandIns satisfies [wirenpc.StandInView]: the active Stand-ins of the
// live session on campaignID, sorted by Character id. A session in its end
// window has none.
func (m *Manager) ActiveStandIns(campaignID uuid.UUID) []wirenpc.StandIn {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []wirenpc.StandIn
	for _, as := range m.active {
		if as.ended || as.campaignID != campaignID {
			continue
		}
		for _, s := range as.standIns {
			out = append(out, s)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CharacterID < out[j].CharacterID })
	return out
}

// StandInCampaign reports the Campaign of the live session in which characterID
// has an active Stand-in. It is how the Stand-in facts recaller, which is handed
// only the voice-plane id, finds the Campaign to read from.
func (m *Manager) StandInCampaign(characterID uuid.UUID) (uuid.UUID, bool) {
	id := characterID.String()
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, as := range m.active {
		if _, ok := as.standIns[id]; ok && !as.ended {
			return as.campaignID, true
		}
	}
	return uuid.Nil, false
}

var _ wirenpc.StandInView = (*Manager)(nil)

// deactivateStandIn is the one way a Stand-in steps back, whoever asks: the GM,
// the player speaking, or the reconcile watch.
//
// It runs in two halves. The FAST half ([Manager.dropStandIn]) takes the
// Stand-in out of the set and publishes the event — the only trigger of the
// roster drop and the floor cut — without waiting for as.standInMu, so it never
// queues behind the database or Discord round trips of another Stand-in op. The
// SLOW half then takes its turn under as.standInMu for the row delete and the
// notice.
//
// still, when non-nil, is asked under Manager.mu whether the Stand-in found is
// the one the caller meant — a deactivation decided earlier must not take down
// a Stand-in that was switched back on since.
func (m *Manager) deactivateStandIn(as *activeSession, id uuid.UUID, reason string, still func(wirenpc.StandIn) bool) {
	s, dropped := m.dropStandIn(as, id, reason, still)

	as.standInMu.Lock()
	defer as.standInMu.Unlock()
	if !dropped {
		// Nothing to drop a moment ago — but this op may have been queued behind
		// the activation of this very Character, which has finished by now.
		s, dropped = m.dropStandIn(as, id, reason, still)
	}
	m.mu.Lock()
	_, live := as.standIns[id.String()]
	m.mu.Unlock()
	if live {
		// The Stand-in is on: still() spared it, or it was switched back on while
		// this op waited its turn. Its row and its "on" notice are that
		// activation's; deleting the row here would have the reconcile watch
		// report a withdrawal that never happened.
		return
	}
	// ALWAYS re-issue the delete, dropped or not: it heals a row an earlier failed
	// delete left behind.
	m.deleteStandInRow(as, id)
	if dropped {
		m.standInNotify(as, standin.NoticeOff(s.Name, reason))
	}
}

// dropStandIn is the fast half of a deactivation: the set, the directive and the
// event, and nothing that waits on I/O. It takes standInPubMu, never standInMu.
// dropped is false when no Stand-in with that id is active, or still refused it.
//
// The set write and the publish are one step under standInPubMu, so the events
// of two overlapping ops reach the bus in the order of their set writes.
func (m *Manager) dropStandIn(as *activeSession, id uuid.UUID, reason string, still func(wirenpc.StandIn) bool) (s wirenpc.StandIn, dropped bool) {
	key := id.String()
	as.standInPubMu.Lock()
	defer as.standInPubMu.Unlock()

	m.mu.Lock()
	s, dropped = as.standIns[key]
	if dropped && still != nil && !still(s) {
		dropped = false
	}
	if dropped {
		delete(as.standIns, key)
		as.standInDrops[key]++
		// A sticky /direct note must not outlive the Stand-in it was whispered to.
		// Only under a Stand-in that existed: the directive set is shared with the
		// Character NPCs, and a switch-off accepts any parsable id.
		delete(as.directives, key)
	}
	m.mu.Unlock()
	if !dropped {
		return wirenpc.StandIn{}, false
	}
	as.bus.Publish(voiceevent.StandInChanged{
		At: time.Now(), CharacterID: key, Name: s.Name, Active: false, Reason: reason,
	})
	return s, true
}

// withdrawStandInLocked steps back a Stand-in whose consent a switch-on found
// lapsed while its row is still there ([LiveSession.SetStandIn]). The caller
// holds as.standInMu. The drop and its event go first; only then the row delete
// and the notice.
func (m *Manager) withdrawStandInLocked(as *activeSession, id uuid.UUID) {
	s, dropped := m.dropStandIn(as, id, voiceevent.StandInReasonWithdrawn, nil)
	m.deleteStandInRow(as, id)
	if dropped {
		m.standInNotify(as, standin.NoticeOff(s.Name, voiceevent.StandInReasonWithdrawn))
	}
}

// deleteStandInRow removes one read-model row on its own short budget. A failure
// logs and marks the session for the reconcile watch, which retries it.
func (m *Manager) deleteStandInRow(as *activeSession, id uuid.UUID) {
	if m.standIns == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), standInWriteTimeout)
	defer cancel()
	if err := m.standIns.DeactivateSessionStandIn(ctx, as.sessionID, id); err != nil {
		m.log.Warn("delete stand-in row", "err", err, "voice_session", as.sessionID, "character", id)
		m.mu.Lock()
		as.standInStale = true
		m.mu.Unlock()
	}
}

// standInNotify posts a best-effort follow-up notice (step back, retraction).
func (m *Manager) standInNotify(as *activeSession, text string) {
	if m.standInNotice == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), standInNoticeTimeout)
	defer cancel()
	if err := m.standInNotice.NotifyChannel(ctx, as.tenantID, as.channelID, text); err != nil {
		m.log.Warn("post stand-in follow-up notice", "err", err, "voice_session", as.sessionID)
	}
}

// startStandInWatch runs the two things that end a Stand-in without the GM: the
// player speaking, and the store no longer holding its row. Both stop when the
// returned stop is called (the loop exited) or ctx is cancelled. A Manager with
// no Stand-in store gets a no-op stop — it can hold no Stand-in.
func (m *Manager) startStandInWatch(ctx context.Context, as *activeSession) (stop func()) {
	if m.standIns == nil {
		return func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	unsubscribe := voiceevent.On(as.bus, func(e voiceevent.STTFinal) { m.standInHeard(as, e) })
	go func() {
		defer unsubscribe()
		defer safego.Recover(ctx, safego.ComponentSession)
		t := time.NewTicker(m.standInReconcileEvery)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				m.reconcileStandIns(ctx, as)
			}
		}
	}()
	return cancel
}

// standInHeard steps a Stand-in back when the player it stands in for speaks:
// they are here after all. It runs on the STT publisher's goroutine, so it only
// reads the set ([Manager.standInsHeard]) and hands the work off.
func (m *Manager) standInHeard(as *activeSession, e voiceevent.STTFinal) {
	ids, heard := m.standInsHeard(as, e)
	for _, id := range ids {
		parsed, err := uuid.Parse(id)
		if err != nil {
			continue // unreachable: only parsed ids enter the set
		}
		safego.Go(as.ctx, safego.ComponentSession, func() {
			m.deactivateStandIn(as, parsed, voiceevent.StandInReasonPlayerSpoke, heard)
		})
	}
}

// standInsHeard decides which active Stand-ins the final e steps back, and
// returns the predicate that decided it — the deactivation re-asks it, so a
// Stand-in switched back on in the meantime is left alone.
//
// Two finals do not count. One whose speech ended before the Stand-in was
// switched on is a late transcript of the player saying goodbye. One with no
// word in it is noise the recogniser turned into punctuation.
func (m *Manager) standInsHeard(as *activeSession, e voiceevent.STTFinal) (ids []string, heard func(wirenpc.StandIn) bool) {
	if e.SpeakerID == "" || !hasWord(e.Text) {
		return nil, nil
	}
	spokeAt := e.SpeechEndAt
	if spokeAt.IsZero() {
		spokeAt = e.At
	}
	heard = func(s wirenpc.StandIn) bool {
		return s.DiscordUserID == e.SpeakerID && spokeAt.After(s.ActivatedAt)
	}
	m.mu.Lock()
	for id, s := range as.standIns {
		if heard(s) {
			ids = append(ids, id)
		}
	}
	m.mu.Unlock()
	sort.Strings(ids)
	return ids, heard
}

// hasWord reports whether text carries at least one letter or digit.
func hasWord(text string) bool {
	for _, r := range text {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return true
		}
	}
	return false
}

// reconcileStandIns brings the session's set in line with the store. A Stand-in
// whose row is gone was withdrawn and steps back. So does one whose consent no
// longer holds although its row is still there: GM-given consent stops counting
// the moment the player gets an account (ADR-0066), and nothing on that path
// touches the Stand-in rows — so the consent rule is re-read here, for the
// Stand-ins that are live. A row no Stand-in holds — the row of a lapsed consent,
// or the leftover of a failed delete — is removed. A failed read changes nothing
// at first: the Stand-in stays live until the next tick that can read. After
// standInMaxFailedReads passes in a row that could not read, every live
// Stand-in is withdrawn — consent that cannot be confirmed fails closed.
//
// Like a deactivation it runs in two halves. Finding a withdrawal and taking the
// Stand-in out of the roster needs no lock: it reads, then drops through
// [Manager.dropStandIn], so it does not queue behind the database and Discord
// round trips of another Stand-in op. Only the row deletes and the notices wait
// for as.standInMu — and while a pass waits there, the next one does not start.
//
// It reads only while the session holds a Stand-in or owes a delete, so a
// session that never used the feature costs no query.
func (m *Manager) reconcileStandIns(ctx context.Context, as *activeSession) {
	// The set BEFORE the rows are read. An activation writes its row before its
	// set entry and a deactivation deletes the row only after its drop, so a
	// Stand-in in this snapshot had a row — if the read finds none, it was taken
	// away.
	m.mu.Lock()
	stale := as.standInStale
	as.standInStale = false // a delete that fails from here on sets it again
	held := make(map[string]wirenpc.StandIn, len(as.standIns))
	for id, s := range as.standIns {
		held[id] = s
	}
	m.mu.Unlock()
	if len(held) == 0 && !stale {
		return
	}

	readCtx, cancel := context.WithTimeout(ctx, standInWriteTimeout)
	rows, err := m.standIns.SessionStandInIDs(readCtx, as.sessionID)
	cancel()
	if err != nil {
		if stale {
			m.mu.Lock()
			as.standInStale = true // still owed
			m.mu.Unlock()
		}
		if ctx.Err() == nil {
			m.log.Warn("reconcile stand-ins: read rows", "err", err, "voice_session", as.sessionID)
			m.standInReadFailed(as, held)
		}
		return
	}
	inStore := make(map[string]struct{}, len(rows))
	for _, id := range rows {
		inStore[id.String()] = struct{}{}
	}

	var gone, backed []uuid.UUID
	for id := range held {
		parsed, err := uuid.Parse(id)
		if err != nil {
			continue // unreachable: only parsed ids enter the set
		}
		if _, ok := inStore[id]; ok {
			backed = append(backed, parsed)
		} else {
			gone = append(gone, parsed)
		}
	}
	// Only the Stand-in that was read about steps back: one switched off and on
	// again since the snapshot has a row of its own that this pass never saw.
	var withdrawn []wirenpc.StandIn
	withdraw := func(id uuid.UUID) {
		was := held[id.String()]
		same := func(s wirenpc.StandIn) bool { return s.ActivatedAt.Equal(was.ActivatedAt) }
		if s, ok := m.dropStandIn(as, id, voiceevent.StandInReasonWithdrawn, same); ok {
			withdrawn = append(withdrawn, s)
		}
	}
	// The rows known gone first: they need no further read.
	for _, id := range gone {
		withdraw(id)
	}
	readFailed := false
	for _, id := range backed {
		lapsed, ok := m.standInConsentLapsed(ctx, as, id)
		if !ok {
			readFailed = true
			continue
		}
		if lapsed {
			withdraw(id)
		}
	}
	if readFailed && ctx.Err() == nil {
		m.standInReadFailed(as, held)
	} else if !readFailed {
		m.mu.Lock()
		as.standInFailedReads = 0
		m.mu.Unlock()
	}

	// The slow half is owed only for a Stand-in dropped above or a row nobody
	// held at the snapshot; a pass that found everything in order ends here.
	owed := len(withdrawn) > 0
	for id := range inStore {
		if _, ok := held[id]; !ok {
			owed = true
		}
	}
	if !owed {
		return
	}

	as.standInMu.Lock()
	defer as.standInMu.Unlock()
	// Under standInMu no activation is between its row and its set entry, so a
	// row read above that no Stand-in holds NOW is nobody's: the row of a consent
	// that lapsed above, of a failed delete, or of a deactivation whose own
	// delete is still queued (deleting it twice is harmless).
	m.mu.Lock()
	var unheld []uuid.UUID
	for _, id := range rows {
		if _, ok := as.standIns[id.String()]; !ok {
			unheld = append(unheld, id)
		}
	}
	m.mu.Unlock()
	for _, id := range unheld {
		m.deleteStandInRow(as, id)
	}
	for _, s := range withdrawn {
		m.standInNotify(as, standin.NoticeOff(s.Name, voiceevent.StandInReasonWithdrawn))
	}
}

// standInConsentLapsed reports whether the consent behind a live Stand-in is
// known to be gone: the Character no longer exists, or
// [storage.Character.StandInAllowed] is false. ok is false when the read
// failed: that is not a lapse by itself (see [Manager.standInReadFailed]).
func (m *Manager) standInConsentLapsed(ctx context.Context, as *activeSession, id uuid.UUID) (lapsed, ok bool) {
	readCtx, cancel := context.WithTimeout(ctx, standInWriteTimeout)
	defer cancel()
	c, err := m.standIns.GetCharacter(readCtx, as.campaignID, id)
	if errors.Is(err, storage.ErrNotFound) {
		return true, true
	}
	if err != nil {
		if ctx.Err() == nil {
			m.log.Warn("reconcile stand-ins: read character", "err", err, "voice_session", as.sessionID, "character", id)
		}
		return false, false
	}
	return !c.StandInAllowed(), true
}

// standInReadFailed counts a reconcile pass that could not read the consent
// behind the Stand-ins it held, and at standInMaxFailedReads in a row withdraws
// every one of them still live. Their rows stay: the next pass that can read
// removes them as rows no Stand-in holds.
func (m *Manager) standInReadFailed(as *activeSession, held map[string]wirenpc.StandIn) {
	m.mu.Lock()
	as.standInFailedReads++
	failed := as.standInFailedReads
	if failed >= standInMaxFailedReads {
		as.standInFailedReads = 0
		as.standInStale = true // the rows are owed a delete
	}
	m.mu.Unlock()
	if failed < standInMaxFailedReads || len(held) == 0 {
		return
	}
	m.log.Warn("reconcile stand-ins: consent unreadable, withdrawing", "voice_session", as.sessionID, "failed_reads", failed, "stand_ins", len(held))
	var withdrawn []wirenpc.StandIn
	for id, was := range held {
		parsed, err := uuid.Parse(id)
		if err != nil {
			continue
		}
		same := func(s wirenpc.StandIn) bool { return s.ActivatedAt.Equal(was.ActivatedAt) }
		if s, ok := m.dropStandIn(as, parsed, voiceevent.StandInReasonWithdrawn, same); ok {
			withdrawn = append(withdrawn, s)
		}
	}
	if len(withdrawn) == 0 {
		return
	}
	as.standInMu.Lock()
	defer as.standInMu.Unlock()
	for _, s := range withdrawn {
		m.standInNotify(as, standin.NoticeOff(s.Name, voiceevent.StandInReasonWithdrawn))
	}
}

// standInIDsLocked returns the active Stand-in Character ids as a sorted slice.
// Caller holds Manager.mu.
func standInIDsLocked(set map[string]wirenpc.StandIn) []string {
	if len(set) == 0 {
		return nil
	}
	ids := make([]string, 0, len(set))
	for id := range set {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}
