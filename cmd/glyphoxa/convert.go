package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/MrWong99/Glyphoxa/internal/bundle"
	"github.com/MrWong99/Glyphoxa/internal/foundry"
)

// RunConvert is the `glyphoxa convert` subcommand: it turns a foreign export
// into a Campaign Bundle (ADR-0053) without touching a database, so a GM or an
// operator can inspect what an import would create, or feed the result to
// `glyphoxa seed -bundle`. Usage:
//
//	glyphoxa convert foundry [-visibility foundry|open] [-o <file>] <file>...
//
// The files are what the web import takes: a zip of a Foundry VTT world
// folder, or JSON documents from Foundry's "Export Data" or from `fvtt package
// unpack`. YAML is not read: files named *.yml or *.yaml (what `unpack --yaml`
// writes) are passed over and counted in the notice foundry_yaml_skipped, and
// an upload of nothing else is refused. The gzipped bundle goes to stdout
// unless -o names a file; what the conversion skipped or cut is listed on
// stderr. It needs no $GLYPHOXA_DATABASE_URL and no secret.
func RunConvert(ctx context.Context, args []string) error {
	return runConvert(ctx, args, os.Stdout, os.Stderr)
}

func runConvert(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("convert: name a source format, as in: glyphoxa convert foundry [-visibility foundry|open] [-o <file>] <file>")
	}
	if args[0] != "foundry" {
		return fmt.Errorf("convert: unknown source format %q (supported: foundry)", args[0])
	}

	fs := flag.NewFlagSet("convert foundry", flag.ContinueOnError)
	fs.SetOutput(stderr)
	visibility := fs.String("visibility", string(foundry.VisibilityFoundry),
		`"foundry" keeps what players could not read GM-private; "open" lets NPCs know everything but secret blocks and GM notes`)
	outPath := fs.String("o", "", "output file (default stdout)")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if fs.NArg() == 0 {
		return fmt.Errorf("convert: name at least one Foundry export file (a world zip, or exported JSON documents)")
	}

	// The same cap the web upload has: the converter holds the whole upload
	// and its unpacked contents in memory. Sizes are checked before anything
	// is read, so a file that is far too large costs nothing.
	var total int64
	for _, path := range fs.Args() {
		info, err := os.Stat(path)
		if err != nil {
			return fmt.Errorf("convert: %w", err)
		}
		total += info.Size()
	}
	if total > foundry.MaxUploadBytes {
		return tooLargeError(total)
	}
	total = 0
	uploads := make([]bundle.Upload, 0, fs.NArg())
	for _, path := range fs.Args() {
		data, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("convert: read %s: %w", path, err)
		}
		// Again on what was read: a file can grow between the two looks.
		if total += int64(len(data)); total > foundry.MaxUploadBytes {
			return tooLargeError(total)
		}
		uploads = append(uploads, bundle.Upload{Filename: filepath.Base(path), Data: data})
	}

	b, notices, err := foundry.ConvertUpload(ctx, uploads, map[string]string{"visibility": *visibility})
	if err != nil {
		return fmt.Errorf("convert: %w", err)
	}

	out := stdout
	if *outPath != "" {
		f, err := os.Create(*outPath)
		if err != nil {
			return fmt.Errorf("convert: create %s: %w", *outPath, err)
		}
		defer f.Close()
		out = f
	}
	if err := bundle.Encode(out, b); err != nil {
		return fmt.Errorf("convert: encode bundle: %w", err)
	}

	camp := b.Campaign
	pins := 0
	for _, m := range camp.Maps {
		pins += len(m.Pins)
	}
	fmt.Fprintf(stderr, "converted %q: %d entries, %d connections, %d maps, %d pins\n",
		camp.Name, len(camp.Nodes), len(camp.Edges), len(camp.Maps), pins)
	for _, n := range notices {
		fmt.Fprintf(stderr, "notice: %s (%d)\n", n.Code, n.Count)
	}
	return nil
}

// tooLargeError says what a GM can do about an export over the upload cap:
// the bulk of a world folder is its images, and the entries import without.
func tooLargeError(total int64) error {
	return fmt.Errorf("convert: the input is %d MiB, over the limit of %d MiB for one import — "+
		"zip the world without its largest images or other media, or export the journals, actors and scenes as JSON",
		(total+1<<20-1)>>20, foundry.MaxUploadBytes>>20)
}
