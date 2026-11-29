package transcript_test

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/transcript"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

type fakeSessions struct {
	id     uuid.UUID
	active bool
}

func (f *fakeSessions) Resolve(id uuid.UUID) (storage.VoiceSession, bool) {
	if !f.active || id != f.id {
		return storage.VoiceSession{}, false
	}
	return storage.VoiceSession{ID: f.id}, true
}

// fwd bridges a test's session bus onto a fresh process bus stamped with fs's
// session id (mirrors voiceevent.Forward / the Manager wiring, #487): the relay
// subscribes to the returned bus, tests publish unstamped on the session bus.
func fwd(t *testing.T, sessBus *voiceevent.Bus, fs *fakeSessions) *voiceevent.Bus {
	t.Helper()
	proc := voiceevent.NewBus()
	t.Cleanup(voiceevent.Forward(sessBus, proc, fs.id.String()))
	return proc
}

// sseFrame is one parsed SSE frame from the response stream.
type sseFrame struct {
	id    uint64
	event string
	data  string
}

// readFrames parses SSE frames off body into a channel until the body closes.
func readFrames(body io.Reader) <-chan sseFrame {
	out := make(chan sseFrame)
	go func() {
		defer close(out)
		sc := bufio.NewScanner(body)
		var cur sseFrame
		for sc.Scan() {
			line := sc.Text()
			switch {
			case line == "":
				if cur.event != "" {
					out <- cur
				}
				cur = sseFrame{}
			case strings.HasPrefix(line, "id: "):
				cur.id, _ = strconv.ParseUint(strings.TrimPrefix(line, "id: "), 10, 64)
			case strings.HasPrefix(line, "event: "):
				cur.event = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				cur.data = strings.TrimPrefix(line, "data: ")
			}
		}
	}()
	return out
}

func nextFrame(t *testing.T, ch <-chan sseFrame) sseFrame {
	t.Helper()
	select {
	case f, ok := <-ch:
		if !ok {
			t.Fatal("frame stream closed early")
		}
		return f
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for SSE frame")
		return sseFrame{}
	}
}

// nextLine reads frames until a "line" frame and returns its decoded line.
func nextLine(t *testing.T, ch <-chan sseFrame) transcript.Line {
	t.Helper()
	for {
		f := nextFrame(t, ch)
		if f.event != "line" {
			continue
		}
		var l transcript.Line
		if err := json.Unmarshal([]byte(f.data), &l); err != nil {
			t.Fatalf("unmarshal line: %v", err)
		}
		return l
	}
}

func mux(r *transcript.Relay) http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("GET /api/v1/sessions/{id}/events", r.ServeEvents)
	m.HandleFunc("GET /api/v1/sessions/{id}", r.ServeSnapshot)
	return m
}

// connect opens the SSE stream for id (optionally resuming from lastID) and
// returns the frame channel + a cancel that closes the connection.
func connect(t *testing.T, base, id string, lastID uint64) (<-chan sseFrame, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/v1/sessions/"+id+"/events", nil)
	if err != nil {
		cancel()
		t.Fatalf("new request: %v", err)
	}
	if lastID > 0 {
		req.Header.Set("Last-Event-ID", strconv.FormatUint(lastID, 10))
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		cancel()
		t.Fatalf("connect: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		cancel()
		t.Fatalf("status %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		cancel()
		t.Fatalf("content-type %q", ct)
	}
	ch := readFrames(resp.Body)
	return ch, func() { cancel(); resp.Body.Close() }
}

// TestSSE_ReplayThenLive: buffered frames replay on connect, then a fresh event
// streams live; a reconnect with Last-Event-ID skips already-seen frames.
func TestSSE_ReplayThenLive(t *testing.T) {
	bus := voiceevent.NewBus()
	fs := &fakeSessions{id: uuid.New(), active: true}
	relay := transcript.NewRelay(fwd(t, bus, fs), fs, nil, nil)
	srv := httptest.NewServer(mux(relay))
	defer srv.Close()
	id := fs.id.String()

	// Buffered before any client connects.
	bus.Publish(voiceevent.STTFinal{At: time.Now(), Text: "first", TurnID: "t1"})

	ch, stop := connect(t, srv.URL, id, 0)
	// Replay delivers the buffered human line.
	if l := nextLine(t, ch); l.Text != "first" || l.Kind != transcript.KindPlayer {
		t.Fatalf("replayed line = %+v", l)
	}

	// A new event streams live.
	bus.Publish(voiceevent.STTFinal{At: time.Now(), Text: "second", TurnID: "t2"})
	live := nextLine(t, ch)
	if live.Text != "second" {
		t.Fatalf("live line = %+v", live)
	}
	seenSeq := relay.Frames(id, 0)
	stop()

	// Reconnect resuming after the live "second" line's seq: no replay of it.
	lastID := seenSeq[len(seenSeq)-1].Seq
	bus.Publish(voiceevent.STTFinal{At: time.Now(), Text: "third", TurnID: "t3"})
	ch2, stop2 := connect(t, srv.URL, id, lastID)
	defer stop2()
	got := nextLine(t, ch2)
	if got.Text != "third" {
		t.Fatalf("after reconnect want 'third' first, got %+v", got)
	}
}

// TestSSE_CloseStreamsEndsTail pins the shutdown hook (issue #138): CloseStreams
// must make every open SSE tail return so the connections go idle and the web
// tier's graceful drain completes promptly instead of waiting out the grace
// period on never-idle streams. Idempotence matters because net/http runs
// RegisterOnShutdown callbacks once per Shutdown call but tests and future
// callers may close twice.
func TestSSE_CloseStreamsEndsTail(t *testing.T) {
	bus := voiceevent.NewBus()
	fs := &fakeSessions{id: uuid.New(), active: true}
	relay := transcript.NewRelay(fwd(t, bus, fs), fs, nil, nil)
	srv := httptest.NewServer(mux(relay))
	defer srv.Close()
	id := fs.id.String()

	// A live, idle tail: connected, replayed nothing new, now blocked streaming.
	bus.Publish(voiceevent.STTFinal{At: time.Now(), Text: "hello", TurnID: "t1"})
	ch, stop := connect(t, srv.URL, id, 0)
	defer stop()
	if l := nextLine(t, ch); l.Text != "hello" {
		t.Fatalf("replayed line = %+v", l)
	}

	relay.CloseStreams()

	// The handler returns → the response body ends → readFrames closes ch.
	select {
	case _, ok := <-ch:
		if ok {
			t.Fatal("expected the frame stream to end, got another frame")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("SSE tail did not end after CloseStreams")
	}

	relay.CloseStreams() // idempotent: a second close must not panic

	// A connection opened AFTER CloseStreams must not hang either: the tail
	// returns immediately after the replay.
	ch2, stop2 := connect(t, srv.URL, id, 0)
	defer stop2()
	deadline := time.After(2 * time.Second)
	for {
		select {
		case _, ok := <-ch2:
			if !ok {
				return // stream ended, as required
			}
		case <-deadline:
			t.Fatal("post-CloseStreams SSE connection did not end")
		}
	}
}

// TestSnapshotEndpoint returns the current lines + derived status as JSON.
func TestSnapshotEndpoint(t *testing.T) {
	bus := voiceevent.NewBus()
	fs := &fakeSessions{id: uuid.New(), active: true}
	relay := transcript.NewRelay(fwd(t, bus, fs), fs, nil, nil)
	srv := httptest.NewServer(mux(relay))
	defer srv.Close()
	id := fs.id.String()

	bus.Publish(voiceevent.STTFinal{At: time.Now(), Text: "snap me", TurnID: "t1"})

	resp, err := http.Get(srv.URL + "/api/v1/sessions/" + id)
	if err != nil {
		t.Fatalf("get snapshot: %v", err)
	}
	defer resp.Body.Close()
	var v transcript.View
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if v.Status != "live" || !v.Typing.Active {
		t.Fatalf("snapshot status=%q typing=%+v", v.Status, v.Typing)
	}
	if len(v.Lines) != 1 || v.Lines[0].Text != "snap me" {
		t.Fatalf("snapshot lines = %+v", v.Lines)
	}
}

// TestSnapshotRejectsUnparseableID pins the #153 half owned by this handler: an
// {id} that is not a UUID is a routing artifact (e.g. ServeMux path-cleaning
// /api/v1/sessions//events into /api/v1/sessions/events, id="events"), never a
// real session — it must be 404, not the empty idle view as 200 JSON, so a
// malformed EventSource URL fails cleanly instead of reconnect-looping.
func TestSnapshotRejectsUnparseableID(t *testing.T) {
	bus := voiceevent.NewBus()
	relay := transcript.NewRelay(bus, &fakeSessions{id: uuid.New(), active: true}, nil, nil)
	srv := httptest.NewServer(mux(relay))
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/api/v1/sessions/events")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("snapshot for unparseable id: status=%d Content-Type=%q, want 404", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	if ct := resp.Header.Get("Content-Type"); strings.Contains(ct, "text/html") {
		t.Fatalf("snapshot for unparseable id: Content-Type=%q, want non-HTML", ct)
	}
}

// TestEventsRejectsUnparseableID pins the events half of the same id class
// (#169): a non-UUID {id} can never name a session, so the SSE route must 404
// like the snapshot route does — not answer 200 text/event-stream and hold a
// subscriber slot + goroutine forever for a stream no session will ever feed.
func TestEventsRejectsUnparseableID(t *testing.T) {
	bus := voiceevent.NewBus()
	relay := transcript.NewRelay(bus, &fakeSessions{id: uuid.New(), active: true}, nil, nil)
	srv := httptest.NewServer(mux(relay))
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/api/v1/sessions/not-a-uuid/events")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("events for unparseable id: status=%d Content-Type=%q, want 404", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	if ct := resp.Header.Get("Content-Type"); strings.Contains(ct, "text/event-stream") {
		t.Fatalf("events for unparseable id: Content-Type=%q, want no event stream", ct)
	}
}

// TestSnapshotIdle returns idle when no session is active.
func TestSnapshotIdle(t *testing.T) {
	bus := voiceevent.NewBus()
	fs := &fakeSessions{id: uuid.New(), active: false}
	relay := transcript.NewRelay(fwd(t, bus, fs), fs, nil, nil)
	srv := httptest.NewServer(mux(relay))
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/api/v1/sessions/" + fs.id.String())
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer resp.Body.Close()
	var v transcript.View
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if v.Status != "idle" || len(v.Lines) != 0 {
		t.Fatalf("idle snapshot = %+v", v)
	}
}

// TestSSE_FreshAttachSkipsStandInHistory (ADR-0066): a "standin" frame is an
// announcement the client toasts. A fresh attach — no Last-Event-ID — gets the
// buffered transcript but not old stand-in announcements (the current set is
// GetSession's), while a reconnect still gets the ones it missed.
func TestSSE_FreshAttachSkipsStandInHistory(t *testing.T) {
	bus := voiceevent.NewBus()
	fs := &fakeSessions{id: uuid.New(), active: true}
	relay := transcript.NewRelay(fwd(t, bus, fs), fs, nil, nil)
	srv := httptest.NewServer(mux(relay))
	defer srv.Close()
	id := fs.id.String()

	bus.Publish(voiceevent.STTFinal{At: time.Now(), Text: "first", TurnID: "t1"})
	bus.Publish(voiceevent.StandInChanged{At: time.Now(), CharacterID: "c1", Name: "Kira", Active: true, Reason: voiceevent.StandInReasonGM})
	bus.Publish(voiceevent.StandInChanged{At: time.Now(), CharacterID: "c1", Name: "Kira", Active: false, Reason: voiceevent.StandInReasonPlayerSpoke})
	bus.Publish(voiceevent.STTFinal{At: time.Now(), Text: "second", TurnID: "t2"})
	frames := relay.Frames(id, 0)

	next := func(ch <-chan sseFrame) sseFrame {
		t.Helper()
		select {
		case f, ok := <-ch:
			if !ok {
				t.Fatal("stream ended")
			}
			return f
		case <-time.After(2 * time.Second):
			t.Fatal("no frame within 2s")
		}
		return sseFrame{}
	}

	// Fresh attach: both lines, no stand-in history; a LIVE stand-in frame arrives.
	ch, stop := connect(t, srv.URL, id, 0)
	var events []string
	for range len(frames) - 2 {
		events = append(events, next(ch).event)
	}
	bus.Publish(voiceevent.StandInChanged{At: time.Now(), CharacterID: "c1", Name: "Kira", Active: true, Reason: voiceevent.StandInReasonGM})
	live := next(ch)
	stop()
	for _, e := range events {
		if e == "standin" {
			t.Errorf("a fresh attach replayed a stand-in announcement: %v", events)
		}
	}
	if live.event != "standin" {
		t.Errorf("the first frame after the replay = %q, want the live stand-in frame", live.event)
	}

	// Reconnect from the first frame: the missed announcements are replayed.
	ch2, stop2 := connect(t, srv.URL, id, frames[0].Seq)
	defer stop2()
	seen := 0
	for range len(frames) {
		if next(ch2).event == "standin" {
			seen++
		}
	}
	if seen != 3 {
		t.Errorf("a reconnect replayed %d stand-in frames, want all 3 it missed", seen)
	}
}

// TestSSE_QueryCursorReplaysMissedStandInFrames (ADR-0066): an EventSource the
// page re-creates sends no Last-Event-ID header, so the client names its cursor
// as ?last_event_id=. Such an attach is a reconnect, not a fresh one: it gets
// the stand-in announcements after the cursor — the step-back it missed while
// the connection was down — and nothing at or before it.
func TestSSE_QueryCursorReplaysMissedStandInFrames(t *testing.T) {
	bus := voiceevent.NewBus()
	fs := &fakeSessions{id: uuid.New(), active: true}
	relay := transcript.NewRelay(fwd(t, bus, fs), fs, nil, nil)
	srv := httptest.NewServer(mux(relay))
	defer srv.Close()
	id := fs.id.String()

	bus.Publish(voiceevent.StandInChanged{At: time.Now(), CharacterID: "c1", Name: "Kira", Active: true, Reason: voiceevent.StandInReasonGM})
	bus.Publish(voiceevent.STTFinal{At: time.Now(), Text: "seen", TurnID: "t1"})
	seen := relay.Frames(id, 0)
	cursor := seen[len(seen)-1].Seq
	// The connection is down while the Stand-in steps back.
	bus.Publish(voiceevent.StandInChanged{At: time.Now(), CharacterID: "c1", Name: "Kira", Active: false, Reason: voiceevent.StandInReasonPlayerSpoke})
	missed := relay.Frames(id, cursor)
	if len(missed) != 1 || missed[0].Event != "standin" {
		t.Fatalf("frames after the cursor = %+v, want the one stand-in frame", missed)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		srv.URL+"/api/v1/sessions/"+id+"/events?last_event_id="+strconv.FormatUint(cursor, 10), nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	select {
	case f, ok := <-readFrames(resp.Body):
		if !ok {
			t.Fatal("stream ended")
		}
		if f.event != "standin" || f.id != missed[0].Seq {
			t.Errorf("first frame = %q id %d, want the missed stand-in frame (id %d)", f.event, f.id, missed[0].Seq)
		}
		if !strings.Contains(f.data, `"player_spoke"`) {
			t.Errorf("replayed frame = %s, want the step-back with its reason", f.data)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no frame within 2s: the missed stand-in frame was not replayed")
	}
}
