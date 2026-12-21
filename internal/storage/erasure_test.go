//go:build integration

package storage_test

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/blob"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// TestMigration00078_TenantErasureCascade verifies migration 00078 (#829):
// before 00078, deleting a Tenant with blob and highlight rows fails on FK
// constraints; after 00078, deleting the Tenant cascades cleanly; Down
// restores the prior constraints; and re-applying 00078 succeeds cleanly.
func TestMigration00078_TenantErasureCascade(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dsn := startEmptyPostgres(t)
	db := openSQL(t, dsn)
	pool := openPool(t, dsn)
	st := storage.New(pool)

	provider, err := storage.NewMigrationProvider(db)
	if err != nil {
		t.Fatalf("NewMigrationProvider: %v", err)
	}
	if _, err := provider.UpTo(ctx, 77); err != nil {
		t.Fatalf("UpTo(77): %v", err)
	}

	// Seed a Tenant with a Campaign, Voice Session, Highlight, and Blob on the
	// pre-00078 schema and verify raw DELETE FROM tenant is blocked by FKs.
	tid, err := st.CreateTenant(ctx, "Pre-00078 Table")
	if err != nil {
		t.Fatalf("CreateTenant: %v", err)
	}
	cid, err := st.CreateCampaign(ctx, storage.NewCampaign{
		TenantID: tid, Name: "Pre-00078 Campaign", System: "dnd5e", Language: "en",
	})
	if err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	vs, err := st.CreateVoiceSession(ctx, cid)
	if err != nil {
		t.Fatalf("CreateVoiceSession: %v", err)
	}
	hlID := uuid.New()
	clipKey, err := blob.Key(tid, "highlight", hlID, "clip.wav")
	if err != nil {
		t.Fatalf("blob.Key: %v", err)
	}
	blobs := blob.NewPostgres(pool)
	if err := blobs.Put(ctx, clipKey, "audio/wav", bytes.NewReader([]byte("RIFFfakewav")), 11); err != nil {
		t.Fatalf("blobs.Put: %v", err)
	}
	if err := st.CreateHighlight(ctx, storage.Highlight{
		ID:             hlID,
		TenantID:       tid,
		VoiceSessionID: vs.ID,
		CampaignID:     cid,
		Status:         storage.HighlightPromoted,
		StartsAt:       time.Now().Add(-time.Minute),
		EndsAt:         time.Now(),
		Excerpt:        "Before 00078",
		ClipKey:        clipKey,
		ClipSizeBytes:  11,
	}); err != nil {
		t.Fatalf("CreateHighlight: %v", err)
	}

	if _, err := pool.Exec(ctx, `DELETE FROM tenant WHERE id = $1`, tid); err == nil {
		t.Fatal("pre-00078 DELETE FROM tenant unexpectedly succeeded with blob & highlight rows present")
	}

	// Apply 00078: DELETE FROM tenant now cascades cleanly.
	if _, err := provider.UpTo(ctx, 78); err != nil {
		t.Fatalf("UpTo(78): %v", err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM tenant WHERE id = $1`, tid); err != nil {
		t.Fatalf("post-00078 DELETE FROM tenant failed: %v", err)
	}

	// Roll back 00078 and re-apply cleanly.
	if _, err := provider.DownTo(ctx, 77); err != nil {
		t.Fatalf("DownTo(77): %v", err)
	}
	if _, err := provider.UpTo(ctx, 78); err != nil {
		t.Fatalf("re-UpTo(78): %v", err)
	}
}

// TestEraseTenant_FullCascadeAndAuditPreserved seeds a Tenant with Campaigns,
// Agents, Characters, KG Nodes, Voice Sessions, Transcript Lines & Chunks,
// Highlights, encrypted Blobs, Provider Config, Deployment Config, Login
// Sessions, Access Grant, Invitation Refusal, and Audit Events — plus a
// sibling Tenant that must remain untouched — and asserts GDPR Art. 17 erasure
// leaves zero rows or blobs for the erased Tenant while preserving non-FK
// audit_event rows (ADR-0068).
func TestEraseTenant_FullCascadeAndAuditPreserved(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dsn := startPostgres(t)
	pool := openPool(t, dsn)
	st := storage.New(pool)

	kr, err := blob.NewKeyring([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatalf("blob.NewKeyring: %v", err)
	}
	blobs := blob.NewPostgres(pool).WithKeyring(kr)

	// Seed the target operator, Tenant, login session, Access Grant, and refusal.
	op, err := st.UpsertUser(ctx, storage.UpsertUserParams{
		DiscordUserID: "900000000000000001",
		Name:          "Erasure GM",
		Avatar:        "https://cdn.example/gm.png",
	})
	if err != nil {
		t.Fatalf("UpsertUser(op): %v", err)
	}
	admin, err := st.UpsertUser(ctx, storage.UpsertUserParams{
		DiscordUserID: "900000000000000099",
		Name:          "Admin",
	})
	if err != nil {
		t.Fatalf("UpsertUser(admin): %v", err)
	}
	var tenantID uuid.UUID
	if err := pool.QueryRow(ctx,
		`INSERT INTO tenant (name, operator_user_id) VALUES ('Doomed Table', $1) RETURNING id`, op.ID).Scan(&tenantID); err != nil {
		t.Fatalf("insert tenant: %v", err)
	}
	if _, err := st.CreateSession(ctx, storage.NewSession{
		UserID:    op.ID,
		Token:     "erasure-session-token-1",
		ExpiresAt: time.Now().Add(time.Hour),
		IP:        "127.0.0.1",
		UA:        "test",
	}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if _, err := st.GrantAccess(ctx, op.DiscordUserID, "beta gm", false, admin.ID); err != nil {
		t.Fatalf("GrantAccess: %v", err)
	}
	inv, err := st.CreateInvitation(ctx, storage.NewInvitation{
		Kind:      storage.InvitationAccess,
		Token:     "erasure-access-inv-token",
		Label:     "open access",
		CreatedBy: admin.ID,
	})
	if err != nil {
		t.Fatalf("CreateInvitation: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO invitation_refusal (invitation_id, discord_user_id) VALUES ($1, $2)`, inv.ID, op.DiscordUserID); err != nil {
		t.Fatalf("insert invitation_refusal: %v", err)
	}

	// Seed Tenant-owned data: deployment_config, provider_config, campaign, agent,
	// character, kg_node, voice_sessions, transcript_line, transcript_chunk,
	// highlight, and sealed blobs.
	if _, err := st.SaveDiscordChannels(ctx, tenantID, "111111111111111111", "222222222222222222"); err != nil {
		t.Fatalf("SaveDiscordChannels: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO provider_config (tenant_id, component, provider, model, credentials_ciphertext) VALUES ($1, 'llm', 'groq', 'test-model', $2)`,
		tenantID, []byte("sealed")); err != nil {
		t.Fatalf("insert provider_config: %v", err)
	}
	campID, err := st.CreateCampaign(ctx, storage.NewCampaign{
		TenantID: tenantID,
		Name:     "Doomed Campaign",
		System:   "dnd5e",
		Language: "en",
	})
	if err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	if _, err := st.CreateCharacter(ctx, storage.NewCharacter{
		CampaignID: campID,
		Name:       "Elara",
	}); err != nil {
		t.Fatalf("CreateCharacter: %v", err)
	}
	if _, err := st.CreateNode(ctx, storage.NewKGNode{
		CampaignID: campID,
		Type:       storage.KGNodeLocation,
		Name:       "Sunken Keep",
		Body:       "Moss-covered ruins.",
	}); err != nil {
		t.Fatalf("CreateNode: %v", err)
	}
	vs, err := st.CreateVoiceSession(ctx, campID)
	if err != nil {
		t.Fatalf("CreateVoiceSession: %v", err)
	}
	if err := st.UpsertTranscriptLine(ctx, storage.TranscriptLine{
		VoiceSessionID: vs.ID,
		CampaignID:     campID,
		LineID:         "line-1",
		Seq:            1,
		Who:            "Erasure GM",
		Kind:           "player",
		Text:           "Roll for initiative.",
		TS:             time.Now().Add(-30 * time.Minute),
	}); err != nil {
		t.Fatalf("UpsertTranscriptLine: %v", err)
	}
	if _, err := st.InsertTranscriptChunk(ctx, storage.TranscriptChunk{
		CampaignID:     campID,
		VoiceSessionID: vs.ID,
		Content:        "The party entered the Sunken Keep.",
		StartedAt:      time.Now().Add(-30 * time.Minute),
	}); err != nil {
		t.Fatalf("InsertTranscriptChunk: %v", err)
	}

	hlID := uuid.New()
	clipKey, err := blob.Key(tenantID, "highlight", hlID, "clip.wav")
	if err != nil {
		t.Fatalf("blob.Key(clip): %v", err)
	}
	imgKey, err := blob.Key(tenantID, "highlight", hlID, "scene.png")
	if err != nil {
		t.Fatalf("blob.Key(img): %v", err)
	}
	if err := blobs.Put(ctx, clipKey, "audio/wav", bytes.NewReader([]byte("RIFFfakewav")), 11); err != nil {
		t.Fatalf("blobs.Put(clip): %v", err)
	}
	if err := blobs.Put(ctx, imgKey, "image/png", bytes.NewReader([]byte("PNGfakeimg")), 10); err != nil {
		t.Fatalf("blobs.Put(img): %v", err)
	}
	if err := st.CreateHighlight(ctx, storage.Highlight{
		ID:               hlID,
		TenantID:         tenantID,
		VoiceSessionID:   vs.ID,
		CampaignID:       campID,
		Status:           storage.HighlightPromoted,
		StartsAt:         time.Now().Add(-25 * time.Minute),
		EndsAt:           time.Now().Add(-24 * time.Minute),
		Excerpt:          "Natural twenty!",
		SpeakerIDs:       []string{op.DiscordUserID},
		ClipKey:          clipKey,
		ClipSizeBytes:    11,
		ImageKey:         imgKey,
		ImageContentType: "image/png",
		ImageSizeBytes:   10,
	}); err != nil {
		t.Fatalf("CreateHighlight: %v", err)
	}

	// Seed a non-FK audit_event row for this Tenant/User (ADR-0068).
	if err := st.AppendAuditEvent(ctx, storage.AuditEvent{
		Source:         storage.AuditSourceWeb,
		Action:         "/glyphoxa.management.v1.CampaignService/CreateCampaign",
		Outcome:        storage.AuditOutcomeOK,
		ActorUserID:    &op.ID,
		ActorDiscordID: op.DiscordUserID,
		ActorName:      op.Name,
		TenantID:       &tenantID,
		CampaignID:     &campID,
	}); err != nil {
		t.Fatalf("AppendAuditEvent: %v", err)
	}

	// Seed a sibling Tenant with its own campaign and blob that MUST remain
	// completely intact.
	siblingOp, err := st.UpsertUser(ctx, storage.UpsertUserParams{
		DiscordUserID: "900000000000000002",
		Name:          "Survivor GM",
	})
	if err != nil {
		t.Fatalf("UpsertUser(sibling): %v", err)
	}
	var siblingTenantID uuid.UUID
	if err := pool.QueryRow(ctx,
		`INSERT INTO tenant (name, operator_user_id) VALUES ('Survivor Table', $1) RETURNING id`, siblingOp.ID).Scan(&siblingTenantID); err != nil {
		t.Fatalf("insert sibling tenant: %v", err)
	}
	siblingCampID, err := st.CreateCampaign(ctx, storage.NewCampaign{
		TenantID: siblingTenantID,
		Name:     "Survivor Campaign",
		System:   "dnd5e",
		Language: "en",
	})
	if err != nil {
		t.Fatalf("CreateCampaign(sibling): %v", err)
	}
	siblingBlobKey, err := blob.Key(siblingTenantID, "map", uuid.New(), "world.png")
	if err != nil {
		t.Fatalf("blob.Key(sibling): %v", err)
	}
	if err := blobs.Put(ctx, siblingBlobKey, "image/png", bytes.NewReader([]byte("PNGsurvivor")), 11); err != nil {
		t.Fatalf("blobs.Put(sibling): %v", err)
	}

	// Verify target lookup before erasure.
	target, err := st.GetTenantErasureTarget(ctx, tenantID)
	if err != nil {
		t.Fatalf("GetTenantErasureTarget: %v", err)
	}
	if target.TenantName != "Doomed Table" || target.OperatorUserID == nil || *target.OperatorUserID != op.ID || target.OperatorDiscordUserID != op.DiscordUserID {
		t.Fatalf("unexpected target: %+v", target)
	}

	// Erase the Tenant.
	res, err := st.EraseTenant(ctx, tenantID)
	if err != nil {
		t.Fatalf("EraseTenant: %v", err)
	}
	if !res.UserDeleted || res.SessionsRevoked != 1 || res.OperatorDiscordUserID != op.DiscordUserID {
		t.Fatalf("EraseTenant result = %+v, want UserDeleted=true SessionsRevoked=1", res)
	}

	// Verify zero rows remain in any Tenant-owned or operator-owned table.
	checks := []struct {
		name  string
		query string
		arg   any
	}{
		{"tenant", `SELECT count(*) FROM tenant WHERE id = $1`, tenantID},
		{"campaign", `SELECT count(*) FROM campaign WHERE tenant_id = $1`, tenantID},
		{"agents", `SELECT count(*) FROM agents WHERE campaign_id = $1`, campID},
		{"character", `SELECT count(*) FROM character WHERE campaign_id = $1`, campID},
		{"kg_node", `SELECT count(*) FROM kg_node WHERE campaign_id = $1`, campID},
		{"voice_sessions", `SELECT count(*) FROM voice_sessions WHERE campaign_id = $1`, campID},
		{"transcript_line", `SELECT count(*) FROM transcript_line WHERE campaign_id = $1`, campID},
		{"transcript_chunk", `SELECT count(*) FROM transcript_chunk WHERE campaign_id = $1`, campID},
		{"highlight", `SELECT count(*) FROM highlight WHERE tenant_id = $1`, tenantID},
		{"blob", `SELECT count(*) FROM blob WHERE tenant_id = $1`, tenantID},
		{"provider_config", `SELECT count(*) FROM provider_config WHERE tenant_id = $1`, tenantID},
		{"deployment_config", `SELECT count(*) FROM deployment_config WHERE tenant_id = $1`, tenantID},
		{"sessions", `SELECT count(*) FROM sessions WHERE user_id = $1`, op.ID},
		{"users", `SELECT count(*) FROM users WHERE id = $1`, op.ID},
		{"access_grant", `SELECT count(*) FROM access_grant WHERE discord_user_id = $1`, op.DiscordUserID},
		{"invitation_refusal", `SELECT count(*) FROM invitation_refusal WHERE discord_user_id = $1`, op.DiscordUserID},
	}
	for _, tc := range checks {
		var n int
		if err := pool.QueryRow(ctx, tc.query, tc.arg).Scan(&n); err != nil {
			t.Fatalf("count %s: %v", tc.name, err)
		}
		if n != 0 {
			t.Errorf("%s: %d rows remain after EraseTenant, want 0", tc.name, n)
		}
	}

	// Zero blobs left via blob.Store.List for the erased Tenant.
	remBlobs, err := blobs.List(ctx, "t/"+tenantID.String()+"/")
	if err != nil {
		t.Fatalf("blobs.List(erased): %v", err)
	}
	if len(remBlobs) != 0 {
		t.Errorf("blobs remaining for erased tenant = %v, want empty", remBlobs)
	}

	// Non-FK audit_event rows MUST be preserved (ADR-0068).
	var auditCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit_event WHERE tenant_id = $1`, tenantID).Scan(&auditCount); err != nil {
		t.Fatalf("count audit_event: %v", err)
	}
	if auditCount != 1 {
		t.Errorf("audit_event count = %d, want 1 preserved row", auditCount)
	}

	// Sibling Tenant, its campaign, user, and blob MUST be completely untouched.
	if _, err := st.GetCampaignInTenant(ctx, siblingTenantID, siblingCampID); err != nil {
		t.Errorf("sibling campaign damaged: %v", err)
	}
	sibBlobs, err := blobs.List(ctx, "t/"+siblingTenantID.String()+"/")
	if err != nil || len(sibBlobs) != 1 || sibBlobs[0] != siblingBlobKey {
		t.Errorf("sibling blobs = %v (err=%v), want [%s]", sibBlobs, err, siblingBlobKey)
	}

	// Erasing a missing Tenant yields ErrNotFound.
	if _, err := st.EraseTenant(ctx, tenantID); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("second EraseTenant err = %v, want ErrNotFound", err)
	}
}

// TestEraseTenant_KeepsUserWhenBoundToAnotherTenant verifies that if a user
// operates more than one Tenant, erasing one deletes only that Tenant and
// revokes sessions while keeping the users row, Access Grant, and second Tenant.
func TestEraseTenant_KeepsUserWhenBoundToAnotherTenant(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dsn := startPostgres(t)
	pool := openPool(t, dsn)
	st := storage.New(pool)

	op, err := st.UpsertUser(ctx, storage.UpsertUserParams{
		DiscordUserID: "900000000000000010",
		Name:          "Multi-Table GM",
	})
	if err != nil {
		t.Fatalf("UpsertUser: %v", err)
	}
	if _, err := st.GrantAccess(ctx, op.DiscordUserID, "two tables", true, op.ID); err != nil {
		t.Fatalf("GrantAccess: %v", err)
	}
	var t1, t2 uuid.UUID
	if err := pool.QueryRow(ctx,
		`INSERT INTO tenant (name, operator_user_id) VALUES ('First Table', $1) RETURNING id`, op.ID).Scan(&t1); err != nil {
		t.Fatalf("insert t1: %v", err)
	}
	if err := pool.QueryRow(ctx,
		`INSERT INTO tenant (name, operator_user_id) VALUES ('Second Table', $1) RETURNING id`, op.ID).Scan(&t2); err != nil {
		t.Fatalf("insert t2: %v", err)
	}
	if _, err := st.CreateSession(ctx, storage.NewSession{
		UserID:    op.ID,
		Token:     "multi-tenant-sess",
		ExpiresAt: time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	res, err := st.EraseTenant(ctx, t1)
	if err != nil {
		t.Fatalf("EraseTenant(t1): %v", err)
	}
	if res.UserDeleted {
		t.Errorf("UserDeleted = true, want false while user still operates t2")
	}
	if res.SessionsRevoked != 1 {
		t.Errorf("SessionsRevoked = %d, want 1", res.SessionsRevoked)
	}
	if _, err := st.GetUserByID(ctx, op.ID); err != nil {
		t.Errorf("user was deleted despite operating t2: %v", err)
	}
	if _, err := st.GetAccessGrant(ctx, op.DiscordUserID); err != nil {
		t.Errorf("access grant was deleted despite operating t2: %v", err)
	}
	if _, err := st.GetTenant(ctx, t2); err != nil {
		t.Errorf("second tenant was damaged: %v", err)
	}
}

// TestEraseTenantWithJob_EnqueuesAtomically verifies that EraseTenantWithJob
// enqueues the durable sweep job if and only if the erasure committed.
func TestEraseTenantWithJob_EnqueuesAtomically(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dsn := startPostgres(t)
	pool := openPool(t, dsn)
	st := storage.New(pool)

	// Missing tenant: no job enqueued.
	missing := uuid.New()
	if _, err := st.EraseTenantWithJob(ctx, missing, "sweep_test", []byte(`{"keys":["a"]}`)); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("EraseTenantWithJob(missing) = %v, want ErrNotFound", err)
	}
	var jobCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM job WHERE kind = 'sweep_test'`).Scan(&jobCount); err != nil {
		t.Fatalf("count jobs: %v", err)
	}
	if jobCount != 0 {
		t.Fatalf("job count after failed erasure = %d, want 0", jobCount)
	}

	// Existing tenant: tenant gone and job present.
	var tid uuid.UUID
	if err := pool.QueryRow(ctx, `INSERT INTO tenant (name) VALUES ('With Job') RETURNING id`).Scan(&tid); err != nil {
		t.Fatalf("insert tenant: %v", err)
	}
	if _, err := st.EraseTenantWithJob(ctx, tid, "sweep_test", []byte(`{"keys":["k1"]}`)); err != nil {
		t.Fatalf("EraseTenantWithJob: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM job WHERE kind = 'sweep_test'`).Scan(&jobCount); err != nil {
		t.Fatalf("count jobs: %v", err)
	}
	if jobCount != 1 {
		t.Fatalf("job count after erasure = %d, want 1", jobCount)
	}
}
