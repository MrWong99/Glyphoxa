package rpc_test

import (
	"context"
	"math"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1/managementv1connect"
	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/rpc"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// TestGetActiveCampaign_CSRFExemptRead (#752): GetActiveCampaign is a
// NO_SIDE_EFFECTS read, so with the CSRF interceptor mounted and no
// double-submit token it still reaches the handler, while the sibling
// SetActiveCampaign mutation is refused PermissionDenied.
func TestGetActiveCampaign_CSRFExemptRead(t *testing.T) {
	t.Parallel()
	store := newFakeManagementStore()
	store.campaign = storage.Campaign{ID: uuid.New(), Name: "Lost Mine"}
	client := campaignClientServe(t, rpc.NewCampaignServerWith(rpc.CampaignStores{Active: store, Campaigns: store}),
		connect.WithInterceptors(auth.NewCSRFInterceptor()),
	)
	ctx := context.Background()

	if _, err := client.GetActiveCampaign(ctx, connect.NewRequest(&managementv1.GetActiveCampaignRequest{})); err != nil {
		t.Errorf("GetActiveCampaign without a CSRF token = %v, want the campaign (CSRF-exempt read)", err)
	}
	_, err := client.SetActiveCampaign(ctx, connect.NewRequest(&managementv1.SetActiveCampaignRequest{CampaignId: store.campaign.ID.String()}))
	if got := connect.CodeOf(err); got != connect.CodePermissionDenied {
		t.Errorf("SetActiveCampaign code = %v, want PermissionDenied (CSRF-guarded mutation) — parity check", got)
	}
}

// mgmtClient stands up the CampaignService handler over the management slice
// (Active + Campaigns, one fakeManagementStore serves both, #445) with an
// injected operator + tenant (the auth interceptor stack's resolved principal,
// ADR-0039) and an optional live Voice Session source, returning a
// Connect-JSON client. The management RPCs (#264) need both: CreateCampaign
// resolves the tenant, and SetActiveCampaign resolves the operator's
// DiscordUserID.
func mgmtClient(t *testing.T, store *fakeManagementStore, user storage.User, tenantID uuid.UUID, sessions *fakeSessionManager) managementv1connect.CampaignServiceClient {
	t.Helper()
	return campaignClientAs(t, rpc.CampaignStores{Active: store, Campaigns: store}, user, tenantID, sessions)
}

func TestListCampaigns_NameOrdered(t *testing.T) {
	t.Parallel()
	// The store already returns name-ordered rows (ListCampaigns SQL); the handler
	// maps them 1:1, so assert the order is preserved onto the wire.
	store := newFakeManagementStore()
	store.campaignList = []storage.Campaign{
		{ID: uuid.New(), TenantID: uuid.New(), Name: "Alpha Quest", System: "dnd5e", Language: "en"},
		{ID: uuid.New(), TenantID: uuid.New(), Name: "Lost Mine", System: "pf2e", Language: "de"},
	}
	client := mgmtClient(t, store, storage.User{DiscordUserID: "999"}, uuid.New(), nil)

	resp, err := client.ListCampaigns(context.Background(),
		connect.NewRequest(&managementv1.ListCampaignsRequest{}))
	if err != nil {
		t.Fatalf("ListCampaigns: %v", err)
	}
	got := resp.Msg.GetCampaigns()
	if len(got) != 2 {
		t.Fatalf("campaigns len = %d, want 2", len(got))
	}
	if got[0].GetName() != "Alpha Quest" || got[1].GetName() != "Lost Mine" {
		t.Errorf("order not preserved: %q, %q", got[0].GetName(), got[1].GetName())
	}
	if got[1].GetSystem() != "pf2e" || got[1].GetLanguage() != "de" {
		t.Errorf("fields not mapped: %+v", got[1])
	}
}

func TestListCampaigns_Empty(t *testing.T) {
	t.Parallel()
	client := mgmtClient(t, newFakeManagementStore(), storage.User{DiscordUserID: "999"}, uuid.New(), nil)

	resp, err := client.ListCampaigns(context.Background(),
		connect.NewRequest(&managementv1.ListCampaignsRequest{}))
	if err != nil {
		t.Fatalf("ListCampaigns: %v", err)
	}
	if got := len(resp.Msg.GetCampaigns()); got != 0 {
		t.Errorf("campaigns len = %d, want 0", got)
	}
}

func TestListCampaigns_Internal(t *testing.T) {
	t.Parallel()
	store := newFakeManagementStore()
	store.listCampaignErr = errAny
	client := mgmtClient(t, store, storage.User{DiscordUserID: "999"}, uuid.New(), nil)

	_, err := client.ListCampaigns(context.Background(),
		connect.NewRequest(&managementv1.ListCampaignsRequest{}))
	if got := connect.CodeOf(err); got != connect.CodeInternal {
		t.Errorf("code = %v, want Internal", got)
	}
}

func TestCreateCampaign_HappyPath(t *testing.T) {
	t.Parallel()
	store := newFakeManagementStore()
	tenantID := uuid.New()
	client := mgmtClient(t, store, storage.User{DiscordUserID: "999"}, tenantID, nil)

	resp, err := client.CreateCampaign(context.Background(),
		connect.NewRequest(&managementv1.CreateCampaignRequest{
			Name: "New Campaign", System: "dnd5e", Language: "en",
		}))
	if err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	c := resp.Msg.GetCampaign()
	if c.GetName() != "New Campaign" || c.GetSystem() != "dnd5e" || c.GetLanguage() != "en" {
		t.Errorf("fields not mapped: %+v", c)
	}
	if c.GetTenantId() != tenantID.String() {
		t.Errorf("tenant_id = %q, want the server-resolved %q", c.GetTenantId(), tenantID)
	}
	// The tenant must come from the context, never the request — assert the store
	// was asked to create under the resolved tenant.
	if len(store.createdCampaigns) != 1 || store.createdCampaigns[0].TenantID != tenantID {
		t.Errorf("store create tenant = %+v, want %s", store.createdCampaigns, tenantID)
	}
	if store.createdCampaigns[0].Name != "New Campaign" {
		t.Errorf("store create name = %q", store.createdCampaigns[0].Name)
	}
}

func TestCreateCampaign_EmptyNameInvalid(t *testing.T) {
	t.Parallel()
	store := newFakeManagementStore()
	client := mgmtClient(t, store, storage.User{DiscordUserID: "999"}, uuid.New(), nil)

	// Whitespace-only is treated as empty (trimmed), like CreateNode.
	_, err := client.CreateCampaign(context.Background(),
		connect.NewRequest(&managementv1.CreateCampaignRequest{Name: "   "}))
	if got := connect.CodeOf(err); got != connect.CodeInvalidArgument {
		t.Errorf("code = %v, want InvalidArgument", got)
	}
	if len(store.createdCampaigns) != 0 {
		t.Errorf("store should not have been asked to create: %+v", store.createdCampaigns)
	}
}

func TestCreateCampaign_NoTenantUnauthenticated(t *testing.T) {
	t.Parallel()
	// No tenant injected → the handler treats it as unauthenticated.
	client := mgmtClient(t, newFakeManagementStore(), storage.User{DiscordUserID: "999"}, uuid.Nil, nil)

	_, err := client.CreateCampaign(context.Background(),
		connect.NewRequest(&managementv1.CreateCampaignRequest{Name: "x"}))
	if got := connect.CodeOf(err); got != connect.CodeUnauthenticated {
		t.Errorf("code = %v, want Unauthenticated", got)
	}
}

func TestCreateCampaign_Internal(t *testing.T) {
	t.Parallel()
	store := newFakeManagementStore()
	store.createCampaignErr = errAny
	client := mgmtClient(t, store, storage.User{DiscordUserID: "999"}, uuid.New(), nil)

	_, err := client.CreateCampaign(context.Background(),
		connect.NewRequest(&managementv1.CreateCampaignRequest{Name: "x"}))
	if got := connect.CodeOf(err); got != connect.CodeInternal {
		t.Errorf("code = %v, want Internal", got)
	}
}

func TestUpdateCampaign_HappyPath(t *testing.T) {
	t.Parallel()
	store := newFakeManagementStore()
	id := uuid.New()
	tenantID := uuid.New()
	store.campaignsByID = map[uuid.UUID]storage.Campaign{
		id: {ID: id, TenantID: tenantID, Name: "Old", System: "old-sys", Language: "en"},
	}
	client := mgmtClient(t, store, storage.User{DiscordUserID: "999"}, tenantID, nil)

	resp, err := client.UpdateCampaign(context.Background(),
		connect.NewRequest(&managementv1.UpdateCampaignRequest{
			Id: id.String(), Name: "Renamed", System: "dnd5e", Language: "de",
		}))
	if err != nil {
		t.Fatalf("UpdateCampaign: %v", err)
	}
	c := resp.Msg.GetCampaign()
	if c.GetName() != "Renamed" || c.GetSystem() != "dnd5e" || c.GetLanguage() != "de" {
		t.Errorf("update not applied: %+v", c)
	}
	// System/Language written opaquely — verbatim, no validation/curation.
	if len(store.updatedCampaigns) != 1 {
		t.Fatalf("store updates = %d, want 1", len(store.updatedCampaigns))
	}
	u := store.updatedCampaigns[0]
	if u.System != "dnd5e" || u.Language != "de" || u.Name != "Renamed" {
		t.Errorf("store update not opaque round-trip: %+v", u)
	}
	// The write is scoped to the ctx tenant (#473) — never a client-supplied one.
	if u.TenantID != tenantID {
		t.Errorf("update tenant = %s, want the ctx tenant %s", u.TenantID, tenantID)
	}
}

// TestUpdateCampaign_TapeArmed pins the rollover-tape opt-in through the RPC
// (#306, ADR-0051): setting tape_armed=true persists and is returned, and a
// later update that omits tape_armed (the optional field) leaves it armed rather
// than silently disarming it.
func TestUpdateCampaign_TapeArmed(t *testing.T) {
	t.Parallel()
	store := newFakeManagementStore()
	id := uuid.New()
	tenantID := uuid.New()
	store.campaignsByID = map[uuid.UUID]storage.Campaign{
		id: {ID: id, TenantID: tenantID, Name: "Old", Language: "en"},
	}
	client := mgmtClient(t, store, storage.User{DiscordUserID: "999"}, tenantID, nil)

	armed := true
	resp, err := client.UpdateCampaign(context.Background(),
		connect.NewRequest(&managementv1.UpdateCampaignRequest{
			Id: id.String(), Name: "Old", TapeArmed: &armed,
		}))
	if err != nil {
		t.Fatalf("UpdateCampaign (arm): %v", err)
	}
	if !resp.Msg.GetCampaign().GetTapeArmed() {
		t.Fatalf("tape_armed not returned after arm: %+v", resp.Msg.GetCampaign())
	}

	// A subsequent update that omits tape_armed must not disarm it.
	resp, err = client.UpdateCampaign(context.Background(),
		connect.NewRequest(&managementv1.UpdateCampaignRequest{
			Id: id.String(), Name: "Renamed",
		}))
	if err != nil {
		t.Fatalf("UpdateCampaign (rename): %v", err)
	}
	if !resp.Msg.GetCampaign().GetTapeArmed() {
		t.Fatalf("omitting tape_armed disarmed the campaign: %+v", resp.Msg.GetCampaign())
	}
}

// TestUpdateCampaign_HighlightKnobs pins the Session-Highlights tuning pair
// through the RPC (#632 follow-up): an in-range write persists and is returned,
// an update omitting the optional fields leaves them unchanged, and an explicit
// 0 is a real write (back to the engine default), not an omission.
func TestUpdateCampaign_HighlightKnobs(t *testing.T) {
	t.Parallel()
	store := newFakeManagementStore()
	id := uuid.New()
	tenantID := uuid.New()
	store.campaignsByID = map[uuid.UUID]storage.Campaign{
		id: {ID: id, TenantID: tenantID, Name: "Old", Language: "de"},
	}
	client := mgmtClient(t, store, storage.User{DiscordUserID: "999"}, tenantID, nil)

	bar := 4.5
	cw := int32(1)
	resp, err := client.UpdateCampaign(context.Background(),
		connect.NewRequest(&managementv1.UpdateCampaignRequest{
			Id: id.String(), Name: "Old", HighlightBar: &bar, HighlightConfirmWindows: &cw,
		}))
	if err != nil {
		t.Fatalf("UpdateCampaign (set knobs): %v", err)
	}
	if got := resp.Msg.GetCampaign(); got.GetHighlightBar() != 4.5 || got.GetHighlightConfirmWindows() != 1 {
		t.Fatalf("knobs not returned after set: bar=%v cw=%v", got.GetHighlightBar(), got.GetHighlightConfirmWindows())
	}

	// An update omitting both optional fields must not reset them.
	resp, err = client.UpdateCampaign(context.Background(),
		connect.NewRequest(&managementv1.UpdateCampaignRequest{
			Id: id.String(), Name: "Renamed",
		}))
	if err != nil {
		t.Fatalf("UpdateCampaign (rename): %v", err)
	}
	if got := resp.Msg.GetCampaign(); got.GetHighlightBar() != 4.5 || got.GetHighlightConfirmWindows() != 1 {
		t.Fatalf("omitting the knobs reset them: bar=%v cw=%v", got.GetHighlightBar(), got.GetHighlightConfirmWindows())
	}

	// Explicit 0 is a real write: it restores the engine default.
	zeroBar, zeroCW := 0.0, int32(0)
	resp, err = client.UpdateCampaign(context.Background(),
		connect.NewRequest(&managementv1.UpdateCampaignRequest{
			Id: id.String(), Name: "Renamed", HighlightBar: &zeroBar, HighlightConfirmWindows: &zeroCW,
		}))
	if err != nil {
		t.Fatalf("UpdateCampaign (reset knobs): %v", err)
	}
	if got := resp.Msg.GetCampaign(); got.GetHighlightBar() != 0 || got.GetHighlightConfirmWindows() != 0 {
		t.Fatalf("explicit 0 did not reset the knobs: bar=%v cw=%v", got.GetHighlightBar(), got.GetHighlightConfirmWindows())
	}
}

// TestUpdateCampaign_HighlightKnobsRange pins the RPC-layer range authority
// (#632 follow-up): out-of-range or non-finite knob values are refused with
// CodeInvalidArgument and nothing is written.
func TestUpdateCampaign_HighlightKnobsRange(t *testing.T) {
	t.Parallel()
	store := newFakeManagementStore()
	id := uuid.New()
	tenantID := uuid.New()
	store.campaignsByID = map[uuid.UUID]storage.Campaign{
		id: {ID: id, TenantID: tenantID, Name: "Old", Language: "en"},
	}
	client := mgmtClient(t, store, storage.User{DiscordUserID: "999"}, tenantID, nil)

	for name, req := range map[string]*managementv1.UpdateCampaignRequest{
		"bar above 10": {Id: id.String(), Name: "Old", HighlightBar: ptrFloat(10.5)},
		"bar negative": {Id: id.String(), Name: "Old", HighlightBar: ptrFloat(-1)},
		"bar NaN":      {Id: id.String(), Name: "Old", HighlightBar: ptrFloat(math.NaN())},
		"cw above 10":  {Id: id.String(), Name: "Old", HighlightConfirmWindows: ptrInt32(11)},
		"cw negative":  {Id: id.String(), Name: "Old", HighlightConfirmWindows: ptrInt32(-1)},
	} {
		_, err := client.UpdateCampaign(context.Background(), connect.NewRequest(req))
		if connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("%s: err = %v, want CodeInvalidArgument", name, err)
		}
	}
	if n := len(store.updatedCampaigns); n != 0 {
		t.Fatalf("rejected requests reached the store: %d writes", n)
	}
}

func ptrFloat(v float64) *float64 { return &v }
func ptrInt32(v int32) *int32     { return &v }
func ptrString(v string) *string  { return &v }

// TestUpdateCampaign_RecapStyle pins the optional per-campaign recap_style
// field: setting persists and trims surrounding whitespace, omitting leaves the
// stored style unchanged, and an explicit empty/whitespace string clears it.
func TestUpdateCampaign_RecapStyle(t *testing.T) {
	t.Parallel()
	store := newFakeManagementStore()
	id := uuid.New()
	tenantID := uuid.New()
	store.campaignsByID = map[uuid.UUID]storage.Campaign{
		id: {ID: id, TenantID: tenantID, Name: "Old", Language: "de"},
	}
	client := mgmtClient(t, store, storage.User{DiscordUserID: "999"}, tenantID, nil)

	resp, err := client.UpdateCampaign(context.Background(),
		connect.NewRequest(&managementv1.UpdateCampaignRequest{
			Id: id.String(), Name: "Old", RecapStyle: ptrString("  Write as rhyming riddles.\nKeep it playful.  "),
		}))
	if err != nil {
		t.Fatalf("UpdateCampaign (set recap_style): %v", err)
	}
	const want = "Write as rhyming riddles.\nKeep it playful."
	if got := resp.Msg.GetCampaign().GetRecapStyle(); got != want {
		t.Fatalf("RecapStyle after set = %q, want %q", got, want)
	}

	// Omitting recap_style must not clear it.
	resp, err = client.UpdateCampaign(context.Background(),
		connect.NewRequest(&managementv1.UpdateCampaignRequest{
			Id: id.String(), Name: "Renamed",
		}))
	if err != nil {
		t.Fatalf("UpdateCampaign (omit recap_style): %v", err)
	}
	if got := resp.Msg.GetCampaign().GetRecapStyle(); got != want {
		t.Fatalf("RecapStyle after omit = %q, want %q", got, want)
	}

	// Explicit whitespace-only clears back to empty.
	resp, err = client.UpdateCampaign(context.Background(),
		connect.NewRequest(&managementv1.UpdateCampaignRequest{
			Id: id.String(), Name: "Renamed", RecapStyle: ptrString("   \n\t "),
		}))
	if err != nil {
		t.Fatalf("UpdateCampaign (clear recap_style): %v", err)
	}
	if got := resp.Msg.GetCampaign().GetRecapStyle(); got != "" {
		t.Fatalf("RecapStyle after clear = %q, want empty", got)
	}
}

// TestUpdateCampaign_OpaqueFreeText pins the #264 opacity rule: an arbitrary,
// non-vocabulary system/language string reaches storage verbatim — no validation
// rejects it (curation is the settings-editor slice's call).
func TestUpdateCampaign_OpaqueFreeText(t *testing.T) {
	t.Parallel()
	store := newFakeManagementStore()
	id := uuid.New()
	store.campaignsByID = map[uuid.UUID]storage.Campaign{id: {ID: id, Name: "Old"}}
	client := mgmtClient(t, store, storage.User{DiscordUserID: "999"}, uuid.New(), nil)

	const gibberishSystem = "Homebrew: 3d6-in-order ⚔️"
	const gibberishLang = "Middle Draconic (made up)"
	resp, err := client.UpdateCampaign(context.Background(),
		connect.NewRequest(&managementv1.UpdateCampaignRequest{
			Id: id.String(), Name: "Kept", System: gibberishSystem, Language: gibberishLang,
		}))
	if err != nil {
		t.Fatalf("UpdateCampaign: %v", err)
	}
	if resp.Msg.GetCampaign().GetSystem() != gibberishSystem || resp.Msg.GetCampaign().GetLanguage() != gibberishLang {
		t.Errorf("opaque strings not preserved: %+v", resp.Msg.GetCampaign())
	}
}

func TestUpdateCampaign_InvalidID(t *testing.T) {
	t.Parallel()
	client := mgmtClient(t, newFakeManagementStore(), storage.User{DiscordUserID: "999"}, uuid.New(), nil)

	_, err := client.UpdateCampaign(context.Background(),
		connect.NewRequest(&managementv1.UpdateCampaignRequest{Id: "not-a-uuid", Name: "x"}))
	if got := connect.CodeOf(err); got != connect.CodeInvalidArgument {
		t.Errorf("code = %v, want InvalidArgument", got)
	}
}

func TestUpdateCampaign_EmptyNameInvalid(t *testing.T) {
	t.Parallel()
	client := mgmtClient(t, newFakeManagementStore(), storage.User{DiscordUserID: "999"}, uuid.New(), nil)

	_, err := client.UpdateCampaign(context.Background(),
		connect.NewRequest(&managementv1.UpdateCampaignRequest{Id: uuid.New().String(), Name: "  "}))
	if got := connect.CodeOf(err); got != connect.CodeInvalidArgument {
		t.Errorf("code = %v, want InvalidArgument", got)
	}
}

func TestUpdateCampaign_UnknownIDNotFound(t *testing.T) {
	t.Parallel()
	// campaignsByID is empty, so UpdateCampaign returns ErrNotFound.
	client := mgmtClient(t, newFakeManagementStore(), storage.User{DiscordUserID: "999"}, uuid.New(), nil)

	_, err := client.UpdateCampaign(context.Background(),
		connect.NewRequest(&managementv1.UpdateCampaignRequest{Id: uuid.New().String(), Name: "x"}))
	if got := connect.CodeOf(err); got != connect.CodeNotFound {
		t.Errorf("code = %v, want NotFound", got)
	}
}

func TestSetActiveCampaign_HappyPath(t *testing.T) {
	t.Parallel()
	store := newFakeManagementStore()
	tenantID := uuid.New()
	target := storage.Campaign{ID: uuid.New(), TenantID: tenantID, Name: "Target"}
	store.campaignsByID = map[uuid.UUID]storage.Campaign{target.ID: target}
	// No live session and no durable selection lookup wired: the resolved read
	// falls through to the durable selection, which the fake returns from forUser.
	store.forUser = target
	client := mgmtClient(t, store, storage.User{DiscordUserID: "operator-42"}, tenantID, nil)

	resp, err := client.SetActiveCampaign(context.Background(),
		connect.NewRequest(&managementv1.SetActiveCampaignRequest{CampaignId: target.ID.String()}))
	if err != nil {
		t.Fatalf("SetActiveCampaign: %v", err)
	}
	if got := resp.Msg.GetCampaign().GetId(); got != target.ID.String() {
		t.Errorf("resolved campaign = %s, want %s", got, target.ID)
	}
	// The selection is keyed on the operator's DiscordUserID — the SAME row
	// /glyphoxa use writes (migration 00014).
	if len(store.setActiveCalls) != 1 {
		t.Fatalf("SetActiveCampaign calls = %d, want 1", len(store.setActiveCalls))
	}
	call := store.setActiveCalls[0]
	if call.discordUserID != "operator-42" || call.campaignID != target.ID {
		t.Errorf("durable write = %+v, want {operator-42 %s}", call, target.ID)
	}
}

func TestSetActiveCampaign_InvalidID(t *testing.T) {
	t.Parallel()
	client := mgmtClient(t, newFakeManagementStore(), storage.User{DiscordUserID: "999"}, uuid.New(), nil)

	_, err := client.SetActiveCampaign(context.Background(),
		connect.NewRequest(&managementv1.SetActiveCampaignRequest{CampaignId: "nope"}))
	if got := connect.CodeOf(err); got != connect.CodeInvalidArgument {
		t.Errorf("code = %v, want InvalidArgument", got)
	}
}

func TestSetActiveCampaign_UnknownIDNotFound(t *testing.T) {
	t.Parallel()
	// campaignsByID is empty → the pre-write GetCampaign validation returns
	// ErrNotFound, and the selection is never persisted.
	store := newFakeManagementStore()
	client := mgmtClient(t, store, storage.User{DiscordUserID: "999"}, uuid.New(), nil)

	_, err := client.SetActiveCampaign(context.Background(),
		connect.NewRequest(&managementv1.SetActiveCampaignRequest{CampaignId: uuid.New().String()}))
	if got := connect.CodeOf(err); got != connect.CodeNotFound {
		t.Errorf("code = %v, want NotFound", got)
	}
	if len(store.setActiveCalls) != 0 {
		t.Errorf("unknown id must not persist a selection: %+v", store.setActiveCalls)
	}
}

// TestSetActiveCampaignLiveFirstWins pins the live-first resolution rule (#222,
// #264): setting a durable selection (D) while a Voice Session is live (bound to
// L) returns the LIVE campaign, not the one just selected — the durable write
// still happens (both surfaces stay in lockstep), but the resolved Active Campaign
// honors the live session.
func TestSetActiveCampaignLiveFirstWins(t *testing.T) {
	t.Parallel()
	tenantID := uuid.New()
	live := storage.Campaign{ID: uuid.New(), TenantID: tenantID, Name: "Live L"}
	durable := storage.Campaign{ID: uuid.New(), TenantID: tenantID, Name: "Durable D"}
	store := newFakeManagementStore()
	store.campaignsByID = map[uuid.UUID]storage.Campaign{live.ID: live, durable.ID: durable}
	store.forUser = durable // the durable selection, were live-first not in force
	client := mgmtClient(t, store, storage.User{DiscordUserID: "999"}, tenantID, liveMgr(live.ID))

	resp, err := client.SetActiveCampaign(context.Background(),
		connect.NewRequest(&managementv1.SetActiveCampaignRequest{CampaignId: durable.ID.String()}))
	if err != nil {
		t.Fatalf("SetActiveCampaign: %v", err)
	}
	// The durable selection was still written (lockstep with /glyphoxa use)...
	if len(store.setActiveCalls) != 1 || store.setActiveCalls[0].campaignID != durable.ID {
		t.Errorf("durable selection not written: %+v", store.setActiveCalls)
	}
	// ...but the resolved Active Campaign is the LIVE session's, not D.
	if got := resp.Msg.GetCampaign().GetId(); got != live.ID.String() {
		t.Errorf("resolved campaign = %s, want the LIVE session campaign %s (not the just-selected %s)",
			got, live.ID, durable.ID)
	}
}

// TestGetActiveCampaign_WritesNothing pins that the RPC is a pure read (the
// premise of its NO_SIDE_EFFECTS marker, #752): resolving the most-recent fallback
// (no durable selection yet) does not lazily persist it.
func TestGetActiveCampaign_WritesNothing(t *testing.T) {
	t.Parallel()
	tenantID := uuid.New()
	recent := storage.Campaign{ID: uuid.New(), TenantID: tenantID, Name: "Recent"}
	store := newFakeManagementStore()
	store.campaign = recent
	client := mgmtClient(t, store, storage.User{DiscordUserID: "999"}, tenantID, nil)

	resp, err := client.GetActiveCampaign(context.Background(), connect.NewRequest(&managementv1.GetActiveCampaignRequest{}))
	if err != nil || resp.Msg.GetCampaign().GetId() != recent.ID.String() {
		t.Fatalf("GetActiveCampaign = %v, %v; want the most-recent fallback", resp, err)
	}
	if len(store.setActiveCalls) != 0 || len(store.createdCampaigns) != 0 || len(store.updatedCampaigns) != 0 {
		t.Fatalf("GetActiveCampaign wrote: setActive %v, created %v, updated %v; want nothing",
			store.setActiveCalls, store.createdCampaigns, store.updatedCampaigns)
	}
}
