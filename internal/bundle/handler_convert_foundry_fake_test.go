package bundle_test

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/bundle"
	"github.com/MrWong99/Glyphoxa/internal/foundry"
)

// The tests in this file run the REAL Foundry converter through the REAL
// upload handler, wired with the three values cmd/glyphoxa/main.go mounts it
// with (foundry.UploadField, foundry.MaxUploadBytes, foundry.ConvertUpload).
// Everything else about that mount is tested with a recording converter and a
// local field name; these are the tests that notice the two halves drifting
// apart. They live here, not in internal/foundry, because the fake import
// store is this package's test code.
//
// Deliberately NOT parallel: every request takes the process-wide bundle slot.

// foundryWorldZip is a small zipped world: a public journal with a secret
// block and a picture page, an actor it links, and a scene with a picture and
// a Pin on the journal.
func foundryWorldZip(t *testing.T) []byte {
	t.Helper()
	files := map[string]string{
		"world.json": `{"id":"w","title":"Tides over Saltmarsh","system":"dnd5e","coreVersion":"13.351"}`,
		"data/journal.json": `{"_id":"jInn000000000001","_key":"!journal!jInn000000000001","name":"The Wicker Goat",
			"ownership":{"default":2},
			"pages":[
				{"_id":"p1","name":"Taproom","type":"text","text":{"format":1,
					"content":"<p>A loud taproom, run by @UUID[Actor.aKeeper000000001]{the keeper}.</p><section class=\"secret\"><p>The cellar hides a smuggler's tunnel.</p></section>"}},
				{"_id":"p2","name":"Sketch","type":"image","src":"worlds/w/maps/goat.png"}
			]}`,
		"data/actor.json": `{"_id":"aKeeper000000001","_key":"!actors!aKeeper000000001","name":"Lankus Kurrid","type":"npc",
			"ownership":{"default":1},"system":{"details":{"biography":{"value":"<p>Keeps the Goat.</p>"}}}}`,
		"data/scene.json": `{"_id":"sTown00000000001","_key":"!scenes!sTown00000000001","name":"Saltmarsh",
			"width":4000,"height":3000,"padding":0.25,"grid":{"type":1,"size":100},
			"ownership":{"default":2},"background":{"src":"worlds/w/maps/town.png"},
			"notes":[{"_id":"n1","entryId":"jInn000000000001","x":2000,"y":2000,"text":"The Goat"}]}`,
		"maps/town.png": "\x89PNG\r\n\x1a\n" + strings.Repeat("\x07", 64),
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, name := range []string{"world.json", "data/journal.json", "data/actor.json", "data/scene.json", "maps/town.png"} {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(files[name])); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// serveFoundry runs one request through the handler exactly as main.go mounts
// it, backed by st.
func serveFoundry(st *fakeStore, req *http.Request) *httptest.ResponseRecorder {
	h := &bundle.Handler{}
	h.SetImportStoreForTest(st)
	rec := httptest.NewRecorder()
	h.ServeConvertedImport(foundry.UploadField, foundry.MaxUploadBytes, foundry.ConvertUpload).ServeHTTP(rec, req)
	return rec
}

func TestFoundryMount_ImportsAZippedWorld(t *testing.T) {
	st := newFakeStore()
	tenantID := uuid.New()
	req := asOperator(convertRequest(t,
		formPart{name: foundry.UploadField, filename: "saltmarsh.zip", data: foundryWorldZip(t)},
		fieldPart("visibility", "foundry"),
	), tenantID)

	rec := serveFoundry(st, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%q, want 200", rec.Code, rec.Body.String())
	}
	var payload struct {
		CampaignID string          `json:"campaign_id"`
		Name       string          `json:"name"`
		Agents     int             `json:"agents"`
		Nodes      int             `json:"nodes"`
		Edges      int             `json:"edges"`
		Aspects    int             `json:"aspects"`
		Maps       int             `json:"maps"`
		Pins       int             `json:"pins"`
		Notices    []bundle.Notice `json:"notices"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode 200 body: %v; body=%q", err, rec.Body.String())
	}
	if payload.Name != "Tides over Saltmarsh" || payload.Agents != 0 ||
		payload.Nodes != 2 || payload.Edges != 1 || payload.Aspects != 1 || payload.Maps != 1 || payload.Pins != 1 {
		t.Errorf("200 body = %s; want 2 entries, 1 connection, 1 aspect, 1 map, 1 pin and no agents", rec.Body.String())
	}
	// The picture page is the one thing the conversion left out.
	if want := []bundle.Notice{{Code: "foundry_pages_skipped", Count: 1}}; len(payload.Notices) != 1 || payload.Notices[0] != want[0] {
		t.Errorf("notices = %+v, want %+v", payload.Notices, want)
	}

	if len(st.campaigns) != 1 || st.campaigns[0].TenantID != tenantID || st.campaigns[0].ID.String() != payload.CampaignID {
		t.Fatalf("campaigns = %+v; want one, in the authorized tenant", st.campaigns)
	}
	if len(st.nodes) != 2 || len(st.maps) != 1 {
		t.Fatalf("stored %d nodes and %d maps", len(st.nodes), len(st.maps))
	}
	// The secret block reached the store as a GM-private aspect and nowhere a
	// player or an NPC reads.
	const secret = "smuggler"
	var kept bool
	for _, n := range st.nodes {
		if strings.Contains(n.Body, secret) || strings.Contains(n.Name, secret) {
			t.Errorf("node %q carries the secret in its body or name: %q", n.Name, n.Body)
		}
		for _, a := range n.Aspects {
			if strings.Contains(a.Value, secret) {
				if !a.GMPrivate || n.Name != "The Wicker Goat" {
					t.Errorf("the secret is in a public aspect, or on the wrong entry: %+v on %q", a, n.Name)
				}
				kept = true
			}
		}
		if n.Name == "The Wicker Goat" && (n.GMPrivate || n.Body != "A loud taproom, run by the keeper.") {
			t.Errorf("journal entry = %+v", n)
		}
	}
	if !kept {
		t.Error("the secret block was lost: it belongs in the GM notes")
	}
	if m := st.maps[0]; m.Name != "Saltmarsh" || m.WidthPx != 4000 || m.HeightPx != 3000 {
		t.Errorf("map = %+v", m)
	}
	if len(st.images) != 1 {
		t.Errorf("%d map images stored, want the town's", len(st.images))
	}
}

// TestFoundryMount_FieldName: the web client sends its files as "export"
// (web/src/lib/download.ts). A mount that listened for another name would
// refuse every upload.
func TestFoundryMount_FieldName(t *testing.T) {
	st := newFakeStore()
	world := foundryWorldZip(t)

	rec := serveFoundry(st, asOperator(convertRequest(t, formPart{name: "export", filename: "w.zip", data: world}), uuid.New()))
	if rec.Code != http.StatusOK {
		t.Errorf(`a file sent as "export": code=%d body=%q, want 200`, rec.Code, rec.Body.String())
	}
	rec = serveFoundry(st, asOperator(convertRequest(t, formPart{name: "file", filename: "w.zip", data: world}), uuid.New()))
	if rec.Code != http.StatusBadRequest {
		t.Errorf(`a file sent as "file": code=%d, want 400`, rec.Code)
	}
}

// TestFoundryMount_Cap pins the request cap of the mount at 64 MiB by the
// declared length alone, which the handler refuses before it reads a byte.
func TestFoundryMount_Cap(t *testing.T) {
	st := newFakeStore()
	const cap64 = 64 << 20
	for declared, want := range map[int64]int{cap64 + 1: http.StatusRequestEntityTooLarge, cap64: http.StatusOK} {
		req := asOperator(convertRequest(t, formPart{name: foundry.UploadField, filename: "w.zip", data: foundryWorldZip(t)}), uuid.New())
		// The body is the small world either way; only the claim differs. At
		// the cap the request passes the check and imports.
		req.ContentLength = declared
		rec := serveFoundry(st, req)
		if rec.Code != want {
			t.Errorf("declared %d bytes: code=%d body=%q, want %d", declared, rec.Code, rec.Body.String(), want)
		}
	}
	if foundry.MaxUploadBytes != cap64 {
		t.Errorf("foundry.MaxUploadBytes = %d, want %d", foundry.MaxUploadBytes, cap64)
	}
}

// TestFoundryMount_ConverterErrors: the converter's refusals come out as the
// codes the web dialog localizes.
func TestFoundryMount_ConverterErrors(t *testing.T) {
	st := newFakeStore()
	for name, tc := range map[string]struct {
		parts []formPart
		code  string
	}{
		"not an export": {[]formPart{{name: foundry.UploadField, filename: "notes.json", data: []byte(`{"hello":"world"}`)}}, "foundry_empty"},
		"bad option": {[]formPart{
			{name: foundry.UploadField, filename: "w.zip", data: foundryWorldZip(t)}, fieldPart("visibility", "everyone"),
		}, "foundry_bad_option"},
	} {
		rec := serveFoundry(st, asOperator(convertRequest(t, tc.parts...), uuid.New()))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: code=%d body=%q, want 400", name, rec.Code, rec.Body.String())
			continue
		}
		if _, code := errorBody(t, rec); code != tc.code {
			t.Errorf("%s: code %q, want %q", name, code, tc.code)
		}
	}
	if len(st.campaigns) != 0 {
		t.Errorf("%d campaigns imported by refused uploads", len(st.campaigns))
	}
}
