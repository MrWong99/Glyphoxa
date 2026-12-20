//go:build integration

// Proves the `/glyphoxa use` surface excludes archived campaigns against a real
// Postgres (#269, decided on #265). The exclusion is transitive — UseCommand's
// autocomplete + free-text match both read store.ListCampaigns, which filters
// archived rows via ListCampaignsInTenant — so this pins it at the presence layer: a future change that
// swapped the source for an archive-inclusive read would re-expose archived
// campaigns and this test would catch it. Tag-isolated behind `integration`.

package presence

import (
	"context"
	"os"
	"testing"

	"github.com/disgoorg/disgo/discord"

	"github.com/MrWong99/Glyphoxa/internal/pgtest"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

func TestMain(m *testing.M) {
	code := m.Run()
	pgtest.Cleanup()
	os.Exit(code)
}

// startArchivePostgres returns a Store backed by a fresh, migrated, isolated
// Postgres database via internal/pgtest.
func startArchivePostgres(t *testing.T) *storage.Store {
	t.Helper()
	st, _ := pgtest.MigratedStore(t)
	return st
}

func TestUseCommandExcludesArchivedCampaign(t *testing.T) {
	st := startArchivePostgres(t)
	ctx := context.Background()

	tenantID, err := st.CreateTenant(ctx, "Acme TTRPG")
	if err != nil {
		t.Fatalf("CreateTenant: %v", err)
	}
	activeID, err := st.CreateCampaign(ctx, storage.NewCampaign{TenantID: tenantID, Name: "Active Quest", System: "dnd5e", Language: "en"})
	if err != nil {
		t.Fatalf("CreateCampaign(active): %v", err)
	}
	archivedID, err := st.CreateCampaign(ctx, storage.NewCampaign{TenantID: tenantID, Name: "Zombie Vault", System: "dnd5e", Language: "en"})
	if err != nil {
		t.Fatalf("CreateCampaign(archived): %v", err)
	}
	if _, err := st.ArchiveCampaign(ctx, tenantID, archivedID); err != nil {
		t.Fatalf("ArchiveCampaign: %v", err)
	}

	cmd := UseCommand(st)

	// --- Autocomplete must NOT offer the archived campaign (empty typed = all).
	// The autocomplete is tenant-scoped (#490): set the resolved Tenant the dispatch
	// would populate, so ListCampaignsInTenant reads this Tenant's campaigns.
	ac := &Autocomplete{
		guildID:  testGuild,
		userID:   operatorID,
		tenantID: tenantID,
		data: discord.AutocompleteInteractionData{
			CommandName: "glyphoxa use",
			Options: map[string]discord.AutocompleteOption{
				"campaign": {Name: "campaign", Type: discord.ApplicationCommandOptionTypeString, Focused: true},
			},
		},
	}
	choices, err := cmd.Autocomplete(ctx, ac)
	if err != nil {
		t.Fatalf("autocomplete: %v", err)
	}
	names := make(map[string]bool, len(choices))
	for _, ch := range choices {
		names[ch.ChoiceName()] = true
	}
	if !names["Active Quest"] {
		t.Errorf("autocomplete missing the active campaign: %v", names)
	}
	if names["Zombie Vault"] {
		t.Errorf("autocomplete leaked the ARCHIVED campaign %q: %v", "Zombie Vault", names)
	}

	// --- Free-text match can't resolve the archived campaign either (same
	// archive-excluding, tenant-scoped source): neither its name nor its id resolves.
	list, err := st.ListCampaignsInTenant(ctx, tenantID)
	if err != nil {
		t.Fatalf("ListCampaignsInTenant: %v", err)
	}
	if _, ok := matchCampaign(list, "Zombie Vault"); ok {
		t.Errorf("free-text name resolved an archived campaign, want not-found")
	}
	if _, ok := matchCampaign(list, archivedID.String()); ok {
		t.Errorf("free-text id resolved an archived campaign, want not-found")
	}
	// Sanity: the active one still resolves by name.
	if c, ok := matchCampaign(list, "Active Quest"); !ok || c.ID != activeID {
		t.Errorf("active campaign no longer resolves: ok=%v", ok)
	}
}
