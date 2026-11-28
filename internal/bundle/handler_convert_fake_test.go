package bundle_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/bundle"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// The tests in this file are deliberately NOT parallel: every request takes the
// process-wide bundle slot, so two of them in flight would turn one into a 503.

const convertField = "export"

// formPart is one multipart part of a test upload: a file part when filename is
// set, a plain form field otherwise.
type formPart struct {
	name     string
	filename string
	data     []byte
}

func filePart(filename string, data string) formPart {
	return formPart{name: convertField, filename: filename, data: []byte(data)}
}

func fieldPart(name, value string) formPart {
	return formPart{name: name, data: []byte(value)}
}

// convertRequest builds the multipart POST for parts, with the Content-Length
// declared as a browser would.
func convertRequest(t *testing.T, parts ...formPart) *http.Request {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	for _, p := range parts {
		var (
			pw  io.Writer
			err error
		)
		if p.filename != "" {
			pw, err = w.CreateFormFile(p.name, p.filename)
		} else {
			pw, err = w.CreateFormField(p.name)
		}
		if err != nil {
			t.Fatalf("create part %q: %v", p.name, err)
		}
		if _, err := pw.Write(p.data); err != nil {
			t.Fatalf("write part %q: %v", p.name, err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close multipart writer: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/campaigns/import/foundry", &buf)
	req.Header.Set("Content-Type", w.FormDataContentType())
	return req
}

// asOperator puts the session user and the policy-authorized Tenant in the
// request context, as the guarded mount does.
func asOperator(req *http.Request, tenantID uuid.UUID) *http.Request {
	ctx := auth.WithUser(req.Context(), storage.User{ID: uuid.New(), Name: "Operator"})
	return req.WithContext(auth.WithTenant(ctx, tenantID))
}

// recordingConverter is a [bundle.Converter] that remembers what it was handed
// and answers with a fixed result.
type recordingConverter struct {
	calls   int
	uploads []bundle.Upload
	options map[string]string

	bundle  *bundle.Bundle
	notices []bundle.Notice
	err     error
}

func (c *recordingConverter) convert(_ context.Context, uploads []bundle.Upload, options map[string]string) (*bundle.Bundle, []bundle.Notice, error) {
	c.calls++
	c.uploads, c.options = uploads, options
	return c.bundle, c.notices, c.err
}

func smallConvertedBundle() *bundle.Bundle {
	return &bundle.Bundle{
		FormatVersion: bundle.FormatVersion,
		Campaign: bundle.Campaign{
			Name: "Stormwreck", System: "dnd5e", Language: "en",
			Nodes: []bundle.Node{
				{ID: "j:1", Type: "location", Name: "Dragon's Rest", Body: "A cloister.", Tags: []string{"Places"}},
				{ID: "a:1", Type: "npc", Name: "Runara", GMPrivate: true,
					Aspects: []bundle.Aspect{{Key: "GM notes", Value: "A dragon.", GMPrivate: true}}},
			},
			Edges: []bundle.Edge{{From: "a:1", To: "j:1", Type: "mentioned_in"}},
			Maps: []bundle.Map{{
				ID: "s:1", Name: "Island", WidthPx: 4000, HeightPx: 3000, AnchorNodeID: "j:1",
				Pins: []bundle.Pin{{NodeID: "j:1", X: 0.5, Y: 0.25}},
			}},
		},
	}
}

// serveConverted runs one request through a handler backed by st.
func serveConverted(st *fakeStore, maxBytes int64, conv bundle.Converter, req *http.Request) *httptest.ResponseRecorder {
	h := &bundle.Handler{}
	if st != nil {
		h.SetImportStoreForTest(st)
	}
	rec := httptest.NewRecorder()
	h.ServeConvertedImport(convertField, maxBytes, conv).ServeHTTP(rec, req)
	return rec
}

// errorBody decodes the JSON error shape the web upload path reads.
func errorBody(t *testing.T, rec *httptest.ResponseRecorder) (msg, code string) {
	t.Helper()
	var payload struct {
		Error string `json:"error"`
		Code  string `json:"code"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("error body is not JSON: %v; body=%q", err, rec.Body.String())
	}
	return payload.Error, payload.Code
}

func TestServeConvertedImport_HappyPath(t *testing.T) {
	st := newFakeStore()
	tenantID := uuid.New()
	conv := &recordingConverter{
		bundle: smallConvertedBundle(),
		notices: []bundle.Notice{
			{Code: "foundry_pages_skipped", Count: 3},
			{Code: "foundry_pins_approximate"},
		},
	}
	req := asOperator(convertRequest(t,
		fieldPart("visibility", "open"),
		filePart("stormwreck.zip", "zip-bytes"),
		// A hostile client names a Tenant; nothing may read it as one.
		fieldPart("tenant_id", uuid.NewString()),
		filePart("extra.json", `{"name":"x"}`),
	), tenantID)

	rec := serveConverted(st, 1<<20, conv.convert, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%q, want 200", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type=%q, want application/json", ct)
	}

	var payload struct {
		CampaignID string          `json:"campaign_id"`
		Name       string          `json:"name"`
		Agents     int             `json:"agents"`
		Nodes      int             `json:"nodes"`
		Edges      int             `json:"edges"`
		Aspects    int             `json:"aspects"`
		Tags       int             `json:"tags"`
		Maps       int             `json:"maps"`
		Pins       int             `json:"pins"`
		Dropped    *int            `json:"dropped_participant_refs"`
		Notices    []bundle.Notice `json:"notices"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode 200 body: %v; body=%q", err, rec.Body.String())
	}
	if payload.Name != "Stormwreck" {
		t.Errorf("name=%q, want Stormwreck", payload.Name)
	}
	if payload.Nodes != 2 || payload.Edges != 1 || payload.Aspects != 1 || payload.Tags != 1 || payload.Maps != 1 || payload.Pins != 1 {
		t.Errorf("counts = %+v, want 2 nodes, 1 edge, 1 aspect, 1 tag, 1 map, 1 pin", payload)
	}
	if payload.Dropped == nil {
		t.Error("200 body lost dropped_participant_refs: the bundle import's response shape must be kept whole")
	}
	want := []bundle.Notice{{Code: "foundry_pages_skipped", Count: 3}, {Code: "foundry_pins_approximate"}}
	if len(payload.Notices) != len(want) || payload.Notices[0] != want[0] || payload.Notices[1] != want[1] {
		t.Errorf("notices = %+v, want %+v", payload.Notices, want)
	}
	// An uncountable notice carries no count key at all, so the web tier can
	// tell "0" from "not a number".
	if !strings.Contains(rec.Body.String(), `{"code":"foundry_pins_approximate"}`) {
		t.Errorf("body=%s, want the uncountable notice without a count", rec.Body.String())
	}

	// The campaign landed in the Tenant the policy authorized, and only there.
	if len(st.campaigns) != 1 {
		t.Fatalf("%d campaigns imported, want 1", len(st.campaigns))
	}
	if got := st.campaigns[0]; got.TenantID != tenantID || got.ID.String() != payload.CampaignID {
		t.Errorf("campaign %s landed in tenant %s; want %s in %s", got.ID, got.TenantID, payload.CampaignID, tenantID)
	}

	// The converter saw every file part in order, and the plain fields.
	if conv.calls != 1 {
		t.Fatalf("converter ran %d times, want 1", conv.calls)
	}
	if len(conv.uploads) != 2 ||
		conv.uploads[0].Filename != "stormwreck.zip" || string(conv.uploads[0].Data) != "zip-bytes" ||
		conv.uploads[1].Filename != "extra.json" || string(conv.uploads[1].Data) != `{"name":"x"}` {
		t.Errorf("uploads = %+v", conv.uploads)
	}
	if conv.options["visibility"] != "open" {
		t.Errorf("options = %v, want visibility=open passed through", conv.options)
	}
}

func TestServeConvertedImport_NoticesAreAlwaysAnArray(t *testing.T) {
	conv := &recordingConverter{bundle: smallConvertedBundle()}
	req := asOperator(convertRequest(t, filePart("w.zip", "x")), uuid.New())
	rec := serveConverted(newFakeStore(), 1<<20, conv.convert, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%q, want 200", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"notices":[]`) {
		t.Errorf("body=%s, want an empty notices array, never null or absent", rec.Body.String())
	}
	if conv.options == nil {
		t.Error("converter got a nil options map; it must be able to index it without a nil check mattering")
	}
}

func TestServeConvertedImport_Parts(t *testing.T) {
	t.Run("filename is stripped of any directory, including a Windows one", func(t *testing.T) {
		conv := &recordingConverter{bundle: smallConvertedBundle()}
		req := asOperator(convertRequest(t,
			filePart("../../etc/passwd", "a"),
			filePart(`C:\Users\gm\world.zip`, "b"),
		), uuid.New())
		if rec := serveConverted(newFakeStore(), 1<<20, conv.convert, req); rec.Code != http.StatusOK {
			t.Fatalf("code=%d body=%q, want 200", rec.Code, rec.Body.String())
		}
		if len(conv.uploads) != 2 || conv.uploads[0].Filename != "passwd" || conv.uploads[1].Filename != "world.zip" {
			t.Errorf("uploads = %+v, want base names only", conv.uploads)
		}
	})

	t.Run("file parts under another name are not uploads", func(t *testing.T) {
		conv := &recordingConverter{bundle: smallConvertedBundle()}
		req := asOperator(convertRequest(t,
			formPart{name: "bundle", filename: "other.gz", data: []byte("ignored")},
			filePart("w.zip", "x"),
		), uuid.New())
		if rec := serveConverted(newFakeStore(), 1<<20, conv.convert, req); rec.Code != http.StatusOK {
			t.Fatalf("code=%d body=%q, want 200", rec.Code, rec.Body.String())
		}
		if len(conv.uploads) != 1 || conv.uploads[0].Filename != "w.zip" {
			t.Errorf("uploads = %+v, want only the %q part", conv.uploads, convertField)
		}
		if _, ok := conv.options["bundle"]; ok {
			t.Errorf("options = %v: a file part must never become an option", conv.options)
		}
	})

	t.Run("an option value is capped at 256 bytes and the first of a name wins", func(t *testing.T) {
		conv := &recordingConverter{bundle: smallConvertedBundle()}
		req := asOperator(convertRequest(t,
			fieldPart("long", strings.Repeat("v", 1000)),
			fieldPart("visibility", "foundry"),
			fieldPart("visibility", "open"),
			filePart("w.zip", "x"),
		), uuid.New())
		if rec := serveConverted(newFakeStore(), 1<<20, conv.convert, req); rec.Code != http.StatusOK {
			t.Fatalf("code=%d body=%q, want 200", rec.Code, rec.Body.String())
		}
		if got := conv.options["long"]; got != strings.Repeat("v", 256) {
			t.Errorf("long option is %d bytes, want 256", len(got))
		}
		if got := conv.options["visibility"]; got != "foundry" {
			t.Errorf("visibility=%q, want the first value", got)
		}
	})

	t.Run("at most 16 option fields are kept", func(t *testing.T) {
		conv := &recordingConverter{bundle: smallConvertedBundle()}
		parts := make([]formPart, 0, 41)
		for i := range 40 {
			parts = append(parts, fieldPart("opt"+strconv.Itoa(i), "v"))
		}
		parts = append(parts, filePart("w.zip", "x"))
		req := asOperator(convertRequest(t, parts...), uuid.New())
		if rec := serveConverted(newFakeStore(), 1<<20, conv.convert, req); rec.Code != http.StatusOK {
			t.Fatalf("code=%d body=%q, want 200", rec.Code, rec.Body.String())
		}
		if len(conv.options) != 16 {
			t.Errorf("%d options kept, want 16", len(conv.options))
		}
		if _, ok := conv.options["opt0"]; !ok {
			t.Errorf("options = %v, want the FIRST sixteen", conv.options)
		}
	})

	t.Run("64 files are accepted, 65 are a 400 the converter never sees", func(t *testing.T) {
		build := func(n int) []formPart {
			parts := make([]formPart, 0, n)
			for i := range n {
				parts = append(parts, filePart(fmt.Sprintf("f%d.json", i), "{}"))
			}
			return parts
		}
		conv := &recordingConverter{bundle: smallConvertedBundle()}
		rec := serveConverted(newFakeStore(), 1<<20, conv.convert, asOperator(convertRequest(t, build(64)...), uuid.New()))
		if rec.Code != http.StatusOK || len(conv.uploads) != 64 {
			t.Fatalf("64 files: code=%d uploads=%d body=%q, want 200 and 64", rec.Code, len(conv.uploads), rec.Body.String())
		}

		conv = &recordingConverter{bundle: smallConvertedBundle()}
		st := newFakeStore()
		rec = serveConverted(st, 1<<20, conv.convert, asOperator(convertRequest(t, build(65)...), uuid.New()))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("65 files: code=%d body=%q, want 400", rec.Code, rec.Body.String())
		}
		// The web dialog has copy of its own for this refusal and finds it by
		// the code, as it does a converter's.
		if _, code := errorBody(t, rec); code != "upload_too_many_files" {
			t.Errorf("65 files: code %q, want upload_too_many_files (body %q)", code, rec.Body.String())
		}
		if msg, _ := errorBody(t, rec); !strings.Contains(msg, "64") {
			t.Errorf("error=%q, want the limit named", msg)
		}
		if conv.calls != 0 || len(st.campaigns) != 0 {
			t.Errorf("converter calls=%d campaigns=%d after a refused upload, want none", conv.calls, len(st.campaigns))
		}
	})
}

func TestServeConvertedImport_Refusals(t *testing.T) {
	good := func() *recordingConverter { return &recordingConverter{bundle: smallConvertedBundle()} }

	t.Run("every bundle slot busy is 503 with Retry-After, before the body is read", func(t *testing.T) {
		release := bundle.HoldImportSlotsForTest()
		defer release()
		conv := good()
		req := asOperator(convertRequest(t, filePart("w.zip", "x")), uuid.New())
		body := &countingBody{r: req.Body}
		req.Body = body
		rec := serveConverted(newFakeStore(), 1<<20, conv.convert, req)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("code=%d, want 503", rec.Code)
		}
		if rec.Header().Get("Retry-After") == "" {
			t.Error("503 without Retry-After")
		}
		if body.n != 0 || conv.calls != 0 {
			t.Errorf("read %d body bytes and ran the converter %d times while the slot was busy", body.n, conv.calls)
		}
	})

	t.Run("the slot is released after a request", func(t *testing.T) {
		for i := range 2 {
			rec := serveConverted(newFakeStore(), 1<<20, good().convert,
				asOperator(convertRequest(t, filePart("w.zip", "x")), uuid.New()))
			if rec.Code != http.StatusOK {
				t.Fatalf("request %d: code=%d, want 200 (a leaked slot would 503 every later import)", i, rec.Code)
			}
		}
	})

	for name, declared := range map[string]bool{
		"a declared length over the cap is 413 before a byte is read": true,
		"a chunked body over the cap is 413 from the stream":          false,
	} {
		t.Run(name, func(t *testing.T) {
			conv := good()
			req := asOperator(convertRequest(t, filePart("w.zip", strings.Repeat("z", 64<<10))), uuid.New())
			body := &countingBody{r: req.Body}
			req.Body = body
			if !declared {
				req.ContentLength = -1
			}
			rec := serveConverted(newFakeStore(), 16<<10, conv.convert, req)
			if rec.Code != http.StatusRequestEntityTooLarge {
				t.Fatalf("code=%d body=%q, want 413", rec.Code, rec.Body.String())
			}
			if conv.calls != 0 {
				t.Error("the converter ran on an over-cap upload")
			}
			if declared && body.n != 0 {
				t.Errorf("read %d bytes of an upload whose declared length was already over the cap", body.n)
			}
			if !declared && body.n > 32<<10 {
				t.Errorf("read %d bytes of a 64 KiB body under a 16 KiB cap", body.n)
			}
		})
	}

	t.Run("the bundle import's test cap shrinks this mount too", func(t *testing.T) {
		defer bundle.SetImportLimitForTest(1 << 10)()
		req := asOperator(convertRequest(t, filePart("w.zip", strings.Repeat("z", 8<<10))), uuid.New())
		rec := serveConverted(newFakeStore(), 1<<20, good().convert, req)
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("code=%d, want 413", rec.Code)
		}
	})

	t.Run("no part under the field name is 400", func(t *testing.T) {
		conv := good()
		req := asOperator(convertRequest(t,
			fieldPart("visibility", "open"),
			formPart{name: "bundle", filename: "w.zip", data: []byte("x")},
		), uuid.New())
		rec := serveConverted(newFakeStore(), 1<<20, conv.convert, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("code=%d body=%q, want 400", rec.Code, rec.Body.String())
		}
		if msg, _ := errorBody(t, rec); msg == "" {
			t.Error("400 without an error message")
		}
		if conv.calls != 0 {
			t.Error("the converter ran without an upload")
		}
	})

	t.Run("a body that is not multipart is 400", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/campaigns/import/foundry", strings.NewReader("PK\x03\x04"))
		req.Header.Set("Content-Type", "application/zip")
		rec := serveConverted(newFakeStore(), 1<<20, good().convert, asOperator(req, uuid.New()))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("code=%d, want 400", rec.Code)
		}
	})

	t.Run("a truncated multipart body is 400", func(t *testing.T) {
		full := convertRequest(t, filePart("w.zip", strings.Repeat("z", 4096)))
		raw, _ := io.ReadAll(full.Body)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/campaigns/import/foundry", bytes.NewReader(raw[:len(raw)/2]))
		req.Header.Set("Content-Type", full.Header.Get("Content-Type"))
		conv := good()
		rec := serveConverted(newFakeStore(), 1<<20, conv.convert, asOperator(req, uuid.New()))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("code=%d body=%q, want 400", rec.Code, rec.Body.String())
		}
		if conv.calls != 0 {
			t.Error("the converter ran on half an upload")
		}
	})

	t.Run("an UploadError is 400 with its code and message", func(t *testing.T) {
		for name, err := range map[string]error{
			"bare":    &bundle.UploadError{Code: "foundry_empty", Message: "no Foundry documents found"},
			"wrapped": fmt.Errorf("foundry: read: %w", &bundle.UploadError{Code: "foundry_empty", Message: "no Foundry documents found"}),
		} {
			st := newFakeStore()
			rec := serveConverted(st, 1<<20, (&recordingConverter{err: err}).convert,
				asOperator(convertRequest(t, filePart("w.zip", "x")), uuid.New()))
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("%s: code=%d body=%q, want 400", name, rec.Code, rec.Body.String())
			}
			msg, code := errorBody(t, rec)
			if code != "foundry_empty" || msg != "no Foundry documents found" {
				t.Errorf("%s: error=%q code=%q, want the UploadError's own (no wrapping text)", name, msg, code)
			}
			if len(st.campaigns) != 0 {
				t.Errorf("%s: a campaign was created from a refused upload", name)
			}
		}
	})

	t.Run("a converter that ran out of room is 413 without its internals", func(t *testing.T) {
		err := fmt.Errorf("fvtt: inflate worlds/x/data/journal/000005.ldb: %w", bundle.ErrTooLarge)
		rec := serveConverted(newFakeStore(), 1<<20, (&recordingConverter{err: err}).convert,
			asOperator(convertRequest(t, filePart("w.zip", "x")), uuid.New()))
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("code=%d body=%q, want 413", rec.Code, rec.Body.String())
		}
		msg, _ := errorBody(t, rec)
		if msg == "" || strings.Contains(msg, "000005.ldb") {
			t.Errorf("error=%q, want a message that names no archive internals", msg)
		}
	})

	t.Run("any other converter failure is an opaque 500", func(t *testing.T) {
		st := newFakeStore()
		rec := serveConverted(st, 1<<20, (&recordingConverter{err: errors.New("leveldb: manifest corrupted at /secret/path")}).convert,
			asOperator(convertRequest(t, filePart("w.zip", "x")), uuid.New()))
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("code=%d, want 500", rec.Code)
		}
		if strings.Contains(rec.Body.String(), "secret") {
			t.Errorf("body=%q leaks the internal error", rec.Body.String())
		}
		if len(st.campaigns) != 0 {
			t.Error("a campaign was created from a failed conversion")
		}
	})

	t.Run("a converter that returns no bundle and no error is a 500, not a panic", func(t *testing.T) {
		rec := serveConverted(newFakeStore(), 1<<20, (&recordingConverter{}).convert,
			asOperator(convertRequest(t, filePart("w.zip", "x")), uuid.New()))
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("code=%d, want 500", rec.Code)
		}
	})

	t.Run("a converted bundle the importer refuses is 400 naming why", func(t *testing.T) {
		b := smallConvertedBundle()
		b.Campaign.Edges = append(b.Campaign.Edges, bundle.Edge{From: "a:1", To: "ghost", Type: "mentioned_in"})
		rec := serveConverted(newFakeStore(), 1<<20, (&recordingConverter{bundle: b}).convert,
			asOperator(convertRequest(t, filePart("w.zip", "x")), uuid.New()))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("code=%d body=%q, want 400", rec.Code, rec.Body.String())
		}
		if msg, _ := errorBody(t, rec); !strings.Contains(msg, "ghost") {
			t.Errorf("error=%q, want the dangling ref named, as the bundle import does", msg)
		}
	})

	t.Run("no session user in the context is a 500 wiring fault", func(t *testing.T) {
		st := newFakeStore()
		req := convertRequest(t, filePart("w.zip", "x"))
		req = req.WithContext(auth.WithTenant(req.Context(), uuid.New()))
		rec := serveConverted(st, 1<<20, good().convert, req)
		if rec.Code != http.StatusInternalServerError || len(st.campaigns) != 0 {
			t.Fatalf("code=%d campaigns=%d, want 500 and nothing imported", rec.Code, len(st.campaigns))
		}
	})
}

// countingBody counts the request-body bytes the handler pulled.
type countingBody struct {
	r io.ReadCloser
	n int
}

func (c *countingBody) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += n
	return n, err
}

func (c *countingBody) Close() error { return c.r.Close() }
