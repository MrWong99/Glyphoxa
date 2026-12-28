//go:build integration

package storage_test

import (
	"context"
	"errors"
	"testing"

	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// TestGetTenantIDByGuildID is the interaction→Tenant routing read (#490): a Guild
// snowflake resolves to the Tenant that configured it, ErrNotFound for an unknown
// Guild. Since the first-registrar-wins unique index (#483), a guild_id can be
// bound by at most ONE Tenant, so the read is unambiguous by construction.
func TestGetTenantIDByGuildID(t *testing.T) {
	st := migrated(t)
	ctx := context.Background()

	// Unknown guild → ErrNotFound (a fresh DB has no deployment_config rows).
	if _, err := st.GetTenantIDByGuildID(ctx, "999000000000000000"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("GetTenantIDByGuildID(unknown) err = %v, want ErrNotFound", err)
	}

	a, err := st.CreateTenant(ctx, "A")
	if err != nil {
		t.Fatalf("CreateTenant A: %v", err)
	}

	// Tenant A configures guild G1 — a clean hit.
	if _, err := st.SaveDiscordChannels(ctx, a, "111000000000000000", "chanA"); err != nil {
		t.Fatalf("SaveDiscordChannels A: %v", err)
	}
	got, err := st.GetTenantIDByGuildID(ctx, "111000000000000000")
	if err != nil {
		t.Fatalf("GetTenantIDByGuildID(G1): %v", err)
	}
	if got != a {
		t.Errorf("GetTenantIDByGuildID(G1) = %s, want tenant A %s", got, a)
	}
}

// TestSaveDiscordChannelsGuildCollision pins the #483 first-registrar-wins guild
// binding (full guild-permission proof is #504): under the old newest-wins read,
// Tenant B saving victim A's guild_id silently rebound the guild — B then read A's
// voice-channel members and hijacked A's command routing (a cross-tenant PII
// leak). Now a save of a guild_id already owned by a DIFFERENT Tenant is rejected
// with ErrGuildTaken (backed by the partial UNIQUE index), while the same Tenant
// re-saving its own guild — and moving to a new, unclaimed guild — stays fine.
func TestSaveDiscordChannelsGuildCollision(t *testing.T) {
	st := migrated(t)
	ctx := context.Background()

	a, err := st.CreateTenant(ctx, "A")
	if err != nil {
		t.Fatalf("CreateTenant A: %v", err)
	}
	b, err := st.CreateTenant(ctx, "B")
	if err != nil {
		t.Fatalf("CreateTenant B: %v", err)
	}

	const guild = "222000000000000000"
	if _, err := st.SaveDiscordChannels(ctx, a, guild, "chanA"); err != nil {
		t.Fatalf("SaveDiscordChannels A (first registrar): %v", err)
	}

	// The victim's guild cannot be rebound by another Tenant.
	if _, err := st.SaveDiscordChannels(ctx, b, guild, "chanB"); !errors.Is(err, storage.ErrGuildTaken) {
		t.Fatalf("SaveDiscordChannels B on A's guild err = %v, want ErrGuildTaken", err)
	}
	got, err := st.GetTenantIDByGuildID(ctx, guild)
	if err != nil {
		t.Fatalf("GetTenantIDByGuildID after rejected steal: %v", err)
	}
	if got != a {
		t.Errorf("guild owner after rejected steal = %s, want first registrar A %s", got, a)
	}

	// The owning Tenant re-saving its own guild (e.g. changing the channel) is fine.
	if _, err := st.SaveDiscordChannels(ctx, a, guild, "chanA2"); err != nil {
		t.Fatalf("SaveDiscordChannels A re-save own guild: %v", err)
	}

	// B binding a DIFFERENT, unclaimed guild is fine; and once A moves off its
	// guild, the freed guild_id becomes claimable again.
	if _, err := st.SaveDiscordChannels(ctx, b, "333000000000000000", "chanB"); err != nil {
		t.Fatalf("SaveDiscordChannels B fresh guild: %v", err)
	}
	if _, err := st.SaveDiscordChannels(ctx, a, "444000000000000000", "chanA3"); err != nil {
		t.Fatalf("SaveDiscordChannels A move guilds: %v", err)
	}
	if _, err := st.SaveDiscordChannels(ctx, b, guild, "chanB2"); err != nil {
		t.Fatalf("SaveDiscordChannels B claim freed guild: %v", err)
	}
}

// TestReleaseDiscordGuild pins the #504 release path: the owning Tenant frees
// its bound guild via an atomic compare-and-clear (WHERE tenant_id AND guild_id
// match), so a stale/mismatched echo mutates nothing (ErrNotFound), and the
// cleared row keeps the Bot token.
func TestReleaseDiscordGuild(t *testing.T) {
	st := migrated(t)
	ctx := context.Background()

	a, err := st.CreateTenant(ctx, "A")
	if err != nil {
		t.Fatalf("CreateTenant A: %v", err)
	}

	const guild = "555000000000000000"
	if _, err := st.SaveDiscordBotToken(ctx, a, []byte("sealed"), "3333"); err != nil {
		t.Fatalf("SaveDiscordBotToken A: %v", err)
	}
	if _, err := st.SaveDiscordChannels(ctx, a, guild, "chanA"); err != nil {
		t.Fatalf("SaveDiscordChannels A: %v", err)
	}

	// Mismatched guild echo → ErrNotFound, row untouched.
	if _, err := st.ReleaseDiscordGuild(ctx, a, "999000000000000000"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("ReleaseDiscordGuild(mismatch) err = %v, want ErrNotFound", err)
	}
	dep, err := st.GetDeploymentConfig(ctx, a)
	if err != nil {
		t.Fatalf("GetDeploymentConfig after mismatch: %v", err)
	}
	if dep.GuildID != guild || dep.VoiceChannelID != "chanA" {
		t.Errorf("mismatched release mutated row: guild=%q voice=%q", dep.GuildID, dep.VoiceChannelID)
	}

	// Matching guild → cleared row returned; Bot token untouched.
	cleared, err := st.ReleaseDiscordGuild(ctx, a, guild)
	if err != nil {
		t.Fatalf("ReleaseDiscordGuild: %v", err)
	}
	if cleared.GuildID != "" || cleared.VoiceChannelID != "" {
		t.Errorf("released row = guild %q voice %q, want both empty", cleared.GuildID, cleared.VoiceChannelID)
	}
	if cleared.DiscordBotTokenLast4 != "3333" {
		t.Errorf("release wiped the bot token: last4 = %q", cleared.DiscordBotTokenLast4)
	}

	// Already-released (guild_id = '') → ErrNotFound (nothing bound to release).
	if _, err := st.ReleaseDiscordGuild(ctx, a, guild); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("ReleaseDiscordGuild(twice) err = %v, want ErrNotFound", err)
	}
	// No row at all → ErrNotFound.
	b, err := st.CreateTenant(ctx, "B")
	if err != nil {
		t.Fatalf("CreateTenant B: %v", err)
	}
	if _, err := st.ReleaseDiscordGuild(ctx, b, guild); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("ReleaseDiscordGuild(no row) err = %v, want ErrNotFound", err)
	}
}

// TestReleaseDiscordGuildTransfer pins the #504 legit-transfer regression: A
// binds, A releases, B claims the freed guild — while a bind-during-hold still
// fails ErrGuildTaken (the squat window never opens).
func TestReleaseDiscordGuildTransfer(t *testing.T) {
	st := migrated(t)
	ctx := context.Background()

	a, err := st.CreateTenant(ctx, "A")
	if err != nil {
		t.Fatalf("CreateTenant A: %v", err)
	}
	b, err := st.CreateTenant(ctx, "B")
	if err != nil {
		t.Fatalf("CreateTenant B: %v", err)
	}

	const guild = "666000000000000000"
	if _, err := st.SaveDiscordChannels(ctx, a, guild, "chanA"); err != nil {
		t.Fatalf("SaveDiscordChannels A: %v", err)
	}
	// While A holds it, B still cannot bind.
	if _, err := st.SaveDiscordChannels(ctx, b, guild, "chanB"); !errors.Is(err, storage.ErrGuildTaken) {
		t.Fatalf("SaveDiscordChannels B while A holds err = %v, want ErrGuildTaken", err)
	}
	// A releases, B claims.
	if _, err := st.ReleaseDiscordGuild(ctx, a, guild); err != nil {
		t.Fatalf("ReleaseDiscordGuild A: %v", err)
	}
	if _, err := st.SaveDiscordChannels(ctx, b, guild, "chanB"); err != nil {
		t.Fatalf("SaveDiscordChannels B after release: %v", err)
	}
	got, err := st.GetTenantIDByGuildID(ctx, guild)
	if err != nil {
		t.Fatalf("GetTenantIDByGuildID after transfer: %v", err)
	}
	if got != b {
		t.Errorf("guild owner after transfer = %s, want B %s", got, b)
	}
}

// TestListTenantOperatorBindings is the per-Tenant GM-identity source (#490): each
// binding pairs a Tenant with its operator's Discord snowflake, so GMIdentity can
// scope GM standing to the owning Tenant instead of deployment-wide. The synthetic
// dev operator is excluded and a suspended operator drops out, matching
// ListTenantOperatorDiscordIDs.
func TestListTenantOperatorBindings(t *testing.T) {
	st := migrated(t)
	ctx := context.Background()

	// Fresh DB: no bindings, no error.
	bindings, err := st.ListTenantOperatorBindings(ctx)
	if err != nil {
		t.Fatalf("ListTenantOperatorBindings(empty): %v", err)
	}
	if len(bindings) != 0 {
		t.Fatalf("empty DB listed %v, want none", bindings)
	}

	// Two operators, each bound to their own Tenant.
	a, err := st.UpsertUser(ctx, storage.UpsertUserParams{DiscordUserID: "111000000000000000"})
	if err != nil {
		t.Fatalf("upsert A: %v", err)
	}
	ta, err := st.ResolveOperatorTenant(ctx, a.ID)
	if err != nil {
		t.Fatalf("bind A: %v", err)
	}
	b, err := st.UpsertUser(ctx, storage.UpsertUserParams{DiscordUserID: "222000000000000000"})
	if err != nil {
		t.Fatalf("upsert B: %v", err)
	}
	tb, err := st.ResolveOperatorTenant(ctx, b.ID)
	if err != nil {
		t.Fatalf("bind B: %v", err)
	}

	bindings, err = st.ListTenantOperatorBindings(ctx)
	if err != nil {
		t.Fatalf("ListTenantOperatorBindings: %v", err)
	}
	got := map[string]string{} // discordUserID -> tenantID
	for _, bd := range bindings {
		got[bd.DiscordUserID] = bd.TenantID.String()
	}
	if got["111000000000000000"] != ta.ID.String() {
		t.Errorf("A bound to %s, want tenant %s", got["111000000000000000"], ta.ID)
	}
	if got["222000000000000000"] != tb.ID.String() {
		t.Errorf("B bound to %s, want tenant %s", got["222000000000000000"], tb.ID)
	}

	// A suspended operator drops out of the source (ADR-0055 revocation reaches GM).
	if err := st.SetUserSuspended(ctx, "111000000000000000", true); err != nil {
		t.Fatalf("SetUserSuspended(A): %v", err)
	}
	bindings, err = st.ListTenantOperatorBindings(ctx)
	if err != nil {
		t.Fatalf("ListTenantOperatorBindings(A suspended): %v", err)
	}
	for _, bd := range bindings {
		if bd.DiscordUserID == "111000000000000000" {
			t.Errorf("suspended A still bound: %v", bd)
		}
	}
}

// TestSaveDiscordGuildKeepsChannelOnSameGuildClearsOnRebind exercises
// SaveDiscordGuild's CASE expression and unique-owner index against Postgres:
// re-saving the same guild preserves VoiceChannelID and token last4, rebinding
// to another guild clears VoiceChannelID while preserving the token, a second
// tenant colliding on the bound guild gets ErrGuildTaken, and a fresh tenant's
// insert takes the empty default VoiceChannelID (#645).
func TestSaveDiscordGuildKeepsChannelOnSameGuildClearsOnRebind(t *testing.T) {
	st := migrated(t)
	ctx := context.Background()

	a, err := st.CreateTenant(ctx, "A")
	if err != nil {
		t.Fatalf("CreateTenant A: %v", err)
	}
	b, err := st.CreateTenant(ctx, "B")
	if err != nil {
		t.Fatalf("CreateTenant B: %v", err)
	}
	c, err := st.CreateTenant(ctx, "C")
	if err != nil {
		t.Fatalf("CreateTenant C: %v", err)
	}

	const (
		guild1 = "710000000000000001"
		guild2 = "710000000000000002"
		guild3 = "710000000000000003"
	)

	if _, err := st.SaveDiscordBotToken(ctx, a, []byte("sealed-a"), "4242"); err != nil {
		t.Fatalf("SaveDiscordBotToken A: %v", err)
	}
	if _, err := st.SaveDiscordChannels(ctx, a, guild1, "chan1"); err != nil {
		t.Fatalf("SaveDiscordChannels A: %v", err)
	}

	// Same-guild re-save preserves VoiceChannelID and token last4.
	same, err := st.SaveDiscordGuild(ctx, a, guild1)
	if err != nil {
		t.Fatalf("SaveDiscordGuild same guild: %v", err)
	}
	if same.GuildID != guild1 || same.VoiceChannelID != "chan1" || same.DiscordBotTokenLast4 != "4242" {
		t.Fatalf("same-guild re-save = (guild=%q voice=%q last4=%q), want (%q, %q, %q)",
			same.GuildID, same.VoiceChannelID, same.DiscordBotTokenLast4, guild1, "chan1", "4242")
	}

	// Re-bind to guild2 clears VoiceChannelID while keeping the Bot token.
	rebound, err := st.SaveDiscordGuild(ctx, a, guild2)
	if err != nil {
		t.Fatalf("SaveDiscordGuild rebind to G2: %v", err)
	}
	if rebound.GuildID != guild2 || rebound.VoiceChannelID != "" || rebound.DiscordBotTokenLast4 != "4242" {
		t.Fatalf("rebind to G2 = (guild=%q voice=%q last4=%q), want (%q, \"\", %q)",
			rebound.GuildID, rebound.VoiceChannelID, rebound.DiscordBotTokenLast4, guild2, "4242")
	}

	// Second tenant claiming G2 gets ErrGuildTaken and ownership stays with A.
	if _, err := st.SaveDiscordGuild(ctx, b, guild2); !errors.Is(err, storage.ErrGuildTaken) {
		t.Fatalf("SaveDiscordGuild B on A's G2 = %v, want ErrGuildTaken", err)
	}
	owner, err := st.GetTenantIDByGuildID(ctx, guild2)
	if err != nil {
		t.Fatalf("GetTenantIDByGuildID(G2): %v", err)
	}
	if owner != a {
		t.Errorf("owner of G2 = %s, want A (%s)", owner, a)
	}

	// Fresh tenant insert path takes the empty '' default VoiceChannelID.
	fresh, err := st.SaveDiscordGuild(ctx, c, guild3)
	if err != nil {
		t.Fatalf("SaveDiscordGuild fresh tenant C: %v", err)
	}
	if fresh.GuildID != guild3 || fresh.VoiceChannelID != "" {
		t.Fatalf("fresh SaveDiscordGuild = (guild=%q voice=%q), want (%q, \"\")",
			fresh.GuildID, fresh.VoiceChannelID, guild3)
	}
}

// TestSaveDefaultVoiceChannelRequiresLinkedGuild verifies SaveDefaultVoiceChannel's
// `guild_id <> ”` guard against Postgres: no row -> ErrNotFound, token-only
// row (empty guild_id) -> ErrNotFound, linked guild -> saved and read back,
// and after releasing the guild -> ErrNotFound again (#645).
func TestSaveDefaultVoiceChannelRequiresLinkedGuild(t *testing.T) {
	st := migrated(t)
	ctx := context.Background()

	a, err := st.CreateTenant(ctx, "A")
	if err != nil {
		t.Fatalf("CreateTenant A: %v", err)
	}

	// No deployment_config row yet -> ErrNotFound.
	if _, err := st.SaveDefaultVoiceChannel(ctx, a, "chan1"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("SaveDefaultVoiceChannel(no row) = %v, want ErrNotFound", err)
	}

	// Row exists with Bot token only (guild_id = '') -> ErrNotFound.
	if _, err := st.SaveDiscordBotToken(ctx, a, []byte("sealed-a"), "9999"); err != nil {
		t.Fatalf("SaveDiscordBotToken A: %v", err)
	}
	if _, err := st.SaveDefaultVoiceChannel(ctx, a, "chan1"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("SaveDefaultVoiceChannel(token only, no guild) = %v, want ErrNotFound", err)
	}

	// Once a guild is linked, saving the default voice channel succeeds and persists.
	const guild = "720000000000000001"
	if _, err := st.SaveDiscordGuild(ctx, a, guild); err != nil {
		t.Fatalf("SaveDiscordGuild A: %v", err)
	}
	saved, err := st.SaveDefaultVoiceChannel(ctx, a, "chan1")
	if err != nil {
		t.Fatalf("SaveDefaultVoiceChannel(linked): %v", err)
	}
	if saved.GuildID != guild || saved.VoiceChannelID != "chan1" || saved.DiscordBotTokenLast4 != "9999" {
		t.Fatalf("SaveDefaultVoiceChannel returned (guild=%q voice=%q last4=%q), want (%q, %q, %q)",
			saved.GuildID, saved.VoiceChannelID, saved.DiscordBotTokenLast4, guild, "chan1", "9999")
	}
	got, err := st.GetDeploymentConfig(ctx, a)
	if err != nil {
		t.Fatalf("GetDeploymentConfig after SaveDefaultVoiceChannel: %v", err)
	}
	if got.VoiceChannelID != "chan1" {
		t.Errorf("persisted VoiceChannelID = %q, want %q", got.VoiceChannelID, "chan1")
	}

	// Releasing the guild clears guild_id so SaveDefaultVoiceChannel fails again.
	if _, err := st.ReleaseDiscordGuild(ctx, a, guild); err != nil {
		t.Fatalf("ReleaseDiscordGuild A: %v", err)
	}
	if _, err := st.SaveDefaultVoiceChannel(ctx, a, "chan2"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("SaveDefaultVoiceChannel(after release) = %v, want ErrNotFound", err)
	}
}

// TestSaveDefaultVoiceChannelIfEmpty verifies the atomic compare-and-set used
// when auto-saving a Tenant's first started Voice Session channel: it only
// populates voice_channel_id when the expected guild is bound and no default is
// saved yet, never overwrites an existing default, and re-arms after re-linking
// to a different guild.
func TestSaveDefaultVoiceChannelIfEmpty(t *testing.T) {
	st := migrated(t)
	ctx := context.Background()

	a, err := st.CreateTenant(ctx, "A")
	if err != nil {
		t.Fatalf("CreateTenant A: %v", err)
	}

	const guild1 = "720000000000000010"
	const guild2 = "720000000000000011"

	// No row yet -> no-op.
	if updated, err := st.SaveDefaultVoiceChannelIfEmpty(ctx, a, guild1, "chan1"); err != nil || updated {
		t.Fatalf("SaveDefaultVoiceChannelIfEmpty(no row) = %v, %v; want false, nil", updated, err)
	}

	// Linked guild with empty voice_channel_id -> wrong guild echo is a no-op.
	if _, err := st.SaveDiscordGuild(ctx, a, guild1); err != nil {
		t.Fatalf("SaveDiscordGuild 1: %v", err)
	}
	if updated, err := st.SaveDefaultVoiceChannelIfEmpty(ctx, a, guild2, "chan1"); err != nil || updated {
		t.Fatalf("SaveDefaultVoiceChannelIfEmpty(wrong guild) = %v, %v; want false, nil", updated, err)
	}

	// Matching guild with empty voice_channel_id -> persists chan1.
	if updated, err := st.SaveDefaultVoiceChannelIfEmpty(ctx, a, guild1, "chan1"); err != nil || !updated {
		t.Fatalf("SaveDefaultVoiceChannelIfEmpty(first) = %v, %v; want true, nil", updated, err)
	}
	got, err := st.GetDeploymentConfig(ctx, a)
	if err != nil {
		t.Fatalf("GetDeploymentConfig: %v", err)
	}
	if got.VoiceChannelID != "chan1" {
		t.Fatalf("VoiceChannelID = %q, want chan1", got.VoiceChannelID)
	}

	// Second call while default is already set -> no-op, original default preserved.
	if updated, err := st.SaveDefaultVoiceChannelIfEmpty(ctx, a, guild1, "chan2"); err != nil || updated {
		t.Fatalf("SaveDefaultVoiceChannelIfEmpty(already set) = %v, %v; want false, nil", updated, err)
	}
	got, err = st.GetDeploymentConfig(ctx, a)
	if err != nil {
		t.Fatalf("GetDeploymentConfig after second call: %v", err)
	}
	if got.VoiceChannelID != "chan1" {
		t.Fatalf("VoiceChannelID overwritten to %q, want chan1", got.VoiceChannelID)
	}

	// Re-linking to a different guild clears voice_channel_id, so the new guild
	// can auto-save its first started channel.
	if _, err := st.SaveDiscordGuild(ctx, a, guild2); err != nil {
		t.Fatalf("SaveDiscordGuild 2: %v", err)
	}
	if updated, err := st.SaveDefaultVoiceChannelIfEmpty(ctx, a, guild2, "chan3"); err != nil || !updated {
		t.Fatalf("SaveDefaultVoiceChannelIfEmpty(new guild) = %v, %v; want true, nil", updated, err)
	}
	got, err = st.GetDeploymentConfig(ctx, a)
	if err != nil {
		t.Fatalf("GetDeploymentConfig after new guild: %v", err)
	}
	if got.VoiceChannelID != "chan3" {
		t.Fatalf("VoiceChannelID = %q, want chan3", got.VoiceChannelID)
	}
}
