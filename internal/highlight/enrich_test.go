package highlight

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/billing/billingtest"
	"github.com/MrWong99/Glyphoxa/internal/imagegen"
	"github.com/MrWong99/Glyphoxa/internal/jobs"
	"github.com/MrWong99/Glyphoxa/internal/observe"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// --- fakes ---

// fakeEnrichStore is an in-memory EnrichStore keyed by highlight id.
type fakeEnrichStore struct {
	mu         sync.Mutex
	rows       map[uuid.UUID]storage.Highlight
	setCalls   int
	setErr     error // returned by SetHighlightImage when non-nil
	lastImgKey string
	lastImgCT  string
	lastImgSz  int64

	claimed      map[uuid.UUID]time.Time // live claims (id -> claimed_at)
	claimErr     error                   // returned by TryClaimHighlightEnrich when non-nil
	claimCalls   int
	releaseCalls int

	// readBarrier, when set, holds every GetHighlight caller until N of them have
	// arrived, then releases them together — so racing enrich jobs all read the
	// un-enriched row BEFORE any of them writes (no timing assumption).
	readBarrier *readBarrier
}

// readBarrier releases the first n callers together once all n have arrived.
type readBarrier struct {
	mu      sync.Mutex
	n       int
	arrived int
	release chan struct{}
}

func newReadBarrier(n int) *readBarrier {
	return &readBarrier{n: n, release: make(chan struct{})}
}

func (b *readBarrier) wait() {
	b.mu.Lock()
	b.arrived++
	if b.arrived == b.n {
		close(b.release)
	}
	b.mu.Unlock()
	<-b.release
}

func newFakeEnrichStore() *fakeEnrichStore {
	return &fakeEnrichStore{rows: map[uuid.UUID]storage.Highlight{}}
}

func (f *fakeEnrichStore) GetHighlight(_ context.Context, tenantID, id uuid.UUID) (storage.Highlight, error) {
	f.mu.Lock()
	h, ok := f.rows[id]
	f.mu.Unlock()
	// Barrier AFTER the snapshot (and NOT under f.mu, which would deadlock the
	// arrivals): every reader captures the row's state before any of them returns,
	// so a concurrent winner's later write can't make a loser read an enriched row.
	if f.readBarrier != nil {
		f.readBarrier.wait()
	}
	if !ok || h.TenantID != tenantID {
		return storage.Highlight{}, storage.ErrNotFound
	}
	return h, nil
}

func (f *fakeEnrichStore) SetHighlightImage(_ context.Context, id uuid.UUID, key, ct string, sz int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.setCalls++
	if f.setErr != nil {
		return f.setErr
	}
	h, ok := f.rows[id]
	if !ok {
		return storage.ErrNotFound
	}
	h.ImageKey, h.ImageContentType, h.ImageSizeBytes = key, ct, sz
	h.ImageEnrichmentStatus = storage.EnrichmentDone
	now := time.Now()
	h.ImageEnrichedAt = &now
	f.rows[id] = h
	f.lastImgKey, f.lastImgCT, f.lastImgSz = key, ct, sz
	return nil
}

func (f *fakeEnrichStore) MarkHighlightImageEnrichment(_ context.Context, id uuid.UUID, status string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	h, ok := f.rows[id]
	if !ok || h.ImageKey != "" {
		return storage.ErrNotFound
	}
	h.ImageEnrichmentStatus = status
	if status == storage.EnrichmentPending {
		h.ImageEnrichedAt = nil
	} else {
		now := time.Now()
		h.ImageEnrichedAt = &now
	}
	f.rows[id] = h
	return nil
}

func (f *fakeEnrichStore) TryClaimHighlightEnrich(_ context.Context, id uuid.UUID, ttl time.Duration) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.claimCalls++ // count EVERY attempt (win or lose), not just winners
	if f.claimErr != nil {
		return false, f.claimErr
	}
	if h, ok := f.rows[id]; ok {
		if h.ImageKey != "" || (h.ImageEnrichmentStatus != "" && h.ImageEnrichmentStatus != storage.EnrichmentPending) {
			return false, nil // already enriched or settled (skipped/failed): unclaimable
		}
	}
	if prev, ok := f.claimed[id]; ok && time.Since(prev) < ttl {
		return false, nil // a fresh claim is held by a concurrent worker
	}
	if f.claimed == nil {
		f.claimed = map[uuid.UUID]time.Time{}
	}
	f.claimed[id] = time.Now()
	return true, nil
}

// ReleaseHighlightEnrichClaim mimics a real DB call: a cancelled ctx fails the
// statement and the claim is NOT cleared. The handler must therefore release with
// a cancel-immune ctx (context.WithoutCancel) so an error-path release under a
// dead handler ctx still frees the claim.
func (f *fakeEnrichStore) ReleaseHighlightEnrichClaim(ctx context.Context, id uuid.UUID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.releaseCalls++
	if err := ctx.Err(); err != nil {
		return err // a cancelled/expired ctx aborts the release; the claim lingers
	}
	delete(f.claimed, id)
	return nil
}

// fakeBlobs (in-memory blob.Store) is declared in saver_test.go and shared here.

// fakeGen is a Generator that returns a canned Result and counts calls.
type fakeGen struct {
	mu      sync.Mutex
	calls   int
	res     imagegen.Result
	err     error
	gotArgs string
}

func (g *fakeGen) Generate(_ context.Context, prompt string) (imagegen.Result, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls++
	g.gotArgs = prompt
	return g.res, g.err
}

// provRecorder captures the LLMTokens provider + counts (the package spyRecorder
// drops the provider).
type provRecorder struct {
	observe.Discard
	mu       sync.Mutex
	provider observe.Provider
	model    string
	in, out  int
	seen     bool
}

func (r *provRecorder) LLMTokens(p observe.Provider, model string, in, out int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.provider, r.model, r.in, r.out, r.seen = p, model, in, out, true
}

// seedRow inserts a promoted, imageless highlight and returns it.
func seedRow(store *fakeEnrichStore, tenantID uuid.UUID) storage.Highlight {
	h := storage.Highlight{
		ID:              uuid.New(),
		TenantID:        tenantID,
		CampaignID:      uuid.New(),
		Status:          storage.HighlightPromoted,
		Excerpt:         "natural 20 against the ancient red dragon",
		Reason:          "a clutch critical hit that saved the party",
		ClipKey:         "t/" + tenantID.String() + "/highlight/x/clip.wav",
		ClipContentType: "audio/wav",
	}
	store.rows[h.ID] = h
	return h
}

func factoryReturning(gen imagegen.Generator, model string, err error) GeneratorFactory {
	return func(context.Context, uuid.UUID) (imagegen.Generator, string, error) {
		return gen, model, err
	}
}

// --- tests ---

func TestEnrichImageHandler_HappyPath(t *testing.T) {
	tenantID := uuid.New()
	store := newFakeEnrichStore()
	h := seedRow(store, tenantID)
	blobs := newFakeBlobs()
	gen := &fakeGen{res: imagegen.Result{Data: []byte("PNGDATA"), ContentType: "image/png", PromptTokens: 40, OutputTokens: 1290}}
	rec := &provRecorder{}

	handler := EnrichImageHandler(store, blobs, factoryReturning(gen, "gemini-2.5-flash-image", nil), billingtest.Ungated(), rec, nil)
	payload, _ := MarshalEnrichImage(h.ID, tenantID)

	if err := handler(context.Background(), payload); err != nil {
		t.Fatalf("handler: %v", err)
	}

	wantKey := "t/" + tenantID.String() + "/highlight/" + h.ID.String() + "/image"
	if !blobs.has(wantKey) {
		t.Fatalf("image blob not stored at %q; have %v", wantKey, blobs.data)
	}
	if store.lastImgKey != wantKey || store.lastImgCT != "image/png" || store.lastImgSz != int64(len("PNGDATA")) {
		t.Fatalf("row image not set: %q/%q/%d", store.lastImgKey, store.lastImgCT, store.lastImgSz)
	}
	// Prompt uses excerpt + reason, never speaker ids.
	if !strings.Contains(gen.gotArgs, "natural 20") || !strings.Contains(gen.gotArgs, "clutch critical hit") {
		t.Errorf("prompt missing caption material: %q", gen.gotArgs)
	}
	// Metered as Gemini LLM tokens.
	if !rec.seen || rec.provider != observe.ProviderGemini || rec.in != 40 || rec.out != 1290 {
		t.Errorf("metering wrong: seen=%v provider=%q in=%d out=%d", rec.seen, rec.provider, rec.in, rec.out)
	}
}

// TestEnrichImageHandler_Claim_GeneratesAtMostOnce pins AC2 (#406): two enrich
// jobs racing for the SAME Highlight run the provider Generate at most once — the
// conditional claim lets exactly one win; the loser never spends.
func TestEnrichImageHandler_Claim_GeneratesAtMostOnce(t *testing.T) {
	tenantID := uuid.New()
	store := newFakeEnrichStore()
	// Both jobs must clear the initial GetHighlight read BEFORE either writes, so
	// neither can exit early via the idempotent ImageKey!="" guard — otherwise the
	// loser races the winner's write and never attempts the claim. The barrier makes
	// it deterministic (no sleeps).
	store.readBarrier = newReadBarrier(2)
	h := seedRow(store, tenantID)
	blobs := newFakeBlobs()
	gen := &fakeGen{res: imagegen.Result{Data: []byte("PNGDATA"), ContentType: "image/png", OutputTokens: 1290}}

	handler := EnrichImageHandler(store, blobs, factoryReturning(gen, "m", nil), billingtest.Ungated(), nil, nil)
	payload, _ := MarshalEnrichImage(h.ID, tenantID)

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = handler(context.Background(), payload)
		}(i)
	}
	wg.Wait()

	if gen.calls != 1 {
		t.Fatalf("Generate ran %d times; the claim must pin it to exactly 1", gen.calls)
	}
	// Exactly one image blob was stored (the winner's), and the row is enriched.
	if blobs.keys() != 1 {
		t.Fatalf("want exactly one image blob stored, got %d", blobs.keys())
	}
	got, _ := store.GetHighlight(context.Background(), tenantID, h.ID)
	if got.ImageKey == "" {
		t.Fatal("winner did not land the image on the row")
	}
	// Both jobs attempted the claim; the winner landed the image, so NO release
	// happened (release is only for non-image exits), and the loser bailed before
	// owning the claim.
	if store.claimCalls != 2 {
		t.Fatalf("want 2 claim attempts (one per job), got %d", store.claimCalls)
	}
	if store.releaseCalls != 0 {
		t.Fatalf("a winning enrichment must not release its claim, got %d releases", store.releaseCalls)
	}
}

// TestEnrichImageHandler_ReleasesClaimUnderCancelledCtx pins the finding-2 fix
// (#421): on an error-path exit the handler releases its claim so a fast retry can
// re-claim without waiting out the TTL — and that release must succeed even when
// the handler ctx is already cancelled (lease-timeout or shutdown). The release
// therefore runs on a cancel-immune ctx.
func TestEnrichImageHandler_ReleasesClaimUnderCancelledCtx(t *testing.T) {
	tenantID := uuid.New()
	store := newFakeEnrichStore()
	h := seedRow(store, tenantID)
	blobs := newFakeBlobs()
	// A provider error is a release-then-return exit path.
	gen := &fakeGen{err: errors.New("provider 503")}

	handler := EnrichImageHandler(store, blobs, factoryReturning(gen, "m", nil), billingtest.Ungated(), nil, nil)
	payload, _ := MarshalEnrichImage(h.ID, tenantID)

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // the handler runs with an already-dead ctx

	if err := handler(ctx, payload); err == nil {
		t.Fatal("provider error must surface so the runner retries")
	}
	// The claim was released despite the cancelled ctx: a real retry can re-claim
	// immediately instead of burning attempts against a lingering claim.
	if store.releaseCalls != 1 {
		t.Fatalf("want exactly one release attempt, got %d", store.releaseCalls)
	}
	store.mu.Lock()
	_, stillClaimed := store.claimed[h.ID]
	store.mu.Unlock()
	if stillClaimed {
		t.Fatal("claim lingered: release ran with the dead handler ctx instead of a cancel-immune one")
	}
}

// --- boot reconciliation sweep (#406) ---

// fakeReconcileStore feeds the boot enrichment reconciliation sweep: the promoted
// imageless targets to re-enqueue, and the set of Highlight ids that still have a
// row (the orphan-image anti-join's membership half).
type fakeReconcileStore struct {
	targets   []storage.HighlightEnrichTarget
	gotKind   string
	live      map[uuid.UUID]bool // ids with a surviving row
	targetErr error
	existErr  error
	gotExist  []uuid.UUID // ids the sweep asked HighlightsExist about

	// Sound half (#312): the requested-but-unlanded sound targets to
	// re-enqueue and the kind the sweep asked for.
	soundTargets   []storage.HighlightSoundEnrichTarget
	gotSoundKind   string
	soundTargetErr error
}

func (f *fakeReconcileStore) ListPromotedHighlightsNeedingEnrichment(_ context.Context, enrichKind string) ([]storage.HighlightEnrichTarget, error) {
	f.gotKind = enrichKind
	if f.targetErr != nil {
		return nil, f.targetErr
	}
	return f.targets, nil
}

func (f *fakeReconcileStore) ListPromotedHighlightsNeedingSoundEnrichment(_ context.Context, enrichKind string) ([]storage.HighlightSoundEnrichTarget, error) {
	f.gotSoundKind = enrichKind
	if f.soundTargetErr != nil {
		return nil, f.soundTargetErr
	}
	return f.soundTargets, nil
}

func (f *fakeReconcileStore) HighlightsExist(_ context.Context, ids []uuid.UUID) (map[uuid.UUID]bool, error) {
	f.gotExist = ids
	if f.existErr != nil {
		return nil, f.existErr
	}
	present := map[uuid.UUID]bool{}
	for _, id := range ids {
		if f.live[id] {
			present[id] = true
		}
	}
	return present, nil
}

// enrichEnqueued records one backstop enrichment enqueue.
type enrichEnqueued struct {
	kind    string
	payload enrichPayload
}

type enrichRecordingEnqueuer struct {
	mu  sync.Mutex
	all []enrichEnqueued
}

func (r *enrichRecordingEnqueuer) Enqueue(_ context.Context, kind string, payload any, _ time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	e := enrichEnqueued{kind: kind}
	if p, ok := payload.(enrichPayload); ok {
		e.payload = p
	}
	r.all = append(r.all, e)
	return nil
}

// TestSweepEnrichmentReconciliation_EnqueuesForImagelessPromoted pins AC1 (#406):
// the boot sweep enqueues image enrichment for every promoted Highlight left
// imageless (the crash-between-promote-and-enqueue backstop).
func TestSweepEnrichmentReconciliation_EnqueuesForImagelessPromoted(t *testing.T) {
	t1, t2 := uuid.New(), uuid.New()
	h1, h2 := uuid.New(), uuid.New()
	store := &fakeReconcileStore{targets: []storage.HighlightEnrichTarget{
		{HighlightID: h1, TenantID: t1},
		{HighlightID: h2, TenantID: t2},
	}}
	enq := &enrichRecordingEnqueuer{}

	if err := SweepEnrichmentReconciliation(context.Background(), store, newFakeBlobs(), enq, testLog()); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if store.gotKind != JobKindEnrichImage {
		t.Fatalf("sweep asked with wrong kind: %q", store.gotKind)
	}
	if len(enq.all) != 2 {
		t.Fatalf("want 2 backstop enrichments enqueued, got %d", len(enq.all))
	}
	for _, e := range enq.all {
		if e.kind != JobKindEnrichImage {
			t.Fatalf("enqueued wrong kind: %q", e.kind)
		}
	}
	if enq.all[0].payload.HighlightID != h1 || enq.all[0].payload.TenantID != t1 {
		t.Fatalf("first enqueue payload wrong: %+v", enq.all[0].payload)
	}
	if enq.all[1].payload.HighlightID != h2 || enq.all[1].payload.TenantID != t2 {
		t.Fatalf("second enqueue payload wrong: %+v", enq.all[1].payload)
	}
}

// imageKey builds a Highlight image blob key for the given tenant/highlight.
func imageKey(tenantID, highlightID uuid.UUID) string {
	return "t/" + tenantID.String() + "/highlight/" + highlightID.String() + "/image"
}

// TestSweepEnrichmentReconciliation_CollectsOrphanImageBlobs pins AC3 (#406/#421):
// the boot sweep enumerates blobs THROUGH the seam (blob.Store.List), anti-joins
// their embedded Highlight ids against live rows in Go, and drops ONLY the images
// whose row is gone — the delete-vs-enrich interleaving orphans. A live row's
// image, its audio clip (same owner-kind, different name), and another owner's
// blob are all left untouched.
func TestSweepEnrichmentReconciliation_CollectsOrphanImageBlobs(t *testing.T) {
	tenantID := uuid.New()
	liveID, goneID := uuid.New(), uuid.New()

	blobs := newFakeBlobs()
	liveImg := imageKey(tenantID, liveID)
	liveClip := "t/" + tenantID.String() + "/highlight/" + liveID.String() + "/clip.wav"
	orphanImg := imageKey(tenantID, goneID)
	otherOwner := "t/" + tenantID.String() + "/campaign/" + uuid.New().String() + "/image"
	blobs.data[liveImg] = []byte("live")
	blobs.data[liveClip] = []byte("clip")
	blobs.data[orphanImg] = []byte("orphan")
	blobs.data[otherOwner] = []byte("other")

	// Only liveID still has a row.
	store := &fakeReconcileStore{live: map[uuid.UUID]bool{liveID: true}}

	if err := SweepEnrichmentReconciliation(context.Background(), store, blobs, &enrichRecordingEnqueuer{}, testLog()); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if blobs.has(orphanImg) {
		t.Fatal("orphan image blob (row gone) was not swept")
	}
	if !blobs.has(liveImg) || !blobs.has(liveClip) || !blobs.has(otherOwner) {
		t.Fatalf("sweep touched a non-orphan blob: live=%v clip=%v other=%v",
			blobs.has(liveImg), blobs.has(liveClip), blobs.has(otherOwner))
	}
	// The anti-join asked about the highlight-owned blobs (2 images + 1 clip,
	// #435), never the other owner's blob.
	if len(store.gotExist) != 3 {
		t.Fatalf("want membership checked for the 3 highlight blob ids, got %v", store.gotExist)
	}
}

// TestSweepEnrichmentReconciliation_CollectsOrphanClipBlobs pins the #435 sweep
// half: a row-less CLIP blob (the compensation-failure orphan class — consented
// room audio) is reclaimed by the boot sweep exactly like a row-less image,
// while a live row's clip and image are untouched.
func TestSweepEnrichmentReconciliation_CollectsOrphanClipBlobs(t *testing.T) {
	tenantID := uuid.New()
	liveID, goneID := uuid.New(), uuid.New()

	blobs := newFakeBlobs()
	liveClip := "t/" + tenantID.String() + "/highlight/" + liveID.String() + "/clip.wav"
	liveImg := imageKey(tenantID, liveID)
	orphanClip := "t/" + tenantID.String() + "/highlight/" + goneID.String() + "/clip.wav"
	blobs.data[liveClip] = []byte("live clip")
	blobs.data[liveImg] = []byte("live img")
	blobs.data[orphanClip] = []byte("orphaned consented audio")

	store := &fakeReconcileStore{live: map[uuid.UUID]bool{liveID: true}}

	if err := SweepEnrichmentReconciliation(context.Background(), store, blobs, &enrichRecordingEnqueuer{}, testLog()); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if blobs.has(orphanClip) {
		t.Fatal("orphan clip blob (row gone) was not swept (#435)")
	}
	if !blobs.has(liveClip) || !blobs.has(liveImg) {
		t.Fatalf("sweep touched a live row's blobs: clip=%v img=%v", blobs.has(liveClip), blobs.has(liveImg))
	}
}

// TestSweepEnrichmentReconciliation_NoWorkNoSideEffects: an empty catalog enqueues
// and deletes nothing — a live row's image is kept.
func TestSweepEnrichmentReconciliation_NoWorkNoSideEffects(t *testing.T) {
	tenantID, liveID := uuid.New(), uuid.New()
	blobs := newFakeBlobs()
	liveImg := imageKey(tenantID, liveID)
	blobs.data[liveImg] = []byte("keep") // a live row's image, never an orphan
	enq := &enrichRecordingEnqueuer{}
	store := &fakeReconcileStore{live: map[uuid.UUID]bool{liveID: true}}
	if err := SweepEnrichmentReconciliation(context.Background(), store, blobs, enq, testLog()); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if len(enq.all) != 0 {
		t.Fatalf("no targets should enqueue nothing, got %v", enq.all)
	}
	if !blobs.has(liveImg) {
		t.Fatal("a live row's image must not be swept")
	}
}

// TestSweepEnrichmentReconciliation_ListErrorNonFatal pins AC4 (#406): a list
// failure is reported (so boot logs it) but never aborts — the OTHER half of the
// sweep still runs. Here the (a) target list fails yet the (b) orphan sweep
// proceeds and drops the orphan.
func TestSweepEnrichmentReconciliation_ListErrorNonFatal(t *testing.T) {
	tenantID, goneID := uuid.New(), uuid.New()
	blobs := newFakeBlobs()
	orphan := imageKey(tenantID, goneID)
	blobs.data[orphan] = []byte("a")
	store := &fakeReconcileStore{
		targetErr: errors.New("db down"),
		live:      map[uuid.UUID]bool{}, // goneID has no row → orphan
	}
	err := SweepEnrichmentReconciliation(context.Background(), store, blobs, &enrichRecordingEnqueuer{}, testLog())
	if err == nil {
		t.Fatal("want an error surfaced when a list fails (boot logs it non-fatally)")
	}
	// The orphan sweep still ran despite the target-list failure.
	if blobs.has(orphan) {
		t.Fatal("orphan sweep should still run when the target list fails")
	}
}

// TestSweepEnrichmentReconciliation_BlobListErrorNonFatal: the (b) blob-seam List
// failing is reported but does not abort the (a) enqueue half.
func TestSweepEnrichmentReconciliation_BlobListErrorNonFatal(t *testing.T) {
	t1, h1 := uuid.New(), uuid.New()
	blobs := newFakeBlobs()
	blobs.listErr = errors.New("seam list down")
	enq := &enrichRecordingEnqueuer{}
	store := &fakeReconcileStore{targets: []storage.HighlightEnrichTarget{{HighlightID: h1, TenantID: t1}}}

	err := SweepEnrichmentReconciliation(context.Background(), store, blobs, enq, testLog())
	if err == nil {
		t.Fatal("want an error surfaced when the blob-seam List fails")
	}
	// The (a) enqueue half still ran despite the (b) list failure.
	if len(enq.all) != 1 {
		t.Fatalf("target enqueue should still run when the blob list fails, got %d", len(enq.all))
	}
}

func TestEnrichImageHandler_Idempotent_AlreadyEnriched(t *testing.T) {
	tenantID := uuid.New()
	store := newFakeEnrichStore()
	h := seedRow(store, tenantID)
	h.ImageKey = "t/" + tenantID.String() + "/highlight/" + h.ID.String() + "/image"
	store.rows[h.ID] = h
	blobs := newFakeBlobs()
	gen := &fakeGen{res: imagegen.Result{Data: []byte("X"), ContentType: "image/png"}}

	handler := EnrichImageHandler(store, blobs, factoryReturning(gen, "m", nil), billingtest.Ungated(), nil, nil)
	payload, _ := MarshalEnrichImage(h.ID, tenantID)
	if err := handler(context.Background(), payload); err != nil {
		t.Fatalf("handler: %v", err)
	}
	if gen.calls != 0 {
		t.Fatalf("generator called %d times on an already-enriched highlight; want 0", gen.calls)
	}
}

func TestEnrichImageHandler_RowGone_Nil(t *testing.T) {
	store := newFakeEnrichStore()
	gen := &fakeGen{}
	handler := EnrichImageHandler(store, newFakeBlobs(), factoryReturning(gen, "m", nil), billingtest.Ungated(), nil, nil)
	payload, _ := MarshalEnrichImage(uuid.New(), uuid.New())
	if err := handler(context.Background(), payload); err != nil {
		t.Fatalf("deleted highlight should be a clean nil, got %v", err)
	}
	if gen.calls != 0 {
		t.Fatalf("generator called for a missing row")
	}
}

func TestEnrichImageHandler_NotConfigured_Nil(t *testing.T) {
	tenantID := uuid.New()
	store := newFakeEnrichStore()
	h := seedRow(store, tenantID)
	blobs := newFakeBlobs()

	handler := EnrichImageHandler(store, blobs, factoryReturning(nil, "", ErrImageNotConfigured), billingtest.Ungated(), nil, nil)
	payload, _ := MarshalEnrichImage(h.ID, tenantID)
	if err := handler(context.Background(), payload); err != nil {
		t.Fatalf("unconfigured provider should be a clean nil, got %v", err)
	}
	// Highlight intact, no image.
	got, _ := store.GetHighlight(context.Background(), tenantID, h.ID)
	if got.ImageKey != "" {
		t.Fatalf("row should stay imageless when not configured, got %q", got.ImageKey)
	}
}

func TestEnrichImageHandler_GeneratorError_ReturnsErr_RowUntouched(t *testing.T) {
	tenantID := uuid.New()
	store := newFakeEnrichStore()
	h := seedRow(store, tenantID)
	blobs := newFakeBlobs()
	gen := &fakeGen{err: errors.New("provider 503")}

	handler := EnrichImageHandler(store, blobs, factoryReturning(gen, "m", nil), billingtest.Ungated(), nil, nil)
	payload, _ := MarshalEnrichImage(h.ID, tenantID)
	if err := handler(context.Background(), payload); err == nil {
		t.Fatal("generator error must return an error so the runner retries")
	}
	// Nothing stored, row untouched (AC).
	if len(blobs.data) != 0 {
		t.Fatalf("no blob should be stored on generator failure")
	}
	got, _ := store.GetHighlight(context.Background(), tenantID, h.ID)
	if got.ImageKey != "" {
		t.Fatalf("row must be untouched on generator failure")
	}
}

// TestEnrichImageHandler_NoImage_IsTerminal (A7): a provider that answers with
// no image (a safety refusal, prose) will refuse the same excerpt again. The
// handler completes the job instead of failing it: a failed job is retried, then
// dead-lettered, and a dead job is re-enqueued by every boot's sweep, so each
// boot paid for another round of refusals.
func TestEnrichImageHandler_NoImage_IsTerminal(t *testing.T) {
	tenantID := uuid.New()
	store := newFakeEnrichStore()
	h := seedRow(store, tenantID)
	blobs := newFakeBlobs()
	gen := &fakeGen{err: fmt.Errorf("generate: %w", imagegen.ErrNoImage)}

	handler := EnrichImageHandler(store, blobs, factoryReturning(gen, "m", nil), billingtest.Ungated(), nil, nil)
	payload, _ := MarshalEnrichImage(h.ID, tenantID)
	if err := handler(context.Background(), payload); err != nil {
		t.Fatalf("handler err = %v, want nil (terminal: the job completes, no retry, no boot re-enqueue)", err)
	}
	if len(blobs.data) != 0 {
		t.Fatal("no blob should be stored when the provider returned no image")
	}
	got, _ := store.GetHighlight(context.Background(), tenantID, h.ID)
	if got.ImageKey != "" {
		t.Fatal("the highlight must stay imageless")
	}
}

// TestEnrichImageHandler_UpstreamFailures_StayRetryable covers the two statuses
// the handler now tells apart in its logs — and pins the thing that is easy to
// get wrong when you do: BOTH still return an error.
//
// A rejected key (401/403) is permanent for that key, so "log it and return nil"
// looks like the tidy answer. It is not, and the reason is recovery rather than
// retry: returning nil completes the job 'done', and
// ListPromotedHighlightsNeedingEnrichment (internal/storage/highlight.go) counts a
// 'done' job as satisfied while treating a 'dead' one as absent. Dead-lettering is
// therefore what lets the boot sweep re-enrich these Highlights once the key is
// fixed; the tidy answer would leave every Highlight promoted during a bad-key
// window imageless forever.
func TestEnrichImageHandler_UpstreamFailures_StayRetryable(t *testing.T) {
	cases := []struct {
		name   string
		status int
	}{
		{"rejected key", http.StatusUnauthorized},
		{"forbidden key", http.StatusForbidden},
		{"exhausted quota", http.StatusTooManyRequests},
		{"provider down", http.StatusInternalServerError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tenantID := uuid.New()
			store := newFakeEnrichStore()
			h := seedRow(store, tenantID)
			blobs := newFakeBlobs()
			gen := &fakeGen{err: &imagegen.StatusError{StatusCode: tc.status, Body: `{"error":{"message":"nope"}}`}}

			handler := EnrichImageHandler(store, blobs, factoryReturning(gen, "m", nil), billingtest.Ungated(), nil, nil)
			payload, _ := MarshalEnrichImage(h.ID, tenantID)
			err := handler(context.Background(), payload)
			if err == nil {
				t.Fatalf("HTTP %d returned nil: the job completes 'done' and the boot sweep will never re-drive it", tc.status)
			}
			// The status survives the handler's wrapping, so whoever reads the
			// dead-letter can still tell a bill from a bad key from an outage.
			var se *imagegen.StatusError
			if !errors.As(err, &se) || se.StatusCode != tc.status {
				t.Errorf("the upstream status was lost on the way up: %v", err)
			}
			// Nothing stored, row untouched, and the claim released so the retry can
			// re-claim without waiting out the ttl.
			if len(blobs.data) != 0 {
				t.Errorf("HTTP %d: a blob was stored on a provider failure", tc.status)
			}
			got, _ := store.GetHighlight(context.Background(), tenantID, h.ID)
			if got.ImageKey != "" {
				t.Errorf("HTTP %d: row must be untouched", tc.status)
			}
			if store.releaseCalls != 1 {
				t.Errorf("HTTP %d: releaseCalls = %d, want 1", tc.status, store.releaseCalls)
			}
		})
	}
}

func TestEnrichImageHandler_Compensation_RowDeletedDuringWrite(t *testing.T) {
	tenantID := uuid.New()
	store := newFakeEnrichStore()
	h := seedRow(store, tenantID)
	// SetHighlightImage reports the row vanished after generation.
	store.setErr = storage.ErrNotFound
	blobs := newFakeBlobs()
	gen := &fakeGen{res: imagegen.Result{Data: []byte("PNG"), ContentType: "image/png", OutputTokens: 1290}}

	handler := EnrichImageHandler(store, blobs, factoryReturning(gen, "m", nil), billingtest.Ungated(), nil, nil)
	payload, _ := MarshalEnrichImage(h.ID, tenantID)
	if err := handler(context.Background(), payload); err != nil {
		t.Fatalf("a row deleted mid-write should be a clean nil, got %v", err)
	}
	wantKey := "t/" + tenantID.String() + "/highlight/" + h.ID.String() + "/image"
	// The just-stored orphan blob was compensated (deleted).
	if blobs.has(wantKey) {
		t.Fatalf("orphan image blob was not compensated")
	}
	if len(blobs.deleted) != 1 || blobs.deleted[0] != wantKey {
		t.Fatalf("expected exactly the orphan key deleted, got %v", blobs.deleted)
	}
}

// TestSweepEnrichmentReconciliation_SparesInFlightSave pins the grace window:
// the Saver Puts a clip BEFORE it inserts the row, so a row-less clip younger
// than the window is a save in flight (a web-tier boot sweep racing a voice
// worker), not an orphan. An old row-less clip is still swept.
func TestSweepEnrichmentReconciliation_SparesInFlightSave(t *testing.T) {
	tenantID := uuid.New()
	youngID, oldID := uuid.New(), uuid.New()
	blobs := newFakeBlobs()
	young := "t/" + tenantID.String() + "/highlight/" + youngID.String() + "/clip.wav"
	old := "t/" + tenantID.String() + "/highlight/" + oldID.String() + "/clip.wav"
	blobs.data[young] = []byte("mid-save")
	blobs.data[old] = []byte("orphan")
	blobs.createdAt = map[string]time.Time{
		young: time.Now(),
		old:   time.Now().Add(-2 * orphanSweepGrace),
	}
	store := &fakeReconcileStore{live: map[uuid.UUID]bool{}}

	if err := SweepEnrichmentReconciliation(context.Background(), store, blobs, &enrichRecordingEnqueuer{}, testLog()); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if !blobs.has(young) {
		t.Fatal("a row-less clip inside the grace window was swept (an in-flight save)")
	}
	if blobs.has(old) {
		t.Fatal("an old row-less clip was not swept")
	}
}

// TestEnrichImageHandler_MarksDurableSkippedAndShortCircuitsReruns pins #827:
// every clean-skip exit (unconfigured, no image, too large) records
// ImageEnrichmentStatus='skipped' on the Highlight row so boot sweeps never
// depend on job.status='done', and a duplicate job re-run short-circuits before
// claiming or calling the generator.
func TestEnrichImageHandler_MarksDurableSkippedAndShortCircuitsReruns(t *testing.T) {
	cases := []struct {
		name    string
		factory GeneratorFactory
	}{
		{"unconfigured", factoryReturning(nil, "", ErrImageNotConfigured)},
		{"no_image", factoryReturning(&fakeGen{err: imagegen.ErrNoImage}, "m", nil)},
		{"too_large", factoryReturning(&fakeGen{err: imagegen.ErrImageTooLarge}, "m", nil)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tenantID := uuid.New()
			store := newFakeEnrichStore()
			h := seedRow(store, tenantID)
			payload, _ := MarshalEnrichImage(h.ID, tenantID)

			handler := EnrichImageHandler(store, newFakeBlobs(), tc.factory, billingtest.Ungated(), nil, testLog())
			if err := handler(context.Background(), payload); err != nil {
				t.Fatalf("first run: %v", err)
			}
			got, _ := store.GetHighlight(context.Background(), tenantID, h.ID)
			if got.ImageEnrichmentStatus != storage.EnrichmentSkipped || got.ImageEnrichedAt == nil {
				t.Fatalf("row after skip = (status=%q, enrichedAt=%v), want (skipped, non-nil)",
					got.ImageEnrichmentStatus, got.ImageEnrichedAt)
			}

			// Re-run on the already-skipped row must not claim or call the generator.
			gen := &fakeGen{res: imagegen.Result{Data: []byte("PNG"), ContentType: "image/png"}}
			claimsBefore := store.claimCalls
			rerun := EnrichImageHandler(store, newFakeBlobs(), factoryReturning(gen, "m", nil), billingtest.Ungated(), nil, testLog())
			if err := rerun(context.Background(), payload); err != nil {
				t.Fatalf("rerun on skipped highlight: %v", err)
			}
			if gen.calls != 0 || store.claimCalls != claimsBefore {
				t.Errorf("rerun on skipped row did work: genCalls=%d claimDelta=%d, want 0/0",
					gen.calls, store.claimCalls-claimsBefore)
			}
		})
	}
}

// TestEnrichImageHandler_MarksFailedOnFinalAttempt (#694): intermediate
// attempts leave image_enrichment_status='pending' so automatic retries can
// claim and succeed, while a final dead-lettering attempt transitions the row
// durably to 'failed' so the UI stops polling and surfaces Retry.
func TestEnrichImageHandler_MarksFailedOnFinalAttempt(t *testing.T) {
	tenantID := uuid.New()
	store := newFakeEnrichStore()
	h := seedRow(store, tenantID)
	_ = store.MarkHighlightImageEnrichment(context.Background(), h.ID, storage.EnrichmentPending)
	payload, _ := MarshalEnrichImage(h.ID, tenantID)

	gen := &fakeGen{err: errors.New("upstream 503")}
	handler := EnrichImageHandler(store, newFakeBlobs(), factoryReturning(gen, "m", nil), billingtest.Ungated(), nil, testLog())

	// Non-final attempt: returns error, status stays 'pending'.
	if err := handler(context.Background(), payload); err == nil {
		t.Fatal("expected provider error on attempt 1")
	}
	got, _ := store.GetHighlight(context.Background(), tenantID, h.ID)
	if got.ImageEnrichmentStatus != storage.EnrichmentPending {
		t.Fatalf("status after non-final failure = %q, want %q", got.ImageEnrichmentStatus, storage.EnrichmentPending)
	}

	// Final attempt: returns error AND marks durable 'failed'.
	if err := handler(jobs.WithFinalAttempt(context.Background()), payload); err == nil {
		t.Fatal("expected provider error on final attempt")
	}
	got, _ = store.GetHighlight(context.Background(), tenantID, h.ID)
	if got.ImageEnrichmentStatus != storage.EnrichmentFailed || got.ImageEnrichedAt == nil {
		t.Fatalf("row after final failure = (status=%q, enrichedAt=%v), want (failed, non-nil)",
			got.ImageEnrichmentStatus, got.ImageEnrichedAt)
	}
}
