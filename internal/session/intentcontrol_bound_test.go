package session_test

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// In split mode BoundCampaign reads the SAME intent row Stop acts on (#692):
// a pending, claimed or live start is bound to its Campaign — unlike Active,
// which is live-only — so a scoped Stop of a queued start is not refused.
func TestIntentControl_BoundCampaign_PendingClaimedLive(t *testing.T) {
	store := newFakeControlStore()
	ctl := newIntentControl(t, store)
	tenantID, campaignID := uuid.New(), uuid.New()

	if _, ok, err := ctl.BoundCampaign(context.Background(), tenantID); err != nil || ok {
		t.Fatalf("no intent: ok=%v err=%v, want false, nil", ok, err)
	}

	intent := store.add(tenantID, campaignID)
	for _, status := range []storage.VoiceSessionIntentStatus{storage.VoiceIntentPending, storage.VoiceIntentClaimed, storage.VoiceIntentLive} {
		store.intents_mu().Lock()
		store.intents[intent.ID].Status = status
		store.intents_mu().Unlock()
		got, ok, err := ctl.BoundCampaign(context.Background(), tenantID)
		if err != nil || !ok || got != campaignID {
			t.Fatalf("%s intent: BoundCampaign = %v, %v, %v; want %v, true, nil", status, got, ok, err, campaignID)
		}
	}
}

// failingLiveIntentStore fails the live-intent read with a non-NotFound error.
type failingLiveIntentStore struct{ *fakeControlStore }

var errIntentRead = errors.New("db down")

func (failingLiveIntentStore) GetLiveVoiceSessionIntentForTenant(context.Context, uuid.UUID) (storage.VoiceSessionIntent, error) {
	return storage.VoiceSessionIntent{}, errIntentRead
}

func TestIntentControl_BoundCampaign_ReadErrorIsReturned(t *testing.T) {
	ctl := newIntentControl(t, failingLiveIntentStore{newFakeControlStore()})
	if _, ok, err := ctl.BoundCampaign(context.Background(), uuid.New()); !errors.Is(err, errIntentRead) || ok {
		t.Fatalf("BoundCampaign ok=%v err=%v, want false and the read error", ok, err)
	}
}
