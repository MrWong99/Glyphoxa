package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MrWong99/Glyphoxa/internal/bundle"
)

const convertJournalJSON = `{
  "_id": "jMill00000000001", "_key": "!journal!jMill00000000001", "name": "Old Mill",
  "ownership": {"default": 0},
  "pages": [
    {"_id": "p1", "name": "Mill", "type": "text", "text": {"format": 1,
      "content": "<p>Grinds <em>flour</em>.</p><section class=\"secret\"><p>Haunted.</p></section>"}},
    {"_id": "p2", "name": "Picture", "type": "image", "src": "mill.webp"}
  ]
}`

func writeConvertInput(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "old-mill.json")
	if err := os.WriteFile(path, []byte(convertJournalJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func decodeConverted(t *testing.T, data []byte) *bundle.Bundle {
	t.Helper()
	b, err := bundle.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("output is not a bundle: %v", err)
	}
	return b
}

// TestRunConvert_FoundryToFile converts one exported journal into a bundle
// file a `seed -bundle` or the web import would accept.
func TestRunConvert_FoundryToFile(t *testing.T) {
	t.Parallel()
	in := writeConvertInput(t)
	out := filepath.Join(t.TempDir(), "out.glyphoxa.json.gz")
	var stdout, stderr bytes.Buffer
	if err := runConvert(context.Background(), []string{"foundry", "-o", out, in}, &stdout, &stderr); err != nil {
		t.Fatalf("runConvert: %v", err)
	}
	if stdout.Len() != 0 {
		t.Errorf("-o still wrote %d bytes to stdout", stdout.Len())
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	b := decodeConverted(t, data)
	if b.FormatVersion != bundle.FormatVersion || b.Campaign.Name != "old-mill" {
		t.Errorf("bundle = v%d %q", b.FormatVersion, b.Campaign.Name)
	}
	if len(b.Campaign.Nodes) != 1 {
		t.Fatalf("nodes = %+v", b.Campaign.Nodes)
	}
	n := b.Campaign.Nodes[0]
	if n.Name != "Old Mill" || n.Body != "Grinds *flour*." || !n.GMPrivate {
		t.Errorf("node = %+v", n)
	}
	if len(n.Aspects) != 1 || n.Aspects[0].Value != "Haunted." || !n.Aspects[0].GMPrivate {
		t.Errorf("aspects = %+v", n.Aspects)
	}
	for _, want := range []string{`converted "old-mill": 1 entries, 0 connections, 0 maps, 0 pins`, "notice: foundry_pages_skipped (1)"} {
		if !strings.Contains(stderr.String(), want) {
			t.Errorf("stderr %q lacks %q", stderr.String(), want)
		}
	}
}

// TestRunConvert_StdoutAndVisibility writes to stdout by default and passes
// -visibility through.
func TestRunConvert_StdoutAndVisibility(t *testing.T) {
	t.Parallel()
	in := writeConvertInput(t)
	var stdout, stderr bytes.Buffer
	if err := runConvert(context.Background(), []string{"foundry", "-visibility", "open", in}, &stdout, &stderr); err != nil {
		t.Fatalf("runConvert: %v", err)
	}
	b := decodeConverted(t, stdout.Bytes())
	if len(b.Campaign.Nodes) != 1 || b.Campaign.Nodes[0].GMPrivate {
		t.Errorf("nodes = %+v; -visibility open must import the entry as known", b.Campaign.Nodes)
	}
}

// TestRunConvert_BadInvocations fails fast, with a message that says what to
// do, and writes no bundle.
func TestRunConvert_BadInvocations(t *testing.T) {
	t.Parallel()
	in := writeConvertInput(t)
	notFoundry := filepath.Join(t.TempDir(), "notes.json")
	if err := os.WriteFile(notFoundry, []byte(`{"hello":"world"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"no format":      {nil, "convert foundry"},
		"unknown format": {[]string{"roll20", in}, `unknown source format "roll20"`},
		"no files":       {[]string{"foundry", "-visibility", "open"}, "at least one"},
		"missing file":   {[]string{"foundry", filepath.Join(t.TempDir(), "nope.zip")}, "nope.zip"},
		"bad visibility": {[]string{"foundry", "-visibility", "everyone", in}, "visibility"},
		"unknown flag":   {[]string{"foundry", "-frobnicate", in}, "frobnicate"},
		"not an export":  {[]string{"foundry", notFoundry}, "no Foundry"},
		"unwritable -o":  {[]string{"foundry", "-o", filepath.Join(t.TempDir(), "no", "such", "dir", "o.gz"), in}, "create"},
	} {
		var stdout, stderr bytes.Buffer
		err := runConvert(context.Background(), tc.args, &stdout, &stderr)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want mention of %q", name, err, tc.want)
		}
		if stdout.Len() != 0 {
			t.Errorf("%s: wrote %d bytes to stdout", name, stdout.Len())
		}
	}
}

// TestRunConvert_PublicEntryPoint covers the exported wrapper main dispatches
// to, on the path that touches neither stdout nor a file.
func TestRunConvert_PublicEntryPoint(t *testing.T) {
	t.Parallel()
	if err := RunConvert(context.Background(), []string{"roll20"}); err == nil || !strings.Contains(err.Error(), "unknown source format") {
		t.Fatalf("err = %v", err)
	}
}
