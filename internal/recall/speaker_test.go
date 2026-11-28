package recall

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/observe"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

// standInSpeaker is the absent player's Discord User id the Stand-in recalls for.
const standInSpeaker = "111222333444555666"

// TestForSpeaker_EmptySpeaker_IsNil: a Character with no bound player has no
// memory to recall, and the agent loop reads a nil MemoryRecaller as "no memory
// slot" — so the answer must be a true nil interface, not a typed nil.
func TestForSpeaker_EmptySpeaker_IsNil(t *testing.T) {
	r := newTestRecaller(t, &fakeEmbedder{vec: fixedVec()}, &fakeRetriever{},
		fakeSessions{campaignID: uuid.New(), active: true}, newFakeMetrics(), voiceevent.NewBus(), Config{})

	if got := r.ForSpeaker(""); got != nil {
		t.Fatalf("ForSpeaker(\"\") = %#v, want nil", got)
	}
}

// TestForSpeaker_PersonalOnly_NeverSearchesTheCampaign pins the Stand-in's memory
// rail (ADR-0066): it is served ONLY the chunks its player spoke in, scoped to
// the run context's Campaign, and neither world-context nor NPC-knowledge
// retrieval runs at all. The agentID is the Character's and is not consulted.
func TestForSpeaker_PersonalOnly_NeverSearchesTheCampaign(t *testing.T) {
	emb := &fakeEmbedder{vec: fixedVec()}
	ret := &fakeRetriever{
		speakerChunks: []storage.ChunkMatch{chunkMatch("I took the tower key."), chunkMatch("I owe the smith a favour.")},
		agentChunks:   []storage.ChunkMatch{chunkMatch("NPC knowledge.")},
		campChunks:    []storage.ChunkMatch{chunkMatch("World context.")},
	}
	m := newFakeMetrics()
	sess := fakeSessions{campaignID: uuid.New(), active: true}
	r := newTestRecaller(t, emb, ret, sess, m, voiceevent.NewBus(), Config{})

	mem := r.ForSpeaker(standInSpeaker).Recall(recallCtx(sess), "not-an-agent-uuid", "do you still have the key")

	if want := []string{"I took the tower key.", "I owe the smith a favour."}; !slices.Equal(mem.Personal, want) {
		t.Errorf("personal = %v, want %v", mem.Personal, want)
	}
	if len(mem.World) != 0 {
		t.Errorf("world = %v, want none (suppressed for a Stand-in)", mem.World)
	}
	if ret.campN() != 0 {
		t.Errorf("SearchChunksByCampaign calls = %d, want 0", ret.campN())
	}
	if ret.agentN() != 0 {
		t.Errorf("SearchChunksByAgent calls = %d, want 0", ret.agentN())
	}
	if ret.speakerN() != 1 {
		t.Fatalf("SearchChunksBySpeaker calls = %d, want 1", ret.speakerN())
	}
	if ret.speakerID != standInSpeaker {
		t.Errorf("searched speaker %q, want %q", ret.speakerID, standInSpeaker)
	}
	if ret.speakerCampaign != sess.campaignID {
		t.Errorf("searched campaign %s, want the run context's %s", ret.speakerCampaign, sess.campaignID)
	}
	if emb.callCount() != 1 {
		t.Errorf("embed calls = %d, want 1 (inline embed)", emb.callCount())
	}
	if m.count(observe.RecallMiss) != 1 || m.total() != 1 {
		t.Errorf("outcomes: miss=%d total=%d, want exactly one miss", m.count(observe.RecallMiss), m.total())
	}
}

// TestForSpeaker_SpeculationHit_ReusesTheVector: the speculation over partials
// serves the Stand-in too — its vector is reused (no second embed) — but the
// world chunks it prefetched are never handed out.
func TestForSpeaker_SpeculationHit_ReusesTheVector(t *testing.T) {
	emb := &fakeEmbedder{vec: fixedVec()}
	ret := &fakeRetriever{
		speakerChunks: []storage.ChunkMatch{chunkMatch("I took the tower key.")},
		campChunks:    []storage.ChunkMatch{chunkMatch("World context.")},
	}
	m := newFakeMetrics()
	bus := voiceevent.NewBus()
	sess := fakeSessions{campaignID: uuid.New(), active: true}
	r := newTestRecaller(t, emb, ret, sess, m, bus, Config{})

	bus.Publish(voiceevent.STTPartial{Text: "Do you still have the key?", UtteranceID: "u1"})
	waitSpeculated(t, r)
	prefetches := ret.campN() // the speculator's own world prefetch, before the turn

	mem := r.ForSpeaker(standInSpeaker).Recall(recallCtx(sess), uuid.NewString(), "do you still have the key")

	if emb.callCount() != 1 {
		t.Errorf("embed calls = %d, want 1 (the speculated vector is reused)", emb.callCount())
	}
	if !slices.Equal(ret.speakerVec, fixedVec()) {
		t.Errorf("searched with %v, want the speculated vector %v", ret.speakerVec, fixedVec())
	}
	if ret.campN() != prefetches {
		t.Errorf("the Stand-in recall searched the campaign: calls %d -> %d", prefetches, ret.campN())
	}
	if !slices.Equal(mem.Personal, []string{"I took the tower key."}) || len(mem.World) != 0 {
		t.Errorf("memory = %+v, want the speaker chunk as Personal and no World", mem)
	}
	if m.count(observe.RecallHit) != 1 || m.total() != 1 {
		t.Errorf("outcomes: hit=%d total=%d, want exactly one hit", m.count(observe.RecallHit), m.total())
	}
}

// TestForSpeaker_HitWithFailedWorldPrefetch_DoesNotRefetchWorld: an NPC's recall
// repairs a speculation whose world prefetch failed by searching the campaign
// inline. The Stand-in has no use for world chunks, so it must not.
func TestForSpeaker_HitWithFailedWorldPrefetch_DoesNotRefetchWorld(t *testing.T) {
	emb := &fakeEmbedder{vec: fixedVec()}
	ret := &fakeRetriever{
		campFailFirst: true,
		speakerChunks: []storage.ChunkMatch{chunkMatch("I took the tower key.")},
	}
	bus := voiceevent.NewBus()
	sess := fakeSessions{campaignID: uuid.New(), active: true}
	r := newTestRecaller(t, emb, ret, sess, newFakeMetrics(), bus, Config{})

	bus.Publish(voiceevent.STTPartial{Text: "Do you still have the key?", UtteranceID: "u1"})
	waitSpeculated(t, r)

	mem := r.ForSpeaker(standInSpeaker).Recall(recallCtx(sess), uuid.NewString(), "do you still have the key")

	if ret.campN() != 1 {
		t.Errorf("SearchChunksByCampaign calls = %d, want 1 (the speculator's failed prefetch only)", ret.campN())
	}
	if emb.callCount() != 1 {
		t.Errorf("embed calls = %d, want 1", emb.callCount())
	}
	if !slices.Equal(mem.Personal, []string{"I took the tower key."}) {
		t.Errorf("personal = %v", mem.Personal)
	}
}

// TestForSpeaker_Degrades: the MemoryRecaller contract holds for the Stand-in —
// a failing search, an over-budget embed or a missing session Identity yields
// zero Memory and one counted skip, never an error or a stall.
func TestForSpeaker_Degrades(t *testing.T) {
	sess := fakeSessions{campaignID: uuid.New(), active: true}
	cases := []struct {
		name string
		emb  *fakeEmbedder
		ret  *fakeRetriever
		ctx  context.Context
	}{
		{"search error", &fakeEmbedder{vec: fixedVec()}, &fakeRetriever{speakerErr: errors.New("db down")}, recallCtx(sess)},
		{"budget exceeded", &fakeEmbedder{block: true}, &fakeRetriever{}, recallCtx(sess)},
		{"no session identity", &fakeEmbedder{vec: fixedVec()}, &fakeRetriever{}, context.Background()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := newFakeMetrics()
			r := newTestRecaller(t, tc.emb, tc.ret, sess, m, voiceevent.NewBus(), Config{Budget: 50 * time.Millisecond})

			mem := r.ForSpeaker(standInSpeaker).Recall(tc.ctx, uuid.NewString(), "do you still have the key")

			if !mem.IsZero() {
				t.Errorf("memory = %+v, want zero", mem)
			}
			if m.count(observe.RecallSkip) != 1 || m.total() != 1 {
				t.Errorf("outcomes: skip=%d total=%d, want exactly one skip", m.count(observe.RecallSkip), m.total())
			}
			if tc.ret.campN() != 0 {
				t.Errorf("SearchChunksByCampaign calls = %d, want 0", tc.ret.campN())
			}
		})
	}
}

// TestForSpeaker_BargeCancel_ZeroMemoryNoCounter: a cancelled turn (a barge)
// yields nothing and counts nothing, as for an NPC (ADR-0042).
func TestForSpeaker_BargeCancel_ZeroMemoryNoCounter(t *testing.T) {
	m := newFakeMetrics()
	ret := &fakeRetriever{}
	sess := fakeSessions{campaignID: uuid.New(), active: true}
	r := newTestRecaller(t, &fakeEmbedder{vec: fixedVec()}, ret, sess, m, voiceevent.NewBus(), Config{})
	ctx, cancel := context.WithCancel(recallCtx(sess))
	cancel()

	mem := r.ForSpeaker(standInSpeaker).Recall(ctx, uuid.NewString(), "do you still have the key")

	if !mem.IsZero() || m.total() != 0 || ret.speakerN() != 0 {
		t.Errorf("barge: memory=%+v counted=%d searches=%d, want zero, 0, 0", mem, m.total(), ret.speakerN())
	}
}
