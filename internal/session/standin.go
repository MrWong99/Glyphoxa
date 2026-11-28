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
	// ErrStandInNoConsent: Stand-in Consent does not hold ([storage.Character.StandInAllowed]).
	ErrStandInNoConsent = errors.New("session: the player has not allowed a stand-in")
	// ErrStandInVoiceless: the GM has set no Stand-in voice on the Character.
	ErrStandInVoiceless = errors.New("session: the stand-in has no voice")
	// ErrStandInNoEntry: the Character has no wiki entry a Stand-in may read — it
	// is unlinked, or the entry is GM-private. One sentinel for both.
	ErrStandInNoEntry = errors.New("session: the character has no readable wiki entry")
	// ErrStandInNameCollision: the Character's name is an everyday word or already
	// the name or alias of an Agent or of another active Stand-in.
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
// consent. A second activation of a live Stand-in changes and announces nothing.
//
// Switching off always succeeds for a parsable id: the set, the event and the
// notice come first, and the row delete is retried by the reconcile watch if it
// fails.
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
	// Held to the end, so two Stand-in ops of this session never interleave. Mute
	// ops are not blocked: they serialize on pubMu.
	as.standInMu.Lock()
	defer as.standInMu.Unlock()

	id, err := uuid.Parse(characterID)
	if err != nil {
		return nil, ErrCharacterNotInCampaign
	}
	characterID = id.String() // the canonical form is the voice-plane id and the set key
	c, err := l.m.standIns.GetCharacter(ctx, as.campaignID, id)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, ErrCharacterNotInCampaign
	}
	if err != nil {
		return nil, fmt.Errorf("session: load character for stand-in: %w", err)
	}

	var (
		held   bool
		ids    []string
		others []wirenpc.StandIn
	)
	if err := l.revalidate(func() {
		_, held = as.standIns[characterID]
		ids = standInIDsLocked(as.standIns)
		for _, s := range as.standIns {
			others = append(others, s)
		}
	}); err != nil {
		return nil, err
	}
	if held {
		return ids, nil
	}

	if !c.StandInAllowed() {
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
	var taken []string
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
	err = l.m.standInNotice.NotifyChannel(noticeCtx, as.tenantID, as.channelID, standin.NoticeOn(c.Name))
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

	if err := l.revalidate(func() {
		as.standIns[characterID] = wirenpc.StandIn{
			CharacterID:   characterID,
			Name:          c.Name,
			Aliases:       kept,
			Voice:         voice,
			DiscordUserID: c.DiscordUserID,
			ActivatedAt:   time.Now(),
		}
		ids = standInIDsLocked(as.standIns)
	}); err != nil {
		// The session ended under the activation; its row must not outlive it.
		l.m.deleteStandInRow(as, id)
		return nil, err
	}
	// AFTER the set write: the roster re-reads the view on the event and ignores
	// the payload.
	as.bus.Publish(voiceevent.StandInChanged{
		At: time.Now(), CharacterID: characterID, Name: c.Name, Active: true, Reason: voiceevent.StandInReasonGM,
	})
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
// the player speaking, or the reconcile watch finding its row gone.
func (m *Manager) deactivateStandIn(as *activeSession, id uuid.UUID, reason string, still func(wirenpc.StandIn) bool) {
	as.standInMu.Lock()
	defer as.standInMu.Unlock()
	m.deactivateStandInLocked(as, id, reason, still)
}

// deactivateStandInLocked does the work of [Manager.deactivateStandIn]; the
// caller holds as.standInMu. still, when non-nil, is asked under Manager.mu
// whether the Stand-in found is the one the caller meant — a deactivation
// decided earlier must not take down a Stand-in that was switched back on since.
//
// The set and the event go first: the roster drop and the floor cut never wait
// on the database or on Discord.
func (m *Manager) deactivateStandInLocked(as *activeSession, id uuid.UUID, reason string, still func(wirenpc.StandIn) bool) {
	key := id.String()
	m.mu.Lock()
	s, existed := as.standIns[key]
	if existed && still != nil && !still(s) {
		m.mu.Unlock()
		return
	}
	delete(as.standIns, key)
	// A sticky /direct note must not outlive the Stand-in it was whispered to.
	delete(as.directives, key)
	m.mu.Unlock()

	if existed {
		as.bus.Publish(voiceevent.StandInChanged{
			At: time.Now(), CharacterID: key, Name: s.Name, Active: false, Reason: reason,
		})
	}
	// ALWAYS re-issue the delete, held or not: it heals a row an earlier failed
	// delete left behind. A withdrawal is the one case where the row is known gone.
	if reason != voiceevent.StandInReasonWithdrawn {
		m.deleteStandInRow(as, id)
	}
	if existed {
		m.standInNotify(as, standin.NoticeOff(s.Name, reason))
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
// reads the set and hands the work off.
//
// Two finals do not count. One whose speech ended before the Stand-in was
// switched on is a late transcript of the player saying goodbye. One with no
// word in it is noise the recogniser turned into punctuation.
func (m *Manager) standInHeard(as *activeSession, e voiceevent.STTFinal) {
	if e.SpeakerID == "" || !hasWord(e.Text) {
		return
	}
	spokeAt := e.SpeechEndAt
	if spokeAt.IsZero() {
		spokeAt = e.At
	}
	heard := func(s wirenpc.StandIn) bool {
		return s.DiscordUserID == e.SpeakerID && spokeAt.After(s.ActivatedAt)
	}
	var ids []string
	m.mu.Lock()
	for id, s := range as.standIns {
		if heard(s) {
			ids = append(ids, id)
		}
	}
	m.mu.Unlock()
	for _, id := range ids {
		parsed, err := uuid.Parse(id)
		if err != nil {
			continue // unreachable: only parsed ids enter the set
		}
		go m.deactivateStandIn(as, parsed, voiceevent.StandInReasonPlayerSpoke, heard)
	}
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

// reconcileStandIns brings the session's set in line with its rows. A Stand-in
// whose row is gone was withdrawn and steps back; a row no Stand-in holds is the
// leftover of a failed delete and is removed. A failed read changes nothing —
// the Stand-in stays live until the next tick that can read.
//
// It reads only while the session holds a Stand-in or owes a delete, so a
// session that never used the feature costs no query.
func (m *Manager) reconcileStandIns(ctx context.Context, as *activeSession) {
	m.mu.Lock()
	idle := len(as.standIns) == 0 && !as.standInStale
	m.mu.Unlock()
	if idle {
		return
	}

	as.standInMu.Lock()
	defer as.standInMu.Unlock()

	readCtx, cancel := context.WithTimeout(ctx, standInWriteTimeout)
	rows, err := m.standIns.SessionStandInIDs(readCtx, as.sessionID)
	cancel()
	if err != nil {
		if ctx.Err() == nil {
			m.log.Warn("reconcile stand-ins: read rows", "err", err, "voice_session", as.sessionID)
		}
		return
	}
	inStore := make(map[string]struct{}, len(rows))
	for _, id := range rows {
		inStore[id.String()] = struct{}{}
	}

	m.mu.Lock()
	as.standInStale = false // the deletes below set it again if they fail
	held := make(map[string]struct{}, len(as.standIns))
	for id := range as.standIns {
		held[id] = struct{}{}
	}
	m.mu.Unlock()

	for id := range held {
		if _, ok := inStore[id]; ok {
			continue
		}
		if parsed, err := uuid.Parse(id); err == nil {
			m.deactivateStandInLocked(as, parsed, voiceevent.StandInReasonWithdrawn, nil)
		}
	}
	for _, id := range rows {
		if _, ok := held[id.String()]; !ok {
			m.deleteStandInRow(as, id)
		}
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
