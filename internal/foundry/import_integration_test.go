//go:build integration

// This test stands up a real Postgres (testcontainers) and is tag-isolated
// behind `integration` so a plain `go test ./...` stays Docker-free (ADR-0021 /
// ADR-0033). Run with `go test -tags=integration ./internal/foundry/`.
package foundry_test

import (
	"bytes"
	"context"
	"database/sql"
	"io"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/MrWong99/Glyphoxa/internal/blob"
	"github.com/MrWong99/Glyphoxa/internal/bundle"
	"github.com/MrWong99/Glyphoxa/internal/foundry"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

const pgImage = "pgvector/pgvector:pg17"

// migratedPool returns a migrated pgx pool against a fresh Postgres, or skips
// LOUDLY when Docker is unavailable so a green run can't be mistaken for real
// DB coverage. GLYPHOXA_TEST_DSN points at an external pgvector Postgres
// instead. It mirrors internal/bundle's harness, which is test-only code of
// another package and cannot be imported.
func migratedPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()
	dsn := os.Getenv("GLYPHOXA_TEST_DSN")
	if dsn == "" {
		container, err := tcpostgres.Run(ctx, pgImage,
			tcpostgres.WithDatabase("glyphoxa_test"),
			tcpostgres.WithUsername("glyphoxa"),
			tcpostgres.WithPassword("glyphoxa"),
			testcontainers.WithWaitStrategy(
				wait.ForLog("database system is ready to accept connections").
					WithOccurrence(2).
					WithStartupTimeout(60*time.Second)),
		)
		if err != nil {
			t.Skipf("SKIPPED DB TEST — NO POSTGRES: could not start %s (is Docker running?). "+
				"Set GLYPHOXA_TEST_DSN to an external pgvector Postgres. error: %v", pgImage, err)
		}
		t.Cleanup(func() { _ = testcontainers.TerminateContainer(container) })
		dsn, err = container.ConnectionString(ctx, "sslmode=disable")
		if err != nil {
			t.Fatalf("connection string: %v", err)
		}
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	if err := storage.MigrateUp(ctx, db); err != nil {
		t.Fatalf("MigrateUp: %v", err)
	}
	_ = db.Close()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pgxpool.New: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// TestConvertedWorldImports is the end of the pipeline: the rich fixture world
// and a batch of hostile random worlds, converted, sent over the wire format
// and imported into real Postgres through the production adapter. checkBundle
// claims a bundle that passes it imports; this is where that claim is tested
// against the constraints themselves.
func TestConvertedWorldImports(t *testing.T) {
	ctx := context.Background()
	pool := migratedPool(t)
	st := storage.New(pool)
	blobs := blob.NewPostgres(pool)
	tenant, err := st.CreateTenant(ctx, "Foundry Import Target")
	if err != nil {
		t.Fatalf("CreateTenant: %v", err)
	}
	pg := bundle.PGStore{Store: st, Blobs: blobs}

	// overTheWire is what the handler does between converter and importer,
	// plus the file a GM could have saved with `glyphoxa convert`.
	overTheWire := func(t *testing.T, b *bundle.Bundle) *bundle.Bundle {
		t.Helper()
		var buf bytes.Buffer
		if err := bundle.Encode(&buf, b); err != nil {
			t.Fatalf("Encode: %v", err)
		}
		back, err := bundle.Decode(&buf)
		if err != nil {
			t.Fatalf("Decode: %v", err)
		}
		return back
	}

	t.Run("rich world", func(t *testing.T) {
		b, _ := mustConvert(t, richWorld(t), foundry.Options{})
		res, err := bundle.Import(ctx, pg, tenant, overTheWire(t, b))
		if err != nil {
			t.Fatalf("Import: %v", err)
		}
		camp := b.Campaign
		pins, aspects, tags := 0, 0, 0
		for _, m := range camp.Maps {
			pins += len(m.Pins)
		}
		for _, n := range camp.Nodes {
			aspects += len(n.Aspects)
			tags += len(n.Tags)
		}
		if res.Name != "Lost Mine" || res.Agents != 0 || res.Characters != 0 ||
			res.Nodes != len(camp.Nodes) || res.Edges != len(camp.Edges) ||
			res.Maps != len(camp.Maps) || res.Pins != pins || res.Aspects != aspects || res.Tags != tags {
			t.Errorf("import result = %+v; bundle has %d nodes, %d edges, %d maps, %d pins, %d aspects, %d tags",
				res, len(camp.Nodes), len(camp.Edges), len(camp.Maps), pins, aspects, tags)
		}
		// Four edges, not five: the link inside Phandalin's secret block
		// connects nothing.
		if res.Nodes != 8 || res.Edges != 4 || res.Maps != 3 || res.Pins != 4 {
			t.Errorf("counts = %d nodes, %d edges, %d maps, %d pins; want 8, 4, 3, 4", res.Nodes, res.Edges, res.Maps, res.Pins)
		}

		// What landed is what was converted.
		nodes, err := st.ListNodes(ctx, res.CampaignID)
		if err != nil {
			t.Fatalf("ListNodes: %v", err)
		}
		byName := map[string]storage.KGNode{}
		for _, n := range nodes {
			byName[n.Name] = n
		}
		for _, want := range camp.Nodes {
			got, ok := byName[want.Name]
			if !ok {
				t.Errorf("entry %q did not land", want.Name)
				continue
			}
			if string(got.Type) != want.Type || got.Body != want.Body || got.GMPrivate != want.GMPrivate {
				t.Errorf("entry %q landed as %s private=%v body %q", want.Name, got.Type, got.GMPrivate, got.Body)
			}
			stored, err := st.ListNodeAspects(ctx, res.CampaignID, got.ID)
			if err != nil {
				t.Fatalf("ListNodeAspects: %v", err)
			}
			var gotAspects []bundle.Aspect
			for _, a := range stored {
				gotAspects = append(gotAspects, bundle.Aspect{Key: a.Key, Value: a.Value, GMPrivate: a.GMPrivate})
			}
			if !slices.Equal(gotAspects, want.Aspects) {
				t.Errorf("entry %q aspects = %+v, want %+v", want.Name, gotAspects, want.Aspects)
			}
		}
		edges, err := st.ListEdges(ctx, res.CampaignID)
		if err != nil {
			t.Fatalf("ListEdges: %v", err)
		}
		if len(edges) != len(camp.Edges) {
			t.Errorf("%d edges landed, want %d", len(edges), len(camp.Edges))
		}

		maps, err := st.ListMaps(ctx, res.CampaignID)
		if err != nil {
			t.Fatalf("ListMaps: %v", err)
		}
		images := 0
		for _, m := range maps {
			if m.BlobKey == "" {
				continue
			}
			images++
			rc, meta, err := blobs.Get(ctx, m.BlobKey)
			if err != nil {
				t.Fatalf("map %q image: %v", m.Name, err)
			}
			data, _ := io.ReadAll(rc)
			_ = rc.Close()
			want, wantType := pngBytes, "image/png"
			if m.Name == "Tower" {
				want, wantType = jpegBytes, "image/jpeg"
			}
			if !bytes.Equal(data, want) || meta.ContentType != wantType {
				t.Errorf("map %q image: %d bytes of %q", m.Name, len(data), meta.ContentType)
			}
		}
		if len(maps) != 3 || images != 2 {
			t.Errorf("%d maps with %d images landed, want 3 with 2", len(maps), images)
		}
	})

	// The same world twice is two campaigns: nothing in a converted bundle is
	// keyed on Foundry's ids once it is in the database.
	t.Run("imports twice", func(t *testing.T) {
		b, _ := mustConvert(t, richWorld(t), foundry.Options{Visibility: foundry.VisibilityOpen})
		for range 2 {
			if _, err := bundle.Import(ctx, pg, tenant, overTheWire(t, b)); err != nil {
				t.Fatalf("Import: %v", err)
			}
		}
	})

	// The property test's worlds against the real constraints: colliding ids,
	// control characters, oversized text, pins everywhere.
	t.Run("random worlds", func(t *testing.T) {
		imported := 0
		for seed := range uint64(40) {
			b, notices, err := foundry.Convert(newGen(seed).world(), foundry.Options{FallbackName: "fallback"})
			if err != nil {
				continue // an empty world
			}
			checkBundle(t, b, notices)
			if _, err := bundle.Import(ctx, pg, tenant, overTheWire(t, b)); err != nil {
				t.Fatalf("seed %d: converted bundle was refused: %v", seed, err)
			}
			imported++
		}
		if imported < 20 {
			t.Fatalf("only %d of 40 random worlds were importable at all", imported)
		}
	})
}
