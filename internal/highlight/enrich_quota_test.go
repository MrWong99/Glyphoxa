package highlight

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/billing"
	"github.com/MrWong99/Glyphoxa/internal/billing/billingtest"
	"github.com/MrWong99/Glyphoxa/internal/imagegen"
	"github.com/MrWong99/Glyphoxa/internal/limits"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/pkg/voice/soundgen"
)

// blobQuotaRefusal is what blob.Postgres.Put returns for a Tenant at its
// max_blob_bytes Plan Limit (ADR-0069).
func blobQuotaRefusal() error {
	return &limits.ExceededError{Resource: limits.MaxBlobBytes, Limit: 256 << 20, Used: 256 << 20}
}

// TestEnrichImageHandler_BlobQuotaRefusal_IsTerminal pins that a Tenant at its
// blob Plan Limit ends the job: a returned error would retry (and re-bill) the
// paid generation up to the job's attempt cap, and a dead job is re-enqueued by
// the boot sweep, so every web boot would pay again.
func TestEnrichImageHandler_BlobQuotaRefusal_IsTerminal(t *testing.T) {
	tenantID := uuid.New()
	store := newFakeEnrichStore()
	h := seedRow(store, tenantID)
	blobs := newFakeBlobs()
	blobs.putErr = blobQuotaRefusal()
	gen := &fakeGen{res: imagegen.Result{Data: []byte("PNG"), ContentType: "image/png", OutputTokens: 1290}}

	handler := EnrichImageHandler(store, blobs, factoryReturning(gen, "m", nil), billingtest.Ungated(), nil, nil)
	payload, _ := MarshalEnrichImage(h.ID, tenantID)
	if err := handler(context.Background(), payload); err != nil {
		t.Fatalf("blob quota refusal must end the job (nil), got %v", err)
	}
	if gen.calls != 1 {
		t.Fatalf("provider calls = %d, want 1", gen.calls)
	}
	if store.lastImgKey != "" {
		t.Fatalf("highlight recorded an image %q that was never stored", store.lastImgKey)
	}
}

func TestEnrichSoundHandler_BlobQuotaRefusal_IsTerminal(t *testing.T) {
	t.Parallel()
	tenantID, id := uuid.New(), uuid.New()
	store := newFakeSoundEnrichStore()
	store.rows[id] = soundRow(tenantID, id, storage.SoundKindSting)
	blobs := newFakeBlobs()
	blobs.putErr = blobQuotaRefusal()
	gen := &fakeSoundGen{res: soundgen.Result{
		Data: []byte("mp3"), ContentType: "audio/mpeg", Model: "eleven_text_to_sound_v2", CharacterCost: 100,
	}}

	h := EnrichSoundHandler(store, blobs, soundFactoryOf(gen, nil), billing.NewOffSession(store, nil, nil), nil)
	if err := h(context.Background(), soundPayload(t, id, tenantID, storage.SoundKindSting)); err != nil {
		t.Fatalf("blob quota refusal must end the job (nil), got %v", err)
	}
	if len(gen.stings) != 1 {
		t.Fatalf("provider calls = %d, want 1", len(gen.stings))
	}
	if store.lastKey != "" {
		t.Fatalf("highlight recorded a sound %q that was never stored", store.lastKey)
	}
}
