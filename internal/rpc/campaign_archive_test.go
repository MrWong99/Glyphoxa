package rpc_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1/managementv1connect"
	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/highlight"
	"github.com/MrWong99/Glyphoxa/internal/rpc"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// archiveClient composes the slices the archive panel drives — Active +
// Campaigns + Archive, all served by the one fakeArchiveStore (#445) — behind
// campaignClientAs with the given operator, tenant, and live-session source.
func archiveClient(t *testing.T, store *fakeArchiveStore, user storage.User, tenantID uuid.UUID, sessions *fakeSessionManager) managementv1connect.CampaignServiceClient {
	t.Helper()
	return campaignClientAs(t, rpc.CampaignStores{Active: store, Campaigns: store, Archive: store}, user, tenantID, sessions)
}

// TestArchiveCampaign_HappyPath: a valid, non-live campaign archives and the
// archived_at timestamp maps onto the wire.
func TestArchiveCampaign_HappyPath(t *testing.T) {
	t.Parallel()
	store := newFakeArchiveStore()
	id := uuid.New()
	archivedAt := time.Date(2026, 7, 9, 12, 0, 0, 0, time.UTC)
	store.archiveResult = storage.Campaign{ID: id, TenantID: uuid.New(), Name: "Old One", ArchivedAt: &archivedAt}
	client := archiveClient(t, store, storage.User{DiscordUserID: "999"}, uuid.New(), nil)

	resp, err := client.ArchiveCampaign(context.Background(),
		connect.NewRequest(&managementv1.ArchiveCampaignRequest{Id: id.String()}))
	if err != nil {
		t.Fatalf("ArchiveCampaign: %v", err)
	}
	if len(store.archiveCalls) != 1 || store.archiveCalls[0] != id {
		t.Errorf("archive calls = %+v, want [%s]", store.archiveCalls, id)
	}
	if got := resp.Msg.GetCampaign().GetArchivedAt().AsTime(); !got.Equal(archivedAt) {
		t.Errorf("archived_at on wire = %v, want %v", got, archivedAt)
	}
}

func TestArchiveCampaign_InvalidID(t *testing.T) {
	t.Parallel()
	client := archiveClient(t, newFakeArchiveStore(), storage.User{DiscordUserID: "999"}, uuid.New(), nil)
	_, err := client.ArchiveCampaign(context.Background(),
		connect.NewRequest(&managementv1.ArchiveCampaignRequest{Id: "nope"}))
	if got := connect.CodeOf(err); got != connect.CodeInvalidArgument {
		t.Errorf("code = %v, want InvalidArgument", got)
	}
}

func TestArchiveCampaign_UnknownIDNotFound(t *testing.T) {
	t.Parallel()
	store := newFakeArchiveStore()
	store.archiveErr = storage.ErrNotFound
	client := archiveClient(t, store, storage.User{DiscordUserID: "999"}, uuid.New(), nil)
	_, err := client.ArchiveCampaign(context.Background(),
		connect.NewRequest(&managementv1.ArchiveCampaignRequest{Id: uuid.New().String()}))
	if got := connect.CodeOf(err); got != connect.CodeNotFound {
		t.Errorf("code = %v, want NotFound", got)
	}
}

// TestArchiveCampaign_LiveSessionRefused: the campaign backing the LIVE Voice
// Session cannot be archived out from under it (#265).
func TestArchiveCampaign_LiveSessionRefused(t *testing.T) {
	t.Parallel()
	live := uuid.New()
	store := newFakeArchiveStore()
	client := archiveClient(t, store, storage.User{DiscordUserID: "999"}, uuid.New(), liveMgr(live))

	_, err := client.ArchiveCampaign(context.Background(),
		connect.NewRequest(&managementv1.ArchiveCampaignRequest{Id: live.String()}))
	if got := connect.CodeOf(err); got != connect.CodeFailedPrecondition {
		t.Errorf("code = %v, want FailedPrecondition", got)
	}
	// The store must never be asked to archive the live campaign.
	if len(store.archiveCalls) != 0 {
		t.Errorf("live campaign must not reach the store: %+v", store.archiveCalls)
	}
}

// TestArchiveCampaign_OtherCampaignWhileLiveAllowed: a DIFFERENT campaign than the
// live one archives fine — the guard is scoped to the live campaign only.
func TestArchiveCampaign_OtherCampaignWhileLiveAllowed(t *testing.T) {
	t.Parallel()
	live := uuid.New()
	other := uuid.New()
	store := newFakeArchiveStore()
	store.archiveResult = storage.Campaign{ID: other, Name: "Other"}
	client := archiveClient(t, store, storage.User{DiscordUserID: "999"}, uuid.New(), liveMgr(live))

	if _, err := client.ArchiveCampaign(context.Background(),
		connect.NewRequest(&managementv1.ArchiveCampaignRequest{Id: other.String()})); err != nil {
		t.Fatalf("archiving a non-live campaign while live: %v", err)
	}
	if len(store.archiveCalls) != 1 || store.archiveCalls[0] != other {
		t.Errorf("archive calls = %+v, want [%s]", store.archiveCalls, other)
	}
}

// TestUnarchiveCampaign_HappyPath: unarchive returns the reactivated campaign
// (archived_at unset) with no live-guard.
func TestUnarchiveCampaign_HappyPath(t *testing.T) {
	t.Parallel()
	store := newFakeArchiveStore()
	id := uuid.New()
	store.unarchiveResult = storage.Campaign{ID: id, Name: "Back"}
	client := archiveClient(t, store, storage.User{DiscordUserID: "999"}, uuid.New(), nil)

	resp, err := client.UnarchiveCampaign(context.Background(),
		connect.NewRequest(&managementv1.UnarchiveCampaignRequest{Id: id.String()}))
	if err != nil {
		t.Fatalf("UnarchiveCampaign: %v", err)
	}
	if resp.Msg.GetCampaign().GetArchivedAt() != nil {
		t.Errorf("archived_at should be unset after unarchive: %+v", resp.Msg.GetCampaign())
	}
	if len(store.unarchiveCalls) != 1 || store.unarchiveCalls[0] != id {
		t.Errorf("unarchive calls = %+v, want [%s]", store.unarchiveCalls, id)
	}
}

func TestUnarchiveCampaign_UnknownIDNotFound(t *testing.T) {
	t.Parallel()
	store := newFakeArchiveStore()
	store.unarchiveErr = storage.ErrNotFound
	client := archiveClient(t, store, storage.User{DiscordUserID: "999"}, uuid.New(), nil)
	_, err := client.UnarchiveCampaign(context.Background(),
		connect.NewRequest(&managementv1.UnarchiveCampaignRequest{Id: uuid.New().String()}))
	if got := connect.CodeOf(err); got != connect.CodeNotFound {
		t.Errorf("code = %v, want NotFound", got)
	}
}

// TestDeleteCampaign_HappyPath: a valid, archived, non-live campaign deletes.
func TestDeleteCampaign_HappyPath(t *testing.T) {
	t.Parallel()
	store := newFakeArchiveStore()
	id := uuid.New()
	client := archiveClient(t, store, storage.User{DiscordUserID: "999"}, uuid.New(), nil)

	if _, err := client.DeleteCampaign(context.Background(),
		connect.NewRequest(&managementv1.DeleteCampaignRequest{Id: id.String()})); err != nil {
		t.Fatalf("DeleteCampaign: %v", err)
	}
	if len(store.deleteCalls) != 1 || store.deleteCalls[0] != id {
		t.Errorf("delete calls = %+v, want [%s]", store.deleteCalls, id)
	}
}

// fakeClipSweeper records the blob sweep a campaign hard delete runs, per owning
// kind so a test can tell which lister was consulted.
type fakeClipSweeper struct {
	keys          []string
	mapKeys       []string
	portraitKeys  []string
	recordingKeys []string
	deleted       []string
	listErr       error
	listed        int // how many key listings were requested, across all kinds
}

func (f *fakeClipSweeper) CampaignClipKeys(context.Context, uuid.UUID) ([]string, error) {
	f.listed++
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.keys, nil
}

func (f *fakeClipSweeper) CampaignMapImageKeys(context.Context, uuid.UUID) ([]string, error) {
	f.listed++
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.mapKeys, nil
}

func (f *fakeClipSweeper) CampaignPortraitKeys(context.Context, uuid.UUID) ([]string, error) {
	f.listed++
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.portraitKeys, nil
}

func (f *fakeClipSweeper) CampaignRecordingChunkKeys(context.Context, uuid.UUID) ([]string, error) {
	f.listed++
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.recordingKeys, nil
}

func (f *fakeClipSweeper) DeleteBlob(_ context.Context, key string) error {
	f.deleted = append(f.deleted, key)
	return nil
}

// TestDeleteCampaign_SweepsHighlightClips: a successful hard delete drops every
// highlight clip through the blob seam (#308, ADR-0048).
func TestDeleteCampaign_SweepsHighlightClips(t *testing.T) {
	t.Parallel()
	store := newFakeArchiveStore()
	id := uuid.New()
	sweeper := &fakeClipSweeper{keys: []string{"k1", "k2"}}
	srv := rpc.NewCampaignServerWith(rpc.CampaignStores{Active: store, Campaigns: store, Archive: store})
	srv.SetCampaignBlobSweeper(sweeper)

	if _, err := srv.DeleteCampaign(auth.WithTenant(context.Background(), uuid.New()),
		connect.NewRequest(&managementv1.DeleteCampaignRequest{Id: id.String()})); err != nil {
		t.Fatalf("DeleteCampaign: %v", err)
	}
	if len(store.deleteCalls) != 1 {
		t.Fatalf("campaign not deleted: %+v", store.deleteCalls)
	}
	if len(sweeper.deleted) != 2 || sweeper.deleted[0] != "k1" || sweeper.deleted[1] != "k2" {
		t.Fatalf("clips not swept: %v", sweeper.deleted)
	}
}

// TestDeleteCampaign_SweepsMapImages: a hard delete drops Map images too, not only
// Highlight clips (#538, ADR-0048).
//
// campaign_map cascades with the campaign row, so the instant the delete commits
// nothing in the database names those keys any more. A sweep that walks only the
// highlight table therefore does not leave the bytes for later — it loses them
// permanently, silently, with a successful RPC. This test exists because that is
// exactly what shipped.
func TestDeleteCampaign_SweepsMapImages(t *testing.T) {
	t.Parallel()
	store := newFakeArchiveStore()
	id := uuid.New()
	sweeper := &fakeClipSweeper{keys: []string{"clip-1"}, mapKeys: []string{"map-1", "map-2"}}
	srv := rpc.NewCampaignServerWith(rpc.CampaignStores{Active: store, Campaigns: store, Archive: store})
	srv.SetCampaignBlobSweeper(sweeper)

	if _, err := srv.DeleteCampaign(auth.WithTenant(context.Background(), uuid.New()),
		connect.NewRequest(&managementv1.DeleteCampaignRequest{Id: id.String()})); err != nil {
		t.Fatalf("DeleteCampaign: %v", err)
	}
	want := map[string]bool{"clip-1": true, "map-1": true, "map-2": true}
	for _, k := range sweeper.deleted {
		delete(want, k)
	}
	if len(want) != 0 {
		t.Fatalf("blobs left behind by the sweep: %v (swept %v)", want, sweeper.deleted)
	}
	// And the DURABLE backstop must carry them as well — the fast path above is
	// best-effort, so a map image that only ever reached it is still a leak on any
	// process that crashes mid-sweep.
	if store.deleteJobKind == "" {
		t.Fatal("no durable sweep job enqueued")
	}
	payload := string(store.deleteJobPayload)
	for _, k := range []string{"clip-1", "map-1", "map-2"} {
		if !strings.Contains(payload, k) {
			t.Errorf("durable sweep payload omits %q: %s", k, payload)
		}
	}
}

// TestDeleteCampaign_SweepsRecordingChunks: a hard delete drops every recording
// chunk blob too, and carries them in the durable sweep job payload (ADR-0081,
// ADR-0048) before the row cascade removes voice_session_recording_chunk.
func TestDeleteCampaign_SweepsRecordingChunks(t *testing.T) {
	t.Parallel()
	store := newFakeArchiveStore()
	id := uuid.New()
	sweeper := &fakeClipSweeper{
		keys:          []string{"clip-1"},
		recordingKeys: []string{"rec-chunk-0", "rec-chunk-1"},
	}
	srv := rpc.NewCampaignServerWith(rpc.CampaignStores{Active: store, Campaigns: store, Archive: store})
	srv.SetCampaignBlobSweeper(sweeper)

	if _, err := srv.DeleteCampaign(auth.WithTenant(context.Background(), uuid.New()),
		connect.NewRequest(&managementv1.DeleteCampaignRequest{Id: id.String()})); err != nil {
		t.Fatalf("DeleteCampaign: %v", err)
	}
	want := map[string]bool{"clip-1": true, "rec-chunk-0": true, "rec-chunk-1": true}
	for _, k := range sweeper.deleted {
		delete(want, k)
	}
	if len(want) != 0 {
		t.Fatalf("recording chunk blobs left behind by sweep: %v (swept %v)", want, sweeper.deleted)
	}
	if store.deleteJobKind != highlight.JobKindSweepCampaignClips {
		t.Fatalf("durable sweep job kind = %q, want %q", store.deleteJobKind, highlight.JobKindSweepCampaignClips)
	}
	payload := string(store.deleteJobPayload)
	for _, k := range []string{"clip-1", "rec-chunk-0", "rec-chunk-1"} {
		if !strings.Contains(payload, k) {
			t.Errorf("durable sweep payload omits %q: %s", k, payload)
		}
	}
}

// TestDeleteCampaign_EnqueuesDurableClipSweep: a hard delete enqueues the durable
// blob-sweep job carrying the listed clip keys, in the delete's own transaction
// (#308, ADR-0049) — the backstop that survives a crash after the row cascade.
func TestDeleteCampaign_EnqueuesDurableClipSweep(t *testing.T) {
	t.Parallel()
	store := newFakeArchiveStore()
	id := uuid.New()
	sweeper := &fakeClipSweeper{keys: []string{"k1", "k2"}}
	srv := rpc.NewCampaignServerWith(rpc.CampaignStores{Active: store, Campaigns: store, Archive: store})
	srv.SetCampaignBlobSweeper(sweeper)

	if _, err := srv.DeleteCampaign(auth.WithTenant(context.Background(), uuid.New()),
		connect.NewRequest(&managementv1.DeleteCampaignRequest{Id: id.String()})); err != nil {
		t.Fatalf("DeleteCampaign: %v", err)
	}
	if store.deleteJobKind != highlight.JobKindSweepCampaignClips {
		t.Fatalf("durable sweep job not enqueued: kind=%q", store.deleteJobKind)
	}
	// The payload must carry exactly the listed clip keys.
	var p struct {
		ClipKeys []string `json:"clip_keys"`
	}
	if err := json.Unmarshal(store.deleteJobPayload, &p); err != nil {
		t.Fatalf("sweep payload not JSON: %v", err)
	}
	if len(p.ClipKeys) != 2 || p.ClipKeys[0] != "k1" || p.ClipKeys[1] != "k2" {
		t.Fatalf("sweep payload keys = %v, want [k1 k2]", p.ClipKeys)
	}
}

// TestDeleteCampaign_NoClipsNoJob: a campaign with no highlight clips takes the
// plain delete path (no sweep job to enqueue).
func TestDeleteCampaign_NoClipsNoJob(t *testing.T) {
	t.Parallel()
	store := newFakeArchiveStore()
	sweeper := &fakeClipSweeper{} // no keys
	srv := rpc.NewCampaignServerWith(rpc.CampaignStores{Active: store, Campaigns: store, Archive: store})
	srv.SetCampaignBlobSweeper(sweeper)

	if _, err := srv.DeleteCampaign(auth.WithTenant(context.Background(), uuid.New()),
		connect.NewRequest(&managementv1.DeleteCampaignRequest{Id: uuid.New().String()})); err != nil {
		t.Fatalf("DeleteCampaign: %v", err)
	}
	if store.deleteJobKind != "" {
		t.Fatalf("no-clip delete should enqueue no job, got kind=%q", store.deleteJobKind)
	}
	if len(store.deleteCalls) != 1 {
		t.Fatalf("campaign not deleted: %+v", store.deleteCalls)
	}
}

// TestDeleteCampaign_RefusedKeepsClips: a refused delete (not archived) must NOT
// drop any clips (the campaign is still live).
func TestDeleteCampaign_RefusedKeepsClips(t *testing.T) {
	t.Parallel()
	store := newFakeArchiveStore()
	store.deleteCampaignErr = storage.ErrNotArchived
	sweeper := &fakeClipSweeper{keys: []string{"k1"}}
	srv := rpc.NewCampaignServerWith(rpc.CampaignStores{Active: store, Campaigns: store, Archive: store})
	srv.SetCampaignBlobSweeper(sweeper)

	_, err := srv.DeleteCampaign(auth.WithTenant(context.Background(), uuid.New()),
		connect.NewRequest(&managementv1.DeleteCampaignRequest{Id: uuid.New().String()}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("want FailedPrecondition, got %v", err)
	}
	if len(sweeper.deleted) != 0 {
		t.Fatalf("refused delete swept clips: %v", sweeper.deleted)
	}
}

func TestDeleteCampaign_InvalidID(t *testing.T) {
	t.Parallel()
	client := archiveClient(t, newFakeArchiveStore(), storage.User{DiscordUserID: "999"}, uuid.New(), nil)
	_, err := client.DeleteCampaign(context.Background(),
		connect.NewRequest(&managementv1.DeleteCampaignRequest{Id: "nope"}))
	if got := connect.CodeOf(err); got != connect.CodeInvalidArgument {
		t.Errorf("code = %v, want InvalidArgument", got)
	}
}

// TestDeleteCampaign_NotArchivedRefused: a non-archived campaign is refused with
// FailedPrecondition (archive first, #265).
func TestDeleteCampaign_NotArchivedRefused(t *testing.T) {
	t.Parallel()
	store := newFakeArchiveStore()
	store.deleteCampaignErr = storage.ErrNotArchived
	client := archiveClient(t, store, storage.User{DiscordUserID: "999"}, uuid.New(), nil)
	_, err := client.DeleteCampaign(context.Background(),
		connect.NewRequest(&managementv1.DeleteCampaignRequest{Id: uuid.New().String()}))
	if got := connect.CodeOf(err); got != connect.CodeFailedPrecondition {
		t.Errorf("code = %v, want FailedPrecondition", got)
	}
}

func TestDeleteCampaign_UnknownIDNotFound(t *testing.T) {
	t.Parallel()
	store := newFakeArchiveStore()
	store.deleteCampaignErr = storage.ErrNotFound
	client := archiveClient(t, store, storage.User{DiscordUserID: "999"}, uuid.New(), nil)
	_, err := client.DeleteCampaign(context.Background(),
		connect.NewRequest(&managementv1.DeleteCampaignRequest{Id: uuid.New().String()}))
	if got := connect.CodeOf(err); got != connect.CodeNotFound {
		t.Errorf("code = %v, want NotFound", got)
	}
}

// TestDeleteCampaign_LiveSessionRefused: the live session's campaign cannot be
// deleted (#265) — refused before it reaches the store.
func TestDeleteCampaign_LiveSessionRefused(t *testing.T) {
	t.Parallel()
	live := uuid.New()
	store := newFakeArchiveStore()
	client := archiveClient(t, store, storage.User{DiscordUserID: "999"}, uuid.New(), liveMgr(live))

	_, err := client.DeleteCampaign(context.Background(),
		connect.NewRequest(&managementv1.DeleteCampaignRequest{Id: live.String()}))
	if got := connect.CodeOf(err); got != connect.CodeFailedPrecondition {
		t.Errorf("code = %v, want FailedPrecondition", got)
	}
	if len(store.deleteCalls) != 0 {
		t.Errorf("live campaign must not reach the store: %+v", store.deleteCalls)
	}
}

// TestListCampaigns_IncludeArchivedRouting pins the include_archived flag routing
// (#269): true → ListAllCampaigns (archive-inclusive), false → ListCampaigns
// (active only), and an archived campaign's archived_at maps onto the wire.
func TestListCampaigns_IncludeArchivedRouting(t *testing.T) {
	t.Parallel()
	archivedAt := time.Date(2026, 7, 9, 8, 0, 0, 0, time.UTC)
	store := newFakeArchiveStore()
	store.campaignList = []storage.Campaign{{ID: uuid.New(), Name: "Active"}}
	store.allCampaignList = []storage.Campaign{
		{ID: uuid.New(), Name: "Active"},
		{ID: uuid.New(), Name: "Archived", ArchivedAt: &archivedAt},
	}
	client := archiveClient(t, store, storage.User{DiscordUserID: "999"}, uuid.New(), nil)

	// Default (false) → active only.
	activeResp, err := client.ListCampaigns(context.Background(),
		connect.NewRequest(&managementv1.ListCampaignsRequest{}))
	if err != nil {
		t.Fatalf("ListCampaigns(default): %v", err)
	}
	if len(activeResp.Msg.GetCampaigns()) != 1 {
		t.Errorf("default list len = %d, want 1 (active only)", len(activeResp.Msg.GetCampaigns()))
	}

	// include_archived=true → archive-inclusive, and archived_at is on the wire.
	allResp, err := client.ListCampaigns(context.Background(),
		connect.NewRequest(&managementv1.ListCampaignsRequest{IncludeArchived: true}))
	if err != nil {
		t.Fatalf("ListCampaigns(include_archived): %v", err)
	}
	got := allResp.Msg.GetCampaigns()
	if len(got) != 2 {
		t.Fatalf("archive-inclusive list len = %d, want 2", len(got))
	}
	if got[0].GetArchivedAt() != nil {
		t.Errorf("active campaign archived_at should be unset: %+v", got[0])
	}
	if got[1].GetArchivedAt() == nil || !got[1].GetArchivedAt().AsTime().Equal(archivedAt) {
		t.Errorf("archived campaign archived_at = %v, want %v", got[1].GetArchivedAt(), archivedAt)
	}
}

// TestSetActiveCampaign_ArchivedRefused: selecting an archived campaign as the
// Active Campaign is refused (#269) — it is excluded from resolution, so the
// selection would silently resolve to a different campaign.
func TestSetActiveCampaign_ArchivedRefused(t *testing.T) {
	t.Parallel()
	archivedAt := time.Date(2026, 7, 9, 8, 0, 0, 0, time.UTC)
	id := uuid.New()
	store := newFakeArchiveStore()
	store.campaignsByID = map[uuid.UUID]storage.Campaign{id: {ID: id, Name: "Archived", ArchivedAt: &archivedAt}}
	client := archiveClient(t, store, storage.User{DiscordUserID: "999"}, uuid.New(), nil)

	_, err := client.SetActiveCampaign(context.Background(),
		connect.NewRequest(&managementv1.SetActiveCampaignRequest{CampaignId: id.String()}))
	if got := connect.CodeOf(err); got != connect.CodeFailedPrecondition {
		t.Errorf("code = %v, want FailedPrecondition", got)
	}
	// The archived target must never be persisted as a selection.
	if len(store.setActiveCalls) != 0 {
		t.Errorf("archived target must not persist a selection: %+v", store.setActiveCalls)
	}
}

// TestArchiveDelete_ForeignCampaignIsNotFoundBeforeTheLiveGuard is the R8
// regression. liveGuard scans every Tenant's live sessions by bare campaign
// id, and it used to run BEFORE anything tenant-scoped: a caller holding
// another Tenant's campaign id got FailedPrecondition ("backs the live Voice
// Session") while it was live and NotFound otherwise — an existence and
// liveness oracle across the tenant boundary. A campaign outside the caller's
// Tenant must be NotFound whether or not it is live, with no write attempted.
func TestArchiveDelete_ForeignCampaignIsNotFoundBeforeTheLiveGuard(t *testing.T) {
	t.Parallel()
	foreign := uuid.New()
	for _, live := range []bool{true, false} {
		store := newFakeArchiveStore()
		store.notOwned = map[uuid.UUID]bool{foreign: true}
		var sessions *fakeSessionManager
		if live {
			sessions = liveMgr(foreign)
		}
		client := archiveClient(t, store, storage.User{DiscordUserID: "999"}, uuid.New(), sessions)

		_, err := client.ArchiveCampaign(context.Background(),
			connect.NewRequest(&managementv1.ArchiveCampaignRequest{Id: foreign.String()}))
		if got := connect.CodeOf(err); got != connect.CodeNotFound {
			t.Errorf("ArchiveCampaign(foreign, live=%v): code = %v, want NotFound", live, got)
		}
		_, err = client.DeleteCampaign(context.Background(),
			connect.NewRequest(&managementv1.DeleteCampaignRequest{Id: foreign.String()}))
		if got := connect.CodeOf(err); got != connect.CodeNotFound {
			t.Errorf("DeleteCampaign(foreign, live=%v): code = %v, want NotFound", live, got)
		}
		if len(store.archiveCalls) != 0 || len(store.deleteCalls) != 0 {
			t.Errorf("live=%v: a write was attempted on a foreign campaign (archive=%v delete=%v)",
				live, store.archiveCalls, store.deleteCalls)
		}
	}
}

// TestDeleteCampaign_ForeignCampaignBlobKeysAreNeverListed is the other half
// of R8: DeleteCampaign listed the campaign's blob keys — by bare campaign id,
// through three unscoped listers — before the tenant-scoped delete refused. A
// foreign id must be turned away before a single key is read.
func TestDeleteCampaign_ForeignCampaignBlobKeysAreNeverListed(t *testing.T) {
	t.Parallel()
	foreign := uuid.New()
	store := newFakeArchiveStore()
	store.notOwned = map[uuid.UUID]bool{foreign: true}
	sweeper := &fakeClipSweeper{
		keys:          []string{"foreign-clip"},
		mapKeys:       []string{"foreign-map"},
		recordingKeys: []string{"foreign-rec-chunk"},
	}
	srv := rpc.NewCampaignServerWith(rpc.CampaignStores{Active: store, Campaigns: store, Archive: store})
	srv.SetCampaignBlobSweeper(sweeper)

	_, err := srv.DeleteCampaign(auth.WithTenant(context.Background(), uuid.New()),
		connect.NewRequest(&managementv1.DeleteCampaignRequest{Id: foreign.String()}))
	if got := connect.CodeOf(err); got != connect.CodeNotFound {
		t.Fatalf("code = %v, want NotFound", got)
	}
	if sweeper.listed != 0 {
		t.Errorf("blob keys of a foreign campaign were listed %d time(s) before the tenant check", sweeper.listed)
	}
	if len(sweeper.deleted) != 0 || store.deleteJobKind != "" {
		t.Errorf("a foreign campaign's blobs were swept (%v) or a sweep job enqueued (%q)", sweeper.deleted, store.deleteJobKind)
	}
}

// TestArchiveDelete_OwnLiveCampaignStillRefused keeps the guard itself: the
// caller's OWN campaign, live, is still FailedPrecondition — the ownership
// check goes in front of the live guard, it does not replace it.
func TestArchiveDelete_OwnLiveCampaignStillRefused(t *testing.T) {
	t.Parallel()
	own := uuid.New()
	store := newFakeArchiveStore()
	client := archiveClient(t, store, storage.User{DiscordUserID: "999"}, uuid.New(), liveMgr(own))

	_, err := client.ArchiveCampaign(context.Background(),
		connect.NewRequest(&managementv1.ArchiveCampaignRequest{Id: own.String()}))
	if got := connect.CodeOf(err); got != connect.CodeFailedPrecondition {
		t.Errorf("ArchiveCampaign(own, live): code = %v, want FailedPrecondition", got)
	}
	_, err = client.DeleteCampaign(context.Background(),
		connect.NewRequest(&managementv1.DeleteCampaignRequest{Id: own.String()}))
	if got := connect.CodeOf(err); got != connect.CodeFailedPrecondition {
		t.Errorf("DeleteCampaign(own, live): code = %v, want FailedPrecondition", got)
	}
	if len(store.ownershipChecks) != 2 {
		t.Errorf("ownership checks = %v, want one per call", store.ownershipChecks)
	}
}
