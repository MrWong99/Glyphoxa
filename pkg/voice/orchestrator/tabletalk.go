package orchestrator

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

// TableLineKind says who a [TableLine] came from.
type TableLineKind uint8

const (
	// TableLineHuman is one non-empty [voiceevent.STTFinal]: a person at the
	// table spoke, whoever (if anyone) it was addressed to.
	TableLineHuman TableLineKind = iota + 1
	// TableLineAgent is the delivered sentences of ONE Agent or Stand-in turn —
	// a routed reply or a GM /say — coalesced into one line.
	TableLineAgent
)

// TableLine is one entry of [TableTalk]: what one speaker said aloud.
type TableLine struct {
	Kind TableLineKind
	// At is the line's first moment: the STTFinal's At, or the first FirstAudio's
	// At of an Agent turn; the ring's clock when the event carried none.
	At time.Time
	// TurnID is the STTFinal's TurnID (Human) or the speaking turn's (Agent).
	TurnID string
	// SpeakerID is the Speaker Lane of a Human line; "" = the unattributed lane.
	// Empty on Agent lines.
	SpeakerID string
	// Speaker is the Agent or Stand-in that spoke an Agent line (AgentID,
	// AgentRole, Name); zero on Human lines.
	Speaker voiceevent.AddressTarget
	// Text is the raw text: an Agent line keeps its audio tags, the reader strips
	// them.
	Text string
}

// TableTalkConfig bounds a [TableTalk] ring. The zero value is the default.
type TableTalkConfig struct {
	// MaxLines caps the stored lines; <= 0 means [DefaultTableTalkLines].
	MaxLines int
	// MaxAge drops a line whose last update is older; 0 means
	// [DefaultTableTalkAge], < 0 means no age bound.
	MaxAge time.Duration
	// Now is the ring's clock; nil means time.Now.
	Now func() time.Time
}

const (
	// DefaultTableTalkLines is the default line cap of a [TableTalk] ring.
	DefaultTableTalkLines = 32
	// DefaultTableTalkAge is the default age bound of a [TableTalk] ring.
	DefaultTableTalkAge = 5 * time.Minute
)

// TableTalk is the session-lived, bounded, delivered-only record of what the
// room heard (CONTEXT.md "Table Talk", ADR-0059): every non-empty human final,
// and every Agent or Stand-in sentence once its first audio reached the
// playback pump (ADR-0012). It is a [Reactor]; it keeps its lines across
// unbind/rebind so one ring can outlive the per-cycle conversations of one
// Voice Session. Safe for concurrent use.
type TableTalk struct {
	maxLines int
	maxAge   time.Duration
	now      func() time.Time

	mu    sync.Mutex
	lines []*talkEntry // oldest first

	// turns is the per-turn fold state of Agent turns, keyed by TurnID; order is
	// its insertion order, evicted FIFO past [tableTalkTurnsCap].
	turns map[string]*talkTurn
	order []string
}

// tableTalkTurnsCap bounds the per-turn fold state (the address detector's
// routedTurns precedent): the oldest turn's state is evicted first.
const tableTalkTurnsCap = 32

// tableTalkStoreRunes bounds one stored line; past it the line keeps its TAIL
// (the newest words). The reader applies its own, tighter prompt bounds.
const tableTalkStoreRunes = 2000

// tailRunes returns the last n runes of s.
func tailRunes(s string, n int) string {
	if len(s) <= n { // byte length bounds rune count
		return s
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[len(r)-n:])
}

// talkTurn is one Agent turn's fold state, mirroring the Transcript Chunker's
// (internal/transcript/chunker.go): sentences invoked but not yet heard wait in
// pending, FIFO; each FirstAudio moves the head onto the turn's line.
type talkTurn struct {
	target  voiceevent.AddressTarget
	entry   *talkEntry // the turn's live line; nil until its first delivered sentence
	pending []string
	ended   bool
	// lastCommitted is the sentence the latest FirstAudio committed — the one a
	// mid-stream TTSStreamFailed retracts.
	lastCommitted string
}

// talkEntry is one stored line plus the moment it last changed.
type talkEntry struct {
	line TableLine
	last time.Time
	// gone marks a line no longer stored (evicted, aged out, forgotten): a turn
	// still holding it opens a fresh line on its next delivered sentence.
	gone bool
}

// NewTableTalk builds an empty ring bounded by cfg.
func NewTableTalk(cfg TableTalkConfig) *TableTalk {
	t := &TableTalk{maxLines: cfg.MaxLines, maxAge: cfg.MaxAge, now: cfg.Now}
	if t.maxLines <= 0 {
		t.maxLines = DefaultTableTalkLines
	}
	if t.maxAge == 0 {
		t.maxAge = DefaultTableTalkAge
	}
	if t.now == nil {
		t.now = time.Now
	}
	return t
}

// Bind subscribes the ring to bus and returns the unsubscribe func. ctx is
// ignored. The ring's lines survive the unsubscribe, so it may be bound again
// to the next cycle's bus. It implements [Reactor]; bus must be non-nil.
func (t *TableTalk) Bind(_ context.Context, bus *voiceevent.Bus) (cancel func()) {
	if bus == nil {
		panic("orchestrator.TableTalk.Bind: bus must not be nil")
	}
	return bus.Subscribe(t.fold)
}

// fold applies one bus event to the ring.
func (t *TableTalk) fold(e voiceevent.Event) {
	t.mu.Lock()
	defer t.mu.Unlock()
	switch ev := e.(type) {
	case voiceevent.STTFinal:
		if strings.TrimSpace(ev.Text) == "" {
			return
		}
		t.appendLocked(TableLine{Kind: TableLineHuman, At: ev.At, TurnID: ev.TurnID, SpeakerID: ev.SpeakerID, Text: ev.Text})
	case voiceevent.AddressRouted:
		t.turnLocked(ev.TurnID).target = ev.Target
	case voiceevent.SpeakRequested:
		t.turnLocked(ev.TurnID).target = ev.Target
	case voiceevent.TTSInvoked:
		tr := t.turnLocked(ev.TurnID)
		if tr.ended {
			return // announced after its turn ended: never heard
		}
		tr.pending = append(tr.pending, ev.Sentence)
	case voiceevent.FirstAudio:
		t.commitLocked(ev)
	case voiceevent.TTSStreamFailed:
		t.abortLocked(ev.TurnID)
	case voiceevent.TurnEnded:
		// An unaddressed utterance never opened an Agent turn (#748); leave
		// the table-talk ring untouched (no wasted turn slots).
		if ev.Reason == voiceevent.TurnEndUnaddressed {
			return
		}
		tr := t.turnLocked(ev.TurnID)
		tr.ended = true
		switch ev.Reason {
		case voiceevent.TurnEndBarge, voiceevent.TurnEndSuperseded, voiceevent.TurnEndMute, voiceevent.TurnEndCancelled:
			// A cut: what was still queued was never heard. Any other end keeps
			// pending for a first audio that lands after TurnEnded.
			tr.pending = nil
		}
	}
}

// turnLocked returns the fold state of turn id, creating it (and evicting the
// oldest past the cap) when absent.
func (t *TableTalk) turnLocked(id string) *talkTurn {
	if tr, ok := t.turns[id]; ok {
		return tr
	}
	if t.turns == nil {
		t.turns = map[string]*talkTurn{}
	}
	if len(t.order) >= tableTalkTurnsCap {
		delete(t.turns, t.order[0])
		t.order = t.order[1:]
	}
	tr := &talkTurn{}
	t.turns[id] = tr
	t.order = append(t.order, id)
	return tr
}

// commitLocked moves the head pending sentence of the FirstAudio's turn onto
// that turn's line — the sentence was heard.
func (t *TableTalk) commitLocked(ev voiceevent.FirstAudio) {
	tr, ok := t.turns[ev.TurnID]
	if !ok || len(tr.pending) == 0 {
		return
	}
	s := tr.pending[0]
	tr.pending = tr.pending[1:]
	tr.lastCommitted = s
	if tr.entry != nil && !tr.entry.gone {
		tr.entry.line.Text = tailRunes(tr.entry.line.Text+" "+s, tableTalkStoreRunes)
		tr.entry.last = t.now()
		return
	}
	tr.entry = t.appendLocked(TableLine{Kind: TableLineAgent, At: ev.At, TurnID: ev.TurnID, Speaker: tr.target, Text: s})
}

// appendLocked stores l as the newest line.
func (t *TableTalk) appendLocked(l TableLine) *talkEntry {
	now := t.now()
	if l.At.IsZero() {
		l.At = now
	}
	l.Text = tailRunes(l.Text, tableTalkStoreRunes)
	en := &talkEntry{line: l, last: now}
	t.lines = append(t.lines, en)
	for len(t.lines) > t.maxLines {
		t.lines[0].gone = true
		t.lines[0] = nil
		t.lines = t.lines[1:]
	}
	return en
}

// Recent returns value copies of the stored lines, oldest first. A line whose
// last update is older than the ring's MaxAge is dropped first. A nil ring
// recalls nothing.
func (t *TableTalk) Recent() []TableLine {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pruneLocked()
	out := make([]TableLine, 0, len(t.lines))
	for _, en := range t.lines {
		out = append(out, en.line)
	}
	return out
}

// abortLocked handles a failed sentence of turn id (Chunker abortSentence):
// it is the turn's most recently announced one, so a non-empty queue loses its
// TAIL; otherwise the sentence was already committed at its first audio and the
// room heard at most a fragment of it, so it is retracted from the line.
func (t *TableTalk) abortLocked(id string) {
	tr, ok := t.turns[id]
	if !ok || tr.ended {
		return
	}
	if n := len(tr.pending); n > 0 {
		tr.pending = tr.pending[:n-1]
		return
	}
	s := tr.lastCommitted
	tr.lastCommitted = ""
	if s == "" || tr.entry == nil || tr.entry.gone {
		return
	}
	switch text := tr.entry.line.Text; {
	case text == s:
		t.removeLocked(tr.entry)
		tr.entry = nil
	case strings.HasSuffix(text, " "+s):
		tr.entry.line.Text = strings.TrimSuffix(text, " "+s)
	}
}

// removeLocked drops en from the stored lines.
func (t *TableTalk) removeLocked(en *talkEntry) {
	for i, cur := range t.lines {
		if cur == en {
			en.gone = true
			t.lines = append(t.lines[:i], t.lines[i+1:]...)
			return
		}
	}
}

// pruneLocked drops every line whose last update is older than maxAge. A
// growing Agent line is bumped on each sentence, so lines are not ordered by
// age and every line is checked.
func (t *TableTalk) pruneLocked() {
	if t.maxAge < 0 {
		return
	}
	now := t.now()
	kept := t.lines[:0]
	for _, en := range t.lines {
		if now.Sub(en.last) > t.maxAge {
			en.gone = true
			continue
		}
		kept = append(kept, en)
	}
	clear(t.lines[len(kept):])
	t.lines = kept
}

// Forget drops every stored line — the reader saw the ring poison a turn (a
// provider refusal). A turn still speaking opens a fresh line with its next
// delivered sentence. A nil ring has nothing to forget.
func (t *TableTalk) Forget() {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, en := range t.lines {
		en.gone = true
	}
	t.lines = nil
}
