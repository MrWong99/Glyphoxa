package bundle_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/bundle"
)

// The open-call mark in the bundle (ADR-0074, format v6). A Planning Thread a
// Planning Call open to everyone wrote to holds other people's speech, so it
// leaves the default setup export and travels only with the session history.
// The mark travels with the thread and is restored on import, so a re-export
// from the destination is gated the same way.

// prepTitle is the seeded thread that carries messages; the seed's other
// thread is untitled and empty.
const prepTitle = "session 12 prep"

// seedWithOpenCallThread seeds the standard fake campaign and marks its titled
// planning thread as one an open call wrote to.
func seedWithOpenCallThread(t *testing.T) (*fakeStore, uuid.UUID) {
	t.Helper()
	src := newFakeStore()
	campaignID, _ := seedFakeCampaign(t, src)
	markThread(t, src, campaignID, prepTitle)
	return src, campaignID
}

func markThread(t *testing.T, f *fakeStore, campaignID uuid.UUID, title string) {
	t.Helper()
	ctx := context.Background()
	threads, err := f.ListPlanningThreads(ctx, campaignID)
	if err != nil {
		t.Fatalf("ListPlanningThreads: %v", err)
	}
	for _, th := range threads {
		if th.Title == title {
			if err := f.MarkPlanningThreadOpenCall(ctx, campaignID, th.ID); err != nil {
				t.Fatalf("MarkPlanningThreadOpenCall: %v", err)
			}
			return
		}
	}
	t.Fatalf("no seeded thread titled %q", title)
}

func exportFrom(t *testing.T, st *fakeStore, campaignID uuid.UUID, opts bundle.ExportOptions) *bundle.Bundle {
	t.Helper()
	b, err := bundle.Export(context.Background(), st, campaignID, opts)
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	return b
}

// threadTitles lists the exported threads by title, with their mark.
func threadTitles(b *bundle.Bundle) map[string]bool {
	out := map[string]bool{}
	for _, th := range b.Campaign.PlanningThreads {
		out[th.Title] = th.OpenCallSpeech
	}
	return out
}

func TestExport_FormatVersionIsSix(t *testing.T) {
	t.Parallel()
	b, _, _ := exportSeeded(t, bundle.ExportOptions{})
	if b.FormatVersion != 6 {
		t.Errorf("format_version = %d, want 6", b.FormatVersion)
	}
}

// A marked thread is left out of the default setup export, messages and all;
// the unmarked thread beside it still exports, as it always did.
func TestExport_OpenCallThreadIsLeftOutOfTheSetupExport(t *testing.T) {
	t.Parallel()
	src, campaignID := seedWithOpenCallThread(t)

	b := exportFrom(t, src, campaignID, bundle.ExportOptions{})
	if b.Campaign.History != nil {
		t.Fatal("a setup export carried history")
	}
	got := threadTitles(b)
	if _, exported := got[prepTitle]; exported {
		t.Errorf("the marked thread is in a setup export: %+v", b.Campaign.PlanningThreads)
	}
	if marked, exported := got[""]; !exported || marked {
		t.Errorf("the unmarked thread: exported=%v marked=%v, want exported and unmarked", exported, marked)
	}
	if len(b.Campaign.PlanningThreads) != 1 {
		t.Errorf("planning threads = %d in a setup export, want only the unmarked one", len(b.Campaign.PlanningThreads))
	}
	// Nothing of the withheld conversation leaks anywhere else in the bundle.
	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, said := range []string{"What loose ends did the harbour heist leave?", "Bart's debt", prepTitle} {
		if bytes.Contains(raw, []byte(said)) {
			t.Errorf("the setup export still carries %q of the marked thread", said)
		}
	}
}

// With the session history the marked thread travels, whole, and carries its
// mark; the unmarked thread carries none.
func TestExport_OpenCallThreadTravelsWithTheHistory(t *testing.T) {
	t.Parallel()
	src, campaignID := seedWithOpenCallThread(t)

	b := exportFrom(t, src, campaignID, bundle.ExportOptions{IncludeHistory: true})
	if len(b.Campaign.PlanningThreads) != 2 {
		t.Fatalf("planning threads = %d with history, want both", len(b.Campaign.PlanningThreads))
	}
	got := threadTitles(b)
	if !got[prepTitle] {
		t.Errorf("the marked thread lost its mark in the bundle: %+v", b.Campaign.PlanningThreads)
	}
	if got[""] {
		t.Error("the unmarked thread was exported as marked")
	}
	for _, th := range b.Campaign.PlanningThreads {
		if th.Title == prepTitle && len(th.Messages) != 2 {
			t.Errorf("the marked thread exported %d messages, want its 2", len(th.Messages))
		}
	}
}

// A campaign whose only threads are marked exports no planning_threads section
// at all by default.
func TestExport_OnlyMarkedThreadsMeansNoSection(t *testing.T) {
	t.Parallel()
	src, campaignID := seedWithOpenCallThread(t)
	markThread(t, src, campaignID, "")

	b := exportFrom(t, src, campaignID, bundle.ExportOptions{})
	if b.Campaign.PlanningThreads != nil {
		t.Errorf("planning threads = %+v, want none", b.Campaign.PlanningThreads)
	}
	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if bytes.Contains(raw, []byte(`"planning_threads"`)) {
		t.Error("the bundle carries an empty planning_threads section")
	}
}

// The mark is one omitempty JSON member of a thread: present and true on a
// marked thread, absent on every other, so a bundle without marked threads is
// byte-compatible with what format v5 wrote.
func TestBundle_OpenCallSpeechJSON(t *testing.T) {
	t.Parallel()
	raw, err := json.Marshal(bundle.Campaign{PlanningThreads: []bundle.PlanningThread{
		{Title: "table talk", OpenCallSpeech: true},
		{Title: "typed prep"},
	}})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	const want = `"planning_threads":[{"title":"table talk","open_call_speech":true},{"title":"typed prep"}]`
	if !bytes.Contains(raw, []byte(want)) {
		t.Errorf("planning threads JSON = %s\nwant it to contain %s", raw, want)
	}
}

// An import restores the mark, so the destination gates the thread like the
// source did: it stays out of a setup re-export and travels with the history.
func TestImport_RestoresTheOpenCallMarkAndTheReExportIsGated(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	src, campaignID := seedWithOpenCallThread(t)
	b := exportFrom(t, src, campaignID, bundle.ExportOptions{IncludeHistory: true})

	// Through the codec, as a real file would travel.
	var buf bytes.Buffer
	if err := bundle.Encode(&buf, b); err != nil {
		t.Fatalf("encode: %v", err)
	}
	decoded, err := bundle.Decode(&buf)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}

	dst := newFakeStore()
	res, err := bundle.Import(ctx, dst, uuid.New(), decoded)
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if res.PlanningThreads != 2 || res.PlanningMessages != 2 {
		t.Fatalf("planning counts = %d threads / %d messages, want 2/2", res.PlanningThreads, res.PlanningMessages)
	}
	threads, err := dst.ListPlanningThreads(ctx, res.CampaignID)
	if err != nil {
		t.Fatalf("ListPlanningThreads: %v", err)
	}
	for _, th := range threads {
		if want := th.Title == prepTitle; th.OpenCallSpeech != want {
			t.Errorf("imported thread %q: marked = %v, want %v", th.Title, th.OpenCallSpeech, want)
		}
	}

	setup := exportFrom(t, dst, res.CampaignID, bundle.ExportOptions{})
	if _, exported := threadTitles(setup)[prepTitle]; exported {
		t.Error("the destination's setup export carries the marked thread: the import laundered the mark")
	}
	full := exportFrom(t, dst, res.CampaignID, bundle.ExportOptions{IncludeHistory: true})
	if !threadTitles(full)[prepTitle] {
		t.Errorf("the destination's history export lost the marked thread or its mark: %+v", full.Campaign.PlanningThreads)
	}
}

// A mark that cannot be written fails the import (and with it the whole
// transaction): a thread holding other people's speech is never restored
// unmarked.
func TestImport_OpenCallMarkFailureFailsTheImport(t *testing.T) {
	t.Parallel()
	src, campaignID := seedWithOpenCallThread(t)
	b := exportFrom(t, src, campaignID, bundle.ExportOptions{IncludeHistory: true})

	markErr := errors.New("db down")
	dst := newFakeStore()
	dst.markErr = markErr
	if _, err := bundle.Import(context.Background(), dst, uuid.New(), b); !errors.Is(err, markErr) {
		t.Fatalf("import = %v, want the mark's failure", err)
	}
}

// v5Bundle is a format v5 bundle as the release before the mark wrote it: the
// planning thread of an open call, with no mark, because v5 had none.
const v5Bundle = `{
  "format_version": 5,
  "exported_at": "2026-12-19T20:00:00Z",
  "campaign": {
    "name": "Tides over Saltmarsh",
    "system": "dnd5e",
    "language": "en",
    "agents": [{"id": "butler", "role": "butler", "name": "Glyphoxa"}],
    "planning_threads": [
      {"title": "table talk", "messages": [
        {"role": "user", "content": "Who guards the docks?"},
        {"role": "assistant", "content": "The night watch."}
      ]}
    ]
  }
}`

// Bundles of an older format import as before: their threads arrive unmarked,
// since nothing in them says otherwise, and so export by default.
func TestImport_PreV6BundleImportsItsThreadsUnmarked(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	b, err := bundle.Decode(strings.NewReader(v5Bundle))
	if err != nil {
		t.Fatalf("decode a v5 bundle: %v", err)
	}
	if b.FormatVersion != 5 {
		t.Fatalf("format_version = %d, want the bundle's own 5", b.FormatVersion)
	}

	dst := newFakeStore()
	// Would fail the import if it tried to mark a thread of this bundle.
	dst.markErr = errors.New("a v5 bundle marks nothing")
	res, err := bundle.Import(ctx, dst, uuid.New(), b)
	if err != nil {
		t.Fatalf("import a v5 bundle: %v", err)
	}
	if res.PlanningThreads != 1 || res.PlanningMessages != 2 {
		t.Fatalf("planning counts = %d threads / %d messages, want 1/2", res.PlanningThreads, res.PlanningMessages)
	}
	threads, err := dst.ListPlanningThreads(ctx, res.CampaignID)
	if err != nil || len(threads) != 1 {
		t.Fatalf("ListPlanningThreads = %+v, %v", threads, err)
	}
	if threads[0].OpenCallSpeech {
		t.Error("a v5 thread was imported marked")
	}
	if got := exportFrom(t, dst, res.CampaignID, bundle.ExportOptions{}); len(got.Campaign.PlanningThreads) != 1 {
		t.Errorf("the imported v5 thread is not in a setup export: %+v", got.Campaign.PlanningThreads)
	}
}

// The mark is read from the thread, not from the version label: a bundle that
// says v5 and still carries open_call_speech is restored marked. Gating more
// is the safe reading of a bundle somebody edited by hand.
func TestImport_OpenCallMarkIsHonouredWhateverTheVersionLabel(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	raw := strings.Replace(v5Bundle, `{"title": "table talk",`, `{"title": "table talk", "open_call_speech": true,`, 1)
	b, err := bundle.Decode(strings.NewReader(raw))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	dst := newFakeStore()
	res, err := bundle.Import(ctx, dst, uuid.New(), b)
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	threads, err := dst.ListPlanningThreads(ctx, res.CampaignID)
	if err != nil || len(threads) != 1 {
		t.Fatalf("ListPlanningThreads = %+v, %v", threads, err)
	}
	if !threads[0].OpenCallSpeech {
		t.Error("the thread's open_call_speech was dropped on import")
	}
}
