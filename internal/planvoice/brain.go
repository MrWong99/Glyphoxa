// Package planvoice is the Butler's brain in a Planning Call (ADR-0074): the
// [agent.StreamingEngine] the voice loop asks for a reply, answered by the
// planning chat engine ([planchat.Engine.VoiceExchange]) instead of the voice
// loop's own model call. The Planning Thread the call was started from is the
// conversation: what is heard becomes a user row, what the Butler answers an
// assistant row, with the planning chat's tools, grants, allowance gate and
// ledger. The voice loop's own Hot Context is not used.
//
// A voice call has no wake word and a planning model may think for many
// seconds, so the turns the loop hands over are often cut by the next thing
// somebody says. The [Brain] is where that is made bearable:
//
//   - it waits a moment before it starts an exchange, and merges what was said
//     in turns that never got that far into the next exchange, so a sentence
//     spoken in two breaths is one question and nothing heard is dropped;
//   - it runs one exchange at a time, so the thread's rows stay in order;
//   - it caps how many exchanges a call may start per minute;
//   - it says "One moment." when the model stays silent for a while;
//   - in a call open to all it lets an exchange use the Scene tools only when
//     everything merged into it, and everything heard for the exchanges in
//     front of it that did not complete, was said by the Game Master;
//   - it ends the call when the planning chat can no longer answer at all.
//
// It also words the Butler's opening line (greeting.go) and tells the engine
// whether that line was actually heard.
package planvoice

import (
	"context"
	"errors"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/billing"
	"github.com/MrWong99/Glyphoxa/internal/llmbuild"
	"github.com/MrWong99/Glyphoxa/internal/observe"
	"github.com/MrWong99/Glyphoxa/internal/planchat"
	"github.com/MrWong99/Glyphoxa/internal/spend"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/pkg/voice/agent"
	"github.com/MrWong99/Glyphoxa/pkg/voice/llm"
	"github.com/MrWong99/Glyphoxa/pkg/voice/safego"
)

const (
	// settleDelay is how long a turn waits before its exchange starts. Speech
	// arrives in finals, and a thought often spans two of them; the second
	// supersedes the first. Waiting this long lets the common "…and one more
	// thing" land in the same exchange instead of cancelling a request that
	// was already sent (and is billed).
	settleDelay = 600 * time.Millisecond
	// thinkingCueDelay is how long an exchange may stay silent before the
	// Butler says it is working on it.
	thinkingCueDelay = 2500 * time.Millisecond
	// maxStartsPerMinute caps the exchanges one call starts in any rolling
	// minute. A person asking and interrupting stays far below it; a bot (or a
	// room talking over itself) in a call open to all does not get to turn
	// every utterance into a model request.
	maxStartsPerMinute = 12
	// startWindow is the rolling window of that cap.
	startWindow = time.Minute
	// greetingFactsTimeout bounds the read behind the opening line. Past it
	// the Butler greets with the generic text instead of keeping the caller
	// waiting in silence.
	greetingFactsTimeout = 3 * time.Second
)

// The end reasons a Brain ends its call with: the stable code the web maps to
// a message, then a detail for people (the shape of a Voice Session's
// end_reason).
const (
	// ReasonAllowanceExhausted: the Tenant's monthly plan allowance is spent.
	ReasonAllowanceExhausted = "allowance_exhausted: this month's included usage is used up"
	// ReasonPlatformBudgetExhausted: the deployment's Platform Spend Ceiling
	// is reached.
	ReasonPlatformBudgetExhausted = "platform_budget_exhausted: the deployment's monthly platform budget is used up"
	// ReasonModelNoKey: the Planning Voice Model would run on the Platform Key
	// and the Tenant's plan does not include it.
	ReasonModelNoKey = "planning_model_unavailable: the planning voice model has no usable key"
	// ReasonModelUnpriced: the Planning Voice Model has no price on record and
	// only the Platform Key is left to run it on.
	ReasonModelUnpriced = "planning_model_unavailable: the planning voice model has no price on record and cannot run on the platform key"
)

// ErrTooManyExchanges is returned for a turn beyond the per-minute cap. The
// voice loop speaks its fallback line for it, like for any failed turn.
var ErrTooManyExchanges = errors.New("planvoice: too many exchanges started in the last minute")

// Exchanger is the part of the planning chat engine the Brain drives;
// *planchat.Engine satisfies it.
type Exchanger interface {
	VoiceExchange(ctx context.Context, tenantID uuid.UUID, campaign storage.Campaign, threadID uuid.UUID, text string, ev planchat.Events, opts planchat.VoiceOptions) (planchat.Result, error)
	VoiceGreetingFacts(ctx context.Context, tenantID uuid.UUID, campaign storage.Campaign) (planchat.GreetingFacts, error)
}

// Config is one Planning Call as its Brain sees it.
type Config struct {
	// Engine is the planning chat engine. Required.
	Engine Exchanger
	// TenantID, Campaign and ThreadID name the planning thread the call
	// answers. The caller has checked that they belong together.
	TenantID uuid.UUID
	Campaign storage.Campaign
	ThreadID uuid.UUID
	// OpenToAll is true when everyone in the voice channel is heard, not only
	// the GM. The Scene tools are then withheld from an exchange unless
	// everything it was merged from was said by the GM ([Config.IsGM]): they
	// write directly, with no review queue, and an open call hears voices
	// nobody authenticated. Proposals stay — the GM approves those. The engine
	// is told on every exchange, so it can mark the thread as holding other
	// people's speech.
	OpenToAll bool
	// IsGM reports whether a Discord user id is the Tenant's Game Master: the
	// predicate that decides who is heard in a call that is not open to all. A
	// call open to all asks it per exchange, about every speaker the exchange
	// was merged from, to decide whether the exchange gets the Scene tools; nil
	// there withholds them from every exchange. Such a call also asks it once
	// about every speaker it hears and discards the answer, so a predicate that
	// answers from a snapshot it reloads afterwards is fresh by the time the
	// exchange asks. A GM-only call does not ask it: everyone it hears has
	// passed it already. It must not block.
	IsGM func(discordUserID string) bool
	// Usage is the call's spend meter; every exchange's LLM usage is handed to
	// it as well. nil (or a nil pointer in the interface) means none.
	Usage observe.UsageSink
	// End ends the call with reason as its end reason. The Brain calls it at
	// most once, when the planning chat refuses in a way no retry can fix.
	// nil leaves such a refusal an ordinary failed turn.
	End func(reason string)
	// Log receives the Brain's warnings. nil is slog.Default.
	Log *slog.Logger
}

// Brain answers a Planning Call's turns. Build it with [New]; it is safe for
// the concurrent calls the voice loop makes (a superseded turn is still
// unwinding when the next one arrives).
type Brain struct {
	cfg    Config
	log    *slog.Logger
	german bool

	// Time, injectable so tests neither sleep nor depend on the wall clock.
	now          func() time.Time
	after        func(time.Duration) <-chan time.Time
	settleDelay  time.Duration
	thinkingCue  time.Duration
	factsTimeout time.Duration

	// greeted is set once the caller has heard the Butler introduce itself:
	// the opening line was played ([Brain.MarkGreeted]), or a first answer was
	// given, which carries the introduction when the opening was missed.
	greeted atomic.Bool
	ended   sync.Once

	// slot is held by the turn whose exchange is running.
	slot chan struct{}
	// thinking counts the turns that were heard and have no answer text yet;
	// see [Brain.Thinking].
	thinking atomic.Int32

	mu sync.Mutex
	// heard is what has been said and not yet handed to an exchange, oldest
	// first: the texts of turns that were cut before their exchange started,
	// and the text of the turn that is settling or waiting now, each with who
	// said it.
	heard []fragment
	// crowdedOut are the speakers who count for the next exchange although no
	// fragment of theirs is in the buffer. Two things put a speaker here. A
	// fragment heard for the next exchange was dropped because the buffer was
	// full: the words are gone, that they spoke still counts for whose
	// exchange it is. And an exchange they were heard for did not complete
	// ([Brain.carry]): their words are in the thread with no reply after them,
	// or with the cut-off start of one, a request the next exchange puts in
	// front of the model again. The exchange that takes the list gives it back
	// unless it completed.
	crowdedOut []string
	// starts are the times of the exchanges started within the last window.
	starts []time.Time
}

// New builds the Brain of one Planning Call. A nil Engine is a wiring bug and
// panics here, not at the first turn.
func New(cfg Config) *Brain {
	if cfg.Engine == nil {
		panic("planvoice: New: nil Engine")
	}
	log := cfg.Log
	if log == nil {
		log = slog.Default()
	}
	cfg.Usage = liveSink(cfg.Usage)
	return &Brain{
		cfg:          cfg,
		log:          log,
		german:       isGerman(cfg.Campaign.Language),
		now:          time.Now,
		after:        time.After,
		settleDelay:  settleDelay,
		thinkingCue:  thinkingCueDelay,
		factsTimeout: greetingFactsTimeout,
		slot:         make(chan struct{}, 1),
	}
}

// liveSink returns sink, or a true nil when it holds a nil pointer: a caller
// with no meter must not hand the engine one to dereference.
func liveSink(sink observe.UsageSink) observe.UsageSink {
	if sink == nil {
		return nil
	}
	if v := reflect.ValueOf(sink); v.Kind() == reflect.Pointer && v.IsNil() {
		return nil
	}
	return sink
}

// MarkGreeted records that the caller heard the Butler's opening line. The
// voice loop calls it when the greeting's audio actually played, not when it
// was queued: a greeting that was cut off or never spoken leaves the call
// ungreeted, and the first answer introduces the Butler instead.
func (b *Brain) MarkGreeted() { b.greeted.Store(true) }

// Thinking reports whether the Butler has heard something it has not begun to
// answer: at least one turn is between the moment it was heard and the first
// text of its answer. The settle delay and the wait for an earlier exchange to
// unwind count, because to the caller they are the same silence. The thinking
// cue and the failure line the Brain speaks itself are not answer text, so
// neither ends it; a turn that returns without an answer (it was cut, refused
// or failed) leaves the count when it returns. It is a single atomic read,
// safe to call from any goroutine and under any lock.
func (b *Brain) Thinking() bool { return b.thinking.Load() > 0 }

// think counts one turn as thinking and returns the func that takes it out
// again. Only the first call of that func counts.
func (b *Brain) think() (done func()) {
	b.thinking.Add(1)
	var once sync.Once
	return func() { once.Do(func() { b.thinking.Add(-1) }) }
}

// Generate is [Brain.GenerateStream] without a stream: the whole answer at
// once.
func (b *Brain) Generate(ctx context.Context, messages []llm.Message) (string, error) {
	return b.GenerateStream(ctx, messages, nil)
}

// GenerateStream answers one turn. Of messages only the last user message is
// read — it is what was just heard; the conversation itself is the Planning
// Thread, which the engine loads. The answer streams through onText and is
// returned whole.
//
// A turn whose ctx ends before its exchange started (it was superseded while
// settling, or while an earlier exchange was still unwinding) returns the ctx
// error and leaves its text for the next turn's exchange. Errors of the
// exchange itself are returned unchanged, so the voice loop tells a cut from a
// failure exactly as it does for its own engine. The one exception is a
// refusal no later turn can get past ([Brain.terminal]): the call is ended
// through [Config.End] and the turn returns silently.
func (b *Brain) GenerateStream(ctx context.Context, messages []llm.Message, onText func(delta string) error) (string, error) {
	text := utterance(messages)
	if text == "" {
		return "", nil
	}
	b.hear(text, agent.SpeakerFrom(ctx))
	// The turn is thinking from here until its answer's first text, or until it
	// returns without one.
	answering := b.think()
	defer answering()

	// Settle: give the rest of the thought a moment to arrive. If it does, this
	// turn is superseded here, before anything was sent or stored.
	if err := b.wait(ctx, b.settleDelay); err != nil {
		return "", err
	}
	// One exchange at a time: a cut exchange still writes its partial reply
	// while it unwinds, and the next one must find those rows in the thread.
	select {
	case b.slot <- struct{}{}:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	defer func() { <-b.slot }()
	// Both select cases can be ready at once; a turn that is already cut must
	// not take the buffer with it.
	if err := ctx.Err(); err != nil {
		return "", err
	}

	ask, err := b.start()
	if err != nil {
		b.log.Warn("planvoice: exchange refused by the per-minute cap",
			"tenant_id", b.cfg.TenantID, "campaign_id", b.cfg.Campaign.ID, "thread_id", b.cfg.ThreadID)
		return "", err
	}
	if ask.text == "" {
		// An earlier turn's exchange already carried this turn's text.
		return "", nil
	}

	out := &speech{onText: onText, onAnswer: answering}
	stopCue := b.cueWhenSilent(ctx, out)
	res, err := b.cfg.Engine.VoiceExchange(b.scoped(ctx, b.sceneTools(ask)), b.cfg.TenantID, b.cfg.Campaign, b.cfg.ThreadID, ask.text, out,
		planchat.VoiceOptions{Usage: b.cfg.Usage, Greeted: b.greeted.Load, OpenToAll: b.cfg.OpenToAll})
	stopCue()

	if res.AssistantMessage.Content != "" {
		// An answer went out, whole or cut short: it carried the introduction
		// if one was still owed.
		b.greeted.Store(true)
	}
	if err == nil {
		return res.AssistantMessage.Content, nil
	}
	if reason, ok := terminal(err); ok && b.cfg.End != nil {
		b.log.Warn("planvoice: the planning chat refused the exchange; ending the call",
			"tenant_id", b.cfg.TenantID, "campaign_id", b.cfg.Campaign.ID, "thread_id", b.cfg.ThreadID,
			"reason", reason, "err", err)
		b.ended.Do(func() { b.cfg.End(reason) })
		return "", nil
	}
	if neverStarted(ctx, err) {
		// Cut between the hand-over and the thread write: the engine stored
		// nothing, so the text goes back in front of whatever was heard since.
		b.rehear(ask)
	} else {
		// The exchange did not complete: what was heard is in the thread with no
		// reply after it, or with the part of one that got out before the cut.
		// Whoever said it counts for the next exchange.
		b.carry(ask)
	}
	if ctx.Err() == nil && out.onlyCued() {
		// The Butler said it needed a moment and then the exchange failed. The
		// voice loop counts the cue as speech of the turn and would say nothing
		// more, leaving the GM waiting for an answer that never comes. So the
		// failure is spoken here, and the turn ends as one that was answered.
		b.log.Warn("planvoice: the exchange failed after the thinking cue; saying so",
			"tenant_id", b.cfg.TenantID, "campaign_id", b.cfg.Campaign.ID, "thread_id", b.cfg.ThreadID, "err", err)
		_ = onText(b.failureText())
		return "", nil
	}
	return "", err
}

// scoped stamps ctx with what one read of the engine must do without: the
// Scene and direct campaign management tools, unless scenes says it may have them.
func (b *Brain) scoped(ctx context.Context, scenes bool) context.Context {
	if !scenes {
		ctx = planchat.WithoutScenes(ctx)
		ctx = planchat.WithoutManagement(ctx)
	}
	return ctx
}

// sceneTools decides whether the exchange ask may use the Scene tools. The
// Game Master's own call always may: everyone it hears is the GM. A call open
// to all may only when every fragment heard for the exchange was said by the
// GM, a fragment that no longer fit included, and it fails closed: a speaker
// the voice loop could not attribute is nobody, and a call that was given no
// predicate has no GM. What earlier exchanges put into the thread is not
// judged here; the engine replays it without speakers. The one exception is
// what the exchanges since the last completed one were heard for
// ([Brain.carry]): their speakers are judged like this exchange's own.
//
// For a call open to all the verdict is logged, one line per exchange, without
// anything that was said and without anybody's id. speakers_without_fragment
// counts the speakers judged for the exchange who have no fragment in it:
// those whose fragment was dropped for length and those carried from
// exchanges that did not complete.
func (b *Brain) sceneTools(ask asked) bool {
	if !b.cfg.OpenToAll {
		return true
	}
	allowed := b.askedByGM(ask)
	b.log.Info("planvoice: exchange in a call open to all",
		"tenant_id", b.cfg.TenantID, "campaign_id", b.cfg.Campaign.ID, "thread_id", b.cfg.ThreadID,
		"scene_tools", allowed, "fragments", len(ask.fragments), "speakers_without_fragment", len(ask.crowdedOut))
	return allowed
}

// askedByGM reports whether every speaker heard for ask passes the Game Master
// predicate. No predicate, nothing heard and a speaker without an id are all
// "no".
func (b *Brain) askedByGM(ask asked) bool {
	if b.cfg.IsGM == nil || len(ask.fragments) == 0 {
		return false
	}
	for _, speaker := range ask.speakers() {
		if speaker == "" || !b.cfg.IsGM(speaker) {
			return false
		}
	}
	return true
}

// wait blocks for d, or returns ctx's error if it ends first.
func (b *Brain) wait(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-b.after(d):
		return nil
	}
}

// fragment is one turn's text in the merge buffer, with who said it.
type fragment struct {
	text string
	// speaker is the Discord user id the voice loop attributed the turn to; ""
	// when it attributed it to nobody.
	speaker string
}

// asked is what one exchange is started with.
type asked struct {
	// text is the exchange's text: the fragments' texts joined by spaces.
	text string
	// fragments are what the text was merged from, oldest first. A cut before
	// the engine stored anything puts them back ([Brain.rehear]).
	fragments []fragment
	// crowdedOut are the speakers who count for this exchange without a
	// fragment in it: those of fragments heard for it that no longer fit, and
	// those carried from exchanges that did not complete ([Brain.carry]).
	crowdedOut []string
}

// speakers are all the speakers judged for the exchange: those of its
// fragments and those who count without one.
func (a asked) speakers() []string {
	out := make([]string, 0, len(a.fragments)+len(a.crowdedOut))
	for _, f := range a.fragments {
		out = append(out, f.speaker)
	}
	return append(out, a.crowdedOut...)
}

// hear appends one turn's text to the merge buffer, with its speaker. The
// buffer never holds more than one exchange can take; the oldest text gives
// way.
//
// In a call open to all it also asks the Game Master predicate about the
// speaker and discards the answer. The verdict behind the predicate is served
// from a snapshot that is reloaded after it was read, and in an open call
// nothing else asks between two exchanges; asking here starts that reload at
// least one settle delay before the exchange takes its verdict
// ([Brain.askedByGM]), instead of with it.
func (b *Brain) hear(text, speaker string) {
	if b.cfg.OpenToAll && b.cfg.IsGM != nil && speaker != "" {
		_ = b.cfg.IsGM(speaker)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.keepLocked(append(b.heard, fragment{text: text, speaker: speaker}), nil)
}

// rehear puts what an exchange had taken back at the front of the buffer: its
// fragments with their speakers, and the speakers it had already lost
// fragments of.
func (b *Brain) rehear(ask asked) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.keepLocked(append(slices.Clone(ask.fragments), b.heard...), ask.crowdedOut)
}

// carry remembers the speakers of an exchange that did not complete, so they
// count for the next exchange too. The engine stores what was heard before it
// asks the model. An exchange that is cut before the first answer text, or
// fails, leaves that row as the thread's last: an unanswered request. One that
// is cut after part of its answer leaves the request with the start of a reply
// behind it, which is no answer either: a refusal the Game Master interrupted
// after one word has refused nothing. Both are replayed without their speaker
// in front of whatever is asked next. In a call open to all, a player's
// request must not reach the Scene tools that way through the Game Master who
// spoke after it.
//
// The Brain cannot tell whether the engine got as far as storing the row, so
// every exchange that returns an error is carried, except the one
// [Brain.rehear] puts back whole and the one that ends the call. The carry
// ends with the first exchange that completes, that is, returns no error: that
// exchange was judged with the carried speakers, and from then on the request
// is an earlier, answered part of the thread like any other. An exchange that
// does not complete carries them on, its own speakers with them; a turn that
// starts no exchange leaves them where they are ([Brain.start]).
func (b *Brain) carry(ask asked) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.keepLocked(b.heard, ask.speakers())
}

// keepLocked makes heard the merge buffer, cut to what one exchange can take,
// and remembers who was crowded out: the speakers in also (crowded out of an
// exchange that is being put back) and those of the fragments dropped now.
// Each speaker is remembered once, so the list is bounded by the people in
// the channel. Caller holds b.mu.
func (b *Brain) keepLocked(heard []fragment, also []string) {
	kept, dropped := fit(heard)
	b.heard = kept
	remember := func(speaker string) {
		if !slices.Contains(b.crowdedOut, speaker) {
			b.crowdedOut = append(b.crowdedOut, speaker)
		}
	}
	for _, speaker := range also {
		remember(speaker)
	}
	for _, f := range dropped {
		remember(f.speaker)
	}
}

// start takes everything heard so far as one exchange and counts the start
// against the per-minute cap. Beyond the cap it returns [ErrTooManyExchanges]
// and what was heard is dropped: the caller is told to ask again, and a buffer
// that kept growing under a flood would only make the next request larger.
//
// The crowded-out speakers go with the exchange only when one starts. A turn
// with nothing left to ask and a turn the cap refuses store nothing and answer
// nothing, so whoever was carried for the next exchange still is. For a
// refused turn that keeps the speakers of fragments dropped for length as
// well, whose words went with the buffer: more than is needed, and closed.
func (b *Brain) start() (asked, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	ask := asked{fragments: b.heard}
	b.heard = nil
	texts := make([]string, len(ask.fragments))
	for i, f := range ask.fragments {
		texts[i] = f.text
	}
	ask.text = strings.Join(texts, " ")
	if ask.text == "" {
		return asked{}, nil
	}
	now := b.now()
	recent := b.starts[:0]
	for _, at := range b.starts {
		if now.Sub(at) < startWindow {
			recent = append(recent, at)
		}
	}
	b.starts = recent
	if len(b.starts) >= maxStartsPerMinute {
		return asked{}, ErrTooManyExchanges
	}
	b.starts = append(b.starts, now)
	ask.crowdedOut, b.crowdedOut = b.crowdedOut, nil
	return ask, nil
}

// fit drops the oldest fragments until the texts of the rest, joined by
// spaces, are within the engine's message cap. It returns what is kept and
// what was dropped.
func fit(heard []fragment) (kept, dropped []fragment) {
	total := len(heard) - 1 // the joining spaces
	for _, h := range heard {
		total += utf8.RuneCountInString(h.text)
	}
	first := 0
	for len(heard)-first > 1 && total > planchat.MaxMessageRunes {
		total -= utf8.RuneCountInString(heard[first].text) + 1
		first++
	}
	return heard[first:], heard[:first]
}

// utterance is what was just heard: the last user message, trimmed and cut to
// the engine's message cap. The voice loop may append a system message after
// it, so "last message" is not it.
func utterance(messages []llm.Message) string {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role != llm.RoleUser {
			continue
		}
		text := strings.TrimSpace(messages[i].Text)
		if utf8.RuneCountInString(text) > planchat.MaxMessageRunes {
			text = strings.TrimSpace(string([]rune(text)[:planchat.MaxMessageRunes]))
		}
		return text
	}
	return ""
}

// terminal maps an exchange error no later turn can get past onto the reason
// the call ends with: a spent allowance or platform budget, and a Planning
// Voice Model that has no key the Tenant may use. Everything else — a provider
// hiccup, a busy slot, a timeout — is a failed turn; the next one may work.
func terminal(err error) (reason string, ok bool) {
	switch {
	case errors.Is(err, billing.ErrAllowanceExhausted):
		// The ceiling always travels wrapped with the allowance sentinel.
		if errors.Is(err, spend.ErrPlatformCeiling) {
			return ReasonPlatformBudgetExhausted, true
		}
		return ReasonAllowanceExhausted, true
	case errors.Is(err, llmbuild.ErrNoPlatformKeyEntitlement):
		return ReasonModelNoKey, true
	case errors.Is(err, planchat.ErrUnpricedOnPlatformKey):
		return ReasonModelUnpriced, true
	}
	return "", false
}

// neverStarted reports whether err is the turn's own cancellation reaching the
// engine before it ran the exchange. Once the engine runs, a cut is
// [planchat.ErrStopped] and the user row is in the thread; before that, the
// cancellation surfaces as the ctx error of whichever read it interrupted and
// nothing was stored.
func neverStarted(ctx context.Context, err error) bool {
	cause := ctx.Err()
	return cause != nil && errors.Is(err, cause) && !errors.Is(err, planchat.ErrStopped)
}

// speech is one turn's way out: the answer's deltas and, at most once and only
// before the first of them, the thinking cue. It serializes the two writers
// (the exchange and the cue timer) so the voice loop's sink sees one ordered
// stream, as it does from its own engine.
type speech struct {
	mu     sync.Mutex
	onText func(delta string) error
	spoke  bool // a delta or the cue went out
	cued   bool // the cue went out
	closed bool // the exchange returned; nothing may follow

	// onAnswer, when set, is called for every delta of the answer that is more
	// than white space, before the delta is forwarded. The cue is no such delta.
	onAnswer func()
}

// Text forwards one delta of the answer. Its error (the turn was cut, or the
// reply overran the spoken-text cap) goes back to the engine unchanged.
func (s *speech) Text(delta string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if delta != "" {
		s.spoke = true
	}
	if strings.TrimSpace(delta) != "" {
		s.cued = false // an answer followed the cue, if there was one
		if s.onAnswer != nil {
			s.onAnswer()
		}
	}
	if s.onText == nil {
		return nil
	}
	return s.onText(delta)
}

// Tool is the engine's per-tool event. A voice call shows nothing; the model
// is asked to say that it is looking something up.
func (s *speech) Tool(string, bool) {}

// cue speaks text if nothing was said yet. It goes to the voice loop only: the
// engine never sees it, so it is not part of the stored answer.
func (s *speech) cue(text string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.spoke || s.closed || s.onText == nil {
		return
	}
	s.spoke = true
	s.cued = true
	// A sink error means the turn is being cut; the exchange learns it from
	// its own ctx or its next delta.
	_ = s.onText(text)
}

// onlyCued reports whether the cue is all this turn said: it went out and no
// delta of an answer followed.
func (s *speech) onlyCued() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cued
}

// close ends the stream: a cue timer firing late finds it closed.
func (s *speech) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
}

// cueWhenSilent arms the thinking cue for one exchange: if out has said
// nothing when the delay is over, the Butler says it needs a moment. The
// returned stop must be called when the exchange returns; after it nothing
// more is written to out.
func (b *Brain) cueWhenSilent(ctx context.Context, out *speech) (stop func()) {
	if out.onText == nil || b.thinkingCue <= 0 {
		return out.close
	}
	quit := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer safego.Recover(ctx, safego.ComponentPlanningCall)
		select {
		case <-b.after(b.thinkingCue):
			if ctx.Err() == nil {
				out.cue(b.cueText())
			}
		case <-quit:
		case <-ctx.Done():
		}
	}()
	return func() {
		// Close the stream first: a timer that fires in this very moment finds
		// it closed, so a turn that just failed is not followed by a cue.
		out.close()
		close(quit)
		<-done
	}
}

// cueText is the thinking cue in the campaign's language. The trailing space
// lets the voice loop's sentence splitter close the sentence before the answer
// follows.
func (b *Brain) cueText() string {
	if b.german {
		return "Einen Moment. "
	}
	return "One moment. "
}

// failureText is what the Butler says when an exchange failed after the
// thinking cue, in the campaign's language. It is the voice loop's own
// fallback line for a Planning Call, which the loop no longer speaks once the
// cue went out.
func (b *Brain) failureText() string {
	if b.german {
		return "Entschuldige, das hat gerade nicht geklappt. Frag mich bitte noch einmal."
	}
	return "Sorry, that did not work. Please ask me again."
}

// Compile-time pins: the Brain is the engine the voice loop streams from, and
// the planning chat engine is what it drives.
var (
	_ agent.StreamingEngine = (*Brain)(nil)
	_ Exchanger             = (*planchat.Engine)(nil)
)
