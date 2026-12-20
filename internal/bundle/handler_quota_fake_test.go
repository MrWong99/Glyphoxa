package bundle_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/bundle"
	"github.com/MrWong99/Glyphoxa/internal/foundry"
	"github.com/MrWong99/Glyphoxa/internal/limits"
)

// planStore is a scripted limits.QuotaStore: a Plan with the given bag and a
// Tenant holding usage.
type planStore struct {
	bag          string
	usage        limits.Usage
	historyAsked bool
}

func (p *planStore) TenantPlanLimits(context.Context, uuid.UUID) (json.RawMessage, bool, error) {
	return json.RawMessage(p.bag), true, nil
}

func (p *planStore) TenantResourceUsage(_ context.Context, _ uuid.UUID, withHistory bool) (limits.Usage, error) {
	p.historyAsked = p.historyAsked || withHistory
	return p.usage, nil
}

func serveQuota(st *fakeStore, ps *planStore, conv bundle.Converter, req *http.Request) *httptest.ResponseRecorder {
	h := &bundle.Handler{Quota: limits.NewQuota(ps, limits.Limits{}, limits.Limits{})}
	h.SetImportStoreForTest(st)
	rec := httptest.NewRecorder()
	h.ServeConvertedImport(convertField, 1<<20, conv).ServeHTTP(rec, req)
	return rec
}

func quotaRequest(t *testing.T) *http.Request {
	return asOperator(convertRequest(t, filePart("world.zip", "x")), uuid.New())
}

func assertRefusedNamingLimit(t *testing.T, st *fakeStore, rec *httptest.ResponseRecorder, want ...string) {
	t.Helper()
	if rec.Code != http.StatusConflict {
		t.Fatalf("code=%d body=%q, want 409", rec.Code, rec.Body.String())
	}
	msg, _ := errorBody(t, rec)
	for _, w := range want {
		if !strings.Contains(msg, w) {
			t.Errorf("message %q does not contain %q", msg, w)
		}
	}
	if len(st.campaigns) != 0 || len(st.nodes) != 0 {
		t.Errorf("a refused import wrote: %d campaigns, %d nodes", len(st.campaigns), len(st.nodes))
	}
}

func TestImport_RefusedWhenOverNodeLimit(t *testing.T) {
	st := newFakeStore()
	ps := &planStore{bag: `{"max_nodes": 10}`, usage: limits.Usage{Nodes: 9}}
	conv := &recordingConverter{bundle: smallConvertedBundle()} // 2 Nodes
	rec := serveQuota(st, ps, conv.convert, quotaRequest(t))
	assertRefusedNamingLimit(t, st, rec, "this import needs 11 knowledge entries", "your plan allows 10")

	// With room it imports.
	ps.usage.Nodes = 8
	if rec := serveQuota(newFakeStore(), ps, conv.convert, quotaRequest(t)); rec.Code != http.StatusOK {
		t.Fatalf("under the limit: %d %s", rec.Code, rec.Body.String())
	}
}

func TestImport_RefusedWhenOverTextBytes(t *testing.T) {
	st := newFakeStore()
	b := smallConvertedBundle()
	b.Campaign.Nodes[0].Body = strings.Repeat("x", 2000)
	ps := &planStore{bag: `{"max_text_bytes": 1000}`}
	rec := serveQuota(st, ps, (&recordingConverter{bundle: b}).convert, quotaRequest(t))
	assertRefusedNamingLimit(t, st, rec, "written text", "your plan allows 1000 bytes")
}

func TestImport_RefusedWhenOverHistoryBytes(t *testing.T) {
	st := newFakeStore()
	b := smallConvertedBundle()
	b.Campaign.History = &bundle.History{Sessions: []bundle.Session{{
		ID: "s", Status: "ended",
		Chunks: []bundle.Chunk{{Content: "c"}},
	}}}
	ps := &planStore{bag: `{"max_history_bytes": 4096}`} // one Chunk weighs 4096 + its content
	rec := serveQuota(st, ps, (&recordingConverter{bundle: b}).convert, quotaRequest(t))
	assertRefusedNamingLimit(t, st, rec, "session history")
	if !ps.historyAsked {
		t.Error("History usage was not read for a History import")
	}
}

// TestImport_AppearancesAndJournalWeighHistory pins that every History row an
// import writes is weighed: an Appearance (a row and two index entries) and a
// Journal Entry (its text) count as well as Lines and Chunks.
func TestImport_AppearancesAndJournalWeighHistory(t *testing.T) {
	st := newFakeStore()
	b := smallConvertedBundle()
	b.Campaign.History = &bundle.History{Sessions: []bundle.Session{{
		ID: "s", Status: "ended",
		Lines:       []bundle.Line{{LineID: "u:1", Kind: "gm", Text: "x"}},                // 1 + 256
		Appearances: []bundle.Appearance{{NodeID: b.Campaign.Nodes[0].ID, LineID: "u:1"}}, // 256
		Journal:     []bundle.JournalEntry{{DiscordUserID: "1", WasAt: "abc"}},            // 3 + 256
	}}}
	ps := &planStore{bag: `{"max_history_bytes": 700}`}
	rec := serveQuota(st, ps, (&recordingConverter{bundle: b}).convert, quotaRequest(t))
	assertRefusedNamingLimit(t, st, rec, "this import needs 772 bytes", "session history")
}

func TestImport_FieldCapViolationIsBadRequest(t *testing.T) {
	st := newFakeStore()
	b := smallConvertedBundle()
	b.Campaign.Nodes[0].Name = strings.Repeat("n", 201)
	ps := &planStore{bag: `{}`}
	rec := serveQuota(st, ps, (&recordingConverter{bundle: b}).convert, quotaRequest(t))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("code=%d body=%q, want 400", rec.Code, rec.Body.String())
	}
	if msg, _ := errorBody(t, rec); !strings.Contains(msg, "nodes[0].name") {
		t.Errorf("message %q does not name the field", msg)
	}
}

func TestFoundryImport_OverMapLimitNamesLimit(t *testing.T) {
	st := newFakeStore()
	ps := &planStore{bag: `{"max_maps": 40}`, usage: limits.Usage{Maps: 40}}
	req := asOperator(convertRequest(t,
		formPart{name: foundry.UploadField, filename: "saltmarsh.zip", data: foundryWorldZip(t)},
		fieldPart("visibility", "foundry"),
	), uuid.New())
	h := &bundle.Handler{Quota: limits.NewQuota(ps, limits.Limits{}, limits.Limits{})}
	h.SetImportStoreForTest(st)
	rec := httptest.NewRecorder()
	h.ServeConvertedImport(foundry.UploadField, foundry.MaxUploadBytes, foundry.ConvertUpload).ServeHTTP(rec, req)
	assertRefusedNamingLimit(t, st, rec, "maps", "your plan allows 40")
}

// TestImport_BlobLimitMidImportIsConflict pins the refusal the blob seam's Put
// raises inside a running import (a concurrent upload of the same Tenant ate
// the headroom the edge check saw): 409 naming the limit, not a bare 500.
func TestImport_BlobLimitMidImportIsConflict(t *testing.T) {
	st := newFakeStore()
	st.writeImageErr = fmt.Errorf("blob put: %w", &limits.ExceededError{Resource: limits.MaxBlobBytes, Limit: 1 << 20, Used: 1 << 20})
	b := smallConvertedBundle()
	b.Campaign.Maps[0].ContentType = "image/png"
	b.Campaign.Maps[0].ImageBase64 = base64.StdEncoding.EncodeToString([]byte("png bytes"))
	ps := &planStore{bag: `{}`}
	rec := serveQuota(st, ps, (&recordingConverter{bundle: b}).convert, quotaRequest(t))
	if rec.Code != http.StatusConflict {
		t.Fatalf("code=%d body=%q, want 409", rec.Code, rec.Body.String())
	}
	if msg, _ := errorBody(t, rec); !strings.Contains(msg, "another upload used the remaining space") || !strings.Contains(msg, "your plan allows") || strings.Contains(msg, "this import needs") {
		t.Errorf("message %q does not state the mid-import blob conflict accurately", msg)
	}
	if len(st.images) != 0 {
		t.Errorf("a refused import left %d image(s)", len(st.images))
	}
}
