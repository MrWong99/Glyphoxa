// Package transcript is the SSE relay (ADR-0014 Hop-B): it bridges the
// in-process voiceevent.Bus to the browser's live Session screen. It subscribes
// to the bus ONCE at startup, projects the voice pipeline's events into
// human-readable transcript lines (ADR-0020 taxonomy; humans attributed to their
// Speaker Lane via SpeakerID since ADR-0050, resolved to Character/GM names by
// #281), keeps a per-session ~500-event ring buffer for Last-Event-ID replay,
// and serves two endpoints: a Server-Sent-Events live tail and a JSON snapshot.
//
// There is no DB write here: line persistence is issue #74. Display state is
// per-session (#487): each stamped event folds into the buffer keyed by its
// origin SessionID, so concurrent sessions never share a ring; a session's
// buffer starts on its first folded event and is torn down on its Finalize.
package transcript

import (
	"context"
	"encoding/json"
	"log/slog"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/busproject"
	"github.com/MrWong99/Glyphoxa/internal/speaker"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

const (
	// ringCap bounds the per-session replay buffer (ADR-0014: ~500 events). A
	// reconnecting browser replays the frames after its Last-Event-ID; older
	// frames are dropped, so a very stale reconnect re-syncs from the snapshot.
	ringCap = 500
	// subBuffer sizes each live subscriber's channel. It MUST be <= ringCap so the
	// replay is lossless across a lagged drop: when a stalled reader's channel
	// overflows (subBuffer unsent frames) and is dropped, every frame it missed is
	// still within the ring's last ringCap, so its EventSource reconnect replays
	// them from Last-Event-ID with no gap. A reader keeping any reasonable pace
	// never overflows; an unbounded gap re-syncs from the snapshot.
	subBuffer = 256

	// listenLabel is the typing label while a session is live but no Agent is
	// mid-reply (the design's "Listening to the table…").
	listenLabel = "Listening to the table…"
)

// Kind classifies a transcript line's speaker. Humans resolve to player or gm from
// their Speaker Lane's SpeakerID (#281, ADR-0050 as amended by ADR-0055): a GM
// snowflake (tenant-bound operator or env-allowlisted, per the GMChecker) lands
// in the gm lane, everyone else in player; an unattributed or resolver-off line
// stays in the anonymous player lane. Agent replies map to npc/butler; a
// Stand-in's reply (ADR-0066) — an AI voice for an absent Player's Character,
// not an Agent — gets its own Kind, so the line can carry the bare Character
// name and still never read as the player's own speech.
type Kind string

const (
	KindGM      Kind = "gm"
	KindPlayer  Kind = "player"
	KindNPC     Kind = "npc"
	KindButler  Kind = "butler"
	KindStandIn Kind = "standin"
)

// kindFor maps a speaker role to its transcript Kind. role is the
// AddressTarget.AgentRole ("butler"/"character") for an Agent reply, "standin"
// for a Stand-in's (ADR-0066), or one of
// the human pseudo-roles "gm"/"player" for human STT. Human lines derive their
// Kind directly in resolveHuman (#281); this helper serves the Agent-reply path
// and still maps an explicit "gm"/"player" input for completeness.
func kindFor(role string) Kind {
	switch role {
	case "butler":
		return KindButler
	case voiceevent.AgentRoleStandIn:
		return KindStandIn
	case "gm":
		return KindGM
	case "player":
		return KindPlayer
	default: // "character" and any other Agent role
		return KindNPC
	}
}

// tagFor is the tiny uppercase pill the SPA renders beside an Agent's or
// Stand-in's name — none for a human line.
func tagFor(k Kind) string {
	switch k {
	case KindButler:
		return "Butler"
	case KindNPC:
		return "NPC"
	case KindStandIn:
		return "Stand-in"
	default:
		return ""
	}
}

// Line is one rendered transcript line. ID is stable so the SPA upserts a turn's
// coalescing Agent reply in place; ts is the line's instant (RFC3339 on the
// wire).
type Line struct {
	ID   string    `json:"id"`
	Who  string    `json:"who"`
	Tag  string    `json:"tag,omitempty"`
	Kind Kind      `json:"kind"`
	TS   time.Time `json:"ts"`
	Text string    `json:"text"`
	// SpeakerID is the Discord snowflake of the human who spoke this Line (#278,
	// ADR-0050), threaded from STTFinal for persistence + attribution (#281). Empty
	// for an unattributed utterance or an Agent reply; the omitempty keeps the
	// live-view wire byte-identical for the anonymous path. Who/Kind are resolved
	// from this snowflake at persist time (#281) — a display snapshot, never
	// re-resolved on replay.
	SpeakerID string `json:"speaker_id,omitempty"`
}

// Typing states (#695): what the indicator MEANS, as a stable code the web
// console translates. The English Label stays beside it as the fallback for a
// client that predates the field.
const (
	// TypingListening is a live session with no Agent mid-reply.
	TypingListening = "listening"
	// TypingSpeaking is an Agent mid-reply; Typing.Who names it.
	TypingSpeaking = "speaking"
)

// Typing is the "is speaking" / "listening" indicator the SPA renders as the
// blinking dots + label. Derived server-side so it is unit-testable (ADR-0019).
//
// State and Who are the structured form of Label (#695): the web console
// renders "Listening to the table" / "{who} is speaking" in the GM's display
// language from them, and falls back to Label when they are absent. Both are
// empty on the inactive (idle) value, so its wire bytes are unchanged. Who is
// the speaking Agent's display name — data, never translated.
type Typing struct {
	Active bool   `json:"active"`
	Label  string `json:"label"`
	State  string `json:"state,omitempty"`
	Who    string `json:"who,omitempty"`
}

// status is the payload of a "status" frame and the status half of a snapshot:
// the live/idle session state plus the typing indicator.
type status struct {
	Status string `json:"status"` // "live" | "idle"
	Typing Typing `json:"typing"`
}

// muteFrame is the payload of a "mute" SSE frame (#211): one Agent's mute state
// flipped, so the web Voice panel patches that row without a reload. Deliberately
// minimal — the authoritative current set is GetSession.muted_agent_ids.
type muteFrame struct {
	AgentID string `json:"agent_id"`
	Muted   bool   `json:"muted"`
}

// standinFrame is the payload of a "standin" SSE frame (ADR-0066): one Stand-in
// was activated or deactivated, so the web Voice panel patches that Character's
// row without a reload. Reason is a voiceevent.StandInReason* value. Like the
// mute frame it is a delta — the authoritative current set is
// GetSession.standin_character_ids.
type standinFrame struct {
	CharacterID string `json:"character_id"`
	Name        string `json:"name"`
	Active      bool   `json:"active"`
	Reason      string `json:"reason"`
}

// sceneFrame is the payload of a "scene" SSE frame (ADR-0072): the Scene the
// live session is switched to ("" scene_id when it ended), the Character NPCs
// present and the ones off scene. The web codes against exactly these keys;
// the lists are always arrays, never null.
type sceneFrame struct {
	SceneID          string   `json:"scene_id"`
	Name             string   `json:"name"`
	AgentIDs         []string `json:"agent_ids"`
	OffSceneAgentIDs []string `json:"off_scene_agent_ids"`
	HasBackdrop      bool     `json:"has_backdrop"`
	BackdropRev      string   `json:"backdrop_rev"`
}

func newSceneFrame(ev voiceevent.SceneChanged) sceneFrame {
	f := sceneFrame{
		SceneID:          ev.SceneID,
		Name:             ev.Name,
		AgentIDs:         ev.AgentIDs,
		OffSceneAgentIDs: ev.OffAgentIDs,
		HasBackdrop:      ev.HasBackdrop,
		BackdropRev:      ev.BackdropRev,
	}
	if f.AgentIDs == nil {
		f.AgentIDs = []string{}
	}
	if f.OffSceneAgentIDs == nil {
		f.OffSceneAgentIDs = []string{}
	}
	return f
}

// spendcapFrame is the payload of a "spendcap" SSE frame (#130): the session's
// estimated spend crossed a cap, so the Session screen renders the spend-cap-reached
// state without a reload. Deliberately minimal (which cap) — the authoritative
// current state + estimated spend is GetSession (spend_cap_state / estimated_spend_usd).
type spendcapFrame struct {
	Level string `json:"level"`
}

// connectionFrame is the payload of a "connection" SSE frame (#123): the Voice
// Session's gateway connection state (connecting/connected/failed) and, on a fatal
// failure, the readable reason. The Session screen flips its badge from this live;
// the terminal reload truth for a failed session is GetSession (status + end_reason).
type connectionFrame struct {
	State  string `json:"state"`
	Detail string `json:"detail,omitempty"`
}

// recordingFrame is the payload of a "recording" SSE frame: the live Voice
// Session's audio recording started or stopped, so the GM Session screen flips
// its recording badge and button without a reload. StartedAt is RFC3339 when
// Active is true and omitted when Active is false. The reload truth is
// GetSession.active_recording.
type recordingFrame struct {
	RecordingID string `json:"recording_id"`
	Active      bool   `json:"active"`
	StartedAt   string `json:"started_at,omitempty"`
}

// View is the snapshot the JSON endpoint returns and the unit tests assert on:
// the current coalesced lines plus the derived status/typing and the live
// connection state (#123).
type View struct {
	Lines  []Line `json:"lines"`
	Status string `json:"status"`
	Typing Typing `json:"typing"`
	// Connection is the latest gateway connection state (connecting/connected/
	// failed) for the live session, "" before the first transition. It is the
	// live reload truth for a mid-session reconnect; a terminal failed session
	// reads its truth from GetSession instead.
	Connection string `json:"connection,omitempty"`
}

// Frame is one buffered SSE frame. Seq is the monotonic `id:` field a browser
// echoes back as Last-Event-ID; Event is the `event:` name; Data is the JSON
// `data:` payload (a Line or a status).
type Frame struct {
	Seq   uint64
	Event string
	Data  []byte
}

// Sessions is the narrow read the relay needs (#487): resolve a stamped event's
// SessionID to its full Voice Session, so each event folds into the right
// session's state under concurrency. *session.Registry satisfies it via Resolve;
// tests fake it. It replaces the old single-active Snapshot() seam.
type Sessions interface {
	Resolve(sessionID uuid.UUID) (storage.VoiceSession, bool)
}

// SpeakerResolver resolves a Speaker Lane snowflake to a display name + GM flag
// for the live projection (#281). *speaker.Resolver satisfies it. Warm is the
// non-blocking async fill the relay calls on VADSpeechStart (~1.7s before STTFinal,
// so the name is cached by lookup time); Lookup is the cache-only read the
// synchronous STTFinal branch uses — it NEVER blocks (the bus callback must not).
// nil disables resolution, keeping the anonymous "Player / DM" lane byte-identical.
type SpeakerResolver interface {
	Warm(campaignID uuid.UUID, speakerID string)
	Lookup(campaignID uuid.UUID, speakerID string) speaker.Resolution
}

// LineStore is the narrow persistence surface the relay needs (#74, ADR-0040):
// an incremental UPSERT of each projected Line, the delete that reconciles a
// never-delivered line back out (#437), a list for replay-on-reload, and the
// authoritative count for the Stop summary. *storage.Store satisfies it; tests
// fake it. nil disables persistence (the live-only relay, e.g. unit tests).
type LineStore interface {
	UpsertTranscriptLine(ctx context.Context, l storage.TranscriptLine) error
	DeleteTranscriptLine(ctx context.Context, sessionID uuid.UUID, lineID string) error
	ListTranscriptLines(ctx context.Context, sessionID uuid.UUID) ([]storage.TranscriptLine, error)
	CountTranscriptLines(ctx context.Context, sessionID uuid.UUID) (int, error)
}

// turn holds the per-turn coalescing state: the routed target and the Agent's
// reply line whose text accumulates across the turn's TTSInvoked sentences.
// ended marks a finalized turn (TurnEnded seen) so a late TTSInvoked — which a
// barge can deliver AFTER the end — does not recreate the entry with a zero
// target and clobber the completed coalesced reply. deliveredN counts sentences
// that were delivered (FirstAudio) and not retracted by a TTSStreamFailed (#436)
// — the #437 reconcile predicate at turn end is deliveredN == 0, ADR-0012's
// delivered definition.
//
// awaiting is the FIFO of dispatched sentences (their text) still waiting for
// their FirstAudio. The line shows them optimistically (ADR-0040's
// display-at-TTSInvoked latency contract); a sentence leaves the queue when its
// FirstAudio arrives (head first — FirstAudio pairs FIFO within a turn) or when a
// TTSStreamFailed says it failed (always the TAIL: the failure of sentence k is
// published before sentence k+1 is announced). The ordering this relies on:
//   - a start-error or stream failure of a sentence is ALWAYS announced
//     (TTSStreamFailed) after that sentence's TTSInvoked and before the next
//     one's (orchestrator TTS stage / pipelined turn);
//   - a FirstAudio can arrive LATE — after the next sentence's TTSInvoked, or
//     after the turn's TurnEnded{completed}: on pipelined sentences 2..N it comes
//     from the wire's sender goroutine (wire/firstaudio.go), not inline.
//
// So a sentence still awaiting at a non-cut end is stripped from the line
// (O9/#641) but kept in stripped: a FirstAudio arriving after the end restores
// it. A zero-chunk synthesis is signalled since #690 (tts.ErrNoAudio), and a
// sentence whose chunks the pump drained without writing to the wire is
// signalled since #761 (tts.ErrPlaybackFailed, with FirstAudio owned by the
// wire's firstAudioSource so no phantom FirstAudio fires).
type turn struct {
	target     voiceevent.AddressTarget
	line       *Line
	ended      bool
	awaiting   []string
	stripped   []string
	deliveredN int
}

// sessionState is one live Voice Session's projection + replay state (#487):
// its coalesced lines, the ~500-frame replay ring, the derived typing indicator,
// the latest gateway connection state, and the two monotonic sequence counters.
// Keyed by session id in Relay.states, created by startSession and torn down by
// finishSession, so concurrent sessions never share a buffer.
type sessionState struct {
	buf        frameRing
	lines      []Line
	typing     Typing
	connection string // latest gateway connection state (#123); "" until the first transition
	nextSeq    uint64
	humanSeq   uint64
	// unconfirmed holds the line ids of Agent replies persisted optimistically at
	// TTSInvoked whose turn has not yet delivered a single sentence (#437): the
	// reconcile set. A line leaves it on the turn's first FirstAudio (delivered —
	// it stays persisted) or is RETRACTED from the store when its turn ends, or
	// when the session finalizes, still having delivered nothing.
	unconfirmed map[string]struct{}
	// pendingTurns holds the turns with dispatched sentences still awaiting their
	// FirstAudio, so the Finalize sweep can drop an awaiting tail no terminal event
	// ever resolved (O9/#641) — the scaffold's turn map has no iterator.
	pendingTurns map[*turn]struct{}
}

// Relay projects bus events into transcript lines and serves them over SSE +
// JSON. Safe for concurrent use: the bus callback, the HTTP handlers and View
// all take the same lock — r.mu, shared with the busproject scaffold that owns
// the subscription, the per-session attribution, and the turn map (#447/#487).
type Relay struct {
	store    LineStore       // persists projected lines (#74); nil disables persistence
	resolver SpeakerResolver // resolves SpeakerID → name/GM (#281); nil = anonymous lane
	scope    TenantScope     // tenant-ownership gate for the HTTP mounts (#439); nil = unscoped
	// campaignScope is the Campaign Guest ownership gate (ADR-0065); nil = a
	// guest is served nothing.
	campaignScope CampaignScope
	metrics       SSEMetrics // SSE lag/subscriber observability (#612); never nil after NewRelay
	log           *slog.Logger

	// proj is the shared projection scaffold (#447/#487): it attributes every
	// stamped bus event to its Voice Session under r.mu, creates/tears down each
	// session via startSession/finishSession, and owns the per-session turn map.
	// The relay keeps only its fold rules and per-session display state.
	proj *busproject.Projection[turn]

	mu sync.Mutex
	// states holds one sessionState per live Voice Session (#487), keyed by
	// session id string. A session's entry exists between its first folded event
	// (startSession) and its finalize (finishSession) — the "live" predicate the
	// HTTP reads use.
	states map[string]*sessionState
	subs   map[*subscriber]struct{}

	// queue is the non-blocking write queue draining into the single writer
	// goroutine (#74): emitLine tees each Line in here under r.mu, the bus
	// contract forbids blocking so the send drops on overflow, and Finalize
	// sends a flush barrier. nil when persistence is disabled (store == nil).
	queue *busproject.Queue[*lineOp]

	// writeTimeout bounds each SSE frame write/flush (#148 Defect B): a client
	// that stops reading makes the blocked write fail instead of parking the
	// handler forever. Defaults to defaultWriteTimeout; tests shrink it.
	writeTimeout time.Duration

	// closing is closed by CloseStreams when the process begins its graceful
	// shutdown: every open SSE tail returns so the connections go idle and the
	// web tier's drain completes promptly (issue #138) — an SSE stream never
	// goes idle on its own and would otherwise stall shutdown for the full
	// grace period, only to be abandoned (not closed) at its expiry.
	closing   chan struct{}
	closeOnce sync.Once
}

// NewRelay subscribes to the process bus once and returns a Relay ready to serve.
// The subscription lives for the process: every session's events reach this one
// bus (each stamped with its origin SessionID via voiceevent.Forward, #487), so
// the relay projects any number of concurrent sessions without re-subscribing.
func NewRelay(bus *voiceevent.Bus, sessions Sessions, store LineStore, log *slog.Logger) *Relay {
	if log == nil {
		log = slog.Default()
	}
	r := &Relay{
		store:        store,
		log:          log,
		states:       map[string]*sessionState{},
		subs:         map[*subscriber]struct{}{},
		writeTimeout: defaultWriteTimeout,
		metrics:      discardSSEMetrics{},
		closing:      make(chan struct{}),
	}
	// One writer goroutine for the process drains the queue (#74). Only started
	// when persistence is enabled, so the live-only relay keeps its behaviour and
	// unit tests with a nil store spawn nothing.
	if store != nil {
		r.queue = busproject.NewQueue(persistQueue, r.writeLine)
	}
	r.proj = busproject.New[turn](sessions, &r.mu, log, busproject.Hooks{
		Fold:          r.fold,
		StartSession:  r.startSession,
		FinishSession: r.finishSession,
	})
	r.proj.Subscribe(bus)
	return r
}

// SetResolver wires the speaker resolver (#281) after construction, so the many
// existing NewRelay call sites stay byte-identical (nil resolver = anonymous lane).
// Called once at boot before the relay serves any event; guarded by r.mu so it is
// safe against the subscribed bus callback.
func (r *Relay) SetResolver(res SpeakerResolver) {
	r.mu.Lock()
	r.resolver = res
	r.mu.Unlock()
}

// SSEMetrics observes the live-transcript SSE fan-out (#612, ADR-0032): how
// many browsers are tailing, and how often one falls far enough behind that the
// relay drops it and forces an EventSource reconnect (ADR-0014's designed
// degradation — counted, not changed). Process-level, no labels: a session id is
// NEVER a label. Implementations MUST NOT block: both methods are called under
// r.mu, on the bus-delivery path.
type SSEMetrics interface {
	// TranscriptSSELagged counts one subscriber dropped for lagging. Called at
	// most once per subscriber lifetime.
	TranscriptSSELagged()
	// SetTranscriptSSESubscribers publishes the live subscriber count. Always
	// Set-from-COUNT, never Inc/Dec, so the gauge cannot drift.
	SetTranscriptSSESubscribers(n int)
}

// discardSSEMetrics is the do-nothing default, so an unwired relay (voice
// standalone, unit tests) needs no nil check on the hot fan-out path.
type discardSSEMetrics struct{}

func (discardSSEMetrics) TranscriptSSELagged()            {}
func (discardSSEMetrics) SetTranscriptSSESubscribers(int) {}

// SetMetrics wires the SSE observability sink (#612) after construction,
// mirroring SetResolver so NewRelay call sites stay byte-identical. A nil sink —
// including a TYPED nil, e.g. a (*observe.PrometheusRecorder)(nil) from a mode
// that built no recorder, which is a non-nil interface value and would panic on
// the first attach — restores the discard default. Called once at boot before
// the relay serves any connection; guarded by r.mu so it is safe against the
// subscribed bus callback.
func (r *Relay) SetMetrics(m SSEMetrics) {
	if isNilSink(m) {
		m = discardSSEMetrics{}
	}
	r.mu.Lock()
	r.metrics = m
	r.mu.Unlock()
}

// isNilSink reports whether m carries nothing to call: an untyped nil interface,
// or an interface holding a nil pointer/map/etc. Observability must never be the
// thing that kills the process, so a miswired sink degrades to discard rather
// than panicking on the fan-out path.
func isNilSink(m SSEMetrics) bool {
	if m == nil {
		return true
	}
	v := reflect.ValueOf(m)
	switch v.Kind() {
	case reflect.Pointer, reflect.Map, reflect.Slice, reflect.Interface, reflect.Func, reflect.Chan:
		return v.IsNil()
	default:
		return false
	}
}

// TenantScope reports whether the Voice Session belongs to the Tenant — the
// ownership check behind the snapshot/SSE mounts' 404 posture (#439).
// *storage.Store's VoiceSessionInTenant satisfies it (session → campaign →
// tenant); tests fake it.
type TenantScope func(ctx context.Context, tenantID, sessionID uuid.UUID) (bool, error)

// SetTenantScope wires the tenant-ownership check (#439) after construction,
// mirroring SetResolver so NewRelay call sites stay byte-identical. With a
// scope installed, ServeSnapshot and ServeEvents 404 any session outside the
// request's Tenant (the TenantRequired guarded mount injects it) — the same
// don't-reveal posture as the Highlight mounts — and the SSE rejection
// happens before the
// stream opens. nil leaves the endpoints unscoped (voice-standalone builds,
// unit-test relays). Called once at boot; guarded by r.mu.
func (r *Relay) SetTenantScope(scope TenantScope) {
	r.mu.Lock()
	r.scope = scope
	r.mu.Unlock()
}

// tenantScope reads the installed scope under the lock.
func (r *Relay) tenantScope() TenantScope {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.scope
}

// CampaignScope reports whether the Voice Session belongs to the Campaign —
// [TenantScope] one level narrower, for a Campaign Guest (ADR-0065), whose
// request carries the HOST Tenant: a session of another Campaign of that
// Tenant must 404 for them. *storage.Store's VoiceSessionInCampaign satisfies
// it.
type CampaignScope func(ctx context.Context, campaignID, sessionID uuid.UUID) (bool, error)

// SetCampaignScope wires the guest ownership check. Unlike the tenant scope,
// leaving it unset does NOT leave guests unscoped: without it a guest is
// served nothing.
func (r *Relay) SetCampaignScope(scope CampaignScope) {
	r.mu.Lock()
	r.campaignScope = scope
	r.mu.Unlock()
}

func (r *Relay) guestScope() CampaignScope {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.campaignScope
}

// fold applies one attributed event to the transcript — the relay's projection
// rules (ADR-0040: display text enters the line at TTSInvoked). The scaffold has
// already attributed the event to its stamped session (creating the session's
// entry on first sight, #487); fold looks up that session's display state by id
// and runs under r.mu and must not block (the bus delivers synchronously): all
// sends to live subscribers are
// non-blocking.
func (r *Relay) fold(e voiceevent.Event) {
	sid := voiceevent.SessionIDOf(e)
	st := r.states[sid]
	if st == nil {
		// startSession creates the state before the first fold, so this is
		// defensive — a stray event whose session has no display state.
		return
	}
	switch ev := e.(type) {
	case voiceevent.VADSpeechStart:
		// A human opened their mouth: warm the speaker resolver NOW (#281) so the
		// name is cached by the time STTFinal projects the line (~1.7s later, off the
		// bus). Warm never blocks. Then clear any stale "<NPC> is speaking…" the
		// moment speech starts (it fires BEFORE STTFinal), instead of waiting for
		// the next finalized line. A human talking over (or right after) the Agent
		// is listening again even before that turn's TurnEnded lands. Also correct
		// for a barge (human over the Agent).
		if r.resolver != nil && ev.SpeakerID != "" {
			r.resolver.Warm(r.proj.Session(sid).CampaignID, ev.SpeakerID)
		}
		r.setTyping(st, sid, r.liveTyping())
	case voiceevent.STTFinal:
		// A human utterance — one line per STTFinal. who/Kind resolve from the
		// Speaker Lane's snowflake (#281): a mapped Character or guild display name
		// with the GM lane for GM speakers (ADR-0055), falling back to the
		// byte-identical anonymous "Player / DM" / KindPlayer label when the resolver
		// is off, the speaker is unattributed, or the name is unresolved.
		st.humanSeq++
		who, kind := r.resolveHuman(sid, ev.SpeakerID)
		r.emitLine(st, sid, Line{
			ID:        "u:" + strconv.FormatUint(st.humanSeq, 10),
			Who:       who,
			Kind:      kind,
			TS:        ev.At,
			Text:      ev.Text,
			SpeakerID: ev.SpeakerID, // #278: thread the Speaker Lane's snowflake through for persistence
		})
	case voiceevent.AddressRouted:
		// Records WHO answers this turn; no line yet (no text).
		t := r.proj.Turn(sid, ev.TurnID)
		t.target = ev.Target
	case voiceevent.SpeakRequested:
		// A GM /say (#295): like AddressRouted it records WHO speaks this turn (no line
		// yet, no text). The Agent's Voice renders the text through the SAME TTSInvoked
		// path below, so the /say line is assembled and persisted exactly like an LLM
		// reply (ID "a:<turn>", NPC kind + pill) — no hand-crafted transcript row
		// (ADR-0012/0040).
		t := r.proj.Turn(sid, ev.TurnID)
		t.target = ev.Target
	case voiceevent.TTSInvoked:
		// One sentence of the Agent's reply — coalesced into the turn's line.
		t := r.proj.Turn(sid, ev.TurnID)
		if t.ended {
			// A barge can deliver a sentence after TurnEnded; ignore it so the
			// finalized reply is not clobbered (FIX 2). typing already cleared.
			return
		}
		if t.line == nil {
			k := kindFor(t.target.AgentRole)
			t.line = &Line{
				ID:   "a:" + ev.TurnID,
				Who:  nameOr(t.target.Name, "NPC"),
				Tag:  tagFor(k),
				Kind: k,
				TS:   ev.At,
			}
		}
		appendSentence(t.line, ev.Sentence)
		// The sentence was DISPATCHED, not necessarily spoken (event.go): it now
		// awaits its FirstAudio, and until the turn has delivered at least one
		// sentence the row this emit persists is provisional (#437).
		t.awaiting = append(t.awaiting, ev.Sentence)
		st.pendingTurns[t] = struct{}{}
		if t.deliveredN == 0 {
			st.unconfirmed[t.line.ID] = struct{}{}
		}
		// emitLine derives typing from the line's kind (FIX 1), so the reply shows
		// "speaking" until the turn's TurnEnded (completed included, W1) or a later
		// human line returns it to listening — no standalone setTyping here.
		r.emitLine(st, sid, *t.line)
	case voiceevent.FirstAudio:
		// The oldest awaiting sentence reached the room (ADR-0012's delivery
		// signal): the optimistically-persisted line has earned its row, so it
		// leaves the reconcile set (#437) — for good, unless a TTSStreamFailed
		// retracts the turn's ONLY delivered sentence below. A FirstAudio arriving
		// after the turn's non-cut end restores the sentence that end stripped (the
		// late pipelined case, see [turn]). One with nothing to pair is a no-op.
		t := r.proj.Turn(sid, ev.TurnID)
		switch {
		case len(t.awaiting) > 0:
			t.awaiting = t.awaiting[1:]
			if len(t.awaiting) == 0 {
				delete(st.pendingTurns, t)
			}
		case len(t.stripped) > 0 && t.line != nil:
			appendSentence(t.line, t.stripped[0])
			t.stripped = t.stripped[1:]
			r.upsertLine(st, sid, *t.line)
		default:
			return
		}
		t.deliveredN++
		if t.line != nil {
			delete(st.unconfirmed, t.line.ID)
		}
	case voiceevent.TTSStreamFailed:
		// A sentence failed (#436): it died mid-delivery, or never started (a TTS
		// start-error). The room heard at most a fragment, so it must not count as
		// delivered — parity with the Chunker's abortSentence and with Agent
		// history, which omits it. If it never got its FirstAudio it is the TAIL of
		// awaiting (see [turn]) and its text leaves the line (O9/#641). If it did,
		// it is un-counted and keeps its text when EARLIER sentences delivered (the
		// #401 tail rounding a barge gets); a turn whose ONLY delivered sentence is
		// retracted re-enters the reconcile set so TurnEnded (or the Finalize sweep)
		// retracts the row.
		t := r.proj.Turn(sid, ev.TurnID)
		if t.ended {
			break
		}
		if n := len(t.awaiting); n > 0 {
			failed := t.awaiting[n-1]
			t.awaiting = t.awaiting[:n-1]
			if len(t.awaiting) == 0 {
				delete(st.pendingTurns, t)
			}
			if stripSentence(t.line, failed) && t.deliveredN > 0 {
				r.upsertLine(st, sid, *t.line)
			}
			break
		}
		if t.deliveredN > 0 {
			t.deliveredN--
		}
		if t.deliveredN == 0 && t.line != nil {
			st.unconfirmed[t.line.ID] = struct{}{}
		}
	case voiceevent.TurnEnded:
		// An unaddressed utterance never opened an Agent turn (#748); leave
		// transcript projection and typing untouched.
		if ev.Reason == voiceevent.TurnEndUnaddressed {
			break
		}
		// Mark the turn finalized (keep the entry so a late sentence is dropped,
		// FIX 2) and fall back to listening — for every reason: a natural
		// completion (W1) as much as a barge that cut the Agent off mid-reply.
		t := r.proj.Turn(sid, ev.TurnID)
		t.ended = true
		// Sentences still awaiting at a NON-cut end have not reached the room: their
		// text leaves the line (O9/#641), kept aside so a late FirstAudio restores
		// it. A CUT turn's in-flight sentences keep their text — their FirstAudio
		// can race the cut and the #401 tail rounding is accepted there.
		if isCut(ev.Reason) {
			delete(st.pendingTurns, t) // the Finalize sweep must not strip them either
		} else {
			r.stripAwaiting(st, sid, t, true)
		}
		// Reconcile the LINE grain against ADR-0012's delivered-only invariant
		// (#437, ADR-0040 amendment): a turn that ends having delivered ZERO
		// sentences — a TTS start-error (terminal reason tts_error) is the
		// canonical case, a mid-stream #436 failure of the only sentence the other
		// — leaves a row the room never heard. Retract it. A turn that delivered
		// at least one sentence keeps its line, sentence-tail rounding on barge
		// included (#401).
		if t.deliveredN == 0 && t.line != nil {
			r.retract(st, sid, t.line.ID)
		}
		r.setTyping(st, sid, r.liveTyping())
	case voiceevent.MuteChanged:
		// One Agent's mute flipped (#211): forward a "mute" frame so the web Voice
		// panel tracks a Discord (or web) mute without a reload (AC5). It rides the
		// ring for Last-Event-ID replay; there is NO transcript-line change and NO
		// snapshot change — a mid-session reload reads the true state from GetSession.
		r.emit(st, sid, Frame{Event: "mute", Data: mustJSON(muteFrame{AgentID: ev.AgentID, Muted: ev.Muted})})
	case voiceevent.StandInChanged:
		// A Stand-in went live or stood down (ADR-0066): forward a "standin" frame so
		// the web Voice panel tracks it without a reload — a player speaking up retires
		// their own Stand-in with no GM action. Same shape as the mute frame: it rides
		// the ring for Last-Event-ID replay, with NO transcript-line and NO snapshot
		// change — a mid-session reload reads the true set from GetSession.
		r.emit(st, sid, Frame{Event: "standin", Data: mustJSON(standinFrame{
			CharacterID: ev.CharacterID, Name: ev.Name, Active: ev.Active, Reason: ev.Reason,
		})})
	case voiceevent.SceneChanged:
		// The GM switched the Scene or ended it (ADR-0072): forward a "scene" frame
		// so the Session screen's switcher and off-scene markers follow live. It
		// rides the ring for Last-Event-ID replay with NO transcript-line change; a
		// reload reads the scene layer from GetSession.
		r.emit(st, sid, Frame{Event: "scene", Data: mustJSON(newSceneFrame(ev))})
	case voiceevent.SpendCapReached:
		// The session's estimated spend crossed a cap (#130): forward a "spendcap"
		// frame so the Session screen shows the spend-cap-reached state live. It rides
		// the ring for Last-Event-ID replay; there is NO transcript-line change — a
		// mid-session reload reads the authoritative state + estimate from GetSession
		// (spend_cap_state / estimated_spend_usd).
		r.emit(st, sid, Frame{Event: "spendcap", Data: mustJSON(spendcapFrame{Level: string(ev.Level)})})
	case voiceevent.ConnectionStateChanged:
		// The gateway connection state moved (#123): forward a "connection" frame so
		// the Session screen flips connecting→connected, or to failed with its reason,
		// live and without a reload (AC3). It rides the ring for Last-Event-ID replay;
		// the live snapshot carries the state via View.Connection, while a terminal
		// failed session's reload truth is GetSession (status + end_reason).
		st.connection = string(ev.State)
		r.emit(st, sid, Frame{Event: "connection", Data: mustJSON(connectionFrame{State: string(ev.State), Detail: ev.Detail})})
	case voiceevent.RecordingStateChanged:
		// The GM started or stopped an audio recording of the live Voice Session:
		// forward a "recording" frame so the GM Session screen updates its badge
		// and controls live. It rides the ring for Last-Event-ID replay with NO
		// transcript-line change; a reload reads GetSession.active_recording.
		// guestFilterFrame's allowlist drops "recording" for Campaign Guests.
		f := recordingFrame{
			RecordingID: ev.RecordingID,
			Active:      ev.Active,
		}
		if ev.Active && !ev.StartedAt.IsZero() {
			f.StartedAt = ev.StartedAt.UTC().Format(time.RFC3339)
		}
		r.emit(st, sid, Frame{Event: "recording", Data: mustJSON(f)})
	}
}

// CloseStreams releases every open SSE tail — and makes any later ServeEvents
// return right after its replay — so the connections go idle and the web tier's
// graceful shutdown drains promptly (issue #138). Wired as the web server's
// RegisterOnShutdown hook; net/http then closes the idled connections. The
// browser's EventSource sees a clean stream end and reconnects into the
// restarted process. Idempotent and safe from any goroutine.
func (r *Relay) CloseStreams() {
	r.closeOnce.Do(func() { close(r.closing) })
}

// startSession is the scaffold's per-session hook (#487): it starts a fresh
// display state for the newly-seen session — whose typed FKs the scaffold
// captured on the same Resolve, so persistence can never attribute a line to a
// different session than its buffer — and seeds it with the initial
// live/listening status frame, so a client connecting mid-session replays a
// coherent state. Runs under r.mu.
func (r *Relay) startSession(sid string) {
	st := &sessionState{typing: r.liveTyping(), unconfirmed: map[string]struct{}{}, pendingTurns: map[*turn]struct{}{}}
	r.states[sid] = st
	r.emit(st, sid, Frame{Event: "status", Data: mustJSON(status{Status: "live", Typing: st.typing})})
}

// finishSession is the scaffold's Close hook (#487): it emits the terminal
// `status: idle` frame to the session's attached SSE subscribers — so a
// self-terminated session's stream ends cleanly instead of hanging "Live"
// forever (#144) — then drops the session's display state. Runs under r.mu,
// BEFORE the scaffold deletes its own entry. A session that folded zero events
// has no state and no scaffold entry, so Close (and this hook) never fire for it.
func (r *Relay) finishSession(sid string) {
	st := r.states[sid]
	if st == nil {
		return
	}
	// Last reconcile pass (#437): a session can end mid-turn (Stop, gateway loss,
	// shutdown) with a dispatched-but-never-delivered reply still provisional and
	// no TurnEnded ever published for it. Retract those rows here — Finalize runs
	// this Close BEFORE the queue's flush barrier, so the deletes are drained (and
	// hence excluded from the authoritative line_count) by the time it counts. A
	// delivered line's still-pending tail sentence was never heard either: strip it
	// first (O9/#641), through the same queue, so the corrected UPSERT lands before
	// the barrier too.
	for t := range st.pendingTurns {
		r.stripAwaiting(st, sid, t, false)
	}
	for lineID := range st.unconfirmed {
		r.retract(st, sid, lineID)
	}
	st.typing = Typing{}
	r.emit(st, sid, Frame{Event: "status", Data: mustJSON(status{Status: "idle", Typing: Typing{}})})
	delete(r.states, sid)
}

// liveTyping is the indicator while a session is live but no Agent is mid-reply.
func (r *Relay) liveTyping() Typing {
	return Typing{Active: true, Label: listenLabel, State: TypingListening}
}

// emitLine upserts the line into the session's display state (replacing a turn's
// coalescing reply in place), emits a "line" frame, and derives the typing
// indicator from the line's kind (FIX 1). Deriving it from the LAST emitted line
// — Agent or Stand-in line => "<who> is speaking…", human line => listening — matches the
// design rule; the turn's TurnEnded (every turn gets one, a clean turn
// `completed`) then returns it to listening. Caller holds r.mu.
func (r *Relay) emitLine(st *sessionState, sid string, l Line) {
	r.upsertLine(st, sid, l)
	switch l.Kind {
	case KindNPC, KindButler, KindStandIn:
		r.setTyping(st, sid, Typing{Active: true, Label: l.Who + " is speaking…", State: TypingSpeaking, Who: l.Who})
	default: // KindPlayer / KindGM — a human line means we are back to listening
		r.setTyping(st, sid, r.liveTyping())
	}
}

// appendSentence appends one sentence to a coalescing line, space-separated —
// an empty sentence adds nothing and an empty line takes no leading space.
func appendSentence(l *Line, s string) {
	switch {
	case s == "":
	case l.Text == "":
		l.Text = s
	default:
		l.Text += " " + s
	}
}

// stripSentence removes s from the END of the line's text (it was appended there
// by [appendSentence]), reporting whether the text changed. A line whose tail no
// longer matches is left alone.
func stripSentence(l *Line, s string) bool {
	if l == nil || s == "" {
		return false
	}
	switch {
	case l.Text == s:
		l.Text = ""
	case strings.HasSuffix(l.Text, " "+s):
		l.Text = strings.TrimSuffix(l.Text, " "+s)
	default:
		return false
	}
	return true
}

// stripAwaiting strips every still-awaiting sentence from the turn's line, newest
// first (O9/#641, ADR-0012: never record text the room did not hear), and — when
// the line keeps a delivered sentence — re-emits it so the live view and the
// persisted row (UPSERT through the single-writer queue) drop the text. A
// zero-delivery line is not re-emitted: the #437 reconcile retracts it whole.
// keep files the stripped sentences, oldest first, for a late FirstAudio to
// restore (see [turn]). The typing indicator is untouched. Caller holds r.mu.
func (r *Relay) stripAwaiting(st *sessionState, sid string, t *turn, keep bool) {
	delete(st.pendingTurns, t)
	changed := false
	for i := len(t.awaiting) - 1; i >= 0; i-- {
		if stripSentence(t.line, t.awaiting[i]) {
			changed = true
		}
	}
	if keep {
		t.stripped = append(t.stripped, t.awaiting...)
	}
	t.awaiting = nil
	if changed && t.deliveredN > 0 {
		r.upsertLine(st, sid, *t.line)
	}
}

// isCut reports whether a terminal reason is a cut from outside the turn
// (barge, supersede, mute, a conversation teardown) rather than its own end.
func isCut(reason voiceevent.TurnEndReason) bool {
	switch reason {
	case voiceevent.TurnEndBarge, voiceevent.TurnEndSuperseded, voiceevent.TurnEndMute, voiceevent.TurnEndCancelled:
		return true
	}
	return false
}

// upsertLine replaces (or appends) the line in the session's display state,
// emits its "line" frame and tees it for persistence — emitLine without the
// typing derivation. Caller holds r.mu.
func (r *Relay) upsertLine(st *sessionState, sid string, l Line) {
	replaced := false
	for i := range st.lines {
		if st.lines[i].ID == l.ID {
			st.lines[i] = l
			replaced = true
			break
		}
	}
	if !replaced {
		st.lines = append(st.lines, l)
	}
	r.emit(st, sid, Frame{Event: "line", Data: mustJSON(l)})
	// emit assigned this line frame's seq to st.nextSeq; tee the line for durable
	// persistence with that seq as its ordering key, BEFORE any typing status
	// frame bumps nextSeq again (#74).
	r.persist(sid, l, st.nextSeq)
}

// retract removes a never-delivered Agent line from the persisted transcript
// (#437, ADR-0040 amendment): the row is deleted through the SAME single-writer
// queue the tees ride, so it can never overtake the UPSERT it undoes. The LIVE
// display state is deliberately left alone — the decision accepts that the SSE
// feed transiently shows a line a later reload drops; it was never speech, and
// the failure's evidence is the Turn's terminal reason, not the Transcript.
// Idempotent: a line not in the reconcile set (already delivered, or already
// retracted) is a no-op. Caller holds r.mu.
func (r *Relay) retract(st *sessionState, sid, lineID string) {
	if _, ok := st.unconfirmed[lineID]; !ok {
		return
	}
	// Leave the id in the reconcile set when the queue is full: the Finalize
	// sweep retries it after the writer has drained, so a TurnEnded-time drop
	// under backpressure does not leave a never-delivered row behind for good.
	if r.unpersist(sid, lineID) {
		delete(st.unconfirmed, lineID)
	}
}

// setTyping emits a "status" frame only when the session's typing indicator
// changes, so an idle session does not churn the stream. Caller holds r.mu.
func (r *Relay) setTyping(st *sessionState, sid string, t Typing) {
	if t == st.typing {
		return
	}
	st.typing = t
	r.emit(st, sid, Frame{Event: "status", Data: mustJSON(status{Status: "live", Typing: t})})
}

// emit assigns the session's next seq, appends to its ring (dropping the oldest
// past cap) and fans the frame out to the session's live subscribers. Caller
// holds r.mu.
func (r *Relay) emit(st *sessionState, sid string, f Frame) {
	st.nextSeq++
	f.Seq = st.nextSeq
	st.buf.push(f)
	r.push(sid, f)
}

// View returns the current snapshot for id: the session's coalesced lines plus
// its derived status/typing. A session with no live display state (never
// started, or already finalized) reads idle.
func (r *Relay) View(id string) View {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.states[id]
	if st == nil {
		return View{Lines: []Line{}, Status: "idle", Typing: Typing{}}
	}
	return View{
		Lines:      copyLines(st.lines),
		Status:     "live",
		Typing:     st.typing,
		Connection: st.connection,
	}
}

// copyLines snapshots the ring's lines as a NON-NIL slice: the wire contract for
// View.Lines is a JSON array, never null — a zero-line live session must serve
// "lines":[] or the screen's .length read crashes (#248).
func copyLines(lines []Line) []Line {
	return append(make([]Line, 0, len(lines)), lines...)
}

// snapshot returns the initial-state View for id: the in-memory live state when
// id has live display state, else the DB-persisted history with status "idle"
// (#74). Live behaviour is unchanged from View; the persisted path is the
// reconnect/reload history for an ended session.
func (r *Relay) snapshot(ctx context.Context, id string) View {
	r.mu.Lock()
	if st := r.states[id]; st != nil {
		v := View{Lines: copyLines(st.lines), Status: "live", Typing: st.typing, Connection: st.connection}
		r.mu.Unlock()
		return v
	}
	r.mu.Unlock()
	return r.persistedView(ctx, id)
}

// persistedView reads an ended session's lines from the store, ordered by seq, and
// returns them as an idle View (#74). A nil store, an unparseable id, or a read
// error degrades to the empty idle view (logged) so the screen still renders.
func (r *Relay) persistedView(ctx context.Context, id string) View {
	empty := View{Lines: []Line{}, Status: "idle", Typing: Typing{}}
	if r.store == nil {
		return empty
	}
	sid, err := uuid.Parse(id)
	if err != nil {
		return empty
	}
	rows, err := r.store.ListTranscriptLines(ctx, sid)
	if err != nil {
		r.log.Warn("transcript: load persisted snapshot", "err", err, "session", id)
		return empty
	}
	lines := make([]Line, 0, len(rows))
	for _, t := range rows {
		lines = append(lines, Line{
			ID:   t.LineID,
			Who:  t.Who,
			Tag:  t.Tag,
			Kind: Kind(t.Kind),
			TS:   t.TS,
			Text: t.Text,
		})
	}
	return View{Lines: lines, Status: "idle", Typing: Typing{}}
}

// Frames returns the buffered frames for id with Seq > afterSeq — the
// Last-Event-ID replay set. Empty when id has no live display state.
func (r *Relay) Frames(id string, afterSeq uint64) []Frame {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.states[id]
	if st == nil {
		return nil
	}
	return st.buf.after(afterSeq)
}

// resolveHuman maps a human utterance's SpeakerID to its rendered who + Kind
// (#281). With no resolver or an empty SpeakerID it is the pre-#281 anonymous lane
// exactly ("Player / DM", KindPlayer). Otherwise a cache-only Lookup supplies the
// name (Character > guild display > "") and the GM flag: a GM speaker (ADR-0055)
// lands in the KindGM lane even when unmapped (name falls back to the generic
// label), and a resolved name replaces the generic label. Caller holds r.mu.
func (r *Relay) resolveHuman(sid, speakerID string) (string, Kind) {
	if r.resolver == nil || speakerID == "" {
		return "Player / DM", KindPlayer
	}
	res := r.resolver.Lookup(r.proj.Session(sid).CampaignID, speakerID)
	kind := KindPlayer
	if res.GM {
		kind = KindGM
	}
	who := "Player / DM"
	if res.Name != "" {
		who = res.Name
	}
	return who, kind
}

// nameOr returns name, or def when name is empty.
func nameOr(name, def string) string {
	if name == "" {
		return def
	}
	return name
}

// mustJSON marshals v, panicking on a programming error (the relay's own fixed
// structs are always marshalable).
func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic("transcript: marshal frame: " + err.Error())
	}
	return b
}

// Compile-time pins: *storage.Store satisfies every narrow store seam this
// package declares, so a drift in a store method fails THIS package's build
// instead of surfacing only at the composition root (CONTRIBUTING: interface
// assertions).
var (
	_ LineStore = (*storage.Store)(nil)
)
