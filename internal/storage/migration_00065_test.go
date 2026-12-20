//go:build integration

package storage_test

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// TestMigration00065_BackfillsCharacterNodes pins the ADR-0066 backfill: every
// existing Character gets a wiki entry by the adopt / create / leave-unlinked
// rule, and never a blind duplicate of an entry that already carries the name.
// Applies the schema up to just before 00065, seeds rows, then applies 00065
// (the 00058 pattern). A Down deletes NO Node — it cannot tell an entry the
// backfill minted from one the GM already had — and a second Up must not stack
// Nodes on top of what the first left behind.
func TestMigration00065_BackfillsCharacterNodes(t *testing.T) {
	dsn := startEmptyPostgres(t)
	db := openSQL(t, dsn)
	pool := openPool(t, dsn)
	ctx := context.Background()

	provider, err := storage.NewMigrationProvider(db)
	if err != nil {
		t.Fatalf("NewMigrationProvider: %v", err)
	}
	if _, err := provider.UpTo(ctx, 64); err != nil {
		t.Fatalf("migrate up to 00064: %v", err)
	}

	var tenantID, campaignID uuid.UUID
	if err := pool.QueryRow(ctx, `INSERT INTO tenant (name) VALUES ('Seeded Co') RETURNING id`).Scan(&tenantID); err != nil {
		t.Fatalf("insert tenant: %v", err)
	}
	if err := pool.QueryRow(ctx,
		`INSERT INTO campaign (tenant_id, name, system, language) VALUES ($1, 'Seeded', 'dnd5e', 'en') RETURNING id`,
		tenantID).Scan(&campaignID); err != nil {
		t.Fatalf("insert campaign: %v", err)
	}
	char := func(name, snowflake string) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		if err := pool.QueryRow(ctx,
			`INSERT INTO character (campaign_id, name, discord_user_id) VALUES ($1, $2, $3) RETURNING id`,
			campaignID, name, snowflake).Scan(&id); err != nil {
			t.Fatalf("insert character %q: %v", name, err)
		}
		return id
	}
	node := func(typ, name, body string) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		if err := pool.QueryRow(ctx,
			`INSERT INTO kg_node (campaign_id, node_type, name, body) VALUES ($1, $2::kg_node_type, $3, $4) RETURNING id`,
			campaignID, typ, name, body).Scan(&id); err != nil {
			t.Fatalf("insert node %q: %v", name, err)
		}
		return id
	}

	// (a) no same-named Node; (b) one empty same-named 'character' Node (in a
	// different case and with stray whitespace — the match is normalized);
	// (c) a same-named Node that carries text; (d) two same-named Characters.
	fresh := char("Aravel", "100000000000000001")
	adopted := char("Borin", "100000000000000002")
	borinNode := node("character", " borin ", "")
	blocked := char("Cirra", "100000000000000003")
	cirraNode := node("character", "Cirra", "The GM's own notes on Cirra.")
	twinOne := char("Dain", "100000000000000004")
	twinTwo := char("Dain", "100000000000000005")
	// (e) two same-named Characters AND a pre-existing empty entry of that name:
	// the earlier-created Character adopts it, as it would have got a minted one.
	eldOne := char("Eld", "100000000000000006")
	eldTwo := char("Eld", "100000000000000007")
	if _, err := pool.Exec(ctx, `UPDATE character SET created_at = created_at + interval '1 minute' WHERE id = $1`, eldTwo); err != nil {
		t.Fatalf("order the Eld twins: %v", err)
	}
	eldNode := node("character", "Eld", "")
	// The GM has organised the entry Borin will adopt. A rollback must not cost
	// them that.
	if _, err := pool.Exec(ctx,
		`INSERT INTO kg_node_tag (node_id, campaign_id, tag) VALUES ($1, $2, 'party')`, borinNode, campaignID); err != nil {
		t.Fatalf("tag Borin's entry: %v", err)
	}

	up := func() {
		t.Helper()
		if _, err := provider.UpTo(ctx, 65); err != nil {
			t.Fatalf("migrate up to 00065: %v", err)
		}
	}
	linkedNode := func(characterID uuid.UUID) uuid.NullUUID {
		t.Helper()
		var id uuid.NullUUID
		if err := pool.QueryRow(ctx,
			`SELECT (SELECT n.id FROM kg_node n WHERE n.character_id = $1)`, characterID).Scan(&id); err != nil {
			t.Fatalf("read linked node of %s: %v", characterID, err)
		}
		return id
	}
	namedNodes := func(name string) int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx,
			`SELECT count(*) FROM kg_node WHERE campaign_id = $1 AND lower(btrim(name)) = lower($2)`,
			campaignID, name).Scan(&n); err != nil {
			t.Fatalf("count nodes named %q: %v", name, err)
		}
		return n
	}
	assertBackfilled := func(pass string) {
		t.Helper()
		// (a) a fresh, linked, empty, public 'character' Node.
		a := linkedNode(fresh)
		if !a.Valid {
			t.Fatalf("%s: (a) Aravel has no linked Node, want a fresh one", pass)
		}
		var typ, name, body string
		var private bool
		if err := pool.QueryRow(ctx, `SELECT node_type::text, name, body, gm_private FROM kg_node WHERE id = $1`, a.UUID).
			Scan(&typ, &name, &body, &private); err != nil {
			t.Fatalf("%s: read Aravel's Node: %v", pass, err)
		}
		if typ != "character" || name != "Aravel" || body != "" || private {
			t.Errorf("%s: (a) fresh Node = (%s, %q, %q, private=%v), want (character, Aravel, \"\", public)", pass, typ, name, body, private)
		}
		// (c) left unlinked, and still exactly ONE Node of that name, untouched.
		if got := linkedNode(blocked); got.Valid {
			t.Errorf("%s: (c) Cirra was linked to %v, want unlinked (a same-named entry with text exists)", pass, got.UUID)
		}
		if n := namedNodes("Cirra"); n != 1 {
			t.Errorf("%s: (c) %d Nodes named Cirra, want exactly 1 (no blind duplicate)", pass, n)
		}
		var cirraLinked bool
		if err := pool.QueryRow(ctx, `SELECT character_id IS NOT NULL FROM kg_node WHERE id = $1`, cirraNode).Scan(&cirraLinked); err != nil {
			t.Fatalf("%s: read Cirra's Node: %v", pass, err)
		}
		if cirraLinked {
			t.Errorf("%s: (c) the entry with text was adopted", pass)
		}
		// (d) one linked, one unlinked, ONE Node.
		one, two := linkedNode(twinOne), linkedNode(twinTwo)
		if one.Valid == two.Valid {
			t.Errorf("%s: (d) twins linked = (%v, %v), want exactly one linked", pass, one.Valid, two.Valid)
		}
		if n := namedNodes("Dain"); n != 1 {
			t.Errorf("%s: (d) %d Nodes named Dain, want exactly 1", pass, n)
		}
		// (b) the pre-existing empty entry ITSELF is Borin's — adopted, never
		// replaced by a fresh one — and still carries the GM's tag.
		if got := linkedNode(adopted); !got.Valid || got.UUID != borinNode {
			t.Errorf("%s: (b) Borin linked to %+v, want the pre-existing empty entry %v", pass, got, borinNode)
		}
		var tags int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM kg_node_tag WHERE node_id = $1`, borinNode).Scan(&tags); err != nil || tags != 1 {
			t.Errorf("%s: (b) Borin's entry has %d tags (err %v), want the GM's one", pass, tags, err)
		}
		// (e) the earlier twin holds the pre-existing entry, the later is unlinked.
		if got := linkedNode(eldOne); !got.Valid || got.UUID != eldNode {
			t.Errorf("%s: (e) the earlier Eld linked to %+v, want the pre-existing entry %v", pass, got, eldNode)
		}
		if got := linkedNode(eldTwo); got.Valid {
			t.Errorf("%s: (e) the later Eld was linked to %v, want unlinked", pass, got.UUID)
		}
		if n := namedNodes("Borin"); n != 1 {
			t.Errorf("%s: (b) %d Nodes named Borin, want exactly 1", pass, n)
		}
	}

	// publicMatch reports whether the PUBLIC search vector of a Node matches a
	// word of its body.
	publicMatch := func(nodeID uuid.UUID, word string) bool {
		t.Helper()
		var ok bool
		if err := pool.QueryRow(ctx,
			`SELECT fts_public @@ to_tsquery('simple', $2) FROM kg_node WHERE id = $1`, nodeID, word).Scan(&ok); err != nil {
			t.Fatalf("read fts_public of %s: %v", nodeID, err)
		}
		return ok
	}

	up()
	assertBackfilled("first up")
	firstTwin := linkedNode(twinOne).Valid

	// The public search vector carries an ordinary entry's body, and never a
	// linked entry's — that body is a Player Profile.
	if !publicMatch(cirraNode, "notes") {
		t.Error("fts_public lost an UNLINKED entry's body")
	}
	if _, err := pool.Exec(ctx, `UPDATE kg_node SET body = 'Afraid of deep water.' WHERE id = $1`, borinNode); err != nil {
		t.Fatalf("write a Profile: %v", err)
	}
	if publicMatch(borinNode, "afraid") {
		t.Error("fts_public matches on a LINKED entry's body (the Player Profile)")
	}
	if !publicMatch(borinNode, "borin") {
		t.Error("fts_public lost a linked entry's name")
	}

	var total int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM kg_node WHERE campaign_id = $1`, campaignID).Scan(&total); err != nil {
		t.Fatalf("count nodes: %v", err)
	}

	if _, err := provider.DownTo(ctx, 64); err != nil {
		t.Fatalf("migrate down to 00064: %v", err)
	}
	// The Profile outlives Down but only as a GM-private entry: the older
	// schema would otherwise show it to Agents and guests.
	var borinPrivate bool
	if err := pool.QueryRow(ctx, `SELECT gm_private FROM kg_node WHERE id = $1`, borinNode).Scan(&borinPrivate); err != nil {
		t.Fatalf("read Borin's Node: %v", err)
	}
	if !borinPrivate {
		t.Error("after Down, an entry holding a Player Profile is public")
	}
	if _, err := pool.Exec(ctx, `UPDATE kg_node SET body = '', gm_private = false WHERE id = $1`, borinNode); err != nil {
		t.Fatalf("clear the Profile: %v", err)
	}
	// Down deleted nothing, and fts_public is the pre-00065 vector again.
	var afterDown int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM kg_node WHERE campaign_id = $1`, campaignID).Scan(&afterDown); err != nil {
		t.Fatalf("count nodes: %v", err)
	}
	if afterDown != total {
		t.Errorf("Down left %d Nodes, want all %d: it cannot know which ones the backfill minted", afterDown, total)
	}
	if !publicMatch(cirraNode, "notes") {
		t.Error("after Down, fts_public does not match an entry's body")
	}
	up()
	assertBackfilled("up after down")
	if got := linkedNode(twinOne).Valid; got != firstTwin {
		t.Errorf("(d) Down then Up moved the Dain link between the twins (first linked: %v → %v)", firstTwin, got)
	}
	var again int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM kg_node WHERE campaign_id = $1`, campaignID).Scan(&again); err != nil {
		t.Fatalf("count nodes: %v", err)
	}
	if again != total {
		t.Errorf("Down then Up left %d Nodes, want %d (no additional Nodes)", again, total)
	}
}
