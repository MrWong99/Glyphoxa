package foundry_test

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/MrWong99/Glyphoxa/internal/bundle"
	"github.com/MrWong99/Glyphoxa/internal/foundry"
	"github.com/MrWong99/Glyphoxa/internal/foundry/fvtt"
)

func jsonOf(t testing.TB, v any) []byte {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestConvertUpload(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	entry := jsonOf(t, journal(idMill, "Mill", fvtt.OwnershipNone, page("p", "Mill", "<p>Grinds flour.</p>")))

	t.Run("single export file", func(t *testing.T) {
		t.Parallel()
		b, notices, err := foundry.ConvertUpload(ctx, []bundle.Upload{{Filename: "fvtt-JournalEntry-mill.json", Data: entry}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		checkBundle(t, b, notices)
		// No world title in a single document: the file's name stands in.
		if b.Campaign.Name != "fvtt-JournalEntry-mill" {
			t.Errorf("name = %q", b.Campaign.Name)
		}
		if n := findNode(t, b, "j:"+idMill); !n.GMPrivate || n.Body != "Grinds flour." {
			t.Errorf("node = %+v", n)
		}
	})

	t.Run("several files and a zip", func(t *testing.T) {
		t.Parallel()
		world := zipOf(t, append(docFiles(t,
			scene(idTown, "Town", "maps/town.png", fvtt.OwnershipObserver, note("n", idMill, "", 2000, 2000))),
			file{"world.json", []byte(`{"title":"Zipped World","system":"pf2e"}`)},
			file{"maps/town.png", pngBytes})...)
		b, notices, err := foundry.ConvertUpload(ctx, []bundle.Upload{
			{Filename: `C:\exports\mill.json`, Data: entry},
			{Filename: "world.zip", Data: world},
		}, map[string]string{"visibility": "open", "unrelated": "x"})
		if err != nil {
			t.Fatal(err)
		}
		checkBundle(t, b, notices)
		if b.Campaign.Name != "Zipped World" || b.Campaign.System != "pf2e" {
			t.Errorf("campaign = %q / %q", b.Campaign.Name, b.Campaign.System)
		}
		if findNode(t, b, "j:"+idMill).GMPrivate {
			t.Error("visibility=open was not applied")
		}
		if m := findMap(t, b, "s:"+idTown); len(m.Pins) != 1 || m.ContentType != "image/png" {
			t.Errorf("map = %+v", m)
		}
	})

	t.Run("fallback name", func(t *testing.T) {
		t.Parallel()
		for filename, want := range map[string]string{
			"my-world.zip": "my-world", `C:\Users\gm\Desktop\Tides.json`: "Tides", "/tmp/x/y.tar.gz": "y.tar",
			"noext": "noext", "": "Foundry import", ".": "Foundry import", ".json": "Foundry import",
		} {
			b, _, err := foundry.ConvertUpload(ctx, []bundle.Upload{{Filename: filename, Data: entry}}, nil)
			if err != nil {
				t.Fatalf("%q: %v", filename, err)
			}
			if b.Campaign.Name != want {
				t.Errorf("%q: name = %q, want %q", filename, b.Campaign.Name, want)
			}
		}
	})

	t.Run("visibility option", func(t *testing.T) {
		t.Parallel()
		for value, wantCode := range map[string]string{"": "", "foundry": "", "open": "", "Open": "foundry_bad_option", "all": "foundry_bad_option", " ": "foundry_bad_option"} {
			_, _, err := foundry.ConvertUpload(ctx, []bundle.Upload{{Filename: "a.json", Data: entry}}, map[string]string{"visibility": value})
			if uploadCode(err) != wantCode || (wantCode == "") != (err == nil) {
				t.Errorf("visibility %q: err = %v, want code %q", value, err, wantCode)
			}
		}
	})

	t.Run("nothing recognizable", func(t *testing.T) {
		t.Parallel()
		for name, uploads := range map[string][]bundle.Upload{
			"no uploads":     nil,
			"empty file":     {{Filename: "a.json"}},
			"other json":     {{Filename: "a.json", Data: []byte(`{"hello":"world"}`)}},
			"empty zip":      {{Filename: "a.zip", Data: zipOf(t)}},
			"only skippable": {{Filename: "a.json", Data: jsonOf(t, actor(idWagon, "Wagon", "vehicle", 0, obj{}))}},
		} {
			_, _, err := foundry.ConvertUpload(ctx, uploads, nil)
			if uploadCode(err) != "foundry_empty" {
				t.Errorf("%s: err = %v, want foundry_empty", name, err)
			}
			if err != nil && err.Error() == "" {
				t.Errorf("%s: empty message", name)
			}
		}
	})

	t.Run("too large", func(t *testing.T) {
		t.Parallel()
		// More entries than one archive may hold; each is empty, so the zip
		// itself stays small.
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		for i := range fvtt.MaxArchiveEntries + 1 {
			if _, err := zw.CreateHeader(&zip.FileHeader{Name: strconv.Itoa(i), Method: zip.Store}); err != nil {
				t.Fatal(err)
			}
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		_, _, err := foundry.ConvertUpload(ctx, []bundle.Upload{{Filename: "bomb.zip", Data: buf.Bytes()}}, nil)
		if !errors.Is(err, bundle.ErrTooLarge) || !errors.Is(err, fvtt.ErrTooLarge) {
			t.Fatalf("err = %v, want one wrapping bundle.ErrTooLarge", err)
		}
		if uploadCode(err) != "" {
			t.Errorf("too large must not be an UploadError (it is a 413, not a 400)")
		}
	})

	t.Run("cancelled", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(ctx)
		cancel()
		_, _, err := foundry.ConvertUpload(ctx, []bundle.Upload{{Filename: "a.json", Data: entry}}, nil)
		if !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v", err)
		}
	})
}

// TestConvertUploadGarbage feeds uploads that are not what they claim to be.
// Whatever comes back, it is an error or a bundle that would import.
func TestConvertUploadGarbage(t *testing.T) {
	t.Parallel()
	valid := zipOf(t, docFiles(t, journal(idMill, "Mill", 2, page("p", "Mill", "<p>x</p>")))...)
	deep := strings.Repeat(`{"a":`, 5000) + "1" + strings.Repeat("}", 5000)
	inputs := map[string][]byte{
		"nil": nil, "nul": {0}, "text": []byte("hello"), "pk only": []byte("PK\x03\x04"),
		"truncated zip": valid[:len(valid)/2], "zip tail only": valid[len(valid)/2:],
		"zip with junk prefix": append([]byte("junk"), valid...),
		"open brace":           []byte("{"), "open array": []byte("["), "null": []byte("null"),
		"number": []byte("42"), "string": []byte(`"journal"`), "array of scalars": []byte(`[1,"a",null,[]]`),
		"deep json": []byte(deep), "bom": []byte("\xef\xbb\xbf{}"),
		"yaml bomb":            []byte("a: &a [x,x,x,x,x,x,x,x]\nb: &b [*a,*a,*a,*a,*a,*a,*a,*a]\nc: [*b,*b,*b,*b,*b,*b,*b,*b]\n"),
		"wrong types":          []byte(`{"_key":"!journal!x","name":7,"pages":"none","ownership":[1],"folder":{}}`),
		"journal of nulls":     []byte(`{"_key":"!journal!x","name":null,"pages":[null,1,{"text":null},{"text":{"content":5}}]}`),
		"actor system array":   []byte(`{"_key":"!actors!x","name":"A","type":"npc","system":[1,2]}`),
		"scene of nonsense":    []byte(`{"_key":"!scenes!x","name":"S","width":"wide","height":-5,"padding":"x","grid":7,"notes":[{"x":"a"},null,{"x":1e308,"y":-1e308,"text":"t"}]}`),
		"scene huge":           []byte(`{"_key":"!scenes!x","name":"S","width":9e18,"height":1,"padding":1e300,"grid":{"size":1e-300},"notes":[{"x":1,"y":1,"text":"t"}]}`),
		"adventure of strings": []byte(`{"_key":"!adventures!x","name":"A","journal":["a","b"],"actors":[1],"scenes":[{}],"folders":"x"}`),
		"invalid utf8":         []byte("{\"_key\":\"!journal!x\",\"name\":\"\xff\xfe\",\"pages\":[{\"type\":\"text\",\"text\":{\"content\":\"<p>\xc3\x28\x00</p>\"}}]}"),
		"folder cycle": []byte(`[{"_key":"!folders!a","name":"A","type":"JournalEntry","folder":"b"},{"_key":"!folders!b","name":"B","type":"JournalEntry","folder":"a"},` +
			`{"_key":"!journal!j","name":"J","folder":"a","pages":[{"type":"text","text":{"content":"<p>x</p>"}}]}]`),
	}
	for name, data := range inputs {
		for _, filename := range []string{"upload.json", "upload.zip", "upload.yml", "upload"} {
			b, notices, err := foundry.ConvertUpload(context.Background(), []bundle.Upload{{Filename: filename, Data: data}}, nil)
			if err != nil {
				if b != nil || notices != nil {
					t.Errorf("%s as %s: an error came with a bundle or notices", name, filename)
				}
				continue
			}
			checkBundle(t, b, notices)
		}
	}
}

// FuzzConvertUpload is the whole upload path on arbitrary bytes: no panic, and
// anything it accepts passes every importer rule.
func FuzzConvertUpload(f *testing.F) {
	f.Add([]byte(`{"_key":"!journal!j","name":"J","pages":[{"type":"text","name":"P","text":{"content":"<p>@UUID[JournalEntry.j] <section class=\"secret\">s</section></p>"}}]}`))
	f.Add([]byte(`{"_key":"!actors!a","name":"A","type":"npc","system":{"details":{"biography":{"value":"<p>v</p>","public":"<p>p</p>"}}}}`))
	f.Add([]byte(`{"_key":"!scenes!s","name":"S","width":100,"height":100,"padding":0.25,"grid":{"size":10},"notes":[{"_id":"n","x":50,"y":50,"text":"T"}]}`))
	f.Add([]byte(`[{"_key":"!folders!f","name":"NPCs","type":"JournalEntry"},{"_key":"!journal!j","name":"J","folder":"f","pages":[]}]`))
	f.Add(zipOf(f, docFiles(f, journal(idMill, "Mill", 2, page("p", "Mill", "<p>x</p>")))...))
	f.Fuzz(func(t *testing.T, data []byte) {
		for _, opts := range []map[string]string{nil, {"visibility": "open"}} {
			b, notices, err := foundry.ConvertUpload(context.Background(), []bundle.Upload{{Filename: "f", Data: data}}, opts)
			if err == nil {
				checkBundle(t, b, notices)
			}
		}
	})
}
