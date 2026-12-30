package wirenpc

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

// erroringConsentStore fails every write, to pin the storage-failure path.
type erroringConsentStore struct{}

func (erroringConsentStore) ListTapeConsent(context.Context, uuid.UUID) ([]string, error) {
	return nil, nil
}
func (erroringConsentStore) UpsertTapeConsent(context.Context, uuid.UUID, string) error {
	return errors.New("db down")
}
func (erroringConsentStore) DeleteTapeConsent(context.Context, uuid.UUID, string) error {
	return errors.New("db down")
}

func captureConsent(bus *voiceevent.Bus) *[]voiceevent.TapeConsentChanged {
	var got []voiceevent.TapeConsentChanged
	voiceevent.On(bus, func(e voiceevent.TapeConsentChanged) { got = append(got, e) })
	return &got
}

// TestApplyTapeConsent_Grant pins the grant path (#306): the row is written and
// TapeConsentChanged{Granted:true} is published AFTER the write, with a reply.
func TestApplyTapeConsent_Grant(t *testing.T) {
	store := newFakeConsentStore()
	bus := voiceevent.NewBus()
	events := captureConsent(bus)
	cid := uuid.New()

	reply, ok := ApplyTapeConsent(context.Background(), store, BusPublisher{Bus: bus}, time.Now, discardLog(), tapeGrantCustomID(cid), "player-42")
	if !ok || reply == "" {
		t.Fatalf("apply = (%q, %v), want a reply and ok", reply, ok)
	}
	if store.upserts != 1 {
		t.Fatalf("upserts = %d, want 1", store.upserts)
	}
	if got, _ := store.ListTapeConsent(context.Background(), cid); len(got) != 1 || got[0] != "player-42" {
		t.Fatalf("consent row not written: %v", got)
	}
	if len(*events) != 1 || !(*events)[0].Granted || (*events)[0].SpeakerID != "player-42" || (*events)[0].CampaignID != cid.String() {
		t.Fatalf("event = %+v, want one grant for player-42 on %s", *events, cid)
	}
}

// TestApplyTapeConsent_Revoke pins the revoke path: the row is deleted and
// TapeConsentChanged{Granted:false} is published.
func TestApplyTapeConsent_Revoke(t *testing.T) {
	store := newFakeConsentStore()
	cid := uuid.New()
	store.set(cid, "player-7")
	bus := voiceevent.NewBus()
	events := captureConsent(bus)

	reply, ok := ApplyTapeConsent(context.Background(), store, BusPublisher{Bus: bus}, time.Now, discardLog(), tapeRevokeCustomID(cid), "player-7")
	if !ok || reply == "" {
		t.Fatalf("apply = (%q, %v), want a reply and ok", reply, ok)
	}
	if store.deletes != 1 {
		t.Fatalf("deletes = %d, want 1", store.deletes)
	}
	if got, _ := store.ListTapeConsent(context.Background(), cid); len(got) != 0 {
		t.Fatalf("consent row not deleted: %v", got)
	}
	if len(*events) != 1 || (*events)[0].Granted {
		t.Fatalf("events = %+v, want one revoke", *events)
	}
}

// TestApplyTapeConsent_ForeignButtonIgnored pins that a non-tape custom id is not
// ours: ok=false, no storage or bus touched.
func TestApplyTapeConsent_ForeignButtonIgnored(t *testing.T) {
	store := newFakeConsentStore()
	bus := voiceevent.NewBus()
	events := captureConsent(bus)

	if _, ok := ApplyTapeConsent(context.Background(), store, BusPublisher{Bus: bus}, time.Now, discardLog(), "gx:mute:agent:123", "p1"); ok {
		t.Fatalf("ok = true for a foreign button, want false")
	}
	if store.upserts+store.deletes != 0 || len(*events) != 0 {
		t.Fatalf("foreign button touched state")
	}
}

// TestApplyTapeConsent_StorageFailurePublishesNothing pins that a failed durable
// write publishes nothing (the live tape must not diverge from the unchanged DB)
// but still owns the interaction (ok=true, apologetic reply).
func TestApplyTapeConsent_StorageFailurePublishesNothing(t *testing.T) {
	store := erroringConsentStore{}
	bus := voiceevent.NewBus()
	events := captureConsent(bus)

	var logbuf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logbuf, &slog.HandlerOptions{Level: slog.LevelError}))

	reply, ok := ApplyTapeConsent(context.Background(), store, BusPublisher{Bus: bus}, time.Now, log, tapeGrantCustomID(uuid.New()), "p9")
	if !ok || reply != tapeConsentFailedReply {
		t.Fatalf("apply = (%q, %v), want the failure reply and ok", reply, ok)
	}
	if len(*events) != 0 {
		t.Fatalf("published on storage failure: %+v", *events)
	}
	// The operator must be able to diagnose the failure (finding 4): it is logged.
	if !strings.Contains(logbuf.String(), "consent") {
		t.Fatalf("storage failure not logged; log = %q", logbuf.String())
	}
}

// deadlineConsentStore records whether each write carried a deadline.
type deadlineConsentStore struct {
	erroringConsentStore
	deadline time.Time
	bounded  bool
}

func (d *deadlineConsentStore) UpsertTapeConsent(ctx context.Context, _ uuid.UUID, _ string) error {
	d.deadline, d.bounded = ctx.Deadline()
	return nil
}

// TestApplyTapeConsentPress_BoundsTheWrite (S12): a button press replies only
// after the consent write, so the write must finish inside Discord's 3s window.
func TestApplyTapeConsentPress_BoundsTheWrite(t *testing.T) {
	store := &deadlineConsentStore{}
	if _, ok := ApplyTapeConsentPress(store, nil, discardLog(), tapeGrantCustomID(uuid.New()), "player-1"); !ok {
		t.Fatal("ApplyTapeConsentPress did not recognise a grant button")
	}
	if !store.bounded {
		t.Fatal("consent write ran without a deadline")
	}
	if left := time.Until(store.deadline); left > TapeConsentTimeout || TapeConsentTimeout >= 3*time.Second {
		t.Errorf("deadline %s away (timeout %s), want under Discord's 3s interaction window", left, TapeConsentTimeout)
	}
}

type revokingConsentStore struct {
	*fakeConsentStore
	revokedCampaign uuid.UUID
	revokedSpeaker  string
	keysToReturn    []string
	deletedCount    int
	revokeErr       error
}

func (r *revokingConsentStore) TakeSpeakerCandidates(_ context.Context, campaignID uuid.UUID, speakerID string) ([]string, int, error) {
	r.revokedCampaign = campaignID
	r.revokedSpeaker = speakerID
	if r.revokeErr != nil {
		return nil, 0, r.revokeErr
	}
	return r.keysToReturn, r.deletedCount, nil
}

type recordingBlobDeleter struct {
	deleted []string
	failKey string
}

func (d *recordingBlobDeleter) Delete(_ context.Context, key string) error {
	if key == d.failKey {
		return errors.New("s3 transient error")
	}
	d.deleted = append(d.deleted, key)
	return nil
}

// TestApplyTapeConsentWithBlobs_RevokeDeletesCandidatesAndBlobs (#694, ADR-0051
// amendment): revoking consent removes unpromoted candidates containing that
// speaker and drops their blobs, while keeping the revocation reply successful
// even if one blob drop fails (boot orphan sweep reclaims stragglers).
func TestApplyTapeConsentWithBlobs_RevokeDeletesCandidatesAndBlobs(t *testing.T) {
	cid := uuid.New()
	base := newFakeConsentStore()
	base.set(cid, "player-7")
	store := &revokingConsentStore{
		fakeConsentStore: base,
		keysToReturn:     []string{"clip/a.wav", "img/a.png", "clip/b.wav"},
		deletedCount:     2,
	}
	blobs := &recordingBlobDeleter{failKey: "img/a.png"}
	bus := voiceevent.NewBus()
	events := captureConsent(bus)

	var logbuf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logbuf, &slog.HandlerOptions{Level: slog.LevelError}))

	reply, ok := ApplyTapeConsentWithBlobs(context.Background(), store, blobs, BusPublisher{Bus: bus}, time.Now, log, tapeRevokeCustomID(cid), "player-7")
	if !ok || reply != tapeConsentRevokedReply {
		t.Fatalf("apply = (%q, %v), want revoked reply and ok", reply, ok)
	}
	if store.revokedCampaign != cid || store.revokedSpeaker != "player-7" {
		t.Fatalf("TakeSpeakerCandidates called with (%s, %q), want (%s, player-7)", store.revokedCampaign, store.revokedSpeaker, cid)
	}
	if len(blobs.deleted) != 2 || blobs.deleted[0] != "clip/a.wav" || blobs.deleted[1] != "clip/b.wav" {
		t.Fatalf("deleted blobs = %v, want [clip/a.wav clip/b.wav]", blobs.deleted)
	}
	if len(*events) != 1 || (*events)[0].Granted {
		t.Fatalf("events = %+v, want one revoke event", *events)
	}
	if !strings.Contains(logbuf.String(), "orphan sweep") {
		t.Fatalf("expected failed blob drop to be logged for orphan sweep, got %q", logbuf.String())
	}
}

// TestApplyTapeConsentWithBlobs_GrantDoesNotRevokeCandidates pins that granting
// consent never invokes candidate deletion.
func TestApplyTapeConsentWithBlobs_GrantDoesNotRevokeCandidates(t *testing.T) {
	cid := uuid.New()
	store := &revokingConsentStore{
		fakeConsentStore: newFakeConsentStore(),
		keysToReturn:     []string{"clip/a.wav"},
		deletedCount:     1,
	}
	blobs := &recordingBlobDeleter{}

	reply, ok := ApplyTapeConsentWithBlobs(context.Background(), store, blobs, nil, time.Now, discardLog(), tapeGrantCustomID(cid), "player-7")
	if !ok || reply != tapeConsentGrantedReply {
		t.Fatalf("apply = (%q, %v), want granted reply and ok", reply, ok)
	}
	if store.revokedSpeaker != "" || len(blobs.deleted) != 0 {
		t.Fatalf("grant unexpectedly revoked candidates or deleted blobs: speaker=%q deleted=%v", store.revokedSpeaker, blobs.deleted)
	}
}

// TestTapeConsentReplies_CoverRecordingsAndHighlights pins ADR-0081 copy: both
// grant and revoke replies tell players the shared consent covers both Session
// Recordings and Session Highlights.
func TestTapeConsentReplies_CoverRecordingsAndHighlights(t *testing.T) {
	for name, reply := range map[string]string{
		"grant":  tapeConsentGrantedReply,
		"revoke": tapeConsentRevokedReply,
	} {
		if !strings.Contains(reply, "Session Recordings") || !strings.Contains(reply, "Session Highlights") {
			t.Errorf("%s reply = %q, want both Session Recordings and Session Highlights", name, reply)
		}
	}
}
