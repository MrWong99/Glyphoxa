package recall

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/observe"
	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/pkg/voice/embeddings"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

// --- fakes ---

type fakeEmbedder struct {
	mu    sync.Mutex
	calls int
	vec   []float32
	block bool  // block until ctx is done, then return ctx.Err()
	err   error // forced error
}

func (f *fakeEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	f.mu.Lock()
	f.calls++
	f.mu.Unlock()
	if f.block {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if f.err != nil {
		return nil, f.err
	}
	out := make([][]float32, len(texts))
	for i := range texts {
		out[i] = f.vec
	}
	return out, nil
}

func (f *fakeEmbedder) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

type fakeRetriever struct {
	mu                sync.Mutex
	byAgentCalls      int
	byCampCalls       int // SearchRecallWorldChunks (speculator prefetch)
	byWorldAgentCalls int // SearchRecallWorldChunksForAgent (inline/fallback)
	agentChunks       []storage.ChunkMatch
	campChunks        []storage.ChunkMatch
	worldAgentChunks  []storage.ChunkMatch // optional override; falls back to campChunks when nil
	agentErr          error
	campErr           error
	worldAgentErr     error
	campFailFirst     bool // fail only the FIRST SearchRecallWorldChunks call (a failed speculation prefetch)
	lastWorldAgentID  uuid.UUID

	// Stand-in memory (ADR-0066): the speaker-scoped search and what it was asked.
	bySpeakerCalls  int
	speakerChunks   []storage.ChunkMatch
	speakerErr      error
	speakerCampaign uuid.UUID
	speakerID       string
	speakerVec      []float32
}

func (f *fakeRetriever) SearchChunksByAgent(_ context.Context, _, _ uuid.UUID, _ []float32, _ int) ([]storage.ChunkMatch, error) {
	f.mu.Lock()
	f.byAgentCalls++
	f.mu.Unlock()
	if f.agentErr != nil {
		return nil, f.agentErr
	}
	return f.agentChunks, nil
}

func (f *fakeRetriever) SearchRecallWorldChunks(_ context.Context, _ uuid.UUID, _ []float32, _ int) ([]storage.ChunkMatch, error) {
	f.mu.Lock()
	f.byCampCalls++
	n := f.byCampCalls
	f.mu.Unlock()
	if f.campErr != nil {
		return nil, f.campErr
	}
	if f.campFailFirst && n == 1 {
		return nil, errors.New("world prefetch failed")
	}
	return f.campChunks, nil
}

func (f *fakeRetriever) SearchRecallWorldChunksForAgent(_ context.Context, _, agentID uuid.UUID, _ []float32, _ int) ([]storage.ChunkMatch, error) {
	f.mu.Lock()
	f.byWorldAgentCalls++
	f.lastWorldAgentID = agentID
	f.mu.Unlock()
	if f.worldAgentErr != nil {
		return nil, f.worldAgentErr
	}
	if f.campErr != nil {
		return nil, f.campErr
	}
	if f.worldAgentChunks != nil {
		return f.worldAgentChunks, nil
	}
	return f.campChunks, nil
}

func (f *fakeRetriever) SearchChunksBySpeaker(_ context.Context, campaignID uuid.UUID, discordUserID string, query []float32, _ int) ([]storage.ChunkMatch, error) {
	f.mu.Lock()
	f.bySpeakerCalls++
	f.speakerCampaign, f.speakerID, f.speakerVec = campaignID, discordUserID, query
	f.mu.Unlock()
	if f.speakerErr != nil {
		return nil, f.speakerErr
	}
	return f.speakerChunks, nil
}

func (f *fakeRetriever) speakerN() int { f.mu.Lock(); defer f.mu.Unlock(); return f.bySpeakerCalls }
func (f *fakeRetriever) agentN() int   { f.mu.Lock(); defer f.mu.Unlock(); return f.byAgentCalls }
func (f *fakeRetriever) campN() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.byCampCalls + f.byWorldAgentCalls
}
func (f *fakeRetriever) worldAgentN() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.byWorldAgentCalls
}

type fakeSessions struct {
	campaignID uuid.UUID
	active     bool
}

// Resolve models one live session for the speculative (bus) path (#487): it
// resolves ANY stamped SessionID to this test's campaign, so a partial published
// through the fwd bridge scopes its prefetch here.
func (f fakeSessions) Resolve(uuid.UUID) (storage.VoiceSession, bool) {
	if !f.active {
		return storage.VoiceSession{}, false
	}
	return storage.VoiceSession{ID: uuid.New(), CampaignID: f.campaignID}, true
}

// recallCtx builds a run context carrying the session Identity the per-turn
// Recall path reads its Campaign from (#487) — the ctx a manager-run turn
// descends from.
func recallCtx(sess fakeSessions) context.Context {
	return session.NewContext(context.Background(), session.Identity{CampaignID: sess.campaignID})
}

type fakeMetrics struct {
	mu     sync.Mutex
	counts map[observe.RecallOutcome]int
	durs   map[observe.RecallOutcome][]time.Duration
}

func newFakeMetrics() *fakeMetrics {
	return &fakeMetrics{
		counts: map[observe.RecallOutcome]int{},
		durs:   map[observe.RecallOutcome][]time.Duration{},
	}
}

func (f *fakeMetrics) MemoryRecall(o observe.RecallOutcome, d time.Duration) {
	f.mu.Lock()
	f.counts[o]++
	f.durs[o] = append(f.durs[o], d)
	f.mu.Unlock()
}

// durations returns the durations recorded for one outcome, in order (#604).
func (f *fakeMetrics) durations(o observe.RecallOutcome) []time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]time.Duration(nil), f.durs[o]...)
}

func (f *fakeMetrics) count(o observe.RecallOutcome) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.counts[o]
}

func (f *fakeMetrics) total() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, v := range f.counts {
		n += v
	}
	return n
}

// --- helpers ---

func testLogger() *slog.Logger { return slog.New(slog.DiscardHandler) }

func fixedVec() []float32 { return []float32{0.1, 0.2, 0.3} }

// chunkMatch builds a match with a fresh unique chunk id, so distinct chunks in a
// test never accidentally collide under the personal↔world dedup.
func chunkMatch(content string) storage.ChunkMatch {
	return storage.ChunkMatch{Chunk: storage.TranscriptChunk{ID: uuid.New(), Content: content}}
}

// chunkMatchID builds a match with a caller-chosen id, so a test can make the SAME
// chunk appear in both the personal and world result sets (the dedup case).
func chunkMatchID(id uuid.UUID, content string) storage.ChunkMatch {
	return storage.ChunkMatch{Chunk: storage.TranscriptChunk{ID: id, Content: content}}
}

// fakeClock is a deterministic clock + ctx-aware sleep seam: sleeping simply
// advances the clock, so rate-limit deferral is exercised without real waits.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock { return &fakeClock{t: time.Unix(1_700_000_000, 0)} }

func (c *fakeClock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }

func (c *fakeClock) sleep(_ context.Context, d time.Duration) error {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
	return nil
}

// stampedProc bridges the test's session bus onto a process bus stamping every
// partial with a session id (mirrors voiceevent.Forward / the Manager wiring,
// #487): the recaller subscribes to the process bus, tests publish on `bus`. The
// fake Resolve ignores the specific id, so the stamp only needs to be a valid uuid.
func stampedProc(t *testing.T, bus *voiceevent.Bus) *voiceevent.Bus {
	t.Helper()
	proc := voiceevent.NewBus()
	t.Cleanup(voiceevent.Forward(bus, proc, uuid.New().String()))
	return proc
}

func newTestRecaller(t *testing.T, emb embeddings.Provider, ret Retriever, sess Sessions, m Metrics, bus *voiceevent.Bus, cfg Config) *Recaller {
	t.Helper()
	r := New(emb, ret, sess, stampedProc(t, bus), m, testLogger(), cfg)
	t.Cleanup(r.Close)
	return r
}

// newSeamRecaller builds a recaller with injected now/sleep seams (set BEFORE the
// speculator starts, so no data race) for deterministic speculator-gating tests.
func newSeamRecaller(t *testing.T, emb embeddings.Provider, ret Retriever, sess Sessions, m Metrics, bus *voiceevent.Bus, cfg Config, clock *fakeClock) *Recaller {
	t.Helper()
	r := newRecaller(emb, ret, sess, m, testLogger(), cfg)
	r.now = clock.now
	r.sleep = clock.sleep
	r.start(stampedProc(t, bus))
	t.Cleanup(r.Close)
	return r
}

func waitSpeculated(t *testing.T, r *Recaller) {
	t.Helper()
	select {
	case <-r.speculated:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for a speculation pass")
	}
}

// --- tests ---

// TestRecall_NoPartials_InlineQueriesBothModes_CountsMiss pins the inline
// bounded-sync path (ADR-0042): with no speculation, Recall embeds the utterance
// and runs BOTH ANN modes, returns the chunks split by mode, and counts a miss.
func TestRecall_NoPartials_InlineQueriesBothModes_CountsMiss(t *testing.T) {
	emb := &fakeEmbedder{vec: fixedVec()}
	ret := &fakeRetriever{
		agentChunks: []storage.ChunkMatch{chunkMatch("I poured his ale.")},
		campChunks:  []storage.ChunkMatch{chunkMatch("A dragon flew over the pass.")},
	}
	m := newFakeMetrics()
	sess := fakeSessions{campaignID: uuid.New(), active: true}
	r := newTestRecaller(t, emb, ret, sess, m, voiceevent.NewBus(), Config{})

	mem := r.Recall(recallCtx(sess), uuid.NewString(), "do you remember the ale")

	if emb.callCount() != 1 {
		t.Errorf("embed calls = %d, want 1 (inline embed)", emb.callCount())
	}
	if ret.campN() != 1 || ret.agentN() != 1 {
		t.Errorf("want both ANN modes queried once: camp=%d agent=%d", ret.campN(), ret.agentN())
	}
	if len(mem.Personal) != 1 || mem.Personal[0] != "I poured his ale." {
		t.Errorf("personal = %v, want the NPC-knowledge chunk", mem.Personal)
	}
	if len(mem.World) != 1 || mem.World[0] != "A dragon flew over the pass." {
		t.Errorf("world = %v, want the world-context chunk", mem.World)
	}
	if m.count(observe.RecallMiss) != 1 || m.count(observe.RecallHit) != 0 {
		t.Errorf("outcomes: miss=%d hit=%d, want miss=1 hit=0", m.count(observe.RecallMiss), m.count(observe.RecallHit))
	}
}

// TestRecall_SpeculationHit_ReusesPrefetch_CountsHit pins the speculative path:
// a partial is embedded + world-prefetched off the turn; a matching final reuses
// the vector and prefetched world chunks, runs ONLY the deferred NPC-knowledge
// query, and counts a hit — no second embed.
func TestRecall_SpeculationHit_ReusesPrefetch_CountsHit(t *testing.T) {
	emb := &fakeEmbedder{vec: fixedVec()}
	ret := &fakeRetriever{
		agentChunks: []storage.ChunkMatch{chunkMatch("I served the knight last night.")},
		campChunks:  []storage.ChunkMatch{chunkMatch("Bandits on the north road.")},
	}
	m := newFakeMetrics()
	bus := voiceevent.NewBus()
	sess := fakeSessions{campaignID: uuid.New(), active: true}
	r := newTestRecaller(t, emb, ret, sess, m, bus, Config{})

	bus.Publish(voiceevent.STTPartial{Text: "Do you remember the knight?", UtteranceID: "u1"})
	waitSpeculated(t, r)

	if emb.callCount() != 1 {
		t.Fatalf("speculator embed calls = %d, want 1", emb.callCount())
	}
	if ret.campN() != 1 {
		t.Fatalf("world prefetch calls = %d, want 1", ret.campN())
	}
	if ret.agentN() != 0 {
		t.Fatalf("NPC-knowledge must be deferred during speech; byAgent = %d, want 0", ret.agentN())
	}

	mem := r.Recall(recallCtx(sess), uuid.NewString(), "do you remember the knight")

	if emb.callCount() != 1 {
		t.Errorf("embed called again on a hit: calls = %d, want 1", emb.callCount())
	}
	if ret.agentN() != 1 {
		t.Errorf("byAgent = %d, want exactly 1 (deferred NPC-knowledge at recall)", ret.agentN())
	}
	if ret.campN() != 1 {
		t.Errorf("world re-queried on a hit: byCamp = %d, want 1 (prefetch only)", ret.campN())
	}
	if len(mem.World) != 1 || mem.World[0] != "Bandits on the north road." {
		t.Errorf("world not reused from prefetch: %v", mem.World)
	}
	if len(mem.Personal) != 1 || mem.Personal[0] != "I served the knight last night." {
		t.Errorf("personal = %v", mem.Personal)
	}
	if m.count(observe.RecallHit) != 1 || m.count(observe.RecallMiss) != 0 {
		t.Errorf("outcomes: hit=%d miss=%d, want hit=1 miss=0", m.count(observe.RecallHit), m.count(observe.RecallMiss))
	}
}

// TestRecall_RecordsDurationWithOutcome pins the budget-headroom signal (#604):
// every counted recall carries how long it took, on BOTH the inline-miss path and
// the speculation-hit path — the two whose distance from the hard recall budget
// (500ms by default, ADR-0042) is the thing the histogram exists to show.
func TestRecall_RecordsDurationWithOutcome(t *testing.T) {
	// Miss: no speculation, so the full embed + both ANN searches run inline.
	emb := &fakeEmbedder{vec: fixedVec()}
	ret := &fakeRetriever{
		agentChunks: []storage.ChunkMatch{chunkMatch("personal")},
		campChunks:  []storage.ChunkMatch{chunkMatch("world")},
	}
	m := newFakeMetrics()
	sess := fakeSessions{campaignID: uuid.New(), active: true}
	r := newTestRecaller(t, emb, ret, sess, m, voiceevent.NewBus(), Config{})

	r.Recall(recallCtx(sess), uuid.NewString(), "do you remember the ale")

	missDurs := m.durations(observe.RecallMiss)
	if len(missDurs) != 1 {
		t.Fatalf("miss durations = %v, want exactly one", missDurs)
	}
	if missDurs[0] <= 0 {
		t.Errorf("miss duration = %v, want the elapsed recall time (> 0)", missDurs[0])
	}

	// Hit: a matching partial was prefetched, so only the deferred NPC-knowledge
	// query runs — still measured, because "a hit is free" is the claim the
	// histogram has to be able to falsify.
	emb2 := &fakeEmbedder{vec: fixedVec()}
	ret2 := &fakeRetriever{
		agentChunks: []storage.ChunkMatch{chunkMatch("personal")},
		campChunks:  []storage.ChunkMatch{chunkMatch("world")},
	}
	m2 := newFakeMetrics()
	bus := voiceevent.NewBus()
	r2 := newTestRecaller(t, emb2, ret2, sess, m2, bus, Config{})

	bus.Publish(voiceevent.STTPartial{Text: "Do you remember the knight?", UtteranceID: "u1"})
	waitSpeculated(t, r2)
	r2.Recall(recallCtx(sess), uuid.NewString(), "do you remember the knight")

	hitDurs := m2.durations(observe.RecallHit)
	if len(hitDurs) != 1 {
		t.Fatalf("hit durations = %v, want exactly one", hitDurs)
	}
	if hitDurs[0] <= 0 {
		t.Errorf("hit duration = %v, want the elapsed recall time (> 0)", hitDurs[0])
	}
}

// TestRecall_SpeculationMiss_FallsBackInline_CountsMiss pins that a final NOT
// matching the speculated partial re-embeds inline and counts a miss.
func TestRecall_SpeculationMiss_FallsBackInline_CountsMiss(t *testing.T) {
	emb := &fakeEmbedder{vec: fixedVec()}
	ret := &fakeRetriever{
		agentChunks: []storage.ChunkMatch{chunkMatch("personal")},
		campChunks:  []storage.ChunkMatch{chunkMatch("world")},
	}
	m := newFakeMetrics()
	bus := voiceevent.NewBus()
	sess := fakeSessions{campaignID: uuid.New(), active: true}
	r := newTestRecaller(t, emb, ret, sess, m, bus, Config{})

	bus.Publish(voiceevent.STTPartial{Text: "Do you remember the knight?", UtteranceID: "u1"})
	waitSpeculated(t, r)
	if emb.callCount() != 1 {
		t.Fatalf("speculator embed = %d, want 1", emb.callCount())
	}

	mem := r.Recall(recallCtx(sess), uuid.NewString(), "what about the golden crown")

	if emb.callCount() != 2 {
		t.Errorf("embed calls = %d, want 2 (speculation + inline miss)", emb.callCount())
	}
	if ret.agentN() != 1 {
		t.Errorf("byAgent = %d, want 1", ret.agentN())
	}
	if ret.campN() != 2 {
		t.Errorf("byCamp = %d, want 2 (prefetch + inline)", ret.campN())
	}
	if m.count(observe.RecallMiss) != 1 || m.count(observe.RecallHit) != 0 {
		t.Errorf("outcomes: miss=%d hit=%d, want miss=1 hit=0", m.count(observe.RecallMiss), m.count(observe.RecallHit))
	}
	_ = mem
}

// TestRecall_BudgetExceeded_DegradesToSkip pins the hard budget (ADR-0042): an
// embed that outlasts the budget yields zero Memory within ~budget and counts a
// skip.
func TestRecall_BudgetExceeded_DegradesToSkip(t *testing.T) {
	emb := &fakeEmbedder{block: true}
	m := newFakeMetrics()
	sess := fakeSessions{campaignID: uuid.New(), active: true}
	r := newTestRecaller(t, emb, &fakeRetriever{}, sess, m,
		voiceevent.NewBus(), Config{Budget: 50 * time.Millisecond})

	start := time.Now()
	mem := r.Recall(recallCtx(sess), uuid.NewString(), "do you remember the ale")
	elapsed := time.Since(start)

	if !mem.IsZero() {
		t.Errorf("want zero Memory on budget exceed, got %+v", mem)
	}
	if elapsed > 500*time.Millisecond {
		t.Errorf("recall took %v, want ~budget (50ms)", elapsed)
	}
	if m.count(observe.RecallSkip) != 1 {
		t.Errorf("skip = %d, want 1", m.count(observe.RecallSkip))
	}
}

// TestRecall_RetrieverError_DegradesToSkip pins the DB-down degradation: a
// retrieval error yields zero Memory and counts a skip.
func TestRecall_RetrieverError_DegradesToSkip(t *testing.T) {
	emb := &fakeEmbedder{vec: fixedVec()}
	ret := &fakeRetriever{campErr: errors.New("db down")}
	m := newFakeMetrics()
	sess := fakeSessions{campaignID: uuid.New(), active: true}
	r := newTestRecaller(t, emb, ret, sess, m, voiceevent.NewBus(), Config{})

	mem := r.Recall(recallCtx(sess), uuid.NewString(), "do you remember the ale")
	if !mem.IsZero() {
		t.Errorf("want zero Memory on retriever error, got %+v", mem)
	}
	if m.count(observe.RecallSkip) != 1 {
		t.Errorf("skip = %d, want 1", m.count(observe.RecallSkip))
	}
}

// TestRecall_BargeCancel_ZeroMemoryNoCounter pins that a barge (a cancelled turn
// ctx) yields zero Memory and counts NOTHING — not even a skip (ADR-0042): the
// turn is gone, so the recall is not a degradation to record.
func TestRecall_BargeCancel_ZeroMemoryNoCounter(t *testing.T) {
	emb := &fakeEmbedder{vec: fixedVec()}
	ret := &fakeRetriever{agentChunks: []storage.ChunkMatch{chunkMatch("x")}}
	m := newFakeMetrics()
	sess := fakeSessions{campaignID: uuid.New(), active: true}
	r := newTestRecaller(t, emb, ret, sess, m, voiceevent.NewBus(), Config{})

	ctx, cancel := context.WithCancel(recallCtx(sess))
	cancel() // barge cancelled the turn before recall started

	mem := r.Recall(ctx, uuid.NewString(), "do you remember the ale")
	if !mem.IsZero() {
		t.Errorf("want zero Memory on barge, got %+v", mem)
	}
	if m.total() != 0 {
		t.Errorf("a barge must count nothing; total outcomes = %d", m.total())
	}
	if emb.callCount() != 0 {
		t.Errorf("a barge must not embed; calls = %d", emb.callCount())
	}
}

// TestRecall_UnparseableAgentID_Skips pins the defensive guard: a non-uuid agent
// id yields zero Memory and counts a skip, never a panic.
func TestRecall_UnparseableAgentID_Skips(t *testing.T) {
	emb := &fakeEmbedder{vec: fixedVec()}
	m := newFakeMetrics()
	sess := fakeSessions{campaignID: uuid.New(), active: true}
	r := newTestRecaller(t, emb, &fakeRetriever{}, sess, m, voiceevent.NewBus(), Config{})

	mem := r.Recall(recallCtx(sess), "not-a-uuid", "do you remember the ale")
	if !mem.IsZero() {
		t.Errorf("want zero Memory for a bad agent id, got %+v", mem)
	}
	if m.count(observe.RecallSkip) != 1 {
		t.Errorf("skip = %d, want 1", m.count(observe.RecallSkip))
	}
	// The early exits are measured too (#604), or the skip histogram would be a
	// biased sample of only the slow skips — and "wiring bug" would be
	// indistinguishable from "budget elapsed" in the p95.
	if durs := m.durations(observe.RecallSkip); len(durs) != 1 || durs[0] < 0 {
		t.Errorf("skip durations = %v, want one non-negative sample", durs)
	}
	if emb.callCount() != 0 {
		t.Errorf("must not embed with a bad agent id; calls = %d", emb.callCount())
	}
}

// TestRecall_DedupsPersonalOutOfWorld pins finding 1a: a chunk the NPC
// participated in that ALSO lands in the campaign-wide top-k is dropped from World,
// so a fact is never framed both as personally witnessed AND as world context.
func TestRecall_DedupsPersonalOutOfWorld(t *testing.T) {
	shared := uuid.New()
	emb := &fakeEmbedder{vec: fixedVec()}
	ret := &fakeRetriever{
		agentChunks: []storage.ChunkMatch{chunkMatchID(shared, "I saw the ritual myself.")},
		campChunks: []storage.ChunkMatch{
			chunkMatchID(shared, "I saw the ritual myself."), // same chunk, campaign-wide
			chunkMatch("Bandits were spotted on the road."),  // world-only
		},
	}
	m := newFakeMetrics()
	sess := fakeSessions{campaignID: uuid.New(), active: true}
	r := newTestRecaller(t, emb, ret, sess, m, voiceevent.NewBus(), Config{})

	mem := r.Recall(recallCtx(sess), uuid.NewString(), "what happened at the ritual")

	if len(mem.Personal) != 1 || mem.Personal[0] != "I saw the ritual myself." {
		t.Errorf("personal = %v, want the witnessed chunk", mem.Personal)
	}
	if len(mem.World) != 1 || mem.World[0] != "Bandits were spotted on the road." {
		t.Errorf("world = %v, want ONLY the world-only chunk (participated chunk deduped out)", mem.World)
	}
}

// TestRecall_HitWithFailedPrefetch_FetchesWorldInline pins finding 3: when the
// speculation world prefetch failed (vector cached, worldOK false), a later hit
// reuses the vector (no re-embed) and fetches world inline within the budget rather
// than silently returning empty world — still counting a hit.
func TestRecall_HitWithFailedPrefetch_FetchesWorldInline(t *testing.T) {
	emb := &fakeEmbedder{vec: fixedVec()}
	ret := &fakeRetriever{
		campFailFirst: true, // the speculation world prefetch fails
		agentChunks:   []storage.ChunkMatch{chunkMatch("I served the duke.")},
		campChunks:    []storage.ChunkMatch{chunkMatch("The duke rides north.")},
	}
	m := newFakeMetrics()
	bus := voiceevent.NewBus()
	sess := fakeSessions{campaignID: uuid.New(), active: true}
	r := newTestRecaller(t, emb, ret, sess, m, bus, Config{})

	bus.Publish(voiceevent.STTPartial{Text: "Do you remember the duke?", UtteranceID: "u1"})
	waitSpeculated(t, r)
	if emb.callCount() != 1 {
		t.Fatalf("speculator embed = %d, want 1", emb.callCount())
	}
	if ret.campN() != 1 {
		t.Fatalf("byCamp = %d, want 1 (the failed prefetch)", ret.campN())
	}

	mem := r.Recall(recallCtx(sess), uuid.NewString(), "do you remember the duke")

	if emb.callCount() != 1 {
		t.Errorf("a hit must not re-embed; calls = %d, want 1", emb.callCount())
	}
	if ret.campN() != 2 {
		t.Errorf("byCamp = %d, want 2 (failed prefetch + inline hit-fetch)", ret.campN())
	}
	if len(mem.World) != 1 || mem.World[0] != "The duke rides north." {
		t.Errorf("world not fetched inline after a failed prefetch: %v", mem.World)
	}
	if len(mem.Personal) != 1 {
		t.Errorf("personal = %v", mem.Personal)
	}
	if m.count(observe.RecallHit) != 1 {
		t.Errorf("hit = %d, want 1", m.count(observe.RecallHit))
	}
}

// TestSpeculator_SkipsShortPartials pins the ≥3-word gate: a one/two-word interim
// carries no retrieval signal and must not embed.
func TestSpeculator_SkipsShortPartials(t *testing.T) {
	emb := &fakeEmbedder{vec: fixedVec()}
	bus := voiceevent.NewBus()
	sess := fakeSessions{campaignID: uuid.New(), active: true}
	r := newSeamRecaller(t, emb, &fakeRetriever{}, sess,
		newFakeMetrics(), bus, Config{}, newFakeClock())

	bus.Publish(voiceevent.STTPartial{Text: "do you", UtteranceID: "u1"}) // 2 words
	waitSpeculated(t, r)
	if emb.callCount() != 0 {
		t.Errorf("a short partial embedded; calls = %d, want 0", emb.callCount())
	}
}

// TestSpeculator_SkipsUnchangedNorm pins the changed-since-last-embed gate: a
// partial whose normalized form equals the last embed is skipped even inside the
// interval window.
func TestSpeculator_SkipsUnchangedNorm(t *testing.T) {
	emb := &fakeEmbedder{vec: fixedVec()}
	bus := voiceevent.NewBus()
	sess := fakeSessions{campaignID: uuid.New(), active: true}
	r := newSeamRecaller(t, emb, &fakeRetriever{}, sess,
		newFakeMetrics(), bus, Config{}, newFakeClock())

	bus.Publish(voiceevent.STTPartial{Text: "Do you remember the knight?", UtteranceID: "u1"})
	waitSpeculated(t, r)
	if emb.callCount() != 1 {
		t.Fatalf("first embed = %d, want 1", emb.callCount())
	}

	// Same normalized text (different case/punct) → unchanged → skip.
	bus.Publish(voiceevent.STTPartial{Text: "do you remember the knight.", UtteranceID: "u1"})
	waitSpeculated(t, r)
	if emb.callCount() != 1 {
		t.Errorf("an unchanged-norm partial re-embedded; calls = %d, want 1", emb.callCount())
	}
}

// TestSpeculator_RateLimitDefersNotDrops pins finding 2 + the ≥200ms spacing gate:
// a NEW candidate arriving inside the interval window is DEFERRED and embedded once
// the interval elapses — never dropped (the last pre-final partial must still
// speculate). Driven through the injected now/sleep clock so it is deterministic.
func TestSpeculator_RateLimitDefersNotDrops(t *testing.T) {
	emb := &fakeEmbedder{vec: fixedVec()}
	bus := voiceevent.NewBus()
	sess := fakeSessions{campaignID: uuid.New(), active: true}
	r := newSeamRecaller(t, emb, &fakeRetriever{}, sess,
		newFakeMetrics(), bus, Config{}, newFakeClock())

	bus.Publish(voiceevent.STTPartial{Text: "do you remember the knight.", UtteranceID: "u1"})
	waitSpeculated(t, r)
	if emb.callCount() != 1 {
		t.Fatalf("first embed = %d, want 1", emb.callCount())
	}

	// New text within the window (clock not advanced): deferred, not dropped.
	bus.Publish(voiceevent.STTPartial{Text: "do you recall the golden crown.", UtteranceID: "u1"})
	waitSpeculated(t, r)
	if emb.callCount() != 2 {
		t.Errorf("a rate-limited candidate was dropped; calls = %d, want 2 (deferred then embedded)", emb.callCount())
	}
}

// TestMailbox_LatestWins pins the per-session 1-slot latest-wins mailbox under
// a partial flood: within one session only the newest text survives, while two
// concurrent sessions keep independent mailboxes without overwriting each other
// (#691). Tests the mailbox directly (before start) so it is deterministic.
func TestMailbox_LatestWins(t *testing.T) {
	sess := fakeSessions{campaignID: uuid.New(), active: true}
	r := newRecaller(&fakeEmbedder{}, &fakeRetriever{}, sess,
		newFakeMetrics(), testLogger(), Config{})
	t.Cleanup(r.cancel)

	r.onPartial(voiceevent.STTPartial{SessionID: "sess-a", Text: "one"})
	r.onPartial(voiceevent.STTPartial{SessionID: "sess-b", Text: "alpha"})
	r.onPartial(voiceevent.STTPartial{SessionID: "sess-a", Text: "two"})
	r.onPartial(voiceevent.STTPartial{SessionID: "sess-a", Text: "three"})
	r.onPartial(voiceevent.STTPartial{SessionID: "sess-b", Text: "beta"})

	gotA, _, okA := r.takePendingFor("sess-a")
	if !okA || gotA != "three" {
		t.Errorf("takePendingFor(sess-a) = (%q, %v), want (three, true) — latest wins", gotA, okA)
	}
	if _, _, ok := r.takePendingFor("sess-a"); ok {
		t.Error("sess-a mailbox not empty after a drain")
	}
	gotB, _, okB := r.takePendingFor("sess-b")
	if !okB || gotB != "beta" {
		t.Errorf("takePendingFor(sess-b) = (%q, %v), want (beta, true) — independent per-session mailbox", gotB, okB)
	}
	if _, _, ok := r.takePendingFor("sess-b"); ok {
		t.Error("sess-b mailbox not empty after a drain")
	}
}

// TestRecall_BudgetObservabilityLogsWarn pins #691's recall-budget WARN logs:
//   - a completed recall exceeding 75% of its budget logs "memory recall approached budget"
//     with structured campaign_id, outcome, elapsed, and budget fields;
//   - a fast completed recall below 75% emits no WARN;
//   - a timed-out recall logs "memory recall skipped: budget exceeded" with
//     structured campaign_id, elapsed, and budget fields;
//   - a barge cancellation remains silent.
func TestRecall_BudgetObservabilityLogsWarn(t *testing.T) {
	t.Run("approached budget emits WARN", func(t *testing.T) {
		logs := &syncBuffer{}
		emb := &slowEmbedder{delay: 160 * time.Millisecond}
		ret := &fakeRetriever{
			agentChunks: []storage.ChunkMatch{chunkMatch("personal")},
			campChunks:  []storage.ChunkMatch{chunkMatch("world")},
		}
		sess := fakeSessions{campaignID: uuid.New(), active: true}
		r := New(emb, ret, sess, stampedProc(t, voiceevent.NewBus()), newFakeMetrics(),
			slog.New(slog.NewTextHandler(logs, nil)), Config{Budget: 200 * time.Millisecond})
		t.Cleanup(r.Close)

		mem := r.Recall(recallCtx(sess), uuid.NewString(), "do you remember the dragon")
		if mem.IsZero() {
			t.Fatal("expected recall to complete within budget")
		}
		out := logs.String()
		if !strings.Contains(out, "memory recall approached budget") || !strings.Contains(out, sess.campaignID.String()) {
			t.Errorf("expected approached-budget WARN with campaign_id, got:\n%s", out)
		}
	})

	t.Run("fast recall below threshold emits no WARN", func(t *testing.T) {
		logs := &syncBuffer{}
		emb := &fakeEmbedder{vec: fixedVec()}
		ret := &fakeRetriever{agentChunks: []storage.ChunkMatch{chunkMatch("personal")}}
		sess := fakeSessions{campaignID: uuid.New(), active: true}
		r := New(emb, ret, sess, stampedProc(t, voiceevent.NewBus()), newFakeMetrics(),
			slog.New(slog.NewTextHandler(logs, nil)), Config{Budget: time.Second})
		t.Cleanup(r.Close)

		_ = r.Recall(recallCtx(sess), uuid.NewString(), "do you remember the dragon")
		if out := logs.String(); out != "" {
			t.Errorf("fast recall logged unexpected warning:\n%s", out)
		}
	})

	t.Run("budget exceeded logs structured timeout WARN", func(t *testing.T) {
		logs := &syncBuffer{}
		emb := &fakeEmbedder{block: true}
		sess := fakeSessions{campaignID: uuid.New(), active: true}
		r := New(emb, &fakeRetriever{}, sess, stampedProc(t, voiceevent.NewBus()), newFakeMetrics(),
			slog.New(slog.NewTextHandler(logs, nil)), Config{Budget: 30 * time.Millisecond})
		t.Cleanup(r.Close)

		mem := r.Recall(recallCtx(sess), uuid.NewString(), "do you remember the dragon")
		if !mem.IsZero() {
			t.Fatalf("expected zero Memory on timeout, got %+v", mem)
		}
		out := logs.String()
		if !strings.Contains(out, "memory recall skipped: budget exceeded") || !strings.Contains(out, sess.campaignID.String()) {
			t.Errorf("expected budget-exceeded WARN with campaign_id, got:\n%s", out)
		}
	})

	t.Run("barge cancellation stays silent", func(t *testing.T) {
		logs := &syncBuffer{}
		sess := fakeSessions{campaignID: uuid.New(), active: true}
		r := New(&fakeEmbedder{vec: fixedVec()}, &fakeRetriever{}, sess, stampedProc(t, voiceevent.NewBus()), newFakeMetrics(),
			slog.New(slog.NewTextHandler(logs, nil)), Config{Budget: 200 * time.Millisecond})
		t.Cleanup(r.Close)

		ctx, cancel := context.WithCancel(recallCtx(sess))
		cancel()
		mem := r.Recall(ctx, uuid.NewString(), "do you remember the dragon")
		if !mem.IsZero() {
			t.Fatalf("expected zero Memory on barge cancel, got %+v", mem)
		}
		if out := logs.String(); out != "" {
			t.Errorf("barge cancellation logged unexpected warning:\n%s", out)
		}
	})
}

type slowEmbedder struct {
	delay time.Duration
}

func (s *slowEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	t := time.NewTimer(s.delay)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-t.C:
	}
	out := make([][]float32, len(texts))
	for i := range out {
		out[i] = fixedVec()
	}
	return out, nil
}

// multiSessions resolves distinct stamped SessionIDs to distinct campaigns — the
// registry stand-in for the #487 speculation isolation test.
type multiSessions struct{ live map[uuid.UUID]uuid.UUID }

func (m multiSessions) Resolve(id uuid.UUID) (storage.VoiceSession, bool) {
	camp, ok := m.live[id]
	if !ok {
		return storage.VoiceSession{}, false
	}
	return storage.VoiceSession{ID: id, CampaignID: camp}, true
}

// TestRecall_SpeculationScopedToPartialSession is the #487 recall isolation
// invariant: session A's partial prefetches for campaign A, so a Recall running
// in campaign B (its run-context Identity) must NOT reuse A's prefetch — it
// misses and re-embeds inline, scoped to B. No cross-session leakage.
func TestRecall_SpeculationScopedToPartialSession(t *testing.T) {
	sidA, sidB := uuid.New(), uuid.New()
	campA, campB := uuid.New(), uuid.New()
	sess := multiSessions{live: map[uuid.UUID]uuid.UUID{sidA: campA, sidB: campB}}

	emb := &fakeEmbedder{vec: fixedVec()}
	ret := &fakeRetriever{
		agentChunks: []storage.ChunkMatch{chunkMatch("b-personal")},
		campChunks:  []storage.ChunkMatch{chunkMatch("b-world")},
	}
	m := newFakeMetrics()
	busA := voiceevent.NewBus()
	proc := voiceevent.NewBus()
	t.Cleanup(voiceevent.Forward(busA, proc, sidA.String()))
	r := New(emb, ret, sess, proc, m, testLogger(), Config{})
	t.Cleanup(r.Close)

	// Session A speculates on its partial (prefetch scoped to campaign A).
	busA.Publish(voiceevent.STTPartial{Text: "do you remember the knight.", UtteranceID: "u1"})
	waitSpeculated(t, r)
	if emb.callCount() != 1 || ret.campN() != 1 {
		t.Fatalf("speculation embed=%d campN=%d, want 1/1", emb.callCount(), ret.campN())
	}

	// A Recall in campaign B with the SAME normalized text must miss A's prefetch
	// (different campaign) and re-embed inline for B.
	ctxB := session.NewContext(context.Background(), session.Identity{SessionID: sidB, CampaignID: campB})
	mem := r.Recall(ctxB, uuid.NewString(), "do you remember the knight")

	if emb.callCount() != 2 {
		t.Errorf("embed calls = %d, want 2 (A's prefetch not reused by B — re-embedded)", emb.callCount())
	}
	if m.count(observe.RecallMiss) != 1 || m.count(observe.RecallHit) != 0 {
		t.Errorf("outcomes: miss=%d hit=%d, want miss=1 hit=0 (no cross-session hit)", m.count(observe.RecallMiss), m.count(observe.RecallHit))
	}
	_ = mem
}

// TestRecall_SpeculationHit_ExcludedAgentTriggersPerAgentWorldQuery pins #902:
// when a prefetched world chunk lists the target NPC in ExcludedAgentIDs, Recall
// must NOT reuse the prefetched world slice (which would leak detached memory or
// shrink below top-k); instead it queries SearchRecallWorldChunksForAgent for
// that NPC while still reusing the prefetched vector (no re-embed). When a
// prefetched chunk excludes a DIFFERENT NPC, Recall reuses the prefetch at zero
// extra latency.
func TestRecall_SpeculationHit_ExcludedAgentTriggersPerAgentWorldQuery(t *testing.T) {
	detachedNPC := uuid.New()
	otherNPC := uuid.New()

	excludedChunk := storage.ChunkMatch{
		Chunk: storage.TranscriptChunk{
			ID:               uuid.New(),
			Content:          "Detached secret for detachedNPC.",
			ExcludedAgentIDs: []uuid.UUID{detachedNPC},
		},
	}
	replacementChunk := chunkMatch("Clean world context.")

	emb := &fakeEmbedder{vec: fixedVec()}
	ret := &fakeRetriever{
		agentChunks:      nil,
		campChunks:       []storage.ChunkMatch{excludedChunk},
		worldAgentChunks: []storage.ChunkMatch{replacementChunk},
	}
	m := newFakeMetrics()
	bus := voiceevent.NewBus()
	sess := fakeSessions{campaignID: uuid.New(), active: true}
	r := newTestRecaller(t, emb, ret, sess, m, bus, Config{})

	bus.Publish(voiceevent.STTPartial{Text: "Do you remember the secret?", UtteranceID: "u1"})
	waitSpeculated(t, r)

	// 1) Other NPC is NOT in ExcludedAgentIDs -> reuses prefetched world chunks,
	// zero calls to SearchRecallWorldChunksForAgent.
	memOther := r.Recall(recallCtx(sess), otherNPC.String(), "do you remember the secret")
	if ret.worldAgentN() != 0 {
		t.Errorf("otherNPC triggered SearchRecallWorldChunksForAgent (%d calls), want 0", ret.worldAgentN())
	}
	if len(memOther.World) != 1 || memOther.World[0] != excludedChunk.Chunk.Content {
		t.Errorf("otherNPC world = %v, want prefetched chunk", memOther.World)
	}

	// 2) Detached NPC IS in ExcludedAgentIDs -> calls SearchRecallWorldChunksForAgent
	// without re-embedding, returning the clean per-agent top-k.
	memDetached := r.Recall(recallCtx(sess), detachedNPC.String(), "do you remember the secret")
	if emb.callCount() != 1 {
		t.Errorf("embed calls = %d, want 1 (vector reused from speculation)", emb.callCount())
	}
	if ret.worldAgentN() != 1 {
		t.Errorf("worldAgentN = %d, want 1", ret.worldAgentN())
	}
	if ret.lastWorldAgentID != detachedNPC {
		t.Errorf("lastWorldAgentID = %s, want %s", ret.lastWorldAgentID, detachedNPC)
	}
	if len(memDetached.World) != 1 || memDetached.World[0] != replacementChunk.Chunk.Content {
		t.Errorf("detachedNPC world = %v, want clean replacement chunk %q", memDetached.World, replacementChunk.Chunk.Content)
	}
	if m.count(observe.RecallHit) != 2 {
		t.Errorf("hits = %d, want 2", m.count(observe.RecallHit))
	}
}
