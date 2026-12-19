package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/MrWong99/Glyphoxa/internal/blob"
	"github.com/MrWong99/Glyphoxa/internal/bundle"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// RunExport is the `glyphoxa export` subcommand: it serializes one Campaign into
// a #287 bundle for headless backup/provisioning, mirroring seed.go's env
// conventions. Usage:
//
//	glyphoxa export -campaign <uuid> [-include-history] [-o <file>]
//
// Connection string: $GLYPHOXA_DATABASE_URL (or $DATABASE_URL). Unlike seed,
// export needs NO $GLYPHOXA_SECRET — the exporter reads through the storage
// allowlist and never decrypts a credential (ADR-0053 §2). The exception is
// -include-images: the images are encrypted (ADR-0073), so it needs the
// deployment's $GLYPHOXA_SECRET or $GLYPHOXA_BLOB_KEY. Output defaults to
// stdout; -o writes the gzipped bundle to a file.
//
// -include-history decides two things: whether the Voice Sessions and their
// transcripts are exported, and whether the Planning Threads marked as holding
// the speech of a Planning Call that was open to everyone are (ADR-0074).
// Without it such a thread is left out whole; every other Planning Thread is
// exported either way.
func RunExport(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("export", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	campaignStr := fs.String("campaign", "", "campaign UUID to export (required)")
	includeHistory := fs.Bool("include-history", false, "include Voice Session transcripts, and the Planning Threads a Planning Call open to everyone wrote to, which are left out without it (default off; backup/migration)")
	includeImages := fs.Bool("include-images", false, "embed map images as base64 (default off; the blob cap is 32 MiB per image and base64 inflates by a third)")
	outPath := fs.String("o", "", "output file (default stdout)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	// Validate the campaign id BEFORE opening the DB so a bad invocation fails fast
	// with no connection attempt (and the arg-parse unit test needs no Postgres).
	if *campaignStr == "" {
		return fmt.Errorf("export: -campaign <uuid> is required")
	}
	campaignID, err := uuid.Parse(*campaignStr)
	if err != nil {
		return fmt.Errorf("export: -campaign must be a UUID: %w", err)
	}

	dsn := databaseURL()
	if dsn == "" {
		return fmt.Errorf("export: set $GLYPHOXA_DATABASE_URL (or $DATABASE_URL)")
	}

	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return fmt.Errorf("export: open db: %w", err)
	}
	defer pool.Close()

	// The CLI export has no blob store wired, so an images-included export from
	// here would silently produce mapless pictures. Build the seam over the same
	// pool the rows come from — blob.NewPostgres is pool-backed (ADR-0048).
	var blobs blob.Store
	if *includeImages {
		keys, err := blobKeyring()
		if err != nil {
			return fmt.Errorf("export: %w", err)
		}
		blobs = blob.NewPostgres(pool).WithKeyring(keys)
	}
	b, err := bundle.Export(ctx, bundle.PGStore{Store: storage.New(pool), Blobs: blobs}, campaignID, bundle.ExportOptions{
		IncludeHistory: *includeHistory,
		IncludeImages:  *includeImages,
	})
	if err != nil {
		return err
	}

	var out io.Writer = os.Stdout
	if *outPath != "" {
		f, err := os.Create(*outPath)
		if err != nil {
			return fmt.Errorf("export: create %s: %w", *outPath, err)
		}
		defer f.Close()
		out = f
	}
	if err := bundle.Encode(out, b); err != nil {
		return fmt.Errorf("export: encode bundle: %w", err)
	}
	return nil
}
